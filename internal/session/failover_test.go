package session

import (
	"context"
	"encoding/json"
	"errors"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
	"reflect"
	"strings"
	"testing"
	"time"
)

func failoverHarness(t *testing.T) *configHarness {
	return failoverHarnessTTL(t, nil)
}
func beginFailover(t *testing.T, h *configHarness) *RequestSelection {
	t.Helper()
	sel, key, e := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
	if e != nil || key != "fake-a" || !sel.FailoverEnabled() {
		t.Fatal("attempt-path Begin", key, e)
	}
	return sel
}
func TestAttemptLeaseCountersExactlyOnceAndNoSelectionMutation(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	before, _ := h.r.CurrentSelection("build")
	if h.r.runtime.InflightRequestsLocked() != 1 || h.r.runtime.accountCounter("a").Load() != 0 {
		t.Fatal("logical/provider counts conflated")
	}
	lease, key, e := h.r.BeginAttempt(context.Background(), sel, "b")
	if e != nil || key != "fake-b" || lease.Number != 1 || h.r.runtime.accountCounter("b").Load() != 1 {
		t.Fatal(lease, e)
	}
	copy := *lease
	copy.End()
	lease.End()
	if h.r.runtime.accountCounter("b").Load() != 0 || h.r.runtime.InflightRequestsLocked() != 1 {
		t.Fatal("lease released logical or twice")
	}
	after, _ := h.r.CurrentSelection("build")
	if before != after {
		t.Fatal("attempt changed global selection")
	}
	h.r.End(sel, h.now, nil, true)
	h.r.End(sel, h.now, nil, true)
	if h.r.runtime.InflightRequestsLocked() != 0 {
		t.Fatal("logical counter leak")
	}
}
func TestContinuationStartsAtBoundProvider(t *testing.T) {
	h := failoverHarness(t)
	first := h.begin(t, "user")
	h.r.End(first, h.now, nil, false)
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	next, _, err := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(next, h.now, nil, false)
	if next.Route.ProviderID != "a" || next.Decision != "turn_continuation" || !reflect.DeepEqual(next.FailoverCandidates(), []string{"a", "b"}) {
		t.Fatalf("continuation start: route=%s decision=%s candidates=%v", next.Route.ProviderID, next.Decision, next.FailoverCandidates())
	}
}

func TestCandidatesFrozenAcrossPinAndScheduleChange(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	before := sel.FailoverCandidates()
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	schedules := []routepolicy.Schedule{{ID: "later", Name: "Later", Timezone: "UTC", When: targetgroup.Condition{Weekday: []int{1}}}}
	doc := c2Document()
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	if _, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &schedules}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sel.FailoverCandidates(), before) {
		t.Fatalf("pin/schedule change rewrote the frozen candidates: %v -> %v", before, sel.FailoverCandidates())
	}
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatalf("frozen attempt stopped by later publication: %v", err)
	}
	lease.End()
	h.r.End(sel, h.now, nil, true)
}

func TestRecordCapacitySkipUsesStoreReason(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	defer h.r.End(sel, h.now, nil, true)
	retryAt := h.now.Add(time.Minute)
	if err := h.r.RecordCapacitySkip(context.Background(), sel, "b", &retryAt); err != nil {
		t.Fatal(err)
	}
	row, err := h.st.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	var skips []store.FailoverSkip
	if err := json.Unmarshal([]byte(row.FailoverSkips), &skips); err != nil || len(skips) != 1 {
		t.Fatalf("capacity skip row: %+v err=%v", skips, err)
	}
	if skips[0].Provider != "b" || skips[0].Reason != store.SkipReasonCapacity || skips[0].RetryAtMS == nil || *skips[0].RetryAtMS != retryAt.UTC().UnixMilli() {
		t.Fatalf("capacity skip: %+v", skips[0])
	}
}

func TestFinalizeFailoverRebindsSession(t *testing.T) {
	h := failoverHarness(t)
	first := bindFailoverBackup(t, h)
	binding, err := h.st.LoadTurnBinding(context.Background(), first.SessionHMAC, "build")
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("binding=%+v err=%v", binding, err)
	}
	next, _, err := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(next, h.now, nil, false)
	if next.Route.ProviderID != "b" || next.Decision != "turn_continuation" {
		t.Fatalf("rebind lost: route=%s decision=%s", next.Route.ProviderID, next.Decision)
	}
}

// A slow metadata write releases state.mu, so a newer turn can advance nextSeq
// and store its own live observation before the older finalization resumes.
// The older result must not overwrite that; it may publish only when its own
// sequence and cell are still the current ones after the store returns.
func TestOlderFinalizationCannotOverwriteNewerObservationAfterSlowStore(t *testing.T) {
	h := failoverHarness(t)
	old := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, old, "b")
	storeReturned, resume := make(chan struct{}), make(chan struct{})
	h.r.afterFinalizeStore = func() {
		close(storeReturned)
		<-resume
	}
	defer func() {
		h.r.afterFinalizeStore = nil
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := h.r.FinalizeFailover(context.Background(), old, f, nil)
		done <- err
	}()
	<-storeReturned // The older transaction committed; no session lock is held.
	newer := beginFailover(t, h)
	defer h.r.End(newer, h.now, nil, false)
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.r.End(old, h.now, nil, false)
	binding, err := h.st.LoadTurnBinding(context.Background(), old.SessionHMAC, "build")
	if err != nil {
		t.Fatal(err)
	}
	observations := h.r.Observations()
	if len(observations) != 1 {
		t.Fatalf("fixture observations: %+v", observations)
	}
	if observations[0].ProviderID != newer.Route.ProviderID || observations[0].ProviderID != binding.ProviderID {
		t.Fatalf("older finalization overwrote newer live provider observation: observation=%s newer=%s binding=%s", observations[0].ProviderID, newer.Route.ProviderID, binding.ProviderID)
	}
	if observations[0].Inflight != 1 {
		t.Fatalf("newer request's inflight state was erased: %+v", observations[0])
	}
}

func TestFailoverCandidateFrozenAcrossConfigChange(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	doc, readErr := credentials.ReadRouter(h.path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	doc.Models[0].ContextLimit = 2000
	h.update(t, doc)
	lease, _, e := h.r.BeginAttempt(context.Background(), sel, "b")
	if e != nil {
		t.Fatalf("in-flight plan lost after an unrelated publication: %v", e)
	}
	lease.End()
	h.r.End(sel, h.now, nil, true)
}
func TestFailoverSuccessTTLAndNewTurn(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	lease, _, e := h.r.BeginAttempt(context.Background(), sel, "b")
	if e != nil {
		t.Fatal(e)
	}
	lease.End()
	finished := h.now.UnixMilli()
	provider, upstream := "b", lease.Route.UpstreamModel
	out := store.AttemptOutcome{RequestID: sel.RequestID, Number: 1, FinishedAtMS: finished, Status: "completed", CommitState: "yes"}
	pending, e := h.r.FinalizeFailover(context.Background(), sel, store.FailoverFinalization{Completion: store.Completion{RequestID: sel.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used"}, nil)
	if e != nil || pending != nil {
		t.Fatal(e)
	}
	h.r.End(sel, h.now, nil, false)
	binding, e := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "build")
	if e != nil || binding.ProviderID != "b" || binding.LastActivityAtMS != sel.StartedAt.UnixMilli() {
		t.Fatal(binding, e)
	}
	next, _, e := h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if e != nil || next.Route.ProviderID != "b" {
		t.Fatal("continuation not on successful provider", e)
	}
	h.r.End(next, h.now, nil, false)
	fresh := beginFailover(t, h)
	if fresh.Route.ProviderID != "a" {
		t.Fatal("new turn changed selection")
	}
	h.r.End(fresh, h.now, nil, false)
}
func TestFailoverContinuationCredentialRevocationKeepsForcedSwitchAndIOOutsideLock(t *testing.T) {
	h := failoverHarness(t)
	stamp := h.now.UnixMilli()
	hash := strings.Repeat("a", 64)
	if e := h.st.StartTurn(context.Background(), store.TurnStartInput{RequestID: strings.Repeat("f", 32), Binding: store.TurnBinding{SessionHash: hash, EndpointID: "build", ProviderID: "b", ModelID: "m1", CreatedAtMS: stamp, LastActivityAtMS: stamp}, UpstreamModel: "b-one", ConfigRevision: h.r.runtime.Load().Revision(), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: stamp}); e != nil {
		t.Fatal(e)
	}
	h.r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		if !h.r.runtime.DecisionRW.TryLock() {
			t.Error("credential IO held DecisionRW")
		} else {
			h.r.runtime.DecisionRW.Unlock()
		}
		if ref.ProviderID == "b" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "fake-a", nil
	}
	sel, _, e := h.r.Begin(context.Background(), "build", hash, hotRequest(t, "assistant"), h.now)
	if e != nil || sel.Route.ProviderID != "a" || sel.Decision != "forced_switch" {
		t.Fatal("revocation changed old forced-switch semantics", sel, e)
	}
	lease, _, e := h.r.BeginAttempt(context.Background(), sel, "a")
	if e != nil {
		t.Fatal(e)
	}
	lease.End()
	h.r.End(sel, h.now, nil, true)
}

func failoverTerminal(t *testing.T, h *configHarness, sel *RequestSelection, provider string) (store.FailoverFinalization, *AttemptLease) {
	t.Helper()
	lease, _, e := h.r.BeginAttempt(context.Background(), sel, provider)
	if e != nil {
		t.Fatal(e)
	}
	lease.End()
	at := h.now.UnixMilli()
	up := lease.Route.UpstreamModel
	out := store.AttemptOutcome{RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: at, Status: "completed", CommitState: "yes"}
	return store.FailoverFinalization{Completion: store.Completion{RequestID: sel.RequestID, FinishedAtMS: &at, Status: "completed", CommitState: "yes"}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &up, State: "used"}, lease
}
func TestFailoverPendingBarrierBlocksAdmissionAndRetryOnlyMetadata(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, sel, "b")
	if _, e := h.db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); e != nil {
		t.Fatal(e)
	}
	pending, e := h.r.FinalizeFailover(context.Background(), sel, f, nil)
	if e == nil || pending == nil {
		t.Fatal("barrier did not fail")
	}
	h.r.End(sel, h.now, nil, true)
	if _, _, e = h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now); e == nil || !strings.Contains(e.Error(), CodeFinalizePending) {
		t.Fatal("pending admission", e)
	}
	if _, e = h.db.Exec(`DROP TRIGGER fail_terminal`); e != nil {
		t.Fatal(e)
	}
	if e = h.r.RetryFinalizeFailover(context.Background(), pending); e != nil {
		t.Fatal(e)
	}
	if e = h.r.RetryFinalizeFailover(context.Background(), pending); e != nil {
		t.Fatal("exact retry", e)
	}
	binding, e := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "build")
	if e != nil || binding.ProviderID != "b" {
		t.Fatal(binding, e)
	}
	rows, e := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
	next, _, e := h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if e != nil || next.Route.ProviderID != "b" {
		t.Fatal(e)
	}
	h.r.End(next, h.now, nil, false)
}

func TestCommittedFallbackDeadlineRetainsMetadataBarrier(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, sel, "b")
	job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.r.RetainFinalizePending(job)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	retained, err := h.r.FinalizeCommittedOnce(ctx, job)
	if err == nil || !retained {
		t.Fatal("temporary write deadline discarded the successful fallback")
	}
	h.r.End(sel, h.now, nil, false)
	if _, _, err := h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now); err == nil || !strings.Contains(err.Error(), CodeFinalizePending) {
		t.Fatal("expired successful fallback did not keep the session barrier")
	}
	if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	next, _, err := h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if err != nil || next.Route.ProviderID != "b" {
		t.Fatal("metadata-only retry did not restore continuation affinity")
	}
	h.r.End(next, h.now, nil, false)
}

func TestCommittedSameTargetFastRejectionRetriesWithoutBarrier(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, sel, "a")
	f.State = "not_needed"
	job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`CREATE TRIGGER fail_once BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	retained, err := h.r.FinalizeCommittedOnce(context.Background(), job)
	if err == nil || retained {
		t.Fatal("same-target fast rejection was masked or opened a session barrier")
	}
	var storeErr *store.Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("same-target store error was masked as %T: %v", err, err)
	}
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("same-target fast rejection opened a session barrier")
	}
	h.r.End(sel, h.now, nil, false)
	if _, err := h.db.Exec(`DROP TRIGGER fail_once`); err != nil {
		t.Fatal(err)
	}
	if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	row, err := h.st.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil || row.Status != "completed" {
		t.Fatal("same-target metadata retry did not settle")
	}
}
func TestFailoverOlderCompletionCannotMoveNewHead(t *testing.T) {
	h := failoverHarness(t)
	old := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, old, "b")
	newer := beginFailover(t, h)
	if _, e := h.r.FinalizeFailover(context.Background(), old, f, nil); e != nil {
		t.Fatal(e)
	}
	h.r.End(old, h.now, nil, false)
	binding, e := h.st.LoadTurnBinding(context.Background(), old.SessionHMAC, "build")
	if e != nil || binding.ProviderID != "a" {
		t.Fatal("older completion moved new head", binding, e)
	}
	h.r.End(newer, h.now, nil, true)
}
func TestFailoverPendingDoesNotResurrectRemovedProvider(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, sel, "b")
	_, e := h.db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`)
	if e != nil {
		t.Fatal(e)
	}
	pending, e := h.r.FinalizeFailover(context.Background(), sel, f, nil)
	if e == nil {
		t.Fatal("expected failure")
	}
	h.r.End(sel, h.now, nil, true)
	doc, e := credentials.ReadRouter(h.path)
	if e != nil {
		t.Fatal(e)
	}
	doc.Providers = doc.Providers[:1]
	doc.Links[0].Providers = nil
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}}
	doc.Links[0].Attempts = 1
	h.update(t, doc)
	if _, e = h.db.Exec(`DROP TRIGGER fail_terminal`); e != nil {
		t.Fatal(e)
	}
	if e = h.r.RetryFinalizeFailover(context.Background(), pending); e != nil {
		t.Fatal(e)
	}
	binding, e := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "build")
	if e != nil || binding.ProviderID == "b" {
		t.Fatal("resurrected provider", binding, e)
	}
}

func failoverHarnessTTL(t *testing.T, ttl *int) *configHarness {
	t.Helper()
	d := c2Document()
	d.Providers[1].CacheTTLSeconds = ttl
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d.Links[0].Attempts = 2
	return newConfigHarness(t, d)
}

func bindFailoverBackup(t *testing.T, h *configHarness) *RequestSelection {
	t.Helper()
	sel := beginFailover(t, h)
	lease, _, e := h.r.BeginAttempt(context.Background(), sel, "b")
	if e != nil {
		t.Fatal(e)
	}
	lease.End()
	finished := h.now.UnixMilli()
	provider, upstream := "b", lease.Route.UpstreamModel
	out := store.AttemptOutcome{RequestID: sel.RequestID, Number: 1, FinishedAtMS: finished, Status: "completed", CommitState: "yes"}
	pending, e := h.r.FinalizeFailover(context.Background(), sel, store.FailoverFinalization{Completion: store.Completion{RequestID: sel.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used"}, nil)
	if e != nil || pending != nil {
		t.Fatal(e)
	}
	h.r.End(sel, h.now, nil, false)
	binding, e := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "build")
	if e != nil || binding.ProviderID != "b" || binding.LastActivityAtMS != sel.StartedAt.UnixMilli() {
		t.Fatalf("binding fixture: %+v %v", binding, e)
	}
	return sel
}

func TestFailurePolicyContinuationTTLBoundary(t *testing.T) {
	t.Run("default_300_exact_and_plus_one_ms", func(t *testing.T) {
		h := failoverHarness(t)
		first := bindFailoverBackup(t, h)
		boundAt := first.StartedAt
		h.now = boundAt.Add(300 * time.Second)
		next, _, e := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
		if e != nil || next.Route.ProviderID != "b" || next.Decision != "turn_continuation" {
			t.Fatalf("exact TTL did not continue: %+v %v", next, e)
		}
		h.r.End(next, h.now, nil, false)

		expired := failoverHarness(t)
		expiredFirst := bindFailoverBackup(t, expired)
		expired.now = expiredFirst.StartedAt.Add(300*time.Second + time.Millisecond)
		next, _, e = expired.r.Begin(context.Background(), "build", expiredFirst.SessionHMAC, hotRequest(t, "assistant"), expired.now)
		if e != nil || next.Route.ProviderID != "a" || next.Decision != "cache_expired" {
			t.Fatalf("TTL+1ms did not follow selection: %+v %v", next, e)
		}
		expired.r.End(next, expired.now, nil, true)
	})

	t.Run("zero_ttl_follows_selection", func(t *testing.T) {
		zero := 0
		h := failoverHarnessTTL(t, &zero)
		first := bindFailoverBackup(t, h)
		h.now = first.StartedAt
		next, _, e := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
		if e != nil || next.Route.ProviderID != "a" || next.Decision != "cache_expired" {
			t.Fatalf("zero TTL did not follow current selection: %+v %v", next, e)
		}
		h.r.End(next, h.now, nil, true)
	})

	t.Run("changed_model_filters_bound_backups", func(t *testing.T) {
		d := c2Document()
		h := newConfigHarness(t, d)
		first := h.begin(t, "user")
		h.r.End(first, h.now, nil, false)
		d.Links[0].Model = "m2"
		d.Providers[1].Models = d.Providers[1].Models[1:]
		d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		d.Links[0].Attempts = 2
		h.update(t, d)
		next, _, e := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
		if e != nil || next.Route.ModelID != "m1" || !reflect.DeepEqual(next.FailoverCandidates(), []string{"a"}) {
			t.Fatalf("changed model retained incompatible backup: %+v %v", next, e)
		}
		h.r.End(next, h.now, nil, false)
	})
}

func TestReviewNewTurnCredentialIOOutsideDecisionLock(t *testing.T) {
	h := failoverHarness(t)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	reads := 0
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		reads++
		if !h.r.runtime.DecisionRW.TryLock() {
			t.Error("new-turn credential IO holds DecisionRW")
		} else {
			h.r.runtime.DecisionRW.Unlock()
		}
		return "fake-" + ref.ProviderID, nil
	}
	sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	h.r.End(sel, h.now, nil, false)
	if reads == 0 {
		t.Fatal("no credential IO")
	}
}

func TestReviewLiveScheduleBoundaryChangesNextNewTurn(t *testing.T) {
	h := newConfigHarness(t, scheduledDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "a" {
		t.Fatal(row)
	}
	h.now = hotTime.Add(7 * time.Hour)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(sel, h.now, nil, false)
	if sel.Route.ProviderID != "b" {
		t.Fatalf("post-boundary new turn admitted %s (candidates=%v), want b", sel.Route.ProviderID, sel.FailoverCandidates())
	}
}
