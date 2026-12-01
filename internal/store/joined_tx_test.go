package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A write cancelled mid-transaction is rolled back by database/sql on a
// goroutine of its own. Ending the joined transaction must still return only
// once SQLite's write lock is free, so a writer without a busy timeout never
// sees the cancelled transaction after the store method returned.
func TestJoinedTxEndWaitsForCancelledRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)

	probeDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probeDB.Close() })
	probe, err := probeDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Close() })
	if _, err := probe.ExecContext(context.Background(), "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		tx, end, err := s.beginJoinedTx(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		// Dirty enough pages that the background rollback has real work.
		if _, err := tx.ExecContext(ctx, `CREATE TABLE joined_probe(x BLOB)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) INSERT INTO joined_probe SELECT randomblob(512) FROM n`); err != nil {
			t.Fatal(err)
		}
		cancel()
		// Wait until database/sql has taken the rollback for itself; the
		// caller's own Rollback would now return ErrTxDone at once.
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := tx.ExecContext(context.Background(), "SELECT 1")
			if errors.Is(err, sql.ErrTxDone) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("cancelled transaction was never rolled back: %v", err)
			}
		}
		end()
		if _, err := probe.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatalf("iteration %d: write lock still held after end returned: %v", i, err)
		}
		if _, err := probe.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
	}
}
