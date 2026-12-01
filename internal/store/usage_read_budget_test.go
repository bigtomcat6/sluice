package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type usageSummaryRead struct {
	summary UsageAggregate
	err     error
}

// holdUsageReadPool keeps the general read pool busy so the next reader waits
// in BeginTx before it can start its transaction.
func holdUsageReadPool(t *testing.T, s *Store) func() {
	t.Helper()
	return holdUsagePool(t, s.readDB, maxReadConns)
}

func holdUsagePool(t *testing.T, pool *sql.DB, conns int) func() {
	t.Helper()
	held := make([]*sql.Conn, 0, conns)
	for range conns {
		c, err := pool.Conn(context.Background())
		if err != nil {
			for _, conn := range held {
				_ = conn.Close()
			}
			t.Fatal(err)
		}
		held = append(held, c)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			for _, c := range held {
				if err := c.Close(); err != nil {
					t.Errorf("close read connection: %v", err)
				}
			}
		})
	}
	t.Cleanup(release)
	return release
}

func waitUsageReadPool(t *testing.T, s *Store, before int64) {
	t.Helper()
	waitPool(t, s.readDB, before)
}

func waitPool(t *testing.T, pool *sql.DB, before int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for pool.Stats().WaitCount == before {
		if time.Now().After(deadline) {
			t.Fatal("read did not wait for the exhausted read pool")
		}
		time.Sleep(time.Millisecond)
	}
}

func usageSummaryResult(t *testing.T, s *Store, scope UsageScope, ctx context.Context) <-chan usageSummaryRead {
	t.Helper()
	result := make(chan usageSummaryRead, 1)
	go func() {
		summary, err := s.ReadUsageSummary(ctx, scope)
		result <- usageSummaryRead{summary: summary, err: err}
	}()
	return result
}

func requireEmptySummary(t *testing.T, got UsageAggregate) {
	t.Helper()
	if got.Metrics.LogicalRequests.Value != nil || got.Series != nil || got.Providers.Items != nil ||
		got.Models.Items != nil || got.Endpoints.Items != nil {
		t.Fatalf("failed summary returned a partial aggregate: %+v", got)
	}
}

func TestUsageSummaryHasFiveSecondReadBudget(t *testing.T) {
	t.Run("completes after the shared one-second bound", func(t *testing.T) {
		s, scope := usageFixture(t)
		release := holdUsageReadPool(t, s)
		before := s.readDB.Stats().WaitCount
		started := time.Now()
		result := usageSummaryResult(t, s, scope, context.Background())
		waitUsageReadPool(t, s, before)
		time.Sleep(1200 * time.Millisecond)
		release()
		select {
		case got := <-result:
			if got.err != nil {
				t.Fatalf("summary after 1.2s: %v", got.err)
			}
			if elapsed := time.Since(started); elapsed <= time.Second {
				t.Fatalf("summary completed before the shared one-second bound: %s", elapsed)
			}
			if got.summary.Metrics.LogicalRequests.Value == nil {
				t.Fatalf("summary lost its metrics: %+v", got.summary)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("summary did not finish after the read pool was released")
		}
	})

	t.Run("fails without partials at five seconds", func(t *testing.T) {
		s, scope := usageFixture(t)
		release := holdUsageReadPool(t, s)
		before := s.readDB.Stats().WaitCount
		started := time.Now()
		result := usageSummaryResult(t, s, scope, context.Background())
		waitUsageReadPool(t, s, before)
		select {
		case got := <-result:
			elapsed := time.Since(started)
			release()
			var se *Error
			if got.err == nil || !errors.As(got.err, &se) || se.Code != CodeSnapshotTimeout {
				t.Fatalf("summary deadline error = %v", got.err)
			}
			if elapsed < 4*time.Second {
				t.Fatalf("summary failed before its five-second budget: %s", elapsed)
			}
			if elapsed > 6*time.Second {
				t.Fatalf("summary exceeded its five-second budget: %s", elapsed)
			}
			requireEmptySummary(t, got.summary)
		case <-time.After(7 * time.Second):
			release()
			t.Fatal("summary did not stop at its five-second budget")
		}
	})

	t.Run("earlier parent cancellation wins", func(t *testing.T) {
		s, scope := usageFixture(t)
		release := holdUsageReadPool(t, s)
		before := s.readDB.Stats().WaitCount
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		started := time.Now()
		result := usageSummaryResult(t, s, scope, ctx)
		waitUsageReadPool(t, s, before)
		select {
		case got := <-result:
			elapsed := time.Since(started)
			release()
			if got.err == nil {
				t.Fatal("cancelled summary returned a result")
			}
			if elapsed > 2*time.Second {
				t.Fatalf("parent cancellation did not win over the summary budget: %s", elapsed)
			}
			requireEmptySummary(t, got.summary)
		case <-time.After(3 * time.Second):
			release()
			t.Fatal("summary did not stop after the parent context ended")
		}
	})
}

func usageReadPoolTimeout(t *testing.T, s *Store, read func() error) (time.Duration, error) {
	t.Helper()
	return usagePoolTimeout(t, s.readDB, maxReadConns, read)
}

func usageSnapshotPoolTimeout(t *testing.T, s *Store, read func() error) (time.Duration, error) {
	t.Helper()
	return usagePoolTimeout(t, s.snapshotDB, maxSnapshotConns, read)
}

func usagePoolTimeout(t *testing.T, pool *sql.DB, conns int, read func() error) (time.Duration, error) {
	t.Helper()
	release := holdUsagePool(t, pool, conns)
	before := pool.Stats().WaitCount
	started := time.Now()
	result := make(chan error, 1)
	go func() { result <- read() }()
	waitPool(t, pool, before)
	select {
	case err := <-result:
		elapsed := time.Since(started)
		release()
		return elapsed, err
	case <-time.After(2 * time.Second):
		release()
		t.Fatal("read did not fail at the one-second read budget")
		return 0, nil
	}
}

func requireSharedBudgetTimeout(t *testing.T, elapsed time.Duration, err error) {
	t.Helper()
	var se *Error
	if err == nil || !errors.As(err, &se) || se.Code != CodeSnapshotTimeout {
		t.Fatalf("shared read deadline error = %v", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("shared read exceeded its one-second budget: %s", elapsed)
	}
}

func TestUsageSharedReadsKeepOneSecondBudget(t *testing.T) {
	t.Run("page", func(t *testing.T) {
		s, scope := usageFixture(t)
		elapsed, err := usageReadPoolTimeout(t, s, func() error {
			_, err := s.QueryUsageRequests(context.Background(), UsagePageInput{Scope: scope, Limit: 10})
			return err
		})
		requireSharedBudgetTimeout(t, elapsed, err)
	})

	t.Run("calendar", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		q := UsageCalendarQuery{
			Timezone: "UTC", Source: "legacy",
			Endpoint: UsageSelector{Mode: "all"},
			Provider: UsageSelector{Mode: "all"},
			Model:    UsageSelector{Mode: "all"},
		}
		elapsed, err := usageReadPoolTimeout(t, s, func() error {
			_, err := s.ReadUsageCalendar(context.Background(), q, time.UnixMilli(usageFixtureNowMS))
			return err
		})
		requireSharedBudgetTimeout(t, elapsed, err)
	})

	t.Run("snapshot own pool", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		elapsed, err := usageSnapshotPoolTimeout(t, s, func() error {
			_, err := s.ReadRoutingSnapshot(context.Background(), usageFixtureNowMS)
			return err
		})
		requireSharedBudgetTimeout(t, elapsed, err)
	})
}
