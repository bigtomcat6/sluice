package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"sluice/internal/routepolicy"
)

const t15Endpoint = fixtureLocalModel

type t15Fixture struct {
	store     *Store
	path      string
	hash      string
	session   string
	requestID string
}

func newT15Fixture(t *testing.T, label string) *t15Fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	session := "t15-" + label
	rules := []routepolicy.RuleIdentity{t10Rule(t15Endpoint, "alpha", "t15-"+label)}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t15-"+label), rules)
	epoch := t10Epoch(t, epochs, t15Endpoint, "alpha")
	in := t10TurnStart("t15-"+label+"-seed", session, t15Endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	t10MustStart(t, s, in)
	return &t15Fixture{store: s, path: path, hash: in.Turn.Binding.SessionHash, session: session, requestID: in.Turn.RequestID}
}

func (f *t15Fixture) legacyInput(request, provider, model, kind, decision string) TurnStartInput {
	in := fixtureStart(request, f.session, provider)
	in.Binding.EndpointID = t15Endpoint
	in.Binding.ModelID = model
	in.TurnKind = kind
	in.Decision = decision
	return in
}

func t15AllocationState(t *testing.T, s *Store, hash, endpoint string) AllocationState {
	t.Helper()
	state, err := s.LoadAllocationState(context.Background(), hash, endpoint)
	if err != nil {
		t.Fatalf("load allocation state: %v", err)
	}
	return state
}

func t15ContinuationRows(t *testing.T, s *Store, hash, endpoint string) int {
	t.Helper()
	return countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, hash, endpoint)
}

func t15SeedContinuation(t *testing.T, s *Store, hash, endpoint, provider, model, head string, path AllocationPath) {
	t.Helper()
	raw, err := allocationPathJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?)`,
		hash, endpoint, provider, model, head, raw); err != nil {
		t.Fatal(err)
	}
}

func t15AssertNodesSurvive(t *testing.T, state AllocationState, head string) {
	t.Helper()
	if state.HeadRequestID == nil || *state.HeadRequestID != head {
		t.Fatalf("head = %v, want %s", state.HeadRequestID, head)
	}
	if len(state.Bindings) != 1 || state.Bindings[0].GroupID != "alpha" ||
		state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) ||
		state.Bindings[0].BindingRevision != 1 {
		t.Fatalf("node binding = %+v", state.Bindings)
	}
	if state.Continuation != nil {
		t.Fatalf("stale continuation survived: %+v", state.Continuation)
	}
}

func TestAllocationLegacyHeadClearsStaleContinuation(t *testing.T) {
	cases := []struct {
		name, provider, model, kind, decision string
	}{
		{"same provider and model", "a", fixtureUpstreamGo, "new_turn", "same_provider"},
		{"continuation kind and same target", "a", fixtureUpstreamGo, "continuation", "turn_continuation"},
		{"pinned other provider", "c", fixtureUpstreamGo, "new_turn", "follow_selection"},
		{"other model", "a", "m2", "new_turn", "follow_selection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newT15Fixture(t, "clears-"+tc.name)
			before := t15AllocationState(t, f.store, f.hash, t15Endpoint)
			if before.HeadRequestID == nil || *before.HeadRequestID != f.requestID || before.Continuation == nil {
				t.Fatalf("initial state = %+v", before)
			}
			in := f.legacyInput("t15-clears-"+tc.name, tc.provider, tc.model, tc.kind, tc.decision)
			if err := f.store.StartTurn(context.Background(), in); err != nil {
				t.Fatalf("legacy start: %v", err)
			}
			state := t15AllocationState(t, f.store, f.hash, t15Endpoint)
			t15AssertNodesSurvive(t, state, in.RequestID)
			if n := t15ContinuationRows(t, f.store, f.hash, t15Endpoint); n != 0 {
				t.Fatalf("continuation rows = %d, want 0", n)
			}
			binding, err := f.store.LoadTurnBinding(context.Background(), f.hash, t15Endpoint)
			if err != nil || binding.ProviderID != tc.provider || binding.ModelID != tc.model {
				t.Fatalf("new binding = %+v, %v", binding, err)
			}
			request, err := f.store.LoadTurnRequest(context.Background(), in.RequestID)
			if err != nil || request.Status != "inflight" {
				t.Fatalf("new request = %+v, %v", request, err)
			}
		})
	}
}

func TestAllocationLegacyHeadScopeFence(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{
		t10Rule(t15Endpoint, "alpha", "t15-scope-target"),
		t10Rule("other", "beta", "t15-scope-other"),
	}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t15-scope"), rules)
	alpha, beta := t10Epoch(t, epochs, t15Endpoint, "alpha"), t10Epoch(t, epochs, "other", "beta")
	target := t10TurnStart("t15-scope-target", "t15-scope-target-session", t15Endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", alpha, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", alpha, 1)),
		t10Observation())
	t10MustStart(t, s, target)
	neighbor := t10TurnStart("t15-scope-neighbor", "t15-scope-neighbor-session", t15Endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", alpha, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", alpha, 1)),
		t10Observation())
	t10MustStart(t, s, neighbor)
	cross := t10TurnStart("t15-scope-cross", "t15-scope-target-session", "other", "a", nil,
		[]AllocationDecision{t10Decision("beta", "provider", "a", beta, 0)},
		t10Path(t10Node("route[0]/group:beta", "beta", "provider", "a", beta, 1)),
		t10Observation())
	t10MustStart(t, s, cross)
	neighborPath := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", alpha, 1))
	crossPath := t10Path(t10Node("route[0]/group:beta", "beta", "provider", "a", beta, 1))

	move := fixtureStart("t15-scope-move", "t15-scope-target-session", "c")
	move.Binding.EndpointID = t15Endpoint
	move.TurnKind, move.Decision = "new_turn", "follow_selection"
	if err := s.StartTurn(ctx, move); err != nil {
		t.Fatalf("legacy move: %v", err)
	}
	targetState := t15AllocationState(t, s, target.Turn.Binding.SessionHash, t15Endpoint)
	if targetState.HeadRequestID == nil || *targetState.HeadRequestID != move.RequestID ||
		targetState.Continuation != nil || len(targetState.Bindings) != 1 {
		t.Fatalf("target state = %+v", targetState)
	}
	neighborState := t15AllocationState(t, s, neighbor.Turn.Binding.SessionHash, t15Endpoint)
	if neighborState.HeadRequestID == nil || *neighborState.HeadRequestID != neighbor.Turn.RequestID ||
		!allocationPathEqual(neighborState.Continuation, &neighborPath) {
		t.Fatalf("neighbor state = %+v", neighborState)
	}
	crossState := t15AllocationState(t, s, cross.Turn.Binding.SessionHash, "other")
	if crossState.HeadRequestID == nil || *crossState.HeadRequestID != cross.Turn.RequestID ||
		!allocationPathEqual(crossState.Continuation, &crossPath) {
		t.Fatalf("cross-endpoint state = %+v", crossState)
	}
}

func TestAllocationLegacyHeadSameAndDuplicate(t *testing.T) {
	ctx := context.Background()

	t.Run("same head never attempts deletion", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		in := fixtureStart("t15-same-head", "t15-same-head-session", "a")
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		path := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", 1, 1))
		t15SeedContinuation(t, s, in.Binding.SessionHash, t15Endpoint, in.Binding.ProviderID, in.Binding.ModelID, in.RequestID, path)
		mustExec(t, s, `CREATE TRIGGER t15_same_head_delete BEFORE DELETE ON allocation_continuations BEGIN SELECT RAISE(ABORT,'same head deleted'); END`)
		err := s.StartTurn(ctx, in)
		mustExec(t, s, `DROP TRIGGER t15_same_head_delete`)
		requireCode(t, err, CodeRequestExists)
		state := t15AllocationState(t, s, in.Binding.SessionHash, t15Endpoint)
		if state.HeadRequestID == nil || *state.HeadRequestID != in.RequestID || !allocationPathEqual(state.Continuation, &path) {
			t.Fatalf("same-head state = %+v", state)
		}
	})

	t.Run("duplicate request rolls the stale delete back", func(t *testing.T) {
		f := newT15Fixture(t, "duplicate")
		source := fixtureStart("t15-duplicate-source", "t15-duplicate-source-session", "a")
		if err := f.store.StartTurn(ctx, source); err != nil {
			t.Fatal(err)
		}
		in := f.legacyInput("t15-duplicate-source", "c", fixtureUpstreamGo, "new_turn", "follow_selection")
		requireCode(t, f.store.StartTurn(ctx, in), CodeRequestExists)
		state := t15AllocationState(t, f.store, f.hash, t15Endpoint)
		if state.HeadRequestID == nil || *state.HeadRequestID != f.requestID || state.Continuation == nil {
			t.Fatalf("duplicate rollback state = %+v", state)
		}
		binding, err := f.store.LoadTurnBinding(ctx, f.hash, t15Endpoint)
		if err != nil || binding.ProviderID != "a" {
			t.Fatalf("duplicate rollback binding = %+v, %v", binding, err)
		}
		if n := t15ContinuationRows(t, f.store, f.hash, t15Endpoint); n != 1 {
			t.Fatalf("continuation rows = %d, want 1", n)
		}
	})
}

func TestAllocationLegacyHeadWriteFaults(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		setup    []string
		teardown []string
	}{
		{
			name: "continuation delete failure",
			setup: []string{
				`CREATE TRIGGER t15_fail_continuation_delete BEFORE DELETE ON allocation_continuations BEGIN SELECT RAISE(ABORT,'injected'); END`,
			},
			teardown: []string{`DROP TRIGGER t15_fail_continuation_delete`},
		},
		{
			name: "request insert failure",
			setup: []string{
				`CREATE TRIGGER t15_fail_request_insert BEFORE INSERT ON request_records BEGIN SELECT RAISE(ABORT,'injected'); END`,
			},
			teardown: []string{`DROP TRIGGER t15_fail_request_insert`},
		},
		{
			name: "commit failure",
			setup: []string{
				`CREATE TABLE t15_commit_fence (request_id TEXT NOT NULL REFERENCES request_records(request_id) DEFERRABLE INITIALLY DEFERRED)`,
				`CREATE TRIGGER t15_fail_commit AFTER INSERT ON request_records BEGIN INSERT INTO t15_commit_fence(request_id) VALUES('` + testID("t15-missing-fence") + `'); END`,
			},
			teardown: []string{`DROP TRIGGER t15_fail_commit`, `DROP TABLE t15_commit_fence`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newT15Fixture(t, "fault-"+tc.name)
			for _, stmt := range tc.setup {
				mustExec(t, f.store, stmt)
			}
			in := f.legacyInput("t15-fault-"+tc.name, "c", fixtureUpstreamGo, "new_turn", "follow_selection")
			err := f.store.StartTurn(ctx, in)
			for _, stmt := range tc.teardown {
				mustExec(t, f.store, stmt)
			}
			if err == nil {
				t.Fatal("faulty start unexpectedly committed")
			}
			if errors.Is(err, ErrAllocationConflict) {
				t.Fatalf("fault reported as an allocation conflict: %v", err)
			}
			state := t15AllocationState(t, f.store, f.hash, t15Endpoint)
			if state.HeadRequestID == nil || *state.HeadRequestID != f.requestID || state.Continuation == nil {
				t.Fatalf("fault rollback state = %+v", state)
			}
			binding, err := f.store.LoadTurnBinding(ctx, f.hash, t15Endpoint)
			if err != nil || binding.ProviderID != "a" {
				t.Fatalf("fault rollback binding = %+v, %v", binding, err)
			}
			if n := countRows(t, f.store, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.RequestID); n != 0 {
				t.Fatalf("fault left %d request rows", n)
			}
			if n := t15ContinuationRows(t, f.store, f.hash, t15Endpoint); n != 1 {
				t.Fatalf("fault left %d continuation rows", n)
			}
		})
	}
}

func TestAllocationLegacyHeadLateTerminal(t *testing.T) {
	ctx := context.Background()
	s, old, oldPath := t11MixedSetup(t, "t15-late")
	move := fixtureStart("t15-late-legacy", "t11-mixed-t15-late", "c")
	move.Binding.EndpointID = t15Endpoint
	move.TurnKind, move.Decision = "new_turn", "follow_selection"
	if err := s.StartTurn(ctx, move); err != nil {
		t.Fatalf("legacy move: %v", err)
	}
	state := t15AllocationState(t, s, old.Binding.SessionHash, t15Endpoint)
	if state.HeadRequestID == nil || *state.HeadRequestID != move.RequestID || state.Continuation != nil {
		t.Fatalf("legacy move state = %+v", state)
	}

	var epoch int64
	if err := s.db.QueryRow(`SELECT epoch FROM allocation_rule_epochs WHERE endpoint_id=? AND group_id='alpha'`, t15Endpoint).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	head := move.RequestID
	next := t10TurnStart("t15-late-new", "t11-mixed-t15-late", t15Endpoint, "a", &head,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 1)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 2)),
		t10Observation())
	t10MustStart(t, s, next)

	f := t11LegacySuccess(old, oldPath, 4)
	result, err := s.FinalizeFailover(ctx, f)
	if err != nil {
		t.Fatalf("late terminal: %v", err)
	}
	if result.Moved || result.Owner {
		t.Fatalf("late terminal owned the new head: %+v", result)
	}
	final := t15AllocationState(t, s, old.Binding.SessionHash, t15Endpoint)
	if final.HeadRequestID == nil || *final.HeadRequestID != next.Turn.RequestID || final.Continuation == nil ||
		len(final.Continuation.Nodes) != 1 || final.Continuation.Nodes[0].BindingRevision != 2 {
		t.Fatalf("new head path after late terminal = %+v", final)
	}
	if n := t15ContinuationRows(t, s, old.Binding.SessionHash, t15Endpoint); n != 1 {
		t.Fatalf("late terminal left %d continuations", n)
	}
}

func TestAllocationLegacyHeadFailureAndRestart(t *testing.T) {
	for _, status := range []string{"failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			f := newT15Fixture(t, "restart-"+status)
			in := f.legacyInput("t15-restart-"+status, "c", fixtureUpstreamGo, "new_turn", "follow_selection")
			if err := f.store.StartTurn(ctx, in); err != nil {
				t.Fatalf("legacy start: %v", err)
			}
			if err := f.store.Complete(ctx, Completion{
				RequestID: in.RequestID, FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 10),
				Status: status, CommitState: "no", ErrorCode: t10StringPtr("upstream_error"),
			}); err != nil {
				t.Fatalf("complete %s: %v", status, err)
			}
			state := t15AllocationState(t, f.store, f.hash, t15Endpoint)
			t15AssertNodesSurvive(t, state, in.RequestID)

			restarted, err := Open(f.path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { restarted.Close() })
			state = t15AllocationState(t, restarted, f.hash, t15Endpoint)
			t15AssertNodesSurvive(t, state, in.RequestID)
			if n := t15ContinuationRows(t, restarted, f.hash, t15Endpoint); n != 0 {
				t.Fatalf("restart left %d continuations", n)
			}
		})
	}
}
