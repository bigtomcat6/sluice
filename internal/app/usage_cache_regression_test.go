package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func newManualUsageCacheTest(t *testing.T, now time.Time) (*usageCacheService, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	t.Cleanup(func() {
		cancel()
		svc.Wait()
		_ = st.Close()
	})
	return svc, path
}

func TestUsageCacheRetentionReopensReadyQueuedTask(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	const day = "2025-09-01"
	for _, claimed := range []bool{false, true} {
		name := "queued"
		if claimed {
			name = "claimed by worker"
		}
		t.Run(name, func(t *testing.T) {
			svc, _ := newManualUsageCacheTest(t, now)
			started := time.Date(2025, 9, 1, 6, 0, 0, 0, time.UTC).UnixMilli()
			id := usageTestStart(t, svc.st, 1, started)
			usageTestComplete(t, svc.st, id, started, started+500, 500)
			req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
				Range: &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"}}
			q, err := svc.canonical(req)
			if err != nil {
				t.Fatal(err)
			}
			key, err := store.UsageDayCacheKey(q)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := svc.st.BuildUsageDay(svc.ctx, key, "UTC", day, now.UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.st.WriteUsageDayCache(svc.ctx, key, payload); err != nil {
				t.Fatal(err)
			}
			status, err := svc.Cache(svc.ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			oldVersion := usageCacheTestDayVersion(t, status, day)
			if oldVersion == nil {
				t.Fatal("prepare did not observe the durable metadata")
			}
			at := slices.IndexFunc(svc.queue, func(task usageCacheTask) bool { return task.day == day })
			if at < 0 {
				t.Fatal("prepare did not queue the metadata-ready day")
			}
			task := svc.queue[at]
			if claimed {
				// The worker can take the entry before owning its day in process.
				for next := usageCacheTakeTask(t, svc); next != task; next = usageCacheTakeTask(t, svc) {
					svc.process(next)
				}
			}
			before := slices.Clone(svc.queue)
			drainRetention(svc.ctx, svc.st, svc.now, svc)
			if task.state.state != control.UsageDayStatePending || !task.state.queued || !slices.Equal(svc.queue, before) {
				t.Fatalf("retention state=%q queued=%v queue preserved=%v, want pending with original task",
					task.state.state, task.state.queued, slices.Equal(svc.queue, before))
			}
			if !claimed {
				for next := usageCacheTakeTask(t, svc); next != task; next = usageCacheTakeTask(t, svc) {
					svc.process(next)
				}
			}
			svc.process(task)
			ready, version, err := svc.st.UsageDayState(svc.ctx, q, day)
			if err != nil || !ready || version == *oldVersion {
				t.Fatalf("worker did not rebuild with new evidence: ready=%v version=%q err=%v", ready, version, err)
			}
		})
	}
}

func TestUsageCacheFirstSummaryRepairUnblocksDefaultPolls(t *testing.T) {
	svc, _ := newManualUsageCacheTest(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	api, err := usageForControl(svc.st, svc.epoch, svc.now, svc)
	if err != nil {
		t.Fatal(err)
	}
	query := store.UsageQuery{Time: store.UsageTimeSelection{Kind: "custom", Timezone: "UTC",
		From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens"}
	if _, err := api.Summary(svc.ctx, query); !isUsageCacheNotReady(err) {
		t.Fatalf("first summary = %v, want cache 409", err)
	}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionRead}
	status, err := svc.Cache(svc.ctx, req)
	if err != nil || status.State != control.UsageCacheStateRunning || status.Ranges.Today != control.UsageCacheStateReady {
		t.Fatalf("first poll state=%q ranges=%+v err=%v, want running with today ready", status.State, status.Ranges, err)
	}
	// Like the GUI, issue no default prepare while the response says running.
	for task, ok := svc.takeTask(); ok; task, ok = svc.takeTask() {
		if task.state.history {
			t.Fatalf("summary 409 scheduled optional prewarm for %s", task.day)
		}
		svc.process(task)
	}
	status, err = svc.Cache(svc.ctx, req)
	if err != nil || status.State != control.UsageCacheStateReady || status.Ranges.Fourteen != control.UsageCacheStateReady {
		t.Fatalf("poll after scheduled work state=%q ranges=%+v err=%v, want ready without prepare", status.State, status.Ranges, err)
	}
	if _, err := api.Summary(svc.ctx, query); err != nil {
		t.Fatalf("original summary after repair = %v", err)
	}
}

func TestUsageCacheRangeLessPrepareKeepsRepairAboveBudget(t *testing.T) {
	svc, path := newManualUsageCacheTest(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	if _, err := svc.Cache(svc.ctx, req); err != nil {
		t.Fatal(err)
	}
	for len(svc.queue) != 0 && !svc.queue[0].state.history {
		svc.process(usageCacheTakeTask(t, svc))
	}
	// This day is already queued as optional prewarm, but a summary needs it.
	api, err := usageForControl(svc.st, svc.epoch, svc.now, svc)
	if err != nil {
		t.Fatal(err)
	}
	query := store.UsageQuery{Time: store.UsageTimeSelection{Kind: "custom", Timezone: "UTC",
		From: "2026-10-01T00:00:00Z", To: "2026-10-02T00:00:00Z"},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens"}
	if _, err := api.Summary(svc.ctx, query); !isUsageCacheNotReady(err) {
		t.Fatalf("summary = %v, want cache 409", err)
	}
	if _, err := svc.Cache(svc.ctx, req); err != nil {
		t.Fatal(err)
	}
	// Extend the temporary SHM sparsely to exercise real storage accounting
	// without modifying SQLite content or writing a gigabyte of data.
	if err := os.Truncate(path+"-shm", store.UsageStorageBudgetBytes+1); err != nil {
		t.Fatal(err)
	}
	if got := svc.st.UsageStorage().State; got != "over_budget" {
		t.Fatalf("storage state = %q, want over_budget", got)
	}
	for task, ok := svc.takeTask(); ok; task, ok = svc.takeTask() {
		svc.process(task)
		if task.day == "2026-10-01" {
			break
		}
	}
	if _, err := api.Summary(svc.ctx, query); err != nil {
		t.Fatalf("summary after dequeue under budget pressure = %v", err)
	}
}

// TestUsageCacheLiveWindowsReadyWithoutDurableRows pins the readiness contract
// of the relative windows: with no durable rows at all, today and the 7d/14d
// boundary days are live and usable, and 7d becomes ready after exactly the
// three complete days before the 72h detail boundary are built.
func TestUsageCacheLiveWindowsReadyWithoutDurableRows(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if status.Ranges.Today != control.UsageCacheStateReady {
		t.Fatalf("today = %q, want live ready without any cache row", status.Ranges.Today)
	}
	if got := usageCacheTestDayState(t, status, "2026-11-20"); got != control.UsageDayStateReady {
		t.Fatalf("today day state = %q, want ready", got)
	}
	if status.Ranges.SevenDay != control.UsageCacheStateRunning {
		t.Fatalf("7d = %q, want running while its required days are pending", status.Ranges.SevenDay)
	}
	if status.Ranges.Fourteen != control.UsageCacheStateRunning {
		t.Fatalf("14d = %q, want running while its required days are pending", status.Ranges.Fourteen)
	}
	// A selection whose days are all live (here: today only) is ready without
	// scheduling or waiting for any durable row.
	read := req
	read.Action, read.Range = control.UsageCacheActionRead, &control.UsageCacheRange{
		From: "2026-11-20T00:00:00Z", To: "2026-11-20T12:00:00Z",
	}
	status, err = svc.Cache(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if status.Ranges.Custom != control.UsageCacheStateReady {
		t.Fatalf("today-only custom selection = %q, want ready", status.Ranges.Custom)
	}

	// The 72h boundary leaves exactly Nov 14..16 as required 7d days; the days
	// Nov 17..19 are live and must never appear as pending work.
	requiredDays := map[string]bool{"2026-11-14": true, "2026-11-15": true, "2026-11-16": true}
	built := 0
	for len(svc.queue) > 0 && built < len(requiredDays) {
		task := usageCacheTakeTask(t, svc)
		if task.state.history {
			continue
		}
		if !requiredDays[task.day] {
			t.Fatalf("7d built a day it does not require: %s", task.day)
		}
		svc.process(task)
		built++
	}
	if built != len(requiredDays) {
		t.Fatalf("built %d required 7d days, want %d", built, len(requiredDays))
	}
	status, err = svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if status.Ranges.SevenDay != control.UsageCacheStateReady {
		t.Fatalf("7d = %q after the three complete days, want ready", status.Ranges.SevenDay)
	}
	if status.Ranges.Fourteen != control.UsageCacheStateRunning {
		t.Fatalf("14d = %q, want running with its older days still missing", status.Ranges.Fourteen)
	}
	for _, day := range []string{"2026-11-17", "2026-11-18", "2026-11-19", "2026-11-20"} {
		if got := usageCacheTestDayState(t, status, day); got != control.UsageDayStateReady {
			t.Fatalf("live day %s = %q, want ready", day, got)
		}
		if version := usageCacheTestDayVersion(t, status, day); version != nil {
			t.Fatalf("live day %s reported data version %q", day, *version)
		}
	}
}

// TestUsageCacheFiltersShareOneBuild pins that filters never fork the job: a
// second prepare with another filter reuses the same cache key, generation,
// job and queued work instead of building the same days again.
func TestUsageCacheFiltersShareOneBuild(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	first, err := svc.Cache(ctx, control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Generation == nil || len(first.Days) == 0 {
		t.Fatalf("prepare envelope = %+v", first)
	}
	for i := 0; i < 10; i++ {
		svc.process(usageCacheTakeTask(t, svc))
	}
	queued := len(svc.queue)

	filtered := usageCacheTestFilters()
	filtered.Provider = store.UsageSelector{Mode: "key", Key: "provider-a"}
	filtered.Status = "completed"
	second, err := svc.Cache(ctx, control.UsageCacheQuery{
		Filters: filtered, Timezone: "UTC", Action: control.UsageCacheActionPrepare,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.CacheKey != first.CacheKey {
		t.Fatalf("filtered cache key = %s, want the shared %s", second.CacheKey, first.CacheKey)
	}
	if second.Generation == nil || first.Generation == nil || *second.Generation != *first.Generation {
		t.Fatalf("filtered generation = %v, want the shared %v", second.Generation, first.Generation)
	}
	if len(svc.jobs) != 1 {
		t.Fatalf("jobs = %d, want one shared job for the timezone", len(svc.jobs))
	}
	if len(svc.queue) != queued {
		t.Fatalf("second prepare changed queued work from %d to %d", queued, len(svc.queue))
	}
	// The day rows are shared, so the filtered read reports the same readiness
	// without a second build.
	if second.Ranges.Fourteen == control.UsageCacheStateRunning {
		t.Fatalf("filtered view re-ran required days: %+v", second.Ranges)
	}
}

// TestUsageCacheRetentionRequeuesReadyDayImmediately pins that a retention pass
// which changes a ready day's evidence marks it pending and enqueues it in the
// same pass, instead of leaving a stale ready marker until the next 409.
func TestUsageCacheRetentionRequeuesReadyDayImmediately(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	started := now.AddDate(0, 0, -500).UnixMilli()
	id := usageTestStart(t, st, 1, started)
	usageTestComplete(t, st, id, started, started+500, 500)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	dayFrom := time.UnixMilli(started).UTC().Truncate(24 * time.Hour)
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{
			From: dayFrom.Format(time.RFC3339),
			To:   dayFrom.AddDate(0, 0, 1).Format(time.RFC3339),
		},
	}
	status, err := svc.Cache(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for usageCacheTestDayState(t, status, day) != control.UsageDayStateReady {
		if len(svc.queue) == 0 {
			t.Fatalf("day %s never ready and no work left: %+v", day, status.Days)
		}
		svc.process(usageCacheTakeTask(t, svc))
		status, err = svc.Cache(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Retention archives the retained detail, which changes the day's source
	// revisions. The same pass must reopen the day without a status poll.
	drainRetention(ctx, st, func() time.Time { return now }, svc)
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.jobs) != 1 {
		t.Fatalf("jobs = %d, want the prepared job", len(svc.jobs))
	}
	for _, job := range svc.jobs {
		state := job.days[day]
		if state == nil || state.state != control.UsageDayStatePending || !state.queued {
			t.Fatalf("archived day = %+v, want pending and queued", state)
		}
	}
}

// TestUsageCacheRetentionEpochRequeuesRunningBuild pins the in-flight half of
// the retention contract: a worker that captured its evidence epoch before a
// retention commit must not publish ready afterwards. It re-queues the day,
// revalidates the row it wrote, and only then reports ready.
func TestUsageCacheRetentionEpochRequeuesRunningBuild(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	const day = "2025-09-01"
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"},
	}
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	var task usageCacheTask
	for len(svc.queue) > 0 {
		if candidate := usageCacheTakeTask(t, svc); candidate.day == day {
			task = candidate
			break
		}
	}
	if task.job == nil {
		t.Fatal("no task for the selected day")
	}

	// The worker reads the day state and captures the epoch, then blocks just
	// before building so retention can commit while the build is in flight.
	entered, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	svc.now = func() time.Time {
		if calls.Add(1) == 2 {
			close(entered)
			<-resume
		}
		return now
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.process(task)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not reach the build after capturing its epoch")
	}
	svc.revalidateAfterRetention(ctx)
	close(resume)
	<-done

	svc.mu.Lock()
	state := task.job.days[day]
	gotState, queued := state.state, state.queued
	svc.mu.Unlock()
	if gotState != control.UsageDayStatePending || !queued {
		t.Fatalf("post-retention build published state %q (queued=%v), want a re-queued pending day", gotState, queued)
	}
	// The re-queued worker revalidates the written row and publishes ready.
	svc.now = func() time.Time { return now }
	rebuilt := false
	for len(svc.queue) > 0 {
		next := usageCacheTakeTask(t, svc)
		if next.day != day {
			continue
		}
		svc.process(next)
		rebuilt = true
		break
	}
	if !rebuilt {
		t.Fatal("retention epoch did not re-queue the running day")
	}
	svc.mu.Lock()
	gotState = task.job.days[day].state
	svc.mu.Unlock()
	if gotState != control.UsageDayStateReady {
		t.Fatalf("rebuilt day = %q, want ready", gotState)
	}
}

// TestUsageCacheMalformedPayloadRepairsNamedDay pins the summary 409 recovery:
// a metadata-valid row with an unreadable payload names its day, the read path
// pins a targeted repair without scanning history, and the rebuild makes the
// same summary readable again.
func TestUsageCacheMalformedPayloadRepairsNamedDay(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "router.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	started := time.Date(2025, 9, 1, 6, 0, 0, 0, time.UTC).UnixMilli()
	id := usageTestStart(t, st, 1, started)
	usageTestComplete(t, st, id, started, started+500, 500)

	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	const day = "2025-09-01"
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"},
	}
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	var task usageCacheTask
	for len(svc.queue) > 0 {
		if candidate := usageCacheTakeTask(t, svc); candidate.day == day {
			task = candidate
			break
		}
	}
	if task.job == nil {
		t.Fatal("no task for the selected day")
	}
	svc.process(task)
	if ready, _, err := st.UsageDayState(ctx, task.job.filters, day); err != nil || !ready {
		t.Fatalf("prepared day = %v, %v; want ready", ready, err)
	}

	// Leave the row's metadata and revision vector valid but make the payload
	// unreadable, as a partial write or external damage would.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE usage_day_cache SET payload=json_set(payload,'$.entries','invalid')`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	api, err := usageForControl(st, "epoch-cache", func() time.Time { return now }, svc)
	if err != nil {
		t.Fatal(err)
	}
	query := store.UsageQuery{
		Time: store.UsageTimeSelection{Kind: "custom", Timezone: "UTC",
			From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"},
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens",
	}
	if _, err := api.Summary(ctx, query); !isUsageCacheNotReady(err) || usageErrorStatus(err) != 409 {
		t.Fatalf("summary with unreadable payload = %v, want 409 usage_cache_not_ready", err)
	}
	svc.mu.Lock()
	state := task.job.days[day]
	if state == nil {
		svc.mu.Unlock()
		t.Fatalf("409 did not name the prepared job's day; jobs=%d", len(svc.jobs))
	}
	repairing, queued := state.repair, state.queued
	svc.mu.Unlock()
	if !repairing || !queued {
		t.Fatalf("409 did not pin a targeted repair: repair=%v queued=%v", repairing, queued)
	}

	repaired := false
	for len(svc.queue) > 0 {
		next := usageCacheTakeTask(t, svc)
		if next.day != day {
			continue
		}
		svc.process(next)
		repaired = true
		break
	}
	if !repaired {
		t.Fatal("409 did not enqueue the named day")
	}
	summary, err := api.Summary(ctx, query)
	if err != nil {
		t.Fatalf("summary after targeted repair = %v", err)
	}
	if summary.Metrics.LogicalRequests.Value == nil || *summary.Metrics.LogicalRequests.Value != 1 ||
		summary.Metrics.KnownTokens.Value == nil || *summary.Metrics.KnownTokens.Value != 28 {
		t.Fatalf("repaired summary metrics = %+v", summary.Metrics)
	}
}

// TestUsageCacheRangeLessReadinessIgnoresRetainedSelection pins that the shared
// timezone job is scheduling state only: a previous custom selection, even a
// failed one, must not change what another filter's range-less 7d window
// reports.
func TestUsageCacheRangeLessReadinessIgnoresRetainedSelection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: func() time.Time { return now }, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	// Two explicit selections churn the job's retained range; neither custom
	// day is built. The range-less read below must not inherit either.
	for _, r := range []control.UsageCacheRange{
		{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"},
		{From: "2025-10-01T00:00:00Z", To: "2025-10-02T00:00:00Z"},
	} {
		if _, err := svc.Cache(ctx, control.UsageCacheQuery{
			Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
			Range: &r,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var job *usageCacheJob
	for _, candidate := range svc.jobs {
		job = candidate
	}
	if job == nil {
		t.Fatal("no job after the selections")
	}
	svc.mu.Lock()
	if state := job.days["2025-10-01"]; state != nil {
		// A failure retained for the old selection must stay invisible to the
		// default windows.
		state.state = control.UsageDayStateFailed
	}
	svc.mu.Unlock()

	// Build only the days the default 7d window serves from the cache.
	required := map[string]bool{"2026-11-14": true, "2026-11-15": true, "2026-11-16": true}
	built := 0
	for len(svc.queue) > 0 && built < len(required) {
		next := usageCacheTakeTask(t, svc)
		if !required[next.day] {
			continue
		}
		svc.process(next)
		built++
	}
	if built != len(required) {
		t.Fatalf("built %d default days, want %d", built, len(required))
	}

	filtered := usageCacheTestFilters()
	filtered.Provider = store.UsageSelector{Mode: "key", Key: "provider-a"}
	status, err := svc.Cache(ctx, control.UsageCacheQuery{
		Filters: filtered, Timezone: "UTC", Action: control.UsageCacheActionPrepare,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status.Ranges.SevenDay != control.UsageCacheStateReady {
		t.Fatalf("range-less 7d = %q, want ready; ranges=%+v", status.Ranges.SevenDay, status.Ranges)
	}
	if status.Ranges.Custom == control.UsageCacheStateFailed || status.State == control.UsageCacheStateFailed {
		t.Fatalf("retained failed selection infected the range-less view: %+v state=%q", status.Ranges, status.State)
	}
}

// TestUsageCacheDequeueAfterHistoryCutoffMarksLiveWithoutBuild pins the dequeue
// recheck: a day that was cacheable when queued but crossed the rolling 1000-day
// boundary before its turn is marked ready live, without writing a stale row.
func TestUsageCacheDequeueAfterHistoryCutoffMarksLiveWithoutBuild(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	svc := &usageCacheService{st: st, epoch: "epoch-cache", now: clock, ctx: ctx,
		jobs: map[string]*usageCacheJob{}}
	const day = "2024-02-25"
	req := control.UsageCacheQuery{
		Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare,
		Range: &control.UsageCacheRange{From: "2024-02-25T00:00:00Z", To: "2024-02-26T00:00:00Z"},
	}
	if _, err := svc.Cache(ctx, req); err != nil {
		t.Fatal(err)
	}
	var task usageCacheTask
	for len(svc.queue) > 0 {
		if candidate := usageCacheTakeTask(t, svc); candidate.day == day {
			task = candidate
			break
		}
	}
	if task.job == nil {
		t.Fatal("no task for the cutoff day")
	}
	// One day of clock movement pushes the queued day outside the retained
	// fact window before its worker starts.
	clockMu.Lock()
	now = now.AddDate(0, 0, 1)
	clockMu.Unlock()
	svc.process(task)
	svc.mu.Lock()
	gotState := task.job.days[day].state
	svc.mu.Unlock()
	if gotState != control.UsageDayStateReady {
		t.Fatalf("dequeued cutoff day = %q, want live ready", gotState)
	}
	if ready, _, err := st.UsageDayState(ctx, task.job.filters, day); err != nil || ready {
		t.Fatalf("dequeued cutoff day built a stale row: ready=%v err=%v", ready, err)
	}
}
