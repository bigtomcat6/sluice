package guard

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
)

// maxCoreLimit is the largest effective budget any mode can get. It is the
// upper bound measured on the M5 Max: 16 readers were slower than 12.
const maxCoreLimit = 12

// Cores is how many cores the model reads on at most under the selected mode:
// every core but two (kept between 1 and maxCoreLimit) for "all", or the
// machine's efficiency cores for "efficiency". A Mode change takes effect for
// windows admitted afterwards; windows already reading keep the budget they
// acquired. The core pool, scratch-pool bound and the caller's call budget are
// all sized from this one value.
func Cores() int { return corePool.currentLimit() }

// coresAtStart is the "all" limit for the life of the process: the GOMAXPROCS
// in effect when the package initialized. The live runtime value never changes
// it, so a mode toggle returns to the same all-core budget.
var coresAtStart = clampCores(runtime.GOMAXPROCS(0))

// clampCores is the all-core rule, separated so its bounds are tested without
// changing the process's GOMAXPROCS.
func clampCores(gomaxprocs int) int { return max(1, min(maxCoreLimit, gomaxprocs-2)) }

// coreMode is the effective detection mode. Efficiency is only ever current
// when the machine reports an Efficiency perflevel; an unsupported machine
// settings value falls back to all.
type coreMode uint32

const (
	coreModeAll coreMode = iota
	coreModeEfficiency
)

// efficiencyCores is the machine's Efficiency-perflevel logical CPU count,
// or zero when it has none. It is hardware, never a setting.
var efficiencyCores = detectEfficiencyCores()

// EfficiencyCores is how many efficiency cores the machine has, 0 when it has
// no named "Efficiency" perflevel. Only darwin/arm64 can report a non-zero
// value.
func EfficiencyCores() int { return efficiencyCores }

// effectiveCoreMode is the mode a newly admitted window snapshots.
func effectiveCoreMode() coreMode {
	mode, _, _ := corePool.admitWindow(0, 0)
	return mode
}

// admitWindow is the effective start of a window. A reservation is provisional
// until it is validated under the same lock that publishes the mode and limit.
// Windows with their own resources only need the mode/limit snapshot.
func (p *coreBudget) admitWindow(held int, generation uint64) (coreMode, int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode, p.limit, held == 0 || (generation == p.generation && p.held <= p.limit)
}

// SetCoreMode selects "efficiency" or "all" detection. Any other value and an
// unsupported "efficiency" run all cores. The mode snapshot and the pool limit
// are both updated here; windows already running are unaffected, while the new
// limit immediately governs every later admission, including scratch retention.
func SetCoreMode(mode string) {
	next := coreModeAll
	if mode == "efficiency" && EfficiencyCores() > 0 {
		next = coreModeEfficiency
	}
	limit := modeLimit(next)
	corePool.mu.Lock()
	corePool.mode = next
	corePool.setLimitLocked(limit)
	corePool.mu.Unlock()
	scratchFree.trim(limit)
}

// modeLimit is the shared budget of one mode. Efficiency uses the perflevel's
// own logical CPU count (still capped by the measured upper bound), not the
// all-core reserve: the user chose the efficiency cores, not a smaller slice of
// the performance ones.
func modeLimit(mode coreMode) int {
	if mode == coreModeEfficiency {
		return max(1, min(maxCoreLimit, EfficiencyCores()))
	}
	return coresAtStart
}

// efficiencyCoresFrom finds the logical CPU count of the perflevel named
// "Efficiency". It never assumes an order: some machines' level 0 is
// "Performance" and level 1 "Efficiency"; others have no such level at all.
func efficiencyCoresFrom(nperf func(string) (uint32, error), name func(string) (string, error)) int {
	n, err := nperf("hw.nperflevels")
	if err != nil || n == 0 || n > 32 {
		return 0
	}
	for i := 0; i < int(n); i++ {
		raw, err := name(fmt.Sprintf("hw.perflevel%d.name", i))
		if err != nil || !strings.EqualFold(strings.TrimSpace(strings.TrimRight(raw, "\x00")), "Efficiency") {
			continue
		}
		cpus, err := nperf(fmt.Sprintf("hw.perflevel%d.logicalcpu", i))
		if err != nil || cpus == 0 || cpus > 1<<16 {
			return 0
		}
		return int(cpus)
	}
	return 0
}

// coreBudget is the shared Go core pool. held is the number of permits owned
// by in-process windows and out-of-process reservations together; limit can
// change at runtime. changed is closed whenever held drops or limit grows, so
// waiters re-check without polling.
type coreBudget struct {
	mu         sync.Mutex
	mode       coreMode
	limit      int
	held       int
	generation uint64 // invalidates provisional grants whenever the limit changes
	waiters    int
	changed    chan struct{}
}

func newCoreBudget(limit int) *coreBudget {
	return &coreBudget{limit: max(1, limit), changed: make(chan struct{})}
}

func (p *coreBudget) currentLimit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

// setLimitLocked makes limit current. Growing wakes every waiter; shrinking needs no
// wake because held already makes the new limit the tighter bound.
func (p *coreBudget) setLimitLocked(limit int) {
	old := p.limit
	if limit != old {
		p.limit = limit
		p.generation++
	}
	if limit > old {
		p.wakeLocked()
	}
}

func (p *coreBudget) wakeLocked() {
	if p.waiters == 0 {
		return
	}
	p.waiters = 0
	close(p.changed)
	p.changed = make(chan struct{})
}

// tryTake takes one free permit without waiting.
func (p *coreBudget) tryTake() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held >= p.limit {
		return false
	}
	p.held++
	return true
}

func (p *coreBudget) reserveWindow(stop <-chan struct{}, workers int) (int, uint64) {
	return p.reserve(stop, func(limit int) int { return max(1, limit/workers) })
}

// takeUntil waits for one permit, giving up when stop closes.
func (p *coreBudget) takeUntil(stop <-chan struct{}) bool {
	held, _ := p.reserve(stop, func(int) int { return 1 })
	return held != 0
}

// reserve waits for the first permit, then grants up to want(limit) from the
// same limit snapshot without waiting for more.
func (p *coreBudget) reserve(stop <-chan struct{}, want func(int) int) (int, uint64) {
	p.mu.Lock()
	for {
		select {
		case <-stop:
			p.mu.Unlock()
			return 0, 0
		default:
		}
		if p.held < p.limit {
			held, generation := min(p.limit-p.held, want(p.limit)), p.generation
			p.held += held
			p.mu.Unlock()
			return held, generation
		}
		changed := p.changed
		p.waiters++
		p.mu.Unlock()
		select {
		case <-stop:
			return 0, 0
		case <-changed:
		}
		p.mu.Lock()
	}
}

// release returns n permits and wakes waiters.
func (p *coreBudget) release(n int) {
	if n <= 0 {
		return
	}
	p.mu.Lock()
	if n > p.held {
		n = p.held
	}
	p.held -= n
	p.wakeLocked()
	p.mu.Unlock()
}

// heldCount reports the permits in use, for tests and diagnostics.
func (p *coreBudget) heldCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held
}

// corePool is the package's shared budget, replaced only by tests.
var corePool = newCoreBudget(coresAtStart)

func give(n int) { corePool.release(n) }

// orTAcquire serializes out-of-process reservations. Two such reservations must
// never each hold part of the budget while waiting for the rest: that could
// deadlock. In-process windows never wait while holding, so a partial
// reservation can only block them until it finishes, never deadlock with them.
// It is a one-slot channel rather than a mutex so waiting for the reservation
// itself remains cancellation-aware.
var orTAcquire = make(chan struct{}, 1)

// CoreLease is one out-of-process engine's reservation of the shared pool. It
// is sized once, when the engine is launched, and holds exactly that many
// permits until Release: an engine's thread count is fixed for its session, so
// shrinking the reservation before it is reaped would under-count the CPU it
// still uses.
type CoreLease struct {
	mu       sync.Mutex
	pool     *coreBudget
	held     int
	released bool
}

// AcquireCores reserves n of the shared model cores for an out-of-process
// engine. It acquires all n or none, waits cancellation-aware, and returns a
// lease. A failed or canceled acquisition releases every slot it already took.
// A lease's Release is idempotent.
func AcquireCores(ctx context.Context, n int) (*CoreLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if n <= 0 {
		return &CoreLease{pool: corePool}, nil
	}
	n = min(n, Cores())
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case orTAcquire <- struct{}{}:
		defer func() { <-orTAcquire }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	held := 0
	var deadline time.Time
	hasDeadline := false
	if d, ok := ctx.Deadline(); ok {
		deadline, hasDeadline = d, true
	}
	for held < n {
		if hasDeadline && !time.Now().Before(deadline) {
			give(held)
			return nil, context.DeadlineExceeded
		}
		if !corePool.takeUntil(ctx.Done()) {
			give(held)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}
		held++
	}
	return &CoreLease{pool: corePool, held: held}, nil
}

// AcquireCoresUpTo reserves at least one and at most n of the shared model
// cores for an out-of-process engine. It waits only for the first permit, then
// tops up without waiting to n or the current limit, whichever is smaller; the
// returned lease's Held is the exact grant the caller must launch with. A target
// above a limit that shrank during the wait therefore never blocks forever.
func AcquireCoresUpTo(ctx context.Context, n int) (*CoreLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if n <= 0 {
		return &CoreLease{pool: corePool}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	select {
	case orTAcquire <- struct{}{}:
		defer func() { <-orTAcquire }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	held, _ := corePool.reserve(ctx.Done(), func(int) int { return n })
	if held == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		give(held)
		return nil, context.DeadlineExceeded
	}
	return &CoreLease{pool: corePool, held: held}, nil
}

// Held reports the permits the lease currently owns.
func (l *CoreLease) Held() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held
}

// Release returns every permit the lease still holds.
func (l *CoreLease) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return
	}
	l.released = true
	n := l.held
	l.held = 0
	l.mu.Unlock()
	l.pool.release(n)
}

// ClampThreads is the effective intra-op thread count for the optional
// out-of-process engine: zero means the default 2, at most 4, and never more
// than this package's current core budget.
func ClampThreads(n int) int {
	if n <= 0 {
		n = 2
	}
	n = max(1, min(4, n))
	return min(n, Cores())
}
