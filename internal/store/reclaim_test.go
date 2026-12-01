package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestReclaimKeepsSnapshotReadsWorking(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	if _, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS); err != nil {
		t.Fatal(err)
	}
	// Deterministic contention proof: occupy every connection of one ordinary
	// pool, then a reclaim must wait for it. The 1 Hz snapshot uses its own
	// dedicated pool, so a read must still complete while reclaim is blocked.
	for _, tc := range []struct {
		name  string
		pool  *sql.DB
		conns int
	}{
		{name: "writable", pool: s.db, conns: maxOpenConns},
		{name: "read", pool: s.readDB, conns: maxReadConns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := make([]*sql.Conn, 0, tc.conns)
			for i := 0; i < tc.conns; i++ {
				conn, err := tc.pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				held = append(held, conn)
			}
			defer func() {
				for _, conn := range held {
					_ = conn.Close()
				}
			}()
			before := tc.pool.Stats().WaitCount
			reclaimCtx, cancelReclaim := context.WithTimeout(ctx, 5*time.Second)
			defer cancelReclaim()
			done := make(chan error, 1)
			go func() { done <- s.Reclaim(reclaimCtx) }()
			waitForPoolWait(t, tc.pool, before)

			readCtx, cancelRead := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancelRead()
			if _, err := s.ReadRoutingSnapshot(readCtx, fixtureCreatedAtMS); err != nil {
				t.Fatalf("snapshot blocked by reclaim: %v", err)
			}
			for _, conn := range held {
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			}
			held = nil
			if err := <-done; err != nil {
				t.Fatalf("reclaim: %v", err)
			}
		})
	}
	// The pools remain usable after every ordinary pool was shrunk.
	if _, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
}

// waitForPoolWait waits until a caller is actually queued for a connection in
// the named pool, so the snapshot assertion below runs during a blocked reclaim
// rather than after an arbitrary sleep.
func waitForPoolWait(t *testing.T, pool *sql.DB, before int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for pool.Stats().WaitCount <= before {
		if time.Now().After(deadline) {
			t.Fatal("reclaim did not wait for the occupied pool")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReclaimCanceledContextDoesNotBlock(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- s.Reclaim(ctx) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled reclaim reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled reclaim blocked")
	}
}

func TestReclaimDoesNotPinAllOpenConnections(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	conns := make([]*sql.Conn, 0, maxOpenConns)
	for i := 0; i < maxOpenConns; i++ {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	// Keep one connection busy and return the rest to the pool. Reclaim used to
	// pin every available connection and then wait for the busy one, so a
	// short-bounded call could never finish while a write was in progress.
	held := conns[len(conns)-1]
	for _, conn := range conns[:len(conns)-1] {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reclaimCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	err := s.Reclaim(reclaimCtx)
	cancel()
	if closeErr := held.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatalf("reclaim waited for a busy connection: %v", err)
	}
	if _, err := s.ReadRoutingSnapshot(ctx, fixtureCreatedAtMS); err != nil {
		t.Fatal(err)
	}
}
