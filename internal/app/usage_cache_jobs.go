package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

const (
	usageCacheQueueSize = 4096
	// Progress details are opt-in. The volume read is bounded and runs off the
	// request path; a failed read is retried after this delay instead of once
	// per poll.
	usageCacheVolumeTimeout = 2 * time.Second
	usageCacheVolumeRetry   = 30 * time.Second
	// The storage attribution is a read-only aggregate. Cache it briefly so
	// polling the status does not repeat the read, including when it is
	// unavailable. UsedBytes changes dynamically and is reconciled per response.
	usageCacheStorageDetailTTL     = 30 * time.Second
	usageCacheStorageDetailTimeout = 2 * time.Second
)

// usageCacheStatusDays is the ordered union of the 371-day prewarm window and
// one explicit selection. Status must list every selected day, because a
// missing day would otherwise let Ranges.Custom claim a range is ready.
func usageCacheStatusDays(today string, selected []string) []string {
	startAt, err := time.Parse(time.DateOnly, today)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool, 371+1002)
	days := make([]string, 0, 371+1002)
	add := func(day string) {
		if seen[day] {
			return
		}
		seen[day] = true
		days = append(days, day)
	}
	for i := 370; i >= 0; i-- {
		add(startAt.AddDate(0, 0, -i).Format(time.DateOnly))
	}
	for _, day := range selected {
		add(day)
	}
	sort.Strings(days)
	return days
}

type usageCacheDayState struct {
	state   string
	history bool
	queued  bool
	// repair pins a day named by a summary 409 until its worker has verified or
	// rebuilt it, so a concurrent reselection cannot drop the targeted repair.
	repair bool
	cancel context.CancelFunc // non-nil while the worker owns this day
}

// usageCacheVolume is one completed scanned-unit measurement for a job
// generation, its active date set and the source revisions observed when the
// measurement was requested. It is reused only while all three still match;
// a newer generation, date set or observable source revision discards it
// instead of presenting stale weights as current progress.
type usageCacheVolume struct {
	key   string
	units map[string]int64
}

type usageCacheJob struct {
	cacheKey   string
	filters    store.UsageCalendarQuery
	timezone   string
	generation string
	ctx        context.Context
	cancel     context.CancelFunc
	days       map[string]*usageCacheDayState
	rangeDays  []string
	// rangeFromMS/rangeToMS are the exact requested selection bounds. A day
	// only requires a build when it is fully inside them; the partial boundary
	// days are read live and must not block a range from becoming ready.
	rangeFromMS int64
	rangeToMS   int64
	// evidenceEpoch advances whenever retention changes retained usage
	// evidence. A worker that started before the change must not publish ready
	// after it; it re-queues the day instead.
	evidenceEpoch uint64
	// volume and its in-flight state are protected by the service lock. The
	// measurement runs in its own goroutine so no status request pays for it.
	// volumeAttempt is unique per started read, so an A→B→A selection cannot let
	// the first A completion publish over the second A read.
	volume             *usageCacheVolume
	volumeKey          string
	volumeAttempt      uint64
	volumeRunning      bool
	volumeNotBefore    time.Time
	volumeNotBeforeKey string
	volumeCancel       context.CancelFunc
}

// usageCacheStorageDetail is the last read-only storage attribution. ok=false
// is cached for the same short TTL as a successful read so an unavailable
// breakdown is not retried on every status poll.
type usageCacheStorageDetail struct {
	at         time.Time
	recent     int64
	compressed int64
	ok         bool
}

type usageCacheTask struct {
	job   *usageCacheJob
	day   string
	state *usageCacheDayState
}

type usageCacheService struct {
	st    *store.Store
	epoch string
	now   func() time.Time
	ctx   context.Context
	mu    sync.Mutex
	jobs  map[string]*usageCacheJob
	queue []usageCacheTask // protected by mu; wake only signals available work
	wake  chan struct{}
	wg    sync.WaitGroup
	// The detail caches are independent of job lifecycles so an already ready
	// launch can report them. Lock order is mu -> detailMu; the bounded reads
	// never call back into the service.
	detailMu          sync.Mutex
	storageDetail     usageCacheStorageDetail
	storageRefreshing bool
	detailStopped     bool
	detailWG          sync.WaitGroup
	usageVolume       func(ctx context.Context, timezone string, days []string, nowMS int64) (map[string]int64, error)
	usageBreakdown    func(ctx context.Context, usedBytes int64) (recentBytes, compressedBytes, unknownBytes int64, ok bool)
}

func newUsageCacheService(ctx context.Context, st *store.Store, epoch string, now func() time.Time) *usageCacheService {
	s := &usageCacheService{st: st, epoch: epoch, now: now, ctx: ctx, jobs: map[string]*usageCacheJob{}, wake: make(chan struct{}, 1)}
	s.wg.Add(1)
	go s.run()
	return s
}

func (s *usageCacheService) Wait() {
	s.wg.Wait()
	// Stop accepting optional detail work before joining it: a late status
	// handler must not Add to a WaitGroup whose Wait has already started.
	s.detailMu.Lock()
	s.detailStopped = true
	s.detailMu.Unlock()
	s.detailWG.Wait()
}

func (s *usageCacheService) run() {
	defer s.wg.Done()
	for s.ctx.Err() == nil {
		if task, ok := s.takeTask(); ok {
			s.process(task)
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
	}
}

func (s *usageCacheService) takeTask() (usageCacheTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return usageCacheTask{}, false
	}
	task := s.queue[0]
	s.queue[0] = usageCacheTask{}
	s.queue = s.queue[1:]
	return task, true
}

func usageCacheRequestError(err error) error {
	var se *store.Error
	if errors.As(err, &se) && se.Code == store.CodeInvalidInput {
		return usageFailure(400, "invalid_request")
	}
	return err
}

func usageCacheGeneration() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// usageCacheWindow is one resolved request window: every local date it touches
// plus the exact half-open bounds used by the summary resolver. Only a day
// wholly inside those bounds is complete enough to cache; a partial boundary
// day is read live.
type usageCacheWindow struct {
	days   []string
	fromMS int64
	toMS   int64
}

// usageCacheResolveWindow resolves a relative or custom window through the
// same store resolver as the summary read. Using one resolver is what keeps a
// 7d/14d readiness check and the summary's cached/live split identical,
// including the DST-clipped 14d start.
func usageCacheResolveWindow(kind, timezone string, now time.Time, from, to string) (usageCacheWindow, bool) {
	timeSelection := store.UsageTimeSelection{Kind: kind, Timezone: timezone}
	if kind == "custom" {
		timeSelection.From, timeSelection.To = from, to
	}
	scope, err := store.ResolveUsageQuery(store.UsageQuery{
		Time:     timeSelection,
		Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
		Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens",
	}, now)
	if err != nil {
		return usageCacheWindow{}, false
	}
	days := usageCacheWindowDays(scope.FromMS, scope.ToMS, timezone)
	if days == nil {
		return usageCacheWindow{}, false
	}
	return usageCacheWindow{days: days, fromMS: scope.FromMS, toMS: scope.ToMS}, true
}

func usageCacheRangeWindow(req control.UsageCacheRange, timezone string, now time.Time) (usageCacheWindow, bool) {
	return usageCacheResolveWindow("custom", timezone, now, req.From, req.To)
}

// usageCacheWindowDays lists every local date intersecting [fromMS,toMS). It
// advances by civil dates so a DST day is neither repeated nor skipped.
func usageCacheWindowDays(fromMS, toMS int64, timezone string) []string {
	loc, err := time.LoadLocation(timezone)
	if err != nil || toMS <= fromMS {
		return nil
	}
	first, err := time.Parse(time.DateOnly, time.UnixMilli(fromMS).In(loc).Format(time.DateOnly))
	if err != nil {
		return nil
	}
	last, err := time.Parse(time.DateOnly, time.UnixMilli(toMS-1).In(loc).Format(time.DateOnly))
	if err != nil || last.Before(first) {
		return nil
	}
	out := []string{}
	for at := first; !at.After(last); at = at.AddDate(0, 0, 1) {
		out = append(out, at.Format(time.DateOnly))
		if len(out) > 1002 {
			return nil
		}
	}
	return out
}

// usageCacheRequiredDays returns the days of one window that the summary read
// will take from the durable cache. A partial boundary day stays live.
func usageCacheRequiredDays(window usageCacheWindow, timezone string, nowMS int64) []string {
	out := make([]string, 0, len(window.days))
	for _, day := range window.days {
		if store.UsageDayCacheRequired(day, timezone, window.fromMS, window.toMS, nowMS) {
			out = append(out, day)
		}
	}
	return out
}

func (s *usageCacheService) canonical(req control.UsageCacheQuery) (store.UsageCalendarQuery, error) {
	return s.canonicalAt(req, s.now())
}

func (s *usageCacheService) canonicalAt(req control.UsageCacheQuery, now time.Time) (store.UsageCalendarQuery, error) {
	q := store.UsageCalendarQuery{
		Timezone: req.Timezone,
		Source:   req.Filters.Source,
		Endpoint: req.Filters.Endpoint, Provider: req.Filters.Provider, Model: req.Filters.Model,
		Status: req.Filters.Status, ErrorCode: req.Filters.ErrorCode, SessionHash: req.Filters.SessionHash,
	}
	canonical, err := store.CanonicalUsageCalendarQuery(q)
	if err != nil {
		return q, err
	}
	if canonical.Source != "utc" {
		return q, usageFailure(400, "invalid_request")
	}
	if req.Action != control.UsageCacheActionRead && req.Action != control.UsageCacheActionPrepare &&
		req.Action != control.UsageCacheActionRebuild && req.Action != control.UsageCacheActionRetry {
		return q, usageFailure(400, "invalid_request")
	}
	if req.Range != nil {
		scope, err := store.ResolveUsageQuery(store.UsageQuery{
			Time:     store.UsageTimeSelection{Kind: "custom", Timezone: req.Timezone, From: req.Range.From, To: req.Range.To},
			Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"},
			Model: store.UsageSelector{Mode: "all"}, Bucket: "day", Sort: "tokens",
		}, now)
		if err != nil || scope.FromMS < 0 {
			return q, usageFailure(400, "invalid_request")
		}
	}
	return canonical, nil
}

// Cache handles the fixed prepare/read/rebuild/retry endpoint. The returned
// envelope is always HTTP 200 for accepted operations; validation and stale
// generations are errors with their explicit status.
func (s *usageCacheService) Cache(ctx context.Context, req control.UsageCacheQuery) (control.UsageCacheStatus, error) {
	if len(req.Generation) > 128 {
		return control.UsageCacheStatus{}, usageFailure(400, "invalid_request")
	}
	now := s.now()
	canonical, err := s.canonicalAt(req, now)
	if err != nil {
		return control.UsageCacheStatus{}, usageCacheRequestError(err)
	}
	cacheKey, err := store.UsageDayCacheKey(canonical)
	if err != nil {
		return control.UsageCacheStatus{}, usageCacheRequestError(err)
	}
	// Resolve the request's own window once, before touching the shared job.
	// Readiness and the custom range are projected from this request only; the
	// job's retained selection is work, never another filter's view.
	var requestWindow *usageCacheWindow
	if req.Range != nil {
		window, ok := usageCacheRangeWindow(*req.Range, canonical.Timezone, now)
		if !ok {
			return control.UsageCacheStatus{}, usageFailure(400, "invalid_request")
		}
		requestWindow = &window
	}
	s.mu.Lock()
	job := s.jobs[cacheKey]
	if req.Action == control.UsageCacheActionRead && job == nil && len(s.jobs) == 1 {
		// A read for another timezone may still report which timezone the
		// prepared cache belongs to. It never adopts, schedules or creates a
		// job, so the mismatch stays a view-scoped answer.
		for _, candidate := range s.jobs {
			job = candidate
		}
	}
	if req.Generation != "" && (job == nil || req.Generation != job.generation) {
		s.mu.Unlock()
		return control.UsageCacheStatus{}, &control.ConfigError{Status: 409, Code: "usage_generation_expired", Message: "usage cache generation expired"}
	}
	selected := requestWindow
	switch req.Action {
	case control.UsageCacheActionRead:
		// A read may ask about another explicit window while the job keeps its
		// prepared selection. Project that window for this response only; it
		// never replaces the job's range, generation or queued work.
	case control.UsageCacheActionPrepare:
		if job == nil || job.timezone != canonical.Timezone {
			job = s.newJobLocked(cacheKey, canonical)
		}
		s.ensureQueuedLocked(job, req.Range, now)
	case control.UsageCacheActionRebuild:
		job = s.newJobLocked(cacheKey, canonical)
		s.ensureQueuedLocked(job, req.Range, now)
	case control.UsageCacheActionRetry:
		if job == nil || job.generation != req.Generation {
			s.mu.Unlock()
			return control.UsageCacheStatus{}, &control.ConfigError{Status: 409, Code: "usage_generation_expired", Message: "usage cache generation expired"}
		}
		retried := false
		for _, state := range job.days {
			if state.state == control.UsageDayStateFailed {
				state.state = control.UsageDayStatePending
				retried = true
			}
		}
		if !retried {
			s.mu.Unlock()
			return control.UsageCacheStatus{}, &control.ConfigError{Status: 409, Code: "usage_generation_expired", Message: "usage cache generation expired"}
		}
		s.ensureQueuedLocked(job, req.Range, now)
	}
	status, err := s.statusLocked(ctx, job, canonical, cacheKey, now, selected, req.IncludeDetails)
	s.mu.Unlock()
	if err == nil && req.IncludeDetails {
		// The attribution is served from its short-lived cache and refreshed in
		// the background; readiness is never delayed by the aggregate read.
		s.attachStorageDetail(&status, now)
	}
	return status, err
}

// repairDay pins one complete local day named by a summary 409 and enqueues a
// targeted rebuild. The summary read already finished its bounded snapshot, so
// this path only mutates in-memory scheduling: it never scans history.
func (s *usageCacheService) repairDay(day, timezone string) {
	if s == nil || s.st == nil || day == "" || s.ctx == nil {
		return
	}
	now := s.now()
	if !store.UsageDayCacheRequired(day, timezone, 0, 0, now.UnixMilli()) {
		// The day is read live now; no durable row is needed.
		return
	}
	q, err := store.CanonicalUsageCalendarQuery(store.UsageCalendarQuery{
		Timezone: timezone,
		Endpoint: store.UsageSelector{Mode: "all"},
		Provider: store.UsageSelector{Mode: "all"},
		Model:    store.UsageSelector{Mode: "all"},
	})
	if err != nil {
		return
	}
	cacheKey, err := store.UsageDayCacheKey(q)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[cacheKey]
	newJob := job == nil
	if newJob {
		job = s.newJobLocked(cacheKey, q)
	}
	state := job.days[day]
	if state == nil {
		state = &usageCacheDayState{}
		job.days[day] = state
	}
	if state.state == control.UsageDayStateFailed {
		// A failed build already owns its retry; every summary read must not
		// re-arm it and turn the bounded retry into a loop.
		return
	}
	// The repair is required work, never pausable prewarm, and it must survive
	// a reselection until its worker has checked the day.
	state.repair = true
	if state.history && state.queued {
		// Reinsert a prewarm entry at foreground priority. If the worker has
		// already taken it, let that worker keep ownership of the entry.
		if i := slices.IndexFunc(s.queue, func(task usageCacheTask) bool { return task.state == state }); i >= 0 {
			s.queue = slices.Delete(s.queue, i, i+1)
			state.queued = false
		}
	}
	state.history = false
	if state.state != control.UsageDayStateRunning {
		state.state = control.UsageDayStatePending
	}
	s.enqueueDayLocked(job, day)
	if newJob {
		// The client may only poll a running job, so a repair-created job must
		// also make progress on the built-in windows without an explicit prepare.
		for _, day := range usageCacheDefaultDays(job.timezone, now) {
			if job.days[day] == nil {
				job.days[day] = &usageCacheDayState{state: control.UsageDayStatePending}
				s.enqueueDayLocked(job, day)
			}
		}
	}
}

func (s *usageCacheService) newJobLocked(cacheKey string, q store.UsageCalendarQuery) *usageCacheJob {
	if old := s.jobs[cacheKey]; old != nil {
		old.cancel()
	}
	generation, _ := usageCacheGeneration()
	ctx, cancel := context.WithCancel(s.ctx)
	job := &usageCacheJob{
		cacheKey: cacheKey, filters: q, timezone: q.Timezone,
		generation: generation, ctx: ctx, cancel: cancel,
		days: map[string]*usageCacheDayState{},
	}
	s.jobs[cacheKey] = job
	return job
}

func (s *usageCacheService) ensureQueuedLocked(job *usageCacheJob, reqRange *control.UsageCacheRange, now time.Time) {
	if reqRange != nil {
		if window, ok := usageCacheRangeWindow(*reqRange, job.timezone, now); ok {
			if !sameUsageCacheDays(window.days, job.rangeDays) {
				job.rangeDays = window.days
				// A measurement of the old selection must not delay, fail or
				// substitute its weights for the new one.
				s.resetVolumeLocked(job)
			}
			// The same local dates can still have different partial boundaries;
			// exact bounds decide which days are complete enough to cache.
			job.rangeFromMS, job.rangeToMS = window.fromMS, window.toMS
		}
	}
	// Dropped days and their in-flight builds must not survive a later
	// reselection. The default 371 days remain available for prewarm.
	scheduled := s.jobDays(job, now)
	keep := make(map[string]bool, len(scheduled))
	for _, task := range scheduled {
		keep[task.day] = true
	}
	for day, state := range job.days {
		if !keep[day] {
			if state.cancel != nil {
				state.cancel()
			}
			delete(job.days, day)
		}
	}
	// Reclaim obsolete slots before enqueueing. Reorder this job's pending
	// tasks so the current selection runs before its remaining prewarm.
	s.queue = slices.DeleteFunc(s.queue, func(task usageCacheTask) bool {
		if task.job == job || !s.taskCurrentLocked(task) {
			task.state.queued = false
			return true
		}
		return false
	})
	for _, task := range scheduled {
		state := job.days[task.day]
		if state == nil {
			state = &usageCacheDayState{state: control.UsageDayStatePending}
			job.days[task.day] = state
		}
		// A selected date that was already queued as prewarm must not pause
		// under budget pressure, even when a later prepare omits the range.
		state.history = task.history
		s.enqueueDayLocked(job, task.day)
	}
}

type usageScheduledDay struct {
	day     string
	history bool
}

func sameUsageCacheDays(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func usageCacheToday(now time.Time, timezone string) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return time.UnixMilli(now.UnixMilli()).UTC().Format(time.DateOnly)
	}
	return time.UnixMilli(now.UnixMilli()).In(loc).Format(time.DateOnly)
}

func usageCacheDefaultDays(timezone string, now time.Time) []string {
	var days []string
	for _, kind := range []string{"today", "7d", "14d"} {
		if window, ok := usageCacheResolveWindow(kind, timezone, now, "", ""); ok {
			for _, day := range usageCacheRequiredDays(window, timezone, now.UnixMilli()) {
				if !slices.Contains(days, day) {
					days = append(days, day)
				}
			}
		}
	}
	return days
}

// jobDays is the deduplicated union of every window this job actually serves:
// the built-in ranges, the explicit selection, pinned repairs and optional
// 371-day prewarm. Each window is resolved and judged by its own bounds, so a
// partial custom boundary can never hide a complete 7d/14d day. A window's
// readiness never depends on another window's extra days.
func (s *usageCacheService) jobDays(job *usageCacheJob, now time.Time) []usageScheduledDay {
	today, err := time.Parse(time.DateOnly, usageCacheToday(now, job.timezone))
	if err != nil {
		return nil
	}
	nowMS := now.UnixMilli()
	var out []usageScheduledDay
	seen := map[string]bool{}
	add := func(day string, history bool) {
		if seen[day] {
			return
		}
		seen[day] = true
		out = append(out, usageScheduledDay{day: day, history: history})
	}
	for _, day := range usageCacheDefaultDays(job.timezone, now) {
		add(day, false)
	}
	if job.rangeFromMS > 0 && job.rangeToMS > job.rangeFromMS {
		window := usageCacheWindow{days: job.rangeDays, fromMS: job.rangeFromMS, toMS: job.rangeToMS}
		for _, day := range usageCacheRequiredDays(window, job.timezone, nowMS) {
			add(day, false)
		}
	} else {
		// A job constructed without exact bounds (tests and legacy state) treats
		// each touched day by its own complete local boundary.
		for _, day := range job.rangeDays {
			if store.UsageDayCacheRequired(day, job.timezone, 0, 0, nowMS) {
				add(day, false)
			}
		}
	}
	// A pinned repair is foreground even outside the selection or inside
	// prewarm, and cannot be dropped by a later prepare.
	for day, state := range job.days {
		if state.repair {
			add(day, false)
		}
	}
	customTouched := make(map[string]bool, len(job.rangeDays))
	for _, day := range job.rangeDays {
		customTouched[day] = true
	}
	for i := 14; i < 371; i++ {
		day := today.AddDate(0, 0, -i).Format(time.DateOnly)
		if customTouched[day] {
			// A partial custom boundary day is read live, not silently
			// prewarmed as a different, complete day.
			continue
		}
		if store.UsageDayCacheRequired(day, job.timezone, 0, 0, nowMS) {
			add(day, true)
		}
	}
	return out
}

// usageCacheAllReady reports whether every foreground-relevant day is ready.
// Once that is true the work shown by the ring is complete, so an optional
// volume measurement would only add load without changing the result.
func usageCacheAllReady(days []string, dayStates map[string]string) bool {
	for _, day := range days {
		if dayStates[day] != control.UsageDayStateReady {
			return false
		}
	}
	return len(days) > 0
}

// usageCacheVolumeRevision fingerprints the source revisions visible to the
// normal status read for the active days. A ready day contributes its published
// data version; a pending, failed or missing day contributes nothing. The
// resulting key changes when a day is invalidated or rebuilt, which invalidates
// a previously retained measurement instead of letting a zero-unit day keep a
// stale 100% ring.
func usageCacheVolumeRevision(days []string, versions map[string]string) string {
	h := sha256.New()
	for _, day := range days {
		h.Write([]byte(day))
		h.Write([]byte{0})
		if version, ok := versions[day]; ok {
			h.Write([]byte(version))
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// usageCacheProgress weighs ready days by the units their cache build scans.
// A weighted percentage needs a measured count for every active day and a
// positive measured total. A missing, empty, partial, zero or negative
// measurement is withheld (nil) instead of substituting completed/total days,
// which would invent a percentage unrelated to the measured data volume. The
// one exception is the all-ready foreground window: it is already complete and
// no progress is shown, so its exact day count may report a completed 100%.
// A weighted 100% while a day is still unfinished is likewise withheld: that
// day may have been measured with no rows yet, so the percentage would be a
// known stale claim. nil means indeterminate.
func usageCacheProgress(days []string, dayStates map[string]string, volumes map[string]int64) *control.UsageCacheProgress {
	if len(days) == 0 {
		return nil
	}
	if usageCacheAllReady(days, dayStates) {
		total := int64(len(days))
		return &control.UsageCacheProgress{CompletedUnits: total, TotalUnits: total}
	}
	completed, total := int64(0), int64(0)
	for _, day := range days {
		units, ok := volumes[day]
		if !ok || units < 0 {
			return nil
		}
		total += units
		if dayStates[day] == control.UsageDayStateReady {
			completed += units
		}
	}
	if total == 0 {
		return nil
	}
	if completed == total {
		// A pending day currently has no measured rows, but it may receive them
		// before it is ready. A complete weighted ring would be a stale claim, so
		// report indeterminate rather than a known-invalid 100%.
		return nil
	}
	return &control.UsageCacheProgress{CompletedUnits: completed, TotalUnits: total}
}

// usageCacheProgressLocked produces the optional progress block for an active
// job. It never schedules a measurement once every foreground-relevant day is
// ready, and an invalidated measurement (changed or vanished day revision) is
// withheld until its replacement completes, so a stale weighted percentage is
// never displayed. A measurement that has not settled yields nil rather than
// the previous denominator, and a failed measurement stays indeterminate
// instead of degrading to a day-count percentage.
func (s *usageCacheService) usageCacheProgressLocked(job *usageCacheJob, days []string, dayStates, versions map[string]string, now time.Time) *control.UsageCacheProgress {
	if len(days) == 0 {
		return nil
	}
	if usageCacheAllReady(days, dayStates) {
		// A day reopening can restore the old pending revision key.
		s.resetVolumeLocked(job)
		return usageCacheProgress(days, dayStates, nil)
	}
	revision := usageCacheVolumeRevision(days, versions)
	if volume, settled := s.measureVolumeLocked(job, days, revision, now); volume != nil {
		return usageCacheProgress(days, dayStates, volume.units)
	} else if settled {
		return usageCacheProgress(days, dayStates, nil)
	}
	return nil
}

// measureVolumeLocked starts at most one bounded volume read for the job's
// generation, active date set and observable source revision. It returns a
// completed measurement, or settled=true after a failed read so the caller can
// report indeterminate progress without retrying the read on every poll.
func (s *usageCacheService) measureVolumeLocked(job *usageCacheJob, days []string, revision string, now time.Time) (*usageCacheVolume, bool) {
	if len(days) == 0 {
		return nil, true
	}
	key := job.generation + "\x00" + revision + "\x00" + strings.Join(days, "\x00")
	if job.volume != nil && job.volume.key == key {
		return job.volume, true
	}
	if job.volumeRunning && job.volumeKey == key {
		return nil, false
	}
	// A failed read backs off only its own selection; a replacement selection
	// or revision measures immediately instead of inheriting the failure delay.
	if job.volumeNotBeforeKey == key && time.Now().Before(job.volumeNotBefore) {
		return nil, true
	}
	s.resetVolumeLocked(job)
	read := s.usageVolume
	if read == nil && s.st != nil {
		read = s.st.UsageCacheVolume
	}
	if read == nil {
		return nil, true
	}
	job.volumeKey = key
	job.volumeAttempt++
	attempt := job.volumeAttempt
	job.volumeRunning = true
	nowMS := now.UnixMilli()
	ctx, cancel := context.WithTimeout(job.ctx, usageCacheVolumeTimeout)
	job.volumeCancel = cancel
	s.detailMu.Lock()
	if s.detailStopped {
		s.detailMu.Unlock()
		cancel()
		s.resetVolumeLocked(job)
		return nil, true
	}
	s.detailWG.Add(1)
	s.detailMu.Unlock()
	go func() {
		defer s.detailWG.Done()
		units, err := read(ctx, job.timezone, days, nowMS)
		timedOut := ctx.Err() != nil
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		// Obsolete jobs, replaced selections/revisions and the earlier arm of an
		// A→B→A selection must not publish, clear or delay the current read.
		if s.jobs[job.cacheKey] != job || job.volumeKey != key || job.volumeAttempt != attempt {
			return
		}
		job.volumeRunning = false
		job.volumeCancel = nil
		if err != nil || timedOut || units == nil {
			// The clock used by status can be wall time or a test clock; the
			// retry guard is wall time so failures never re-query once per poll.
			job.volumeNotBefore = time.Now().Add(usageCacheVolumeRetry)
			job.volumeNotBeforeKey = key
			return
		}
		job.volume = &usageCacheVolume{key: key, units: units}
	}()
	return nil, false
}

// resetVolumeLocked discards the measurement and any in-flight read so a new
// generation, selection or revision cannot inherit obsolete units, delays or
// failures. Bumping the attempt token also strands completions already racing
// this reset, including an A→B→A return to the same key.
func (s *usageCacheService) resetVolumeLocked(job *usageCacheJob) {
	if job.volumeCancel != nil {
		job.volumeCancel()
	}
	job.volume = nil
	job.volumeKey = ""
	job.volumeAttempt++
	job.volumeRunning = false
	job.volumeCancel = nil
	job.volumeNotBefore = time.Time{}
	job.volumeNotBeforeKey = ""
}

// attachStorageDetail fills the opt-in storage attribution from the last
// measurement. A missing or expired measurement refreshes in the background so
// a cold status response is never gated on the aggregate read. UsedBytes stays
// authoritative and the unknown remainder is reconciled per response, so a
// growing WAL is visible even between breakdown reads. Unavailable attribution
// leaves the fields absent instead of failing the cache status.
func (s *usageCacheService) attachStorageDetail(status *control.UsageCacheStatus, now time.Time) {
	if status.Storage.UsedBytes == nil {
		return
	}
	used := *status.Storage.UsedBytes
	s.detailMu.Lock()
	detail := s.storageDetail
	if (detail.at.IsZero() || now.Sub(detail.at) >= usageCacheStorageDetailTTL) && !s.storageRefreshing && !s.detailStopped {
		if read := s.storageReadLocked(); read != nil {
			s.storageRefreshing = true
			s.detailWG.Add(1)
			go s.refreshStorageDetail(read)
		}
	}
	s.detailMu.Unlock()
	if !detail.ok || detail.recent < 0 || detail.compressed < 0 || detail.recent+detail.compressed > used {
		return
	}
	recent, compressed := detail.recent, detail.compressed
	unknown := used - recent - compressed
	status.Storage.RecentBytes = &recent
	status.Storage.CompressedBytes = &compressed
	status.Storage.UnknownBytes = &unknown
}

// storageReadLocked resolves the attribution source. A nil result means the
// split is not measurable here, so no fields are shown.
func (s *usageCacheService) storageReadLocked() func(ctx context.Context, usedBytes int64) (int64, int64, int64, bool) {
	if s.usageBreakdown != nil {
		return s.usageBreakdown
	}
	if s.st != nil {
		return s.st.UsageStorageBreakdown
	}
	return nil
}

// refreshStorageDetail runs one bounded read-only attribution and caches the
// result, including unavailability, for the short TTL.
func (s *usageCacheService) refreshStorageDetail(read func(ctx context.Context, usedBytes int64) (int64, int64, int64, bool)) {
	defer s.detailWG.Done()
	used := int64(0)
	if s.st != nil {
		if storage := s.st.UsageStorage(); storage.UsedBytes != nil {
			used = *storage.UsedBytes
		}
	}
	base := s.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, usageCacheStorageDetailTimeout)
	defer cancel()
	recent, compressed, _, ok := read(ctx, used)
	detail := usageCacheStorageDetail{at: s.now()}
	if ok && recent >= 0 && compressed >= 0 && recent+compressed <= used {
		detail.recent, detail.compressed, detail.ok = recent, compressed, true
	}
	s.detailMu.Lock()
	s.storageDetail = detail
	s.storageRefreshing = false
	s.detailMu.Unlock()
}

// revalidateAfterRetention rebuilds the running jobs' ready days whose durable
// row just disappeared or whose source revisions changed, without waiting for
// the next status poll to notice the 409. Only required non-history days are
// snapshotted; a day that became live (the 72h or retention boundary moved into
// it) keeps its ready marker because live reads need no cache row. The second
// lock re-checks the job identity and day state so a replacement selection,
// rebuild or in-flight worker is never disturbed.
func (s *usageCacheService) revalidateAfterRetention(ctx context.Context) {
	if s.st == nil {
		return
	}
	now := s.now()
	type usageCacheJobCheck struct {
		job  *usageCacheJob
		days []string
	}
	s.mu.Lock()
	// A retention commit is an evidence boundary. Any build that validated or
	// read evidence before it must re-check at completion instead of publishing
	// a ready marker for a row the pass just invalidated.
	for _, job := range s.jobs {
		job.evidenceEpoch++
	}
	checks := make([]usageCacheJobCheck, 0, len(s.jobs))
	for _, job := range s.jobs {
		if job.ctx.Err() != nil {
			continue
		}
		days := s.requiredReadyDaysLocked(job, now)
		if len(days) > 0 {
			checks = append(checks, usageCacheJobCheck{job: job, days: days})
		}
	}
	s.mu.Unlock()
	for _, check := range checks {
		if ctx.Err() != nil {
			return
		}
		versions, err := s.st.UsageDayVersions(ctx, check.job.filters, check.days)
		if err != nil {
			continue
		}
		s.mu.Lock()
		if s.jobs[check.job.cacheKey] != check.job || check.job.ctx.Err() != nil {
			s.mu.Unlock()
			continue
		}
		required := s.requiredReadyDaysLocked(check.job, now)
		stillRequired := make(map[string]bool, len(required))
		for _, day := range required {
			stillRequired[day] = true
		}
		for _, day := range check.days {
			state := check.job.days[day]
			if state == nil || state.state != control.UsageDayStateReady || state.cancel != nil {
				continue
			}
			// A day that is no longer required became fully live; it stays ready
			// because its evidence is now read live.
			if !stillRequired[day] {
				continue
			}
			if _, ok := versions[day]; ok {
				continue
			}
			state.state = control.UsageDayStatePending
			// Status can mark a queued day ready from metadata. In that case
			// the existing entry now runs the build, without a duplicate task.
			s.enqueueDayLocked(check.job, day)
		}
		s.mu.Unlock()
	}
}

// requiredReadyDaysLocked lists the job's ready, non-history days that the
// current window union still serves from the cache. It is used only to
// revalidate after a retention pass invalidated rows or moved a boundary.
func (s *usageCacheService) requiredReadyDaysLocked(job *usageCacheJob, now time.Time) []string {
	var days []string
	for _, task := range s.jobDays(job, now) {
		if task.history {
			continue
		}
		state := job.days[task.day]
		if state == nil || state.state != control.UsageDayStateReady || state.cancel != nil {
			continue
		}
		days = append(days, task.day)
	}
	sort.Strings(days)
	return days
}

func (s *usageCacheService) enqueueDayLocked(job *usageCacheJob, day string) {
	state := job.days[day]
	if state == nil || state.queued || state.state != control.UsageDayStatePending {
		return
	}
	if len(s.queue) >= usageCacheQueueSize {
		// The bounded queue is full; an explicit failed day is better than
		// silently pretending the cache is ready.
		state.state = control.UsageDayStateFailed
		return
	}
	task := usageCacheTask{job: job, day: day, state: state}
	if state.history {
		s.queue = append(s.queue, task)
	} else {
		// New or invalidated required days should not wait behind prewarm.
		firstHistory := sort.Search(len(s.queue), func(i int) bool { return s.queue[i].state.history })
		s.queue = slices.Insert(s.queue, firstHistory, task)
	}
	state.queued = true
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *usageCacheService) taskCurrentLocked(task usageCacheTask) bool {
	return s.jobs[task.job.cacheKey] == task.job && task.job.days[task.day] == task.state && task.job.ctx.Err() == nil
}

func (s *usageCacheService) process(task usageCacheTask) {
	job, state := task.job, task.state
	now := s.now()
	// A day queued while it was cacheable can cross the rolling 1000-day
	// history boundary before its turn. Re-check the day's own completeness at
	// dequeue and serve a newly live day without building a stale row.
	cacheable := store.UsageDayCacheRequired(task.day, job.timezone, 0, 0, now.UnixMilli())
	s.mu.Lock()
	if !s.taskCurrentLocked(task) {
		s.mu.Unlock()
		return
	}
	state.queued = false
	if state.state != control.UsageDayStatePending {
		s.mu.Unlock()
		return
	}
	if !cacheable {
		state.state = control.UsageDayStateReady
		state.repair = false
		state.cancel = nil
		s.mu.Unlock()
		return
	}
	if state.history && s.st.UsageStorage().State == "over_budget" {
		// Pause non-essential prewarm under pressure; facts and the 14d
		// readiness are untouched.
		s.mu.Unlock()
		return
	}
	state.state = control.UsageDayStateRunning
	ctx, cancel := context.WithCancel(job.ctx)
	state.cancel = cancel
	epoch := job.evidenceEpoch
	s.mu.Unlock()
	defer cancel()

	ready, _, err := s.st.UsageDayState(ctx, job.filters, task.day)
	if err == nil && ready {
		s.finishDay(task, control.UsageDayStateReady, epoch)
		return
	}
	if err == nil {
		for attempt := 0; attempt < 3; attempt++ {
			nowMS := s.now().UnixMilli()
			if ctx.Err() != nil {
				return
			}
			payload, err := s.st.BuildUsageDay(ctx, job.cacheKey, job.timezone, task.day, nowMS)
			// Removal cancels this instance, not just the job. Pass that
			// cancellation through the write without holding the service lock.
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = s.st.WriteUsageDayCache(ctx, job.cacheKey, payload)
			}
			if err == nil {
				// Status revalidates the published row before exposing ready.
				s.finishDay(task, control.UsageDayStateReady, epoch)
				s.applyBudget()
				return
			}
			if !errors.Is(err, store.ErrUsageCacheStale) {
				break
			}
		}
	}
	s.finishDay(task, control.UsageDayStateFailed, epoch)
}

// finishDay publishes a worker result only if the job still owns the task and
// no retention pass changed the evidence after the worker started. A changed
// epoch re-queues the day instead of exposing a ready marker the pass may have
// just invalidated; the retry re-checks the day and is bounded by the queue.
func (s *usageCacheService) finishDay(task usageCacheTask, state string, epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.taskCurrentLocked(task) {
		return
	}
	task.state.cancel = nil
	if task.job.evidenceEpoch != epoch {
		task.state.state = control.UsageDayStatePending
		s.enqueueDayLocked(task.job, task.day)
		return
	}
	task.state.state = state
	if state == control.UsageDayStateReady {
		task.state.repair = false
	}
}

func (s *usageCacheService) applyBudget() {
	if s.st.UsageStorage().State != "over_budget" {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	_ = s.st.CheckpointUsageWAL(ctx)
	s.mu.Lock()
	keep := make([]string, 0, len(s.jobs))
	for _, job := range s.jobs {
		keep = append(keep, job.cacheKey)
	}
	s.mu.Unlock()
	_, _ = s.st.EvictUsageDayCache(ctx, keep, 100)
}

func (s *usageCacheService) statusLocked(ctx context.Context, job *usageCacheJob, q store.UsageCalendarQuery, cacheKey string, now time.Time, selected *usageCacheWindow, details bool) (control.UsageCacheStatus, error) {
	status := control.UsageCacheStatus{
		ServerEpoch: s.epoch, CacheKey: cacheKey, StatsVersion: 1,
		CurrentTimezone: q.Timezone, State: control.UsageCacheStateMissing,
		Days: []control.UsageCacheDay{}, Ranges: control.UsageCacheRanges{},
	}
	storage := s.st.UsageStorage()
	status.Storage = control.UsageCacheStorage{BudgetBytes: storage.BudgetBytes, UsedBytes: storage.UsedBytes, State: storage.State}
	if job != nil && job.timezone != q.Timezone {
		oldTZ := job.timezone
		status.CacheTimezone = &oldTZ
		status.State = control.UsageCacheStateTimezoneMismatch
	}
	if job != nil {
		generation := job.generation
		status.Generation = &generation
		if status.CacheTimezone == nil {
			tz := job.timezone
			status.CacheTimezone = &tz
		}
	}
	activeJob := job
	if activeJob != nil && activeJob.timezone != q.Timezone {
		activeJob = nil
	}
	today := usageCacheToday(now, q.Timezone)
	// The response projects this request's own windows only. A job's retained
	// custom selection is scheduling work, never another filter's view, so a
	// range-less request sees the default today/7d/14d windows.
	var explicitDays []string
	if selected != nil {
		explicitDays = selected.days
	}
	// A projection of a different read window must not enqueue or mutate the
	// job. Polling the prepared selection still recovers stale ready days.
	schedule := activeJob != nil && (selected == nil || sameUsageCacheDays(selected.days, activeJob.rangeDays))
	// The status lists the prewarm window plus every explicitly selected day,
	// so Ranges.Custom can never look ready merely because its day was missing
	// from the listing.
	days := usageCacheStatusDays(today, explicitDays)
	nowMS := now.UnixMilli()
	// Resolve every window this response reports through the same resolver as
	// the summary read. A day is required when at least one window serves it
	// from the cache; a day only touched by a window is read live.
	windows := make(map[string]usageCacheWindow, 4)
	for _, kind := range []string{"today", "7d", "14d"} {
		if window, ok := usageCacheResolveWindow(kind, q.Timezone, now, "", ""); ok {
			windows[kind] = window
		}
	}
	if selected != nil {
		windows["custom"] = *selected
	}
	cacheRequired := map[string]bool{}
	windowRequired := map[string]bool{}
	touched := map[string]bool{}
	var activeDays []string
	for _, window := range windows {
		for _, day := range window.days {
			touched[day] = true
			if !cacheRequired[day] && store.UsageDayCacheRequired(day, q.Timezone, window.fromMS, window.toMS, nowMS) {
				cacheRequired[day] = true
				windowRequired[day] = true
				if details && activeJob != nil {
					activeDays = append(activeDays, day)
				}
			}
		}
	}
	// A prewarm day outside the reported windows is still a complete day that
	// future history reads need, so it is judged by its own boundary. A day
	// touched by a window keeps that window's verdict: a partial boundary is
	// read live even when the day is otherwise complete.
	for _, day := range days {
		if !touched[day] && store.UsageDayCacheRequired(day, q.Timezone, 0, 0, nowMS) {
			cacheRequired[day] = true
		}
	}
	var check []string
	for _, day := range days {
		var state *usageCacheDayState
		if activeJob != nil {
			state = activeJob.days[day]
		}
		// A ready marker is revalidated even for optional prewarm days; a live
		// day has no durable row to check.
		if cacheRequired[day] || state != nil && state.state == control.UsageDayStateReady {
			check = append(check, day)
		}
	}
	versions, err := s.st.UsageDayVersions(ctx, q, check)
	if err != nil {
		return control.UsageCacheStatus{}, err
	}
	// A prepared job outlives the local date and 72h boundary that made its
	// days cacheable. A day entering this job's foreground schedule after that
	// move has no state yet; a polling read is the normal path, so add it here
	// instead of waiting for another prepare. Existing work is left to its
	// worker, a valid durable row is adopted without a rebuild, and optional
	// prewarm or failed days stay outside this read path.
	if schedule && activeJob != nil {
		for _, task := range s.jobDays(activeJob, now) {
			if task.history || !windowRequired[task.day] || activeJob.days[task.day] != nil {
				continue
			}
			state := &usageCacheDayState{state: control.UsageDayStatePending}
			if _, ok := versions[task.day]; ok {
				state.state = control.UsageDayStateReady
			}
			activeJob.days[task.day] = state
			s.enqueueDayLocked(activeJob, task.day)
		}
	}
	dayStates := make(map[string]string, len(days))
	for _, day := range days {
		item := control.UsageCacheDay{Date: day, State: control.UsageDayStatePending}
		if !cacheRequired[day] {
			// A live day needs no durable row. It is ready with no data version
			// and never blocks a range, even while prewarm builds the same date.
			item.State = control.UsageDayStateReady
			status.Days = append(status.Days, item)
			dayStates[day] = item.State
			continue
		}
		var state *usageCacheDayState
		if activeJob != nil {
			state = activeJob.days[day]
		}
		if state != nil {
			item.State = state.state
		}
		// Row metadata alone cannot prove the payload is usable. A day pinned
		// for repair stays pending until its worker has verified or rebuilt it,
		// instead of letting the status hide the 409 with a ready marker.
		repairing := state != nil && state.repair
		if version, ok := versions[day]; ok && !repairing && (item.State == control.UsageDayStateReady || item.State == control.UsageDayStatePending) {
			item.State, item.DataVersion = control.UsageDayStateReady, &version
			if schedule && state != nil {
				state.state = item.State
			}
		} else if item.State == control.UsageDayStateReady {
			// A source revision or an expired/evicted row invalidates the marker.
			item.State = control.UsageDayStatePending
			if schedule && state != nil {
				state.state = item.State
				s.enqueueDayLocked(activeJob, day)
				item.State = state.state
			}
		}
		status.Days = append(status.Days, item)
		dayStates[day] = item.State
	}
	if details && activeJob != nil {
		// Use only the response's required days. Sort for a stable measurement
		// key independent of window iteration order.
		sort.Sort(sort.Reverse(sort.StringSlice(activeDays)))
		status.Progress = s.usageCacheProgressLocked(activeJob, activeDays, dayStates, versions, now)
	}
	rangeState := func(window usageCacheWindow) string {
		// A range with no cached days (empty, today only, or entirely live) is
		// already fully readable.
		result := control.UsageCacheStateReady
		for _, day := range window.days {
			if !store.UsageDayCacheRequired(day, q.Timezone, window.fromMS, window.toMS, nowMS) {
				continue
			}
			switch dayStates[day] {
			case control.UsageDayStateFailed:
				result = control.UsageCacheStateFailed
			case control.UsageDayStateReady:
			default:
				if result != control.UsageCacheStateFailed {
					result = control.UsageCacheStateRunning
				}
			}
		}
		return result
	}
	windowRange := func(kind, fallback string) string {
		window, ok := windows[kind]
		if !ok {
			return fallback
		}
		return rangeState(window)
	}
	status.Ranges.Today = windowRange("today", control.UsageCacheStateReady)
	status.Ranges.SevenDay = windowRange("7d", control.UsageCacheStateRunning)
	status.Ranges.Fourteen = windowRange("14d", control.UsageCacheStateRunning)
	status.Ranges.Custom = status.Ranges.Fourteen
	if selected != nil {
		status.Ranges.Custom = rangeState(*selected)
	}
	if job != nil && job.timezone == q.Timezone {
		switch {
		case status.Ranges.Fourteen == control.UsageCacheStateFailed:
			status.State = control.UsageCacheStateFailed
		case status.Ranges.Fourteen == control.UsageCacheStateReady:
			if explicitDays == nil || status.Ranges.Custom == control.UsageCacheStateReady {
				status.State = control.UsageCacheStateReady
			} else if status.Ranges.Custom == control.UsageCacheStateFailed {
				status.State = control.UsageCacheStateFailed
			} else {
				status.State = control.UsageCacheStateRunning
			}
		default:
			status.State = control.UsageCacheStateRunning
		}
	} else if job == nil {
		if explicitDays != nil {
			switch status.Ranges.Custom {
			case control.UsageCacheStateReady:
				status.State = control.UsageCacheStateReady
			case control.UsageCacheStateFailed:
				status.State = control.UsageCacheStateFailed
			default:
				status.State = control.UsageCacheStateMissing
				for _, day := range explicitDays {
					if _, ok := versions[day]; ok {
						status.State = control.UsageCacheStateRunning
						break
					}
				}
			}
		} else {
			switch {
			case status.Ranges.Fourteen == control.UsageCacheStateReady:
				status.State = control.UsageCacheStateReady
			case status.Ranges.Fourteen == control.UsageCacheStateFailed:
				status.State = control.UsageCacheStateFailed
			default:
				status.State = control.UsageCacheStateMissing
			}
		}
		if len(versions) != 0 && status.CacheTimezone == nil {
			tz := q.Timezone
			status.CacheTimezone = &tz
		}
	}
	return status, nil
}
