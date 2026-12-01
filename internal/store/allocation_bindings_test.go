package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/routepolicy"
)

func t10Rule(endpoint, group, fingerprint string) routepolicy.RuleIdentity {
	return routepolicy.RuleIdentity{EndpointID: endpoint, GroupID: group, Fingerprint: allocationFingerprint(fingerprint)}
}

func t10ResolveRules(t *testing.T, s *Store, diskRevision string, rules []routepolicy.RuleIdentity) map[string]int64 {
	t.Helper()
	epochs, err := s.ResolveAllocationRules(context.Background(), diskRevision, rules)
	if err != nil {
		t.Fatalf("resolve allocation rules: %v", err)
	}
	out := make(map[string]int64, len(epochs))
	for _, epoch := range epochs {
		out[epoch.EndpointID+"\x00"+epoch.GroupID] = epoch.Epoch
	}
	return out
}

func t10Epoch(t *testing.T, epochs map[string]int64, endpoint, group string) int64 {
	t.Helper()
	epoch, ok := epochs[endpoint+"\x00"+group]
	if !ok {
		t.Fatalf("missing epoch for %s/%s", endpoint, group)
	}
	return epoch
}

func t10Node(nodeKey, group, memberKind, memberID string, epoch, revision int64) AllocationStep {
	return AllocationStep{
		NodeKey:         nodeKey,
		GroupID:         group,
		Member:          AllocationMember{Kind: memberKind, ID: memberID},
		RuleEpoch:       epoch,
		BindingRevision: revision,
	}
}

func t10Decision(group, memberKind, memberID string, epoch, expectedRevision int64) AllocationDecision {
	return AllocationDecision{
		GroupID:          group,
		Member:           AllocationMember{Kind: memberKind, ID: memberID},
		RuleEpoch:        epoch,
		ExpectedRevision: expectedRevision,
	}
}

func t10Path(nodes ...AllocationStep) AllocationPath {
	source := []routepolicy.Step{
		{Kind: routepolicy.StepRoute, Index: 0},
		{Kind: routepolicy.StepGroup, ID: nodes[0].GroupID},
		{Kind: routepolicy.StepMember, Index: 0},
	}
	for _, node := range nodes[1:] {
		source = append(source,
			routepolicy.Step{Kind: routepolicy.StepGroup, ID: node.GroupID},
			routepolicy.Step{Kind: routepolicy.StepMember, Index: 0},
		)
	}
	return AllocationPath{Source: source, Nodes: nodes}
}

func t10TurnStart(request, session, endpoint, provider string, expectedHead *string, decisions []AllocationDecision, path AllocationPath, observation *AllocationRecord) AllocationTurnStart {
	turn := fixtureStart(request, session, provider)
	turn.Binding.EndpointID = endpoint
	return AllocationTurnStart{
		Turn:         turn,
		ExpectedHead: expectedHead,
		Decisions:    decisions,
		Path:         path,
		Observation:  observation,
	}
}

func t10Observation() *AllocationRecord {
	return &AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial"}
}

func t10MustStart(t *testing.T, s *Store, in AllocationTurnStart) AllocationCommit {
	t.Helper()
	commit, err := s.StartAllocationTurn(context.Background(), in)
	if err != nil {
		t.Fatalf("start allocation turn: %v", err)
	}
	return commit
}

func TestAllocationInitialPathCAS(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t10-alpha")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-cas"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")

	inputs := make([]AllocationTurnStart, 2)
	members := []string{"a", "b"}
	for i, member := range members {
		request := []string{"t10-cas-a", "t10-cas-b"}[i]
		inputs[i] = t10TurnStart(request, "t10-cas-session", endpoint, member, nil,
			[]AllocationDecision{t10Decision("alpha", "provider", member, epoch, 0)},
			t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", member, epoch, 1)),
			t10Observation())
	}

	start := make(chan struct{})
	errs := make([]error, len(inputs))
	var wg sync.WaitGroup
	for i := range inputs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = s.StartAllocationTurn(context.Background(), inputs[i])
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			if winner >= 0 {
				t.Fatalf("both first writers won: %v", errs)
			}
			winner = i
			continue
		}
		if !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("loser error = %v, want ErrAllocationConflict", err)
		}
	}
	if winner < 0 {
		t.Fatalf("no first writer won: %v", errs)
	}
	loser := 1 - winner
	win, lose := inputs[winner], inputs[loser]

	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, win.Turn.RequestID); n != 1 {
		t.Fatalf("winner request rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, lose.Turn.RequestID); n != 0 {
		t.Fatalf("loser request rows = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, win.Turn.Binding.SessionHash, endpoint); n != 1 {
		t.Fatalf("binding rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, win.Turn.Binding.SessionHash, endpoint); n != 1 {
		t.Fatalf("continuation rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, win.Turn.RequestID); n != 1 {
		t.Fatalf("winner observation rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, lose.Turn.RequestID); n != 0 {
		t.Fatalf("loser observation rows = %d, want 0", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE head_request_id=?`, lose.Turn.RequestID); n != 0 {
		t.Fatalf("loser continuation rows = %d, want 0", n)
	}

	state, err := s.LoadAllocationState(context.Background(), win.Turn.Binding.SessionHash, endpoint)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.HeadRequestID == nil || *state.HeadRequestID != win.Turn.RequestID {
		t.Fatalf("head = %v, want %s", state.HeadRequestID, win.Turn.RequestID)
	}
	if len(state.Bindings) != 1 {
		t.Fatalf("state bindings = %+v, want one", state.Bindings)
	}
	wantMember := AllocationMember{Kind: "provider", ID: members[winner]}
	if state.Bindings[0].GroupID != "alpha" || state.Bindings[0].Member != wantMember || state.Bindings[0].RuleEpoch != epoch || state.Bindings[0].BindingRevision != 1 {
		t.Fatalf("state binding = %+v, want alpha/%+v epoch %d revision 1", state.Bindings[0], wantMember, epoch)
	}
	if state.Continuation == nil || len(state.Continuation.Nodes) != 1 || state.Continuation.Nodes[0].Member != wantMember {
		t.Fatalf("continuation = %+v, want winning member", state.Continuation)
	}

	record, err := s.LoadAllocationRecord(context.Background(), win.Turn.RequestID)
	if err != nil || record == nil || record.Path == nil || len(record.Path.Nodes) != 1 || record.Path.Nodes[0].Member != wantMember {
		t.Fatalf("observation = %+v, %v", record, err)
	}
}

func TestAllocationInitialNestedAtomicity(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{
		t10Rule(endpoint, "outer", "t10-outer"),
		t10Rule(endpoint, "inner", "t10-inner"),
		t10Rule(endpoint, "unused", "t10-unused"),
	}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-nested"), rules)
	outer, inner := t10Epoch(t, epochs, endpoint, "outer"), t10Epoch(t, epochs, endpoint, "inner")
	nodes := []AllocationStep{
		t10Node("route[0]/group:outer", "outer", "provider", "a", outer, 1),
		t10Node("route[0]/group:outer/group:inner", "inner", "group", "leafgroup", inner, 1),
	}
	decisions := []AllocationDecision{
		t10Decision("outer", "provider", "a", outer, 0),
		t10Decision("inner", "group", "leafgroup", inner, 0),
	}

	t.Run("success writes every selected nested node with the request and observation", func(t *testing.T) {
		in := t10TurnStart("t10-nested-ok", "t10-nested-ok-session", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
		commit := t10MustStart(t, s, in)
		if len(commit.Path.Nodes) != 2 || commit.Path.Nodes[0].BindingRevision != 1 || commit.Path.Nodes[1].BindingRevision != 1 ||
			commit.Path.Nodes[0].RuleEpoch != outer || commit.Path.Nodes[1].RuleEpoch != inner {
			t.Fatalf("commit path = %+v", commit.Path)
		}
		state, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
		if err != nil || state.Continuation == nil || len(state.Continuation.Nodes) != 2 {
			t.Fatalf("state = %+v, %v", state, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, in.Turn.Binding.SessionHash, endpoint); n != 2 {
			t.Fatalf("binding rows = %d, want 2", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE group_id='unused'`); n != 0 {
			t.Fatalf("unselected branch rows = %d, want 0", n)
		}
		record, err := s.LoadAllocationRecord(context.Background(), in.Turn.RequestID)
		if err != nil || record == nil || record.Path == nil || len(record.Path.Nodes) != 2 {
			t.Fatalf("observation = %+v, %v", record, err)
		}
	})

	t.Run("head conflict rolls back before any row", func(t *testing.T) {
		old := fixtureStart("t10-nested-head-old", "t10-nested-head-session", "a")
		if err := s.StartTurn(context.Background(), old); err != nil {
			t.Fatal(err)
		}
		in := t10TurnStart("t10-nested-head-new", "t10-nested-head-session", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
		if _, err := s.StartAllocationTurn(context.Background(), in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("head conflict error = %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.Turn.RequestID); n != 0 {
			t.Fatalf("head conflict request rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, in.Turn.Binding.SessionHash); n != 0 {
			t.Fatalf("head conflict binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.Turn.RequestID); n != 0 {
			t.Fatalf("head conflict observation rows = %d", n)
		}
		state, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
		if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != old.RequestID {
			t.Fatalf("head changed: %+v, %v", state, err)
		}
	})

	t.Run("rule epoch conflict rolls back", func(t *testing.T) {
		stale := []AllocationDecision{
			t10Decision("outer", "provider", "a", outer+100, 0),
			t10Decision("inner", "group", "leafgroup", inner, 0),
		}
		in := t10TurnStart("t10-nested-epoch", "t10-nested-epoch-session", endpoint, "a", nil, stale, t10Path(nodes...), t10Observation())
		if _, err := s.StartAllocationTurn(context.Background(), in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("epoch conflict error = %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.Turn.RequestID); n != 0 {
			t.Fatalf("epoch conflict request rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, in.Turn.Binding.SessionHash); n != 0 {
			t.Fatalf("epoch conflict binding rows = %d", n)
		}
	})

	t.Run("binding revision conflict rolls back", func(t *testing.T) {
		first := t10TurnStart("t10-nested-rev-1", "t10-nested-rev-session", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
		t10MustStart(t, s, first)
		staleDecisions := []AllocationDecision{
			t10Decision("outer", "provider", "b", outer, 99),
			t10Decision("inner", "group", "leafgroup", inner, 1),
		}
		staleNodes := []AllocationStep{
			t10Node("route[0]/group:outer", "outer", "provider", "b", outer, 2),
			t10Node("route[0]/group:outer/group:inner", "inner", "group", "leafgroup", inner, 2),
		}
		head := first.Turn.RequestID
		in := t10TurnStart("t10-nested-rev-2", "t10-nested-rev-session", endpoint, "b", &head, staleDecisions, t10Path(staleNodes...), t10Observation())
		if _, err := s.StartAllocationTurn(context.Background(), in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("revision conflict error = %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.Turn.RequestID); n != 0 {
			t.Fatalf("revision conflict request rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='outer' AND member_id='b'`, in.Turn.Binding.SessionHash, endpoint); n != 0 {
			t.Fatalf("revision conflict changed member rows = %d", n)
		}
		state, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
		if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != first.Turn.RequestID {
			t.Fatalf("revision conflict moved head: %+v, %v", state, err)
		}
	})

	t.Run("observation write fault rolls back the whole turn", func(t *testing.T) {
		in := t10TurnStart("t10-nested-fault", "t10-nested-fault-session", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
		mustExec(t, s, `CREATE TRIGGER t10_fail_observation BEFORE INSERT ON request_allocations BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_, err := s.StartAllocationTurn(context.Background(), in)
		mustExec(t, s, `DROP TRIGGER t10_fail_observation`)
		if err == nil {
			t.Fatal("observation fault unexpectedly committed")
		}
		if errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("observation write fault reported as a conflict: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE session_hash=?`, in.Turn.Binding.SessionHash); n != 0 {
			t.Fatalf("fault session binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.Turn.RequestID); n != 0 {
			t.Fatalf("fault request rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, in.Turn.Binding.SessionHash); n != 0 {
			t.Fatalf("fault binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, in.Turn.Binding.SessionHash); n != 0 {
			t.Fatalf("fault continuation rows = %d", n)
		}
		// The rolled-back key must still be startable.
		t10MustStart(t, s, in)
	})

	t.Run("pending publication is a CAS fence", func(t *testing.T) {
		fenced := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		base := allocationDiskRevision("t10-fence-base")
		candidate := allocationDiskRevision("t10-fence-candidate")
		fencedEpochs := t10ResolveRules(t, fenced, base, rules)
		if err := fenced.StageAllocationRules(context.Background(), AllocationPublication{BaseDiskRevision: base, CandidateDiskRevision: candidate, Rules: rules}); err != nil {
			t.Fatal(err)
		}
		in := t10TurnStart("t10-fence", "t10-fence-session", endpoint, "a", nil,
			[]AllocationDecision{
				t10Decision("outer", "provider", "a", t10Epoch(t, fencedEpochs, endpoint, "outer"), 0),
				t10Decision("inner", "group", "leafgroup", t10Epoch(t, fencedEpochs, endpoint, "inner"), 0),
			}, t10Path(nodes...), t10Observation())
		if _, err := fenced.StartAllocationTurn(context.Background(), in); !errors.Is(err, ErrAllocationConflict) {
			t.Fatalf("pending publication error = %v", err)
		}
		if n := countRows(t, fenced, `SELECT COUNT(*) FROM request_records`); n != 0 {
			t.Fatalf("pending publication request rows = %d", n)
		}
		if _, err := fenced.ResolveAllocationRules(context.Background(), base, rules); err != nil {
			t.Fatal(err)
		}
		t10MustStart(t, fenced, in)
	})

	t.Run("malformed stored continuation fails closed", func(t *testing.T) {
		in := t10TurnStart("t10-nested-corrupt", "t10-nested-corrupt-session", endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
		t10MustStart(t, s, in)
		if _, err := s.db.Exec(`UPDATE allocation_continuations SET path_json='{}' WHERE session_hash=?`, in.Turn.Binding.SessionHash); err != nil {
			t.Fatal(err)
		}
		_, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
		requireCode(t, err, CodeSchemaMalformed)
	})
}

func TestAllocationBindingIdentityIsolation(t *testing.T) {
	const deepseek, openrouter = "deepseek", "openrouter"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{
		t10Rule(deepseek, "alpha", "t10-iso-alpha"),
		t10Rule(openrouter, "alpha", "t10-iso-alpha"),
		t10Rule(deepseek, "beta", "t10-iso-beta"),
	}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-iso"), rules)
	alphaD, alphaO, betaD := t10Epoch(t, epochs, deepseek, "alpha"), t10Epoch(t, epochs, openrouter, "alpha"), t10Epoch(t, epochs, deepseek, "beta")

	start := func(request, session, endpoint, group, member string, epoch, expected int64, head *string) AllocationTurnStart {
		return t10TurnStart(request, session, endpoint, member, head,
			[]AllocationDecision{t10Decision(group, "provider", member, epoch, expected)},
			t10Path(t10Node("route[0]/group:"+group, group, "provider", member, epoch, expected+1)),
			t10Observation())
	}

	t10MustStart(t, s, start("t10-iso-a1", "t10-iso-a", deepseek, "alpha", "a", alphaD, 0, nil))
	commit := t10MustStart(t, s, start("t10-iso-a2", "t10-iso-a", deepseek, "alpha", "a", alphaD, 1, t10StringPtr(testID("t10-iso-a1"))))
	if commit.Path.Nodes[0].BindingRevision != 2 {
		t.Fatalf("reused binding revision = %d, want 2", commit.Path.Nodes[0].BindingRevision)
	}
	t10MustStart(t, s, start("t10-iso-a3", "t10-iso-a", openrouter, "alpha", "c", alphaO, 0, nil))
	t10MustStart(t, s, start("t10-iso-b1", "t10-iso-b", deepseek, "alpha", "b", alphaD, 0, nil))
	t10MustStart(t, s, start("t10-iso-a4", "t10-iso-a", deepseek, "beta", "d", betaD, 0, t10StringPtr(testID("t10-iso-a2"))))

	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE endpoint_id=? AND group_id='alpha'`, deepseek); n != 2 {
		t.Fatalf("same route/group rows across sessions = %d, want 2", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE endpoint_id=? AND group_id='alpha'`, openrouter); n != 1 {
		t.Fatalf("other route rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='alpha'`, testHash("t10-iso-a"), deepseek); n != 1 {
		t.Fatalf("reused binding rows = %d, want 1", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, testHash("t10-iso-a"), deepseek); n != 2 {
		t.Fatalf("per-route binding rows = %d, want 2", n)
	}

	stateA, err := s.LoadAllocationState(context.Background(), testHash("t10-iso-a"), deepseek)
	if err != nil {
		t.Fatal(err)
	}
	byGroup := map[string]AllocationStep{}
	for _, binding := range stateA.Bindings {
		byGroup[binding.GroupID] = binding
	}
	if byGroup["alpha"].Member != (AllocationMember{Kind: "provider", ID: "a"}) || byGroup["alpha"].BindingRevision != 2 || byGroup["alpha"].RuleEpoch != alphaD {
		t.Fatalf("reused alpha binding = %+v", byGroup["alpha"])
	}
	if byGroup["beta"].Member != (AllocationMember{Kind: "provider", ID: "d"}) {
		t.Fatalf("beta binding = %+v", byGroup["beta"])
	}
	stateB, err := s.LoadAllocationState(context.Background(), testHash("t10-iso-b"), deepseek)
	if err != nil || len(stateB.Bindings) != 1 || stateB.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("cross-session state = %+v, %v", stateB, err)
	}
	stateO, err := s.LoadAllocationState(context.Background(), testHash("t10-iso-a"), openrouter)
	if err != nil || len(stateO.Bindings) != 1 || stateO.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "c"}) {
		t.Fatalf("cross-route state = %+v, %v", stateO, err)
	}
	empty, err := s.LoadAllocationState(context.Background(), testHash("t10-iso-empty"), deepseek)
	if err != nil || empty.HeadRequestID != nil || empty.Bindings != nil || empty.Continuation != nil {
		t.Fatalf("absent state = %+v, %v", empty, err)
	}

	// A pre-existing provider/model continuation is not an allocation binding.
	legacy := fixtureStart("t10-iso-legacy", "t10-iso-legacy", "legacy")
	if err := s.StartTurn(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}
	legacyState, err := s.LoadAllocationState(context.Background(), legacy.Binding.SessionHash, deepseek)
	if err != nil {
		t.Fatal(err)
	}
	if legacyState.HeadRequestID == nil || *legacyState.HeadRequestID != legacy.RequestID || len(legacyState.Bindings) != 0 || legacyState.Continuation != nil {
		t.Fatalf("legacy state backfilled allocation data: %+v", legacyState)
	}
	head := legacy.RequestID
	t10MustStart(t, s, start("t10-iso-legacy-new", "t10-iso-legacy", deepseek, "alpha", "a", alphaD, 0, &head))
	after, err := s.LoadAllocationState(context.Background(), legacy.Binding.SessionHash, deepseek)
	if err != nil || len(after.Bindings) != 1 || after.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("legacy provider was copied into allocation nodes: %+v, %v", after, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND member_id='legacy'`, legacy.Binding.SessionHash, deepseek); n != 0 {
		t.Fatalf("legacy member binding rows = %d", n)
	}
}

func TestAllocationLocalEndHasNoBinding(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t10-local-alpha")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-local"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")

	first := t10TurnStart("t10-local-first", "t10-local-session", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		t10Observation())
	t10MustStart(t, s, first)
	stateBefore, err := s.LoadAllocationState(context.Background(), first.Turn.Binding.SessionHash, endpoint)
	if err != nil || stateBefore.Continuation == nil {
		t.Fatalf("initial state = %+v, %v", stateBefore, err)
	}

	end := fixtureStart("t10-local-end", "t10-local-session", "z")
	end.Binding.EndpointID = endpoint
	observation := &AllocationRecord{
		Version: 1, Sequence: 1, Scope: "allocation", State: "waiting_capacity", Reason: "initial",
		Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 1250}},
	}
	completion := Completion{
		RequestID: end.RequestID, Status: "cancelled", CommitState: "no",
		FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 1250), DurationMS: int64Ptr(1250),
		DispatchStarted: boolPtr(false),
	}
	if err := s.RecordAllocationLocalEnd(context.Background(), end, completion, observation); err != nil {
		t.Fatalf("record local end: %v", err)
	}

	record, err := s.LoadTurnRequest(context.Background(), end.RequestID)
	if err != nil || record.Status != "cancelled" || record.AttemptCount != 0 || record.DispatchStarted == nil || *record.DispatchStarted || record.DispatchAtMS != nil || record.FirstByteAtMS != nil || record.FinishedAtMS == nil {
		t.Fatalf("local end request = %+v, %v", record, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, end.RequestID); n != 0 {
		t.Fatalf("local end attempt rows = %d", n)
	}
	stored, err := s.LoadAllocationRecord(context.Background(), end.RequestID)
	if err != nil || stored == nil || stored.Path != nil || len(stored.Attempts) != 0 || len(stored.Waits) != 1 || stored.Waits[0].ElapsedMS != 1250 {
		t.Fatalf("local end observation = %+v, %v", stored, err)
	}

	stateAfter, err := s.LoadAllocationState(context.Background(), end.Binding.SessionHash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if stateAfter.HeadRequestID == nil || *stateAfter.HeadRequestID != first.Turn.RequestID {
		t.Fatalf("local end moved head: %+v", stateAfter)
	}
	if len(stateAfter.Bindings) != 1 || stateAfter.Bindings[0].BindingRevision != 1 || stateAfter.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("local end changed nodes: %+v", stateAfter.Bindings)
	}
	if stateAfter.Continuation == nil || stateAfter.Continuation.Nodes[0] != stateBefore.Continuation.Nodes[0] {
		t.Fatalf("local end changed continuation: %+v", stateAfter.Continuation)
	}
	var bindingProvider string
	if err := s.db.QueryRow(`SELECT provider_id FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, end.Binding.SessionHash, endpoint).Scan(&bindingProvider); err != nil || bindingProvider != "a" {
		t.Fatalf("local end changed provider binding: %q, %v", bindingProvider, err)
	}

	t.Run("no prior binding is created either", func(t *testing.T) {
		fresh := fixtureStart("t10-local-fresh", "t10-local-fresh-session", "q")
		fresh.Binding.EndpointID = endpoint
		freshObservation := &AllocationRecord{
			Version: 1, Sequence: 1, Scope: "allocation", State: "invalidated", Reason: "initial",
			Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 40}},
		}
		freshCompletion := Completion{
			RequestID: fresh.RequestID, Status: "failed", CommitState: "no",
			FinishedAtMS: int64Ptr(fixtureCreatedAtMS + 40), DurationMS: int64Ptr(40),
			DispatchStarted: boolPtr(false), ErrorCode: t10StringPtr("provider_capacity_full"),
		}
		if err := s.RecordAllocationLocalEnd(context.Background(), fresh, freshCompletion, freshObservation); err != nil {
			t.Fatalf("record fresh local end: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE session_hash=?`, fresh.Binding.SessionHash); n != 0 {
			t.Fatalf("fresh local end session binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, fresh.Binding.SessionHash); n != 0 {
			t.Fatalf("fresh local end allocation binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, fresh.Binding.SessionHash); n != 0 {
			t.Fatalf("fresh local end continuation rows = %d", n)
		}
		stored, err := s.LoadAllocationRecord(context.Background(), fresh.RequestID)
		if err != nil || stored == nil || len(stored.Waits) != 1 || stored.Waits[0].ElapsedMS != 40 {
			t.Fatalf("fresh local end observation = %+v, %v", stored, err)
		}
	})

	t.Run("dispatch claim and completed status are rejected before writing", func(t *testing.T) {
		invalid := fixtureStart("t10-local-invalid", "t10-local-invalid-session", "z")
		invalid.Binding.EndpointID = endpoint
		dispatched := Completion{
			RequestID: invalid.RequestID, Status: "cancelled", CommitState: "no",
			FinishedAtMS: int64Ptr(fixtureCreatedAtMS), DispatchStarted: boolPtr(true),
		}
		if err := s.RecordAllocationLocalEnd(context.Background(), invalid, dispatched, observation); err == nil {
			t.Fatal("dispatch claim unexpectedly accepted")
		}
		completed := dispatched
		completed.DispatchStarted = boolPtr(false)
		completed.Status = "completed"
		if err := s.RecordAllocationLocalEnd(context.Background(), invalid, completed, observation); err == nil {
			t.Fatal("completed local end unexpectedly accepted")
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, invalid.RequestID); n != 0 {
			t.Fatalf("invalid local end request rows = %d", n)
		}
	})

	t.Run("confirmed path observation is rejected", func(t *testing.T) {
		invalid := fixtureStart("t10-local-path", "t10-local-path-session", "z")
		invalid.Binding.EndpointID = endpoint
		path := t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1))
		badObservation := t10Observation()
		badObservation.Path = &path
		completion := Completion{
			RequestID: invalid.RequestID, Status: "cancelled", CommitState: "no",
			FinishedAtMS: int64Ptr(fixtureCreatedAtMS), DispatchStarted: boolPtr(false),
		}
		if err := s.RecordAllocationLocalEnd(context.Background(), invalid, completion, badObservation); err == nil {
			t.Fatal("local end with a confirmed path unexpectedly accepted")
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, invalid.RequestID); n != 0 {
			t.Fatalf("invalid path local end request rows = %d", n)
		}
	})
}

func TestAllocationContinuationRejectsKeyAliases(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t10-alias")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-alias"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	in := t10TurnStart("t10-alias-turn", "t10-alias-session", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		nil)
	commit := t10MustStart(t, s, in)

	canonical, err := json.Marshal(commit.Path)
	if err != nil {
		t.Fatal(err)
	}
	sourceJSON, err := json.Marshal(commit.Path.Source)
	if err != nil {
		t.Fatal(err)
	}
	nodesJSON, err := json.Marshal(commit.Path.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	aliasNode := commit.Path.Nodes[0]
	aliasNode.Member = AllocationMember{Kind: "provider", ID: "b"}
	aliasNode.BindingRevision = 2
	aliasNodesJSON, err := json.Marshal([]AllocationStep{aliasNode})
	if err != nil {
		t.Fatal(err)
	}
	canonicalRoot := string(canonical)
	nodeObject := strings.TrimSuffix(strings.TrimPrefix(string(nodesJSON), "["), "]")

	malformed := []struct {
		name string
		raw  string
	}{
		{"nodes alias after canonical", `{"source":` + string(sourceJSON) + `,"nodes":` + string(nodesJSON) + `,"NODES":` + string(aliasNodesJSON) + `}`},
		{"nodes alias before canonical", `{"source":` + string(sourceJSON) + `,"NODES":` + string(aliasNodesJSON) + `,"nodes":` + string(nodesJSON) + `}`},
		{"source alias", `{"SOURCE":` + string(sourceJSON) + `,"nodes":` + string(nodesJSON) + `}`},
		{"source unicode alias", `{"\u017fource":` + string(sourceJSON) + `,"nodes":` + string(nodesJSON) + `}`},
		{"source step key alias", strings.Replace(canonicalRoot, `"kind":"route"`, `"KIND":"route"`, 1)},
		{"node key alias", strings.Replace(canonicalRoot, `"node_key":`, `"NODE_KEY":`, 1)},
		{"group id alias", strings.Replace(canonicalRoot, `"group_id":`, `"GROUP_ID":`, 1)},
		{"member key alias", strings.Replace(canonicalRoot, `"member":`, `"MEMBER":`, 1)},
		{"member kind alias", `{"source":` + string(sourceJSON) + `,"nodes":[` + strings.Replace(nodeObject, `"kind":"provider"`, `"KIND":"provider"`, 1) + `]}`},
		{"member id alias", `{"source":` + string(sourceJSON) + `,"nodes":[` + strings.Replace(nodeObject, `"id":"a"`, `"ID":"a"`, 1) + `]}`},
		{"rule epoch alias", strings.Replace(canonicalRoot, `"rule_epoch":`, `"RULE_EPOCH":`, 1)},
		{"binding revision alias", strings.Replace(canonicalRoot, `"binding_revision":`, `"BINDING_REVISION":`, 1)},
	}

	setPath := func(t *testing.T, raw string) {
		t.Helper()
		if _, err := s.db.Exec(`UPDATE allocation_continuations SET path_json=? WHERE session_hash=? AND endpoint_id=?`,
			raw, in.Turn.Binding.SessionHash, endpoint); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			setPath(t, tc.raw)
			_, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
			if err == nil {
				t.Fatalf("alias path %q decoded as a valid continuation", tc.raw)
			}
			requireCode(t, err, CodeSchemaMalformed)
		})
	}

	valid := []struct {
		name string
		raw  string
	}{
		{"canonical", canonicalRoot},
		{"escaped canonical key", `{"\u0073ource":` + string(sourceJSON) + `,"nodes":` + string(nodesJSON) + `}`},
		{"escaped canonical value", strings.Replace(canonicalRoot, `"id":"a"`, `"id":"\u0061"`, 1)},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			setPath(t, tc.raw)
			state, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
			if err != nil {
				t.Fatalf("valid continuation %q rejected: %v", tc.raw, err)
			}
			if state.Continuation == nil || !allocationPathEqual(state.Continuation, &commit.Path) {
				t.Fatalf("continuation = %+v, want %+v", state.Continuation, commit.Path)
			}
		})
	}
}

func TestAllocationStateReadsCommittedSnapshotWithoutWriterLock(t *testing.T) {
	const endpoint = "deepseek"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t10-state-snapshot")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t10-state-snapshot"), rules)
	epoch := t10Epoch(t, epochs, endpoint, "alpha")
	in := t10TurnStart("t10-state-snapshot-a", "t10-state-snapshot-session", endpoint, "a", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "a", epoch, 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", epoch, 1)),
		nil)
	first := t10MustStart(t, s, in)

	newHead := testID("t10-state-snapshot-b-head")
	aliasNode := first.Path.Nodes[0]
	aliasNode.Member = AllocationMember{Kind: "provider", ID: "b"}
	aliasNode.BindingRevision = 2
	aliasPath, err := json.Marshal(AllocationPath{Source: first.Path.Source, Nodes: []AllocationStep{aliasNode}})
	if err != nil {
		t.Fatal(err)
	}

	writer, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE session_bindings SET provider_id='b',head_request_id=? WHERE session_hash=? AND endpoint_id=?`, []any{newHead, in.Turn.Binding.SessionHash, endpoint}},
		{`UPDATE allocation_bindings SET member_id='b',revision=2 WHERE session_hash=? AND endpoint_id=?`, []any{in.Turn.Binding.SessionHash, endpoint}},
		{`UPDATE allocation_continuations SET provider_id='b',head_request_id=?,path_json=? WHERE session_hash=? AND endpoint_id=?`, []any{newHead, string(aliasPath), in.Turn.Binding.SessionHash, endpoint}},
	} {
		if _, err := writer.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatalf("stage uncommitted writer: %v", err)
		}
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	state, err := s.LoadAllocationState(readCtx, in.Turn.Binding.SessionHash, endpoint)
	if err != nil {
		t.Fatalf("load state behind an uncommitted writer: %v", err)
	}
	if state.HeadRequestID == nil || *state.HeadRequestID != in.Turn.RequestID {
		t.Fatalf("uncommitted head leaked into the read snapshot: %+v", state)
	}
	if len(state.Bindings) != 1 || state.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Bindings[0].BindingRevision != 1 {
		t.Fatalf("uncommitted binding leaked into the read snapshot: %+v", state.Bindings)
	}
	if state.Continuation == nil || state.Continuation.Nodes[0].Member != (AllocationMember{Kind: "provider", ID: "a"}) || state.Continuation.Nodes[0].BindingRevision != 1 {
		t.Fatalf("uncommitted continuation leaked into the read snapshot: %+v", state.Continuation)
	}
	if err := writer.Commit(); err != nil {
		t.Fatalf("writer commit after the read: %v", err)
	}

	committed, err := s.LoadAllocationState(context.Background(), in.Turn.Binding.SessionHash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if committed.HeadRequestID == nil || *committed.HeadRequestID != newHead ||
		len(committed.Bindings) != 1 || committed.Bindings[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || committed.Bindings[0].BindingRevision != 2 ||
		committed.Continuation == nil || committed.Continuation.Nodes[0].Member != (AllocationMember{Kind: "provider", ID: "b"}) || committed.Continuation.Nodes[0].BindingRevision != 2 {
		t.Fatalf("committed state not observed as one snapshot: %+v", committed)
	}
}

func t10StringPtr(v string) *string { return &v }
