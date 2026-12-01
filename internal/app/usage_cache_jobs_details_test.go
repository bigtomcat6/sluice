package app

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func TestUsageCacheResponseProgressUsesReportedWindows(t *testing.T) {
	svc, _ := newManualUsageCacheTest(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	custom := &control.UsageCacheRange{From: "2025-09-01T00:00:00Z", To: "2025-09-02T00:00:00Z"}
	req := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare, Range: custom}
	if _, err := svc.Cache(svc.ctx, req); err != nil {
		t.Fatal(err)
	}
	// There are ten distinct required default days; 7d overlaps 14d, and
	// the 72h detail days and optional prewarm do not count.
	for i := 0; i < 10; i++ {
		svc.process(usageCacheTakeTask(t, svc))
	}
	req.Action, req.IncludeDetails = control.UsageCacheActionRead, true
	req.Filters.Provider = store.UsageSelector{Mode: "key", Key: "different-filter"}
	assertComplete := func(t *testing.T, window *control.UsageCacheRange, want int64) {
		t.Helper()
		read := req
		read.Range = window
		status, err := svc.Cache(svc.ctx, read)
		if err != nil || status.State != control.UsageCacheStateReady || status.Progress == nil ||
			status.Progress.CompletedUnits != want || status.Progress.TotalUnits != want {
			t.Fatalf("state=%q progress=%+v err=%v, want ready with %d/%d", status.State, status.Progress, err, want, want)
		}
	}
	t.Run("default while retained custom is pending", func(t *testing.T) {
		assertComplete(t, nil, 10)
	})
	t.Run("same date with partial bounds", func(t *testing.T) {
		assertComplete(t, &control.UsageCacheRange{From: "2025-09-01T01:00:00Z", To: "2025-09-01T02:00:00Z"}, 10)
	})
	svc.process(usageCacheTakeTask(t, svc))
	t.Run("explicit completed custom", func(t *testing.T) {
		assertComplete(t, custom, 11)
	})
}

func TestUsageCacheProgressWeightsUnitsAndWithholdsUnmeasured(t *testing.T) {
	days := []string{"2026-11-20", "2026-11-19", "2026-11-18", "2026-11-17"}
	states := map[string]string{
		"2026-11-20": control.UsageDayStateReady,
		"2026-11-19": control.UsageDayStateReady,
		"2026-11-18": control.UsageDayStateRunning,
		"2026-11-17": control.UsageDayStatePending,
	}
	// Weighted progress counts scanned units, not days: two of four days are
	// ready, but they are 100 of 500 units.
	weighted := usageCacheProgress(days, states, map[string]int64{
		"2026-11-20": 90,
		"2026-11-19": 10,
		"2026-11-18": 300,
		"2026-11-17": 100,
	})
	if weighted == nil || weighted.CompletedUnits != 100 || weighted.TotalUnits != 500 {
		t.Fatalf("weighted progress = %+v", weighted)
	}
	// An unavailable, empty, partial or invalid measurement is indeterminate.
	// The completed/total day count must not be substituted for a measured
	// percentage.
	for name, volumes := range map[string]map[string]int64{
		"missing":  nil,
		"partial":  {"2026-11-20": 9},
		"zero":     {"2026-11-20": 0, "2026-11-19": 0, "2026-11-18": 0, "2026-11-17": 0},
		"negative": {"2026-11-20": 90, "2026-11-19": 10, "2026-11-18": -1, "2026-11-17": 100},
	} {
		if progress := usageCacheProgress(days, states, volumes); progress != nil {
			t.Fatalf("%s measurement progress = %+v", name, progress)
		}
	}
	// A fully ready foreground window is complete: its own day count may report
	// 100% because no in-progress percentage is shown then.
	allReady := make(map[string]string, len(days))
	for _, day := range days {
		allReady[day] = control.UsageDayStateReady
	}
	if progress := usageCacheProgress(days, allReady, nil); progress == nil ||
		progress.CompletedUnits != 4 || progress.TotalUnits != 4 {
		t.Fatalf("ready day progress = %+v", progress)
	}
	if got := usageCacheProgress(nil, states, nil); got != nil {
		t.Fatalf("empty day set progress = %+v", got)
	}
}

func TestUsageCacheMeasureReusesGenerationAndDateSet(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var calls int
	var gotDays []string
	block := make(chan struct{})
	started := make(chan struct{}, 4)
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(_ context.Context, _ string, days []string, _ int64) (map[string]int64, error) {
		mu.Lock()
		calls++
		gotDays = append([]string(nil), days...)
		mu.Unlock()
		started <- struct{}{}
		<-block
		units := make(map[string]int64, len(days))
		for i, day := range days {
			units[day] = int64(i + 1)
		}
		return units, nil
	}
	jobCtx, jobCancel := context.WithCancel(ctx)
	defer jobCancel()
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: jobCtx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job

	dayA := []string{"2026-11-20", "2026-11-19"}
	const revisionA = "revision-a"
	svc.mu.Lock()
	volume, settled := svc.measureVolumeLocked(job, dayA, revisionA, now)
	svc.mu.Unlock()
	if volume != nil || settled {
		t.Fatalf("first measurement = %+v settled=%v, want in flight", volume, settled)
	}
	<-started
	svc.mu.Lock()
	volume, settled = svc.measureVolumeLocked(job, dayA, revisionA, now)
	svc.mu.Unlock()
	if volume != nil || settled {
		t.Fatalf("poll during measurement = %+v settled=%v, want in flight", volume, settled)
	}
	close(block)
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		volume, settled = svc.measureVolumeLocked(job, dayA, revisionA, now)
		svc.mu.Unlock()
		if volume != nil && settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("measurement did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	if calls != 1 || len(gotDays) != 2 || gotDays[0] != dayA[0] || gotDays[1] != dayA[1] {
		t.Fatalf("measurement calls = %d days = %v", calls, gotDays)
	}
	mu.Unlock()
	// The same generation, date set and revision reuses the measured units.
	svc.mu.Lock()
	reused, settled := svc.measureVolumeLocked(job, dayA, revisionA, now)
	svc.mu.Unlock()
	if !settled || reused == nil || reused.units["2026-11-19"] != 2 {
		t.Fatalf("reused measurement = %+v settled=%v", reused, settled)
	}
	mu.Lock()
	if calls != 1 {
		t.Fatalf("same key measured %d times", calls)
	}
	mu.Unlock()

	// A changed date set is a different denominator: the old units must not be
	// shown while the new measurement is pending.
	dayB := append(append([]string(nil), dayA...), "2026-11-18")
	block = make(chan struct{})
	svc.mu.Lock()
	volume, settled = svc.measureVolumeLocked(job, dayB, revisionA, now)
	svc.mu.Unlock()
	if volume != nil || settled {
		t.Fatalf("changed date set = %+v settled=%v, want fresh measurement", volume, settled)
	}
	<-started
	close(block)
	deadline = time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		volume, settled = svc.measureVolumeLocked(job, dayB, revisionA, now)
		svc.mu.Unlock()
		if volume != nil && settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("changed date set measurement did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	if calls != 2 {
		t.Fatalf("changed date set calls = %d, want 2", calls)
	}
	mu.Unlock()
}

func TestUsageCacheWaitStopsDetailMeasurements(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(context.Context, string, []string, int64) (map[string]int64, error) {
		calls.Add(1)
		return nil, nil
	}
	svc.Wait()
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC", days: map[string]*usageCacheDayState{}}
	svc.mu.Lock()
	volume, settled := svc.measureVolumeLocked(job, []string{"2026-11-20"}, "", now)
	svc.mu.Unlock()
	if volume != nil || !settled || calls.Load() != 0 {
		t.Fatalf("measurement after Wait = %+v settled=%v calls=%d", volume, settled, calls.Load())
	}
}

func TestUsageCacheMeasureDropsStaleSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var calls int
	gate := make(chan struct{})
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(_ context.Context, _ string, days []string, _ int64) (map[string]int64, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		<-gate
		return map[string]int64{days[0]: 7}, nil
	}
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job
	dayA := []string{"2026-11-20"}
	svc.mu.Lock()
	if volume, settled := svc.measureVolumeLocked(job, dayA, "revision-a", now); volume != nil || settled {
		svc.mu.Unlock()
		t.Fatalf("first measurement = %+v settled=%v", volume, settled)
	}
	svc.mu.Unlock()
	// A replacement selection cancels the obsolete measurement and measures
	// immediately instead of inheriting its pending read or failure delay.
	dayB := []string{"2026-11-19"}
	svc.mu.Lock()
	if volume, settled := svc.measureVolumeLocked(job, dayB, "revision-b", now); volume != nil || settled {
		svc.mu.Unlock()
		t.Fatalf("replacement measurement = %+v settled=%v", volume, settled)
	}
	svc.mu.Unlock()
	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		volume, settled := svc.measureVolumeLocked(job, dayB, "revision-b", now)
		svc.mu.Unlock()
		if volume != nil && settled {
			if _, stale := volume.units["2026-11-20"]; stale {
				t.Fatalf("obsolete selection published: %+v", volume)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replacement measurement did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	svc.mu.Lock()
	backoff := job.volumeNotBeforeKey
	svc.mu.Unlock()
	if backoff != "" {
		t.Fatalf("stale measurement recorded backoff for %q", backoff)
	}
	mu.Lock()
	if calls != 2 {
		t.Fatalf("measurement calls = %d, want one per selection", calls)
	}
	mu.Unlock()
	svc.detailWG.Wait()
}

func TestUsageCacheMeasureCannotBeOverwrittenByEarlierAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	gates := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	started := make(chan int, 3)
	var calls atomic.Int32
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(_ context.Context, _ string, days []string, _ int64) (map[string]int64, error) {
		call := int(calls.Add(1)) - 1
		started <- call
		<-gates[call]
		switch call {
		case 0:
			return map[string]int64{days[0]: 100}, nil
		case 2:
			return map[string]int64{days[0]: 300}, nil
		default:
			return map[string]int64{days[0]: 200}, nil
		}
	}
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job
	dayA, dayB := []string{"2026-11-20"}, []string{"2026-11-19"}
	const revisionA, revisionB = "revision-a", "revision-b"
	start := func(days []string, revision string) {
		t.Helper()
		svc.mu.Lock()
		if volume, settled := svc.measureVolumeLocked(job, days, revision, now); volume != nil || settled {
			svc.mu.Unlock()
			t.Fatalf("measurement = %+v settled=%v, want in flight", volume, settled)
		}
		svc.mu.Unlock()
	}
	// A→B→A returns to the same date set and revision. The second A read owns
	// the key, so the first A completion must not publish over it.
	start(dayA, revisionA)
	if call := <-started; call != 0 {
		t.Fatalf("first call = %d", call)
	}
	start(dayB, revisionB)
	if call := <-started; call != 1 {
		t.Fatalf("second call = %d", call)
	}
	start(dayA, revisionA)
	if call := <-started; call != 2 {
		t.Fatalf("third call = %d", call)
	}
	close(gates[2])
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		volume := job.volume
		settled := volume != nil && volume.units[dayA[0]] == 300
		svc.mu.Unlock()
		if settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second A measurement did not publish")
		}
		time.Sleep(time.Millisecond)
	}
	// Release the obsolete first A after the second A has published. Without the
	// attempt token it would overwrite the newer measurement.
	close(gates[0])
	close(gates[1])
	svc.detailWG.Wait()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if job.volume == nil || job.volume.units[dayA[0]] != 300 {
		t.Fatalf("obsolete first A overwrote the second: %+v", job.volume)
	}
	if job.volumeNotBeforeKey != "" {
		t.Fatalf("obsolete first B recorded backoff for %q", job.volumeNotBeforeKey)
	}
}

func TestUsageCacheProgressInvalidatesRetainedWeightOnRevision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	days := []string{"2026-11-20", "2026-11-19"}
	var calls atomic.Int32
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(_ context.Context, _ string, measured []string, _ int64) (map[string]int64, error) {
		if calls.Add(1) == 1 {
			return map[string]int64{measured[0]: 0, measured[1]: 10}, nil
		}
		// Today received ten rows after the first measurement.
		return map[string]int64{measured[0]: 5, measured[1]: 10}, nil
	}
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job
	todayPending := map[string]string{
		days[0]: control.UsageDayStateReady,
		days[1]: control.UsageDayStatePending,
	}
	// The first measurement sees no rows for today and ten for the pending day.
	if progress := waitUsageCacheProgress(t, svc, job, days, todayPending,
		map[string]string{days[0]: "v1"}, now); progress == nil ||
		progress.CompletedUnits != 0 || progress.TotalUnits != 10 {
		t.Fatalf("initial progress = %+v", progress)
	}
	// Once both days are ready the foreground window is complete: the retained
	// measurement is not re-read and the real day count reports 100%.
	allReady := map[string]string{
		days[0]: control.UsageDayStateReady,
		days[1]: control.UsageDayStateReady,
	}
	complete := svc.usageCacheProgressLocked(job, days, allReady,
		map[string]string{days[0]: "v1", days[1]: "v2"}, now)
	if complete == nil || complete.CompletedUnits != 2 || complete.TotalUnits != 2 {
		t.Fatalf("complete progress = %+v", complete)
	}
	if calls.Load() != 1 {
		t.Fatalf("complete foreground measured %d times", calls.Load())
	}
	// Today then receives data and its cache reopens pending while yesterday
	// stays ready. The retained measurement says 100%, but its zero today weight
	// is now known stale: the ring must go indeterminate instead.
	reopened := map[string]string{
		days[0]: control.UsageDayStatePending,
		days[1]: control.UsageDayStateReady,
	}
	sameVersions := map[string]string{days[1]: "v2"}
	if progress := svc.usageCacheProgressLocked(job, days, reopened, sameVersions, now); progress != nil {
		t.Fatalf("stale retained weight displayed: %+v", progress)
	}
	// The replacement measurement counts today's new rows and never shows 100%.
	if progress := waitUsageCacheProgress(t, svc, job, days, reopened, sameVersions, now); progress == nil ||
		progress.CompletedUnits != 10 || progress.TotalUnits != 15 {
		t.Fatalf("re-measured progress = %+v", progress)
	}
	// The settled measurement is reused only for the same observable revisions.
	if progress := waitUsageCacheProgress(t, svc, job, days, reopened, sameVersions, now); progress == nil ||
		progress.CompletedUnits != 10 || progress.TotalUnits != 15 {
		t.Fatalf("reused progress = %+v", progress)
	}
	if calls.Load() != 2 {
		t.Fatalf("volume calls = %d, want one per observable revision", calls.Load())
	}
}

func TestUsageCacheProgressRemeasuresAfterForegroundReopens(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	days := []string{"2026-11-20", "2026-11-19"}
	svc := &usageCacheService{jobs: map[string]*usageCacheJob{}}
	var calls atomic.Int32
	svc.usageVolume = func(_ context.Context, _ string, measured []string, _ int64) (map[string]int64, error) {
		pendingUnits := int64(1)
		if calls.Add(1) > 1 {
			pendingUnits = 5
		}
		return map[string]int64{measured[0]: pendingUnits, measured[1]: 10}, nil
	}
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job
	states := map[string]string{days[0]: control.UsageDayStatePending, days[1]: control.UsageDayStateReady}
	versions := map[string]string{days[1]: "v1"}
	if progress := waitUsageCacheProgress(t, svc, job, days, states, versions, now); progress.CompletedUnits != 10 || progress.TotalUnits != 11 {
		t.Fatalf("initial progress = %+v", progress)
	}
	svc.mu.Lock()
	states[days[0]] = control.UsageDayStateReady
	versions[days[0]] = "v2"
	complete := svc.usageCacheProgressLocked(job, days, states, versions, now)
	// The same day reopens, restoring the original pending fingerprint.
	states[days[0]] = control.UsageDayStatePending
	delete(versions, days[0])
	reopened := svc.usageCacheProgressLocked(job, days, states, versions, now)
	svc.mu.Unlock()
	if complete == nil || complete.CompletedUnits != 2 || complete.TotalUnits != 2 {
		t.Fatalf("complete progress = %+v", complete)
	}
	if reopened != nil {
		t.Fatalf("reopened day reused stale progress: %+v", reopened)
	}
	if progress := waitUsageCacheProgress(t, svc, job, days, states, versions, now); progress.CompletedUnits != 10 || progress.TotalUnits != 15 {
		t.Fatalf("re-measured progress = %+v", progress)
	}
}

func TestUsageCacheProgressWithholdsCompleteWeightWhileDayPending(t *testing.T) {
	days := []string{"2026-11-20", "2026-11-19", "2026-11-18"}
	states := map[string]string{
		days[0]: control.UsageDayStateReady,
		days[1]: control.UsageDayStateReady,
		days[2]: control.UsageDayStatePending,
	}
	// Today and the last day both currently scan zero units. That makes the
	// ready units equal the measured total, but the pending day can still
	// receive rows, so 100% must be reported as indeterminate.
	if progress := usageCacheProgress(days, states, map[string]int64{
		days[0]: 0, days[1]: 10, days[2]: 0,
	}); progress != nil {
		t.Fatalf("stale complete weight displayed: %+v", progress)
	}
	// A partial percentage derived from the same measured rows is not stale and
	// remains visible.
	if progress := usageCacheProgress(days, states, map[string]int64{
		days[0]: 0, days[1]: 10, days[2]: 5,
	}); progress == nil || progress.CompletedUnits != 10 || progress.TotalUnits != 15 {
		t.Fatalf("partial weighted progress = %+v", progress)
	}
	// Once every active day is ready, the complete day count is authoritative.
	for _, day := range days {
		states[day] = control.UsageDayStateReady
	}
	if progress := usageCacheProgress(days, states, nil); progress == nil ||
		progress.CompletedUnits != 3 || progress.TotalUnits != 3 {
		t.Fatalf("ready day progress = %+v", progress)
	}
}

func TestUsageCacheProgressSkipsMeasurementWhenForegroundReady(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	svc := &usageCacheService{ctx: ctx, now: func() time.Time { return now }, jobs: map[string]*usageCacheJob{}}
	svc.usageVolume = func(context.Context, string, []string, int64) (map[string]int64, error) {
		calls.Add(1)
		return nil, nil
	}
	days := []string{"2026-11-20", "2026-11-19", "2026-11-18"}
	states := map[string]string{}
	for _, day := range days {
		states[day] = control.UsageDayStateReady
	}
	job := &usageCacheJob{cacheKey: "f", generation: "g", ctx: ctx, timezone: "UTC"}
	svc.jobs[job.cacheKey] = job
	progress := svc.usageCacheProgressLocked(job, days, states, nil, now)
	if progress == nil || progress.CompletedUnits != 3 || progress.TotalUnits != 3 {
		t.Fatalf("ready progress = %+v", progress)
	}
	if calls.Load() != 0 {
		t.Fatalf("ready foreground scheduled %d volume reads", calls.Load())
	}
	job.volumeRunning = true // prove the skip is not merely an accidental no-read
	if progress := svc.usageCacheProgressLocked(job, days, states, nil, now); progress == nil ||
		progress.CompletedUnits != 3 || progress.TotalUnits != 3 {
		t.Fatalf("ready progress with prior volume = %+v", progress)
	}
}

// waitUsageCacheProgress waits for the optional progress block to become
// available, exercising the same locked path status uses.
func waitUsageCacheProgress(t *testing.T, svc *usageCacheService, job *usageCacheJob, days []string, states, versions map[string]string, now time.Time) *control.UsageCacheProgress {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		progress := svc.usageCacheProgressLocked(job, days, states, versions, now)
		svc.mu.Unlock()
		if progress != nil {
			return progress
		}
		if time.Now().After(deadline) {
			t.Fatal("progress did not settle")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestUsageCacheDetailsOptInAndStorageReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	svc := &usageCacheService{st: st, epoch: "epoch-cache", ctx: ctx, jobs: map[string]*usageCacheJob{},
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}}
	var breakdownCalls atomic.Int32
	svc.usageBreakdown = func(_ context.Context, _ int64) (int64, int64, int64, bool) {
		breakdownCalls.Add(1)
		return 100, 50, 0, true
	}
	query := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionRead}
	plain, err := svc.Cache(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Progress != nil || plain.Storage.RecentBytes != nil || plain.Storage.CompressedBytes != nil || plain.Storage.UnknownBytes != nil {
		t.Fatalf("non opt-in status carried details: %+v %+v", plain.Progress, plain.Storage)
	}
	if breakdownCalls.Load() != 0 {
		t.Fatalf("non opt-in storage breakdown ran %d times", breakdownCalls.Load())
	}
	details := query
	details.IncludeDetails = true
	status := usageCacheWaitStorageDetail(t, svc, details)
	if status.Storage.RecentBytes == nil || status.Storage.CompressedBytes == nil || status.Storage.UnknownBytes == nil {
		t.Fatalf("missing storage detail: %+v", status.Storage)
	}
	if *status.Storage.RecentBytes != 100 || *status.Storage.CompressedBytes != 50 {
		t.Fatalf("storage split = %+v", status.Storage)
	}
	// UsedBytes remains authoritative while the split is cached: the unknown
	// remainder reconciles exactly on every response.
	if got := *status.Storage.RecentBytes + *status.Storage.CompressedBytes + *status.Storage.UnknownBytes; got != *status.Storage.UsedBytes {
		t.Fatalf("storage detail total = %d, used = %d", got, *status.Storage.UsedBytes)
	}
	if breakdownCalls.Load() != 1 {
		t.Fatalf("storage breakdown calls = %d, want 1", breakdownCalls.Load())
	}
	clockMu.Lock()
	now = now.Add(10 * time.Second)
	clockMu.Unlock()
	status, err = svc.Cache(ctx, details)
	if err != nil {
		t.Fatal(err)
	}
	if status.Storage.RecentBytes == nil {
		t.Fatalf("cached storage detail missing: %+v", status.Storage)
	}
	if breakdownCalls.Load() != 1 {
		t.Fatalf("storage breakdown repeated within TTL: %d", breakdownCalls.Load())
	}
	clockMu.Lock()
	now = now.Add(usageCacheStorageDetailTTL)
	clockMu.Unlock()
	// The expired split is still served while the refresh runs in background.
	status, err = svc.Cache(ctx, details)
	if err != nil {
		t.Fatal(err)
	}
	if status.Storage.RecentBytes == nil {
		t.Fatalf("fallback storage detail missing: %+v", status.Storage)
	}
	deadline := time.Now().Add(5 * time.Second)
	for breakdownCalls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("storage breakdown did not refresh")
		}
		time.Sleep(time.Millisecond)
	}
	svc.detailWG.Wait()

	// An unavailable split is cached too and never fails the cache response.
	now = now.Add(time.Second)
	svc2 := &usageCacheService{st: st, epoch: "epoch-cache", ctx: ctx, jobs: map[string]*usageCacheJob{},
		now: func() time.Time { return now }}
	var unavailableCalls atomic.Int32
	svc2.usageBreakdown = func(context.Context, int64) (int64, int64, int64, bool) {
		unavailableCalls.Add(1)
		return 0, 0, 0, false
	}
	status, err = svc2.Cache(ctx, details)
	if err != nil {
		t.Fatal(err)
	}
	if status.Storage.RecentBytes != nil || status.Storage.CompressedBytes != nil || status.Storage.UnknownBytes != nil {
		t.Fatalf("unavailable breakdown leaked fields: %+v", status.Storage)
	}
	deadline = time.Now().Add(5 * time.Second)
	for unavailableCalls.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("unavailable breakdown did not run")
		}
		time.Sleep(time.Millisecond)
	}
	svc2.detailWG.Wait()
	if _, err := svc2.Cache(ctx, details); err != nil {
		t.Fatal(err)
	}
	if unavailableCalls.Load() != 1 {
		t.Fatalf("unavailable breakdown calls = %d, want cached single read", unavailableCalls.Load())
	}
}

// usageCacheWaitStorageDetail polls the opt-in status the same way the GUI
// does; attribution refreshes off the response path.
func usageCacheWaitStorageDetail(t *testing.T, svc *usageCacheService, q control.UsageCacheQuery) control.UsageCacheStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := svc.Cache(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if status.Storage.RecentBytes != nil && status.Storage.CompressedBytes != nil && status.Storage.UnknownBytes != nil {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("storage detail never appeared: %+v", status.Storage)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestUsageCacheDetailsProgressOptIn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var volumeMu sync.Mutex
	var volumeCalls int
	var volumeDays []string
	svc := &usageCacheService{st: st, epoch: "epoch-cache", ctx: ctx, jobs: map[string]*usageCacheJob{},
		now: func() time.Time { return now }}
	// The storage split is exercised separately; keep this test focused on the
	// volume measurement.
	svc.usageBreakdown = func(context.Context, int64) (int64, int64, int64, bool) { return 0, 0, 0, false }
	svc.usageVolume = func(_ context.Context, _ string, days []string, _ int64) (map[string]int64, error) {
		volumeMu.Lock()
		defer volumeMu.Unlock()
		volumeCalls++
		volumeDays = append([]string(nil), days...)
		units := make(map[string]int64, len(days))
		for i, day := range days {
			units[day] = int64((i + 1) * 10)
		}
		return units, nil
	}
	query := control.UsageCacheQuery{Filters: usageCacheTestFilters(), Timezone: "UTC", Action: control.UsageCacheActionPrepare}
	if _, err := svc.Cache(ctx, query); err != nil {
		t.Fatal(err)
	}
	canonical, err := svc.canonical(query)
	if err != nil {
		t.Fatal(err)
	}
	cacheKey, err := store.UsageDayCacheKey(canonical)
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	job := svc.jobs[cacheKey]
	svc.mu.Unlock()
	if job == nil {
		t.Fatal("prepare did not create a job")
	}
	volumeMu.Lock()
	if volumeCalls != 0 || len(volumeDays) != 0 {
		volumeMu.Unlock()
		t.Fatalf("non opt-in prepare measured volume: calls=%d days=%v", volumeCalls, volumeDays)
	}
	volumeMu.Unlock()

	details := query
	details.Action = control.UsageCacheActionRead
	details.IncludeDetails = true
	deadline := time.Now().Add(5 * time.Second)
	var status control.UsageCacheStatus
	for {
		status, err = svc.Cache(ctx, details)
		if err != nil {
			t.Fatal(err)
		}
		if status.Progress != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("opt-in progress never appeared")
		}
		time.Sleep(time.Millisecond)
	}
	if status.Progress.TotalUnits <= 0 || status.Progress.CompletedUnits < 0 || status.Progress.CompletedUnits > status.Progress.TotalUnits {
		t.Fatalf("progress = %+v", status.Progress)
	}
	volumeMu.Lock()
	if volumeCalls != 1 {
		volumeMu.Unlock()
		t.Fatalf("volume calls = %d, want one", volumeCalls)
	}
	if len(volumeDays) != 10 {
		volumeMu.Unlock()
		t.Fatalf("measured days = %d %v, want the ten complete foreground days only", len(volumeDays), volumeDays)
	}
	firstVolumeDays := append([]string(nil), volumeDays...)
	volumeMu.Unlock()
	// Repeated polls of the same generation/date set reuse the measurement.
	for i := 0; i < 3; i++ {
		if _, err := svc.Cache(ctx, details); err != nil {
			t.Fatal(err)
		}
	}
	volumeMu.Lock()
	if volumeCalls != 1 {
		volumeMu.Unlock()
		t.Fatalf("volume re-measured per poll: %d", volumeCalls)
	}
	volumeMu.Unlock()
	if len(firstVolumeDays) != 10 || firstVolumeDays[0] != now.AddDate(0, 0, -4).Format(time.DateOnly) {
		t.Fatalf("measured days = %v", firstVolumeDays)
	}
	svc.detailWG.Wait()
}
