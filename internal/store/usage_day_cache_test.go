package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func usageCacheTestQuery() UsageCalendarQuery {
	return UsageCalendarQuery{
		Timezone: "UTC", Source: "utc",
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
	}
}

func usageCacheScope(t *testing.T, q UsageCalendarQuery, from, to, now time.Time) UsageScope {
	t.Helper()
	scope, err := ResolveUsageQuery(UsageQuery{
		Time:     UsageTimeSelection{Kind: "custom", Timezone: q.Timezone, From: from.Format(time.RFC3339Nano), To: to.Format(time.RFC3339Nano)},
		Endpoint: q.Endpoint, Provider: q.Provider, Model: q.Model,
		Status: q.Status, ErrorCode: q.ErrorCode, SessionHash: q.SessionHash,
		Bucket: "hour", Sort: "tokens",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestUsageDayCacheBuildReadAndRevisionInvalidation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	in := usageStartInput(1, "cache-endpoint", "provider-a", "model-a", started)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, started)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Entries) != 1 {
		t.Fatalf("entries = %d, want one retained detail", len(payload.Entries))
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ReadUsageDayCacheForQuery(ctx, q, day, started)
	if err != nil || !ok {
		t.Fatalf("valid cache miss: %v %v", ok, err)
	}
	if len(got.Entries) != 1 || got.Entries[0].StartedAtMS != started || got.Entries[0].BucketStartMS != 0 {
		t.Fatalf("detail entry = %+v", got.Entries)
	}
	// A completion update bumps the admission bucket revision through the
	// schema trigger; the old payload must not match.
	finish := started + 2000
	if err := s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(20), ptrI(0), ptrI(5), "complete")}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ReadUsageDayCacheForQuery(ctx, q, day, started); err != nil || ok {
		t.Fatalf("stale cache still valid: %v %v", ok, err)
	}
}

func TestUsageDayCacheEmptyBucketInsertInvalidates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := time.UnixMilli(usageFixtureBaseMS).UTC().Format(time.DateOnly)
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, usageFixtureBaseMS)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Entries) != 0 {
		t.Fatalf("empty day entries = %d", len(payload.Entries))
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	usageAddCompatParent(t, s, 2, "cache-endpoint", "provider-a", "model-a", usageFixtureBaseMS, boolPtr(true),
		usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
	if _, ok, err := s.ReadUsageDayCacheForQuery(ctx, q, day, usageFixtureBaseMS); err != nil || ok {
		t.Fatalf("new empty-bucket evidence did not invalidate: %v %v", ok, err)
	}
}

func TestUsageDayCacheWriteRejectsRacingRevision(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := time.UnixMilli(usageFixtureBaseMS).UTC().Format(time.DateOnly)
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, usageFixtureBaseMS)
	if err != nil {
		t.Fatal(err)
	}
	usageAddCompatParent(t, s, 3, "cache-endpoint", "provider-a", "model-a", usageFixtureBaseMS, boolPtr(true),
		usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
	err = s.WriteUsageDayCache(ctx, key, payload)
	if !errors.Is(err, ErrUsageCacheStale) {
		t.Fatalf("racing write = %v, want ErrUsageCacheStale", err)
	}
}

func TestUsageDayCacheInvalidPayloadKeepsVersionButIsNotReady(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	from := time.UnixMilli(usageFixtureBaseMS).UTC().Truncate(24 * time.Hour)
	day := from.Format(time.DateOnly)
	now := from.Add(5 * 24 * time.Hour)
	payload, err := s.BuildUsageDay(ctx, key, q.Timezone, day, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE usage_day_cache SET payload=json_set(payload,'$.entries','invalid')`); err != nil {
		t.Fatal(err)
	}
	// The scheduler reads row metadata and source revisions, never the payload,
	// so a corrupt payload cannot hide a valid version from it.
	versions, err := s.UsageDayVersions(ctx, q, []string{day})
	if err != nil || len(versions) != 1 {
		t.Fatalf("invalid payload versions = %v, %v; want the metadata version", versions, err)
	}
	if ready, _, err := s.UsageDayState(ctx, q, day); err != nil || ready {
		t.Fatalf("invalid payload state = %v, %v; want not ready", ready, err)
	}
	scope := usageCacheScope(t, q, from, from.Add(24*time.Hour), now)
	if _, err := s.ReadUsageSummary(ctx, scope); !errors.Is(err, ErrUsageCacheNotReady) {
		t.Fatalf("summary with invalid cache = %v, want usage cache not ready", err)
	}
}

func TestUsageDayCacheIncludesArchivedFacts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 4, started, 10, 0, 3)
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Entries) != 1 || payload.Entries[0].BucketStartMS == 0 {
		t.Fatalf("fact entries = %+v", payload.Entries)
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ReadUsageDayCacheForQuery(ctx, q, day, now)
	if err != nil || !ok || len(got.Entries) != 1 {
		t.Fatalf("fact cache = %+v %v %v", got, ok, err)
	}
}

func TestUsageSummaryRequiresAndUsesPreparedDayCache(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	from := time.UnixMilli(started).UTC().Truncate(24 * time.Hour)
	scope, err := ResolveUsageQuery(UsageQuery{
		Time:     UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: from.Format(time.RFC3339Nano), To: from.Add(24 * time.Hour).Format(time.RFC3339Nano)},
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
		Bucket: "hour", Sort: "tokens",
	}, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadUsageSummary(ctx, scope); !errors.Is(err, ErrUsageCacheNotReady) {
		t.Fatalf("old full day without cache = %v, want ErrUsageCacheNotReady", err)
	}
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.KnownTokens, 13)
	if got.Approx {
		t.Fatal("whole UTC day marked approximate")
	}
}

func TestUsageSummaryMergesOldRetainedDetailWithFacts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	updated := usageStartInput(2, "cache-endpoint", "provider-b", "model-b", started+60_000)
	updated.Binding.SessionHash = testHash("late-detail")
	updated.Binding.LastActivityAtMS = now
	if err := s.StartTurn(ctx, updated); err != nil {
		t.Fatal(err)
	}
	finish := started + 60_500
	if err := s.Complete(ctx, Completion{RequestID: updated.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(7), ptrI(0), ptrI(5), "complete")}); err != nil {
		t.Fatal(err)
	}
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	from := time.UnixMilli(started).UTC().Truncate(24 * time.Hour)
	scope, err := ResolveUsageQuery(UsageQuery{
		Time:     UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: from.Format(time.RFC3339Nano), To: from.Add(24 * time.Hour).Format(time.RFC3339Nano)},
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
		Bucket: "hour", Sort: "tokens",
	}, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	q := usageCacheTestQuery()
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Entries) != 2 {
		t.Fatalf("prepared entries = %d, want fact plus retained late detail", len(payload.Entries))
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 2)
	metricInt(t, got.Metrics.KnownTokens, 25)
}

func TestUsageSummaryHalfBucketWeightAndApproxWithoutCache(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := time.Date(2026, 11, 1, 18, 5, 0, 0, time.UTC).UnixMilli()
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 11, 2, 0, 0, 0, 0, loc)
	to := time.Date(2026, 11, 2, 12, 0, 0, 0, loc)
	scope, err := ResolveUsageQuery(UsageQuery{
		Time:     UsageTimeSelection{Kind: "custom", Timezone: "Asia/Kathmandu", From: from.Format(time.RFC3339Nano), To: to.Format(time.RFC3339Nano)},
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
		Bucket: "hour", Sort: "tokens",
	}, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if got.Metrics.LogicalRequests.Value == nil || *got.Metrics.LogicalRequests.Value != 0.5 || !got.Approx {
		t.Fatalf("half bucket summary = %+v approx=%v", got.Metrics.LogicalRequests, got.Approx)
	}
	if got.Metrics.KnownTokens.Value == nil || *got.Metrics.KnownTokens.Value != 6.5 {
		t.Fatalf("half bucket tokens = %+v", got.Metrics.KnownTokens)
	}
}

// One archived half-hour bucket can intersect two local days. Each prepared day
// holds that immutable bucket, but a merge must count its unique fact once and
// apportion it by the query overlap; otherwise a two-day request or a
// cached-day/live-day-remnant pair counts the same evidence twice.
func TestUsageDayCacheDeduplicatesCrossDayFactBucket(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := time.Date(2026, 11, 1, 18, 5, 0, 0, time.UTC).UnixMilli()
	usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}
	// The fact bucket starts at 18:00 UTC; Kathmandu midnight is 18:15 UTC, so
	// the bucket belongs half to local 2026-11-01 and half to 2026-11-02.
	dayOneStart := time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
	dayTwoEnd := time.Date(2026, 11, 3, 0, 0, 0, 0, loc)
	cacheNow := dayTwoEnd.Add(10 * 24 * time.Hour)
	q := UsageCalendarQuery{
		Timezone: "Asia/Kathmandu", Source: "utc",
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
	}
	key, err := usageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2026-11-01", "2026-11-02"} {
		payload, err := s.BuildUsageDay(ctx, key, q.Timezone, day, cacheNow.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if len(payload.Entries) != 1 || payload.Entries[0].BucketStartMS == 0 {
			t.Fatalf("prepared day %s entries = %+v", day, payload.Entries)
		}
		if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
			t.Fatal(err)
		}
	}

	cached := usageCacheScope(t, q, dayOneStart, dayTwoEnd, cacheNow)
	got, err := s.ReadUsageSummary(ctx, cached)
	if err != nil {
		t.Fatal(err)
	}
	metricFloat(t, got.Metrics.LogicalRequests, 1)
	metricFloat(t, got.Metrics.KnownTokens, 13)
	if got.Approx {
		t.Fatalf("whole bucket over two cached days was marked approximate: %+v", got.Metrics.LogicalRequests)
	}

	// The same absolute range read while both days are still live must agree.
	liveNow := dayTwoEnd.Add(time.Hour)
	live := usageCacheScope(t, q, dayOneStart, dayTwoEnd, liveNow)
	want, err := s.ReadUsageSummary(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	metricFloat(t, want.Metrics.LogicalRequests, 1)
	metricFloat(t, want.Metrics.KnownTokens, 13)

	// One prepared day plus the live remnant of the next day splits the bucket.
	// It must contribute exactly the query overlap, never twice.
	remnantEnd := time.Date(2026, 11, 2, 12, 0, 0, 0, loc)
	mixedCached := usageCacheScope(t, q, dayOneStart, remnantEnd, cacheNow)
	mixed, err := s.ReadUsageSummary(ctx, mixedCached)
	if err != nil {
		t.Fatal(err)
	}
	metricFloat(t, mixed.Metrics.LogicalRequests, 1)
	metricFloat(t, mixed.Metrics.KnownTokens, 13)
	mixedLive := usageCacheScope(t, q, dayOneStart, remnantEnd, liveNow)
	wantMixed, err := s.ReadUsageSummary(ctx, mixedLive)
	if err != nil {
		t.Fatal(err)
	}
	metricFloat(t, wantMixed.Metrics.LogicalRequests, 1)
	metricFloat(t, wantMixed.Metrics.KnownTokens, 13)

	// A unit filter selects the same unique fact; deduplication must not drop
	// or duplicate its attempt and token contribution.
	filtered := q
	filtered.Provider = usageKeySelector("a")
	filtered.Model = usageKeySelector("deepseek-v4.1-flash")
	filteredKey, err := usageDayCacheKey(filtered)
	if err != nil {
		t.Fatal(err)
	}
	filteredPayload, err := s.BuildUsageDay(ctx, filteredKey, filtered.Timezone, "2026-11-01", cacheNow.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteUsageDayCache(ctx, filteredKey, filteredPayload); err != nil {
		t.Fatal(err)
	}
	filteredScope := usageCacheScope(t, filtered, dayOneStart, remnantEnd, cacheNow)
	filteredSummary, err := s.ReadUsageSummary(ctx, filteredScope)
	if err != nil {
		t.Fatal(err)
	}
	metricFloat(t, filteredSummary.Metrics.LogicalRequests, 1)
	metricFloat(t, filteredSummary.Metrics.KnownTokens, 13)
	if filteredSummary.Metrics.AttemptFailed.CandidateSamples == nil || *filteredSummary.Metrics.AttemptFailed.CandidateSamples != 1 {
		t.Fatalf("filtered attempt samples = %+v", filteredSummary.Metrics.AttemptFailed)
	}
}

func metricFloat(t *testing.T, m UsageMetric, want float64) {
	t.Helper()
	if m.Value == nil || *m.Value != want {
		if m.Value == nil {
			t.Fatalf("metric value missing, want %v (%+v)", want, m)
		}
		t.Fatalf("metric value = %v, want %v (%+v)", *m.Value, want, m)
	}
}
