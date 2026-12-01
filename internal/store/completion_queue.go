package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// completionQueueSize is the fixed bounded capacity of the single completion
// writer channel (A15.2).
const completionQueueSize = 1024

const (
	// completionRetryCapacity bounds waiting non-gating finalization retries
	// independently of the ordinary completion channel. A full retry backlog
	// evicts its oldest waiting item; it never refuses a new completion.
	completionRetryCapacity = 256

	// completionRetryMaxAttempts and completionRetryWindow bound one non-gating
	// finalization retry (20 attempts or 10 minutes, whichever comes first).
	completionRetryMaxAttempts = 20
	completionRetryWindow      = 10 * time.Minute

	// completionRetryInitialDelay is the first retry delay; each failure
	// doubles it up to completionRetryMaxDelay.
	completionRetryInitialDelay = time.Second
	completionRetryMaxDelay     = 30 * time.Second

	// completionRetryGateInterval keeps the existing one-at-a-time cadence for
	// gate-critical retained retries.
	completionRetryGateInterval = 100 * time.Millisecond
)

// CompletionActivity is the completion writer's in-memory activity snapshot.
// Pending counts both queued items and an item the worker has taken but not
// yet terminally handled.
type CompletionActivity struct {
	Pending  int64
	Degraded bool
}

// CompletionCounts is the completion writer's aggregate terminal disposition.
// Pending counts accepted work that has not yet been written or discarded;
// Failed counts failed write attempts (a retried item can fail more than once);
// Discarded counts accepted work that ended without a successful write, plus
// admission drops when the shared channel was full. Per-class counters remain
// internal; shutdown reporting reads these aggregate values for a drain/flush
// baseline.
type CompletionCounts struct {
	Written   int64
	Failed    int64
	Discarded int64
	Pending   int64
}

// completionClass orders work on the single writer. Gate-critical retained
// retries run before ordinary terminal writes; non-gating retries only run when
// neither of those classes is ready.
type completionClass uint8

const (
	completionClassTerminal completionClass = iota
	completionClassGated
	completionClassBackground
	completionClassCount
)

type completionClassCounts struct {
	written   int64
	failed    int64
	discarded int64
	pending   int64
}

// CompletionQueue is the bounded, single-writer terminal-metadata path. The app
// hands completed requests to it and never blocks a response stream on a store
// write: a full queue, a write failure or a shutdown deadline latches telemetry
// degraded for the lifetime of this queue. Only the failed/full item is dropped;
// the worker continues. Shutdown expiry alone cancels remaining writes. Dropped
// legacy requests stay inflight for next-start recovery. Explicit failover
// finalizations may retain bounded metadata-only retry work on this worker;
// one-shot committed finalizations are dropped on failure. A delivered
// same-target success may also use the lower-priority non-gating retry class,
// which never holds a session barrier and is bounded independently. No network
// request is ever retried by the queue.
//
// Store.Close does not own queue lifecycle; the app must Shutdown the queue
// before closing the Store.
type CompletionQueue struct {
	store *Store
	ch    chan Completion

	// ctx/cancel are owned by the queue and passed to every Complete call so a
	// cancellation stops an in-flight write. done is closed once when the worker
	// exits; it is the persistent completion signal (no per-call waiter
	// goroutine is ever spawned).
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once

	// activityMu guards pending and the per-class counters. Activity/Counts
	// take only this lock, so a reader sees a consistent in-memory snapshot
	// without crossing queue admission or a Store write. degraded stays atomic
	// and its callback runs outside the lock.
	activityMu sync.Mutex
	pending    int64
	counts     [completionClassCount]completionClassCounts

	// backgroundMu guards the non-gating retry backlog. It is separate from ch
	// so its bounded backlog can never consume ordinary completion capacity.
	// backgroundActive holds the one item the worker is currently writing, and
	// backgroundWake coalesces admission wakeups without polling.
	backgroundMu     sync.Mutex
	background       []*finalizationWork
	backgroundByID   map[string]*finalizationWork
	backgroundActive map[string]*finalizationWork
	backgroundSeq    int64
	backgroundWake   chan struct{}

	degraded   atomic.Bool
	onDegraded func()
}

// NewCompletionQueue starts the one writer goroutine that drains completions in
// admission order.
func NewCompletionQueue(s *Store, onDegraded ...func()) *CompletionQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &CompletionQueue{
		store:            s,
		ch:               make(chan Completion, completionQueueSize),
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		backgroundByID:   map[string]*finalizationWork{},
		backgroundActive: map[string]*finalizationWork{},
		backgroundWake:   make(chan struct{}, 1),
	}
	if len(onDegraded) > 0 {
		q.onDegraded = onDegraded[0]
	}
	go q.run()
	return q
}

// Activity reports pending and degraded state. Pending includes both queued
// items and the item currently executing in the worker; it is never derived
// from channel length.
func (q *CompletionQueue) Activity() CompletionActivity {
	q.activityMu.Lock()
	defer q.activityMu.Unlock()
	return CompletionActivity{Pending: q.pending, Degraded: q.degraded.Load()}
}

// Counts reports the aggregate written/failed/discarded/pending counters. H's
// shutdown flush takes its baseline and final delta from this single snapshot;
// it never reconstructs per-class work.
func (q *CompletionQueue) Counts() CompletionCounts {
	if q == nil {
		return CompletionCounts{}
	}
	q.activityMu.Lock()
	defer q.activityMu.Unlock()
	counts := CompletionCounts{Pending: q.pending}
	for _, class := range q.counts {
		counts.Written += class.written
		counts.Failed += class.failed
		counts.Discarded += class.discarded
	}
	return counts
}

// addPending counts an item before it becomes visible to the worker, so the
// worker's terminal decrement can never observe a zero baseline.
func (q *CompletionQueue) addPending(class completionClass) {
	q.activityMu.Lock()
	q.pending++
	q.counts[class].pending++
	q.activityMu.Unlock()
}

// settleWritten terminates one counted item with a durable write.
func (q *CompletionQueue) settleWritten(class completionClass) {
	q.activityMu.Lock()
	q.pending--
	q.counts[class].pending--
	q.counts[class].written++
	q.activityMu.Unlock()
}

// settleDiscarded terminates one counted item without a durable write.
func (q *CompletionQueue) settleDiscarded(class completionClass) {
	q.activityMu.Lock()
	q.pending--
	q.counts[class].pending--
	q.counts[class].discarded++
	q.activityMu.Unlock()
}

// noteFailed records one failed write attempt without terminating the item.
func (q *CompletionQueue) noteFailed(class completionClass) {
	q.activityMu.Lock()
	q.counts[class].failed++
	q.activityMu.Unlock()
}

// abandonWork settles one accepted item that will not be written again.
func (q *CompletionQueue) abandonWork(work *finalizationWork) {
	work.discard()
	q.settleDiscarded(work.class)
}

// abandonCompletion settles one accepted item the worker will not execute.
func (q *CompletionQueue) abandonCompletion(c Completion) {
	if c.retry != nil {
		q.abandonWork(c.retry)
		return
	}
	q.settleDiscarded(completionClassTerminal)
}

// abandonQueued settles queued items the worker will not execute after cancellation.
func (q *CompletionQueue) abandonQueued() {
	for {
		select {
		case c, ok := <-q.ch:
			if !ok {
				return
			}
			q.abandonCompletion(c)
		default:
			return
		}
	}
}

// Enqueue admits one terminal completion without blocking. It returns
// store_telemetry_unavailable only when full or shut down. A full queue drops
// this item, without stopping the worker or gating future admission.
func (q *CompletionQueue) Enqueue(c Completion) error {
	// A retained gated item keeps that class for admission and drop accounting;
	// the worker settles it under the same class.
	class := completionClassTerminal
	if c.retry != nil {
		class = c.retry.class
	}
	q.mu.RLock()
	if q.closed {
		q.mu.RUnlock()
		return storeErr(CodeTelemetryUnavailable, "completion queue is shut down")
	}
	q.addPending(class)
	// The queue owns the value it later writes: detach the caller's observation
	// pointers so a reused or mutated value cannot change this item in flight.
	c.DispatchStarted = cloneBoolPtr(c.DispatchStarted)
	c.FirstTextAtMS = cloneInt64Ptr(c.FirstTextAtMS)
	c.AnswerGenerationMS = cloneInt64Ptr(c.AnswerGenerationMS)
	c.Usage.ReasoningTokens = cloneInt64Ptr(c.Usage.ReasoningTokens)
	c.ResponseModel = c.ResponseModel.Clone()
	select {
	case q.ch <- c:
		q.mu.RUnlock()
		return nil
	default:
		// Settle and latch while admission still excludes Shutdown, so its
		// final snapshot never misses this drop; the callback runs unlocked.
		latched := q.latchDegraded()
		q.settleDiscarded(class)
		q.mu.RUnlock()
		if latched {
			q.notifyDegraded()
		}
		return storeErr(CodeTelemetryUnavailable, "completion queue is full")
	}
}

// latchDegraded records the lifetime degraded flag without running the external
// callback, so admission can latch it while still holding its locks.
func (q *CompletionQueue) latchDegraded() bool {
	return q.degraded.CompareAndSwap(false, true)
}

// degrade latches degraded and publishes the callback outside queue locks.
func (q *CompletionQueue) degrade() {
	if q.latchDegraded() {
		q.notifyDegraded()
	}
}

func (q *CompletionQueue) notifyDegraded() {
	if q.onDegraded != nil {
		q.onDegraded()
	}
}

// TelemetryDegraded reports the latched degraded state. It is race-safe and
// stays true for this queue's lifetime; a fresh process/queue after a
// successful startup recovery starts clean.
func (q *CompletionQueue) TelemetryDegraded() bool { return q.degraded.Load() }

// Shutdown stops admission, lets the worker drain if it can, and returns when
// the worker has exited or the caller's context is done. Context expiry
// marks the queue degraded, cancels the worker and
// returns a stable error; Shutdown never hangs. The persistent done channel
// means repeated calls are bounded and spawn no extra goroutine. It is safe to
// call concurrently with Enqueue and more than once.
func (q *CompletionQueue) Shutdown(ctx context.Context) error {
	if q == nil {
		return nil
	}
	q.closeOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		close(q.ch)
		q.mu.Unlock()
	})

	// Fast path: if the worker has already stopped, its result is final. This
	// must be checked before a bare select, because a select between two ready
	// channels (done and an already-cancelled ctx) chooses pseudorandomly and
	// could falsely latch a timeout on a cleanly stopped queue.
	select {
	case <-q.done:
		return q.stoppedResult()
	default:
	}

	select {
	case <-q.done:
		return q.stoppedResult()
	case <-ctx.Done():
		// Recheck the worker before latching a timeout: it may have stopped
		// between the first check and the deadline firing.
		select {
		case <-q.done:
			return q.stoppedResult()
		default:
		}
		q.degrade()
		q.cancel()
		return storeErr(CodeShutdownTimeout, "completion queue shutdown deadline exceeded")
	}
}

// stoppedResult is the deterministic result of an already-stopped worker: a
// queue that latched degraded always reports degraded, a cleanly drained queue
// always reports success, regardless of the caller's context.
func (q *CompletionQueue) stoppedResult() error {
	if q.degraded.Load() {
		return storeErr(CodeTelemetryDegraded, "completion telemetry is degraded")
	}
	return nil
}

// run is the single writer. Write failure discards just that item. Shutdown
// drains all possible writes even after degradation, or cancels on expiry.
// finalizationWork carries one metadata-only write closure. It shares the
// single worker; only a gate-critical retained barrier retries at the ordinary
// cadence, while the background class has its own bounded schedule.
type finalizationWork struct {
	id        string
	write     func(context.Context) error
	class     completionClass
	onDiscard func()

	// Background-only ordering and retry budget.
	seq           int64
	attempts      int
	admittedAt    time.Time
	nextAttemptAt time.Time
}

func (work *finalizationWork) discard() {
	if work.onDiscard != nil {
		work.onDiscard()
	}
}

// retryDeadline is the absolute end of the 10-minute budget from admission.
func (work *finalizationWork) retryDeadline() time.Time {
	return work.admittedAt.Add(completionRetryWindow)
}

// onDiscard settles caller-owned barriers when accepted work cannot run or retry.
// Rejected admission is still owned by the caller; duplicate IDs share one job.
func (q *CompletionQueue) EnqueueFinalization(id string, write func(context.Context) error, onDiscard ...func()) error {
	return q.enqueueFinalization(finalizationWork{id: id, write: write, class: completionClassGated}, onDiscard)
}

// EnqueueFinalizationOnce runs one metadata-only terminal write. A failure is
// discarded exactly like a failed ordinary completion, so an already delivered
// response is never re-finalized after a transient store outage.
func (q *CompletionQueue) EnqueueFinalizationOnce(id string, write func(context.Context) error, onDiscard ...func()) error {
	return q.enqueueFinalization(finalizationWork{id: id, write: write, class: completionClassTerminal}, onDiscard)
}

// EnqueueFinalizationRetry admits one metadata-only terminal write that must
// never hold a session barrier. It retries only after gate-critical retained
// work and ordinary terminal writes, in its own bounded backlog, with
// 1s/2s/4s...30s backoff and a 20-attempt/10-minute budget from admission.
// A logical terminal conflict or budget exhaustion discards just this item and
// counts it; it never marks a session pending or replays an upstream request.
// onDiscard is called exactly once when the item ends without a successful write.
//
// The write closure must preserve a durable terminal-conflict code (a possibly
// wrapped *store.Error with CodeCompletionConflict, CodeRequestNotFound,
// CodeCompletionInvalid or CodeInvalidInput); translating it into a generic
// error makes the conflict look retryable.
func (q *CompletionQueue) EnqueueFinalizationRetry(id string, write func(context.Context) error, onDiscard ...func()) error {
	return q.enqueueFinalizationRetry(finalizationWork{id: id, write: write, class: completionClassBackground}, onDiscard)
}

func (q *CompletionQueue) enqueueFinalization(work finalizationWork, onDiscard []func()) error {
	if !validHex(work.id, 32) || work.write == nil {
		return storeErr(CodeInvalidInput, "finalization work invalid")
	}
	if len(onDiscard) > 0 {
		work.onDiscard = onDiscard[0]
	}
	return q.Enqueue(Completion{retry: &work})
}

// enqueueFinalizationRetry uses the dedicated bounded backlog, never the shared
// completion channel: retry pressure cannot make a new ordinary completion
// fail as "queue full".
func (q *CompletionQueue) enqueueFinalizationRetry(work finalizationWork, onDiscard []func()) error {
	if !validHex(work.id, 32) || work.write == nil {
		return storeErr(CodeInvalidInput, "finalization work invalid")
	}
	if len(onDiscard) > 0 {
		work.onDiscard = onDiscard[0]
	}
	q.mu.RLock()
	if q.closed {
		q.mu.RUnlock()
		return storeErr(CodeTelemetryUnavailable, "completion queue is shut down")
	}
	q.addPending(work.class)
	var evicted *finalizationWork
	latched := false
	admitted := true
	q.backgroundMu.Lock()
	if q.backgroundByID[work.id] != nil || q.backgroundActive[work.id] != nil {
		// The live item owns this ID; a duplicate must not settle its callback.
		admitted = false
		q.settleDiscarded(work.class)
	} else {
		if len(q.background)+len(q.backgroundActive) >= completionRetryCapacity {
			if oldest := q.oldestBackgroundLocked(); oldest != nil {
				q.removeBackgroundLocked(oldest)
				evicted = oldest
				// The evicted item is already invisible to the worker, so its
				// terminal accounting and the degraded latch must land before
				// admission releases Shutdown. Only its caller callback waits
				// for the unlock.
				q.settleDiscarded(evicted.class)
				latched = q.latchDegraded()
			}
		}
		if len(q.background)+len(q.backgroundActive) >= completionRetryCapacity {
			admitted = false
			q.settleDiscarded(work.class)
		} else {
			q.backgroundSeq++
			work.seq = q.backgroundSeq
			work.admittedAt = time.Now()
			work.nextAttemptAt = work.admittedAt
			item := &work
			q.background = append(q.background, item)
			q.backgroundByID[work.id] = item
		}
	}
	q.backgroundMu.Unlock()
	q.mu.RUnlock()

	if latched {
		q.notifyDegraded()
	}
	if evicted != nil {
		evicted.discard()
	}
	if !admitted {
		return nil
	}
	q.wakeBackground()
	return nil
}

func (q *CompletionQueue) wakeBackground() {
	select {
	case q.backgroundWake <- struct{}{}:
	default:
	}
}

func (q *CompletionQueue) oldestBackgroundLocked() *finalizationWork {
	var oldest *finalizationWork
	for _, work := range q.background {
		if oldest == nil || work.seq < oldest.seq {
			oldest = work
		}
	}
	return oldest
}

func (q *CompletionQueue) removeBackgroundLocked(work *finalizationWork) {
	for i, item := range q.background {
		if item != work {
			continue
		}
		copy(q.background[i:], q.background[i+1:])
		q.background[len(q.background)-1] = nil
		q.background = q.background[:len(q.background)-1]
		delete(q.backgroundByID, work.id)
		return
	}
}

func (q *CompletionQueue) backgroundWaiting() int {
	q.backgroundMu.Lock()
	defer q.backgroundMu.Unlock()
	return len(q.background)
}

// backgroundNext reports the earliest waiting wake, capped by each item's
// actual retry deadline. A zero time means the class is empty, so the worker
// blocks without polling.
func (q *CompletionQueue) backgroundNext() time.Time {
	q.backgroundMu.Lock()
	defer q.backgroundMu.Unlock()
	var next time.Time
	for _, work := range q.background {
		wake := work.nextAttemptAt
		if deadline := work.retryDeadline(); deadline.Before(wake) {
			wake = deadline
		}
		if next.IsZero() || wake.Before(next) {
			next = wake
		}
	}
	return next
}

// expireBackground discards waiting retries whose time budget has elapsed. It
// runs before every write selection, so a steady stream of gated or terminal
// work cannot postpone the 10-minute deadline. The outcome is the same bounded,
// counted discard used when a scheduled attempt finds its budget exhausted.
func (q *CompletionQueue) expireBackground(now time.Time) {
	var expired []*finalizationWork
	q.backgroundMu.Lock()
	if len(q.background) > 0 {
		kept := q.background[:0]
		for _, work := range q.background {
			if completionRetryExhausted(work.attempts, work.admittedAt, now) {
				delete(q.backgroundByID, work.id)
				expired = append(expired, work)
				continue
			}
			kept = append(kept, work)
		}
		q.background = kept
	}
	q.backgroundMu.Unlock()
	for _, work := range expired {
		q.abandonWork(work)
	}
}

// takeBackgroundDue removes one due retry and marks it active, so admission
// capacity and duplicate detection cover a write in flight.
func (q *CompletionQueue) takeBackgroundDue(now time.Time) *finalizationWork {
	q.backgroundMu.Lock()
	defer q.backgroundMu.Unlock()
	var due *finalizationWork
	for _, work := range q.background {
		if work.nextAttemptAt.After(now) {
			continue
		}
		if due == nil || work.nextAttemptAt.Before(due.nextAttemptAt) || (work.nextAttemptAt.Equal(due.nextAttemptAt) && work.seq < due.seq) {
			due = work
		}
	}
	if due == nil {
		return nil
	}
	q.removeBackgroundLocked(due)
	q.backgroundActive[due.id] = due
	return due
}

func (q *CompletionQueue) finishBackgroundActive(work *finalizationWork) {
	q.backgroundMu.Lock()
	if q.backgroundActive[work.id] == work {
		delete(q.backgroundActive, work.id)
	}
	q.backgroundMu.Unlock()
}

func (q *CompletionQueue) requeueBackground(work *finalizationWork) {
	q.backgroundMu.Lock()
	if q.backgroundActive[work.id] == work {
		delete(q.backgroundActive, work.id)
	}
	q.background = append(q.background, work)
	q.backgroundByID[work.id] = work
	q.backgroundMu.Unlock()
}

// runBackground applies the bounded non-gating retry policy. An attempt that
// began inside the 10-minute window may finish, but no new attempt starts after
// it. A failed attempt doubles the delay to a 30s cap; a terminal conflict, an
// exhausted budget or shutdown cancels this item only.
func (q *CompletionQueue) runBackground(work *finalizationWork) {
	now := time.Now()
	if completionRetryExhausted(work.attempts, work.admittedAt, now) {
		q.finishBackgroundActive(work)
		q.abandonWork(work)
		return
	}
	work.attempts++
	if err := work.write(q.ctx); err != nil {
		q.degrade()
		q.noteFailed(completionClassBackground)
		now = time.Now()
		if q.ctx.Err() != nil || terminalFinalizationError(err) || completionRetryExhausted(work.attempts, work.admittedAt, now) {
			q.finishBackgroundActive(work)
			q.abandonWork(work)
			return
		}
		next := now.Add(completionRetryDelay(work.attempts))
		// A 30s backoff started just before the window closes must still wake at
		// the window, not after it; otherwise the item stays pending past 10m.
		// The exhaustion check above guarantees the deadline is still ahead.
		if deadline := work.retryDeadline(); next.After(deadline) {
			next = deadline
		}
		work.nextAttemptAt = next
		q.requeueBackground(work)
		return
	}
	q.finishBackgroundActive(work)
	q.settleWritten(completionClassBackground)
}

func completionRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > 5 {
		shift = 5
	}
	delay := completionRetryInitialDelay << shift
	if delay <= 0 || delay > completionRetryMaxDelay {
		return completionRetryMaxDelay
	}
	return delay
}

func completionRetryExhausted(attempts int, admittedAt, now time.Time) bool {
	return attempts >= completionRetryMaxAttempts || now.Sub(admittedAt) >= completionRetryWindow
}

// terminalFinalizationError is a logical terminal conflict: the same frozen
// metadata can never produce a different durable outcome, so retrying would
// spin forever. Transport, busy, timeout and shutdown errors stay retryable.
func terminalFinalizationError(err error) bool {
	var storeErrValue *Error
	if !errors.As(err, &storeErrValue) {
		return false
	}
	switch storeErrValue.Code {
	case CodeCompletionConflict, CodeRequestNotFound, CodeCompletionInvalid, CodeInvalidInput:
		return true
	default:
		return false
	}
}

func (q *CompletionQueue) MarkTelemetryDegraded() { q.degrade() }

// run is the single writer. Retained gate-critical retries get the first slot,
// ordinary channel work the second and the bounded non-gating backlog the last.
// Shutdown drains ordinary/retained work when it can and settles every class it
// cannot execute as discarded before publishing done.
func (q *CompletionQueue) run() {
	defer close(q.done)
	retained := map[string]*finalizationWork{}
	retainedOrder := []string{}
	var retainedDue time.Time
	defer func() {
		q.backgroundMu.Lock()
		waiting := append([]*finalizationWork(nil), q.background...)
		active := make([]*finalizationWork, 0, len(q.backgroundActive))
		for _, work := range q.backgroundActive {
			active = append(active, work)
		}
		q.background = nil
		q.backgroundByID = nil
		q.backgroundActive = nil
		q.backgroundMu.Unlock()
		for _, work := range waiting {
			q.abandonWork(work)
		}
		for _, work := range active {
			q.abandonWork(work)
		}
		for _, work := range retained {
			q.abandonWork(work)
		}
		q.abandonQueued()
	}()

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	var timerC <-chan time.Time
	arm := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
		timerC = timer.C
	}
	disarm := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerC = nil
	}
	noteRetained := func() {
		if len(retained) > 0 && retainedDue.IsZero() {
			retainedDue = time.Now().Add(completionRetryGateInterval)
		}
	}
	var queued *Completion
	handleQueued := func(c Completion) {
		if c.retry == nil {
			if err := q.store.Complete(q.ctx, c); err != nil {
				q.degrade()
				q.noteFailed(completionClassTerminal)
				q.settleDiscarded(completionClassTerminal)
			} else {
				q.settleWritten(completionClassTerminal)
			}
			return
		}
		work := c.retry
		if work.class == completionClassBackground {
			// Background work never uses the shared channel; settle defensively.
			q.abandonWork(work)
			return
		}
		if retained[work.id] != nil {
			// The retained owner settles this ID; a duplicate must not
			// clear its still-live barrier.
			q.settleDiscarded(work.class)
			return
		}
		if len(retained) >= completionQueueSize {
			q.degrade()
			q.abandonWork(work)
			return
		}
		if err := work.write(q.ctx); err != nil {
			q.degrade()
			q.noteFailed(work.class)
			if work.class == completionClassGated {
				retained[work.id] = work
				retainedOrder = append(retainedOrder, work.id)
				noteRetained()
			} else {
				q.abandonWork(work)
			}
			return
		}
		q.settleWritten(work.class)
	}

	incoming := q.ch
	for {
		if q.ctx.Err() != nil {
			if queued != nil {
				q.abandonCompletion(*queued)
				queued = nil
			}
			return
		}
		now := time.Now()
		// Expire before selecting any class, so continuous higher-priority
		// work never keeps a retry past its 10-minute budget.
		q.expireBackground(now)
		if !retainedDue.IsZero() && !now.Before(retainedDue) {
			if len(retainedOrder) > 0 {
				id := retainedOrder[0]
				retainedOrder = retainedOrder[1:]
				if work := retained[id]; work != nil {
					if err := work.write(q.ctx); err != nil {
						q.degrade()
						q.noteFailed(work.class)
						retainedOrder = append(retainedOrder, id)
					} else {
						delete(retained, id)
						q.settleWritten(work.class)
					}
				}
			}
			if len(retained) > 0 {
				retainedDue = time.Now().Add(completionRetryGateInterval)
			} else {
				retainedDue = time.Time{}
			}
			continue
		}
		if queued != nil {
			c := *queued
			queued = nil
			handleQueued(c)
			continue
		}
		if incoming != nil {
			select {
			case c, ok := <-incoming:
				if !ok {
					incoming = nil
					continue
				}
				queued = &c
				continue
			default:
			}
		}
		if work := q.takeBackgroundDue(now); work != nil {
			q.runBackground(work)
			continue
		}
		if incoming == nil && len(retained) == 0 && q.backgroundWaiting() == 0 {
			return
		}
		next := retainedDue
		if background := q.backgroundNext(); !background.IsZero() && (next.IsZero() || background.Before(next)) {
			next = background
		}
		if next.IsZero() {
			disarm()
			select {
			case <-q.ctx.Done():
				return
			case c, ok := <-incoming:
				if !ok {
					incoming = nil
					continue
				}
				queued = &c
			case <-q.backgroundWake:
			}
			continue
		}
		arm(time.Until(next))
		select {
		case <-q.ctx.Done():
			return
		case c, ok := <-incoming:
			if !ok {
				incoming = nil
				continue
			}
			queued = &c
		case <-timerC:
		case <-q.backgroundWake:
		}
	}
}
