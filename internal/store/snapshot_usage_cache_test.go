package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	snapshotUsageDay     = time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC).UnixMilli()
	snapshotUsageNoon    = snapshotUsageDay + int64(12*time.Hour/time.Millisecond)
	snapshotUsageMorning = snapshotUsageDay + int64(1*time.Hour/time.Millisecond)
	snapshotUsageLate    = snapshotUsageDay + int64(11*time.Hour/time.Millisecond)
	// The no-mutable-row lookback places the cut five minutes before noon.
	snapshotUsageFrozenCut = snapshotUsageNoon - int64(5*time.Minute/time.Millisecond)
)

func (s *Store) snapshotUsagePublished() *snapshotUsagePrefix {
	return s.usagePrefix.Load()
}

func snapshotUsageEnable(t *testing.T, s *Store) {
	t.Helper()
	s.EnableSnapshotUsageCache()
}

func snapshotUsageWarmAt(t *testing.T, s *Store, nowMS int64) {
	t.Helper()
	s.now = func() int64 { return nowMS }
	if err := s.warmSnapshotUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func snapshotUsageWhole(t *testing.T, s *Store, nowMS int64) []ProviderDayStats {
	t.Helper()
	ctx := context.Background()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.UnixMilli(nowMS).UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	got, err := readProviderDayStats(ctx, tx, start.UnixMilli(), start.AddDate(0, 0, 1).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func snapshotUsageRead(t *testing.T, s *Store, nowMS int64) RoutingSnapshotData {
	t.Helper()
	got, err := s.ReadRoutingSnapshot(context.Background(), nowMS)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func snapshotUsageRequireMatchesWhole(t *testing.T, s *Store, nowMS int64) RoutingSnapshotData {
	t.Helper()
	got := snapshotUsageRead(t, s, nowMS)
	if got.UsageTodayOmitted {
		t.Fatal("today usage omitted with a warm prefix")
	}
	want := snapshotUsageWhole(t, s, nowMS)
	if !reflect.DeepEqual(got.Providers, want) {
		t.Fatalf("cached providers = %+v, want whole-day %+v", got.Providers, want)
	}
	return got
}

func snapshotUsageLegacy(t *testing.T, s *Store, n int, provider string, started int64, usage CompletionUsage) {
	t.Helper()
	in := usageStartInput(n, "snapshot-usage-endpoint", provider, "snapshot-usage-model", started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	status := "completed"
	if usage.State != nil && *usage.State == "missing" {
		status = "failed"
	}
	c := Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: status,
		CommitState: "yes", DispatchStarted: boolPtr(true), Usage: usage,
	}
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func snapshotUsageAttemptParent(t *testing.T, s *Store, n int, provider, model string, parentStarted, attemptStarted int64, usage CompletionUsage) TurnStartInput {
	t.Helper()
	in := usageStartInput(n, "snapshot-usage-endpoint", provider, model, parentStarted)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: provider, ModelID: model,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: attemptStarted, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(context.Background(), AttemptOutcome{
		RequestID: in.RequestID, Number: 1, FinishedAtMS: attemptStarted + 100, Status: "completed",
		CommitState: "yes", UpstreamStatus: ptrI(200), TTFTMS: ptrI(10), Usage: usage, DispatchStarted: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(context.Background(), Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(parentStarted + 300), Status: "completed",
		CommitState: "yes", DispatchStarted: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	return in
}

// A warm prefix plus the indexed tail must reproduce the whole-day aggregate
// exactly, including unknown usage and attempt attribution.
func TestSnapshotUsageCacheMatchesWholeDay(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 1, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageLegacy(t, s, 2, "alpha", snapshotUsageLate, usageCompleteUsage(nil, nil, nil, "missing"))
	snapshotUsageAttemptParent(t, s, 3, "beta", "beta-model", snapshotUsageMorning,
		snapshotUsageMorning+int64(time.Minute/time.Millisecond), usageCompleteUsage(ptrI(7), ptrI(1), ptrI(2), "complete"))
	snapshotUsageAttemptParent(t, s, 4, "gamma", "gamma-model", snapshotUsageLate,
		snapshotUsageLate+int64(time.Minute/time.Millisecond), usageCompleteUsage(nil, nil, nil, "missing"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if got.UsageDay != "2026-11-24" || len(got.Providers) != 3 {
		t.Fatalf("wrong day projection: %+v", got)
	}
}

func TestSnapshotUsageCacheColdOmitsToday(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 1, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageEnable(t, s)
	cold := snapshotUsageRead(t, s, snapshotUsageNoon)
	if !cold.UsageTodayOmitted || cold.UsageDay != "" || len(cold.Providers) != 0 {
		t.Fatalf("cold cache published today: %+v", cold)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

// A completion after the warm cut is tail-only: the next tick must show it
// without any prefix rebuild.
func TestSnapshotUsageCacheTailTracksCompletion(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	// Still inside the five-minute horizon, so completion is tail-only.
	started := snapshotUsageNoon - int64(time.Minute/time.Millisecond)
	in := usageStartInput(1, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if before == nil || before.cut != snapshotUsageFrozenCut || before.cut > started {
		t.Fatalf("cut mismatch: %+v", before)
	}
	if err := s.Complete(context.Background(), Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: "completed",
		CommitState: "yes", DispatchStarted: boolPtr(true),
		Usage: usageCompleteUsage(ptrI(9), ptrI(3), ptrI(4), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if after := s.snapshotUsagePublished(); after != before {
		t.Fatal("tail read rebuilt the prefix")
	}
}

func TestSnapshotUsageCacheBackdatedAdmissionInvalidates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	in := usageStartInput(2, "snapshot-usage-endpoint", "backdated", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	cold := snapshotUsageRead(t, s, snapshotUsageNoon)
	if !cold.UsageTodayOmitted {
		t.Fatalf("backdated admission reused a stale prefix: %+v", cold)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

func TestSnapshotUsageCacheBackdatedAttemptInvalidates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(3, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	if p := s.snapshotUsagePublished(); p == nil || p.cut != snapshotUsageMorning {
		t.Fatalf("inflight parent did not pin the cut: %+v", p)
	}
	// The attempt starts before the pinned cut even though its parent is live.
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "alpha", ModelID: "snapshot-usage-model",
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: snapshotUsageMorning - int64(time.Minute/time.Millisecond), Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatal("backdated first attempt reused a stale prefix")
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

// The first attempt can arrive while its parent is still in the tail; it must
// replace the parent contribution without double counting or a prefix rebuild.
func TestSnapshotUsageCacheFirstAttemptInTail(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	parentStart := snapshotUsageNoon - int64(2*time.Minute/time.Millisecond)
	attemptStart := snapshotUsageNoon - int64(time.Minute/time.Millisecond)
	in := usageStartInput(4, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", parentStart)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "beta", ModelID: "snapshot-usage-model",
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: attemptStart, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(context.Background(), AttemptOutcome{
		RequestID: in.RequestID, Number: 1, FinishedAtMS: attemptStart + 100, Status: "completed",
		CommitState: "yes", UpstreamStatus: ptrI(200), Usage: usageCompleteUsage(ptrI(4), ptrI(1), ptrI(2), "complete"),
		DispatchStarted: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if after := s.snapshotUsagePublished(); after != before {
		t.Fatal("tail attempt rebuild the prefix")
	}
}

// A cross-midnight attempt is attributed to the day of attempt.started_at_ms;
// its yesterday parent must not leak into today.
func TestSnapshotUsageCacheCrossMidnightAttempt(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	parentStart := snapshotUsageDay - int64(30*time.Minute/time.Millisecond)
	snapshotUsageAttemptParent(t, s, 5, "cross", "cross-model", parentStart,
		snapshotUsageDay+int64(10*time.Minute/time.Millisecond), usageCompleteUsage(ptrI(11), ptrI(2), ptrI(5), "complete"))
	snapshotUsageLegacy(t, s, 6, "yesterday-legacy", parentStart,
		usageCompleteUsage(ptrI(90), ptrI(0), ptrI(9), "complete"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].ProviderID != "cross" || got.Providers[0].PromptTokens != 11 {
		t.Fatalf("cross-midnight attribution: %+v", got.Providers)
	}
}

func TestSnapshotUsageCacheUTCResetOmitsStaleDay(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 7, "day-one", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	next := snapshotUsageDay + int64(24*time.Hour/time.Millisecond)
	snapshotUsageLegacy(t, s, 8, "day-two", next+int64(time.Hour/time.Millisecond), usageCompleteUsage(ptrI(50), ptrI(5), ptrI(6), "complete"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	stale := snapshotUsageRead(t, s, next+int64(12*time.Hour/time.Millisecond))
	if !stale.UsageTodayOmitted || len(stale.Providers) != 0 {
		t.Fatalf("previous day prefix after UTC reset: %+v", stale)
	}
	snapshotUsageWarmAt(t, s, next+int64(12*time.Hour/time.Millisecond))
	got := snapshotUsageRequireMatchesWhole(t, s, next+int64(12*time.Hour/time.Millisecond))
	if len(got.Providers) != 1 || got.Providers[0].ProviderID != "day-two" {
		t.Fatalf("new day projection: %+v", got.Providers)
	}
}

func TestSnapshotUsageCacheRetentionInvalidates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 9, "retained", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	now := snapshotUsageDay + int64(2*time.Hour/time.Millisecond)
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, now)
	snapshotUsageRequireMatchesWhole(t, s, now)
	// The synthetic maintenance clock makes the morning row eligible now.
	if _, err := s.RunRetention(context.Background(), snapshotUsageDay+int64(80*time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if got := snapshotUsageRead(t, s, now); !got.UsageTodayOmitted {
		t.Fatal("retention delete reused a stale prefix")
	}
	snapshotUsageWarmAt(t, s, now)
	got := snapshotUsageRequireMatchesWhole(t, s, now)
	if len(got.Providers) != 0 {
		t.Fatalf("deleted row survived: %+v", got.Providers)
	}
}

func TestSnapshotUsageCacheRestartIsCold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	first := openTestStore(t, path)
	snapshotUsageLegacy(t, first, 10, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageEnable(t, first)
	snapshotUsageWarmAt(t, first, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, first, snapshotUsageNoon)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := openRawTestStore(t, path)
	snapshotUsageEnable(t, second)
	cold := snapshotUsageRead(t, second, snapshotUsageNoon)
	if !cold.UsageTodayOmitted {
		t.Fatal("in-memory prefix survived a restart")
	}
	snapshotUsageWarmAt(t, second, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, second, snapshotUsageNoon)
}

func TestSnapshotUsageCacheTerminalParentInflightAttempt(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	s.now = func() int64 { return snapshotUsageNoon }
	in := usageStartInput(11, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	attemptStart := snapshotUsageMorning + int64(time.Minute/time.Millisecond)
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "beta", ModelID: "snapshot-usage-model",
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: attemptStart, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	// A parent can be terminal while its last attempt is still inflight.
	if _, err := s.db.Exec(`UPDATE request_records SET status='cancelled',finished_at_ms=?,downstream_commit_state='no' WHERE request_id=?`, attemptStart+50, in.RequestID); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	p := s.snapshotUsagePublished()
	if p == nil || p.cut > attemptStart {
		t.Fatalf("terminal-parent inflight attempt did not pin the cut: %+v", p)
	}
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	// Move the horizon past the attempt start so finishing it is tail-only.
	later := attemptStart + int64(4*time.Minute/time.Millisecond)
	s.now = func() int64 { return later }
	if err := s.FinishAttempt(context.Background(), AttemptOutcome{
		RequestID: in.RequestID, Number: 1, FinishedAtMS: attemptStart + 100, Status: "failed",
		CommitState: "no", UpstreamStatus: ptrI(503), Usage: usageCompleteUsage(ptrI(8), ptrI(1), ptrI(2), "complete"),
		DispatchStarted: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	snapshotUsageRequireMatchesWhole(t, s, later)
}

func TestSnapshotUsageCacheOverflowAtMerge(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 12, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(1<<63-1), ptrI(0), ptrI(0), "complete"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	// This row lands after the frozen cut, so only the merge can detect it.
	snapshotUsageLegacy(t, s, 13, "alpha", snapshotUsageNoon+int64(time.Minute/time.Millisecond),
		usageCompleteUsage(ptrI(10), ptrI(0), ptrI(0), "complete"))
	if _, err := s.ReadRoutingSnapshot(context.Background(), snapshotUsageNoon); err == nil {
		t.Fatal("prefix/tail merge did not detect integer overflow")
	} else {
		requireCode(t, err, CodeSnapshotOverflow)
	}
}

func TestSnapshotUsageCacheInvalidPrefixOmits(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(14, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(context.Background(), Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(snapshotUsageMorning + 100), Status: "completed",
		CommitState: "yes", DispatchStarted: boolPtr(true),
		Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET provider_id=? WHERE request_id=?`, strings.Repeat("PRIVATE_SENTINEL", 1000), in.RequestID); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	s.now = func() int64 { return snapshotUsageNoon }
	if err := s.warmSnapshotUsage(context.Background()); err == nil {
		t.Fatal("malformed prefix metadata was accepted")
	}
	if p := s.snapshotUsagePublished(); p != nil {
		t.Fatalf("malformed prefix published a partial day: %+v", p)
	}
}

func TestSnapshotUsageCacheAdvanceFoldsOnlyNewRange(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 15, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageEnable(t, s)
	first := snapshotUsageDay + int64(10*time.Hour/time.Millisecond)
	snapshotUsageWarmAt(t, s, first)
	p := s.snapshotUsagePublished()
	if p == nil || p.cut != first-int64(5*time.Minute/time.Millisecond) {
		t.Fatalf("first cut: %+v", p)
	}
	// This row lands after the published cut and is only folded on advance.
	snapshotUsageLegacy(t, s, 16, "beta", first+int64(2*time.Minute/time.Millisecond), usageCompleteUsage(ptrI(4), ptrI(1), ptrI(2), "complete"))
	snapshotUsageRequireMatchesWhole(t, s, first)
	second := snapshotUsageDay + int64(11*time.Hour/time.Millisecond)
	snapshotUsageWarmAt(t, s, second)
	p = s.snapshotUsagePublished()
	if p == nil || p.cut != second-int64(5*time.Minute/time.Millisecond) {
		t.Fatalf("advanced cut: %+v", p)
	}
	got := snapshotUsageRequireMatchesWhole(t, s, second)
	if len(got.Providers) != 2 {
		t.Fatalf("advance lost a provider: %+v", got.Providers)
	}
}

func TestSnapshotUsageCacheTailUsesIndexes(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageAttemptParent(t, s, 17, "alpha", "snapshot-usage-model", snapshotUsageMorning,
		snapshotUsageMorning+int64(time.Minute/time.Millisecond), usageCompleteUsage(ptrI(1), ptrI(0), ptrI(0), "complete"))
	query := providerDayStatsSQL(dispatchRowsSQL)
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+query, snapshotUsageLate, snapshotUsageDay+int64(24*time.Hour/time.Millisecond))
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
	if !strings.Contains(plan, "USING INDEX idx_request_records_started_at (started_at_ms>? AND started_at_ms<?)") {
		t.Fatal("tail does not use the request time index:", plan)
	}
	if !strings.Contains(plan, "USING INDEX idx_request_attempts_started_at (started_at_ms>? AND started_at_ms<?)") {
		t.Fatal("tail does not use the attempt time index:", plan)
	}
	t.Log(plan)
}

func TestSnapshotUsageCacheTickBoundsAreCutToMidnight(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	var bounds [][2]int64
	ctx := context.WithValue(context.Background(), snapshotUsageTickHookKey{}, func(from, to int64) {
		bounds = append(bounds, [2]int64{from, to})
	})
	if _, err := s.ReadRoutingSnapshot(ctx, snapshotUsageNoon); err != nil {
		t.Fatal(err)
	}
	if len(bounds) != 1 || bounds[0][0] != snapshotUsageFrozenCut || bounds[0][1] != snapshotUsageDay+int64(24*time.Hour/time.Millisecond) {
		t.Fatalf("tick read ranges = %v, want only [%d,%d)", bounds, snapshotUsageFrozenCut, snapshotUsageDay+int64(24*time.Hour/time.Millisecond))
	}
}

// A write that commits while the background prefix read is in flight must not
// publish a prefix that predates it.
func TestSnapshotUsageCachePublicationRace(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	entered := make(chan struct{})
	release := make(chan struct{})
	ctx := context.WithValue(context.Background(), snapshotUsageWarmHookKey{}, func(stage string) {
		if stage == "prefix" {
			close(entered)
			<-release
		}
	})
	done := make(chan error, 1)
	s.now = func() int64 { return snapshotUsageNoon }
	go func() { done <- s.warmSnapshotUsage(ctx) }()
	<-entered
	in := usageStartInput(18, "snapshot-usage-endpoint", "backdated", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p := s.snapshotUsagePublished(); p != nil {
		t.Fatalf("stale prefix published across commit: %+v", p)
	}
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatal("tick reused the discarded prefix")
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

func TestSnapshotUsageCacheTailValidation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	in := usageStartInput(19, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageLate)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET provider_id=? WHERE request_id=?`, strings.Repeat("PRIVATE_SENTINEL", 1000), in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRoutingSnapshot(context.Background(), snapshotUsageNoon); err == nil {
		t.Fatal("malformed tail metadata was trusted")
	} else {
		requireCode(t, err, CodeSchemaMalformed)
	}
}

// A request older than the fixed lookback that is still in flight pins the
// published cut at its own start, so its completion lands in the indexed tail:
// the tick must see the terminal usage without any prefix rebuild. Reusing the
// prefix is only safe because the tail covers the row; an undercount fails the
// whole-day comparison.
func TestSnapshotUsageCacheLongCompletionTracksTail(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(22, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if before == nil || before.cut != snapshotUsageMorning {
		t.Fatalf("inflight parent did not pin the cut: %+v", before)
	}
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if err := s.Complete(context.Background(), Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(snapshotUsageNoon), Status: "completed",
		CommitState: "yes", DispatchStarted: boolPtr(true),
		Usage: usageCompleteUsage(ptrI(12), ptrI(3), ptrI(4), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].PromptTokens != 12 {
		t.Fatalf("completed usage not projected: %+v", got.Providers)
	}
	if after := s.snapshotUsagePublished(); after != before {
		t.Fatal("tail-only completion rebuilt the prefix")
	}
}

func TestSnapshotUsageCacheBackgroundWarm(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 20, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	s.now = func() int64 { return snapshotUsageNoon }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartSnapshotUsageCache(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for s.snapshotUsagePublished() == nil {
		if time.Now().After(deadline) {
			t.Fatal("background warm did not publish the prefix")
		}
		time.Sleep(5 * time.Millisecond)
	}
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

func TestSnapshotUsageCacheRecoveryAfterWarm(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(21, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatal("recovery reused a prefix built before the bulk update")
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].Errors != 1 {
		t.Fatalf("recovered request not projected: %+v", got.Providers)
	}
}
