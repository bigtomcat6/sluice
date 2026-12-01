package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func t16Bool(v bool) *bool       { return &v }
func t16String(v string) *string { return &v }

// t16Attempt starts one real attempt through the request selection and ends its
// in-memory lease. The caller still owns the durable outcome.
func t16Attempt(t *testing.T, h *admissionHarness, sel *RequestSelection, provider string) *AttemptLease {
	t.Helper()
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, provider)
	if err != nil {
		t.Fatalf("begin attempt %s: %v", provider, err)
	}
	lease.End()
	return lease
}

func t16Outcome(t *testing.T, h *admissionHarness, sel *RequestSelection, number int64, status, commit, code string) store.AttemptOutcome {
	t.Helper()
	out := store.AttemptOutcome{
		RequestID: sel.RequestID, Number: number, FinishedAtMS: h.now.Add(25 * time.Millisecond).UnixMilli(),
		Status: status, CommitState: commit, DispatchStarted: t16Bool(true),
	}
	if code != "" {
		out.ErrorCode = t16String(code)
	}
	if err := h.r.FinishAttempt(context.Background(), out); err != nil {
		t.Fatalf("finish attempt: %v", err)
	}
	return out
}

func t16Finalization(sel *RequestSelection, out store.AttemptOutcome, provider, upstream, status, commit, code string) store.FailoverFinalization {
	finished := out.FinishedAtMS
	completion := store.Completion{
		RequestID: sel.RequestID, FinishedAtMS: &finished, Status: status, CommitState: commit,
		DispatchStarted: t16Bool(true),
	}
	if code != "" {
		completion.ErrorCode = t16String(code)
	}
	f := store.FailoverFinalization{
		Completion: completion, FinalAttempt: &out, State: "used",
	}
	if provider != "" {
		f.EffectiveProvider = t16String(provider)
		f.EffectiveUpstream = t16String(upstream)
	}
	return f
}

// t16LateEntry commits a real outer proposal slot->inner and returns the same
// selection at its actual member-internal path. The initial allocation path is
// slot->a; the proposal is a different outer member and must only become the
// binding after a complete success barrier.
func t16LateEntry(t *testing.T, h *admissionHarness, hash string) (*RequestSelection, store.AllocationPath) {
	t.Helper()
	initial := h.prepare(t, "slotep", hash)
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(context.Background(), initial, pick)
	if err != nil {
		finishTicket(t, ticket)
		t.Fatal(err)
	}
	finishTicket(t, ticket)
	first := t16Attempt(t, h, sel, "a")
	t16Outcome(t, h, sel, first.Number, "failed", "no", "upstream_503")

	entry, err := h.r.PrepareAllocationEntry(context.Background(), sel)
	if err != nil {
		t.Fatalf("prepare entry: %v", err)
	}
	proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
	if got, _, err := h.r.CommitAllocation(context.Background(), entry, proposal); err != nil || got != sel {
		t.Fatalf("commit entry: %v", err)
	}
	actual := sel.AllocationPath()
	if actual == nil || len(actual.Nodes) != 2 || actual.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "inner"}) ||
		actual.Nodes[1].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("actual path = %+v", actual)
	}
	return sel, *actual
}

func t16Observation(t *testing.T, r *Router, hash, endpoint string) RuntimeObservation {
	t.Helper()
	for _, obs := range r.Observations() {
		if obs.SessionHMAC == hash && obs.EndpointID == endpoint {
			return obs
		}
	}
	t.Fatalf("missing observation for %s/%s", hash, endpoint)
	return RuntimeObservation{}
}

func t16FailFinalization(t *testing.T, h *admissionHarness, job *PendingFinalization) {
	t.Helper()
	if _, err := h.db.Exec(`CREATE TRIGGER t16_fail_finalize BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err := h.r.RetryFinalizeFailover(context.Background(), job); err == nil {
		t.Fatal("finalization write unexpectedly succeeded")
	}
	if _, err := h.db.Exec(`DROP TRIGGER t16_fail_finalize`); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationFinalizeBarrier(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("a9", 32)
	sel, actual := t16LateEntry(t, h, hash)
	facts := sel.AllocationFacts()
	oldPath := initialAllocationPath(t, h, sel)
	if oldPath == nil || !equalAdmissionPath(sel.AllocationFacts().Snapshot().Path, oldPath) {
		t.Fatalf("entry replaced the confirmed path: %+v", facts.Snapshot().Path)
	}

	// The candidate snapshot is immutable and carries only this ordinal's
	// detached scope/path; the durable prefix keeps each earlier attempt. It
	// becomes live only after StartAttempt commits.
	candidate := facts.ForAttempt(2, sel.ActualScope(), sel.AllocationPath())
	unpersisted, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || unpersisted == nil || len(unpersisted.Attempts) != 1 ||
		len(candidate.Attempts) != 1 || candidate.Attempts[0].Number != 2 || candidate.Attempts[0].Path == nil {
		t.Fatalf("candidate leaked before StartAttempt: %+v %+v, %v", unpersisted, candidate, err)
	}
	second := t16Attempt(t, h, sel, "b")
	if second.Number != 2 {
		t.Fatalf("late attempt number = %d", second.Number)
	}
	durable, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || durable == nil || len(durable.Attempts) != 2 {
		t.Fatalf("durable attempts = %+v, %v", durable, err)
	}
	if durable.Attempts[0].Scope != allocationScope || durable.Attempts[0].Path == nil ||
		durable.Attempts[0].Path.Nodes[0].BindingRevision < 1 {
		t.Fatalf("initial attempt evidence = %+v", durable.Attempts[0])
	}
	if durable.Attempts[1].Scope != allocationScope || durable.Attempts[1].Path == nil ||
		!equalAdmissionPath(durable.Attempts[1].Path, &actual) || durable.Attempts[1].Path.Nodes[0].BindingRevision < 1 {
		t.Fatalf("late attempt evidence = %+v", durable.Attempts[1])
	}

	out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
	f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.final.Allocation == nil || job.final.AllocationRecord == nil {
		t.Fatalf("terminal job did not freeze the allocation evidence: %+v", job)
	}
	if len(job.final.Allocation.Path.Nodes) != 2 || job.final.Allocation.Path.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "inner"}) {
		t.Fatalf("frozen final path = %+v", job.final.Allocation.Path)
	}
	frozenRaw, err := json.Marshal(job.final)
	if err != nil {
		t.Fatal(err)
	}
	frozenDigest := sha256.Sum256(frozenRaw)
	// Caller-owned terminal/path values and a later cursor move must not alter
	// the already frozen retry payload or its digest.
	*f.EffectiveProvider = "c"
	out.ErrorCode = t16String("upstream_stream_error")
	actual.Nodes[0].BindingRevision = 999
	actual.Source[0].Index = 31
	if job.final.Allocation.Path.Nodes[0].BindingRevision != 1 || *job.final.EffectiveProvider != "b" ||
		job.final.FinalAttempt.ErrorCode != nil {
		t.Fatalf("finalization snapshot was aliased: %+v", job.final)
	}
	h.r.RetainFinalizePending(job)
	t16FailFinalization(t, h, job)

	pending := facts.Snapshot()
	if pending.State != "finalize_pending" || !equalAdmissionPath(pending.Path, oldPath) {
		t.Fatalf("pending facts = %+v", pending)
	}
	live := t16Observation(t, h.r, hash, "slotep")
	if live.Allocation == nil || live.Allocation.State != "finalize_pending" || !equalAdmissionPath(live.Allocation.Path, oldPath) {
		t.Fatalf("pending live observation = %+v", live.Allocation)
	}
	state, err := h.st.LoadAllocationState(ctx, hash, "slotep")
	if err != nil {
		t.Fatal(err)
	}
	pendingBindings := map[string]store.AllocationStep{}
	for _, binding := range state.Bindings {
		pendingBindings[binding.GroupID] = binding
	}
	if got := pendingBindings["slot"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || got.BindingRevision != 1 {
		t.Fatalf("failed write moved the outer binding: %+v", got)
	}
	request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
	if err != nil || request.Status != "inflight" {
		t.Fatalf("failed write settled the request: %+v, %v", request, err)
	}
	if _, _, err := h.r.Begin(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now); err == nil || !strings.Contains(err.Error(), CodeFinalizePending) {
		t.Fatalf("pending barrier did not block the next admission: %v", err)
	}

	if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
		t.Fatalf("metadata retry: %v", err)
	}
	state, err = h.st.LoadAllocationState(ctx, hash, "slotep")
	if err != nil {
		t.Fatal(err)
	}
	byGroup := map[string]store.AllocationStep{}
	for _, binding := range state.Bindings {
		byGroup[binding.GroupID] = binding
	}
	if got := byGroup["slot"]; got.Member != (store.AllocationMember{Kind: "group", ID: "inner"}) || got.BindingRevision != 2 {
		t.Fatalf("outer binding = %+v", got)
	}
	if got := byGroup["inner"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
		t.Fatalf("inner binding = %+v", got)
	}
	binding, err := h.st.LoadTurnBinding(ctx, hash, "slotep")
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("successful provider binding = %+v, %v", binding, err)
	}
	if state.Continuation == nil || continuationProvider(t, h, "slotep", *state.Continuation) != "b" {
		t.Fatalf("successful continuation = %+v", state.Continuation)
	}
	confirmed, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || confirmed == nil || confirmed.State != "bound" || confirmed.Path == nil ||
		confirmed.Path.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "inner"}) ||
		confirmed.Path.Nodes[0].BindingRevision != 2 {
		t.Fatalf("confirmed record = %+v, %v", confirmed, err)
	}
	accepted := facts.Snapshot()
	if accepted.State != "bound" || !equalAdmissionPath(accepted.Path, confirmed.Path) || len(accepted.Attempts) != 2 {
		t.Fatalf("accepted facts = %+v", accepted)
	}
	request, err = h.st.LoadTurnRequest(ctx, sel.RequestID)
	if err != nil || request.FinalizationHash == nil || *request.FinalizationHash != hex.EncodeToString(frozenDigest[:]) {
		t.Fatalf("finalization digest = %+v, %v; want %s", request.FinalizationHash, err, hex.EncodeToString(frozenDigest[:]))
	}
	live = t16Observation(t, h.r, hash, "slotep")
	if live.Allocation == nil || live.Allocation.State != "bound" || !equalAdmissionPath(live.Allocation.Path, confirmed.Path) ||
		live.ProviderID != "b" || live.ResultAccount != "b" {
		t.Fatalf("successful live observation = %+v", live)
	}
	if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
		t.Fatalf("exact retry: %v", err)
	}
	attempts, err := h.st.ReadAttempts(ctx, sel.RequestID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("retry wrote attempt rows: %+v, %v", attempts, err)
	}
	if _, _, err := h.r.Begin(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now); err != nil {
		t.Fatalf("barrier did not clear after the confirmed write: %v", err)
	}
}

func initialAllocationPath(t *testing.T, h *admissionHarness, sel *RequestSelection) *store.AllocationPath {
	t.Helper()
	record, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if record == nil || record.Path == nil {
		return nil
	}
	path := cloneAllocationPath(*record.Path)
	return &path
}

func TestAllocationFinalizeLateAndRestart(t *testing.T) {
	ctx := context.Background()

	t.Run("a new head wins the late terminal CAS", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("b9", 32)
		sel, _ := t16LateEntry(t, h, hash)
		second := t16Attempt(t, h, sel, "b")
		out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
		f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
		h.r.End(sel, h.now, nil, false)
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, _, err := h.r.Begin(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer h.r.End(next, h.now, nil, false)
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("late terminal write: %v", err)
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "slotep")
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range state.Bindings {
			if binding.GroupID == "slot" && (binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || binding.BindingRevision != 1) {
				t.Fatalf("late completion changed the outer binding: %+v", binding)
			}
		}
		binding, err := h.st.LoadTurnBinding(ctx, hash, "slotep")
		if err != nil || binding.ProviderID != next.Route.ProviderID {
			t.Fatalf("late completion moved the new head: %+v, %v", binding, err)
		}
	})

	t.Run("a revised binding is not overwritten", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("c9", 32)
		sel, _ := t16LateEntry(t, h, hash)
		second := t16Attempt(t, h, sel, "b")
		out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
		f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
		h.r.End(sel, h.now, nil, false)
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`UPDATE allocation_bindings SET revision=revision+1 WHERE session_hash=? AND endpoint_id='slotep' AND group_id='slot'`, hash); err != nil {
			t.Fatal(err)
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("stale revision terminal: %v", err)
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "slotep")
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range state.Bindings {
			if binding.GroupID == "slot" && (binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || binding.BindingRevision != 2) {
				t.Fatalf("stale revision overwrote the binding: %+v", binding)
			}
		}
	})

	t.Run("a pending publication is not bypassed", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("d9", 32)
		sel, _ := t16LateEntry(t, h, hash)
		second := t16Attempt(t, h, sel, "b")
		out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
		f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
		h.r.End(sel, h.now, nil, false)
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.StageAllocationRules(ctx, store.AllocationPublication{
			BaseDiskRevision: strings.Repeat("d", 64), CandidateDiskRevision: strings.Repeat("e", 64),
			Rules: h.view.Graph().AllocationRules(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("pending publication terminal: %v", err)
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "slotep")
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range state.Bindings {
			if binding.GroupID == "slot" && binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
				t.Fatalf("pending publication was bypassed: %+v", binding)
			}
		}
	})

	t.Run("restart recovery only writes metadata", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("e9", 32)
		sel, _ := t16LateEntry(t, h, hash)
		second := t16Attempt(t, h, sel, "b")
		out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
		f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
		h.r.End(sel, h.now, nil, false)
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.r.RetainFinalizePending(job)
		t16FailFinalization(t, h, job)
		before, err := h.st.ReadAttempts(ctx, sel.RequestID)
		if err != nil || len(before) != 2 {
			t.Fatalf("attempts before restart = %+v, %v", before, err)
		}
		restarted := h.restarted(t)
		if err := restarted.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("restart retry: %v", err)
		}
		after, err := h.st.ReadAttempts(ctx, sel.RequestID)
		if err != nil || len(after) != len(before) {
			t.Fatalf("restart retry replayed the send: %+v, %v", after, err)
		}
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "completed" || request.FinalizationHash == nil {
			t.Fatalf("restart retry did not settle metadata: %+v, %v", request, err)
		}
	})
}

func TestAllocationRelayNotSuccess(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, status, commit, code, finalStatus string
		effective                               bool
	}{
		{name: "200 envelope error", status: "failed", commit: "yes", code: "upstream_stream_error", finalStatus: "completed", effective: false},
		{name: "partial stream error", status: "failed", commit: "yes", code: "upstream_stream_error", finalStatus: "failed", effective: false},
		{name: "cancelled", status: "cancelled", commit: "no", code: "cancelled", finalStatus: "failed", effective: false},
		{name: "draining", status: "failed", commit: "no", code: "router_draining", finalStatus: "failed", effective: false},
		{name: "all attempts failed", status: "failed", commit: "no", code: "upstream_unavailable", finalStatus: "failed", effective: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdmissionHarness(t, nil)
			sessionHash := strings.Repeat("f9", 32)
			sel, _ := t16LateEntry(t, h, sessionHash)
			second := t16Attempt(t, h, sel, "b")
			out := t16Outcome(t, h, sel, second.Number, tc.finalStatus, tc.commit, tc.code)
			provider, upstream := "", ""
			if tc.effective {
				provider, upstream = "b", second.Route.UpstreamModel
			}
			f := t16Finalization(sel, out, provider, upstream, tc.status, tc.commit, tc.code)
			h.r.End(sel, h.now, nil, false)
			job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
			if err != nil {
				t.Fatal(err)
			}
			if job.final.Allocation != nil {
				t.Fatalf("%s proposed a member change", tc.name)
			}
			if _, err := h.r.FinalizeFailover(ctx, sel, f, nil); err != nil {
				t.Fatalf("%s terminal: %v", tc.name, err)
			}
			state, err := h.st.LoadAllocationState(ctx, sessionHash, "slotep")
			if err != nil {
				t.Fatal(err)
			}
			for _, binding := range state.Bindings {
				if binding.GroupID == "slot" && binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
					t.Fatalf("%s moved the outer binding: %+v", tc.name, binding)
				}
			}
			record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
			if err != nil || record == nil || record.Path == nil ||
				record.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
				t.Fatalf("%s published a success path: %+v, %v", tc.name, record, err)
			}
			request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
			if err != nil || request.Status != tc.status {
				t.Fatalf("%s request = %+v, %v", tc.name, request, err)
			}
		})
	}
}

func TestAllocationAttemptMixedScopes(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("19", 32)
	sel := begunLegacyOn(t, h.r, h.now, "late", hash)
	if sel.AllocationFacts() != nil {
		t.Fatal("legacy admission unexpectedly had allocation facts")
	}
	entry, err := h.r.PrepareAllocationEntry(context.Background(), sel)
	if err != nil {
		t.Fatal(err)
	}
	proposal := allocationEntryPick(t, entry, []string{"outer", "inner"}, "b")
	if _, _, err := h.r.CommitAllocation(context.Background(), entry, proposal); err != nil {
		t.Fatal(err)
	}
	// The legacy flat plan froze only its start provider, but the actual frozen
	// allocation path now permits the real member-internal target. The pure
	// candidate itself still leaks nothing before the StartAttempt transaction.
	facts := sel.AllocationFacts()
	candidate := facts.ForAttempt(2, allocationScope, sel.AllocationPath())
	before, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil || before == nil || len(before.Attempts) != 1 || len(candidate.Attempts) != 1 || candidate.Attempts[0].Number != 2 {
		t.Fatalf("candidate leaked before StartAttempt: %+v %+v, %v", before, candidate, err)
	}
	second := t16Attempt(t, h, sel, "b")
	if second.Number != 2 {
		t.Fatalf("allocation attempt number = %d", second.Number)
	}
	record, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 2 {
		t.Fatalf("mixed attempts = %+v, %v", record, err)
	}
	if record.Attempts[0].Scope != allocationScopeLegacy || record.Attempts[0].Path != nil {
		t.Fatalf("legacy prefix = %+v", record.Attempts[0])
	}
	if record.Attempts[1].Scope != allocationScope || record.Attempts[1].Path == nil ||
		record.Attempts[1].Path.Nodes[0].BindingRevision < 1 {
		t.Fatalf("allocation attempt = %+v", record.Attempts[1])
	}
}

// The write asserts only the current path, detached from live and durable facts.
func TestAllocationForAttemptWritesOnlyCurrentDetachedEvidence(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("29", 32)
	sel, _ := t16LateEntry(t, h, hash)
	facts := sel.AllocationFacts()
	baseline := facts.Snapshot()
	if len(baseline.Attempts) != 1 || baseline.Attempts[0].Path == nil {
		t.Fatalf("baseline attempts = %+v", baseline.Attempts)
	}
	durable, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || durable == nil || len(durable.Attempts) != 1 {
		t.Fatalf("durable baseline = %+v, %v", durable, err)
	}

	candidate := facts.ForAttempt(2, allocationScope, sel.AllocationPath())
	if len(candidate.Attempts) != 1 || candidate.Attempts[0].Number != 2 || candidate.Attempts[0].Path == nil {
		t.Fatalf("candidate attempts = %+v", candidate.Attempts)
	}
	candidate.Attempts[0].Path.Nodes[0].BindingRevision = 999
	candidate.Attempts[0].Path.Nodes[0].Member.ID = "mutated"
	candidate.Attempts[0].Path.Source[0].Index = 77

	live := facts.Snapshot()
	if len(live.Attempts) != 1 || !equalAdmissionPath(live.Attempts[0].Path, baseline.Attempts[0].Path) {
		t.Fatalf("candidate mutated accepted facts: %+v", live.Attempts)
	}
	again := facts.ForAttempt(2, allocationScope, sel.AllocationPath())
	if len(again.Attempts) != 1 || !equalAdmissionPath(again.Attempts[0].Path, sel.AllocationPath()) {
		t.Fatalf("candidate aliased another candidate: %+v", again.Attempts)
	}
	durableAfter, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || durableAfter == nil || len(durableAfter.Attempts) != 1 ||
		!equalAdmissionPath(durableAfter.Attempts[0].Path, durable.Attempts[0].Path) {
		t.Fatalf("candidate mutated the durable attempt: %+v, %v", durableAfter, err)
	}

	// Freeze a terminal job and prove a later candidate mutation cannot reach it.
	second := t16Attempt(t, h, sel, "b")
	out := t16Outcome(t, h, sel, second.Number, "completed", "yes", "")
	f := t16Finalization(sel, out, "b", second.Route.UpstreamModel, "completed", "yes", "")
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil || job == nil || job.final.AllocationRecord == nil {
		t.Fatalf("prepare finalization: %+v, %v", job, err)
	}
	frozen, err := json.Marshal(job.final.AllocationRecord)
	if err != nil {
		t.Fatal(err)
	}
	third := facts.ForAttempt(3, allocationScope, sel.AllocationPath())
	third.Attempts[0].Path.Nodes[0].BindingRevision = 777
	third.Attempts[0].Path.Source[0].Index = 55
	after, err := json.Marshal(job.final.AllocationRecord)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frozen, after) {
		t.Fatalf("candidate mutated the frozen terminal record:\nbefore %s\nafter  %s", frozen, after)
	}
}

func TestAllocationOlderFlushDoesNotAcknowledgeLaterWait(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	sel, _ := t16LateEntry(t, h, strings.Repeat("28", 32))
	facts := sel.AllocationFacts()
	wait := func(start time.Time, elapsed time.Duration) {
		t.Helper()
		if err := facts.BeginWait(allocationWaitCapacity, 2, start); err != nil {
			t.Fatal(err)
		}
		if err := facts.EndWait(allocationWaitCapacity, 2, start.Add(elapsed)); err != nil {
			t.Fatal(err)
		}
	}
	wait(h.now, 20*time.Millisecond)
	captured, resume := pauseAllocationLivePublish(t, h.r)
	done := make(chan error, 1)
	go func() { done <- h.r.FlushAllocationFacts(ctx, facts) }()
	select {
	case <-captured:
	case err := <-done:
		t.Fatalf("old flush returned before ready: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("old flush did not reach its barrier")
	}
	wait(h.now.Add(time.Second), 30*time.Millisecond)
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if delta := facts.ForAttempt(2, allocationScope, sel.AllocationPath()); len(delta.Waits) != 1 || delta.Waits[0].ElapsedMS != 50 {
		t.Fatalf("older flush acknowledged newer wait: %+v", delta.Waits)
	}
	storeDetail, err := h.st.ReadHistoryDetail(ctx, sel.RequestID)
	if err != nil || len(storeDetail.Attempts) != 1 || storeDetail.Allocation == nil || len(storeDetail.Allocation.Waits) != 1 || storeDetail.Allocation.Waits[0].ElapsedMS != 20 {
		t.Fatalf("parked wait counted as a send or lost: %+v, %v", storeDetail, err)
	}
	t16Attempt(t, h, sel, "b")
	if delta := facts.ForAttempt(3, allocationScope, sel.AllocationPath()); len(delta.Waits) != 0 {
		t.Fatalf("durable attempt did not acknowledge the wait: %+v", delta.Waits)
	}
	record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 2 || len(record.Waits) != 1 || record.Waits[0].ElapsedMS != 50 {
		t.Fatalf("wait was duplicated or lost by the next attempt: %+v, %v", record, err)
	}
}

func t16ConfigDocument() credentials.RouterDocument {
	doc := allocationConfigDocument()
	doc.Groups = append(doc.Groups, routepolicy.Group{
		ID: "slot", Name: "Slot", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "a"}, {Group: "inner"}},
	})
	doc.Links = append(doc.Links,
		credentials.RouterLink{ID: "slotep", Model: "m1", Models: []string{"m1"}, Attempts: 2, Route: []routepolicy.Card{{Group: "slot"}}},
		credentials.RouterLink{ID: "legacy", Model: "m1", Models: []string{"m1"}, Attempts: 1, Route: []routepolicy.Card{{Provider: "a"}}},
	)
	return doc
}

func t16ConfigAttempt(t *testing.T, h *allocationConfigHarness, sel *RequestSelection, provider string) *AttemptLease {
	t.Helper()
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, provider)
	if err != nil {
		t.Fatalf("begin %s attempt: %v", provider, err)
	}
	lease.End()
	return lease
}

func t16ConfigOutcome(h *allocationConfigHarness, sel *RequestSelection, number int64, status, commit, code string) store.AttemptOutcome {
	out := store.AttemptOutcome{
		RequestID: sel.RequestID, Number: number, FinishedAtMS: h.now.Add(25 * time.Millisecond).UnixMilli(),
		Status: status, CommitState: commit, DispatchStarted: t16Bool(true),
	}
	if code != "" {
		out.ErrorCode = t16String(code)
	}
	return out
}

// t16ConfigLateEntryB commits the slot->a start, fails its first real attempt
// and late-enters slot->inner->b, leaving the next attempt number free.
func t16ConfigLateEntryB(t *testing.T, h *allocationConfigHarness, hash string) (*RequestSelection, store.AttemptOutcome) {
	t.Helper()
	ctx := context.Background()
	initial, err := h.r.PrepareAllocation(ctx, "slotep", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("prepare allocation: %v", err)
	}
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
	finishTicket(t, ticket)
	if err != nil {
		t.Fatalf("commit allocation: %v", err)
	}
	first := t16ConfigAttempt(t, h, sel, "a")
	firstOut := t16ConfigOutcome(h, sel, first.Number, "failed", "no", "upstream_503")
	if err := h.r.FinishAttempt(ctx, firstOut); err != nil {
		t.Fatalf("finish first attempt: %v", err)
	}
	entry, err := h.r.PrepareAllocationEntry(ctx, sel)
	if err != nil {
		t.Fatalf("prepare entry: %v", err)
	}
	proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
	if _, _, err := h.r.CommitAllocation(ctx, entry, proposal); err != nil {
		t.Fatalf("commit entry: %v", err)
	}
	return sel, firstOut
}

func t16ConfigCompleteB(t *testing.T, h *allocationConfigHarness, sel *RequestSelection) (store.AttemptOutcome, string) {
	t.Helper()
	lease := t16ConfigAttempt(t, h, sel, "b")
	out := t16ConfigOutcome(h, sel, lease.Number, "completed", "yes", "")
	if err := h.r.FinishAttempt(context.Background(), out); err != nil {
		t.Fatalf("finish b: %v", err)
	}
	return out, lease.Route.UpstreamModel
}

func t16ChangedProviderBaseURL(doc credentials.RouterDocument) credentials.RouterDocument {
	for i := range doc.Providers {
		if doc.Providers[i].ID == "b" {
			doc.Providers[i].BaseURL = "https://changed.example.invalid/b/v1"
		}
	}
	return doc
}

func t16FailFinalizeDB(t *testing.T, db *sql.DB, r *Router, job *PendingFinalization) {
	t.Helper()
	if _, err := db.Exec(`CREATE TRIGGER t16_fail_finalize_target BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err := r.RetryFinalizeFailover(context.Background(), job); err == nil {
		t.Fatal("finalization write unexpectedly succeeded")
	}
	if _, err := db.Exec(`DROP TRIGGER t16_fail_finalize_target`); err != nil {
		t.Fatal(err)
	}
}

func t16AssertNoRebind(t *testing.T, h *allocationConfigHarness, hash string) {
	t.Helper()
	state, err := h.st.LoadAllocationState(context.Background(), hash, "slotep")
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range state.Bindings {
		if binding.GroupID == "slot" &&
			(binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || binding.BindingRevision != 1) {
			t.Fatalf("outer slot binding moved: %+v", binding)
		}
	}
	binding, err := h.st.LoadTurnBinding(context.Background(), hash, "slotep")
	if err != nil || binding.ProviderID != "a" {
		t.Fatalf("session binding = %+v, %v", binding, err)
	}
	if state.Continuation == nil || len(state.Continuation.Nodes) != 1 ||
		state.Continuation.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("continuation = %+v", state.Continuation)
	}
}

func t16AssertRebound(t *testing.T, h *allocationConfigHarness, hash string) {
	t.Helper()
	state, err := h.st.LoadAllocationState(context.Background(), hash, "slotep")
	if err != nil {
		t.Fatal(err)
	}
	byGroup := map[string]store.AllocationStep{}
	for _, binding := range state.Bindings {
		byGroup[binding.GroupID] = binding
	}
	if got := byGroup["slot"]; got.Member != (store.AllocationMember{Kind: "group", ID: "inner"}) || got.BindingRevision != 2 {
		t.Fatalf("slot binding = %+v", got)
	}
	if got := byGroup["inner"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
		t.Fatalf("inner binding = %+v", got)
	}
	binding, err := h.st.LoadTurnBinding(context.Background(), hash, "slotep")
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("session binding = %+v, %v", binding, err)
	}
}

func t16AssertTerminalHistory(t *testing.T, h *allocationConfigHarness, sel *RequestSelection, status string) {
	t.Helper()
	request, err := h.st.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil || request.Status != status || request.EffectiveProvider == nil || *request.EffectiveProvider != "b" {
		t.Fatalf("terminal request = %+v, %v", request, err)
	}
	attempts, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil || len(attempts) != 2 || attempts[1].Provider != "b" || attempts[1].Status != status {
		t.Fatalf("terminal attempts = %+v, %v", attempts, err)
	}
}

func TestAllocationFinalizeTargetIdentity(t *testing.T) {
	ctx := context.Background()
	t.Run("base url change before prepare keeps history without rebinding", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("a", 64))
		hash := strings.Repeat("a1", 32)
		sel, _ := t16ConfigLateEntryB(t, h, hash)
		second, upstream := t16ConfigCompleteB(t, h, sel)
		h.r.End(sel, h.now, nil, false)
		h.put(t, t16ChangedProviderBaseURL(t16ConfigDocument()))
		if h.r.AttemptTargetAllowed(sel, "b") {
			t.Fatal("changed target still passed AttemptTargetAllowed")
		}
		f := t16Finalization(sel, second, "b", upstream, "completed", "yes", "")
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil || job == nil || job.target == nil || !job.target.valid ||
			job.target.route.BaseURL != "https://fake.invalid/b/v1" {
			t.Fatalf("target proof = %+v, job=%+v, err=%v", job, job, err)
		}
		if job.final.Allocation == nil {
			t.Fatal("successful terminal did not keep its frozen allocation proposal")
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("terminal write: %v", err)
		}
		t16AssertTerminalHistory(t, h, sel, "completed")
		t16AssertNoRebind(t, h, hash)
		if state, err := h.st.LoadAllocationState(ctx, hash, "slotep"); err != nil || state.Continuation == nil ||
			state.Continuation.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("continuation after changed target = %+v, %v", state, err)
		}
		live := t16Observation(t, h.r, hash, "slotep")
		if live.ProviderID == "b" || live.ResultAccount == "b" {
			t.Fatalf("changed target was published as the current success: %+v", live)
		}
	})

	t.Run("target change during pending retry keeps history without rebinding", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("b", 64))
		hash := strings.Repeat("b1", 32)
		sel, _ := t16ConfigLateEntryB(t, h, hash)
		second, upstream := t16ConfigCompleteB(t, h, sel)
		h.r.End(sel, h.now, nil, false)
		f := t16Finalization(sel, second, "b", upstream, "completed", "yes", "")
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil || job == nil || job.target == nil || !job.target.valid {
			t.Fatalf("prepare job = %+v, %v", job, err)
		}
		h.r.RetainFinalizePending(job)
		t16FailFinalizeDB(t, h.db, h.r, job)
		h.put(t, t16ChangedProviderBaseURL(t16ConfigDocument()))
		if h.r.AttemptTargetAllowed(sel, "b") {
			t.Fatal("pending retry still authorized the changed target")
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("pending retry: %v", err)
		}
		t16AssertTerminalHistory(t, h, sel, "completed")
		t16AssertNoRebind(t, h, hash)
		next, _, err := h.r.Begin(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now.Add(time.Second))
		if err != nil {
			t.Fatalf("pending barrier did not clear: %v", err)
		}
		h.r.End(next, h.now, nil, false)
	})

	t.Run("unchanged target still rebinds", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("c", 64))
		hash := strings.Repeat("c1", 32)
		sel, _ := t16ConfigLateEntryB(t, h, hash)
		second, upstream := t16ConfigCompleteB(t, h, sel)
		h.r.End(sel, h.now, nil, false)
		if !h.r.AttemptTargetAllowed(sel, "b") {
			t.Fatal("unchanged target was fenced")
		}
		f := t16Finalization(sel, second, "b", upstream, "completed", "yes", "")
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil || job == nil || job.target == nil || !job.target.valid {
			t.Fatalf("prepare job = %+v, %v", job, err)
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("terminal write: %v", err)
		}
		t16AssertTerminalHistory(t, h, sel, "completed")
		t16AssertRebound(t, h, hash)
	})
}

// The pause is after the production session precheck, before BEGIN IMMEDIATE.
// A real PutConfig must finish before the old terminal transaction starts.
func TestAllocationFinalizePublicationFirst(t *testing.T) {
	ctx := context.Background()
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("a", 64))
	hash := strings.Repeat("a2", 32)
	sel, _ := t16ConfigLateEntryB(t, h, hash)
	out, upstream := t16ConfigCompleteB(t, h, sel)
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	f, valid := h.r.prepareAllocationFinalization(job)
	if !valid || !f.MoveBinding {
		t.Fatal("precheck did not authorize the original target")
	}
	frozen, _ := json.Marshal(job.final)
	h.mustPut(t, t16ChangedProviderBaseURL(t16ConfigDocument()))
	if request, err := h.st.LoadTurnRequest(ctx, sel.RequestID); err != nil || request.Status != "inflight" {
		t.Fatalf("publication settled the old request: %+v, %v", request, err)
	}
	result, err := h.st.FinalizeFailover(ctx, f)
	if err != nil || result.Owner || result.Moved {
		t.Fatalf("publication-first terminal = %+v, %v; want history only", result, err)
	}
	t16AssertNoRebind(t, h, hash)
	t16AssertTerminalHistory(t, h, sel, "completed")
	record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || record == nil || record.State != "invalidated" || record.Reason != "target_removed" {
		t.Fatalf("invalidated terminal = %+v, %v", record, err)
	}
	// Target restoration must never turn an already-invalidated terminal into
	// a delayed successful rebind or a successful live observation.
	h.mustPut(t, t16ConfigDocument())
	h.r.RetainFinalizePending(job)
	if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
		t.Fatal(err)
	}
	t16AssertNoRebind(t, h, hash)
	live := t16Observation(t, h.r, hash, "slotep")
	if live.ProviderID == "b" || live.ResultAccount == "b" || job.state.pendingCount.Load() != 0 {
		t.Fatalf("invalidated retry published success or retained barrier: %+v", live)
	}
	after, _ := json.Marshal(job.final)
	if !bytes.Equal(frozen, after) {
		t.Fatal("guard downgrade mutated the frozen terminal")
	}
	sum := sha256.Sum256(frozen)
	request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
	if err != nil || request.FinalizationHash == nil || *request.FinalizationHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("guard changed canonical digest: %+v, %v", request, err)
	}
}

func TestAllocationFinalizeWriterOrdersPublication(t *testing.T) {
	ctx := context.Background()
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("b", 64))
	hash := strings.Repeat("b2", 32)
	sel, _ := t16ConfigLateEntryB(t, h, hash)
	out, upstream := t16ConfigCompleteB(t, h, sel)
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := h.r.prepareAllocationFinalization(job)
	guard := f.AllocationTargetGuard
	checked, release := make(chan bool, 1), make(chan struct{})
	f.AllocationTargetGuard = func(rev string) bool {
		allowed := guard(rev)
		checked <- allowed
		<-release
		return allowed
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	finalDone := make(chan error, 1)
	go func() {
		result, err := h.st.FinalizeFailover(ctx, f)
		if err == nil && (!result.Owner || !result.Moved) {
			err = errors.New("final-first lost its binding")
		}
		finalDone <- err
	}()
	if !mutAwait(t, checked, "writer target proof") {
		t.Fatal("original target proof failed")
	}
	// A separate raw connection proves this is SQLite's writer reservation,
	// not merely serialization by Store's Go connection pool.
	probe, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := probe.ExecContext(ctx, "BEGIN IMMEDIATE"); err == nil {
		_, _ = probe.ExecContext(ctx, "ROLLBACK")
		t.Fatal("target guard did not own SQLite's writer reservation")
	}
	if !job.state.mu.TryLock() {
		t.Fatal("terminal writer retained session lock")
	}
	job.state.mu.Unlock()
	if !job.facts.mu.TryLock() {
		t.Fatal("terminal writer retained facts lock")
	}
	job.facts.mu.Unlock()
	// PutConfig's first Resolve must wait on this same SQLite writer before
	// it can Stage/save/Resolve and install the new runtime/ready pair.
	resolving := make(chan struct{}, 1)
	resolve := h.r.resolveAllocationRules
	h.r.resolveAllocationRules = func(ctx context.Context, disk string, rules []routepolicy.RuleIdentity) ([]store.AllocationEpoch, error) {
		select {
		case resolving <- struct{}{}:
		default:
		}
		return resolve(ctx, disk, rules)
	}
	before := h.r.runtime.Load()
	putDone := make(chan error, 1)
	go func() {
		_, err := h.put(t, t16ChangedProviderBaseURL(t16ConfigDocument()))
		putDone <- err
	}()
	mutAwait(t, resolving, "production Resolve")
	if h.r.runtime.Load() != before || h.r.allocation.Load().phase != AllocationPublicationPending {
		t.Fatal("publication installed runtime before its writer transaction")
	}
	select {
	case err := <-putDone:
		t.Fatalf("publication bypassed terminal writer: %v", err)
	default:
	}
	if !h.r.runtime.DecisionRW.TryLock() {
		t.Fatal("terminal writer retained DecisionRW")
	}
	h.r.runtime.DecisionRW.Unlock()
	close(release)
	if err := mutAwait(t, finalDone, "terminal commit"); err != nil {
		t.Fatal(err)
	}
	if err := mutAwait(t, putDone, "publication commit"); err != nil {
		t.Fatal(err)
	}
	t16AssertRebound(t, h, hash)
	t16AssertTerminalHistory(t, h, sel, "completed")
	record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
	if err != nil || record == nil || record.State != "bound" || record.Path.Nodes[0].BindingRevision != 2 {
		t.Fatalf("later publication revoked final-first history: %+v, %v", record, err)
	}
}

func TestAllocationFinalizeUnrelatedPublication(t *testing.T) {
	for _, kind := range []string{"rename", "limits", "ttl"} {
		t.Run(kind, func(t *testing.T) {
			h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("c", 64))
			hash := strings.Repeat("c2", 32)
			sel, _ := t16ConfigLateEntryB(t, h, hash)
			out, upstream := t16ConfigCompleteB(t, h, sel)
			h.r.End(sel, h.now, nil, false)
			job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
			if err != nil {
				t.Fatal(err)
			}
			doc := t16ConfigDocument()
			switch kind {
			case "rename":
				doc.Groups[0].Name = "Renamed"
			case "limits":
				doc.Models[0].ContextLimit++
			case "ttl":
				ttl := 123
				doc.Providers[1].CacheTTLSeconds = &ttl
			}
			oldDisk := h.r.allocation.Load().diskRevision
			h.mustPut(t, doc)
			if oldDisk == h.r.allocation.Load().diskRevision {
				t.Fatal("test did not publish changed bytes")
			}
			if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
				t.Fatal(err)
			}
			t16AssertRebound(t, h, hash)
		})
	}
}

func TestAllocationFinalizeGuardIdentityFields(t *testing.T) {
	cases := []struct {
		name   string
		change func(*configured.GraphInput)
	}{
		{"base", func(in *configured.GraphInput) { in.Providers[1].BaseURL = "https://changed.invalid/v1" }},
		{"api", func(in *configured.GraphInput) { in.Providers[1].API = "anthropic-messages" }},
		{"wire_model", func(in *configured.GraphInput) {
			m := in.Providers[1].Models["m1"]
			m.WireModel = "changed"
			in.Providers[1].Models["m1"] = m
		}},
		{"credential_reference", func(in *configured.GraphInput) { in.Providers[1].Credential.Env = "CHANGED_SYNTHETIC_REF" }},
		{"credential_digest", func(in *configured.GraphInput) { in.Providers[1].CredentialDigest = "changed-digest" }},
		{"headers", func(in *configured.GraphInput) { in.Providers[1].Headers = map[string]string{"X-Test": "changed"} }},
		{"public_model_unavailable", func(in *configured.GraphInput) { delete(in.Providers[1].Models, "m1") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdmissionHarness(t, nil)
			hash := strings.Repeat("d2", 32)
			sel, _ := t16LateEntry(t, h, hash)
			lease := t16Attempt(t, h, sel, "b")
			out := t16Outcome(t, h, sel, lease.Number, "completed", "yes", "")
			job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", lease.Route.UpstreamModel, "completed", "yes", ""), nil)
			if err != nil {
				t.Fatal(err)
			}
			f, _ := h.r.prepareAllocationFinalization(job)
			in := admissionGraphInput(nil)
			tc.change(&in)
			graph, err := configured.CompileGraph(in)
			if err != nil {
				t.Fatal(err)
			}
			view, err := configured.NewView(graph, nil, strings.Repeat("f", 64))
			if err != nil {
				t.Fatal(err)
			}
			h.r.runtime.publishCandidate(view)
			result, err := h.st.FinalizeFailover(context.Background(), f)
			if err != nil || result.Moved || result.Owner {
				t.Fatalf("changed %s authorized a binding: %+v, %v", tc.name, result, err)
			}
			record, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
			if err != nil || record == nil || record.State != "invalidated" || record.Path.Nodes[0].Member.ID != "a" {
				t.Fatalf("changed %s terminal = %+v, %v", tc.name, record, err)
			}
		})
	}
}

func TestAllocationFinalizeGuardFailClosed(t *testing.T) {
	for _, kind := range []string{"no_proof", "wrong_provider", "pending", "unavailable", "disk_mismatch", "all_removed", "new_router"} {
		t.Run(kind, func(t *testing.T) {
			h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("d", 64))
			hash := strings.Repeat("e2", 32)
			sel, _ := t16ConfigLateEntryB(t, h, hash)
			out, upstream := t16ConfigCompleteB(t, h, sel)
			h.r.End(sel, h.now, nil, false)
			job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "no_proof":
				job.target = nil
			case "wrong_provider":
				job.target.route.ProviderID = "a"
			case "pending":
				h.r.storeAllocationPublication(AllocationPublicationPending, h.r.allocation.Load().diskRevision, nil)
			case "unavailable":
				h.r.allocation.Store(nil)
			case "disk_mismatch":
				h.r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("0", 64), nil)
			case "all_removed":
				doc := t16ConfigDocument()
				for i := range doc.Groups {
					if doc.Groups[i].Kind == routepolicy.KindAllocation {
						doc.Groups[i].Kind, doc.Groups[i].Mode = routepolicy.KindFailover, ""
					}
				}
				h.mustPut(t, doc)
				// This later legacy-only PUT has no allocation journal at all.
				doc.Models[0].Name = "Legacy publication"
				h.mustPut(t, doc)
			case "new_router":
				// The prepared job belongs to the old Router, whose view stays
				// unchanged; a retry must bind its proof to the current Router.
				old := h.r
				h.r = h.newRouter(t, old.runtime.Load())
				h.mustPut(t, t16ChangedProviderBaseURL(t16ConfigDocument()))
			}
			h.r.RetainFinalizePending(job)
			if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
				t.Fatal(err)
			}
			t16AssertTerminalHistory(t, h, sel, "completed")
			t16AssertNoRebind(t, h, hash)
			if job.state.pendingCount.Load() != 0 || sel.AllocationFacts().Snapshot().State != "invalidated" {
				t.Fatal("invalidated terminal did not settle the pending barrier")
			}
		})
	}
}

func TestAllocationFinalizePostLoadRetry(t *testing.T) {
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("f", 64))
	hash := strings.Repeat("f2", 32)
	sel, _ := t16ConfigLateEntryB(t, h, hash)
	out, upstream := t16ConfigCompleteB(t, h, sel)
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.r.afterFinalizeStore = cancel
	if err := h.r.RetryFinalizeFailover(ctx, job); err == nil {
		t.Fatal("canceled post-commit read unexpectedly succeeded")
	}
	t16AssertRebound(t, h, hash)
	h.r.afterFinalizeStore = nil
	if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if job.state.pendingCount.Load() != 0 || sel.AllocationFacts().Snapshot().State != "bound" {
		t.Fatal("post-load retry did not recover the durable terminal")
	}
}

func TestAllocationFinalizeGuardNoLockedIO(t *testing.T) {
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("a", 64))
	sel, _ := t16ConfigLateEntryB(t, h, strings.Repeat("a3", 32))
	out, upstream := t16ConfigCompleteB(t, h, sel)
	job, err := h.r.PrepareFinalizeFailover(sel, t16Finalization(sel, out, "b", upstream, "completed", "yes", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := h.r.prepareAllocationFinalization(job)
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		t.Error("target proof performed credential I/O")
		return "", errors.New("unexpected I/O")
	}
	h.r.runtime.DecisionRW.Lock()
	defer h.r.runtime.DecisionRW.Unlock()
	job.state.mu.Lock()
	defer job.state.mu.Unlock()
	job.facts.mu.Lock()
	defer job.facts.mu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- f.AllocationTargetGuard(h.r.allocation.Load().diskRevision) }()
	if !mutAwait(t, done, "lock-free guard") {
		t.Fatal("same target was rejected")
	}
}

type t16BeginResult struct {
	lease *AttemptLease
	err   error
}

func t16BeginAttemptAtGuard(t *testing.T, r *Router, sel *RequestSelection, provider string, atGuard chan<- struct{}, release <-chan struct{}) <-chan t16BeginResult {
	t.Helper()
	done := make(chan t16BeginResult, 1)
	go func() {
		lease, _, err := r.BeginAttempt(context.Background(), sel, provider, func(configured.Route, string, uint64) error {
			atGuard <- struct{}{}
			<-release
			return nil
		})
		done <- t16BeginResult{lease: lease, err: err}
	}()
	return done
}

func t16BlockSQLiteWriter(t *testing.T, h *allocationConfigHarness) *sql.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	return conn
}

func t16ReleaseSQLiteWriter(t *testing.T, conn *sql.Conn) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestAllocationBeginAttemptNoLockedIO(t *testing.T) {
	ctx := context.Background()

	t.Run("blocked writer releases decision and session locks", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("d", 64))
		hash := strings.Repeat("d1", 32)
		sel, _ := t16ConfigLateEntryB(t, h, hash)
		old, _, err := h.r.Begin(ctx, "legacy", strings.Repeat("d2", 32), hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatal(err)
		}
		writer := t16BlockSQLiteWriter(t, h)
		released := false
		defer func() {
			if !released {
				t16ReleaseSQLiteWriter(t, writer)
			}
		}()
		atGuard, releaseGuard := make(chan struct{}), make(chan struct{})
		done := t16BeginAttemptAtGuard(t, h.r, sel, "b", atGuard, releaseGuard)
		<-atGuard
		close(releaseGuard)
		time.Sleep(20 * time.Millisecond)

		published := make(chan struct{})
		go func() {
			h.r.runtime.DecisionRW.Lock()
			h.r.runtime.DecisionRW.Unlock()
			close(published)
		}()
		ended := make(chan struct{})
		go func() {
			h.r.End(old, h.now, nil, false)
			close(ended)
		}()
		for name, signal := range map[string]<-chan struct{}{"decision publication": published, "prior End": ended} {
			select {
			case <-signal:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s blocked behind the SQLite writer", name)
			}
		}
		t16ReleaseSQLiteWriter(t, writer)
		released = true
		result := <-done
		if result.err != nil || result.lease == nil || result.lease.Number != 2 {
			t.Fatalf("begin after writer release = %+v", result)
		}
		result.lease.End()
		if attempts, err := h.st.ReadAttempts(ctx, sel.RequestID); err != nil || len(attempts) != 2 || attempts[1].Status != "inflight" {
			t.Fatalf("durable attempts = %+v, %v", attempts, err)
		}
		if facts := sel.AllocationFacts().Snapshot(); len(facts.Attempts) != 2 {
			t.Fatalf("accepted facts = %+v", facts.Attempts)
		}
	})

	t.Run("target change during the store fails closed after honest history", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("e", 64))
		hash := strings.Repeat("e1", 32)
		sel, firstOut := t16ConfigLateEntryB(t, h, hash)
		writer := t16BlockSQLiteWriter(t, h)
		atGuard, releaseGuard := make(chan struct{}), make(chan struct{})
		done := t16BeginAttemptAtGuard(t, h.r, sel, "b", atGuard, releaseGuard)
		<-atGuard
		close(releaseGuard)
		time.Sleep(20 * time.Millisecond)

		changed, err := c2Compile(h.path, t16ChangedProviderBaseURL(t16ConfigDocument()), strings.Repeat("e", 64))
		if err != nil {
			t.Fatal(err)
		}
		published := make(chan struct{})
		go func() {
			h.r.runtime.publishCandidate(changed)
			close(published)
		}()
		select {
		case <-published:
		case <-time.After(2 * time.Second):
			t.Fatal("decision publication blocked behind BeginAttempt's store wait")
		}
		t16ReleaseSQLiteWriter(t, writer)
		result := <-done
		if result.lease != nil || result.err == nil {
			t.Fatalf("changed target returned a lease: %+v", result)
		}
		var se *Error
		if !errors.As(result.err, &se) || se.Code != CodeConfigConflict {
			t.Fatalf("begin error = %v, want %s", result.err, CodeConfigConflict)
		}
		attempts, err := h.st.ReadAttempts(ctx, sel.RequestID)
		if err != nil || len(attempts) != 2 {
			t.Fatalf("attempts = %+v, %v", attempts, err)
		}
		if attempts[1].Status != "failed" || attempts[1].DispatchStarted == nil || *attempts[1].DispatchStarted {
			t.Fatalf("unsent attempt was not honestly recorded: %+v", attempts[1])
		}
		if facts := sel.AllocationFacts().Snapshot(); len(facts.Attempts) != 2 {
			t.Fatalf("accepted facts = %+v", facts.Attempts)
		}
		finished := h.now.Add(time.Second).UnixMilli()
		code := "config_changed"
		f := store.FailoverFinalization{
			Completion: store.Completion{
				RequestID: sel.RequestID, FinishedAtMS: &finished, Status: "failed", CommitState: "no",
				ErrorCode: &code, DispatchStarted: t16Bool(false),
			},
			FinalAttempt: &firstOut, State: "failed",
		}
		if _, err := h.r.FinalizeFailover(ctx, sel, f, nil); err != nil {
			t.Fatalf("terminal reconciliation: %v", err)
		}
		h.r.End(sel, h.now, nil, true)
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "failed" || request.AttemptCount != 2 || request.EffectiveProvider != nil {
			t.Fatalf("terminal request = %+v, %v", request, err)
		}
		attempts, err = h.st.ReadAttempts(ctx, sel.RequestID)
		if err != nil || len(attempts) != 2 || attempts[1].Status != "failed" || attempts[1].DispatchStarted == nil || *attempts[1].DispatchStarted {
			t.Fatalf("terminal attempts = %+v, %v", attempts, err)
		}
		t16AssertNoRebind(t, h, hash)
		next, _, err := h.r.Begin(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now.Add(time.Second))
		if err != nil {
			t.Fatalf("failed close left a permanent barrier: %v", err)
		}
		h.r.End(next, h.now, nil, false)
	})

	t.Run("valid target still succeeds after the writer releases", func(t *testing.T) {
		h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("f", 64))
		hash := strings.Repeat("f1", 32)
		sel, _ := t16ConfigLateEntryB(t, h, hash)
		writer := t16BlockSQLiteWriter(t, h)
		atGuard, releaseGuard := make(chan struct{}), make(chan struct{})
		done := t16BeginAttemptAtGuard(t, h.r, sel, "b", atGuard, releaseGuard)
		<-atGuard
		close(releaseGuard)
		time.Sleep(20 * time.Millisecond)
		published := make(chan struct{})
		go func() {
			h.r.runtime.DecisionRW.Lock()
			h.r.runtime.DecisionRW.Unlock()
			close(published)
		}()
		select {
		case <-published:
		case <-time.After(2 * time.Second):
			t.Fatal("decision lock was held across the store wait")
		}
		t16ReleaseSQLiteWriter(t, writer)
		result := <-done
		if result.err != nil || result.lease == nil || result.lease.Number != 2 {
			t.Fatalf("valid begin = %+v", result)
		}
		result.lease.End()
		out := t16ConfigOutcome(h, sel, result.lease.Number, "completed", "yes", "")
		if err := h.r.FinishAttempt(ctx, out); err != nil {
			t.Fatal(err)
		}
		h.r.End(sel, h.now, nil, false)
		f := t16Finalization(sel, out, "b", result.lease.Route.UpstreamModel, "completed", "yes", "")
		job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatalf("valid terminal: %v", err)
		}
		t16AssertRebound(t, h, hash)
	})
}
