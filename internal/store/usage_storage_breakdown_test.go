package store

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// usageOwnerPages independently sums dbstat's aggregated page bytes for one
// owner table's btrees: the table itself, every named index, and every
// sqlite_autoindex row whose tbl_name points at it.
func usageOwnerPages(t *testing.T, s *Store, ctx context.Context, owner string) int64 {
	t.Helper()
	var pages int64
	if err := s.measureDB.QueryRowContext(ctx,
		`SELECT ifnull(sum(pgsize),0) FROM dbstat
		 WHERE aggregate = TRUE
		   AND name IN (SELECT name FROM sqlite_schema WHERE type IN ('table','index') AND tbl_name = ?)`,
		owner).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	return pages
}

// TestUsageStorageBreakdownAttributesUsagePages checks a real dbstat read: the
// live detail btrees are recent, the archived fact btrees are compressed, and
// the remainder reconciles exactly with the authoritative file total. The
// expected per-owner sums are computed independently, so a wrong attribution,
// a dropped autoindex or a scope that spills other tables into recent/compressed
// fails here.
func TestUsageStorageBreakdownAttributesUsagePages(t *testing.T) {
	s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	// Archive one old parent, then keep newer detail and attempts alongside it
	// so both live and archived usage btrees have allocated pages.
	usageArchiveEligible(t, s, 9101, usageFixtureBaseMS, 10, 4, 3)
	usageAddCompatParent(t, s, 9102, "storage-endpoint", "storage-provider", "storage-model",
		usageFixtureBaseMS+time.Hour.Milliseconds(), boolPtr(true), usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"))
	usageAddAttemptChain(t, s, 2, "storage-endpoint", "storage-model",
		usageFixtureBaseMS+2*time.Hour.Milliseconds(), "used")

	storage := s.UsageStorage()
	if storage.UsedBytes == nil {
		t.Fatalf("storage unavailable: %+v", storage)
	}
	used := *storage.UsedBytes
	recent, compressed, unknown, ok := s.UsageStorageBreakdown(ctx, used)
	if !ok {
		t.Fatal("dbstat breakdown unavailable")
	}
	expectedRecent := usageOwnerPages(t, s, ctx, "request_records") + usageOwnerPages(t, s, ctx, "request_attempts")
	expectedCompressed := usageOwnerPages(t, s, ctx, "usage_utc_groups") + usageOwnerPages(t, s, ctx, "usage_utc_units")
	if expectedRecent <= 0 || expectedCompressed <= 0 {
		t.Fatalf("fixture has no usage pages: recent=%d compressed=%d", expectedRecent, expectedCompressed)
	}
	if recent != expectedRecent || compressed != expectedCompressed {
		t.Fatalf("breakdown recent=%d compressed=%d, want %d/%d", recent, compressed, expectedRecent, expectedCompressed)
	}
	// request_records carries a UNIQUE autoindex, so its owner total must
	// include more than the table btree alone; an autoindex left in the
	// remainder would make the two equal.
	var tableOnly int64
	if err := s.measureDB.QueryRowContext(ctx,
		`SELECT ifnull(sum(pgsize),0) FROM dbstat WHERE aggregate = TRUE AND name = 'request_records'`).Scan(&tableOnly); err != nil {
		t.Fatal(err)
	}
	if tableOnly <= 0 || usageOwnerPages(t, s, ctx, "request_records") <= tableOnly {
		t.Fatalf("request_records pages=%d table-only=%d, want autoindex attributed", usageOwnerPages(t, s, ctx, "request_records"), tableOnly)
	}
	// Other tables are never zeroed out of existence: they stay in the unknown
	// remainder, and all three parts still sum to the caller's total.
	var otherPages int64
	if err := s.measureDB.QueryRowContext(ctx,
		`SELECT ifnull(sum(pgsize),0) FROM dbstat WHERE aggregate = TRUE AND name = 'usage_day_cache'`).Scan(&otherPages); err != nil {
		t.Fatal(err)
	}
	if otherPages <= 0 || unknown < otherPages {
		t.Fatalf("unknown=%d does not cover unrelated pages=%d", unknown, otherPages)
	}
	if unknown < 0 || recent+compressed+unknown != used {
		t.Fatalf("breakdown %d+%d+%d != %d", recent, compressed, unknown, used)
	}
	// Attribution can never exceed the authoritative file total. A caller
	// measurement smaller than the classified pages must be honest fallback,
	// as must a missing read pool or negative total.
	if _, _, _, ok := s.UsageStorageBreakdown(ctx, 0); ok {
		t.Fatal("zero used bytes accepted despite allocated pages")
	}
	if _, _, _, ok := s.UsageStorageBreakdown(ctx, -1); ok {
		t.Fatal("negative used bytes accepted")
	}
	if _, _, _, ok := (&Store{}).UsageStorageBreakdown(ctx, used); ok {
		t.Fatal("missing read pool accepted")
	}
}

// TestUsageStorageBreakdownPlanScansOwnerBtreesOnly guards the performance and
// cancellation constraints that a real read cannot regress to a full-file
// dbstat page scan: sqlite_schema must stay the outer loop and dbstat must
// receive the name constraint, so it visits only the four owners' btrees. It
// must not use aggregate mode, which walks one whole btree inside a single
// SQLite step and ignores cancellation until that btree finishes. The old
// whole-database query planned as `SCAN d VIRTUAL TABLE INDEX 0x0`.
func TestUsageStorageBreakdownPlanScansOwnerBtreesOnly(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	rows, err := s.measureDB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+usageStorageBreakdownSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	// The schema loop must be outermost; dbstat's constraint is only usable
	// when its name argument is already available from that row.
	if len(details) == 0 || !strings.HasPrefix(details[0], "SCAN sc") {
		t.Fatalf("plan does not scan sqlite_schema first: %q", details)
	}
	scans := 0
	const dbstatScan = "SCAN d VIRTUAL TABLE INDEX "
	var index int64 = -1
	found := false
	for _, detail := range details {
		if strings.HasPrefix(detail, "SCAN ") {
			scans++
		}
		if strings.HasPrefix(detail, dbstatScan) {
			found = true
			// EQP renders the virtual-table index as "<idxNum>:<idxStr>",
			// usually hex ("0x2:"); accept decimal if a build prints it so.
			raw := strings.TrimPrefix(detail, dbstatScan)
			if colon := strings.IndexByte(raw, ':'); colon >= 0 {
				raw = raw[:colon]
			}
			value, err := strconv.ParseUint(raw, 0, 64)
			if err != nil {
				t.Fatalf("dbstat index %q: %v", detail, err)
			}
			index = int64(value)
		}
	}
	if !found || index < 0 {
		t.Fatalf("plan has no dbstat scan: %q", details)
	}
	if scans != 2 {
		t.Fatalf("plan scans %d sources, want sqlite_schema and dbstat only: %q", scans, details)
	}
	// idxNum bits: 0x01 schema=?, 0x02 name=?, 0x04 aggregate=TRUE. Without
	// 0x02 dbstat walks every page of every btree instead of one btree per
	// owner, which is the full-scan regression this test must catch.
	if index&0x02 == 0 {
		t.Fatalf("dbstat name constraint not pushed (idxNum=%#x): %q", index, details)
	}
	// 0x04 would make each whole btree one SQLite step; page rows are
	// required so cancellation can release the read transaction promptly.
	if index&0x04 != 0 {
		t.Fatalf("dbstat aggregate mode is not cancellable (idxNum=%#x): %q", index, details)
	}
}
