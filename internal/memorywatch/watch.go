// Package memorywatch periodically projects Core memory into one numeric log
// line, writes a bounded heap profile when the sampled Go total reaches a new
// process high, and performs one reclaim per uninterrupted data-idle streak.
//
// It never holds the lifecycle gate lock while sampling, profiling or
// reclaiming: each gate check is a short read, then the lock is released. It never
// touches request admission, persistence or the 1 Hz routing snapshot.
package memorywatch

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"
)

// Fixed scheduling bounds. They are not configuration.
const (
	sampleInterval = 5 * time.Minute
	idleAfter      = 2 * time.Minute
	checkInterval  = time.Second
	// reclaimTimeout bounds one reclaim's SQLite work. Token expiry itself is
	// memory-only; the bound exists so a busy writer pool cannot hold shutdown
	// or the next tick indefinitely.
	reclaimTimeout = 5 * time.Second
	// reclaimAdmissionPoll bounds how long pending DB work may run after a new
	// data request invalidates the idle streak. It uses a short ticker that only
	// reads the gate's in-memory idle projection; it never holds Gate.mu while
	// waiting or working.
	reclaimAdmissionPoll = 50 * time.Millisecond
)

// GoMemory is the sampled runtime/metrics projection. Total is explicitly
// /memory/classes/total:bytes, not heap objects alone.
type GoMemory struct {
	HeapObjects  uint64
	HeapFree     uint64
	HeapReleased uint64
	Stacks       uint64
	Total        uint64
	GCGoal       uint64
	GCCycles     uint64
}

// ProcessMemory is one process-level observation. Each value has an explicit
// availability bit: an unreadable metric is omitted from the log, never
// reported as zero.
type ProcessMemory struct {
	RSS                int64
	RSSAvailable       bool
	Footprint          int64
	FootprintAvailable bool
}

// PrivacyMemory is the fixed privacy-accounting projection. No session, value,
// replacement, request body or path can appear here.
type PrivacyMemory struct {
	DetailRecords   int
	DetailSnips     int
	DetailBodies    int
	DetailBytes     int64
	DetailAvailable bool

	SessionIdleBytes   int64
	SessionActiveBytes int64
	SessionAvailable   bool

	DetectionCacheEntries int
	DetectionCacheBytes   int64
	// Detection cache hit/miss/eviction totals are cumulative for each cache's
	// lifetime. They sum both Go and optional ORT Guard engines when present;
	// see pii.DetectionStats for scope and reset semantics.
	DetectionCacheHits      uint64
	DetectionCacheMisses    uint64
	DetectionCacheEvictions uint64
	DetectionCacheAvailable bool

	GuardAvailable   bool
	GuardModelLoaded bool
}

// Stats is one complete memory observation.
//
// SQLite's global used/high-water counters are deliberately absent: the pinned
// modernc.org/sqlite build disables SQLITE_MEMSTATUS, so those counters are not
// available. No zero is fabricated and process-global accounting is not enabled
// just to populate this diagnostic line. The process-level footprint and the Go
// memory classes remain the observation basis for SQLite's contribution.
type Stats struct {
	Go      GoMemory
	Process ProcessMemory
	Privacy PrivacyMemory
}

// IdleState is the lifecycle gate's data-idle projection taken without holding
// its lock afterwards. Since is the instant data leases most recently reached
// zero; Epoch identifies that uninterrupted streak.
type IdleState struct {
	Since  time.Time
	Epoch  uint64
	Active int64
	Ready  bool
}

// Deps binds the instance whose memory is observed. Sample, Idle and Reclaim
// are required; Logger may be nil in tests, and every remaining seam has a
// production default.
type Deps struct {
	Logger   *slog.Logger
	Now      func() time.Time
	StateDir string
	Sample   func() Stats
	Idle     func() IdleState
	// Reclaim performs the non-GC parts of one idle reclaim: the existing
	// token-store TTL cleanup and SQLite cache release. The idle guard must be
	// checked again at each phase start, including after waiting on the TTL lock.
	Reclaim func(ctx context.Context, stillIdle func() bool) error
}

// Watcher owns the background sampler/reclaimer. Start/Stop are single-use.
type Watcher struct {
	logger   *slog.Logger
	now      func() time.Time
	sampleFn func() Stats
	idle     func() IdleState
	reclaim  func(context.Context, func() bool) error
	freeOS   func()

	profiler *heapProfiler

	startOnce sync.Once
	stopOnce  sync.Once
	stop      chan struct{}
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc

	mu          sync.Mutex
	started     bool
	lastSample  time.Time
	lastReclaim uint64
	reclaimed   bool
}

// New builds one watcher. It allocates no goroutine and performs no observation.
func New(deps Deps) *Watcher {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	logsDir := ""
	if deps.StateDir != "" {
		logsDir = filepath.Join(deps.StateDir, "logs")
	}
	w := &Watcher{
		logger:   deps.Logger,
		now:      now,
		sampleFn: deps.Sample,
		idle:     deps.Idle,
		reclaim:  deps.Reclaim,
		freeOS:   defaultFreeOS,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		profiler: newHeapProfiler(now, logsDir),
	}
	return w
}

// Start begins the single background loop. A nil or already-started watcher
// stays inert.
func (w *Watcher) Start(ctx context.Context) {
	if w == nil {
		return
	}
	w.startOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		runCtx, cancel := context.WithCancel(ctx)
		w.mu.Lock()
		w.started = true
		w.ctx = runCtx
		w.cancel = cancel
		w.lastSample = w.now()
		w.mu.Unlock()
		go w.run(runCtx)
	})
}

// Stop requests the loop and any in-flight reclaim to end.
func (w *Watcher) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		close(w.stop)
		w.mu.Lock()
		cancel := w.cancel
		w.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
}

// StopAndWait stops the loop and joins it. It is safe before Start and after a
// previous call.
func (w *Watcher) StopAndWait() {
	if w == nil {
		return
	}
	w.Stop()
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if !started {
		return
	}
	<-w.done
}

func (w *Watcher) run(ctx context.Context) {
	defer close(w.done)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		case <-ticker.C:
			w.tick(w.now())
		}
	}
}

// tick is the single scheduling decision. It samples at the fixed 5-minute
// cadence and considers one reclaim for the current data-idle streak.
func (w *Watcher) tick(now time.Time) {
	if w.sampleFn == nil {
		return
	}
	w.mu.Lock()
	due := now.Sub(w.lastSample) >= sampleInterval
	if due {
		w.lastSample = now
	}
	w.mu.Unlock()
	if due {
		w.sample(now, true)
	}
	w.maybeReclaim(now)
}

func (w *Watcher) sample(now time.Time, periodic bool) Stats {
	stats := w.sampleFn()
	w.log(stats)
	if periodic && w.profiler != nil {
		w.profiler.consider(stats.Go.Total, now, false, w.warn)
	}
	return stats
}

func (w *Watcher) log(stats Stats) {
	if w.logger == nil {
		return
	}
	args := []any{
		"go_heap_objects_bytes", stats.Go.HeapObjects,
		"go_heap_free_bytes", stats.Go.HeapFree,
		"go_heap_released_bytes", stats.Go.HeapReleased,
		"go_stack_bytes", stats.Go.Stacks,
		"go_total_bytes", stats.Go.Total,
		"go_gc_goal_bytes", stats.Go.GCGoal,
		"go_gc_cycles", stats.Go.GCCycles,
	}
	if stats.Process.RSSAvailable {
		args = append(args, "process_rss_bytes", stats.Process.RSS)
	}
	if stats.Process.FootprintAvailable {
		args = append(args, "process_footprint_bytes", stats.Process.Footprint)
	}
	if stats.Privacy.DetailAvailable {
		args = append(args,
			"privacy_detail_records", stats.Privacy.DetailRecords,
			"privacy_detail_snips", stats.Privacy.DetailSnips,
			"privacy_detail_bodies", stats.Privacy.DetailBodies,
			"privacy_detail_bytes", stats.Privacy.DetailBytes,
		)
	}
	if stats.Privacy.SessionAvailable {
		args = append(args,
			"privacy_session_idle_bytes", stats.Privacy.SessionIdleBytes,
			"privacy_session_active_bytes", stats.Privacy.SessionActiveBytes,
		)
	}
	if stats.Privacy.DetectionCacheAvailable {
		args = append(args,
			"privacy_detection_cache_entries", stats.Privacy.DetectionCacheEntries,
			"privacy_detection_cache_bytes", stats.Privacy.DetectionCacheBytes,
			"privacy_detection_cache_hits", stats.Privacy.DetectionCacheHits,
			"privacy_detection_cache_misses", stats.Privacy.DetectionCacheMisses,
			"privacy_detection_cache_evictions", stats.Privacy.DetectionCacheEvictions,
		)
	}
	if stats.Privacy.GuardAvailable {
		loaded := int64(0)
		if stats.Privacy.GuardModelLoaded {
			loaded = 1
		}
		args = append(args, "guard_model_loaded", loaded)
	}
	w.logger.Info("memory_stats", args...)
}

// maybeReclaim performs at most one reclaim for one uninterrupted data-idle
// streak. A request admitted after the zero crossing raises the gate epoch and
// starts a fresh two-minute window. Expensive prep and pending DB work are
// revalidated against that exact epoch before the next phase; pending DB work
// is canceled when polling detects an invalidated streak, and FreeOSMemory
// runs only when the epoch is still idle immediately before it.
func (w *Watcher) maybeReclaim(now time.Time) {
	if w.idle == nil || w.reclaim == nil {
		return
	}
	state := w.idle()
	if !state.Ready || state.Active != 0 || state.Since.IsZero() {
		return
	}
	if now.Sub(state.Since) < idleAfter {
		return
	}
	w.mu.Lock()
	if w.reclaimed && w.lastReclaim == state.Epoch {
		w.mu.Unlock()
		return
	}
	w.reclaimed = true
	w.lastReclaim = state.Epoch
	ctx := w.ctx
	w.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	// Before: one pre-reclaim sample and one best-effort profile attempt
	// (interval-limited). Neither holds the gate lock. Revalidate after each
	// expensive step so a request admitted meanwhile ends this attempt before
	// any database work or forced GC.
	pre := w.sample(now, false)
	if !w.sameIdleStreak(state.Epoch) || ctx.Err() != nil {
		return
	}
	if w.profiler != nil {
		w.profiler.consider(pre.Go.Total, now, true, w.warn)
	}
	if !w.sameIdleStreak(state.Epoch) {
		return
	}

	completed, err := w.reclaimWhileIdle(ctx, state.Epoch)
	if !completed {
		return
	}
	if err != nil {
		w.warn("reclaim")
	}
	// Revalidate immediately before forcing a full GC: a request admitted while
	// the database work was pending must not get a stop-the-world pause for a
	// reclaim that no longer belongs to the current idle streak.
	if !w.sameIdleStreak(state.Epoch) || ctx.Err() != nil {
		return
	}
	w.freeOS()
	// After: a second complete sample so the delta is attributable.
	w.sample(w.now(), false)
}

// sameIdleStreak reports whether the gate is still on the same uninterrupted
// data-idle epoch. The read is the same short projection used to trigger the
// attempt and is never held across reclaim work.
func (w *Watcher) sameIdleStreak(epoch uint64) bool {
	if w.idle == nil {
		return false
	}
	state := w.idle()
	return state.Ready && state.Active == 0 && !state.Since.IsZero() && state.Epoch == epoch
}

// reclaimWhileIdle runs the non-GC reclaim callback without holding the gate
// and watches the idle epoch at a bounded cadence. A data admission cancels the
// callback context so pending SQLite work releases its single borrowed
// connection instead of delaying request or snapshot work. The callback is
// joined before this method returns in every path.
func (w *Watcher) reclaimWhileIdle(parent context.Context, epoch uint64) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, reclaimTimeout)
	defer cancel()
	stillIdle := func() bool { return w.sameIdleStreak(epoch) }
	result := make(chan error, 1)
	go func() {
		// An admission may have happened after the scheduler's last check.
		if !stillIdle() || ctx.Err() != nil {
			result <- ctx.Err()
			return
		}
		result <- w.reclaim(ctx, stillIdle)
	}()
	ticker := time.NewTicker(reclaimAdmissionPoll)
	defer ticker.Stop()
	for {
		select {
		case err := <-result:
			return stillIdle() && parent.Err() == nil, err
		case <-ctx.Done():
			cancel()
			<-result
			if !stillIdle() || parent.Err() != nil {
				return false, nil
			}
			// The DB work hit its own bound while the streak is still idle.
			// FreeOSMemory remains useful; report the timeout as a failed stage.
			return true, ctx.Err()
		case <-ticker.C:
			if stillIdle() {
				continue
			}
			cancel()
			<-result
			return false, nil
		}
	}
}

func (w *Watcher) warn(stage string) {
	if w.logger == nil {
		return
	}
	w.logger.Warn("memory_reclaim_failed", "stage", stage)
}
