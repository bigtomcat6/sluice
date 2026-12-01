package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageStorageCountsDBWALAndSHA(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router.db")
	for name, size := range map[string]int64{"router.db": 1000, "router.db-wal": 200, "router.db-shm": 50} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{path: path}
	got := s.UsageStorage()
	if got.State != "within_budget" || got.UsedBytes == nil || *got.UsedBytes != 1250 {
		t.Fatalf("storage = %+v", got)
	}
	if err := os.Remove(path + "-shm"); err != nil {
		t.Fatal(err)
	}
	got = s.UsageStorage()
	if got.UsedBytes == nil || *got.UsedBytes != 1200 {
		t.Fatalf("missing sidecar = %+v", got)
	}
}

func TestUsageStorageOverBudgetAndUnavailable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router.db")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(UsageStorageBudgetBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s := &Store{path: path}
	if got := s.UsageStorage(); got.State != "over_budget" {
		t.Fatalf("large db = %+v", got)
	}
	// A non-regular path is an explicit unavailable state, not a fabricated 0.
	if got := (&Store{path: dir}).UsageStorage(); got.State != "unavailable" || got.UsedBytes != nil {
		t.Fatalf("directory path = %+v", got)
	}
}

func TestEvictUsageDayCacheLeavesFacts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	day := timeDay(started)
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, started)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	if n, err := s.EvictUsageDayCache(ctx, nil, 10); err != nil || n != 1 {
		t.Fatalf("evict = %d %v", n, err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_day_cache") != 0 {
		t.Fatal("cache not evicted")
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 {
		t.Fatal("eviction deleted facts")
	}
}

func timeDay(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.DateOnly)
}
