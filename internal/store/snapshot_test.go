package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
