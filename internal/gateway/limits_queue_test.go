package gateway

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type acquireResult struct {
	waited time.Duration
	err    error
}

// pauseSecondErr pauses the second Err call, which is the post-acquisition
// cancellation check performed after the limiter mutex is released. It lets a
// test interleave another caller between the immediate acquisition and that
// check without adding a production hook.
type pauseSecondErr struct {
	context.Context
	calls   atomic.Int32
	reached chan struct{}
	resume  chan struct{}
}

func (c *pauseSecondErr) Err() error {
	if c.calls.Add(1) == 2 {
		close(c.reached)
		<-c.resume
	}
	return c.Context.Err()
}

// pauseDone pauses Done evaluation inside the waiter select. The timer is
// already armed, so a test can make both the timer and a later grant ready.
type pauseDone struct {
	context.Context
	reached chan struct{}
	resume  chan struct{}
}

func (c *pauseDone) Done() <-chan struct{} {
	close(c.reached)
	<-c.resume
	return c.Context.Done()
}

func acquireAsync(l *Limiter, ctx context.Context, drain <-chan struct{}, wait time.Duration) <-chan acquireResult {
	out := make(chan acquireResult, 1)
	go func() {
		waited, err := l.Acquire(ctx, drain, wait)
		out <- acquireResult{waited: waited, err: err}
	}()
	return out
}

// pausedAcquire runs Acquire on a paused context in its own goroutine.
func pausedAcquire(l *Limiter, ctx context.Context, wait time.Duration) <-chan acquireResult {
	return acquireAsync(l, ctx, nil, wait)
}

func waitQueueDepth(t *testing.T, l *Limiter, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for l.Queued() != want {
		if time.Now().After(deadline) {
			t.Fatalf("queued waiters = %d, want %d", l.Queued(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitAcquireResult(t *testing.T, done <-chan acquireResult) acquireResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("limiter acquisition never returned")
		return acquireResult{}
	}
}

func TestLimiterAcquireWithoutQueueDoesNotWait(t *testing.T) {
	l := NewLimiter(1)
	waited, err := l.Acquire(context.Background(), nil, time.Second)
	if err != nil || waited != 0 {
		t.Fatalf("immediate acquisition waited=%s err=%v", waited, err)
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("immediate acquisition in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
	if l.InFlight() != 0 {
		t.Fatal("immediate acquisition leaked its slot")
	}
}

func TestLimiterQueueGrantsReleasedSlot(t *testing.T) {
	l := NewLimiter(1)
	if !l.TryAcquire() {
		t.Fatal("could not hold the only slot")
	}
	done := acquireAsync(l, context.Background(), nil, time.Second)
	waitQueueDepth(t, l, 1)
	l.Release()
	result := waitAcquireResult(t, done)
	if result.err != nil || result.waited <= 0 {
		t.Fatalf("queued acquisition waited=%s err=%v", result.waited, result.err)
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("granted acquisition in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
	if l.InFlight() != 0 {
		t.Fatal("granted acquisition leaked its slot")
	}
}

func TestLimiterQueueWaitTimeout(t *testing.T) {
	l := NewLimiter(1)
	if !l.TryAcquire() {
		t.Fatal("could not hold the only slot")
	}
	result := waitAcquireResult(t, acquireAsync(l, context.Background(), nil, 25*time.Millisecond))
	if !errors.Is(result.err, ErrQueueWaitTimeout) {
		t.Fatalf("queue wait error = %v, want %v", result.err, ErrQueueWaitTimeout)
	}
	if result.waited < 25*time.Millisecond {
		t.Fatalf("timeout waited=%s, want at least the injected bound", result.waited)
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("timeout in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
}

func TestLimiterQueueFullFailsImmediately(t *testing.T) {
	l := NewLimiter(1)
	if !l.TryAcquire() {
		t.Fatal("could not hold the only slot")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dones := make([]<-chan acquireResult, 0, MaxQueuedRequests)
	for i := 0; i < MaxQueuedRequests; i++ {
		dones = append(dones, acquireAsync(l, ctx, nil, time.Minute))
	}
	waitQueueDepth(t, l, MaxQueuedRequests)
	started := time.Now()
	waited, err := l.Acquire(context.Background(), nil, time.Minute)
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("queue full error = %v, want %v", err, ErrQueueFull)
	}
	if waited != 0 {
		t.Fatalf("queue full reported queue wait %s", waited)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("queue full rejection was not immediate: %s", elapsed)
	}
	cancel()
	for _, done := range dones {
		result := waitAcquireResult(t, done)
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("canceled waiter error = %v", result.err)
		}
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("queue full cleanup in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
}

func TestLimiterQueueCancelExitsWithoutGrant(t *testing.T) {
	l := NewLimiter(1)
	if !l.TryAcquire() {
		t.Fatal("could not hold the only slot")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := acquireAsync(l, ctx, nil, time.Minute)
	waitQueueDepth(t, l, 1)
	cancel()
	result := waitAcquireResult(t, done)
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("cancel error = %v", result.err)
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("cancel in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
}

func TestLimiterQueueDrainExitsWithoutGrant(t *testing.T) {
	l := NewLimiter(1)
	if !l.TryAcquire() {
		t.Fatal("could not hold the only slot")
	}
	drain := make(chan struct{})
	done := acquireAsync(l, context.Background(), drain, time.Minute)
	waitQueueDepth(t, l, 1)
	close(drain)
	result := waitAcquireResult(t, done)
	if !errors.Is(result.err, ErrQueueDraining) {
		t.Fatalf("drain error = %v", result.err)
	}
	if l.InFlight() != 1 || l.Queued() != 0 {
		t.Fatalf("drain in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	l.Release()
}

// A cancellation racing a release must leave either one granted slot or none,
// never a leaked slot or a registered waiter.
func TestLimiterQueueCancelReleaseRaceDoesNotLeak(t *testing.T) {
	for i := 0; i < 200; i++ {
		l := NewLimiter(1)
		if !l.TryAcquire() {
			t.Fatal("could not hold the only slot")
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := acquireAsync(l, ctx, nil, time.Second)
		waitQueueDepth(t, l, 1)

		start := make(chan struct{})
		var racers sync.WaitGroup
		racers.Add(2)
		go func() {
			defer racers.Done()
			<-start
			cancel()
		}()
		go func() {
			defer racers.Done()
			<-start
			l.Release()
		}()
		close(start)
		result := waitAcquireResult(t, done)
		racers.Wait()

		if result.err == nil {
			if l.InFlight() != 1 {
				t.Fatalf("iteration %d granted but in-flight=%d", i, l.InFlight())
			}
			l.Release()
		} else if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("iteration %d unexpected error %v", i, result.err)
		} else if l.InFlight() != 0 {
			t.Fatalf("iteration %d canceled but in-flight=%d", i, l.InFlight())
		}
		if l.InFlight() != 0 || l.Queued() != 0 {
			t.Fatalf("iteration %d leaked in-flight=%d queued=%d", i, l.InFlight(), l.Queued())
		}
		cancel()
	}
}

// A cancellation observed after an immediate acquisition must refund the owned
// slot atomically. A waiter that registered in between receives that slot; the
// count stays held by the waiter instead of dropping to zero, so a third caller
// cannot exceed the maximum.
func TestLimiterImmediateCancelRefundKeepsOwnedSlot(t *testing.T) {
	for i := 0; i < 20; i++ {
		l := NewLimiter(1)
		realCtx, cancel := context.WithCancel(context.Background())
		ctx := &pauseSecondErr{Context: realCtx, reached: make(chan struct{}), resume: make(chan struct{})}
		a := pausedAcquire(l, ctx, time.Second)
		select {
		case <-ctx.reached:
		case <-time.After(3 * time.Second):
			t.Fatal("immediate acquisition never reached its post-check")
		}
		b := acquireAsync(l, context.Background(), nil, time.Second)
		waitQueueDepth(t, l, 1)
		cancel()
		close(ctx.resume)
		if result := waitAcquireResult(t, a); !errors.Is(result.err, context.Canceled) {
			t.Fatalf("iteration %d canceled acquisition error = %v", i, result.err)
		}
		if result := waitAcquireResult(t, b); result.err != nil {
			t.Fatalf("iteration %d waiter error = %v", i, result.err)
		}
		if l.InFlight() != 1 || l.Queued() != 0 {
			t.Fatalf("iteration %d owned slot uncounted: in-flight=%d queued=%d", i, l.InFlight(), l.Queued())
		}
		waited, err := l.Acquire(context.Background(), nil, 2*time.Millisecond)
		if err == nil {
			t.Fatalf("iteration %d third caller acquired over the maximum (waited=%s)", i, waited)
		}
		if !errors.Is(err, ErrQueueWaitTimeout) {
			t.Fatalf("iteration %d unexpected error %v", i, err)
		}
		l.Release()
		if l.InFlight() != 0 || l.Queued() != 0 {
			t.Fatalf("iteration %d cleanup in-flight=%d queued=%d", i, l.InFlight(), l.Queued())
		}
	}
}

// A grant and the wait timer can be ready at the same instant. Once the fixed
// wait bound has actually elapsed the queued request must not report success;
// it refunds the slot and returns the timeout instead.
func TestLimiterExpiredWaitRefusesLateGrant(t *testing.T) {
	const attempts = 16
	var lateGrants int
	for i := 0; i < attempts; i++ {
		l := NewLimiter(1)
		if !l.TryAcquire() {
			t.Fatal("could not hold the only slot")
		}
		ctx := &pauseDone{Context: context.Background(), reached: make(chan struct{}), resume: make(chan struct{})}
		result := pausedAcquire(l, ctx, 2*time.Millisecond)
		select {
		case <-ctx.reached:
		case <-time.After(3 * time.Second):
			t.Fatal("queued wait never armed its timer select")
		}
		// The wait bound has certainly elapsed while select evaluation is paused;
		// only then is the slot released, so the grant and timer are both ready.
		time.Sleep(8 * time.Millisecond)
		l.Release()
		close(ctx.resume)
		outcome := waitAcquireResult(t, result)
		if outcome.err == nil {
			lateGrants++
			l.Release()
		} else if !errors.Is(outcome.err, ErrQueueWaitTimeout) {
			t.Fatalf("iteration %d unexpected error %v", i, outcome.err)
		}
		if l.InFlight() != 0 || l.Queued() != 0 {
			t.Fatalf("iteration %d leaked in-flight=%d queued=%d", i, l.InFlight(), l.Queued())
		}
	}
	if lateGrants > 0 {
		t.Fatalf("%d of %d requests were admitted after the wait bound expired", lateGrants, attempts)
	}
}

// SetMax is the only way the running global limit changes after startup. Raising
// it grants waiting callers in FIFO order immediately, without waiting for a
// release; the queue bound and wait duration stay fixed.
func TestLimiterSetMaxRaisingGrantsWaitersImmediately(t *testing.T) {
	l := NewLimiter(1)
	if _, err := l.Acquire(context.Background(), nil, time.Second); err != nil {
		t.Fatal(err)
	}
	first := pausedAcquire(l, context.Background(), time.Hour)
	second := pausedAcquire(l, context.Background(), time.Hour)
	waitQueueDepth(t, l, 2)
	l.SetMax(3)
	for i, done := range []<-chan acquireResult{first, second} {
		if result := waitAcquireResult(t, done); result.err != nil {
			t.Fatalf("waiter %d = %v", i, result.err)
		}
	}
	if l.InFlight() != 3 || l.Queued() != 0 {
		t.Fatalf("after raise in-flight=%d queued=%d, want 3/0", l.InFlight(), l.Queued())
	}
	l.Release()
	l.Release()
	l.Release()
	if l.InFlight() != 0 {
		t.Fatalf("release leaked in-flight=%d", l.InFlight())
	}
}

// Lowering never aborts an active request. Existing holders keep their slot;
// a release below the new limit transfers to a waiter only when capacity
// remains, otherwise the free capacity shrinks until occupancy reaches the new
// bound.
func TestLimiterSetMaxLoweringKeepsActiveAndWithholdsExcess(t *testing.T) {
	l := NewLimiter(4)
	for i := 0; i < 3; i++ {
		if _, err := l.Acquire(context.Background(), nil, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if l.InFlight() != 3 {
		t.Fatal("setup")
	}
	l.SetMax(2)
	if l.InFlight() != 3 {
		t.Fatalf("lowering aborted active requests: in-flight=%d", l.InFlight())
	}
	waiter := pausedAcquire(l, context.Background(), time.Hour)
	waitQueueDepth(t, l, 1)
	// The first release leaves occupancy at the new limit, so the queued
	// waiter keeps waiting instead of receiving the excess slot.
	l.Release()
	if l.InFlight() != 2 || l.Queued() != 1 {
		t.Fatalf("release over a lowered bound in-flight=%d queued=%d, want 2/1", l.InFlight(), l.Queued())
	}
	// The next release drops occupancy below the limit; only now does the
	// waiter receive the freed slot, and occupancy stays at the limit.
	l.Release()
	if result := waitAcquireResult(t, waiter); result.err != nil {
		t.Fatalf("withheld release grant = %v", result.err)
	}
	if l.InFlight() != 2 || l.Queued() != 0 {
		t.Fatalf("after grant in-flight=%d queued=%d, want 2/0", l.InFlight(), l.Queued())
	}
	l.Release()
	l.Release()
	if l.InFlight() != 0 {
		t.Fatalf("release leaked in-flight=%d", l.InFlight())
	}
}

// A lower bound must also wake and release waiters registered before the
// change when enough slots are free, and must never grant beyond the new cap.
func TestLimiterSetMaxLoweringRefundsExcessToWaiters(t *testing.T) {
	l := NewLimiter(4)
	for i := 0; i < 4; i++ {
		if _, err := l.Acquire(context.Background(), nil, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	done := pausedAcquire(l, context.Background(), time.Hour)
	waitQueueDepth(t, l, 1)
	l.SetMax(2)
	if l.InFlight() != 4 || l.Queued() != 1 {
		t.Fatalf("lowering changed live state: in-flight=%d queued=%d", l.InFlight(), l.Queued())
	}
	// Two releases bring occupancy to the new limit. The third release transfers
	// the slot to the queued waiter because occupancy was already below 2.
	l.Release()
	l.Release()
	l.Release()
	if result := waitAcquireResult(t, done); result.err != nil {
		t.Fatalf("waiter rejected after capacity fell below the lowered bound: %v", result.err)
	}
	if l.InFlight() != 2 || l.Queued() != 0 {
		t.Fatalf("after grants in-flight=%d queued=%d, want 2/0", l.InFlight(), l.Queued())
	}
	l.Release()
	l.Release()
	if l.InFlight() != 0 {
		t.Fatalf("release leaked in-flight=%d", l.InFlight())
	}
}

// An invalid SetMax is refused without changing the active limit.
func TestLimiterSetMaxRejectsNonPositive(t *testing.T) {
	l := NewLimiter(2)
	l.SetMax(0)
	l.SetMax(-1)
	if _, err := l.Acquire(context.Background(), nil, time.Second); err != nil {
		t.Fatalf("valid limit replaced by invalid value: %v", err)
	}
	if l.InFlight() != 1 || !l.TryAcquire() || l.InFlight() != 2 {
		t.Fatalf("in-flight=%d, want the original limit 2", l.InFlight())
	}
	if l.TryAcquire() {
		t.Fatal("accepted beyond the original limit")
	}
}
