package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
)

// t12Start builds one allocation admission whose path selects provider "a" on
// every named group. It runs through the real StartAllocationTurn transaction,
// so the fixture exercises the same bindings/continuation the lifecycle cleanup
// must follow.
func t12Start(t *testing.T, s *Store, epochs map[string]int64, request, session, endpoint string, groups ...string) AllocationTurnStart {
	t.Helper()
	var nodes []AllocationStep
	var decisions []AllocationDecision
	for _, group := range groups {
		epoch := t10Epoch(t, epochs, endpoint, group)
		nodes = append(nodes, t10Node("route[0]/group:"+group, group, "provider", "a", epoch, 1))
		decisions = append(decisions, t10Decision(group, "provider", "a", epoch, 0))
	}
	in := t10TurnStart(request, session, endpoint, "a", nil, decisions, t10Path(nodes...), t10Observation())
	in.Turn.StartedAtMS, in.Turn.Binding.CreatedAtMS, in.Turn.Binding.LastActivityAtMS = 1000, 1000, 1000
	return in
}

// t12RequireNoOrphans proves a completed cleanup left no new-table row whose
// parent was removed. Foreign keys should already prevent this; the check is the
// observable lifecycle contract rather than a second implementation.
func t12RequireNoOrphans(t *testing.T, s *Store) {
	t.Helper()
	for _, query := range []string{
		`SELECT COUNT(*) FROM allocation_bindings b LEFT JOIN session_bindings s ON b.session_hash=s.session_hash AND b.endpoint_id=s.endpoint_id WHERE s.session_hash IS NULL`,
		`SELECT COUNT(*) FROM allocation_continuations c LEFT JOIN session_bindings s ON c.session_hash=s.session_hash AND c.endpoint_id=s.endpoint_id WHERE s.session_hash IS NULL`,
		`SELECT COUNT(*) FROM request_allocations a LEFT JOIN request_records r ON a.request_id=r.request_id WHERE r.request_id IS NULL`,
		`SELECT COUNT(*) FROM request_attempts a LEFT JOIN request_records r ON a.request_id=r.request_id WHERE r.request_id IS NULL`,
	} {
		if n := countRows(t, s, query); n != 0 {
			t.Fatalf("orphan rows after cleanup: %d", n)
		}
	}
}

func t12RequireEmptyState(t *testing.T, state AllocationState, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("load allocation state: %v", err)
	}
	if state.HeadRequestID != nil || state.Bindings != nil || state.Continuation != nil {
		t.Fatalf("cleaned parent still reports allocation state: %+v", state)
	}
}

func TestAllocationRetentionFollowsParent(t *testing.T) {
	const endpoint = "deepseek"
	ctx := context.Background()

	t.Run("endpoint deletion follows the real transaction", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rules := []routepolicy.RuleIdentity{
			t10Rule(endpoint, "alpha", "t12-endpoint-alpha"),
			t10Rule(endpoint, "beta", "t12-endpoint-beta"),
			t10Rule("other", "gamma", "t12-endpoint-gamma"),
			t10Rule("other", "delta", "t12-endpoint-delta"),
		}
		epochs := t10ResolveRules(t, s, allocationDiskRevision("t12-endpoint"), rules)
		in := t12Start(t, s, epochs, "t12-endpoint", "t12-endpoint-session", endpoint, "alpha", "beta")
		committed := t10MustStart(t, s, in)
		t11StartAttempt(t, s, in.Turn, "a", t11AttemptObservation(committed.Path, committed.Path, 2))
		if err := s.FinishAttempt(ctx, attemptOutcome(in.Turn, 1, "completed")); err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(ctx, Completion{RequestID: in.Turn.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}); err != nil {
			t.Fatal(err)
		}
		other := t12Start(t, s, epochs, "t12-other", "t12-other-session", "other", "gamma", "delta")
		t10MustStart(t, s, other)
		for _, id := range []string{endpoint, "other"} {
			if err := s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: id, ProviderID: "a", Generation: 1, SelectedAtMS: 1000}); err != nil {
				t.Fatal(err)
			}
		}

		// A new-table delete failure must abort the whole real deletion
		// transaction: selection, session binding and both children stay.
		mustExec(t, s, `CREATE TRIGGER t12_fail_child_delete BEFORE DELETE ON allocation_bindings BEGIN SELECT RAISE(ABORT,'PRIVATE_SENTINEL'); END`)
		err := s.DeleteEndpointRoutingState(ctx, endpoint)
		requireCode(t, err, CodeTelemetryUnavailable)
		if err != nil && strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
			t.Fatal("raw trigger message escaped")
		}
		mustExec(t, s, `DROP TRIGGER t12_fail_child_delete`)
		if n := countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE endpoint_id=?`, endpoint); n != 1 {
			t.Fatalf("failed cleanup removed %d session bindings", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM endpoint_selection WHERE endpoint_id=?`, endpoint); n != 1 {
			t.Fatalf("failed cleanup removed the selection")
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE endpoint_id=?`, endpoint); n != 2 {
			t.Fatalf("failed cleanup removed %d node bindings", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE endpoint_id=?`, endpoint); n != 1 {
			t.Fatalf("failed cleanup removed %d continuations", n)
		}

		if err := s.DeleteEndpointRoutingState(ctx, endpoint); err != nil {
			t.Fatalf("retry after a rolled-back cleanup: %v", err)
		}
		// A second call is a stable no-op, not an error.
		if err := s.DeleteEndpointRoutingState(ctx, endpoint); err != nil {
			t.Fatalf("idempotent cleanup: %v", err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM endpoint_selection WHERE endpoint_id=?`, endpoint); n != 0 {
			t.Fatalf("selection rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE endpoint_id=?`, endpoint); n != 0 {
			t.Fatalf("session binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE endpoint_id=?`, endpoint); n != 0 {
			t.Fatalf("node binding rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE endpoint_id=?`, endpoint); n != 0 {
			t.Fatalf("continuation rows = %d", n)
		}
		// The sibling link keeps its own allocation state.
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE endpoint_id='other'`); n != 2 {
			t.Fatalf("sibling node bindings = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE endpoint_id='other'`); n != 1 {
			t.Fatalf("sibling continuations = %d", n)
		}
		if _, err := s.LoadTurnBinding(ctx, in.Turn.Binding.SessionHash, endpoint); err == nil {
			t.Fatal("deleted link still has a session binding")
		}
		state, err := s.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
		t12RequireEmptyState(t, state, err)
		// Request-scoped history is not link state and must survive.
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.Turn.RequestID); n != 1 {
			t.Fatalf("request history rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.Turn.RequestID); n != 1 {
			t.Fatalf("allocation observation rows = %d", n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, in.Turn.RequestID); n != 1 {
			t.Fatalf("attempt history rows = %d", n)
		}
		if r, err := s.LoadTurnRequest(ctx, in.Turn.RequestID); err != nil || r.Status != "completed" {
			t.Fatalf("history changed after link deletion: %+v %v", r, err)
		}
		if record, err := s.LoadAllocationRecord(ctx, in.Turn.RequestID); err != nil || record == nil {
			t.Fatalf("observation changed after link deletion: %+v %v", record, err)
		}
		if state, err := s.LoadAllocationState(ctx, other.Turn.Binding.SessionHash, "other"); err != nil || state.Continuation == nil || len(state.Bindings) != 2 {
			t.Fatalf("sibling state = %+v %v", state, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_rule_epochs`); n != len(rules) {
			t.Fatalf("rule epochs are configuration state, rows = %d", n)
		}
		t12RequireNoOrphans(t, s)
	})

	t.Run("session and request retention stay bounded", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		const sessions, requests = 1005, 1005
		bulkBindings(t, s, sessions, 0)
		bulkTerminalRows(t, s, requests, func(int) int64 { return 0 })

		// Every parent keeps one continuation and at most MaxGroups node
		// bindings; one parent is seeded at exactly the structural ceiling.
		pathJSON, err := allocationPathJSON(t10Path(
			t10Node("route[0]/group:alpha", "alpha", "provider", "a", 1, 1),
			t10Node("route[0]/group:beta", "beta", "provider", "a", 1, 1),
			t10Node("route[0]/group:gamma", "gamma", "provider", "a", 1, 1),
			t10Node("route[0]/group:delta", "delta", "provider", "a", 1, 1),
		))
		if err != nil {
			t.Fatal(err)
		}
		recordJSON, err := allocationRecordBytes(AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "unassigned", Reason: "initial"})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		bind, err := tx.Prepare(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`)
		if err != nil {
			t.Fatal(err)
		}
		defer bind.Close()
		cont, err := tx.Prepare(`INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?)`)
		if err != nil {
			t.Fatal(err)
		}
		defer cont.Close()
		for i := 0; i < sessions; i++ {
			hash := fmt.Sprintf("%064x", i)
			groups := []string{"alpha", "beta", "gamma", "delta"}
			if i == 0 {
				groups = make([]string, 0, routepolicy.MaxGroups)
				for g := 0; g < routepolicy.MaxGroups; g++ {
					groups = append(groups, fmt.Sprintf("g%d", g))
				}
			}
			for _, group := range groups {
				if _, err := bind.Exec(hash, "deepseek", group, "provider", "a", 1, 1); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := cont.Exec(hash, "deepseek", "a", "deepseek-v4.1-flash", fmt.Sprintf("%032x", i+1), pathJSON); err != nil {
				t.Fatal(err)
			}
		}
		for i := 1; i <= requests; i++ {
			if _, err := tx.Exec(`INSERT INTO request_allocations(request_id,record_json) VALUES(?,?)`, fmt.Sprintf("%032x", i), string(recordJSON)); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []int{1, requests} {
			if _, err := tx.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,status,downstream_commit_state) VALUES(?,1,'a','deepseek-v4.1-flash','upstream',?,'initial',0,0,'completed','yes')`,
				fmt.Sprintf("%032x", id), strings.Repeat("b", 64)); err != nil {
				t.Fatal(err)
			}
			// The archive validates attempt evidence against the parent, so a
			// fixture with attempt rows must also declare that attempt count.
			if _, err := tx.Exec(`UPDATE request_records SET attempt_count=1,failover_state='used' WHERE request_id=?`, fmt.Sprintf("%032x", id)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings`); n != routepolicy.MaxGroups+(sessions-1)*4 {
			t.Fatalf("seed node bindings = %d", n)
		}
		var maxPerParent int
		if err := s.db.QueryRow(`SELECT MAX(c) FROM (SELECT COUNT(*) c FROM allocation_bindings GROUP BY session_hash,endpoint_id)`).Scan(&maxPerParent); err != nil {
			t.Fatal(err)
		}
		if maxPerParent != routepolicy.MaxGroups {
			t.Fatalf("fixture parent node ceiling = %d, want %d", maxPerParent, routepolicy.MaxGroups)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM (SELECT COUNT(*) c FROM allocation_bindings GROUP BY session_hash,endpoint_id HAVING c > ?)`, routepolicy.MaxGroups); got != 0 {
			t.Fatalf("%d parents exceed the MaxGroups node bound", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM (SELECT COUNT(*) c FROM allocation_continuations GROUP BY session_hash,endpoint_id HAVING c > 1)`); got != 0 {
			t.Fatalf("%d parents have more than one continuation", got)
		}
		n, err := s.RunRetention(ctx, bindingRetentionMS+1)
		if err != nil || n != 2*bindingCleanupBatch {
			t.Fatalf("first retention batch = %d, %v", n, err)
		}
		// One real parent boundary call: 1,000 oldest parents and their
		// children, with the newest 5 parents and 5 requests kept.
		if got := countRows(t, s, `SELECT COUNT(*) FROM session_bindings`); got != sessions-bindingCleanupBatch {
			t.Fatalf("session bindings = %d", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_records`); got != requests-bindingCleanupBatch {
			t.Fatalf("request records = %d", got)
		}
		// Deleting the request deletes its observation (and attempt) with it.
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_allocations`); got != requests-bindingCleanupBatch {
			t.Fatalf("request observations = %d", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempts`); got != 1 {
			t.Fatalf("attempt history rows = %d", got)
		}
		// The 64-node parent is in the deleted batch; the newest 5 parents
		// keep 4 nodes each and exactly one continuation.
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings`); got != (sessions-bindingCleanupBatch)*4 {
			t.Fatalf("node bindings = %d", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations`); got != sessions-bindingCleanupBatch {
			t.Fatalf("continuations = %d", got)
		}
		kept := fmt.Sprintf("%064x", sessions-1)
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, kept); got != 4 || got > routepolicy.MaxGroups {
			t.Fatalf("kept parent node bindings = %d", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, kept); got != 1 {
			t.Fatalf("kept parent continuations = %d", got)
		}
		ceilingParent := fmt.Sprintf("%064x", 0)
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, ceilingParent); got != 0 {
			t.Fatalf("MaxGroups parent kept %d node bindings", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, ceilingParent); got != 0 {
			t.Fatalf("MaxGroups parent kept %d continuations", got)
		}
		t12RequireNoOrphans(t, s)

		// The request observation is a child of its request, not of the session
		// binding: the session batch above must not delete it. Only the later
		// request batch does.
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, fmt.Sprintf("%032x", sessions)); got != 1 {
			t.Fatalf("surviving request observation = %d", got)
		}

		n, err = s.RunRetention(ctx, bindingRetentionMS+1)
		if err != nil || n != 2*(sessions-bindingCleanupBatch) {
			t.Fatalf("second retention batch = %d, %v", n, err)
		}
		for _, query := range []string{"session_bindings", "request_records", "request_allocations", "allocation_bindings", "allocation_continuations", "request_attempts"} {
			if got := countRows(t, s, `SELECT COUNT(*) FROM `+query); got != 0 {
				t.Fatalf("%s rows after drain = %d", query, got)
			}
		}
		n, err = s.RunRetention(ctx, bindingRetentionMS+1)
		if err != nil || n != 0 {
			t.Fatalf("retention did not converge: %d %v", n, err)
		}
		t12RequireNoOrphans(t, s)
	})

	t.Run("request retention failure rolls back observations", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		in := hotInput(400)
		in.StartedAtMS = 0
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		failed := int64(0)
		if err := s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &failed, Status: "failed", CommitState: "no"}); err != nil {
			t.Fatal(err)
		}
		record := allocationRecordFixture(1)
		mustCommitAllocationRecord(t, s, in.RequestID, record, true)
		mustExec(t, s, `CREATE TRIGGER t12_fail_observation_delete BEFORE DELETE ON request_allocations BEGIN SELECT RAISE(ABORT,'PRIVATE_SENTINEL'); END`)
		n, err := s.RunRetention(ctx, bindingRetentionMS+1)
		mustExec(t, s, `DROP TRIGGER t12_fail_observation_delete`)
		requireCode(t, err, CodeTelemetryUnavailable)
		if err != nil && strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
			t.Fatal("raw trigger message escaped")
		}
		if n != 0 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM request_allocations`) != 1 {
			t.Fatal("request retention partially committed")
		}
		n, err = s.RunRetention(ctx, bindingRetentionMS+1)
		if err != nil || n != 1 {
			t.Fatalf("retry after rolled-back request retention = %d, %v", n, err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 || countRows(t, s, `SELECT COUNT(*) FROM request_allocations`) != 0 {
			t.Fatal("request cleanup left history or observations")
		}
		t12RequireNoOrphans(t, s)
	})
}

func TestAllocationRetentionIsNotTTL(t *testing.T) {
	const endpoint = "deepseek"
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{t10Rule(endpoint, "alpha", "t12-ttl-alpha"), t10Rule(endpoint, "beta", "t12-ttl-beta")}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t12-ttl"), rules)
	in := t12Start(t, s, epochs, "t12-ttl", "t12-ttl-session", endpoint, "alpha", "beta")
	commit := t10MustStart(t, s, in)
	if len(commit.Path.Nodes) != 2 {
		t.Fatalf("confirmed path nodes = %d", len(commit.Path.Nodes))
	}
	if err := s.Complete(ctx, Completion{RequestID: in.Turn.RequestID, FinishedAtMS: ptrI(bindingRetentionMS), Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}

	// Provider/cache TTL expiry is judged from the admission time by the
	// session layer; it is not a durable node deletion. A maintenance pass
	// inside the retention window must keep the confirmed nodes.
	const cacheTTLMS = int64(300_000)
	n, err := s.RunRetention(ctx, in.Turn.StartedAtMS+cacheTTLMS+1)
	if err != nil || n != 0 {
		t.Fatalf("maintenance inside the window removed rows: %d %v", n, err)
	}
	state, err := s.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
	if err != nil || state.Continuation == nil || len(state.Bindings) != 2 || state.HeadRequestID == nil || *state.HeadRequestID != in.Turn.RequestID {
		t.Fatalf("TTL expiry removed durable nodes: %+v %v", state, err)
	}

	// The real session-retention cutoff (14 days) does delete the parent and
	// its children, but the finished request still keeps its observation.
	n, err = s.RunRetention(ctx, bindingRetentionMS+1500)
	if err != nil || n != 1 {
		t.Fatalf("session retention = %d, %v", n, err)
	}
	state, err = s.LoadAllocationState(ctx, in.Turn.Binding.SessionHash, endpoint)
	t12RequireEmptyState(t, state, err)
	if record, err := s.LoadAllocationRecord(ctx, in.Turn.RequestID); err != nil || record == nil {
		t.Fatalf("session cleanup removed the request observation: %+v %v", record, err)
	}
	if _, err := s.LoadTurnRequest(ctx, in.Turn.RequestID); err != nil {
		t.Fatalf("session cleanup removed the request: %v", err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE decision='cache_expired'`); got != 0 {
		t.Fatalf("cleanup fabricated a cache_expired decision: %d", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE record_json LIKE '%record_reclaimed%'`); got != 0 {
		t.Fatalf("cleanup fabricated a reclaimed reason: %d", got)
	}

	// Once both the terminal time and the admission half-hour bucket are past
	// the 72h detail window, request retention deletes the parent and its
	// observation follows.
	n, err = s.RunRetention(ctx, bindingRetentionMS+usageDetailRetentionMS+1)
	if err != nil || n != 1 {
		t.Fatalf("request retention = %d, %v", n, err)
	}
	if record, err := s.LoadAllocationRecord(ctx, in.Turn.RequestID); err != nil || record != nil {
		t.Fatalf("request retention left the observation: %+v %v", record, err)
	}

	// The next admission has no valid allocation, not a cache TTL decision and
	// not a resurrected old member.
	fresh := t10TurnStart("t12-ttl-fresh", "t12-ttl-session", endpoint, "b", nil,
		[]AllocationDecision{t10Decision("alpha", "provider", "b", t10Epoch(t, epochs, endpoint, "alpha"), 0)},
		t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "b", t10Epoch(t, epochs, endpoint, "alpha"), 1)),
		t10Observation())
	fresh.Turn.StartedAtMS, fresh.Turn.Binding.CreatedAtMS, fresh.Turn.Binding.LastActivityAtMS = 3000, 3000, 3000
	fresh.Turn.Decision = "new_session"
	freshCommit := t10MustStart(t, s, fresh)
	if len(freshCommit.Path.Nodes) != 1 || freshCommit.Path.Nodes[0].Member.ID != "b" || freshCommit.Path.Nodes[0].BindingRevision != 1 {
		t.Fatalf("fresh allocation = %+v", freshCommit.Path)
	}
	state, err = s.LoadAllocationState(ctx, fresh.Turn.Binding.SessionHash, endpoint)
	if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != fresh.Turn.RequestID || state.Continuation == nil {
		t.Fatalf("fresh state = %+v %v", state, err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND member_id='a'`, fresh.Turn.Binding.SessionHash); got != 0 {
		t.Fatalf("cleanup revived the old member in %d rows", got)
	}
	if r, err := s.LoadTurnRequest(ctx, fresh.Turn.RequestID); err != nil || r.Decision != "new_session" {
		t.Fatalf("fresh decision = %+v %v", r, err)
	}
}

func TestAllocationStoreFullFailsClosed(t *testing.T) {
	const endpoint = "deepseek"
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rules := []routepolicy.RuleIdentity{
		t10Rule(endpoint, "alpha", "t12-full-alpha"),
		t10Rule(endpoint, "beta", "t12-full-beta"),
		t10Rule(endpoint, "gamma", "t12-full-gamma"),
	}
	epochs := t10ResolveRules(t, s, allocationDiskRevision("t12-full"), rules)
	bulkBindings(t, s, maxBindingRows, 0)

	// Give every cap parent a real continuation, so the capacity deletion must
	// follow the new parent relation as well.
	pathJSON, err := allocationPathJSON(t10Path(t10Node("route[0]/group:alpha", "alpha", "provider", "a", 1, 1)))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	bind, err := tx.Prepare(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer bind.Close()
	cont, err := tx.Prepare(`INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer cont.Close()
	for i := 0; i < maxBindingRows; i++ {
		hash := fmt.Sprintf("%064x", i)
		if _, err := bind.Exec(hash, endpoint, "alpha", "provider", "a", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := cont.Exec(hash, endpoint, "a", "deepseek-v4.1-flash", fmt.Sprintf("%032x", i+1), pathJSON); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	in := t12Start(t, s, epochs, "t12-full", "t12-full-session", endpoint, "alpha", "beta")
	// At the cap with nothing older than the 14-day window, admission is
	// refused before any request/binding row exists.
	in.Turn.StartedAtMS, in.Turn.Binding.LastActivityAtMS = 1000, 1000
	_, startErr := s.StartAllocationTurn(ctx, in)
	requireCode(t, startErr, CodeBindingCapacity)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != maxBindingRows ||
		countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings`) != maxBindingRows ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations`) != maxBindingRows {
		t.Fatal("capacity refusal wrote a send permit or partial allocation")
	}

	// A failed new-table delete during reclamation must fail closed and roll
	// back the whole admission, not create an unbound send permit.
	in.Turn.StartedAtMS, in.Turn.Binding.LastActivityAtMS = bindingRetentionMS+1, bindingRetentionMS+1
	mustExec(t, s, `CREATE TRIGGER t12_fail_reclaim_delete BEFORE DELETE ON allocation_bindings BEGIN SELECT RAISE(ABORT,'PRIVATE_SENTINEL'); END`)
	_, startErr = s.StartAllocationTurn(ctx, in)
	mustExec(t, s, `DROP TRIGGER t12_fail_reclaim_delete`)
	requireCode(t, startErr, CodeTelemetryUnavailable)
	if startErr != nil && strings.Contains(startErr.Error(), "PRIVATE_SENTINEL") {
		t.Fatal("raw trigger message escaped")
	}
	if errors.Is(startErr, ErrAllocationConflict) {
		t.Fatalf("storage fault reported as a CAS conflict: %v", startErr)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != maxBindingRows ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings`) != maxBindingRows ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations`) != maxBindingRows ||
		countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 {
		t.Fatal("failed reclamation partially committed")
	}

	// The retry reclaims exactly one bounded batch and then writes the whole
	// allocation with its parent.
	commit, err := s.StartAllocationTurn(ctx, in)
	if err != nil {
		t.Fatalf("retry after rolled-back reclamation: %v", err)
	}
	if len(commit.Path.Nodes) != 2 {
		t.Fatalf("confirmed nodes = %d", len(commit.Path.Nodes))
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM session_bindings`); got != maxBindingRows-bindingCleanupBatch+1 {
		t.Fatalf("sessions after bounded reclamation = %d", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings`); got != maxBindingRows-bindingCleanupBatch+2 {
		t.Fatalf("node bindings after reclamation = %d", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations`); got != maxBindingRows-bindingCleanupBatch+1 {
		t.Fatalf("continuations after reclamation = %d", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.Turn.RequestID); got != 1 {
		t.Fatalf("new observation = %d", got)
	}
	t12RequireNoOrphans(t, s)

	// A new-table write fault leaves no request row, so no attempt/send permit
	// can be recorded for that request.
	failing := t12Start(t, s, epochs, "t12-full-write-fault", "t12-full-write-fault-session", endpoint, "alpha", "gamma")
	failing.Turn.StartedAtMS, failing.Turn.Binding.LastActivityAtMS = bindingRetentionMS+1, bindingRetentionMS+1
	mustExec(t, s, `CREATE TRIGGER t12_fail_new_binding BEFORE INSERT ON allocation_bindings BEGIN SELECT RAISE(ABORT,'PRIVATE_SENTINEL'); END`)
	_, err = s.StartAllocationTurn(ctx, failing)
	mustExec(t, s, `DROP TRIGGER t12_fail_new_binding`)
	requireCode(t, err, CodeTelemetryUnavailable)
	if err != nil && strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
		t.Fatal("raw trigger message escaped")
	}
	if errors.Is(err, ErrAllocationConflict) {
		t.Fatalf("write fault reported as a CAS conflict: %v", err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, failing.Turn.RequestID) != 0 ||
		countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE session_hash=?`, failing.Turn.Binding.SessionHash) != 0 ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=?`, failing.Turn.Binding.SessionHash) != 0 ||
		countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=?`, failing.Turn.Binding.SessionHash) != 0 ||
		countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, failing.Turn.RequestID) != 0 {
		t.Fatal("write fault left a partial allocation or send permit")
	}
	requireCode(t, s.StartAttempt(ctx, startedAttempt(failing.Turn, 1, "a")), CodeRequestNotFound)
	state, err := s.LoadAllocationState(ctx, failing.Turn.Binding.SessionHash, endpoint)
	t12RequireEmptyState(t, state, err)

	// The rolled-back key is still admissible once storage recovers.
	if _, err := s.StartAllocationTurn(ctx, failing); err != nil {
		t.Fatalf("retry after write fault: %v", err)
	}
	t12RequireNoOrphans(t, s)
}
