package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A transaction already ended by the read deadline is a timeout, not an
// unrelated ErrTxDone; caller cancellation/deadline still takes precedence.
func TestSnapshotReadErrorContextProvenance(t *testing.T) {
	live := context.Background()
	expired, stopDeadline := context.WithDeadline(live, time.Unix(0, 0))
	defer stopDeadline()
	<-expired.Done()
	canceled, stopCanceled := context.WithCancel(live)
	stopCanceled()
	unrelated := errors.New("unrelated read failure")
	corruption := storeErr(CodeSchemaMalformed, "malformed metadata")
	for _, tc := range []struct {
		name         string
		parent, read context.Context
		err, want    error
		timeout      bool
	}{
		{"internal_deadline", live, expired, context.DeadlineExceeded, nil, true},
		{"internal_cancellation", live, expired, context.Canceled, nil, true},
		{"internal_tx_done", live, expired, sql.ErrTxDone, nil, true},
		{"internal_wrapped_tx_done", live, expired, fmt.Errorf("commit: %w", sql.ErrTxDone), nil, true},
		{"parent_cancel_before_tx_done", canceled, expired, sql.ErrTxDone, context.Canceled, false},
		{"parent_cancel_before_deadline", canceled, expired, context.DeadlineExceeded, context.Canceled, false},
		{"parent_deadline_before_tx_done", expired, expired, sql.ErrTxDone, context.DeadlineExceeded, false},
		{"parent_deadline_before_cancel", expired, expired, context.Canceled, context.DeadlineExceeded, false},
		{"unrelated_tx_done", live, live, sql.ErrTxDone, sql.ErrTxDone, false},
		{"canceled_child_not_timeout", live, canceled, sql.ErrTxDone, sql.ErrTxDone, false},
		{"unproven_deadline", live, live, context.DeadlineExceeded, context.DeadlineExceeded, false},
		{"unproven_cancel", live, live, context.Canceled, context.Canceled, false},
		{"unrelated_error_after_timeout", live, expired, unrelated, unrelated, false},
		{"corruption_after_timeout", live, expired, corruption, corruption, false},
		{"nil_after_parent_cancel", canceled, expired, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := snapshotReadError(tc.parent, tc.read, tc.err)
			if tc.timeout {
				requireCode(t, got, CodeSnapshotTimeout)
				return
			}
			var se *Error
			if errors.As(got, &se) && se.Code == CodeSnapshotTimeout {
				t.Fatalf("unproven internal timeout hid cause: %v", got)
			}
			if !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want preserved %v", got, tc.want)
			}
		})
	}
}

// Snapshot projection changes belong to their later owner. Preserve independent
// deadline/cancellation and genuine read-only pool regressions now, without
// manufacturing successful legacy projections on the new schema.
func TestReadSnapshotClosedStoreFailsExplicitly(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	s.Close()
	if _, err := s.ReadRoutingSnapshot(context.Background(), fixtureCreatedAtMS); err == nil {
		t.Fatal("closed store accepted snapshot")
	}
}
func holdReadPool(t *testing.T, s *Store) {
	t.Helper()
	holdPool(t, s.readDB, maxReadConns)
}
func holdSnapshotPool(t *testing.T, s *Store) {
	t.Helper()
	holdPool(t, s.snapshotDB, maxSnapshotConns)
}
func holdPool(t *testing.T, pool *sql.DB, conns int) {
	t.Helper()
	for range conns {
		c, err := pool.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
	}
}
func TestReadSnapshotInternalTimeout(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	holdSnapshotPool(t, s)
	start := time.Now()
	_, err := s.ReadRoutingSnapshot(context.Background(), fixtureCreatedAtMS)
	requireCode(t, err, CodeSnapshotTimeout)
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
		t.Fatal("internal deadline unbounded", elapsed)
	}
}

// A routing snapshot must not wait behind the general read pool shared by
// history and usage readers. Holding every general slot is deterministic: the
// old shared pool made this real read consume its whole one-second bound.
func TestReadSnapshotDoesNotQueueBehindGeneralReadPool(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	holdReadPool(t, s)
	start := time.Now()
	data, err := s.ReadRoutingSnapshot(context.Background(), fixtureCreatedAtMS)
	if err != nil {
		t.Fatalf("routing snapshot queued behind general reads after %s: %v", time.Since(start), err)
	}
	if elapsed := time.Since(start); elapsed >= snapshotReadTimeout {
		t.Fatal("routing snapshot consumed its read bound while general reads were held", elapsed)
	}
	if data.SessionsTotal != 0 || data.RequestsRetainedTotal != 0 || data.UsageDay != "2023-11-14" {
		t.Fatalf("unexpected empty projection: %+v", data)
	}
}
func TestReadSnapshotWaitsForReadPool(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var held []*sql.Conn
	for range maxSnapshotConns {
		c, err := s.snapshotDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
		t.Cleanup(func() { c.Close() })
	}
	// Observe the real pool wait before starting the hold interval so setup
	// scheduling cannot shorten the read's wait below the former 500ms budget.
	waitsBefore := s.snapshotDB.Stats().WaitCount
	var data RoutingSnapshotData
	var readErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		data, readErr = s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS)
	}()
	t.Cleanup(func() {
		cancel()
		for _, c := range held {
			c.Close()
		}
		<-done
	})
	for s.snapshotDB.Stats().WaitCount == waitsBefore {
		select {
		case <-done:
			t.Fatal("snapshot finished before waiting for a read connection", readErr)
		case <-ctx.Done():
			t.Fatal("snapshot did not enter the occupied read pool", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	time.Sleep(600 * time.Millisecond)
	for _, c := range held {
		c.Close()
	}
	<-done
	if readErr != nil {
		t.Fatal("snapshot failed after temporary read-pool occupancy", readErr)
	}
	if data.SessionsTotal != 0 || data.RequestsRetainedTotal != 0 || data.UsageDay != "2023-11-14" {
		t.Fatal("snapshot did not project the empty store", data)
	}
}
func TestReadSnapshotCallerCancelPreserved(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("caller cancellation lost", err)
	}
}
func TestReadSnapshotCallerDeadlinePreserved(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	holdSnapshotPool(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("caller deadline lost", err)
	}
}
func TestReadPoolIsReadOnlyWAL(t *testing.T) {
	s := openTestStore(t, t.TempDir()+"/router.db")
	for name, pool := range map[string]*sql.DB{"general": s.readDB, "snapshot": s.snapshotDB} {
		var mode string
		if err := pool.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("%s pool not WAL: %v", name, err)
		}
		if _, err := pool.Exec(`CREATE TABLE should_not_exist(x)`); err == nil {
			t.Fatalf("%s pool writable", name)
		}
	}
}
func TestReadPoolHoldsNoWriteLockAndStableSnapshot(t *testing.T) {
	path := t.TempDir() + "/router.db"
	s := openTestStore(t, path)
	mustStart(t, s, "r", "s", fixtureTargetGo)
	tx, err := s.readDB.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var before, after int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// The production writer starts an IMMEDIATE transaction while the reader is
	// live. Its successful commit proves the reader holds no RESERVED lock.
	mustStart(t, s, "next", "s", fixtureTargetGo)
	if err := tx.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&after); err != nil || before != 1 || after != 1 {
		t.Fatal("read snapshot changed", err)
	}
}
func TestReadPoolUnderWriteLockAndWritablePoolClosed(t *testing.T) {
	path := t.TempDir() + "/router.db"
	s := openTestStore(t, path)
	mustStart(t, s, "r", "s", fixtureTargetGo)
	release := acquireWriteLock(t, path)
	var n int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&n); err != nil || n != 1 {
		t.Fatal("reader blocked behind writer", err)
	}
	release()
	s.db.Close()
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&n); err != nil || n != 1 {
		t.Fatal("read pool not independent", err)
	}
}

// seedRecentRequests admits total turns and completes every turn after the
// first inflight ones. The inflight rows therefore have the oldest starts, so
// a plain newest-N selection would omit exactly the rows the GUI needs.
func seedRecentRequests(t *testing.T, s *Store, total, inflight int) {
	t.Helper()
	ctx := context.Background()
	for i := 1; i <= total; i++ {
		in := hotInput(i)
		in.StartedAtMS = fixtureCreatedAtMS + int64(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	for i := inflight + 1; i <= total; i++ {
		finished := fixtureCreatedAtMS + int64(i) + 1
		if err := s.Complete(ctx, Completion{RequestID: hotInput(i).RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: &finished, Usage: CompletionUsage{State: ptrStoreString("missing")}}); err != nil {
			t.Fatal(err)
		}
	}
}

func recentRequestIDs(d RoutingSnapshotData) []string {
	ids := make([]string, len(d.RecentRequests))
	for i := range d.RecentRequests {
		ids[i] = d.RecentRequests[i].RequestID
	}
	return ids
}

func TestRoutingSnapshotRecentRequestsKeepsAllInflight(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	const total, inflight = 60, 5
	seedRecentRequests(t, s, total, inflight)
	d, err := s.ReadRoutingSnapshot(context.Background(), fixtureCreatedAtMS+int64(total)+10)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.RecentRequests) != maxSnapshotRequests || d.RequestsRetainedTotal != total {
		t.Fatalf("requests = %d/%d", len(d.RecentRequests), d.RequestsRetainedTotal)
	}
	want := make([]string, 0, maxSnapshotRequests)
	for i := 0; i < maxSnapshotRequests-inflight; i++ {
		want = append(want, hotInput(total-i).RequestID)
	}
	for i := inflight; i >= 1; i-- {
		want = append(want, hotInput(i).RequestID)
	}
	if got := recentRequestIDs(d); !slices.Equal(got, want) {
		t.Fatalf("recent request order = %v, want %v", got, want)
	}
	inflightRows := 0
	for _, r := range d.RecentRequests {
		if r.Status == "inflight" {
			inflightRows++
		}
	}
	if inflightRows != inflight {
		t.Fatalf("inflight rows = %d, want %d", inflightRows, inflight)
	}
	for i := maxSnapshotRequests - inflight; i < maxSnapshotRequests; i++ {
		if d.RecentRequests[i].Status != "inflight" || d.RecentRequests[i].StartedAtMS != fixtureCreatedAtMS+int64(maxSnapshotRequests-i) {
			t.Fatalf("inflight row %d = %+v", i, d.RecentRequests[i])
		}
	}
}

func TestRoutingSnapshotRecentRequestsTieOrder(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	// Three inflight rows share a start; request_id ascending decides their
	// order, and they still precede the newer terminal row after final sorting.
	for _, n := range []int{3, 1, 2} {
		in := hotInput(n)
		in.StartedAtMS = fixtureCreatedAtMS + 10
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	newer := hotInput(4)
	newer.StartedAtMS = fixtureCreatedAtMS + 11
	if err := s.StartTurn(ctx, newer); err != nil {
		t.Fatal(err)
	}
	finished := newer.StartedAtMS + 1
	if err := s.Complete(ctx, Completion{RequestID: newer.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: &finished, Usage: CompletionUsage{State: ptrStoreString("missing")}}); err != nil {
		t.Fatal(err)
	}
	d, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS+20)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{newer.RequestID, hotInput(1).RequestID, hotInput(2).RequestID, hotInput(3).RequestID}
	if got := recentRequestIDs(d); !slices.Equal(got, want) {
		t.Fatalf("tie order = %v, want %v", got, want)
	}
	if d.RecentRequests[0].StartedAtMS != newer.StartedAtMS {
		t.Fatalf("final order is not started_at descending: %+v", d.RecentRequests)
	}
}

func TestRoutingSnapshotRecentRequestsCapsOverLimitInflight(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	const total, inflight = 60, 55
	seedRecentRequests(t, s, total, inflight)
	d, err := s.ReadRoutingSnapshot(context.Background(), fixtureCreatedAtMS+int64(total)+10)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.RecentRequests) != maxSnapshotRequests {
		t.Fatalf("requests = %d", len(d.RecentRequests))
	}
	want := make([]string, 0, maxSnapshotRequests)
	for i := inflight; i > inflight-maxSnapshotRequests; i-- {
		want = append(want, hotInput(i).RequestID)
	}
	if got := recentRequestIDs(d); !slices.Equal(got, want) {
		t.Fatalf("over-cap inflight selection = %v, want %v", got, want)
	}
	for _, r := range d.RecentRequests {
		if r.Status != "inflight" {
			t.Fatalf("over-cap selection kept terminal row %+v", r)
		}
	}
}

func TestRoutingSnapshotRecentRequestsUsesIndexes(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+recentRequestsSQL(), maxSnapshotRequests, maxSnapshotRequests)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"idx_request_records_finished_at", "idx_request_history_order"} {
		if !strings.Contains(plan, index) {
			t.Fatalf("plan does not use %s:\n%s", index, plan)
		}
	}
	for _, line := range strings.Split(plan, "\n") {
		if strings.Contains(line, "SCAN request_records") && !strings.Contains(line, "USING") {
			t.Fatalf("plan full-scans request_records:\n%s", plan)
		}
	}
	t.Log(plan)
}
