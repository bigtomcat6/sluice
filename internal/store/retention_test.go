package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const testDayMS = int64(86_400_000)

// Direct bulk fixtures use the production schema constraints and legal IDs,
// but avoid thousands of admission transactions when testing maintenance SQL.
func bulkTerminalRows(t *testing.T, s *Store, n int, finishedAt func(int) int64) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,finished_at_ms,status,downstream_commit_state,model_id) VALUES(?,?,'deepseek','a','model',?,'new_turn','new_session',1,?,?,'completed','yes','deepseek-v4.1-flash')`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 1; i <= n; i++ {
		at := finishedAt(i)
		if _, err := stmt.Exec(fmt.Sprintf("%032x", i), strings.Repeat("c", 64), strings.Repeat("b", 64), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
func bulkBindings(t *testing.T, s *Store, n int, activity int64) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id) VALUES(?,'deepseek','a',0,?,'deepseek-v4.1-flash')`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("%064x", i), activity); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionDualConditionAt72h(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	now := 10 * testDayMS
	cutoff := now - usageDetailRetentionMS
	// One request per boundary. The eligible one has both a reliable terminal
	// time and a completed admission bucket at or before the cutoff.
	rows := []struct {
		id       string
		started  int64
		finished int64
		status   string
	}{
		{fmt.Sprintf("%032x", 1), usageFactBucketStart(cutoff - 2*usageFactBucketMS), cutoff, "completed"},
		{fmt.Sprintf("%032x", 2), usageFactBucketStart(cutoff - 2*usageFactBucketMS), cutoff + 1, "completed"},
		{fmt.Sprintf("%032x", 3), usageFactBucketStart(cutoff), cutoff, "completed"},
		{fmt.Sprintf("%032x", 4), usageFactBucketStart(cutoff - 2*usageFactBucketMS), cutoff, "inflight"},
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,finished_at_ms,status,downstream_commit_state,model_id) VALUES(?,?,'deepseek','a','model',?,'new_turn','new_session',1,?,?,?,'yes','deepseek-v4.1-flash')`,
			r.id, strings.Repeat("a", 64), strings.Repeat("b", 64), r.started, r.finished, r.status); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	n, err := s.RunRetention(context.Background(), now)
	if err != nil || n != 1 {
		t.Fatalf("dual-condition retention = %d %v", n, err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_records") != 3 {
		t.Fatal("boundary deleted wrong rows")
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 {
		t.Fatal("archived fact missing")
	}
}

func TestRetentionNoTerminalCap(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	now := 100 * testDayMS
	bulkTerminalRows(t, s, 50_001, func(int) int64 { return now - 60_000 })
	in := hotInput(60000)
	in.StartedAtMS = now - 1000
	in.Binding.CreatedAtMS = now - 1000
	in.Binding.LastActivityAtMS = now - 1000
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	n, err := s.RunRetention(context.Background(), now)
	if err != nil || n != 0 {
		t.Fatalf("recent terminal rows hit a cap = %d %v", n, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 50_002 {
		t.Fatal("recent rows were pruned")
	}
}

func TestRetentionDeletesAtMost1000EachOldestStably(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	now := 16*testDayMS + 2*usageFactBucketMS
	bulkTerminalRows(t, s, 1005, func(int) int64 { return usageFactBucketStart(now - usageDetailRetentionMS - 2*usageFactBucketMS) })
	bulkBindings(t, s, 1005, 0)
	n, err := s.RunRetention(context.Background(), now)
	if err != nil || n != 2000 {
		t.Fatal("unbounded first batch", n, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 5 || countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 5 {
		t.Fatal("batch sizes wrong")
	}
	n, err = s.RunRetention(context.Background(), now)
	if err != nil || n != 10 {
		t.Fatal("drain failed", n, err)
	}
	n, err = s.RunRetention(context.Background(), now)
	if err != nil || n != 0 {
		t.Fatal("not converged", n, err)
	}
}

func TestRetentionBindingAgeNotInflightAndLateCompletionDoesNotResurrect(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(1)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	n, err := s.RunRetention(context.Background(), bindingRetentionMS+1001)
	if err != nil || n != 1 {
		t.Fatal("inflight held expired binding forever", n, err)
	}
	_, err = s.LoadTurnBinding(context.Background(), in.Binding.SessionHash, in.Binding.EndpointID)
	requireCode(t, err, CodeBindingNotFound)
	finished := bindingRetentionMS + 2000
	if err := s.Complete(context.Background(), Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 0 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 {
		t.Fatal("history deleted/binding resurrected")
	}
}

func TestBindingCapGlobal14DayReclaimAndExistingKey(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	bulkBindings(t, s, 10000, 0)
	ctx := context.Background()
	in := hotInput(1)
	in.StartedAtMS = 24*60*60*1000 + 1
	requireCode(t, s.StartTurn(ctx, in), CodeBindingCapacity)
	in.StartedAtMS = bindingRetentionMS
	requireCode(t, s.StartTurn(ctx, in), CodeBindingCapacity)
	in.Binding.SessionHash = fmt.Sprintf("%064x", 0)
	in.Binding.ProviderID = "b"
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal("existing key rejected at cap", err)
	}
	// A different endpoint is still a NEW key at the global cap.
	in.RequestID = hotInput(2).RequestID
	in.Binding.EndpointID = "other"
	requireCode(t, s.StartTurn(ctx, in), CodeBindingCapacity)
	in.StartedAtMS = bindingRetentionMS + 1
	in.Binding.LastActivityAtMS = in.StartedAtMS
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal("14d reclamation failed", err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 9001 {
		t.Fatal("cap reclamation not bounded/global")
	}
	if _, err := s.LoadTurnRequest(ctx, hotInput(1).RequestID); err != nil {
		t.Fatal("cap deleted inflight history", err)
	}
}

func TestBindingCapCleanupRolledBackOnDuplicate(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	bulkBindings(t, s, 10000, 0)
	ctx := context.Background()
	in := hotInput(1)
	in.Binding.SessionHash = fmt.Sprintf("%064x", 0)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	in.Binding.SessionHash = strings.Repeat("e", 64)
	in.StartedAtMS = bindingRetentionMS + 1
	requireCode(t, s.StartTurn(ctx, in), CodeRequestExists)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 10000 {
		t.Fatal("capacity cleanup partially committed")
	}
}

func TestRetentionClockRollbackAndRecoveredFallback(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(1)
	in.Binding.CreatedAtMS = usageDetailRetentionMS
	in.Binding.LastActivityAtMS = usageDetailRetentionMS
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	recovered := 2*usageFactBucketMS + 2000
	s.now = func() int64 { return recovered }
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RunRetention(context.Background(), 0); err != nil || n != 0 {
		t.Fatal("clock rollback expired data", n, err)
	}
	now := usageDetailRetentionMS + recovered
	if n, err := s.RunRetention(context.Background(), now-1); err != nil || n != 0 {
		t.Fatal("recovery cutoff not preserved", n, err)
	}
	if n, err := s.RunRetention(context.Background(), now); err != nil || n != 1 {
		t.Fatal("recovery fallback age wrong", n, err)
	}
}

func TestRetentionRollsBackRequestDeletionWhenBindingCleanupFails(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	now := 16*testDayMS + 2*usageFactBucketMS
	bulkTerminalRows(t, s, 1, func(int) int64 { return usageFactBucketStart(now - usageDetailRetentionMS - 2*usageFactBucketMS) })
	bulkBindings(t, s, 1, 0)
	mustExec(t, s, `CREATE TRIGGER fail_cleanup BEFORE DELETE ON session_bindings BEGIN SELECT RAISE(ABORT,'SENTINEL'); END`)
	n, err := s.RunRetention(context.Background(), now)
	requireCode(t, err, CodeTelemetryUnavailable)
	if n != 0 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 1 {
		t.Fatal("retention partially committed")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM usage_utc_groups`) != 0 {
		t.Fatal("archived facts survived rollback")
	}
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("raw driver message escaped")
	}
}

func TestUsageUTCRetentionExpiresFactsAndBumpsRevision(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 4, 3)
	bucket := usageFactBucketStart(started)
	var before int64
	if err := s.db.QueryRow("SELECT revision FROM usage_source_versions WHERE bucket_start_ms=?", bucket).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, age := range []int64{401 * testDayMS, 1000 * testDayMS} {
		if n, err := s.RunUsageUTCRetention(ctx, bucket+age); err != nil || n != 0 {
			t.Fatalf("retention at age %d days = %d, %v; fact must survive", age/testDayMS, n, err)
		}
	}
	expireNow := bucket + 1000*testDayMS + 1
	if _, err := s.RunUsageUTCRetention(ctx, expireNow); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 0 {
		t.Fatal("expired facts remain")
	}
	var after int64
	if err := s.db.QueryRow("SELECT revision FROM usage_source_versions WHERE bucket_start_ms=?", bucket).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatal("expiry did not bump revision")
	}
	if _, err := s.RunUsageUTCRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	var still int64
	if err := s.db.QueryRow("SELECT revision FROM usage_source_versions WHERE bucket_start_ms=?", bucket).Scan(&still); err != nil || still < after {
		t.Fatal("revision reset after bucket became empty")
	}
}
