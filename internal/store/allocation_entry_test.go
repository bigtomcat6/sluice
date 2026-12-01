package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"sluice/internal/routepolicy"
)

const t10EntryEndpoint = "deepseek"

// t10EntryFixture is one existing allocation request whose first direct send
// was a real, rejected A attempt. The durable observation therefore already
// carries sequence 2, the attempt prefix and a capacity wait.
type t10EntryFixture struct {
	store        *Store
	start        AllocationTurnStart
	commit       AllocationCommit
	outerEpoch   int64
	innerEpoch   int64
	diskRevision string
}

func t10EntryRules() []routepolicy.RuleIdentity {
	return []routepolicy.RuleIdentity{
		t10Rule(t10EntryEndpoint, "outer", "entry-outer"),
		t10Rule(t10EntryEndpoint, "inner", "entry-inner"),
	}
}

func newT10EntryFixture(t *testing.T, request, session string) *t10EntryFixture {
	t.Helper()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	disk := allocationDiskRevision("entry-" + request)
	epochs := t10ResolveRules(t, s, disk, t10EntryRules())
	outer, inner := t10Epoch(t, epochs, t10EntryEndpoint, "outer"), t10Epoch(t, epochs, t10EntryEndpoint, "inner")
	start := t10TurnStart(request, session, t10EntryEndpoint, "a", nil,
		[]AllocationDecision{t10Decision("outer", "provider", "a", outer, 0)},
		t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 1)),
		t10Observation())
	commit := t10MustStart(t, s, start)
	attemptPath := commit.Path
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: start.Turn.RequestID, Number: 1, ProviderID: "a",
		ModelID: start.Turn.Binding.ModelID, UpstreamModel: start.Turn.UpstreamModel,
		ConfigRevision: start.Turn.ConfigRevision, StartedAtMS: start.Turn.StartedAtMS,
		Reason: "initial",
		Allocation: &AllocationRecord{
			Version: 1, Sequence: 2, Scope: "allocation", State: "bound", Reason: "initial",
			Path:     &attemptPath,
			Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: &attemptPath}},
			Waits:    []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
		},
	}); err != nil {
		t.Fatalf("start A attempt: %v", err)
	}
	if err := s.FinishAttempt(context.Background(), AttemptOutcome{
		RequestID: start.Turn.RequestID, Number: 1, FinishedAtMS: fixtureCreatedAtMS + 100,
		Status: "failed", CommitState: "no", ErrorCode: t10StringPtr("upstream_429"),
	}); err != nil {
		t.Fatalf("finish A attempt: %v", err)
	}
	return &t10EntryFixture{
		store: s, start: start, commit: commit,
		outerEpoch: outer, innerEpoch: inner, diskRevision: disk,
	}
}

// t10EntryNestedPath is the real ExecutionNode source of outer[1]=inner and
// inner[0]=provider: the outer member hop is member[1] and the inner group key
// is the actual source-position prefix, not a flattened route/group/group key.
func t10EntryNestedPath(nodes ...AllocationStep) AllocationPath {
	return AllocationPath{
		Source: []routepolicy.Step{
			{Kind: routepolicy.StepRoute, Index: 0},
			{Kind: routepolicy.StepGroup, ID: nodes[0].GroupID},
			{Kind: routepolicy.StepMember, Index: 1},
			{Kind: routepolicy.StepGroup, ID: nodes[1].GroupID},
			{Kind: routepolicy.StepMember, Index: 0},
		},
		Nodes: nodes,
	}
}

func (f *t10EntryFixture) proposal() ([]AllocationDecision, AllocationPath) {
	path := t10EntryNestedPath(
		t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 0),
		t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", f.innerEpoch, 0),
	)
	decisions := []AllocationDecision{
		t10Decision("outer", "group", "inner", f.outerEpoch, 1),
		t10Decision("inner", "provider", "b", f.innerEpoch, 0),
	}
	return decisions, path
}

func (f *t10EntryFixture) actualProposalPath() AllocationPath {
	return t10EntryNestedPath(
		t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 1),
		t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", f.innerEpoch, 1),
	)
}

func (f *t10EntryFixture) proposalObservation(sequence int64) *AllocationRecord {
	path := f.commit.Path
	return &AllocationRecord{
		Version: 1, Sequence: sequence, Scope: "allocation", State: "bound", Reason: "http_failover",
		Path:     &path,
		Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: &path}},
		Waits:    []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
	}
}

func (f *t10EntryFixture) entryStart(decisions []AllocationDecision, path AllocationPath, observation *AllocationRecord) AllocationEntryStart {
	head := f.start.Turn.RequestID
	return AllocationEntryStart{
		RequestID:    head,
		SessionHash:  f.start.Turn.Binding.SessionHash,
		EndpointID:   f.start.Turn.Binding.EndpointID,
		ModelID:      f.start.Turn.Binding.ModelID,
		ExpectedHead: &head,
		Decisions:    decisions,
		Path:         path,
		Observation:  observation,
	}
}

func t10EntryContinuationRaw(t *testing.T, s *Store, hash, endpoint string) string {
	t.Helper()
	var raw string
	err := s.db.QueryRow(`SELECT provider_id||char(0)||model_id||char(0)||head_request_id||char(0)||path_json FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, hash, endpoint).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func t10EntryHead(t *testing.T, s *Store, hash, endpoint string) string {
	t.Helper()
	var head string
	if err := s.db.QueryRow(`SELECT COALESCE(head_request_id,'') FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, hash, endpoint).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}

func t10EntryBindingCount(t *testing.T, s *Store, hash, endpoint, group string) int {
	t.Helper()
	return countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id=?`, hash, endpoint, group)
}

func t10EntryBlockAllocationWrites(t *testing.T, s *Store) {
	t.Helper()
	triggers := []string{
		`CREATE TRIGGER t10e_block_binding_insert BEFORE INSERT ON allocation_bindings BEGIN SELECT RAISE(ABORT,'blocked'); END`,
		`CREATE TRIGGER t10e_block_binding_update BEFORE UPDATE ON allocation_bindings BEGIN SELECT RAISE(ABORT,'blocked'); END`,
		`CREATE TRIGGER t10e_block_binding_delete BEFORE DELETE ON allocation_bindings BEGIN SELECT RAISE(ABORT,'blocked'); END`,
		`CREATE TRIGGER t10e_block_record_insert BEFORE INSERT ON request_allocations BEGIN SELECT RAISE(ABORT,'blocked'); END`,
		`CREATE TRIGGER t10e_block_record_update BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'blocked'); END`,
		`CREATE TRIGGER t10e_block_record_delete BEFORE DELETE ON request_allocations BEGIN SELECT RAISE(ABORT,'blocked'); END`,
	}
	for _, stmt := range triggers {
		mustExec(t, s, stmt)
	}
	t.Cleanup(func() {
		for _, name := range []string{
			"t10e_block_binding_insert", "t10e_block_binding_update", "t10e_block_binding_delete",
			"t10e_block_record_insert", "t10e_block_record_update", "t10e_block_record_delete",
		} {
			_, _ = s.db.Exec(`DROP TRIGGER IF EXISTS ` + name)
		}
	})
}

func TestAllocationEntryExistingRequestAtomic(t *testing.T) {
	ctx := context.Background()

	t.Run("success writes only the missing node and preserves request facts", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-atomic-ok", "entry-atomic-ok-session")
		s := f.store
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))

		beforeRequest, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		beforeBinding, err := s.LoadTurnBinding(ctx, in.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		beforeContinuation := t10EntryContinuationRaw(t, s, in.SessionHash, t10EntryEndpoint)
		beforeHead := t10EntryHead(t, s, in.SessionHash, t10EntryEndpoint)
		beforeAttempts, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil {
			t.Fatal(err)
		}

		got, err := s.EnterAllocationPath(ctx, in)
		if err != nil {
			t.Fatalf("enter allocation path: %v", err)
		}
		wantActual := f.actualProposalPath()
		if !allocationPathEqual(&got.ActualPath, &wantActual) {
			t.Fatalf("actual path = %+v, want %+v", got.ActualPath, wantActual)
		}
		if got.Observation.Path == nil || !allocationPathEqual(got.Observation.Path, &f.commit.Path) {
			t.Fatalf("returned observation path = %+v, want the old confirmed path %+v", got.Observation.Path, f.commit.Path)
		}
		if got.Observation.Sequence != 3 || len(got.Observation.Attempts) != 1 || len(got.Observation.Waits) != 1 {
			t.Fatalf("returned observation lost facts: %+v", got.Observation)
		}

		state, err := s.LoadAllocationState(ctx, in.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		byGroup := map[string]AllocationStep{}
		for _, binding := range state.Bindings {
			byGroup[binding.GroupID] = binding
		}
		if got := byGroup["outer"]; got.Member != (AllocationMember{Kind: "provider", ID: "a"}) || got.BindingRevision != 1 || got.RuleEpoch != f.outerEpoch {
			t.Fatalf("valid outer binding changed: %+v", got)
		}
		if got := byGroup["inner"]; got.Member != (AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 || got.RuleEpoch != f.innerEpoch {
			t.Fatalf("missing inner binding = %+v", got)
		}
		if state.HeadRequestID == nil || *state.HeadRequestID != in.RequestID {
			t.Fatalf("head = %v, want %s", state.HeadRequestID, in.RequestID)
		}
		if !allocationPathEqual(state.Continuation, &f.commit.Path) {
			t.Fatalf("continuation = %+v, want untouched %+v", state.Continuation, f.commit.Path)
		}

		afterRequest, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if afterRequest.Status != "inflight" || afterRequest.StartedAtMS != beforeRequest.StartedAtMS ||
			afterRequest.AttemptCount != beforeRequest.AttemptCount || afterRequest.ProviderID != beforeRequest.ProviderID ||
			afterRequest.ModelID != beforeRequest.ModelID {
			t.Fatalf("request metadata changed: before=%+v after=%+v", beforeRequest, afterRequest)
		}
		afterBinding, err := s.LoadTurnBinding(ctx, in.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		if afterBinding != beforeBinding {
			t.Fatalf("session binding changed: before=%+v after=%+v", beforeBinding, afterBinding)
		}
		if got := t10EntryHead(t, s, in.SessionHash, t10EntryEndpoint); got != beforeHead {
			t.Fatalf("head changed: %q -> %q", beforeHead, got)
		}
		if got := t10EntryContinuationRaw(t, s, in.SessionHash, t10EntryEndpoint); got != beforeContinuation {
			t.Fatalf("continuation changed: %q -> %q", beforeContinuation, got)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE session_hash=? AND endpoint_id=?`, in.SessionHash, t10EntryEndpoint); n != 1 {
			t.Fatalf("session request rows = %d, want 1", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.RequestID); n != 1 {
			t.Fatalf("duplicate request rows = %d", n)
		}
		afterAttempts, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || len(afterAttempts) != len(beforeAttempts) {
			t.Fatalf("attempt prefix changed: %+v, %v", afterAttempts, err)
		}
		if last := afterAttempts[0]; last.Status != "failed" || last.Provider != "a" || last.ErrorCode == nil || *last.ErrorCode != "upstream_429" {
			t.Fatalf("A attempt was rewritten: %+v", last)
		}

		stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || stored == nil || stored.Sequence != 3 || !allocationPathEqual(stored.Path, &f.commit.Path) {
			t.Fatalf("stored observation = %+v, %v", stored, err)
		}
		if len(stored.Attempts) != 1 || stored.Attempts[0].Path == nil || !allocationPathEqual(stored.Attempts[0].Path, &f.commit.Path) {
			t.Fatalf("stored attempt prefix changed: %+v", stored.Attempts)
		}
		if len(stored.Waits) != 1 || stored.Waits[0].ElapsedMS != 25 {
			t.Fatalf("stored waits changed: %+v", stored.Waits)
		}
	})

	t.Run("required head and observation are invalid input", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-required", "entry-required-session")
		decisions, path := f.proposal()
		for name, mutate := range map[string]func(*AllocationEntryStart){
			"missing head":        func(in *AllocationEntryStart) { in.ExpectedHead = nil },
			"missing observation": func(in *AllocationEntryStart) { in.Observation = nil },
		} {
			t.Run(name, func(t *testing.T) {
				in := f.entryStart(decisions, path, f.proposalObservation(3))
				mutate(&in)
				_, err := f.store.EnterAllocationPath(ctx, in)
				requireCode(t, err, CodeInvalidInput)
				if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
					t.Fatalf("invalid input wrote %d inner bindings", n)
				}
			})
		}
	})

	t.Run("request identity and inflight state are fenced", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-identity", "entry-identity-session")
		decisions, path := f.proposal()
		rawBefore := allocationRecordRaw(t, f.store, f.start.Turn.RequestID)
		for name, mutate := range map[string]func(*AllocationEntryStart){
			"session":  func(in *AllocationEntryStart) { in.SessionHash = testHash("entry-identity-other") },
			"endpoint": func(in *AllocationEntryStart) { in.EndpointID = "openrouter" },
			"model":    func(in *AllocationEntryStart) { in.ModelID = "other-model" },
		} {
			t.Run(name, func(t *testing.T) {
				in := f.entryStart(decisions, path, f.proposalObservation(3))
				mutate(&in)
				_, err := f.store.EnterAllocationPath(ctx, in)
				if !errors.Is(err, ErrAllocationConflict) {
					t.Fatalf("identity mismatch error = %v", err)
				}
			})
		}
		if got := allocationRecordRaw(t, f.store, f.start.Turn.RequestID); got != rawBefore {
			t.Fatal("identity conflicts changed the observation")
		}
		if n := t10EntryBindingCount(t, f.store, f.start.Turn.Binding.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("identity conflicts wrote %d inner bindings", n)
		}

		terminalRequest := fixtureStart("entry-identity-request", "entry-identity-request-session", "a")
		terminalRequest.Binding.EndpointID = t10EntryEndpoint
		if err := f.store.StartTurn(ctx, terminalRequest); err != nil {
			t.Fatal(err)
		}
		if err := f.store.Complete(ctx, Completion{
			RequestID: terminalRequest.RequestID, FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 1),
			Status: "failed", CommitState: "no",
		}); err != nil {
			t.Fatal(err)
		}
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		in.RequestID = terminalRequest.RequestID
		in.SessionHash = terminalRequest.Binding.SessionHash
		in.ModelID = terminalRequest.Binding.ModelID
		in.ExpectedHead = &terminalRequest.RequestID
		_, err := f.store.EnterAllocationPath(ctx, in)
		if !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("terminal request error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("terminal entry wrote %d inner bindings", n)
		}
	})

	t.Run("head mismatch and durable new head are conflicts", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-head", "entry-head-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		other := testID("entry-head-other")
		stale := in
		stale.ExpectedHead = &other
		if _, err := f.store.EnterAllocationPath(ctx, stale); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("head mismatch error = %v", err)
		}

		head := f.start.Turn.RequestID
		next := t10TurnStart("entry-head-next", "entry-head-session", t10EntryEndpoint, "a", &head,
			[]AllocationDecision{t10Decision("outer", "provider", "a", f.outerEpoch, 1)},
			t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", f.outerEpoch, 2)),
			t10Observation())
		t10MustStart(t, f.store, next)
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("new head error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("head conflicts wrote %d inner bindings", n)
		}
	})

	t.Run("pending publication fails closed", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-publication", "entry-publication-session")
		if err := f.store.StageAllocationRules(ctx, AllocationPublication{
			BaseDiskRevision: f.diskRevision, CandidateDiskRevision: allocationDiskRevision("entry-publication-candidate"),
			Rules: t10EntryRules(),
		}); err != nil {
			t.Fatal(err)
		}
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("pending publication error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("pending publication wrote %d inner bindings", n)
		}
	})

	t.Run("rule epoch and binding revision are full-path fences", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-fences", "entry-fences-session")
		rawBefore := allocationRecordRaw(t, f.store, f.start.Turn.RequestID)

		staleEpoch, stalePath := f.proposal()
		staleEpoch[0].RuleEpoch = f.outerEpoch + 1000
		stalePath.Nodes[0].RuleEpoch = f.outerEpoch + 1000
		if _, err := f.store.EnterAllocationPath(ctx, f.entryStart(staleEpoch, stalePath, f.proposalObservation(3))); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("epoch mismatch error = %v", err)
		}

		staleRevision, revisionPath := f.proposal()
		staleRevision[0].ExpectedRevision = 2
		if _, err := f.store.EnterAllocationPath(ctx, f.entryStart(staleRevision, revisionPath, f.proposalObservation(3))); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("revision mismatch error = %v", err)
		}

		if _, err := f.store.db.Exec(`UPDATE allocation_bindings SET rule_epoch=? WHERE session_hash=? AND endpoint_id=? AND group_id='outer'`,
			f.outerEpoch+5, f.start.Turn.Binding.SessionHash, t10EntryEndpoint); err != nil {
			t.Fatal(err)
		}
		newerDecisions, newerPath := f.proposal()
		if _, err := f.store.EnterAllocationPath(ctx, f.entryStart(newerDecisions, newerPath, f.proposalObservation(3))); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("newer epoch binding error = %v", err)
		}
		if got := allocationRecordRaw(t, f.store, f.start.Turn.RequestID); got != rawBefore {
			t.Fatal("fence conflicts changed the observation")
		}
		if n := t10EntryBindingCount(t, f.store, f.start.Turn.Binding.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("fence conflicts wrote %d inner bindings", n)
		}
		state, err := f.store.LoadAllocationState(ctx, f.start.Turn.Binding.SessionHash, t10EntryEndpoint)
		if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Bindings[0].BindingRevision != 1 {
			t.Fatalf("fence conflicts changed the outer binding: %+v, %v", state.Bindings, err)
		}
	})

	t.Run("missing request is a conflict", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-missing", "entry-missing-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		in.RequestID = testID("entry-missing-request")
		in.ExpectedHead = &in.RequestID
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("missing request error = %v", err)
		}
	})

	t.Run("observation write fault rolls back the node write", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-obs-fault", "entry-obs-fault-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		mustExec(t, f.store, `CREATE TRIGGER t10e_fail_observation BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := f.store.EnterAllocationPath(ctx, in)
		mustExec(t, f.store, `DROP TRIGGER t10e_fail_observation`)
		if err == nil || errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("observation fault error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("observation fault left %d inner bindings", n)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("observation fault changed the stored record")
		}
		attempts, err := f.store.ReadAttempts(ctx, in.RequestID)
		if err != nil || len(attempts) != 1 || attempts[0].Status != "failed" {
			t.Fatalf("observation fault changed the A attempt: %+v, %v", attempts, err)
		}
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatalf("retry after observation fault: %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 1 {
			t.Fatalf("retry inner bindings = %d", n)
		}
	})

	t.Run("second node write fault rolls back the first", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-two-write"), t10EntryRules())
		outer, inner := t10Epoch(t, epochs, t10EntryEndpoint, "outer"), t10Epoch(t, epochs, t10EntryEndpoint, "inner")
		legacy := fixtureStart("entry-two-write-request", "entry-two-write-session", "a")
		legacy.Binding.EndpointID = t10EntryEndpoint
		if err := s.StartTurn(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		decisions := []AllocationDecision{
			t10Decision("outer", "group", "inner", outer, 0),
			t10Decision("inner", "provider", "b", inner, 0),
		}
		path := t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", outer, 0),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", inner, 0),
		)
		in := AllocationEntryStart{
			RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
			EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
			ExpectedHead: &legacy.RequestID, Decisions: decisions, Path: path,
			Observation: &AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial"},
		}
		mustExec(t, s, `CREATE TRIGGER t10e_fail_inner_binding BEFORE INSERT ON allocation_bindings WHEN NEW.group_id='inner' BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := s.EnterAllocationPath(ctx, in)
		mustExec(t, s, `DROP TRIGGER t10e_fail_inner_binding`)
		if err == nil || errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("binding fault error = %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, legacy.Binding.SessionHash); n != 0 {
			t.Fatalf("binding fault left %d rows", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, legacy.RequestID); n != 0 {
			t.Fatalf("binding fault left %d observation rows", n)
		}
		if _, err := s.EnterAllocationPath(ctx, in); err != nil {
			t.Fatalf("retry after binding fault: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, legacy.Binding.SessionHash); n != 2 {
			t.Fatalf("retry binding rows = %d", n)
		}
	})

	t.Run("attempt history cannot invent allocation scope or leaf", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-attempt-scope"), t10EntryRules())
		outer := t10Epoch(t, epochs, t10EntryEndpoint, "outer")
		legacy := fixtureStart("entry-attempt-scope-request", "entry-attempt-scope-session", "a")
		legacy.Binding.EndpointID = t10EntryEndpoint
		if err := s.StartTurn(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if err := s.StartAttempt(ctx, startedAttempt(legacy, 1, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, AttemptOutcome{
			RequestID: legacy.RequestID, Number: 1, FinishedAtMS: fixtureCreatedAtMS + 100,
			Status: "failed", CommitState: "no", ErrorCode: t10StringPtr("upstream_429"),
		}); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, legacy.RequestID); n != 0 {
			t.Fatalf("legacy request unexpectedly has %d allocation records", n)
		}
		path := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "b", outer, 0))
		attemptPath := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "b", outer, 1))
		in := AllocationEntryStart{
			RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
			EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
			ExpectedHead: &legacy.RequestID,
			Decisions:    []AllocationDecision{t10Decision("outer", "provider", "b", outer, 0)},
			Path:         path,
			Observation: &AllocationRecord{
				Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
				Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: &attemptPath}},
			},
		}
		if _, err := s.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("fabricated allocation attempt error = %v", err)
		}
		if n := t10EntryBindingCount(t, s, in.SessionHash, t10EntryEndpoint, "outer"); n != 0 {
			t.Fatalf("fabricated attempt wrote %d outer bindings", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.RequestID); n != 0 {
			t.Fatalf("fabricated attempt wrote %d records", n)
		}
	})

	t.Run("durable allocation attempt must match the real send provider", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-attempt-provider", "entry-attempt-provider-session")
		decisions, path := f.proposal()
		actual := f.actualProposalPath()
		oldPath := f.commit.Path
		if err := f.store.StartAttempt(ctx, AttemptStart{
			RequestID: f.start.Turn.RequestID, Number: 2, ProviderID: "c",
			ModelID: f.start.Turn.Binding.ModelID, UpstreamModel: f.start.Turn.UpstreamModel,
			ConfigRevision: f.start.Turn.ConfigRevision, StartedAtMS: f.start.Turn.StartedAtMS,
			Reason: "retryable_http",
			Allocation: &AllocationRecord{
				Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &oldPath,
				Attempts: []AllocationAttempt{
					{Number: 1, Scope: "allocation", Path: &oldPath},
					{Number: 2, Scope: "allocation", Path: &actual},
				},
				Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
			},
		}); err != nil {
			t.Fatalf("start mismatched allocation attempt: %v", err)
		}
		rawBefore := allocationRecordRaw(t, f.store, f.start.Turn.RequestID)
		observation := f.proposalObservation(4)
		observation.Attempts = []AllocationAttempt{
			{Number: 1, Scope: "allocation", Path: &oldPath},
			{Number: 2, Scope: "allocation", Path: &actual},
		}
		if _, err := f.store.EnterAllocationPath(ctx, f.entryStart(decisions, path, observation)); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("mismatched attempt provider error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, f.start.Turn.Binding.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("mismatched attempt wrote %d inner bindings", n)
		}
		if got := allocationRecordRaw(t, f.store, f.start.Turn.RequestID); got != rawBefore {
			t.Fatal("mismatched attempt changed the record")
		}
		attempts, err := f.store.ReadAttempts(ctx, f.start.Turn.RequestID)
		if err != nil || len(attempts) != 2 || attempts[1].Provider != "c" {
			t.Fatalf("mismatched attempt evidence changed: %+v, %v", attempts, err)
		}
	})

	t.Run("production mixed legacy and allocation evidence is preserved", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-mixed-attempt"), t10EntryRules())
		outer := t10Epoch(t, epochs, t10EntryEndpoint, "outer")
		legacy := fixtureStart("entry-mixed-attempt-request", "entry-mixed-attempt-session", "a")
		legacy.Binding.EndpointID = t10EntryEndpoint
		if err := s.StartTurn(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if err := s.StartAttempt(ctx, startedAttempt(legacy, 1, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, AttemptOutcome{
			RequestID: legacy.RequestID, Number: 1, FinishedAtMS: fixtureCreatedAtMS + 50,
			Status: "failed", CommitState: "no", ErrorCode: t10StringPtr("upstream_429"),
		}); err != nil {
			t.Fatal(err)
		}
		path := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 0))
		first, err := s.EnterAllocationPath(ctx, AllocationEntryStart{
			RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
			EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
			ExpectedHead: &legacy.RequestID,
			Decisions:    []AllocationDecision{t10Decision("outer", "provider", "a", outer, 0)},
			Path:         path,
			Observation: &AllocationRecord{
				Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
				Attempts: []AllocationAttempt{{Number: 1, Scope: "legacy"}},
			},
		})
		if err != nil {
			t.Fatalf("first mixed entry: %v", err)
		}
		confirmed := first.ActualPath
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: legacy.RequestID, Number: 2, ProviderID: "a",
			ModelID: legacy.Binding.ModelID, UpstreamModel: legacy.UpstreamModel,
			ConfigRevision: legacy.ConfigRevision, StartedAtMS: legacy.StartedAtMS,
			Reason: "retryable_http",
			Allocation: &AllocationRecord{
				Version: 1, Sequence: 2, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &confirmed,
				Attempts: []AllocationAttempt{
					{Number: 1, Scope: "legacy"},
					{Number: 2, Scope: "allocation", Path: &confirmed},
				},
			},
		}); err != nil {
			t.Fatalf("start mixed allocation attempt: %v", err)
		}
		got, err := s.EnterAllocationPath(ctx, AllocationEntryStart{
			RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
			EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
			ExpectedHead: &legacy.RequestID,
			Decisions:    []AllocationDecision{t10Decision("outer", "provider", "a", outer, 1)},
			Path:         path,
			Observation: &AllocationRecord{
				Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &confirmed,
				Attempts: []AllocationAttempt{
					{Number: 1, Scope: "legacy"},
					{Number: 2, Scope: "allocation", Path: &confirmed},
				},
			},
		})
		if err != nil {
			t.Fatalf("mixed evidence entry: %v", err)
		}
		if got.Observation.Sequence != 3 || len(got.Observation.Attempts) != 2 ||
			got.Observation.Attempts[0].Scope != "legacy" ||
			got.Observation.Attempts[1].Scope != "allocation" {
			t.Fatalf("mixed evidence observation = %+v", got.Observation)
		}
	})

	t.Run("source keys and member hops are internally consistent", func(t *testing.T) {
		cases := map[string]func([]AllocationDecision, AllocationPath) ([]AllocationDecision, AllocationPath){
			"broken node key": func(decisions []AllocationDecision, path AllocationPath) ([]AllocationDecision, AllocationPath) {
				path.Nodes = append([]AllocationStep(nil), path.Nodes...)
				path.Nodes[1].NodeKey = "route[9]/group:unrelated"
				return decisions, path
			},
			"provider leaf continues into inner": func(decisions []AllocationDecision, path AllocationPath) ([]AllocationDecision, AllocationPath) {
				decisions[0].Member = AllocationMember{Kind: "provider", ID: "h"}
				path.Nodes = append([]AllocationStep(nil), path.Nodes...)
				path.Nodes[0].Member = AllocationMember{Kind: "provider", ID: "h"}
				return decisions, path
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				f := newT10EntryFixture(t, "entry-source-"+name, "entry-source-"+name+"-session")
				decisions, path := f.proposal()
				decisions, path = mutate(decisions, path)
				rawBefore := allocationRecordRaw(t, f.store, f.start.Turn.RequestID)
				_, err := f.store.EnterAllocationPath(ctx, f.entryStart(decisions, path, f.proposalObservation(3)))
				requireCode(t, err, CodeInvalidInput)
				if n := t10EntryBindingCount(t, f.store, f.start.Turn.Binding.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
					t.Fatalf("invalid source wrote %d inner bindings", n)
				}
				if got := allocationRecordRaw(t, f.store, f.start.Turn.RequestID); got != rawBefore {
					t.Fatal("invalid source changed the record")
				}
			})
		}
	})
}

func TestAllocationEntryOuterProposal(t *testing.T) {
	ctx := context.Background()

	t.Run("G keeps A while H initially selects B and only the successful terminal rebinds G", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-outer-proposal", "entry-outer-proposal-session")
		s := f.store
		decisions, path := f.proposal()
		entered, err := s.EnterAllocationPath(ctx, f.entryStart(decisions, path, f.proposalObservation(3)))
		if err != nil {
			t.Fatalf("enter allocation path: %v", err)
		}
		wantActual := f.actualProposalPath()
		if !allocationPathEqual(&entered.ActualPath, &wantActual) {
			t.Fatalf("actual path = %+v, want %+v", entered.ActualPath, wantActual)
		}
		if entered.Observation.Path == nil || !allocationPathEqual(entered.Observation.Path, &f.commit.Path) {
			t.Fatalf("observation path = %+v, want old confirmed G->A", entered.Observation.Path)
		}
		state, err := s.LoadAllocationState(ctx, f.start.Turn.Binding.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Bindings) != 2 {
			t.Fatalf("bindings = %+v", state.Bindings)
		}

		// The next real send records the full actual baseline while the request
		// level confirmed path stays G->A.
		actual := entered.ActualPath
		oldConfirmed := f.commit.Path
		observation := &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &oldConfirmed,
			Attempts: []AllocationAttempt{
				{Number: 1, Scope: "allocation", Path: &f.commit.Path},
				{Number: 2, Scope: "allocation", Path: &actual},
			},
			Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
		}
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: f.start.Turn.RequestID, Number: 2, ProviderID: "b",
			ModelID: f.start.Turn.Binding.ModelID, UpstreamModel: f.start.Turn.UpstreamModel,
			ConfigRevision: f.start.Turn.ConfigRevision, StartedAtMS: f.start.Turn.StartedAtMS,
			Reason: "retryable_http", Allocation: observation,
		}); err != nil {
			t.Fatalf("start attempt 2: %v", err)
		}
		stored, err := s.LoadAllocationRecord(ctx, f.start.Turn.RequestID)
		if err != nil || stored == nil || len(stored.Attempts) != 2 {
			t.Fatalf("attempt observation = %+v, %v", stored, err)
		}
		if stored.Path == nil || !allocationPathEqual(stored.Path, &f.commit.Path) {
			t.Fatalf("confirmed path changed before the terminal: %+v", stored.Path)
		}
		if stored.Attempts[1].Path == nil || !allocationPathEqual(stored.Attempts[1].Path, &actual) {
			t.Fatalf("attempt 2 path = %+v, want actual %+v", stored.Attempts[1].Path, actual)
		}
		if err := s.FinishAttempt(ctx, AttemptOutcome{
			RequestID: f.start.Turn.RequestID, Number: 2, FinishedAtMS: fixtureCreatedAtMS + 500,
			Status: "completed", CommitState: "yes",
		}); err != nil {
			t.Fatalf("finish attempt 2: %v", err)
		}

		wantFinal := t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 2),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", f.innerEpoch, 1),
		)
		recordPath := f.commit.Path
		result, err := s.FinalizeFailover(ctx, FailoverFinalization{
			Completion: Completion{
				RequestID: f.start.Turn.RequestID, FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 500),
				Status: "completed", CommitState: "yes",
			},
			FinalAttempt: &AttemptOutcome{
				RequestID: f.start.Turn.RequestID, Number: 2, FinishedAtMS: fixtureCreatedAtMS + 500,
				Status: "completed", CommitState: "yes",
			},
			EffectiveProvider: t10StringPtr("b"), EffectiveUpstream: t10StringPtr(f.start.Turn.UpstreamModel),
			MoveBinding: true, State: "used",
			AllocationTargetGuard: t11StableTarget,
			Allocation: &AllocationFinalization{
				Decisions: []AllocationDecision{
					t10Decision("outer", "group", "inner", f.outerEpoch, 1),
					t10Decision("inner", "provider", "b", f.innerEpoch, 1),
				},
				Path: t10EntryNestedPath(
					t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 0),
					t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", f.innerEpoch, 0),
				),
			},
			AllocationRecord: &AllocationRecord{
				Version: 1, Sequence: 5, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &recordPath,
				Attempts: []AllocationAttempt{
					{Number: 1, Scope: "allocation", Path: &f.commit.Path},
					{Number: 2, Scope: "allocation", Path: &actual},
				},
				Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
			},
		})
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if !result.Moved || !result.Owner {
			t.Fatalf("finalize result = %+v", result)
		}
		state, err = s.LoadAllocationState(ctx, f.start.Turn.Binding.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		byGroup := map[string]AllocationStep{}
		for _, binding := range state.Bindings {
			byGroup[binding.GroupID] = binding
		}
		if got := byGroup["outer"]; got.Member != (AllocationMember{Kind: "group", ID: "inner"}) || got.BindingRevision != 2 {
			t.Fatalf("terminal outer binding = %+v", got)
		}
		if got := byGroup["inner"]; got.Member != (AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
			t.Fatalf("terminal inner binding = %+v", got)
		}
		if !allocationPathEqual(state.Continuation, &wantFinal) {
			t.Fatalf("terminal continuation = %+v, want %+v", state.Continuation, wantFinal)
		}
		record, err := s.LoadAllocationRecord(ctx, f.start.Turn.RequestID)
		if err != nil || record == nil || record.Path == nil || !allocationPathEqual(record.Path, &wantFinal) {
			t.Fatalf("terminal observation path = %+v, %v", record, err)
		}
		if len(record.Attempts) != 2 || record.Attempts[1].Path == nil || !allocationPathEqual(record.Attempts[1].Path, &actual) {
			t.Fatalf("terminal observation lost the attempt prefix: %+v", record.Attempts)
		}
	})

	t.Run("legacy request with brand-new nodes confirms the complete path", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-legacy-new"), t10EntryRules())
		outer, inner := t10Epoch(t, epochs, t10EntryEndpoint, "outer"), t10Epoch(t, epochs, t10EntryEndpoint, "inner")
		legacy := fixtureStart("entry-legacy-new-request", "entry-legacy-new-session", "a")
		legacy.Binding.EndpointID = t10EntryEndpoint
		if err := s.StartTurn(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if err := s.StartAttempt(ctx, startedAttempt(legacy, 1, "a")); err != nil {
			t.Fatal(err)
		}
		beforeBinding, err := s.LoadTurnBinding(ctx, legacy.Binding.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		beforeRequest, err := s.LoadTurnRequest(ctx, legacy.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		decisions := []AllocationDecision{
			t10Decision("outer", "group", "inner", outer, 0),
			t10Decision("inner", "provider", "b", inner, 0),
		}
		path := t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", outer, 0),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", inner, 0),
		)
		in := AllocationEntryStart{
			RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
			EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
			ExpectedHead: &legacy.RequestID, Decisions: decisions, Path: path,
			Observation: &AllocationRecord{
				Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
				Attempts: []AllocationAttempt{{Number: 1, Scope: "legacy"}},
			},
		}
		got, err := s.EnterAllocationPath(ctx, in)
		if err != nil {
			t.Fatalf("enter legacy request: %v", err)
		}
		want := t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", outer, 1),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "b", inner, 1),
		)
		if !allocationPathEqual(&got.ActualPath, &want) {
			t.Fatalf("actual path = %+v, want %+v", got.ActualPath, want)
		}
		if got.Observation.Path == nil || !allocationPathEqual(got.Observation.Path, &want) {
			t.Fatalf("observation path = %+v, want the complete confirmed path", got.Observation.Path)
		}
		state, err := s.LoadAllocationState(ctx, legacy.Binding.SessionHash, t10EntryEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Bindings) != 2 || state.Continuation != nil {
			t.Fatalf("state = %+v", state)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, legacy.Binding.SessionHash); n != 0 {
			t.Fatalf("entry created %d continuations", n)
		}
		afterBinding, err := s.LoadTurnBinding(ctx, legacy.Binding.SessionHash, t10EntryEndpoint)
		if err != nil || afterBinding != beforeBinding {
			t.Fatalf("session binding changed: %+v, %v", afterBinding, err)
		}
		afterRequest, err := s.LoadTurnRequest(ctx, legacy.RequestID)
		if err != nil || afterRequest.StartedAtMS != beforeRequest.StartedAtMS ||
			afterRequest.AttemptCount != beforeRequest.AttemptCount || afterRequest.Status != "inflight" {
			t.Fatalf("request changed: %+v, %v", afterRequest, err)
		}
	})

	t.Run("rules and failover wrappers remain legal source positions", func(t *testing.T) {
		for _, wrapper := range []string{"rules", "failover"} {
			t.Run(wrapper, func(t *testing.T) {
				s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
				epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-wrapper-"+wrapper), t10EntryRules())
				outer, inner := t10Epoch(t, epochs, t10EntryEndpoint, "outer"), t10Epoch(t, epochs, t10EntryEndpoint, "inner")
				request := "entry-wrapper-" + wrapper + "-request"
				legacy := fixtureStart(request, request+"-session", "a")
				legacy.Binding.EndpointID = t10EntryEndpoint
				if err := s.StartTurn(ctx, legacy); err != nil {
					t.Fatal(err)
				}
				source := []routepolicy.Step{
					{Kind: routepolicy.StepRoute, Index: 0},
					{Kind: routepolicy.StepGroup, ID: "outer"},
					{Kind: routepolicy.StepMember, Index: 0},
					{Kind: routepolicy.StepGroup, ID: wrapper},
				}
				key := "route[0]/group:outer/member[0]/group:" + wrapper
				if wrapper == "rules" {
					source = append(source, routepolicy.Step{Kind: routepolicy.StepRule, ID: "day", Index: 0})
					key += "/rule[0]"
				} else {
					source = append(source, routepolicy.Step{Kind: routepolicy.StepMember, Index: 1})
					key += "/member[1]"
				}
				source = append(source,
					routepolicy.Step{Kind: routepolicy.StepGroup, ID: "inner"},
					routepolicy.Step{Kind: routepolicy.StepMember, Index: 0},
				)
				key += "/group:inner"
				path := AllocationPath{Source: source, Nodes: []AllocationStep{
					t10Node("route[0]/group:outer", "outer", "group", wrapper, outer, 0),
					t10Node(key, "inner", "provider", "b", inner, 0),
				}}
				in := AllocationEntryStart{
					RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
					EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
					ExpectedHead: &legacy.RequestID,
					Decisions: []AllocationDecision{
						t10Decision("outer", "group", wrapper, outer, 0),
						t10Decision("inner", "provider", "b", inner, 0),
					},
					Path: path,
					Observation: &AllocationRecord{
						Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
					},
				}
				if _, err := s.EnterAllocationPath(ctx, in); err != nil {
					t.Fatalf("legal %s wrapper rejected: %v", wrapper, err)
				}
				if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, legacy.Binding.SessionHash); n != 2 {
					t.Fatalf("%s wrapper bindings = %d", wrapper, n)
				}
			})
		}
	})
}

func TestAllocationEntryIdempotentEvidence(t *testing.T) {
	ctx := context.Background()

	t.Run("partial proposal same-sequence replay is not idempotent", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem", "entry-idem-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatal(err)
		}
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		// The outer binding is still the old member and no durable row carries
		// the proposed ActualPath, so the sequence-3 observation alone cannot
		// prove this call is a replayed proposal.
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("partial replay error = %v", err)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("partial replay rewrote the record")
		}
	})

	t.Run("new sequence cannot reuse a missing expected revision", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-stale-rev", "entry-idem-stale-rev-session")
		decisions := []AllocationDecision{t10Decision("outer", "provider", "a", f.outerEpoch, 0)}
		path := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", f.outerEpoch, 0))
		in := f.entryStart(decisions, path, f.proposalObservation(4))
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("stale expected revision error = %v", err)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("stale expected revision changed the record")
		}
	})

	t.Run("same sequence with a different proposal conflicts", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-proposal", "entry-idem-proposal-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatal(err)
		}
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		otherDecisions := []AllocationDecision{
			t10Decision("outer", "group", "inner", f.outerEpoch, 1),
			t10Decision("inner", "provider", "c", f.innerEpoch, 1),
		}
		otherPath := t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 0),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "c", f.innerEpoch, 0),
		)
		other := f.entryStart(otherDecisions, otherPath, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, other); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("same sequence new proposal error = %v", err)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("same sequence new proposal changed the record")
		}
	})

	t.Run("low sequence and same sequence with different content conflict", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-conflict", "entry-idem-conflict-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatal(err)
		}
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)

		low := in
		low.Observation = f.proposalObservation(2)
		if _, err := f.store.EnterAllocationPath(ctx, low); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("low sequence error = %v", err)
		}
		changed := in
		changed.Observation = f.proposalObservation(3)
		changed.Observation.State = "finalize_pending"
		if _, err := f.store.EnterAllocationPath(ctx, changed); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("same sequence different content error = %v", err)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("sequence conflicts changed the record")
		}
	})

	t.Run("omitted attempt and wait deltas preserve the durable prefix", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-prefix", "entry-idem-prefix-session")
		decisions, path := f.proposal()
		// The runtime sends only changed metadata and pending waits. An omitted
		// attempt or wait is a delta, never a deletion: the store reconstructs
		// both from its own durable evidence.
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		in.Observation.Attempts = nil
		in.Observation.Waits = nil
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatalf("omitted delta entry: %v", err)
		}
		stored, err := f.store.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || stored == nil || len(stored.Attempts) != 1 ||
			stored.Attempts[0].Scope != "allocation" || stored.Attempts[0].Path == nil {
			t.Fatalf("omitted attempt dropped durable evidence: %+v, %v", stored, err)
		}
		if len(stored.Waits) != 1 || stored.Waits[0].ElapsedMS != 25 {
			t.Fatalf("omitted wait dropped durable evidence: %+v", stored.Waits)
		}

		// A lower cumulative wait is still a contradictory fact, not an
		// omission.
		lowerWait := f.entryStart(decisions, path, f.proposalObservation(4))
		lowerWait.Observation.Waits = []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 10}}
		if _, err := f.store.EnterAllocationPath(ctx, lowerWait); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("lower wait error = %v", err)
		}
		unchanged, err := f.store.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || unchanged == nil || unchanged.Sequence != stored.Sequence {
			t.Fatalf("failed delta changed the record: %+v, %v", unchanged, err)
		}
	})

	t.Run("new head and terminal requests conflict", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-head", "entry-idem-head-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatal(err)
		}
		head := f.start.Turn.RequestID
		next := t10TurnStart("entry-idem-head-next", "entry-idem-head-session", t10EntryEndpoint, "a", &head,
			[]AllocationDecision{t10Decision("outer", "provider", "a", f.outerEpoch, 1)},
			t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", f.outerEpoch, 2)),
			t10Observation())
		t10MustStart(t, f.store, next)
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("new head error = %v", err)
		}

		terminal := newT10EntryFixture(t, "entry-idem-terminal", "entry-idem-terminal-session")
		terminalDecisions, terminalPath := terminal.proposal()
		terminalIn := terminal.entryStart(terminalDecisions, terminalPath, terminal.proposalObservation(3))
		if _, err := terminal.store.EnterAllocationPath(ctx, terminalIn); err != nil {
			t.Fatal(err)
		}
		if err := terminal.store.Complete(ctx, Completion{
			RequestID: terminalIn.RequestID, FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 1),
			Status: "completed", CommitState: "yes",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := terminal.store.EnterAllocationPath(ctx, terminalIn); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("terminal entry error = %v", err)
		}
	})

	t.Run("partial proposal with a missing binding has insufficient evidence", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-partial", "entry-idem-partial-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatal(err)
		}
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		if _, err := f.store.db.Exec(`DELETE FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='inner'`, in.SessionHash, t10EntryEndpoint); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.EnterAllocationPath(ctx, in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("partial evidence error = %v", err)
		}
		if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
			t.Fatalf("partial evidence replay wrote %d inner bindings", n)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("partial evidence changed the record")
		}
	})

	t.Run("stale epoch reinitializes once and replays idempotently", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-idem-stale", "entry-idem-stale-session")
		rules := []routepolicy.RuleIdentity{
			t10Rule(t10EntryEndpoint, "outer", "entry-outer-v2"),
			t10Rule(t10EntryEndpoint, "inner", "entry-inner-v2"),
		}
		epochs := t10ResolveRules(t, f.store, allocationDiskRevision("entry-stale-v2"), rules)
		outer := t10Epoch(t, epochs, t10EntryEndpoint, "outer")
		decisions := []AllocationDecision{t10Decision("outer", "provider", "a", outer, 1)}
		path := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 0))
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		got, err := f.store.EnterAllocationPath(ctx, in)
		if err != nil {
			t.Fatalf("stale epoch entry: %v", err)
		}
		want := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 2))
		if !allocationPathEqual(&got.ActualPath, &want) {
			t.Fatalf("stale actual path = %+v, want %+v", got.ActualPath, want)
		}
		if got.Observation.Path == nil || !allocationPathEqual(got.Observation.Path, &want) {
			t.Fatalf("stale observation path = %+v, want %+v", got.Observation.Path, want)
		}
		state, err := f.store.LoadAllocationState(ctx, in.SessionHash, t10EntryEndpoint)
		if err != nil || len(state.Bindings) != 1 || state.Bindings[0].RuleEpoch != outer || state.Bindings[0].BindingRevision != 2 {
			t.Fatalf("stale binding = %+v, %v", state.Bindings, err)
		}
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		t10EntryBlockAllocationWrites(t, f.store)
		if _, err := f.store.EnterAllocationPath(ctx, in); err != nil {
			t.Fatalf("stale epoch replay: %v", err)
		}
		if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
			t.Fatal("stale epoch replay rewrote the record")
		}
	})
}

func TestAllocationEntryConcurrentFence(t *testing.T) {
	ctx := context.Background()

	t.Run("different proposals leave one complete post-state", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-concurrent", "entry-concurrent-session")
		firstDecisions, firstPath := f.proposal()
		secondDecisions, secondPath := f.proposal()
		secondDecisions[1].Member = AllocationMember{Kind: "provider", ID: "c"}
		secondPath = t10EntryNestedPath(
			t10Node("route[0]/group:outer", "outer", "group", "inner", f.outerEpoch, 0),
			t10Node("route[0]/group:outer/member[1]/group:inner", "inner", "provider", "c", f.innerEpoch, 0),
		)
		inputs := []AllocationEntryStart{
			f.entryStart(firstDecisions, firstPath, f.proposalObservation(3)),
			f.entryStart(secondDecisions, secondPath, f.proposalObservation(3)),
		}
		start := make(chan struct{})
		errs := make([]error, len(inputs))
		var wg sync.WaitGroup
		for i := range inputs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = f.store.EnterAllocationPath(context.Background(), inputs[i])
			}(i)
		}
		close(start)
		wg.Wait()
		successes, conflicts := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrAllocationConflict):
				conflicts++
			default:
				t.Fatalf("concurrent entry error = %v", err)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatalf("concurrent entry results = %d success, %d conflict", successes, conflicts)
		}
		state, err := f.store.LoadAllocationState(ctx, f.start.Turn.Binding.SessionHash, t10EntryEndpoint)
		if err != nil || len(state.Bindings) != 2 {
			t.Fatalf("concurrent state = %+v, %v", state.Bindings, err)
		}
		byGroup := map[string]AllocationStep{}
		for _, binding := range state.Bindings {
			byGroup[binding.GroupID] = binding
		}
		if byGroup["outer"].Member != (AllocationMember{Kind: "provider", ID: "a"}) || byGroup["outer"].BindingRevision != 1 {
			t.Fatalf("concurrent outer binding = %+v", byGroup["outer"])
		}
		inner := byGroup["inner"]
		if (inner.Member != (AllocationMember{Kind: "provider", ID: "b"}) && inner.Member != (AllocationMember{Kind: "provider", ID: "c"})) || inner.BindingRevision != 1 {
			t.Fatalf("concurrent inner binding = %+v", inner)
		}
		if n := countRows(t, f.store, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, f.start.Turn.Binding.SessionHash); n != 2 {
			t.Fatalf("concurrent binding rows = %d", n)
		}
		stored, err := f.store.LoadAllocationRecord(ctx, f.start.Turn.RequestID)
		if err != nil || stored == nil || stored.Sequence != 3 || !allocationPathEqual(stored.Path, &f.commit.Path) ||
			len(stored.Attempts) != 1 || len(stored.Waits) != 1 {
			t.Fatalf("concurrent observation = %+v, %v", stored, err)
		}
	})

	t.Run("head move during entry leaves no partial node write", func(t *testing.T) {
		f := newT10EntryFixture(t, "entry-concurrent-head", "entry-concurrent-head-session")
		decisions, path := f.proposal()
		in := f.entryStart(decisions, path, f.proposalObservation(3))
		rawBefore := allocationRecordRaw(t, f.store, in.RequestID)
		head := f.start.Turn.RequestID
		next := t10TurnStart("entry-concurrent-head-next", "entry-concurrent-head-session", t10EntryEndpoint, "a", &head,
			[]AllocationDecision{t10Decision("outer", "provider", "a", f.outerEpoch, 1)},
			t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", f.outerEpoch, 2)),
			t10Observation())
		start := make(chan struct{})
		var entryErr, nextErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, entryErr = f.store.EnterAllocationPath(context.Background(), in)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, nextErr = f.store.StartAllocationTurn(context.Background(), next)
		}()
		close(start)
		wg.Wait()
		if nextErr != nil {
			// A busy snapshot is a legal CAS loss; the entry tx has ended.
			if !errors.Is(nextErr, ErrAllocationConflict) {
				t.Fatalf("head move error = %v", nextErr)
			}
			t10MustStart(t, f.store, next)
		}
		if entryErr != nil && !errors.Is(entryErr, ErrAllocationConflict) {
			t.Fatalf("concurrent entry error = %v", entryErr)
		}
		if entryErr == nil {
			if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 1 {
				t.Fatalf("winning entry wrote %d inner bindings", n)
			}
			stored, err := f.store.LoadAllocationRecord(ctx, in.RequestID)
			if err != nil || stored == nil || stored.Sequence != 3 {
				t.Fatalf("winning entry observation = %+v, %v", stored, err)
			}
		} else {
			if n := t10EntryBindingCount(t, f.store, in.SessionHash, t10EntryEndpoint, "inner"); n != 0 {
				t.Fatalf("losing entry wrote %d inner bindings", n)
			}
			if got := allocationRecordRaw(t, f.store, in.RequestID); got != rawBefore {
				t.Fatal("losing entry changed the record")
			}
		}
		if got := t10EntryHead(t, f.store, in.SessionHash, t10EntryEndpoint); got != next.Turn.RequestID {
			t.Fatalf("head = %q, want %q", got, next.Turn.RequestID)
		}
	})
}

func allocationOverflowState(t *testing.T, s *Store, requestID string, number int64) (scope, pathJSON string, capacity *int64) {
	t.Helper()
	var scopeValue, pathValue sql.NullString
	var capacityValue sql.NullInt64
	if err := s.db.QueryRow(`SELECT scope,path_json,capacity_wait_ms FROM request_attempt_overflow WHERE request_id=? AND attempt_no=?`, requestID, number).
		Scan(&scopeValue, &pathValue, &capacityValue); err != nil {
		t.Fatalf("read overflow row %d: %v", number, err)
	}
	if capacityValue.Valid {
		value := capacityValue.Int64
		capacity = &value
	}
	return scopeValue.String, pathValue.String, capacity
}

// TestAllocationEntryLaterMergeReadsOnlyTouchedFacts proves a later entry does
// not scan the growing attempt/overflow history under the single SQLite writer.
// The first entry reconstructs the whole legacy send prefix; a later entry
// merges only the asserted wait and keeps every untouched wide fact intact.
// The inserted row 9 is schema-valid but undecodable, so any broad overflow
// scan would fail the entry.
func TestAllocationEntryLaterMergeReadsOnlyTouchedFacts(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	epochs := t10ResolveRules(t, s, allocationDiskRevision("entry-touched"), t10EntryRules())
	outer := t10Epoch(t, epochs, t10EntryEndpoint, "outer")
	legacy := fixtureStart("entry-touched-request", "entry-touched-session", "a")
	legacy.Binding.EndpointID = t10EntryEndpoint
	if err := s.StartTurn(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	for number := int64(1); number <= 5; number++ {
		if err := s.StartAttempt(ctx, startedAttempt(legacy, number, "a")); err != nil {
			t.Fatalf("start legacy attempt %d: %v", number, err)
		}
	}

	head := legacy.RequestID
	decisions := []AllocationDecision{t10Decision("outer", "provider", "a", outer, 0)}
	path := t10Path(t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 0))
	first, err := s.EnterAllocationPath(ctx, AllocationEntryStart{
		RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
		EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
		ExpectedHead: &head, Decisions: decisions, Path: path,
		Observation: &AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial"},
	})
	if err != nil {
		t.Fatalf("first entry: %v", err)
	}
	if len(first.Observation.Attempts) != 5 {
		t.Fatalf("first entry attempts = %+v", first.Observation.Attempts)
	}
	for _, attempt := range first.Observation.Attempts {
		if attempt.Scope != "legacy" || attempt.Path != nil {
			t.Fatalf("first entry invented attempt evidence: %+v", attempt)
		}
	}
	if scope, pathJSON, capacity := allocationOverflowState(t, s, legacy.RequestID, 5); scope != "legacy" || pathJSON != "" || capacity != nil {
		t.Fatalf("first entry overflow row 5 = %q %q %v", scope, pathJSON, capacity)
	}

	confirmed := first.ActualPath
	if err := s.StartAttempt(ctx, AttemptStart{
		RequestID: legacy.RequestID, Number: 6, ProviderID: "a", ModelID: legacy.Binding.ModelID,
		UpstreamModel: legacy.UpstreamModel, ConfigRevision: legacy.ConfigRevision, StartedAtMS: legacy.StartedAtMS,
		Reason: "retryable_http",
		Allocation: &AllocationRecord{
			Version: 1, Sequence: 2, Scope: "allocation", State: "bound", Reason: "http_failover", Path: &confirmed,
			Attempts: []AllocationAttempt{{Number: 6, Scope: "allocation", Path: &confirmed}},
		},
	}); err != nil {
		t.Fatalf("start sixth attempt: %v", err)
	}

	if _, err := s.db.Exec(`INSERT INTO request_attempt_overflow(request_id,attempt_no,scope,path_json,capacity_wait_ms,upstream_429_wait_ms) VALUES(?,9,'allocation',?,NULL,NULL)`,
		legacy.RequestID, `{"source":[],"nodes":[]}`); err != nil {
		t.Fatal(err)
	}
	got, err := s.EnterAllocationPath(ctx, AllocationEntryStart{
		RequestID: legacy.RequestID, SessionHash: legacy.Binding.SessionHash,
		EndpointID: legacy.Binding.EndpointID, ModelID: legacy.Binding.ModelID,
		ExpectedHead: &head,
		Decisions:    []AllocationDecision{t10Decision("outer", "provider", "a", outer, 1)},
		Path:         path,
		Observation: &AllocationRecord{
			Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
			Waits: []AllocationWait{{Attempt: 6, Kind: "capacity", ElapsedMS: 10}},
		},
	})
	if err != nil {
		t.Fatalf("later entry: %v", err)
	}
	if got.Observation.Sequence != 3 || len(got.Observation.Waits) != 1 || got.Observation.Waits[0].ElapsedMS != 10 {
		t.Fatalf("later observation = %+v", got.Observation)
	}
	if got.Observation.Attempts != nil {
		t.Fatalf("later entry repeated unasserted attempts: %+v", got.Observation.Attempts)
	}

	if scope, pathJSON, capacity := allocationOverflowState(t, s, legacy.RequestID, 5); scope != "legacy" || pathJSON != "" || capacity != nil {
		t.Fatalf("later entry changed overflow row 5: %q %q %v", scope, pathJSON, capacity)
	}
	scope, pathJSON, capacity := allocationOverflowState(t, s, legacy.RequestID, 6)
	if scope != "allocation" || pathJSON == "" || capacity == nil || *capacity != 10 {
		t.Fatalf("later entry overflow row 6 = %q %q %v", scope, pathJSON, capacity)
	}
	base, err := decodeAllocationRecord(allocationRecordRaw(t, s, legacy.RequestID))
	if err != nil || base.Sequence != 3 || len(base.Attempts) != allocationBaseAttempts {
		t.Fatalf("later entry base record = %+v, %v", base, err)
	}
	for _, attempt := range base.Attempts {
		if attempt.Scope != "legacy" {
			t.Fatalf("later entry changed base attempt evidence: %+v", attempt)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, legacy.RequestID); n != 6 {
		t.Fatalf("later entry changed the real send prefix: %d rows", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempt_overflow WHERE request_id=? AND attempt_no=9`, legacy.RequestID); n != 1 {
		t.Fatalf("later entry touched the out-of-scope overflow row: %d", n)
	}
	var bindingRevision int64
	if err := s.db.QueryRow(`SELECT revision FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='outer'`,
		legacy.Binding.SessionHash, legacy.Binding.EndpointID).Scan(&bindingRevision); err != nil || bindingRevision != 1 {
		t.Fatalf("later entry changed the binding revision: %d, %v", bindingRevision, err)
	}
}
