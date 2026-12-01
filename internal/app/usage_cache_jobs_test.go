package app

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func TestUsageCachePrepareUnlocksOldSummary(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	started := now.Add(-500 * 24 * time.Hour).UnixMilli()
	id := usageTestStart(t, st, 1, started)
	usageTestComplete(t, st, id, started, started+500, 500)
	if _, err := st.RunRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RunUsageUTCRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	cacheSvc := newUsageCacheService(ctx, st, "epoch-cache", func() time.Time { return now })
	api, err := usageForControl(st, "epoch-cache", func() time.Time { return now }, cacheSvc)
	if err != nil {
		t.Fatal(err)
	}
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	from := time.UnixMilli(started).UTC().Truncate(24 * time.Hour)
	query := store.UsageQuery{
		Time:     store.UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: from.Format(time.RFC3339Nano), To: from.Add(24 * time.Hour).Format(time.RFC3339Nano)},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "hour", Sort: "tokens",
	}
	if _, err := api.Summary(ctx, query); err == nil || !isUsageCacheNotReady(err) {
		t.Fatalf("unprepared old summary = %v, want usage_cache_not_ready", err)
	}
	filters := control.UsageCacheFilters{Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"}, Model: store.UsageSelector{Mode: "all"}}
	prepared, err := cacheSvc.Cache(ctx, control.UsageCacheQuery{
		Filters: filters, Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: query.Time.From, To: query.Time.To},
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Generation == nil || prepared.StatsVersion != 1 || prepared.Storage.BudgetBytes != store.UsageStorageBudgetBytes {
		t.Fatalf("prepared envelope = %+v", prepared)
	}
	deadline := time.Now().Add(20 * time.Second)
	for prepared.State != control.UsageCacheStateReady {
		if time.Now().After(deadline) {
			t.Fatalf("cache never became ready: %+v", prepared)
		}
		time.Sleep(10 * time.Millisecond)
		prepared, err = cacheSvc.Cache(ctx, control.UsageCacheQuery{
			Filters: filters, Timezone: "UTC", Action: control.UsageCacheActionRead,
			Range: &control.UsageCacheRange{From: query.Time.From, To: query.Time.To},
		})
		if err != nil {
			t.Fatal(err)
		}
		if prepared.Ranges.Custom == control.UsageCacheStateFailed || prepared.Ranges.Fourteen == control.UsageCacheStateFailed {
			t.Fatalf("required range failed: %+v", prepared)
		}
	}
	found := false
	for _, d := range prepared.Days {
		if d.Date == day && d.State == control.UsageDayStateReady {
			found = true
		}
	}
	if !found {
		t.Fatalf("prepared day missing: %+v", prepared.Days)
	}
	summary, err := api.Summary(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 1 || summary.Approx {
		t.Fatalf("cached summary = %+v", summary.Metrics.LogicalRequests)
	}
	if summary.Cache.Timezone != "UTC" || summary.Cache.StatsVersion != 1 || len(summary.Cache.DataVersion) != 64 {
		t.Fatalf("summary cache metadata = %+v", summary.Cache)
	}
	// A different timezone is a view-scoped mismatch, not a silent switch.
	mismatch, err := cacheSvc.Cache(ctx, control.UsageCacheQuery{
		Filters: filters, Timezone: "Asia/Tokyo", Action: control.UsageCacheActionRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mismatch.State != control.UsageCacheStateTimezoneMismatch || mismatch.CacheTimezone == nil || *mismatch.CacheTimezone != "UTC" || mismatch.CurrentTimezone != "Asia/Tokyo" {
		t.Fatalf("timezone mismatch = %+v", mismatch)
	}
	if _, err := cacheSvc.Cache(ctx, control.UsageCacheQuery{
		Filters: filters, Timezone: "UTC", Action: control.UsageCacheActionRetry, Generation: "stale",
	}); err == nil || usageErrorStatus(err) != 409 {
		t.Fatalf("stale generation = %v", err)
	}
	if _, err := cacheSvc.Cache(ctx, control.UsageCacheQuery{
		Filters: filters, Timezone: "UTC", Action: "bogus",
	}); err == nil || usageErrorStatus(err) != 400 {
		t.Fatalf("invalid action = %v", err)
	}
	cancel()
	cacheSvc.Wait()
}

func isUsageCacheNotReady(err error) bool {
	var ce *control.ConfigError
	return errors.As(err, &ce) && ce.Status == 409 && ce.Code == "usage_cache_not_ready"
}

func usageErrorStatus(err error) int {
	var ce *control.ConfigError
	if errors.As(err, &ce) {
		return ce.Status
	}
	return 0
}

func usageCacheTestFilters() control.UsageCacheFilters {
	return control.UsageCacheFilters{
		Endpoint: store.UsageSelector{Mode: "all"},
		Provider: store.UsageSelector{Mode: "all"},
		Model:    store.UsageSelector{Mode: "all"},
	}
}

func usageCacheTestDayState(t *testing.T, status control.UsageCacheStatus, day string) string {
	t.Helper()
	for _, item := range status.Days {
		if item.Date == day {
			return item.State
		}
	}
	t.Fatalf("day %s missing from status", day)
	return ""
}

func usageCacheTestDayVersion(t *testing.T, status control.UsageCacheStatus, day string) *string {
	t.Helper()
	for _, item := range status.Days {
		if item.Date == day {
			return item.DataVersion
		}
	}
	t.Fatalf("day %s missing from status", day)
	return nil
}

func usageCacheWaitDay(t *testing.T, svc *usageCacheService, q control.UsageCacheQuery, day, want string) control.UsageCacheStatus {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		status, err := svc.Cache(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if usageCacheTestDayState(t, status, day) == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("day %s never reached %s: %+v", day, want, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUsageCacheReadyDayRevalidatesAndPrepareRecovers(t *testing.T) {
	for _, tc := range []struct {
		name, recovery string
		archives       bool
	}{
		{name: "late completion changes source revisions", recovery: "read"},
		{name: "archive removes the prepared row", archives: true, recovery: "read"},
		{name: "prepare revalidates a stale ready day", recovery: "prepare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
			started := time.Date(2026, 11, 15, 6, 0, 0, 0, time.UTC).UnixMilli()
			id := usageTestStart(t, st, 1, started)
			usageTestComplete(t, st, id, started, started+500, 500)
			if _, err := st.RunRetention(ctx, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			svc := newUsageCacheService(ctx, st, "epoch-cache", func() time.Time { return now })
			api, err := usageForControl(st, "epoch-cache", func() time.Time { return now }, svc)
			if err != nil {
				t.Fatal(err)
			}
			day := time.UnixMilli(started).UTC().Format(time.DateOnly)
			rangeQuery := &control.UsageCacheRange{
				From: time.UnixMilli(started).UTC().Truncate(24 * time.Hour).Format(time.RFC3339Nano),
				To:   time.UnixMilli(started).UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Format(time.RFC3339Nano),
			}
			base := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Range: rangeQuery}
			base.Action = control.UsageCacheActionPrepare
			usageCacheWaitDay(t, svc, base, day, control.UsageDayStateReady)
			usageQuery := store.UsageQuery{
				Time:     store.UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: rangeQuery.From, To: rangeQuery.To},
				Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
				Model: store.UsageSelector{Mode: "all"}, Bucket: "hour", Sort: "tokens",
			}
			summary, err := api.Summary(ctx, usageQuery)
			if err != nil {
				t.Fatal(err)
			}
			if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 1 {
				t.Fatalf("initial summary = %+v", summary.Metrics.LogicalRequests)
			}

			// A request admitted in the same prepared day changes the bucket
			// revision. Archiving additionally deletes the derived cache row.
			id = usageTestStart(t, st, 2, started+60_000)
			usageTestComplete(t, st, id, started+60_000, started+61_000, 500)
			if tc.archives {
				if _, err := st.RunRetention(ctx, now.UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			read := base
			read.Action = control.UsageCacheActionRead
			if tc.recovery == "prepare" {
				prepare := base
				prepare.Action = control.UsageCacheActionPrepare
				status, err := svc.Cache(ctx, prepare)
				if err != nil {
					t.Fatal(err)
				}
				if got := usageCacheTestDayState(t, status, day); got == control.UsageDayStateReady {
					t.Fatalf("prepare kept a stale day ready: %+v", status.Days)
				}
			} else {
				status, err := svc.Cache(ctx, read)
				if err != nil {
					t.Fatal(err)
				}
				if got := usageCacheTestDayState(t, status, day); got == control.UsageDayStateReady {
					t.Fatalf("stale day still reported ready: %+v", status.Days)
				}
			}
			// Both a status read and prepare must have scheduled the stale day;
			// polling status alone recovers instead of returning 409 forever.
			usageCacheWaitDay(t, svc, read, day, control.UsageDayStateReady)
			summary, err = api.Summary(ctx, usageQuery)
			if err != nil {
				t.Fatalf("summary stayed 409 after prepare: %v", err)
			}
			if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 2 {
				t.Fatalf("recovered summary = %+v", summary.Metrics.LogicalRequests)
			}
		})
	}
}

func TestUsageCachePrepareSchedulesDayRollover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	// The service goroutine reads this clock concurrently, so the test clock is
	// guarded rather than a bare captured variable.
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	svc := newUsageCacheService(ctx, st, "epoch-cache", clock)
	base := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	firstDay := now.Format(time.DateOnly)
	// Today is read live, so it is ready before any durable day exists.
	usageCacheWaitDay(t, svc, base, firstDay, control.UsageDayStateReady)

	// Four days later the prepared day has crossed the 72h detail boundary and
	// now needs a cache row; the new today is still live.
	clockMu.Lock()
	now = now.Add(4 * 24 * time.Hour)
	clockMu.Unlock()
	read := base
	read.Action = control.UsageCacheActionRead
	status, err := svc.Cache(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageCacheTestDayState(t, status, firstDay); got == control.UsageDayStateReady && usageCacheTestDayVersion(t, status, firstDay) == nil {
		t.Fatalf("newly required day stayed live-ready: %+v", status.Days)
	}
	if got := usageCacheTestDayState(t, status, now.Format(time.DateOnly)); got != control.UsageDayStateReady {
		t.Fatalf("new today = %q, want live ready", got)
	}
	prepare := base
	prepare.Action = control.UsageCacheActionPrepare
	usageCacheWaitDay(t, svc, prepare, firstDay, control.UsageDayStateReady)
}

// newUsageCacheClockTest builds a manual service (no worker goroutine) whose
// clock the test can move between Cache calls. The test drives queued tasks
// itself, so scheduling and completion are deterministic.
func newUsageCacheClockTest(t *testing.T, now *time.Time) *usageCacheService {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = st.Close()
	})
	return &usageCacheService{st: st, epoch: "epoch-cache", ctx: ctx, now: func() time.Time { return *now },
		jobs: map[string]*usageCacheJob{}}
}

// TestUsageCacheReadSchedulesDayRollover pins that a running job adds the
// foreground days that become complete after the local date crossed the 72h
// boundary. The GUI reads the job while it polls; it only sends prepare when
// the day cache is missing, so a read must schedule this work itself.
func TestUsageCacheReadSchedulesDayRollover(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := newUsageCacheClockTest(t, &now)
	ctx := svc.ctx
	base := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	status, err := svc.Cache(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if status.Generation == nil {
		t.Fatal("prepare returned no generation")
	}
	generation := *status.Generation
	read := base
	read.Action = control.UsageCacheActionRead

	// Complete only the foreground 14d window; the remaining prewarm stays
	// queued and must not hide a missing foreground day later.
	for status.Ranges.Fourteen != control.UsageCacheStateReady {
		svc.process(usageCacheTakeTask(t, svc))
		status, err = svc.Cache(ctx, read)
		if err != nil {
			t.Fatal(err)
		}
	}
	preparedDays := []string{"2026-11-11", "2026-11-12", "2026-11-13", "2026-11-14", "2026-11-15", "2026-11-16"}
	preparedVersions := make(map[string]string, len(preparedDays))
	for _, day := range preparedDays {
		version := usageCacheTestDayVersion(t, status, day)
		if version == nil {
			t.Fatalf("prepared day %s has no data version", day)
		}
		preparedVersions[day] = *version
	}

	// Four days later the prepared day has crossed the 72h boundary and belongs
	// to the complete 7d/14d windows. None of these four days existed in the job
	// at prepare time, when they were still live.
	now = now.Add(4 * 24 * time.Hour)
	const firstDay = "2026-11-20"
	newDays := []string{"2026-11-17", "2026-11-18", "2026-11-19", firstDay}
	status, err = svc.Cache(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if status.Generation == nil || *status.Generation != generation {
		t.Fatalf("read generation = %v, want the prepared generation %s", status.Generation, generation)
	}
	for _, day := range newDays {
		if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStatePending {
			t.Fatalf("newly required day %s = %q, want pending before its build", day, got)
		}
	}

	svc.mu.Lock()
	var job *usageCacheJob
	for _, candidate := range svc.jobs {
		job = candidate
	}
	if job == nil {
		svc.mu.Unlock()
		t.Fatal("read did not retain the prepared job")
	}
	queued := make(map[string]int, len(svc.queue))
	for _, task := range svc.queue {
		queued[task.day]++
	}
	states := make(map[string]usageCacheDayState, len(newDays))
	for _, day := range newDays {
		if state := job.days[day]; state != nil {
			states[day] = *state
		}
	}
	svc.mu.Unlock()
	for _, day := range newDays {
		state, ok := states[day]
		if !ok || state.state != control.UsageDayStatePending || !state.queued || state.history {
			t.Fatalf("newly required day %s state = %+v, present=%v; want queued foreground pending", day, state, ok)
		}
		if queued[day] != 1 {
			t.Fatalf("newly required day %s queued %d times, want once", day, queued[day])
		}
	}
	// A read must not rebuild days that were already ready and must not touch
	// their published data versions.
	for _, day := range preparedDays {
		if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStateReady {
			t.Fatalf("prepared day %s = %q after rollover", day, got)
		}
		if got := usageCacheTestDayVersion(t, status, day); got == nil || *got != preparedVersions[day] {
			t.Fatalf("prepared day %s version = %v, want %s", day, got, preparedVersions[day])
		}
		if queued[day] != 0 {
			t.Fatalf("read re-queued already ready day %s", day)
		}
	}

	// Polling again must reuse the queued work instead of duplicating it.
	queuedBefore := len(svc.queue)
	if _, err := svc.Cache(ctx, read); err != nil {
		t.Fatal(err)
	}
	if queuedAfter := len(svc.queue); queuedAfter != queuedBefore {
		t.Fatalf("second read changed queued work from %d to %d", queuedBefore, queuedAfter)
	}

	// The new work runs before optional prewarm and makes the 14d window ready
	// without a prepare.
	for i := 0; i < len(newDays); i++ {
		task := usageCacheTakeTask(t, svc)
		if task.state.history {
			t.Fatalf("newly required day %s waited behind prewarm", firstDay)
		}
		svc.process(task)
	}
	status, err = svc.Cache(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != control.UsageCacheStateReady || status.Ranges.SevenDay != control.UsageCacheStateReady ||
		status.Ranges.Fourteen != control.UsageCacheStateReady {
		t.Fatalf("final state = %q, ranges = %+v: %+v", status.State, status.Ranges, status.Days)
	}
	if status.Generation == nil || *status.Generation != generation {
		t.Fatalf("final generation = %v, want %s", status.Generation, generation)
	}
	for _, day := range newDays {
		if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStateReady {
			t.Fatalf("newly required day %s = %q after its build", day, got)
		}
		if got := usageCacheTestDayVersion(t, status, day); got == nil {
			t.Fatalf("newly required day %s has no data version after its build", day)
		}
	}
	for _, day := range preparedDays {
		if got := usageCacheTestDayVersion(t, status, day); got == nil || *got != preparedVersions[day] {
			t.Fatalf("prepared day %s was rebuilt: version %v, want %s", day, got, preparedVersions[day])
		}
	}
}

// TestUsageCacheReadAdoptsReadyDayWithoutRebuild pins that a foreground day
// missing from the job but already served by a valid durable row is adopted
// ready. The read must not queue a second build for existing work.
func TestUsageCacheReadAdoptsReadyDayWithoutRebuild(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := newUsageCacheClockTest(t, &now)
	ctx := svc.ctx
	base := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	status, err := svc.Cache(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	read := base
	read.Action = control.UsageCacheActionRead
	for status.Ranges.Fourteen != control.UsageCacheStateReady {
		svc.process(usageCacheTakeTask(t, svc))
		status, err = svc.Cache(ctx, read)
		if err != nil {
			t.Fatal(err)
		}
	}
	const day = "2026-11-11"
	version := usageCacheTestDayVersion(t, status, day)
	if version == nil {
		t.Fatalf("prepared day %s has no data version", day)
	}
	svc.mu.Lock()
	var job *usageCacheJob
	for _, candidate := range svc.jobs {
		job = candidate
	}
	if job != nil {
		delete(job.days, day)
	}
	svc.mu.Unlock()
	if job == nil {
		t.Fatal("prepared job disappeared before the adoption read")
	}

	queuedBefore := len(svc.queue)
	status, err = svc.Cache(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageCacheTestDayVersion(t, status, day); got == nil || *got != *version {
		t.Fatalf("adopted day %s version = %v, want %s", day, got, *version)
	}
	if len(svc.queue) != queuedBefore {
		t.Fatalf("adoption read queued %d tasks", len(svc.queue)-queuedBefore)
	}
	svc.mu.Lock()
	state := job.days[day]
	var stateName string
	var queued bool
	if state != nil {
		stateName, queued = state.state, state.queued
	}
	svc.mu.Unlock()
	if state == nil {
		t.Fatalf("read did not adopt ready day %s", day)
	}
	if stateName != control.UsageDayStateReady || queued {
		t.Fatalf("adopted day state = %q queued=%v, want ready without a build", stateName, queued)
	}
}

func TestUsageCacheRangeDaysLongSelection(t *testing.T) {
	// A selection longer than the old 32-day scheduler window must list every
	// local day, including a partial final day, and must not include the day
	// only touched by the exclusive upper bound.
	parse := func(value string) int64 {
		t.Helper()
		at, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			t.Fatal(err)
		}
		return at.UnixMilli()
	}
	days := usageCacheWindowDays(parse("2023-01-01T00:00:00Z"), parse("2023-02-03T00:00:00Z"), "UTC")
	if len(days) != 33 || days[0] != "2023-01-01" || days[len(days)-1] != "2023-02-02" {
		t.Fatalf("33-day selection = %d days %v", len(days), days)
	}
	partial := usageCacheWindowDays(parse("2023-01-01T00:00:00Z"), parse("2023-01-15T00:30:00Z"), "UTC")
	if len(partial) != 15 || partial[len(partial)-1] != "2023-01-15" {
		t.Fatalf("partial final day selection = %d days %v", len(partial), partial)
	}
	// Local-date iteration must survive a DST transition without repeating or
	// skipping a date.
	dst := usageCacheWindowDays(parse("2023-03-01T00:00:00-05:00"), parse("2023-04-01T00:00:00-04:00"), "America/New_York")
	if len(dst) != 31 || dst[0] != "2023-03-01" || dst[len(dst)-1] != "2023-03-31" {
		t.Fatalf("DST selection = %d days %v", len(dst), dst)
	}
	// The scheduler refuses to materialize an unbounded day list.
	if got := usageCacheWindowDays(parse("2022-01-01T00:00:00Z"), parse("2024-10-01T00:00:00Z"), "UTC"); got != nil {
		t.Fatalf("over-limit selection returned %d days", len(got))
	}
}

func TestUsageCacheCanonicalRangeBounds(t *testing.T) {
	svc := &usageCacheService{now: func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }}
	for _, tc := range []struct {
		name, from, to string
		wantStatus     int
	}{
		{name: "fifteen day selection", from: "2025-11-01T00:00:00Z", to: "2025-11-16T00:00:00Z"},
		{name: "full history selection", from: "2024-02-24T12:00:00Z", to: "2026-11-20T12:00:00Z"},
		{name: "one millisecond over history", from: "2024-02-24T11:59:59.999Z", to: "2026-11-20T12:00:00Z", wantStatus: 400},
		{name: "before retained history", from: "2024-02-23T23:59:59.999Z", to: "2024-03-01T00:00:00Z", wantStatus: 400},
		{name: "ending at cutoff", from: "2024-02-24T00:00:00Z", to: "2024-02-24T12:00:00Z", wantStatus: 400},
		{name: "reverse selection", from: "2025-11-16T00:00:00Z", to: "2025-11-01T00:00:00Z", wantStatus: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The cache range only needs a usable span, not the hour series'
			// fourteen-day limit; it still cannot exceed the 1000-day facts.
			_, err := svc.canonical(control.UsageCacheQuery{
				Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionRead,
				Range: &control.UsageCacheRange{From: tc.from, To: tc.to},
			})
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("selection rejected: %v", err)
				}
				return
			}
			if err == nil || usageErrorStatus(err) != tc.wantStatus {
				t.Fatalf("selection = %v, want status %d", err, tc.wantStatus)
			}
		})
	}
}

func TestUsageCacheLongSelectionQueuesEveryDay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{
		st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{},
	}
	reqRange := &control.UsageCacheRange{From: "2025-09-27T00:00:00Z", To: "2025-10-30T00:00:00Z"}
	q := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare, Range: reqRange}
	canonical, err := svc.canonical(q)
	if err != nil {
		t.Fatal(err)
	}
	job := svc.newJobLocked("cache", canonical)
	svc.ensureQueuedLocked(job, reqRange, now)
	scheduled := svc.jobDays(job, now)
	if len(scheduled) != 367+33 {
		t.Fatalf("scheduled days = %d, want 400", len(scheduled))
	}
	// Every selected day must be scheduled exactly once and as a required (not
	// prewarm) task, so an over-budget warmup cannot silently skip history the
	// user explicitly prepared.
	window, ok := usageCacheRangeWindow(*reqRange, "UTC", now)
	if !ok {
		t.Fatal("selection window did not resolve")
	}
	selected := window.days
	if len(selected) != 33 {
		t.Fatalf("selected days = %d, want 33", len(selected))
	}
	for _, day := range selected {
		state, ok := job.days[day]
		if !ok || state.state != control.UsageDayStatePending {
			t.Fatalf("selected day %s state = %+v, present %v", day, state, ok)
		}
		found := false
		for _, task := range scheduled {
			if task.day == day {
				found = true
				if task.history {
					t.Fatalf("selected day %s was scheduled as prewarm", day)
				}
			}
		}
		if !found {
			t.Fatalf("selected day %s missing from scheduled days", day)
		}
	}
	if len(svc.queue) != len(scheduled) {
		t.Fatalf("queued tasks = %d, want %d", len(svc.queue), len(scheduled))
	}
}

func TestUsageCacheStatusListsLongSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{
		st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{},
	}
	reqRange := &control.UsageCacheRange{From: "2024-02-25T12:00:00Z", To: "2026-11-20T12:00:00Z"}
	q := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionRead, Range: reqRange}
	canonical, err := svc.canonical(q)
	if err != nil {
		t.Fatal(err)
	}
	job := svc.newJobLocked("cache", canonical)
	window, ok := usageCacheRangeWindow(*reqRange, "UTC", now)
	if !ok {
		t.Fatal("selection window did not resolve")
	}
	job.rangeDays = window.days
	if len(job.rangeDays) != 1000 {
		t.Fatalf("range days = %d, want 1000", len(job.rangeDays))
	}
	// The oldest selected day is well outside the 371-day prewarm listing that
	// the old status omitted.
	live := job.rangeDays[0]
	missing := job.rangeDays[1]
	status, err := svc.statusLocked(ctx, job, canonical, "cache", now, &window, false)
	if err != nil {
		t.Fatal(err)
	}
	// The rolling selection reaches the recent prewarm window, so the union is
	// one contiguous 1000-day envelope rather than 1371 separate dates.
	if len(status.Days) != 1000 {
		t.Fatalf("status days = %d, want 1000", len(status.Days))
	}
	if len(status.Days) > 371+1002 {
		t.Fatalf("status days = %d, exceeds the 1373 contract", len(status.Days))
	}
	for i := 1; i < len(status.Days); i++ {
		if status.Days[i].Date < status.Days[i-1].Date {
			t.Fatalf("status days not ordered at %d: %q after %q", i, status.Days[i].Date, status.Days[i-1].Date)
		}
	}
	// A partial selection boundary is read live and is ready without a row;
	// the next complete day still needs its durable row.
	if got := usageCacheTestDayState(t, status, live); got != control.UsageDayStateReady {
		t.Fatalf("partial boundary day = %q in status", got)
	}
	if got := usageCacheTestDayState(t, status, missing); got != control.UsageDayStatePending {
		t.Fatalf("old selected day = %q in status", got)
	}
	if status.Ranges.Custom == control.UsageCacheStateReady {
		t.Fatalf("custom range reported ready with a missing day: %+v", status.Ranges)
	}
}

func TestUsageCacheStatusDaysUnion(t *testing.T) {
	today := "2026-11-20"
	job := &usageCacheJob{rangeDays: []string{"2025-11-01", "2025-11-15", "2023-01-01", "2025-11-19"}}
	days := usageCacheStatusDays(today, job.rangeDays)
	// 371 prewarm days plus two selected days outside the window; the two that
	// fall inside it are deduplicated rather than counted twice.
	if len(days) != 373 {
		t.Fatalf("status days = %d, want 373", len(days))
	}
	for i := 1; i < len(days); i++ {
		if days[i] <= days[i-1] {
			t.Fatalf("status days not strictly ordered at %d: %q after %q", i, days[i], days[i-1])
		}
	}
	if days[0] != "2023-01-01" {
		t.Fatalf("oldest day = %q, want 2023-01-01", days[0])
	}
	if days[len(days)-1] != today {
		t.Fatalf("newest day = %q, want %q", days[len(days)-1], today)
	}
	// The union stays inside the contract bound even at the widest selection.
	job.rangeDays = append(job.rangeDays, time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC).Format(time.DateOnly))
	wide := usageCacheStatusDays(today, job.rangeDays)
	if len(wide) > 371+1002 {
		t.Fatalf("status days = %d, exceeds the 1373 contract", len(wide))
	}
	if got := usageCacheStatusDays("bad", nil); got != nil {
		t.Fatalf("invalid today = %v, want nil", got)
	}
}

// The cache envelope keeps its shared 256 KiB budget even if every day in
// the largest possible status has a full version digest.
func TestUsageCacheStatusWidestEnvelopeFitsSharedBound(t *testing.T) {
	version, generation, zone := strings.Repeat("a", 64), strings.Repeat("a", 128), strings.Repeat("a", 255)
	status := control.UsageCacheStatus{ServerEpoch: version, CacheKey: version, Generation: &generation, CacheTimezone: &zone, CurrentTimezone: zone}
	last := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i := 1372; i >= 0; i-- {
		status.Days = append(status.Days, control.UsageCacheDay{Date: last.AddDate(0, 0, -i).Format(time.DateOnly), State: control.UsageDayStateReady, DataVersion: &version})
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > control.MaxUsageResponseBytes {
		t.Fatalf("widest cache status = %d bytes, over the shared %d-byte bound", len(raw), control.MaxUsageResponseBytes)
	}
}

func TestUsageCacheReadProjectsExplicitSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	preparedRange := &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-10-04T00:00:00Z"}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare, Range: preparedRange}
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	generation := *status.Generation
	// Drive the recent fourteen days and the explicit selection; the remaining
	// prewarm tasks do not affect the custom readiness.
	for i := 0; i < 14+33; i++ {
		svc.process(usageCacheTakeTask(t, svc))
	}
	req.Action, req.Range = control.UsageCacheActionRead, preparedRange
	status, err = svc.Cache(ctx, req)
	if err != nil || status.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("prepared range state = %q, %v", status.Ranges.Custom, err)
	}
	queued := len(svc.queue)

	// A different explicit window must be projected for this response only. It
	// must not claim the prepared range is ready, replace the job range, change
	// the generation, or enqueue work.
	projectedRange := &control.UsageCacheRange{From: "2025-08-01T00:00:00Z", To: "2025-08-06T00:00:00Z"}
	req.Range = projectedRange
	status, err = svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if status.Generation == nil || *status.Generation != generation {
		t.Fatalf("projected generation = %v, want %s", status.Generation, generation)
	}
	if status.Ranges.Custom != control.UsageCacheStateRunning {
		t.Fatalf("projected custom state = %q, want running", status.Ranges.Custom)
	}
	if got := usageCacheTestDayState(t, status, "2025-08-01"); got != control.UsageDayStatePending {
		t.Fatalf("projected day state = %q, want pending", got)
	}
	for _, day := range status.Days {
		if day.Date == "2025-09-01" {
			t.Fatalf("prepared-only day leaked into projected status: %+v", status.Days)
		}
	}
	if len(svc.queue) != queued {
		t.Fatalf("read enqueued %d tasks", len(svc.queue)-queued)
	}
	var job *usageCacheJob
	for _, candidate := range svc.jobs {
		job = candidate
	}
	if job == nil || job.rangeDays[0] != "2025-09-01" {
		t.Fatalf("projected read replaced job range: %+v", job)
	}

	// Reading the prepared range again still projects its exact readiness.
	req.Range = preparedRange
	status, err = svc.Cache(ctx, req)
	if err != nil || status.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("prepared range after projection = %q, %v", status.Ranges.Custom, err)
	}
}

func usageCacheTakeTask(t *testing.T, svc *usageCacheService) usageCacheTask {
	t.Helper()
	task, ok := svc.takeTask()
	if !ok {
		t.Fatal("usage cache queue is empty")
	}
	return task
}

func TestUsageCacheProjectedReadyDayDoesNotSuppressPrewarm(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"}}
	prepared, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	const day = "2026-01-01" // Queued for default prewarm, not the prepared range.
	payload, err := st.BuildUsageDay(ctx, prepared.CacheKey, "UTC", day, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteUsageDayCache(ctx, prepared.CacheKey, payload); err != nil {
		t.Fatal(err)
	}
	req.Action, req.Generation = control.UsageCacheActionRead, *prepared.Generation
	req.Range = &control.UsageCacheRange{From: "2026-01-01T00:00:00Z", To: "2026-01-02T00:00:00Z"}
	projected, err := svc.Cache(ctx, req)
	if err != nil || projected.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("projected range = %q, %v; want ready from durable row", projected.Ranges.Custom, err)
	}
	// The queued worker must still run if a source revision invalidates the row
	// between the projected read and the prewarm task.
	usageTestStart(t, st, 1, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).UnixMilli())
	for len(svc.queue) > 0 {
		task := usageCacheTakeTask(t, svc)
		if task.day != day {
			continue
		}
		svc.process(task)
		ready, _, err := st.UsageDayState(ctx, task.job.filters, day)
		if err != nil || !ready {
			t.Fatalf("prewarm suppressed by projected read: durable ready=%v, err=%v", ready, err)
		}
		return
	}
	t.Fatal("projected read lost the queued prewarm task")
}

func TestUsageCacheRangeChurnReclaimsQueueCapacity(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	start := now.Truncate(24*time.Hour).AddDate(0, 0, -995)
	for i := 0; i <= 13; i++ {
		from := start.AddDate(0, 0, (i%2)*310)
		to := from.AddDate(0, 0, 310)
		req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
			Range: &control.UsageCacheRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}}
		status, err := svc.Cache(ctx, req)
		if err != nil || status.Ranges.Custom != control.UsageCacheStateRunning {
			t.Fatalf("prepare %d with paused worker: custom = %q, err=%v; want running", i, status.Ranges.Custom, err)
		}
	}
	if got := len(svc.queue); got != 367+310 {
		t.Fatalf("after churn queued %d tasks, want one selection plus default prewarm", got)
	}
}

func TestUsageCacheInFlightDayCannotPublishAfterReselection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var pause atomic.Bool
	svc := &usageCacheService{st: st, ctx: ctx, jobs: map[string]*usageCacheJob{},
		now: func() time.Time {
			if pause.Swap(false) {
				close(entered)
				<-resume
			}
			return now
		}}
	const day = "2025-09-01"
	rangeA := &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare, Range: rangeA}
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	var old usageCacheTask
	for len(svc.queue) > 0 {
		if task := usageCacheTakeTask(t, svc); task.day == day {
			old = task
			break
		}
	}
	if old.job == nil {
		t.Fatal("no original task")
	}
	pause.Store(true)
	go func() {
		defer close(done)
		svc.process(old)
	}()
	var release sync.Once
	defer func() {
		release.Do(func() { close(resume) })
		<-done
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("original task did not start building")
	}
	req.Range = &control.UsageCacheRange{From: "2025-10-01T00:00:00Z", To: "2025-10-02T00:00:00Z"}
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Range = rangeA
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(resume) })
	<-done
	ready, _, err := st.UsageDayState(ctx, old.job.filters, day)
	if err != nil || ready {
		t.Errorf("obsolete in-flight task published a durable row: ready=%v, err=%v", ready, err)
	}
	req.Action = control.UsageCacheActionRead
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStatePending {
		t.Fatalf("old completion changed newly elected day to %q", got)
	}
}

func TestUsageCacheSelectionReplacementClearsStaleWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	firstRange := &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-11-22T00:00:00Z"}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare, Range: firstRange}
	first, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	generation := *first.Generation
	var key string
	var job *usageCacheJob
	for candidateKey, candidate := range svc.jobs {
		key, job = candidateKey, candidate
	}
	if job == nil || *first.Generation != job.generation {
		t.Fatalf("first job = %+v", job)
	}
	if state := job.days["2025-11-20"]; state == nil || state.history {
		t.Fatalf("selected in-window day = %+v, want required", state)
	}

	secondRange := &control.UsageCacheRange{From: "2026-01-01T00:00:00Z", To: "2026-01-03T00:00:00Z"}
	req.Range = secondRange
	second, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Generation == nil || *second.Generation != generation {
		t.Fatalf("replacement generation = %v, want %s", second.Generation, generation)
	}
	if svc.jobs[key] != job || job.ctx.Err() != nil {
		t.Fatalf("replacement restarted or cancelled the job")
	}
	if job.rangeDays[0] != "2026-01-01" || len(job.rangeDays) != 2 {
		t.Fatalf("replaced range = %v", job.rangeDays)
	}
	if state := job.days["2025-09-01"]; state != nil {
		t.Fatalf("obsolete custom day state = %+v, want cleared", state)
	}
	if state := job.days["2025-11-20"]; state == nil || !state.history {
		t.Fatalf("removed prewarm-window day = %+v, want history protection", state)
	}
	if state := job.days["2026-01-01"]; state == nil || state.history {
		t.Fatalf("new selected day = %+v, want required", state)
	}

	// Obsolete pending tasks must be removed before they consume capacity,
	// and the new range must run before the remaining prewarm.
	var selected []usageCacheTask
	for _, task := range svc.queue {
		if task.day == "2025-09-01" {
			t.Fatal("obsolete task still occupies the queue")
		}
		if task.state.history && len(selected) < 2 {
			t.Fatalf("prewarm %s queued ahead of the new selection", task.day)
		}
		if task.day == "2026-01-01" || task.day == "2026-01-02" {
			selected = append(selected, task)
		}
	}
	if len(selected) != 2 {
		t.Fatalf("replacement queued %d tasks, want 2", len(selected))
	}
	for _, task := range selected {
		svc.process(task)
	}
	req.Action = control.UsageCacheActionRead
	status, err := svc.Cache(ctx, req)
	if err != nil || status.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("replacement range state = %q, %v", status.Ranges.Custom, err)
	}
}

func TestUsageCacheRetentionBoundarySummaryUsesRetainedEvidence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	// The rolling cutoff is 2024-02-24T12:00Z; the request before it is removed
	// with the expired bucket, the request after it remains the only evidence.
	before := time.Date(2024, 2, 24, 6, 0, 0, 0, time.UTC).UnixMilli()
	id := usageTestStart(t, st, 1, before)
	usageTestComplete(t, st, id, before, before+500, 500)
	after := time.Date(2024, 2, 24, 13, 0, 0, 0, time.UTC).UnixMilli()
	id = usageTestStart(t, st, 2, after)
	usageTestComplete(t, st, id, after, after+500, 500)
	if _, err := st.RunRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RunUsageUTCRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	svc := newUsageCacheService(ctx, st, "epoch-cache", func() time.Time { return now })
	api, err := usageForControl(st, "epoch-cache", func() time.Time { return now }, svc)
	if err != nil {
		t.Fatal(err)
	}
	// Only the complete day after the boundary is prepared. The boundary day
	// must remain live instead of making the summary require its cache row.
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2024-02-25T00:00:00Z", To: "2024-02-26T00:00:00Z"},
	}
	usageCacheWaitDay(t, svc, req, "2024-02-25", control.UsageDayStateReady)
	query := store.UsageQuery{
		Time: store.UsageTimeSelection{Kind: "custom", Timezone: "UTC",
			From: "2024-02-24T00:00:00Z", To: "2024-02-26T00:00:00Z"},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens",
	}
	summary, err := api.Summary(ctx, query)
	if err != nil {
		t.Fatalf("boundary summary = %v", err)
	}
	if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 1 ||
		summary.Metrics.KnownTokens.Value == nil || *summary.Metrics.KnownTokens.Value != 28 {
		t.Fatalf("boundary summary metrics = %+v", summary.Metrics)
	}
	if summary.Coverage.Completeness != "unknown" {
		t.Fatalf("boundary summary coverage = %+v, want unknown completeness", summary.Coverage)
	}
	cancel()
	svc.Wait()
}

// TestUsageCachePreparedCutoffDayAfterRetention pins the prepare → rolling
// retention → status/summary sequence: a cache prepared while its day was fully
// retained becomes partially retained when the cutoff rolls into it. The day is
// no longer complete enough for the derived cache, so status must serve it live
// (ready with no data version) and the summary must read the retained suffix
// live instead of returning usage_cache_not_ready for an invalid durable day.
func TestUsageCachePreparedCutoffDayAfterRetention(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	// The 06:00 request expires when the cutoff moves to 2024-02-24T12:00Z;
	// the 13:00 request remains as the only retained evidence in that day.
	before := time.Date(2024, 2, 24, 6, 0, 0, 0, time.UTC).UnixMilli()
	id := usageTestStart(t, st, 1, before)
	usageTestComplete(t, st, id, before, before+500, 500)
	after := time.Date(2024, 2, 24, 13, 0, 0, 0, time.UTC).UnixMilli()
	id = usageTestStart(t, st, 2, after)
	usageTestComplete(t, st, id, after, after+500, 500)
	if _, err := st.RunRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	svc := newUsageCacheService(ctx, st, "epoch-cache", clock)
	api, err := usageForControl(st, "epoch-cache", clock, svc)
	if err != nil {
		t.Fatal(err)
	}
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2024-02-24T00:00:00Z", To: "2024-02-25T00:00:00Z"},
	}
	usageCacheWaitDay(t, svc, req, "2024-02-24", control.UsageDayStateReady)
	query := store.UsageQuery{
		Time: store.UsageTimeSelection{Kind: "custom", Timezone: "UTC",
			From: "2024-02-24T00:00:00Z", To: "2024-02-25T00:00:00Z"},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens",
	}
	summary, err := api.Summary(ctx, query)
	if err != nil || summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 2 {
		t.Fatalf("initial prepared summary = %+v, %v", summary.Metrics.LogicalRequests, err)
	}

	clockMu.Lock()
	now = now.Add(24 * time.Hour)
	clockMu.Unlock()
	if _, err := st.RunUsageUTCRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	req.Action = control.UsageCacheActionRead
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageCacheTestDayState(t, status, "2024-02-24"); got != control.UsageDayStateReady {
		t.Fatalf("retained-boundary day = %q, want live ready", got)
	}
	if version := usageCacheTestDayVersion(t, status, "2024-02-24"); version != nil {
		t.Fatalf("retained-boundary day data version = %q, want none", *version)
	}
	summary, err = api.Summary(ctx, query)
	if err != nil {
		t.Fatalf("boundary summary = %v", err)
	}
	if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 1 ||
		summary.Metrics.KnownTokens.Value == nil || *summary.Metrics.KnownTokens.Value != 28 {
		t.Fatalf("boundary summary metrics = %+v", summary.Metrics)
	}
	cancel()
	svc.Wait()
}

func TestUsageCacheLongSelectionRevalidatesOldReadyDay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-10-04T00:00:00Z"}}
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// Drive only the recent and explicit tasks; no full prewarm is needed.
	for i := 0; i < 14+33; i++ {
		svc.process(usageCacheTakeTask(t, svc))
	}
	req.Action, req.Generation = control.UsageCacheActionRead, *status.Generation
	status, err = svc.Cache(ctx, req)
	if err != nil || status.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("prepared range state = %q, %v", status.Ranges.Custom, err)
	}
	day := "2025-09-01"
	usageTestStart(t, st, 1, time.Date(2025, 9, 1, 12, 0, 0, 0, time.UTC).UnixMilli())
	status, err = svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStatePending || status.Ranges.Custom == control.UsageCacheStateReady {
		t.Fatalf("invalidated day = %q, range = %q", got, status.Ranges.Custom)
	}
	if task := usageCacheTakeTask(t, svc); task.day != day {
		t.Fatalf("next task = %s, want revalidation of selected day %s before prewarm", task.day, day)
	}
}
