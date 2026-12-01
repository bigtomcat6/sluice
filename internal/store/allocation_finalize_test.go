package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sluice/internal/routepolicy"
)

func t11StringPtr(v string) *string { return &v }

// Store fixtures stand in for a stable Session target; identity changes are
// tested through the real Session guard, not reconstructed inside Store tests.
func t11StableTarget(activeDiskRevision string) bool { return validHex(activeDiskRevision, 64) }

func t11Exec(t *testing.T, s *Store, stmt string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

// t11AttemptObservation is the per-attempt snapshot: the top-level Path is the
// previously confirmed binding, while the attempt entry keeps the candidate
// path actually passed to StartAttempt.
func t11AttemptObservation(attemptPath, confirmed AllocationPath, sequence int64) *AllocationRecord {
	return &AllocationRecord{
		Version: 1, Sequence: sequence, Scope: "allocation", State: "bound", Reason: "initial",
		Path:     &confirmed,
		Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: &attemptPath}},
	}
}

func t11StartAttempt(t *testing.T, s *Store, in TurnStartInput, provider string, observation *AllocationRecord) {
	t.Helper()
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: provider, ModelID: in.Binding.ModelID,
		UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: "initial", Allocation: observation,
	}); err != nil {
		t.Fatalf("start attempt: %v", err)
	}
}

// t11Finalization builds a real terminal payload: proposal is the node path
// the caller wants, attempt is the actual send path, and confirmed is the
// previously confirmed path (nil when no binding exists yet).
func t11Finalization(in TurnStartInput, decisions []AllocationDecision, proposal, attempt AllocationPath, confirmed *AllocationPath, provider string) FailoverFinalization {
	recordPath := (*AllocationPath)(nil)
	if confirmed != nil {
		path := *confirmed
		recordPath = &path
	}
	attemptPath := attempt
	return FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes",
		},
		FinalAttempt:          &AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: 2000, Status: "completed", CommitState: "yes"},
		EffectiveProvider:     &provider,
		EffectiveUpstream:     t11StringPtr("upstream"),
		MoveBinding:           true,
		AllocationTargetGuard: t11StableTarget,
		State:                 "used",
		Allocation:            &AllocationFinalization{Decisions: decisions, Path: proposal},
		AllocationRecord: &AllocationRecord{
			Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path:     recordPath,
			Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: &attemptPath}},
		},
	}
}

func TestAllocationFinalizeAtomicCAS(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-alpha")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-atomic"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	ctx := context.Background()

	first := t10TurnStart("t11-atomic-1", "t11-atomic", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	firstCommit := t10MustStart(t, s, first)
	// The per-attempt snapshot is the candidate path the dispatcher passed to
	// StartAttempt: member b at revision 1, not yet confirmed.
	attemptPath := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 1))
	t11StartAttempt(t, s, first.Turn, "b", t11AttemptObservation(attemptPath, firstCommit.Path, 2))

	t.Run("completed rebind writes binding, terminal and confirmed observation together", func(t *testing.T) {
		wantPath := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2))
		f := t11Finalization(first.Turn, []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)}, wantPath, attemptPath, &firstCommit.Path, "b")
		result, err := s.FinalizeFailover(ctx, f)
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if !result.Moved || !result.Owner || result.AlreadyFinalized {
			t.Fatalf("result = %+v, want a moved owner", result)
		}
		state, err := s.LoadAllocationState(ctx, first.Turn.Binding.SessionHash, endpoint)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || state.Bindings[0].BindingRevision != 2 {
			t.Fatalf("binding after rebind = %+v", state.Bindings)
		}
		if state.HeadRequestID == nil || *state.HeadRequestID != first.Turn.RequestID {
			t.Fatalf("head = %v", state.HeadRequestID)
		}
		binding, err := s.LoadTurnBinding(ctx, first.Turn.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "b" || binding.LastActivityAtMS != first.Turn.StartedAtMS {
			t.Fatalf("session binding = %+v, %v", binding, err)
		}
		if state.Continuation == nil || len(state.Continuation.Nodes) != 1 ||
			state.Continuation.Nodes[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || state.Continuation.Nodes[0].BindingRevision != 2 {
			t.Fatalf("continuation = %+v", state.Continuation)
		}
		request, err := s.LoadTurnRequest(ctx, first.Turn.RequestID)
		if err != nil || request.Status != "completed" || request.EffectiveProvider == nil || *request.EffectiveProvider != "b" || request.FinalizationHash == nil {
			t.Fatalf("request = %+v, %v", request, err)
		}
		attempts, err := s.ReadAttempts(ctx, first.Turn.RequestID)
		if err != nil || attempts[0].Status != "completed" || attempts[0].DispatchStarted != nil {
			t.Fatalf("attempt = %+v, %v", attempts, err)
		}
		stored, err := s.LoadAllocationRecord(ctx, first.Turn.RequestID)
		if err != nil || stored == nil || stored.Path == nil ||
			len(stored.Path.Nodes) != 1 || stored.Path.Nodes[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || stored.Path.Nodes[0].BindingRevision != 2 {
			t.Fatalf("terminal observation = %+v, %v", stored, err)
		}
		if stored.Attempts[0].Path == nil || !allocationPathEqual(stored.Attempts[0].Path, &attemptPath) {
			t.Fatalf("attempt path was rewritten by confirmation: %+v", stored.Attempts[0])
		}

		// The same payload is a metadata-only retry, never a second rebind.
		f.AllocationTargetGuard = func(string) bool { t.Error("terminal retry reran guard"); return false }
		retry, err := s.FinalizeFailover(ctx, f)
		if err != nil || !retry.AlreadyFinalized || !retry.Owner || retry.Moved {
			t.Fatalf("retry result = %+v, %v", retry, err)
		}
	})

	t.Run("observation write fault rolls the whole terminal back", func(t *testing.T) {
		fresh := t10TurnStart("t11-atomic-fault-1", "t11-atomic-fault", endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
			t10Observation())
		commit := t10MustStart(t, s, fresh)
		t11StartAttempt(t, s, fresh.Turn, "b", t11AttemptObservation(attemptPath, commit.Path, 2))
		f := t11Finalization(fresh.Turn, []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2)), attemptPath, &commit.Path, "b")
		mustExec(t, s, `CREATE TRIGGER t11_fail_terminal_observation BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := s.FinalizeFailover(ctx, f)
		mustExec(t, s, `DROP TRIGGER t11_fail_terminal_observation`)
		if err == nil {
			t.Fatal("observation fault unexpectedly committed")
		}
		if errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("observation fault reported as a CAS loss: %v", err)
		}
		attempts, err := s.ReadAttempts(ctx, fresh.Turn.RequestID)
		if err != nil || attempts[0].Status != "inflight" {
			t.Fatalf("attempt terminal leaked: %+v, %v", attempts, err)
		}
		binding, err := s.LoadTurnBinding(ctx, fresh.Turn.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("session binding moved: %+v, %v", binding, err)
		}
		state, err := s.LoadAllocationState(ctx, fresh.Turn.Binding.SessionHash, endpoint)
		if err != nil || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Bindings[0].BindingRevision != 1 {
			t.Fatalf("node binding moved: %+v, %v", state.Bindings, err)
		}
		request, err := s.LoadTurnRequest(ctx, fresh.Turn.RequestID)
		if err != nil || request.Status != "inflight" || request.FinalizationHash != nil {
			t.Fatalf("request terminal leaked: %+v, %v", request, err)
		}
		stored, err := s.LoadAllocationRecord(ctx, fresh.Turn.RequestID)
		if err != nil || stored == nil || stored.Sequence != 2 {
			t.Fatalf("observation was rewritten by a rolled-back terminal: %+v, %v", stored, err)
		}
		if _, err := s.FinalizeFailover(ctx, f); err != nil {
			t.Fatalf("retry after fault: %v", err)
		}
		binding, err = s.LoadTurnBinding(ctx, fresh.Turn.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "b" {
			t.Fatalf("retry did not rebind: %+v, %v", binding, err)
		}
	})

	t.Run("newer head keeps the terminal and attempt but no proposal", func(t *testing.T) {
		fresh := t10TurnStart("t11-atomic-late-1", "t11-atomic-late", endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
			t10Observation())
		commit := t10MustStart(t, s, fresh)
		t11StartAttempt(t, s, fresh.Turn, "b", t11AttemptObservation(attemptPath, commit.Path, 2))
		// A newer turn legitimately advances head and binding before the old
		// completion arrives.
		head := fresh.Turn.RequestID
		next := t10TurnStart("t11-atomic-late-2", "t11-atomic-late", endpoint, "a", &head,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 1)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 2)),
			t10Observation())
		t10MustStart(t, s, next)
		f := t11Finalization(fresh.Turn, []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2)), attemptPath, &commit.Path, "b")
		result, err := s.FinalizeFailover(ctx, f)
		if err != nil {
			t.Fatalf("late finalize: %v", err)
		}
		if result.Moved || result.Owner {
			t.Fatalf("late finalize published an owner: %+v", result)
		}
		request, err := s.LoadTurnRequest(ctx, fresh.Turn.RequestID)
		if err != nil || request.Status != "completed" || request.EffectiveProvider == nil || *request.EffectiveProvider != "b" {
			t.Fatalf("terminal evidence lost: %+v, %v", request, err)
		}
		attempts, err := s.ReadAttempts(ctx, fresh.Turn.RequestID)
		if err != nil || attempts[0].Status != "completed" {
			t.Fatalf("attempt evidence lost: %+v, %v", attempts, err)
		}
		state, err := s.LoadAllocationState(ctx, fresh.Turn.Binding.SessionHash, endpoint)
		if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != next.Turn.RequestID {
			t.Fatalf("newer head lost: %+v, %v", state, err)
		}
		if state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Bindings[0].BindingRevision != 2 {
			t.Fatalf("late completion moved the newer binding: %+v", state.Bindings)
		}
		stored, err := s.LoadAllocationRecord(ctx, fresh.Turn.RequestID)
		if err != nil || stored == nil || stored.Path == nil ||
			stored.Path.Nodes[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || stored.Path.Nodes[0].BindingRevision != 1 {
			t.Fatalf("late terminal observation did not keep the old confirmed path: %+v, %v", stored, err)
		}
	})
}

func TestAllocationFinalizeConcurrentCAS(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-race")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-race"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	ctx := context.Background()
	in := t10TurnStart("t11-race-1", "t11-race", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	commit := t10MustStart(t, s, in)
	tryPath := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 1))
	t11StartAttempt(t, s, in.Turn, "b", t11AttemptObservation(tryPath, commit.Path, 2))
	// The same logical terminal from two workers: exactly one may move the
	// binding, the other must observe the metadata-only retry semantics.
	f := t11Finalization(in.Turn, []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2)), tryPath, &commit.Path, "b")

	start := make(chan struct{})
	results := make([]BindingResult, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = s.FinalizeFailover(ctx, f)
		}(i)
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent finalize errors = %v", errs)
	}
	moved := 0
	for _, result := range results {
		if result.Moved {
			moved++
		}
	}
	if moved != 1 {
		t.Fatalf("concurrent finalizes moved %d times: %+v", moved, results)
	}
	state, err := s.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
	if err != nil || len(state.Bindings) != 1 ||
		state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || state.Bindings[0].BindingRevision != 2 {
		t.Fatalf("winning binding = %+v, %v", state.Bindings, err)
	}
	request, err := s.LoadTurnRequest(ctx, in.Turn.RequestID)
	if err != nil || request.Status != "completed" || request.FinalizationHash == nil {
		t.Fatalf("terminal = %+v, %v", request, err)
	}
}

func TestAllocationFinalizeSameDirectMember(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{
		t10Rule(endpoint, "outer", "t11-outer"),
		t10Rule(endpoint, "inner", "t11-inner"),
	}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-member"), rules)
	outer, inner := t10Epoch(t, epochs, endpoint, "outer"), t10Epoch(t, epochs, endpoint, "inner")
	ctx := context.Background()
	decisions := []AllocationDecision{
		t10Decision("outer", "provider", "a", outer, 0),
		t10Decision("inner", "group", "leaf", inner, 0),
	}
	nodes := []AllocationStep{
		t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 1),
		t10Node("route[0]/group:outer/group:inner", "inner", "group", "leaf", inner, 1),
	}
	first := t10TurnStart("t11-member-1", "t11-member", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
	commit := t10MustStart(t, s, first)
	t11StartAttempt(t, s, first.Turn, "a", t11AttemptObservation(commit.Path, commit.Path, 2))

	// The outer direct member stays a; only the nested inner group moves.
	finalDecisions := []AllocationDecision{
		t10Decision("outer", "provider", "a", outer, 1),
		t10Decision("inner", "group", "leaf2", inner, 1),
	}
	finalNodes := []AllocationStep{
		t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 0),
		t10Node("route[0]/group:outer/group:inner", "inner", "group", "leaf2", inner, 0),
	}
	f := t11Finalization(first.Turn, finalDecisions, t10Path(finalNodes...), commit.Path, &commit.Path, "a")
	result, err := s.FinalizeFailover(ctx, f)
	if err != nil || !result.Moved || !result.Owner {
		t.Fatalf("finalize %+v, %v", result, err)
	}
	state, err := s.LoadAllocationState(ctx, first.Turn.Binding.SessionHash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	byGroup := map[string]AllocationStep{}
	for _, binding := range state.Bindings {
		byGroup[binding.GroupID] = binding
	}
	if byGroup["outer"].Member != (AllocationMember{Kind: "provider", ID: "a"}) || byGroup["outer"].BindingRevision != 1 {
		t.Fatalf("outer binding changed inside the same direct member: %+v", byGroup["outer"])
	}
	if byGroup["inner"].Member != (AllocationMember{Kind: "group", ID: "leaf2"}) || byGroup["inner"].BindingRevision != 2 {
		t.Fatalf("inner binding = %+v, want revision 2", byGroup["inner"])
	}
	stored, err := s.LoadAllocationRecord(ctx, first.Turn.RequestID)
	if err != nil || stored == nil || stored.Path == nil || len(stored.Path.Nodes) != 2 ||
		stored.Path.Nodes[0].BindingRevision != 1 || stored.Path.Nodes[1].BindingRevision != 2 {
		t.Fatalf("confirmed path = %+v, %v", stored, err)
	}

	t.Run("A to B inside the same direct group member keeps the revision", func(t *testing.T) {
		inner := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-same-member")}
		epochs := t10ResolveRules(t, inner, allocationDiskRevision("t11-same-member"), rules)
		epoch := t10Epoch(t, epochs, endpoint, "alpha")
		in := t10TurnStart("t11-same-member-1", "t11-same-member", endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "group", "leaf", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "group", "leaf", epoch, 1)),
			t10Observation())
		commit := t10MustStart(t, inner, in)
		attempt := t10Path(t10Node("route[0]/group:alpha", "alpha", "group", "leaf", epoch, 1))
		t11StartAttempt(t, inner, in.Turn, "b", t11AttemptObservation(attempt, commit.Path, 2))
		// The group member is still leaf; only the leaf provider moves a->b.
		samePath := t10Path(t10Node("route[0]/group:alpha", "alpha", "group", "leaf", epoch, 1))
		f := t11Finalization(in.Turn, []AllocationDecision{t10Decision("alpha", "group", "leaf", epoch, 1)},
			samePath, attempt, &commit.Path, "b")
		result, err := inner.FinalizeFailover(ctx, f)
		if err != nil || !result.Moved || !result.Owner {
			t.Fatalf("finalize %+v, %v", result, err)
		}
		state, err := inner.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
		if err != nil || len(state.Bindings) != 1 ||
			state.Bindings[0].Member != (AllocationMember{Kind: "group", ID: "leaf"}) || state.Bindings[0].BindingRevision != 1 {
			t.Fatalf("same-member binding = %+v, %v", state.Bindings, err)
		}
		binding, err := inner.LoadTurnBinding(ctx, in.Turn.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "b" {
			t.Fatalf("actual provider did not move: %+v, %v", binding, err)
		}
		confirmed, err := inner.LoadAllocationRecord(ctx, in.Turn.RequestID)
		if err != nil || confirmed == nil || confirmed.Path == nil || confirmed.Path.Nodes[0].BindingRevision != 1 ||
			confirmed.Path.Nodes[0].Member != (AllocationMember{Kind: "group", ID: "leaf"}) {
			t.Fatalf("confirmed same-member path = %+v, %v", confirmed, err)
		}
	})
}

func TestAllocationAttemptPathAtomic(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-attempt")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-attempt"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	ctx := context.Background()

	in := t10TurnStart("t11-attempt-1", "t11-attempt", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	commit := t10MustStart(t, s, in)
	path := commit.Path
	start := AttemptStart{
		RequestID: in.Turn.RequestID, Number: 1, ProviderID: "a", ModelID: in.Turn.Binding.ModelID,
		UpstreamModel: "upstream", ConfigRevision: in.Turn.ConfigRevision, StartedAtMS: in.Turn.StartedAtMS,
		Reason: "initial", Allocation: t11AttemptObservation(path, path, 2),
	}
	if err := s.StartAttempt(ctx, start); err != nil {
		t.Fatalf("start attempt: %v", err)
	}
	attempts, err := s.ReadAttempts(ctx, in.Turn.RequestID)
	if err != nil || len(attempts) != 1 || attempts[0].Status != "inflight" {
		t.Fatalf("attempt row = %+v, %v", attempts, err)
	}
	// The candidate path is an observation, never dispatch proof.
	if attempts[0].DispatchStarted != nil {
		t.Fatalf("candidate path invented dispatch evidence: %v", *attempts[0].DispatchStarted)
	}
	stored, err := s.LoadAllocationRecord(ctx, in.Turn.RequestID)
	if err != nil || stored == nil || len(stored.Attempts) != 1 {
		t.Fatalf("attempt observation = %+v, %v", stored, err)
	}
	if stored.Attempts[0].Scope != "allocation" || stored.Attempts[0].Path == nil ||
		!allocationPathEqual(stored.Attempts[0].Path, &path) {
		t.Fatalf("attempt scope/path = %+v, want the actual frozen path", stored.Attempts[0])
	}
	if stored.Path == nil || !allocationPathEqual(stored.Path, &path) {
		t.Fatalf("attempt snapshot rewrote the confirmed path: %+v", stored.Path)
	}

	t.Run("candidate-only snapshot is rejected before any row", func(t *testing.T) {
		fresh := t10TurnStart("t11-attempt-candidate-1", "t11-attempt-candidate", endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
			t10Observation())
		freshCommit := t10MustStart(t, s, fresh)
		candidateOnly := &AllocationRecord{
			Version: 1, Sequence: 2, Scope: "allocation", State: "bound", Reason: "initial",
			Path: &freshCommit.Path,
		}
		err := s.StartAttempt(ctx, AttemptStart{
			RequestID: fresh.Turn.RequestID, Number: 1, ProviderID: "a", ModelID: fresh.Turn.Binding.ModelID,
			UpstreamModel: "upstream", ConfigRevision: fresh.Turn.ConfigRevision, StartedAtMS: fresh.Turn.StartedAtMS,
			Reason: "initial", Allocation: candidateOnly,
		})
		if err == nil {
			t.Fatal("attempt snapshot without its own scope/path entry was accepted")
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, fresh.Turn.RequestID); n != 0 {
			t.Fatalf("rejected snapshot created %d attempt rows", n)
		}
	})

	t.Run("observation fault creates no send permit", func(t *testing.T) {
		fresh := t10TurnStart("t11-attempt-fault-1", "t11-attempt-fault", endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
			t10Observation())
		freshCommit := t10MustStart(t, s, fresh)
		freshStart := AttemptStart{
			RequestID: fresh.Turn.RequestID, Number: 1, ProviderID: "a", ModelID: fresh.Turn.Binding.ModelID,
			UpstreamModel: "upstream", ConfigRevision: fresh.Turn.ConfigRevision, StartedAtMS: fresh.Turn.StartedAtMS,
			Reason: "initial", Allocation: t11AttemptObservation(freshCommit.Path, freshCommit.Path, 2),
		}
		mustExec(t, s, `CREATE TRIGGER t11_fail_attempt_observation BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		err := s.StartAttempt(ctx, freshStart)
		mustExec(t, s, `DROP TRIGGER t11_fail_attempt_observation`)
		if err == nil {
			t.Fatal("attempt observation fault unexpectedly committed")
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, fresh.Turn.RequestID); n != 0 {
			t.Fatalf("attempt rows after fault = %d, want 0", n)
		}
		request, err := s.LoadTurnRequest(ctx, fresh.Turn.RequestID)
		if err != nil || request.AttemptCount != 0 || request.FailoverState != "" || request.ActiveProvider != nil {
			t.Fatalf("request after fault = %+v, %v", request, err)
		}
		stored, err := s.LoadAllocationRecord(ctx, fresh.Turn.RequestID)
		if err != nil || stored == nil || stored.Sequence != 1 || len(stored.Attempts) != 0 {
			t.Fatalf("rolled-back attempt leaked into the observation: %+v, %v", stored, err)
		}
		// The rolled-back send permit can be issued again.
		if err := s.StartAttempt(ctx, freshStart); err != nil {
			t.Fatalf("retry after fault: %v", err)
		}
	})
}

// t11MixedAttempts is the real per-attempt evidence of a request that entered
// allocation group A and then, after a finite HTTP rejection, fell back to an
// outer legacy provider B: the request-level scope stays allocation while the
// second attempt's own scope is legacy with no path.
func t11MixedAttempts(confirmed AllocationPath) []AllocationAttempt {
	return []AllocationAttempt{
		{Number: 1, Scope: "allocation", Path: &confirmed},
		{Number: 2, Scope: "legacy"},
	}
}

func t11RejectAttempt(t *testing.T, s *Store, in TurnStartInput, provider string, observation *AllocationRecord, number int64, reason string) {
	t.Helper()
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: number, ProviderID: provider, ModelID: in.Binding.ModelID,
		UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: reason, Allocation: observation,
	}); err != nil {
		t.Fatalf("start attempt %d: %v", number, err)
	}
}

func t11MixedSetup(t *testing.T, label string) (*Store, TurnStartInput, AllocationPath) {
	t.Helper()
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-mixed-"+label)}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-mixed-"+label), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	ctx := context.Background()
	in := t10TurnStart("t11-mixed-"+label, "t11-mixed-"+label, endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	commit := t10MustStart(t, s, in)
	t11RejectAttempt(t, s, in.Turn, "a", t11AttemptObservation(commit.Path, commit.Path, 2), 1, "initial")
	rejected := attemptOutcome(in.Turn, 1, "failed")
	rejected.CommitState = "no"
	rejected.UpstreamStatus = ptrI(429)
	rejected.ErrorCode = t11StringPtr("upstream_rate_limited")
	if err := s.FinishAttempt(ctx, rejected); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	// The outer fallback reuses the confirmed path and only adds its own
	// legacy attempt; it never inherits the allocation scope.
	t11RejectAttempt(t, s, in.Turn, "b", &AllocationRecord{
		Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
		Path: &commit.Path, Attempts: t11MixedAttempts(commit.Path),
	}, 2, "retryable_http")
	return s, in.Turn, commit.Path
}

// t11MemberSetup starts an allocation turn whose direct member is a nested
// group, then records a rejected first send and a second allocation-scope send
// inside the same member at actual provider b. Both attempts keep real paths.
func t11MemberSetup(t *testing.T, label string) (*Store, TurnStartInput, int64) {
	t.Helper()
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-member-win-"+label)}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-member-win-"+label), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	ctx := context.Background()
	in := t10TurnStart("t11-member-win-"+label, "t11-member-win-"+label, endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "group", "leaf", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "group", "leaf", epoch, 1)),
		t10Observation())
	commit := t10MustStart(t, s, in)
	t11RejectAttempt(t, s, in.Turn, "a", t11AttemptObservation(commit.Path, commit.Path, 2), 1, "initial")
	rejected := attemptOutcome(in.Turn, 1, "failed")
	rejected.CommitState = "no"
	rejected.UpstreamStatus = ptrI(429)
	rejected.ErrorCode = t11StringPtr("upstream_rate_limited")
	if err := s.FinishAttempt(ctx, rejected); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	attempt := commit.Path
	t11RejectAttempt(t, s, in.Turn, "b", &AllocationRecord{
		Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "http_failover",
		Path: &attempt, Attempts: []AllocationAttempt{
			{Number: 1, Scope: "allocation", Path: &attempt},
			{Number: 2, Scope: "allocation", Path: &attempt},
		},
	}, 2, "retryable_http")
	return s, in.Turn, epoch
}

func TestAllocationAttemptCanLeaveSubtree(t *testing.T) {
	s, in, confirmed := t11MixedSetup(t, "leave")
	ctx := context.Background()
	attempts, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(attempts) != 2 || attempts[0].Provider != "a" || attempts[1].Provider != "b" || attempts[1].Status != "inflight" {
		t.Fatalf("attempts = %+v, %v", attempts, err)
	}
	stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || stored == nil || len(stored.Attempts) != 2 {
		t.Fatalf("observation = %+v, %v", stored, err)
	}
	if stored.Path == nil || !allocationPathEqual(stored.Path, &confirmed) {
		t.Fatalf("request scope should stay allocation over the confirmed path: %+v", stored.Path)
	}
	if stored.Attempts[0].Scope != "allocation" || stored.Attempts[0].Path == nil ||
		!allocationPathEqual(stored.Attempts[0].Path, &confirmed) {
		t.Fatalf("allocation attempt evidence = %+v", stored.Attempts[0])
	}
	if stored.Attempts[1].Scope != "legacy" || stored.Attempts[1].Path != nil {
		t.Fatalf("legacy attempt evidence = %+v", stored.Attempts[1])
	}
	// The closed scope/path contract still rejects malformed evidence: a
	// legacy attempt may not carry an allocation path, an allocation attempt
	// may not omit its actual path, the current number must be present, and a
	// legacy request-level scope cannot smuggle in an allocation snapshot.
	bad := []struct {
		name   string
		record *AllocationRecord
	}{
		{"legacy with an allocation path", &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &confirmed, Attempts: append(t11MixedAttempts(confirmed), AllocationAttempt{Number: 3, Scope: "legacy", Path: &confirmed}),
		}},
		{"allocation without its actual path", &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &confirmed, Attempts: append(t11MixedAttempts(confirmed), AllocationAttempt{Number: 3, Scope: "allocation"}),
		}},
		{"current attempt missing", &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &confirmed, Attempts: []AllocationAttempt{
				{Number: 1, Scope: "allocation", Path: &confirmed},
			},
		}},
		{"earlier attempt fact changed", &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &confirmed, Attempts: []AllocationAttempt{
				{Number: 1, Scope: "legacy"},
				{Number: 3, Scope: "legacy"},
			},
		}},
		{"legacy request scope", &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "legacy", State: "bound", Reason: "http_failover",
			Attempts: t11MixedAttempts(confirmed),
		}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := s.StartAttempt(ctx, AttemptStart{
				RequestID: in.RequestID, Number: 3, ProviderID: "b", ModelID: in.Binding.ModelID,
				UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
				Reason: "retryable_http", Allocation: tc.record,
			})
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, in.RequestID); n != 2 {
				t.Fatalf("%s created attempt rows: %d", tc.name, n)
			}
		})
	}
	// The runtime sends only the current ordinal; the store reconstructs the
	// earlier prefix from its own durable base/overflow evidence.
	if err := s.StartAttempt(ctx, AttemptStart{
		RequestID: in.RequestID, Number: 3, ProviderID: "b", ModelID: in.Binding.ModelID,
		UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: "retryable_http", Allocation: &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &confirmed, Attempts: []AllocationAttempt{{Number: 3, Scope: "legacy"}},
		},
	}); err != nil {
		t.Fatalf("delta attempt start: %v", err)
	}
	record, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 3 {
		t.Fatalf("reconstructed record = %+v, %v", record, err)
	}
	if record.Attempts[0].Scope != "allocation" || record.Attempts[0].Path == nil ||
		!allocationPathEqual(record.Attempts[0].Path, &confirmed) ||
		record.Attempts[1].Scope != "legacy" || record.Attempts[2].Scope != "legacy" {
		t.Fatalf("delta start lost the durable prefix: %+v", record.Attempts)
	}
}

func t11LegacySuccess(in TurnStartInput, path AllocationPath, sequence int64) FailoverFinalization {
	return FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes",
		},
		FinalAttempt:          &AttemptOutcome{RequestID: in.RequestID, Number: 2, FinishedAtMS: 2000, Status: "completed", CommitState: "yes"},
		EffectiveProvider:     t11StringPtr("b"),
		EffectiveUpstream:     t11StringPtr("upstream"),
		MoveBinding:           true,
		AllocationTargetGuard: t11StableTarget,
		State:                 "used",
		AllocationRecord: &AllocationRecord{
			Version: 1, Sequence: sequence, Scope: "allocation", State: "bound", Reason: "http_failover",
			Path: &path, Attempts: t11MixedAttempts(path),
		},
	}
}

func TestAllocationLegacySuccessClearsContinuation(t *testing.T) {
	const endpoint = "deepseek"
	ctx := context.Background()

	t.Run("legal outer success clears only the stale continuation", func(t *testing.T) {
		s, in, path := t11MixedSetup(t, "clear")
		f := t11LegacySuccess(in, path, 4)
		result, err := s.FinalizeFailover(ctx, f)
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if !result.Moved || !result.Owner || result.AlreadyFinalized {
			t.Fatalf("result = %+v, want the owning legacy move", result)
		}
		binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "b" {
			t.Fatalf("legacy provider move lost: %+v, %v", binding, err)
		}
		// The node keeps its long-term binding; only the provider/model
		// continuation became inapplicable to this outer success.
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil {
			t.Fatalf("load after legacy success: %v", err)
		}
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) ||
			state.Bindings[0].BindingRevision != 1 {
			t.Fatalf("node binding changed: %+v", state.Bindings)
		}
		if state.Continuation != nil {
			t.Fatalf("inapplicable continuation survived: %+v", state.Continuation)
		}
		if state.HeadRequestID == nil || *state.HeadRequestID != in.RequestID {
			t.Fatalf("head = %v", state.HeadRequestID)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 0 {
			t.Fatalf("continuation rows = %d, want 0", n)
		}
		stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || stored == nil || stored.Path != nil {
			t.Fatalf("terminal path should reflect the legacy success: %+v, %v", stored, err)
		}
		if len(stored.Attempts) != 2 || stored.Attempts[0].Scope != "allocation" || stored.Attempts[0].Path == nil ||
			stored.Attempts[1].Scope != "legacy" || stored.Attempts[1].Path != nil {
			t.Fatalf("terminal attempt evidence was rewritten: %+v", stored.Attempts)
		}
		request, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || request.Status != "completed" || request.EffectiveProvider == nil || *request.EffectiveProvider != "b" {
			t.Fatalf("terminal = %+v, %v", request, err)
		}

		// The same digest retries as metadata only; it neither writes nor
		// restores a continuation.
		retry, err := s.FinalizeFailover(ctx, f)
		if err != nil || !retry.AlreadyFinalized || !retry.Owner || retry.Moved {
			t.Fatalf("retry = %+v, %v", retry, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 0 {
			t.Fatalf("retry recreated %d continuations", n)
		}
	})

	t.Run("a newer head keeps its own continuation", func(t *testing.T) {
		s, in, path := t11MixedSetup(t, "stale-head")
		rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-mixed-stale-head")}
		epochs := t10ResolveRules(t, s, allocationDiskRevision("t11-mixed-stale-head"), rules)
		epoch := t10Epoch(t, epochs, endpoint, "alpha")
		head := in.RequestID
		next := t10TurnStart("t11-mixed-stale-head-2", "t11-mixed-stale-head", endpoint, "a", &head,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 1)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 2)),
			t10Observation())
		t10MustStart(t, s, next)
		f := t11LegacySuccess(in, path, 4)
		result, err := s.FinalizeFailover(ctx, f)
		if err != nil {
			t.Fatalf("late finalize: %v", err)
		}
		if result.Moved || result.Owner {
			t.Fatalf("late finalize published an owner: %+v", result)
		}
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil {
			t.Fatalf("load after late finalize: %v", err)
		}
		if state.HeadRequestID == nil || *state.HeadRequestID != next.Turn.RequestID ||
			state.Continuation == nil || len(state.Continuation.Nodes) != 1 || state.Continuation.Nodes[0].BindingRevision != 2 {
			t.Fatalf("newer continuation lost: %+v", state)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 1 {
			t.Fatalf("continuation rows = %d, want the newer one", n)
		}
		binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("stale legacy completion moved the newer binding: %+v, %v", binding, err)
		}
		stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || stored == nil || stored.Path == nil {
			t.Fatalf("stale completion lost its prior confirmed path: %+v, %v", stored, err)
		}
	})

	t.Run("an allocation win keeps its own continuation and path", func(t *testing.T) {
		// The second send stays inside the same direct member group, so its own
		// attempt scope is allocation with a real path; nothing may be cleared.
		s, in, epoch := t11MemberSetup(t, "same-member")
		ctx := context.Background()
		attemptPath := t10Path(t10Node("route[0]/group:alpha", "alpha", "group", "leaf", epoch, 1))
		f := FailoverFinalization{
			Completion:            Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"},
			FinalAttempt:          &AttemptOutcome{RequestID: in.RequestID, Number: 2, FinishedAtMS: 2000, Status: "completed", CommitState: "yes"},
			EffectiveProvider:     t11StringPtr("b"),
			EffectiveUpstream:     t11StringPtr("upstream"),
			MoveBinding:           true,
			AllocationTargetGuard: t11StableTarget,
			State:                 "used",
			Allocation: &AllocationFinalization{
				Decisions: []AllocationDecision{t10Decision("alpha", "group", "leaf", epoch, 1)},
				Path:      attemptPath,
			},
			AllocationRecord: &AllocationRecord{
				Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &attemptPath,
				Attempts: []AllocationAttempt{
					{Number: 1, Scope: "allocation", Path: &attemptPath},
					{Number: 2, Scope: "allocation", Path: &attemptPath},
				},
			},
		}
		result, err := s.FinalizeFailover(ctx, f)
		if err != nil || !result.Moved || !result.Owner {
			t.Fatalf("finalize %+v, %v", result, err)
		}
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil {
			t.Fatalf("load after allocation win: %v", err)
		}
		if state.Continuation == nil || state.Continuation.Nodes[0].BindingRevision != 1 ||
			state.Continuation.Nodes[0].Member != (AllocationMember{Kind: "group", ID: "leaf"}) {
			t.Fatalf("allocation continuation lost: %+v", state.Continuation)
		}
		stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || stored == nil || stored.Path == nil || stored.Path.Nodes[0].BindingRevision != 1 {
			t.Fatalf("confirmed path = %+v, %v", stored, err)
		}
	})

	t.Run("failed and cancelled outcomes never clear", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status string
			commit string
		}{
			{"failed", "failed", "no"},
			{"cancelled", "cancelled", "no"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, in, path := t11MixedSetup(t, "nonzero-"+tc.status)
				f := t11LegacySuccess(in, path, 4)
				f.Completion.Status = tc.status
				f.Completion.CommitState = tc.commit
				f.Completion.ErrorCode = t11StringPtr("upstream_error")
				f.FinalAttempt.Status = tc.status
				f.FinalAttempt.CommitState = tc.commit
				f.FinalAttempt.ErrorCode = t11StringPtr("upstream_error")
				f.EffectiveProvider = nil
				f.EffectiveUpstream = nil
				if _, err := s.FinalizeFailover(ctx, f); err != nil {
					t.Fatalf("finalize: %v", err)
				}
				state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
				if err != nil {
					t.Fatalf("load after %s: %v", tc.name, err)
				}
				if state.Continuation == nil || state.HeadRequestID == nil || *state.HeadRequestID != in.RequestID {
					t.Fatalf("non-success cleared the continuation: %+v", state)
				}
				if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 1 {
					t.Fatalf("continuation rows = %d, want 1", n)
				}
			})
		}
	})

	t.Run("continuation delete fault rolls everything back", func(t *testing.T) {
		s, in, path := t11MixedSetup(t, "delete-fault")
		f := t11LegacySuccess(in, path, 4)
		mustExec(t, s, `CREATE TRIGGER t11_fail_legacy_delete BEFORE DELETE ON allocation_continuations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := s.FinalizeFailover(ctx, f)
		mustExec(t, s, `DROP TRIGGER t11_fail_legacy_delete`)
		if err == nil {
			t.Fatal("continuation delete fault unexpectedly committed")
		}
		if errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("delete fault reported as a CAS loss: %v", err)
		}
		binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("rolled-back terminal moved the provider: %+v, %v", binding, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 1 {
			t.Fatalf("rolled-back terminal deleted the continuation: %d", n)
		}
		request, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || request.Status != "inflight" || request.FinalizationHash != nil {
			t.Fatalf("request terminal leaked: %+v, %v", request, err)
		}
		attempts, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || attempts[1].Status != "inflight" {
			t.Fatalf("attempt terminal leaked: %+v, %v", attempts, err)
		}
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || state.Continuation == nil {
			t.Fatalf("load after delete fault = %+v, %v", state, err)
		}
		if _, err := s.FinalizeFailover(ctx, f); err != nil {
			t.Fatalf("retry after delete fault: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 0 {
			t.Fatalf("retry after delete fault left %d continuations", n)
		}
	})

	t.Run("observation write fault rolls back the clear", func(t *testing.T) {
		s, in, path := t11MixedSetup(t, "fault")
		f := t11LegacySuccess(in, path, 4)
		mustExec(t, s, `CREATE TRIGGER t11_fail_legacy_clear BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := s.FinalizeFailover(ctx, f)
		mustExec(t, s, `DROP TRIGGER t11_fail_legacy_clear`)
		if err == nil {
			t.Fatal("observation fault unexpectedly committed")
		}
		binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("rolled-back terminal moved the provider: %+v, %v", binding, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 1 {
			t.Fatalf("rolled-back terminal deleted the continuation: %d", n)
		}
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || state.Continuation == nil {
			t.Fatalf("load after fault = %+v, %v", state, err)
		}
		request, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || request.Status != "inflight" || request.FinalizationHash != nil {
			t.Fatalf("request terminal leaked: %+v, %v", request, err)
		}
		attempts, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || attempts[1].Status != "inflight" {
			t.Fatalf("attempt terminal leaked: %+v, %v", attempts, err)
		}
		if _, err := s.FinalizeFailover(ctx, f); err != nil {
			t.Fatalf("retry after fault: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint); n != 0 {
			t.Fatalf("retry after fault left %d continuations", n)
		}
		state, err = s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || state.Continuation != nil {
			t.Fatalf("load after retry = %+v, %v", state, err)
		}
	})
}

func TestAllocationFinalizeRejectsStale(t *testing.T) {
	const endpoint = "deepseek"
	ctx := context.Background()

	start := func(t *testing.T, label string) (*Store, TurnStartInput, AllocationPath, int64, string) {
		t.Helper()
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		disk := allocationDiskRevision("t11-stale-" + label)
		rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-stale-"+label)}
		epochs := t10ResolveRules(t, s, disk, rules)
		epoch := t10Epoch(t, epochs, endpoint, "alpha")
		in := t10TurnStart("t11-stale-"+label, "t11-stale-"+label, endpoint, "a", nil,
			[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
			t10Observation())
		commit := t10MustStart(t, s, in)
		t11StartAttempt(t, s, in.Turn, "b", t11AttemptObservation(commit.Path, commit.Path, 2))
		return s, in.Turn, commit.Path, epoch, disk
	}

	proposal := func(in TurnStartInput, confirmed AllocationPath, epoch int64) FailoverFinalization {
		return t11Finalization(in, []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2)), confirmed, &confirmed, "b")
	}
	assertNoRebind := func(t *testing.T, s *Store, in TurnStartInput, result BindingResult, err error, wantMember string, wantRevision int64) {
		t.Helper()
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if result.Moved || result.Owner {
			t.Fatalf("stale finalize published an owner: %+v", result)
		}
		state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: wantMember}) || state.Bindings[0].BindingRevision != wantRevision {
			t.Fatalf("stale finalize changed the binding: %+v, %v", state.Bindings, err)
		}
		binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("stale finalize moved the session provider: %+v, %v", binding, err)
		}
		request, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || request.Status == "inflight" || request.FinalizationHash == nil {
			t.Fatalf("terminal not kept: %+v, %v", request, err)
		}
		attempts, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || attempts[0].Status != "completed" {
			t.Fatalf("attempt not kept: %+v, %v", attempts, err)
		}
	}

	t.Run("binding revision changed", func(t *testing.T) {
		s, in, confirmed, epoch, _ := start(t, "revision")
		t11Exec(t, s, `UPDATE allocation_bindings SET member_id='z',revision=2 WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, endpoint)
		result, err := s.FinalizeFailover(ctx, proposal(in, confirmed, epoch))
		assertNoRebind(t, s, in, result, err, "z", 2)
	})

	t.Run("rule epoch changed", func(t *testing.T) {
		s, in, confirmed, epoch, _ := start(t, "epoch")
		t11Exec(t, s, `UPDATE allocation_rule_epochs SET epoch=? WHERE endpoint_id=? AND group_id='alpha'`, epoch+1, endpoint)
		result, err := s.FinalizeFailover(ctx, proposal(in, confirmed, epoch))
		assertNoRebind(t, s, in, result, err, "a", 1)
	})

	t.Run("publication pending", func(t *testing.T) {
		s, in, confirmed, epoch, disk := start(t, "pending")
		if err := s.StageAllocationRules(ctx, AllocationPublication{
			BaseDiskRevision:      disk,
			CandidateDiskRevision: allocationDiskRevision("t11-stale-pending-candidate"),
			Rules:                 []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-stale-v2")},
		}); err != nil {
			t.Fatal(err)
		}
		result, err := s.FinalizeFailover(ctx, proposal(in, confirmed, epoch))
		assertNoRebind(t, s, in, result, err, "a", 1)
	})

	t.Run("non-success terminals never move", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*FailoverFinalization)
		}{
			{"failed", func(f *FailoverFinalization) {
				f.Completion.Status = "failed"
				f.Completion.ErrorCode = t11StringPtr("upstream_error")
				f.EffectiveProvider = nil
				f.EffectiveUpstream = nil
				f.FinalAttempt.Status = "failed"
				f.FinalAttempt.ErrorCode = t11StringPtr("upstream_error")
			}},
			{"cancelled", func(f *FailoverFinalization) {
				f.Completion.Status = "cancelled"
				f.EffectiveProvider = nil
				f.EffectiveUpstream = nil
				f.FinalAttempt.Status = "cancelled"
			}},
			{"http 200 without completed confirmation", func(f *FailoverFinalization) {
				f.Completion.UpstreamStatus = ptrI(200)
				f.Completion.Status = "failed"
				f.Completion.ErrorCode = t11StringPtr("upstream_protocol_mismatch")
				f.EffectiveProvider = nil
				f.EffectiveUpstream = nil
				f.FinalAttempt.Status = "failed"
				f.FinalAttempt.UpstreamStatus = ptrI(200)
				f.FinalAttempt.ErrorCode = t11StringPtr("upstream_protocol_mismatch")
			}},
			{"completed with a relay error", func(f *FailoverFinalization) {
				f.Completion.ErrorCode = t11StringPtr("downstream_write_failed")
				f.FinalAttempt.ErrorCode = t11StringPtr("downstream_write_failed")
				f.EffectiveProvider = nil
				f.EffectiveUpstream = nil
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, in, confirmed, epoch, _ := start(t, "status-"+strings.ReplaceAll(tc.name, " ", "-"))
				f := proposal(in, confirmed, epoch)
				tc.mutate(&f)
				result, err := s.FinalizeFailover(ctx, f)
				if err != nil {
					t.Fatalf("finalize: %v", err)
				}
				if result.Moved || result.Owner {
					t.Fatalf("non-success published an owner: %+v", result)
				}
				state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, endpoint)
				if err != nil || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Bindings[0].BindingRevision != 1 {
					t.Fatalf("non-success moved the binding: %+v, %v", state.Bindings, err)
				}
				request, err := s.LoadTurnRequest(ctx, in.RequestID)
				if err != nil || request.Status == "inflight" {
					t.Fatalf("terminal not written: %+v, %v", request, err)
				}
				if request.EffectiveProvider != nil {
					t.Fatalf("non-success claimed an effective target: %+v", request)
				}
			})
		}

		t.Run("local capacity full", func(t *testing.T) {
			// A zero-send local ending has no attempt row. It still must not
			// move any node even when a proposal is attached.
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			disk := allocationDiskRevision("t11-stale-local-capacity")
			rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t11-stale-local-capacity")}
			epochs := t10ResolveRules(t, s, disk, rules)
			epoch := t10Epoch(t, epochs, endpoint, "alpha")
			in := t10TurnStart("t11-local-capacity", "t11-local-capacity", endpoint, "a", nil,
				[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
				t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
				t10Observation())
			t10MustStart(t, s, in)
			c := Completion{
				RequestID: in.Turn.RequestID, FinishedAtMS: ptrI(2000), Status: "failed", CommitState: "no",
				DispatchStarted: boolPtr(false), ErrorCode: t11StringPtr("provider_capacity_full"),
			}
			proposed := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", epoch, 2))
			f := FailoverFinalization{Completion: c, State: "failed", Allocation: &AllocationFinalization{
				Decisions: []AllocationDecision{t10Decision("alpha", "provider", "b", epoch, 1)},
				Path:      proposed,
			}}
			result, err := s.FinalizeFailover(ctx, f)
			if err != nil {
				t.Fatalf("local ending: %v", err)
			}
			if result.Moved || result.Owner {
				t.Fatalf("local ending published an owner: %+v", result)
			}
			state, err := s.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
			if err != nil || state.Bindings[0].BindingRevision != 1 || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) {
				t.Fatalf("local ending moved nodes: %+v, %v", state.Bindings, err)
			}
		})
	})
}

func TestAllocationFinalizationDigestCompatible(t *testing.T) {
	const (
		legacyGolden = `{"Completion":{"RequestID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","FinishedAtMS":2000,"DispatchAtMS":null,"FirstByteAtMS":null,"RecoveredAtMS":null,"DurationMS":null,"TTFTMS":null,"CommitState":"yes","Status":"completed","UpstreamStatus":null,"ErrorCode":null,"Usage":{"PromptTokens":null,"CachedTokens":null,"OutputTokens":null,"State":null}},"FinalAttempt":{"RequestID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Number":1,"FinishedAtMS":2000,"Status":"completed","CommitState":"yes","UpstreamStatus":null,"TTFTMS":null,"ErrorCode":null,"Usage":{"PromptTokens":null,"CachedTokens":null,"OutputTokens":null,"State":null}},"EffectiveProvider":"b","EffectiveUpstream":"upstream","State":"used"}`
		legacyHash   = "77b828c390b0fdc0b991eac8294071abc93c23b7834461bc5246dd1630affbca"
	)
	legacy := FailoverFinalization{
		Completion:        Completion{RequestID: strings.Repeat("a", 32), FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"},
		FinalAttempt:      &AttemptOutcome{RequestID: strings.Repeat("a", 32), Number: 1, FinishedAtMS: 2000, Status: "completed", CommitState: "yes"},
		EffectiveProvider: t11StringPtr("b"), EffectiveUpstream: t11StringPtr("upstream"), State: "used",
	}
	legacy.AllocationTargetGuard = func(string) bool { t.Error("pure legacy invoked allocation guard"); return false }
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != legacyGolden {
		t.Fatalf("legacy finalization bytes changed:\n got %s", raw)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != legacyHash {
		t.Fatalf("legacy finalization hash = %s", hex.EncodeToString(sum[:]))
	}

	// The stored digest of a legacy finalization is exactly that frozen hash.
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := fixtureStart("t11-digest", "t11-digest", "a")
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.StartAttempt(ctx, startedAttempt(in, 1, "b")); err != nil {
		t.Fatal(err)
	}
	stored := legacy
	stored.Completion.RequestID = in.RequestID
	stored.FinalAttempt.RequestID = in.RequestID
	stored.MoveBinding = true
	if _, err := s.FinalizeFailover(ctx, stored); err != nil {
		t.Fatalf("legacy finalize: %v", err)
	}
	// The stored digest is the SHA256 of the frozen legacy byte shape with only
	// the request id substituted, not a hash of the new struct definition.
	forRequest := strings.ReplaceAll(legacyGolden, strings.Repeat("a", 32), in.RequestID)
	storedRaw, err := json.Marshal(stored)
	if err != nil || string(storedRaw) != forRequest {
		t.Fatalf("legacy payload bytes changed with the new fields: %s, %v", storedRaw, err)
	}
	wantSum := sha256.Sum256([]byte(forRequest))
	wantHash := hex.EncodeToString(wantSum[:])
	request, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || request.FinalizationHash == nil || *request.FinalizationHash != wantHash {
		t.Fatalf("legacy stored digest = %+v, %v, want %s", request.FinalizationHash, err, wantHash)
	}
	// The legacy provider/model exception still moves its binding.
	binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("legacy MoveBinding exception lost: %+v, %v", binding, err)
	}

	// A different allocation payload is a different finalization.
	other := stored
	other.Allocation = &AllocationFinalization{
		Decisions: []AllocationDecision{t10Decision("alpha", "provider", "b", 1, 1)},
		Path:      t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", 1, 2)),
	}
	if _, err := s.FinalizeFailover(ctx, other); err == nil {
		t.Fatal("different allocation payload accepted as the same finalization")
	}
}

func TestAllocationFinalizeTargetGuard(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"missing", "false", "pending", "unknown_active", "omitted_record"} {
		t.Run(kind, func(t *testing.T) {
			label := "guard-" + kind
			s, in, path := t11MixedSetup(t, label)
			f := t11LegacySuccess(in, path, 4)
			calls := 0
			f.AllocationTargetGuard = func(revision string) bool {
				calls++
				if revision != allocationDiskRevision("t11-mixed-"+label) {
					t.Errorf("guard received admission revision instead of active disk: %s", revision)
				}
				return false
			}
			switch kind {
			case "missing":
				f.AllocationTargetGuard = nil
			case "pending":
				mustStageAllocationRules(t, s, AllocationPublication{
					BaseDiskRevision:      allocationDiskRevision("t11-mixed-" + label),
					CandidateDiskRevision: allocationDiskRevision("next"),
					Rules:                 []routepolicy.RuleIdentity{t10Rule("deepseek", "alpha", "t11-mixed-"+label)},
				})
			case "unknown_active":
				mustExec(t, s, `UPDATE allocation_publication SET active_disk_revision=NULL WHERE singleton=1`)
			case "omitted_record":
				// The durable allocation fact, not either optional input field,
				// protects even a final attempt that has left the subtree.
				f.AllocationRecord = nil
			}
			f.Completion.Usage = CompletionUsage{PromptTokens: ptrI(7), OutputTokens: ptrI(3), State: t11StringPtr("partial")}
			f.FinalAttempt.Usage = f.Completion.Usage
			raw, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(raw)
			result, err := s.FinalizeFailover(ctx, f)
			if err != nil || result.Moved || result.Owner {
				t.Fatalf("rejected target = %+v, %v", result, err)
			}
			if (kind == "pending" || kind == "unknown_active") && calls != 0 {
				t.Fatal("guard ran before durable publication was settled")
			}
			binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
			if err != nil || binding.ProviderID != "a" {
				t.Fatalf("guard moved legacy provider: %+v, %v", binding, err)
			}
			state, err := s.LoadAllocationState(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
			if err != nil || state.Continuation == nil || !allocationPathEqual(state.Continuation, &path) || state.Bindings[0].BindingRevision != 1 {
				t.Fatalf("guard changed nodes/continuation: %+v, %v", state, err)
			}
			record, err := s.LoadAllocationRecord(ctx, in.RequestID)
			if err != nil || record == nil || record.State != "invalidated" || record.Reason != "target_removed" || !allocationPathEqual(record.Path, &path) {
				t.Fatalf("guard terminal record = %+v, %v", record, err)
			}
			request, err := s.LoadTurnRequest(ctx, in.RequestID)
			if err != nil || request.Status != "completed" || request.FinalizationHash == nil || *request.FinalizationHash != hex.EncodeToString(sum[:]) || request.PromptTokens == nil || *request.PromptTokens != 7 {
				t.Fatalf("real terminal/digest/usage lost: %+v, %v", request, err)
			}
			before, _ := json.Marshal(record)
			// No guard or mutation is legal after the canonical digest matches
			// an already terminal request, even if its target is restored.
			f.AllocationTargetGuard = func(string) bool { t.Error("terminal retry reran guard"); return true }
			mustExec(t, s, `CREATE TRIGGER t16_no_terminal_rewrite BEFORE UPDATE ON request_allocations BEGIN SELECT RAISE(ABORT,'test'); END`)
			retry, err := s.FinalizeFailover(ctx, f)
			if err != nil || !retry.AlreadyFinalized || retry.Owner || retry.Moved {
				t.Fatalf("invalidated retry = %+v, %v", retry, err)
			}
			after, err := s.LoadAllocationRecord(ctx, in.RequestID)
			afterRaw, _ := json.Marshal(after)
			if err != nil || string(before) != string(afterRaw) {
				t.Fatal("terminal retry rewrote the allocation record")
			}
			changed := f
			changed.State = "not_needed"
			if _, err := s.FinalizeFailover(ctx, changed); err == nil {
				t.Fatal("different terminal digest accepted")
			}
		})
	}
}
