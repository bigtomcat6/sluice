package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"sluice/internal/config"
)

// Fixed A14 resource limits. They are aliases of the single T02 owner so the
// gateway cannot silently drift from the configuration contract.
const (
	MaxConcurrentRequests     = config.MaxConcurrentRequests
	MaxQueuedRequests         = config.MaxQueuedRequests
	QueueWaitTimeout          = config.QueueWaitTimeout
	MaxSSEEventBytes          = config.MaxSSEEventBytes
	MaxNonStreamResponseBytes = config.MaxNonStreamResponseBytes
)

// Queue admission outcomes. A caller that cannot acquire a slot immediately may
// wait, but the wait and the queue are both bounded.
var (
	ErrQueueFull        = errors.New("gateway: the concurrency queue is full")
	ErrQueueWaitTimeout = errors.New("gateway: the concurrency queue wait timed out")
	ErrQueueDraining    = errors.New("gateway: the concurrency queue is draining")
)

// StreamCopyBufferBytes is the fixed per-stream transfer copy buffer. It never
// grows with the total response size, so a long stream keeps constant memory.
const StreamCopyBufferBytes = 64 << 10

// MaxRequestIDBytes bounds the local request ID T09 supplies to Relay. It is
// echoed into sanitized pre-commit error bodies, so an unbounded value would be
// an unbounded write.
const MaxRequestIDBytes = 128

// Downstream write and stream lifetime bounds. Nobody may impose a short global
// server WriteTimeout; these are per-write deadlines plus request-scoped timers.
const (
	WriteTimeout = 30 * time.Second
	IdleTimeout  = 180 * time.Second
	TotalTimeout = 60 * time.Minute
)

// ResponseHeaderAllowlist is the small safe set of upstream response headers
// copied downstream. Credentials, cookies, hop-by-hop headers and every other
// upstream value are never exposed.
var ResponseHeaderAllowlist = []string{"Content-Type", "Retry-After"}

// relayTimeouts groups the three bounds so tests can exercise timeout paths
// without waiting for the production durations. Production always builds it
// from the constants above via defaultRelayTimeouts; nothing mutable is global.
type relayTimeouts struct {
	write time.Duration
	idle  time.Duration
	total time.Duration
}

func defaultRelayTimeouts() relayTimeouts {
	return relayTimeouts{write: WriteTimeout, idle: IdleTimeout, total: TotalTimeout}
}

// queueWaiter is one registered wait. Its grant channel has capacity one so a
// release can hand over the slot under the limiter mutex without blocking.
// Exactly one grant is ever sent. The waiter's state changes under the same
// mutex as release, so cancellation or drain racing a grant either receives the
// slot or refunds it; no slot is stranded.
type queueWaiter struct {
	grant   chan struct{}
	queued  bool
	granted bool
}

// Limiter is a fixed-capacity slot counter with a bounded wait queue. A caller
// that cannot acquire a slot immediately may wait until a slot is released, the
// client context ends, drain begins, or the fixed wait bound expires. The
// request handler itself blocks in one select, so a wait adds no goroutine.
// Order is roughly FIFO; strict fairness is not promised.
type Limiter struct {
	mu       sync.Mutex
	max      int
	inFlight int
	queue    []*queueWaiter
}

// NewLimiter returns a limiter that admits at most max concurrent holders.
func NewLimiter(max int) *Limiter {
	if max <= 0 {
		max = MaxConcurrentRequests
	}
	return &Limiter{max: max}
}

// TryAcquire takes a slot without blocking. It reports false when the limiter
// is full; the caller decides how to reject or wait, it never waits.
func (l *Limiter) TryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight >= l.max {
		return false
	}
	l.inFlight++
	return true
}

// Acquire takes a slot immediately when one is free. Otherwise it registers as
// one of at most MaxQueuedRequests waiters and blocks until a slot is released,
// ctx ends, drain is closed, or wait expires. The returned duration is the
// measured queue wait; an immediate acquisition returns zero. Registration and
// the free-slot check share the release mutex, so a release between the check
// and registration cannot be missed. A slot won while ctx or drain ended is
// refunded, never reported as success.
func (l *Limiter) Acquire(ctx context.Context, drain <-chan struct{}, wait time.Duration) (time.Duration, error) {
	started := time.Now()
	if drainClosed(drain) {
		return 0, ErrQueueDraining
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if wait <= 0 {
		wait = QueueWaitTimeout
	}

	l.mu.Lock()
	if l.inFlight < l.max {
		l.inFlight++
		l.mu.Unlock()
		if err := ctx.Err(); err != nil {
			l.refundOwned()
			return time.Since(started), err
		}
		if drainClosed(drain) {
			l.refundOwned()
			return time.Since(started), ErrQueueDraining
		}
		return 0, nil
	}
	if len(l.queue) >= MaxQueuedRequests {
		l.mu.Unlock()
		if drainClosed(drain) {
			return time.Since(started), ErrQueueDraining
		}
		if err := ctx.Err(); err != nil {
			return time.Since(started), err
		}
		return 0, ErrQueueFull
	}
	waiter := &queueWaiter{grant: make(chan struct{}, 1), queued: true}
	l.queue = append(l.queue, waiter)
	// The wait bound is anchored at registration, so lock or scheduler delay
	// before the timer is armed cannot silently extend it.
	deadline := time.Now().Add(wait)
	l.mu.Unlock()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-waiter.grant:
		// The slot is ours. If cancellation or drain won concurrently, refund it
		// before the caller can dispatch anything. A grant observed only after the
		// fixed bound elapsed is never success, even when the timer was also
		// ready: the two select cases are unordered.
		if drainClosed(drain) {
			l.refund(waiter)
			return time.Since(started), ErrQueueDraining
		}
		if err := ctx.Err(); err != nil {
			l.refund(waiter)
			return time.Since(started), err
		}
		now := time.Now()
		if !now.Before(deadline) {
			l.refund(waiter)
			return now.Sub(started), ErrQueueWaitTimeout
		}
		return now.Sub(started), nil
	case <-ctx.Done():
		l.abandon(waiter)
		return time.Since(started), ctx.Err()
	case <-drain:
		l.abandon(waiter)
		return time.Since(started), ErrQueueDraining
	case <-timer.C:
		l.abandon(waiter)
		return time.Since(started), ErrQueueWaitTimeout
	}
}

func drainClosed(drain <-chan struct{}) bool {
	if drain == nil {
		return false
	}
	select {
	case <-drain:
		return true
	default:
		return false
	}
}

// abandon removes a still-queued waiter. A waiter already granted that lost the
// select race returns its slot to the next waiter or the free pool.
func (l *Limiter) abandon(w *queueWaiter) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.queued {
		l.removeWaiterLocked(w)
		return
	}
	if w.granted {
		l.refundLocked(w)
	}
}

func (l *Limiter) refund(w *queueWaiter) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.granted {
		l.refundLocked(w)
	}
}

// refundOwned returns one immediately acquired slot whose request was cancelled
// or drained before it could use it. The slot transfers directly to the oldest
// waiter under the same mutex; only a slot no waiter claims returns to free
// capacity, so the count never transiently drops below the waiters' ownership.
func (l *Limiter) refundOwned() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.handOffLocked() {
		return
	}
	if l.inFlight <= 0 {
		panic("gateway: Limiter refund without a matching acquisition")
	}
	l.inFlight--
}

func (l *Limiter) refundLocked(w *queueWaiter) {
	w.granted = false
	// The refunded slot transfers directly to the next waiter when one exists
	// and the configured limit still leaves room; otherwise it returns to the
	// free capacity, which may still exceed a lowered bound.
	if l.handOffLocked() {
		return
	}
	if l.inFlight <= 0 {
		panic("gateway: Limiter refund without a matching grant")
	}
	l.inFlight--
}

func (l *Limiter) removeWaiterLocked(w *queueWaiter) {
	for i, candidate := range l.queue {
		if candidate == w {
			copy(l.queue[i:], l.queue[i+1:])
			l.queue[len(l.queue)-1] = nil
			l.queue = l.queue[:len(l.queue)-1]
			break
		}
	}
	w.queued = false
}

// handOffLocked transfers one held slot to the oldest waiter only when the
// current occupancy is within the configured limit. A lowering publication
// leaves excess holders running; their releases reduce occupancy instead of
// granting the excess to a waiter.
func (l *Limiter) handOffLocked() bool {
	if l.inFlight > l.max {
		return false
	}
	return l.grantNextLocked()
}

// grantNextLocked transfers one held slot directly to the oldest waiter. The
// slot count is unchanged because ownership moves without passing through the
// free pool, so a new caller cannot steal a queued waiter's release.
func (l *Limiter) grantNextLocked() bool {
	if len(l.queue) == 0 {
		return false
	}
	w := l.queue[0]
	copy(l.queue, l.queue[1:])
	l.queue[len(l.queue)-1] = nil
	l.queue = l.queue[:len(l.queue)-1]
	w.queued = false
	w.granted = true
	w.grant <- struct{}{}
	return true
}

// Release returns a previously acquired slot. A waiting request receives it
// first; otherwise the free capacity grows.
func (l *Limiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight <= 0 {
		panic("gateway: Limiter.Release called without a matching TryAcquire")
	}
	if l.handOffLocked() {
		return
	}
	l.inFlight--
}

// SetMax replaces the running limit. Raising it grants queued waiters in
// arrival order immediately; lowering it never aborts an active holder and
// simply withholds the excess until releases bring occupancy back under the
// new bound. The queue bound and wait duration never change. A non-positive
// value is ignored so an invalid caller cannot silently open the gate.
func (l *Limiter) SetMax(max int) {
	if l == nil || max <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.max = max
	l.grantLocked()
}

// grantLocked hands free capacity to queued waiters in arrival order while the
// configured limit leaves room. Ownership transfers directly, so in-flight
// never drops below the waiters' claim.
func (l *Limiter) grantLocked() {
	for l.inFlight < l.max && l.grantNextLocked() {
		l.inFlight++
	}
}

// InFlight reports how many slots are currently held.
func (l *Limiter) InFlight() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inFlight
}

// Queued reports how many callers are waiting for a slot. A slot already
// granted is counted as in-flight, not queued.
func (l *Limiter) Queued() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queue)
}
