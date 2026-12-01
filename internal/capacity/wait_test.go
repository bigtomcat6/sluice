package capacity

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

type waitCallResult struct {
	index  int
	ticket *Ticket
	err    error
}

// startWait runs Wait in a goroutine so the test can drive the engine while a
// request is queued. The result channel is buffered so a granted ticket cannot
// block the waiter after the test stops receiving.
func startWait(t *testing.T, e *Engine, ctx context.Context, spec WaitSpec, deadline time.Time) <-chan waitCallResult {
	t.Helper()
	out := make(chan waitCallResult, 1)
	go func() {
		index, ticket, err := e.Wait(ctx, spec, deadline)
		out <- waitCallResult{index: index, ticket: ticket, err: err}
	}()
	return out
}

// startWaitAfter registers one waiter at a time and waits for that exact
// holder, so queue arrival order is deterministic; goroutine scheduling must
// not decide who has been waiting longest.
func startWaitAfter(t *testing.T, e *Engine, ctx context.Context, spec WaitSpec, deadline time.Time) <-chan waitCallResult {
	t.Helper()
	out := startWait(t, e, ctx, spec, deadline)
	waitForQueuedHolder(t, e, spec.Holder)
	return out
}

func waitForQueuedHolder(t *testing.T, e *Engine, holder Holder) {
	t.Helper()
	limit := time.Now().Add(2 * time.Second)
	for {
		e.mu.Lock()
		queued := false
		for _, waiter := range e.waiters {
			if waiter.holder == holder && waiter.state == waitQueued {
				queued = true
				break
			}
		}
		e.mu.Unlock()
		if queued {
			return
		}
		if time.Now().After(limit) {
			t.Fatalf("holder %+v never queued", holder)
		}
		time.Sleep(time.Millisecond)
	}
}

func queuedWaitersLockedForTest(e *Engine) int {
	queued := 0
	for _, waiter := range e.waiters {
		if waiter.state == waitQueued {
			queued++
		}
	}
	return queued
}

func queuedWaitersForTest(e *Engine) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return queuedWaitersLockedForTest(e)
}

// waitForQueuedWaiters waits until the requested number of Wait calls have
// registered. Polling test-owned state is used instead of a production hook.
func waitForQueuedWaiters(t *testing.T, e *Engine, want int) {
	t.Helper()
	limit := time.Now().Add(2 * time.Second)
	for {
		if got := queuedWaitersForTest(e); got == want {
			return
		}
		if time.Now().After(limit) {
			t.Fatalf("queued waiters = %d, want %d", queuedWaitersForTest(e), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func receiveWait(t *testing.T, out <-chan waitCallResult) waitCallResult {
	t.Helper()
	select {
	case res := <-out:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
		return waitCallResult{}
	}
}

func requireWaitResult(t *testing.T, res waitCallResult, wantIndex int) *Ticket {
	t.Helper()
	if res.err != nil {
		t.Fatalf("Wait error = %v, want index %d", res.err, wantIndex)
	}
	if res.index != wantIndex {
		t.Fatalf("Wait index = %d, want %d", res.index, wantIndex)
	}
	if res.ticket == nil {
		t.Fatal("Wait returned a nil ticket for a limited want")
	}
	return res.ticket
}

func requireWaitError(t *testing.T, res waitCallResult, want error) {
	t.Helper()
	if res.ticket != nil {
		t.Fatalf("Wait returned ticket %+v with error %v, want no ticket", res.ticket, res.err)
	}
	if !errors.Is(res.err, want) {
		t.Fatalf("Wait error = %v, want %v", res.err, want)
	}
}

func waitSpec(holder Holder, wants []Want, hot int) WaitSpec {
	return WaitSpec{Holder: holder, Wants: wants, Hot: hot}
}

func TestWaitGrantedOnRelease(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})

	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})
	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	occupant.Finish(Finish{})

	res := receiveWait(t, out)
	ticket := requireWaitResult(t, res, 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after grant = %d, want 1", got)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after grant = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after waiter finish = %d, want 0", got)
	}
}

func TestWaitHotFirstThenArrival(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	w1, w2, w3 := Holder{Session: "w1", Route: "r"}, Holder{Session: "w2", Route: "r"}, Holder{Session: "w3", Route: "r"}
	deadline := engineT0.Add(60 * time.Second)
	out1 := startWaitAfter(t, e, context.Background(), waitSpec(w1, []Want{{Provider: "u"}}, -1), deadline)
	out2 := startWaitAfter(t, e, context.Background(), waitSpec(w2, []Want{{Provider: "u"}}, 0), deadline)
	out3 := startWaitAfter(t, e, context.Background(), waitSpec(w3, []Want{{Provider: "u"}}, -1), deadline)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("three waiters scheduled %d timers, want one shared timer", got)
	}

	occupant.Finish(Finish{})
	second := requireWaitResult(t, receiveWait(t, out2), 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after hot grant = %d, want 1", got)
	}
	second.Finish(Finish{})
	first := requireWaitResult(t, receiveWait(t, out1), 0)
	first.Finish(Finish{})
	third := requireWaitResult(t, receiveWait(t, out3), 0)
	third.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after all waiters = %d, want 0", got)
	}
}

func TestWaitHotAtSecondCandidateFirst(t *testing.T) {
	clock := newFakeClock(engineT0)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e := newTestEngine(clock)
	e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
	occupantA := mustAcquire(t, e, Holder{Session: "oa", Route: "r"}, Want{Provider: "a"})
	occupantB := mustAcquire(t, e, Holder{Session: "ob", Route: "r"}, Want{Provider: "b"})

	normal := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "normal", Route: "r"}, []Want{{Provider: "a"}, {Provider: "b"}}, -1),
		engineT0.Add(60*time.Second))
	hot := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "hot", Route: "r"}, []Want{{Provider: "a"}, {Provider: "b"}}, 1),
		engineT0.Add(60*time.Second))

	// B is the hot waiter's second candidate. B's release must go to the hot
	// waiter even though the normal waiter started waiting first.
	occupantB.Finish(Finish{})
	hotTicket := requireWaitResult(t, receiveWait(t, hot), 1)
	hotTicket.Finish(Finish{})
	// a is still occupied, so the normal waiter now takes its second candidate.
	normalTicket := requireWaitResult(t, receiveWait(t, normal), 1)
	normalTicket.Finish(Finish{})
	occupantA.Finish(Finish{})
	if got := occupancyForTest(e, a); got != 0 {
		t.Fatalf("a occupancy at end = %d, want 0", got)
	}
	if got := occupancyForTest(e, b); got != 0 {
		t.Fatalf("b occupancy at end = %d, want 0", got)
	}
}

// A pending reservation never expires, but it still occupies the window at
// every future instant. The refill timer must use it as a fixed base: only the
// already-sent usage can come back.
func TestWaitRateWakeUsesPendingBase(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 2}}}})
	sent := mustAcquire(t, e, Holder{Session: "sent", Route: "r"}, Want{Provider: "u"})
	dispatchAndFinish(t, sent, nil)
	pending := mustAcquire(t, e, Holder{Session: "pending", Route: "r"}, Want{Provider: "u"})
	defer pending.Finish(Finish{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := startWaitAfter(t, e, ctx,
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	wake := clock.lastTimerForTest()
	if wake == nil {
		t.Fatal("rate-full waiter scheduled no timer")
	}
	// The sent request's segment expires at 1.01s; the pending request stays
	// counted, so this is the first instant amount 1 can join limit 2.
	want := engineT0.Add(time.Second + 10*time.Millisecond)
	if !wake.at.Equal(want) {
		t.Errorf("wake timer at %v, want %v; pending must reduce the target but not expire", wake.at, want)
		cancel()
		requireWaitError(t, receiveWait(t, out), context.Canceled)
		return
	}
	clock.Advance(time.Second + 10*time.Millisecond)
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after pending-aware refill grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
}

// A pending reservation can exceed what is left for the waiter, and no
// expiring record exists. No wake may be invented for it: only the pending
// ticket's own finish can admit the waiter before the deadline.
func TestWaitPendingBaseWithoutExpiryWaitsForFinish(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}})
	pending := mustAcquire(t, e, Holder{Session: "pending", Route: "r"}, Want{Provider: "u"})
	deadline := engineT0.Add(60 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := startWaitAfter(t, e, ctx,
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		deadline)
	wake := clock.lastTimerForTest()
	if wake == nil || !wake.at.Equal(deadline) {
		t.Fatalf("wake timer = %v, want only the wait deadline %v while a pending reservation blocks", wake, deadline)
	}
	pending.Finish(Finish{})
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after pending finish granted the waiter = %d, want 0", got)
	}
	ticket.Finish(Finish{})
}

// Granting a waiter can remove its holder's own strong hold on another scope.
// That newly freed capacity must be offered from the priority head before a
// later ordinary waiter in the same scan can take it.
func TestWaitGrantReselectsPriorityAfterFreedHold(t *testing.T) {
	for _, hot := range []int{-1, 0} {
		name := "arrival"
		if hot == 0 {
			name = "hot"
		}
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock(engineT0)
			a := ScopeKey{Provider: "a"}
			b := ScopeKey{Provider: "b"}
			e := newTestEngine(clock)
			e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})

			roamer := Holder{Session: "roamer", Route: "r"}
			heldA := mustAcquire(t, e, roamer, Want{Provider: "a"})
			finishWithHold(t, heldA, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
			busyB := mustAcquire(t, e, Holder{Session: "busy-b", Route: "r"}, Want{Provider: "b"})

			first := Holder{Session: "first", Route: "r"}
			ctxFirst, cancelFirst := context.WithCancel(context.Background())
			defer cancelFirst()
			ctxLast, cancelLast := context.WithCancel(context.Background())
			defer cancelLast()
			deadline := engineT0.Add(60 * time.Second)
			outFirst := startWaitAfter(t, e, ctxFirst,
				waitSpec(first, []Want{{Provider: "a"}}, hot), deadline)
			outRoamer := startWaitAfter(t, e, context.Background(),
				waitSpec(roamer, []Want{{Provider: "b"}}, -1), deadline)
			outLast := startWaitAfter(t, e, ctxLast,
				waitSpec(Holder{Session: "last", Route: "r"}, []Want{{Provider: "a"}}, -1), deadline)

			// B's release grants the roamer waiter b and drops its own strong
			// a hold in the same admission. First has waited on a longest.
			busyB.Finish(Finish{})

			firstQueued := false
			e.mu.Lock()
			for _, w := range e.waiters {
				if w.holder == first && w.state == waitQueued {
					firstQueued = true
					break
				}
			}
			e.mu.Unlock()
			if firstQueued {
				t.Errorf("first waiter remained queued: a later ordinary waiter took a after the roamer's b admission freed its hold")
				cancelFirst()
				requireWaitError(t, receiveWait(t, outFirst), context.Canceled)
				lastTicket := requireWaitResult(t, receiveWait(t, outLast), 0)
				lastTicket.Finish(Finish{})
			} else {
				firstTicket := requireWaitResult(t, receiveWait(t, outFirst), 0)
				firstTicket.Finish(Finish{})
				lastTicket := requireWaitResult(t, receiveWait(t, outLast), 0)
				lastTicket.Finish(Finish{})
			}
			roamerTicket := requireWaitResult(t, receiveWait(t, outRoamer), 0)
			roamerTicket.Finish(Finish{})
			if got := occupancyForTest(e, a); got != 0 {
				t.Fatalf("a occupancy after all finish = %d, want 0", got)
			}
			if got := occupancyForTest(e, b); got != 0 {
				t.Fatalf("b occupancy after all finish = %d, want 0", got)
			}
			if got := queuedWaitersForTest(e); got != 0 {
				t.Fatalf("queued waiters after all finish = %d, want 0", got)
			}
			if got := clock.timerCount(); got != 0 {
				t.Fatalf("timers after all finish = %d, want 0", got)
			}
		})
	}
}

func TestNewcomerCannotStealFromWaiter(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	occupant.Finish(Finish{})

	// The grant happened synchronously on release, so a newcomer sees the slot
	// as occupied even before the waiter goroutine consumes its ticket.
	if _, err := e.TryAcquire(Holder{Session: "newcomer", Route: "r"}, Want{Provider: "u"}); err == nil {
		t.Fatal("newcomer stole capacity from an existing waiter")
	} else {
		mustConcurrencyFull(t, err)
	}
	waiterTicket := requireWaitResult(t, receiveWait(t, out), 0)
	waiterTicket.Finish(Finish{})
}

func TestWaitImmediateAdmissionGrantsQueuedWaiter(t *testing.T) {
	clock := newFakeClock(engineT0)
	oldKey := ScopeKey{Provider: "old"}
	otherKey := ScopeKey{Provider: "other"}
	e := newTestEngine(clock)
	e.Publish(Config{oldKey: {Concurrency: 1}, otherKey: {Concurrency: 1}})

	// Move the holder's hold to old, then a queued waiter on old watches it.
	roamer := Holder{Session: "roamer", Route: "r"}
	held := mustAcquire(t, e, roamer, Want{Provider: "old"})
	finishWithHold(t, held, engineT0.Add(300*time.Second), engineT0.Add(300*time.Second))
	waiterOut := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "old-waiter", Route: "r"}, []Want{{Provider: "old"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)

	// The same holder dispatching to another provider drops its old hold; the
	// queued waiter on old must receive that slot in the same admission.
	index, ticket, err := e.Wait(context.Background(),
		WaitSpec{Holder: roamer, Wants: []Want{{Provider: "other"}}, Hot: -1},
		engineT0.Add(400*time.Second))
	if err != nil || index != 0 || ticket == nil {
		t.Fatalf("other Wait = (%d, %v, %v), want a ticket", index, ticket, err)
	}
	queuedTicket := requireWaitResult(t, receiveWait(t, waiterOut), 0)
	if _, ok := holdForTest(e, roamer); ok {
		t.Fatal("old hold survived the dispatch to another provider")
	}
	if got := occupancyForTest(e, oldKey); got != 1 {
		t.Fatalf("old occupancy after handoff = %d, want the queued waiter", got)
	}
	queuedTicket.Finish(Finish{})
	ticket.Finish(Finish{})
	if got := occupancyForTest(e, otherKey); got != 0 {
		t.Fatalf("other occupancy after finish = %d, want 0", got)
	}
}

func TestWaitUnlimitedTargetReturnsAccountingTicket(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "limited"}: {Concurrency: 1}})

	index, ticket, err := e.Wait(context.Background(),
		WaitSpec{Holder: Holder{Session: "free", Route: "r"}, Wants: []Want{{Provider: "unconfigured"}}, Hot: -1},
		engineT0.Add(60*time.Second))
	if err != nil || index != 0 || ticket == nil {
		t.Fatalf("unlimited Wait = (%d, %v, %v), want an accounting ticket", index, ticket, err)
	}
	ticket.Finish(Finish{})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("unlimited Wait scheduled %d timers, want 0", got)
	}
}

func TestWaitGrantedOnDropHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	holder := Holder{Session: "holder", Route: "r"}
	held := mustAcquire(t, e, holder, Want{Provider: "u"})
	finishWithHold(t, held, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	e.DropHold(holder)

	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after DropHold grant = %d, want 1", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after DropHold grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
}

func TestWaitDeadline(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	deadline := engineT0.Add(60 * time.Second)
	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		deadline)
	waitForQueuedWaiters(t, e, 1)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("timers while waiting = %d, want 1", got)
	}
	clock.Advance(60 * time.Second)

	res := receiveWait(t, out)
	requireWaitError(t, res, ErrWaitExpired)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after deadline = %d, want the occupant only", got)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after deadline = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after deadline = %d, want 0", got)
	}
	occupant.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after occupant finish = %d, want 0", got)
	}
}

func TestWaitEmptyAndPastDeadline(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "u"}: {Concurrency: 1}})
	future := engineT0.Add(60 * time.Second)

	if _, ticket, err := e.Wait(context.Background(), WaitSpec{Holder: Holder{Session: "empty", Route: "r"}}, future); ticket != nil || !errors.Is(err, ErrWaitExpired) {
		t.Fatalf("empty Wants Wait = (%v, %v), want (nil, ErrWaitExpired)", ticket, err)
	}
	if _, ticket, err := e.Wait(context.Background(),
		WaitSpec{Holder: Holder{Session: "late", Route: "r"}, Wants: []Want{{Provider: "u"}}, Hot: -1},
		engineT0); ticket != nil || !errors.Is(err, ErrWaitExpired) {
		t.Fatalf("past-deadline Wait = (%v, %v), want (nil, ErrWaitExpired)", ticket, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ticket, err := e.Wait(ctx,
		WaitSpec{Holder: Holder{Session: "canceled", Route: "r"}, Wants: []Want{{Provider: "u"}}, Hot: -1},
		future); ticket != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled-context Wait = (%v, %v), want (nil, context.Canceled)", ticket, err)
	}
}

func TestWaitCancelBeforeGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	ctx, cancel := context.WithCancel(context.Background())
	out := startWait(t, e, ctx,
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	cancel()

	res := receiveWait(t, out)
	requireWaitError(t, res, context.Canceled)
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after cancel = %d, want 0", got)
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after cancel = %d, want the occupant only", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after cancel = %d, want 0", got)
	}
	occupant.Finish(Finish{})
}

// gateContext makes the grant/cancel boundary deterministic without hooks in
// production code. Its first Err call (registration) returns nil immediately;
// the second (after Wait receives its granted result) blocks until the test
// marks the context canceled. Done then closes consistently.
type gateContext struct {
	mu       sync.Mutex
	done     chan struct{}
	entered  chan struct{}
	release  chan struct{}
	calls    int
	err      error
	canceled bool
}

func newGateContext() *gateContext {
	return &gateContext{
		done:    make(chan struct{}),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *gateContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *gateContext) Done() <-chan struct{}       { return c.done }
func (c *gateContext) Value(any) any               { return nil }

func (c *gateContext) Err() error {
	c.mu.Lock()
	c.calls++
	calls := c.calls
	c.mu.Unlock()
	if calls == 2 {
		close(c.entered)
		<-c.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *gateContext) cancel() {
	c.mu.Lock()
	c.err = context.Canceled
	if !c.canceled {
		c.canceled = true
		close(c.done)
	}
	c.mu.Unlock()
	close(c.release)
}

// releaseWithoutCancel resumes the blocked final check with a nil error, so
// the test can drive another boundary (the wait deadline) deterministically.
func (c *gateContext) releaseWithoutCancel() {
	close(c.release)
}

func TestWaitCancelRacingGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	gate := newGateContext()
	out1 := startWaitAfter(t, e, gate,
		waitSpec(Holder{Session: "canceled", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	out2 := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "next", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))

	// The grant is synchronous inside Finish's lock section. Occupancy already
	// includes the granted-but-unsent ticket before the waiter consumes it.
	occupant.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after grant = %d, want 1", got)
	}
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters after one grant = %d, want 1", got)
	}

	<-gate.entered // first waiter received its ticket and is checking ctx
	gate.cancel()

	first := receiveWait(t, out1)
	requireWaitError(t, first, context.Canceled)
	nextTicket := requireWaitResult(t, receiveWait(t, out2), 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after cancel racing grant = %d, want 1", got)
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after cancel racing grant = %d, want 0", got)
	}
	nextTicket.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after next finish = %d, want 0", got)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after race = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after race = %d, want 0", got)
	}
}

func TestWaitDeadlineRacingGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	firstDeadline := engineT0.Add(60 * time.Second)
	gate := newGateContext()
	out1 := startWaitAfter(t, e, gate,
		waitSpec(Holder{Session: "deadline", Route: "r"}, []Want{{Provider: "u"}}, -1),
		firstDeadline)
	out2 := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "later", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(120*time.Second))

	// Grant the first waiter; its first post-grant context check blocks in the
	// test context. Advance the clock to exactly its deadline, then resume it:
	// the deadline still wins, so the ticket is refunded and handed to the later
	// waiter.
	occupant.Finish(Finish{})
	<-gate.entered
	clock.set(firstDeadline)
	gate.releaseWithoutCancel()

	first := receiveWait(t, out1)
	requireWaitError(t, first, ErrWaitExpired)
	nextTicket := requireWaitResult(t, receiveWait(t, out2), 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after deadline racing grant = %d, want 1", got)
	}
	nextTicket.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after next finish = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after deadline race = %d, want 0", got)
	}
}

func TestWaitWakesOnStrongToWeak(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	holder := Holder{Session: "holder", Route: "r"}

	held := mustAcquire(t, e, holder, Want{Provider: "u"})
	finishWithHold(t, held, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(120*time.Second))
	waitForQueuedWaiters(t, e, 1)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("timers while waiting = %d, want 1", got)
	}
	clock.Advance(60 * time.Second)

	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if _, ok := holdForTest(e, holder); ok {
		t.Fatal("strong hold was not reclaimed at StrongUntil")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after weak takeover = %d, want 1", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after weak takeover = %d, want 0", got)
	}
	ticket.Finish(Finish{})
}

func TestWaitGrantReclaimsWeakHoldImmediately(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	held := mustAcquire(t, e, Holder{Session: "holder", Route: "r"}, Want{Provider: "u"})
	finishWithHold(t, held, time.Time{}, engineT0.Add(300*time.Second))

	// A weak hold is reclaimable at once, so a waiting request does not queue;
	// the grant is a full admission that reclaims it.
	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if _, ok := holdForTest(e, Holder{Session: "holder", Route: "r"}); ok {
		t.Fatal("weak hold survived the grant that needed its slot")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after weak reclaim = %d, want 1", got)
	}
	ticket.Finish(Finish{})
}

func TestWaitWakesOnHoldExpiry(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	held := mustAcquire(t, e, Holder{Session: "holder", Route: "r"}, Want{Provider: "u"})
	// Strong through the hold's expiry: only the expiry timer can release it.
	finishWithHold(t, held, engineT0.Add(300*time.Second), engineT0.Add(300*time.Second))

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("timers while hold-blocked = %d, want 1", got)
	}
	clock.Advance(300 * time.Second)
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after hold expiry = %d, want 0", got)
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after hold expiry = %d, want 1", got)
	}
	ticket.Finish(Finish{})
}

func TestWaitWakesOnRateRefill(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}}})
	sent := mustAcquire(t, e, Holder{Session: "first", Route: "r"}, Want{Provider: "u"})
	dispatchAndFinish(t, sent, nil)

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(120*time.Second))
	waitForQueuedWaiters(t, e, 1)
	retryAt := engineT0.Add(60*time.Second + 600*time.Millisecond)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("timers while rate-full = %d, want 1", got)
	}
	clock.Advance(retryAt.Sub(engineT0))

	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := clock.Now(); !got.Equal(retryAt) {
		t.Fatalf("fake clock = %v, want %v", got, retryAt)
	}
	ticket.Finish(Finish{})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after rate refill = %d, want 0", got)
	}
}

func TestWaitWakesOnRaisedLimit(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	e.Publish(Config{key: {Concurrency: 2}})

	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after raised limit = %d, want 2", got)
	}
	ticket.Finish(Finish{})
	occupant.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after both finish = %d, want 0", got)
	}
}

func TestPublishRepublishesRemainingWaiters(t *testing.T) {
	clock := newFakeClock(engineT0)
	gone := ScopeKey{Provider: "gone"}
	stay := ScopeKey{Provider: "stay"}
	e := newTestEngine(clock)
	e.Publish(Config{
		gone: {Concurrency: 1},
		stay: {Concurrency: 1},
	})

	goneHolder := Holder{Session: "gone-holder", Route: "r"}
	goneTicket := mustAcquire(t, e, goneHolder, Want{Provider: "gone"})
	finishWithHold(t, goneTicket, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
	e.mu.Lock()
	oldGone := e.scopes[gone]
	e.mu.Unlock()
	if oldGone == nil {
		t.Fatal("gone scope state is missing")
	}
	stayOccupant := mustAcquire(t, e, Holder{Session: "stay-holder", Route: "r"}, Want{Provider: "stay"})

	goneWait := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "gone-waiter", Route: "r"}, []Want{{Provider: "gone"}}, -1),
		engineT0.Add(60*time.Second))
	stayWait := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "stay-waiter", Route: "r"}, []Want{{Provider: "stay"}}, -1),
		engineT0.Add(60*time.Second))

	e.Publish(Config{stay: {Concurrency: 1}})
	goneRes := receiveWait(t, goneWait)
	if goneRes.err != nil || goneRes.index != 0 || goneRes.ticket == nil {
		t.Fatalf("removed-scope waiter = (%d, %v, %v), want an accounting ticket", goneRes.index, goneRes.ticket, goneRes.err)
	}
	goneRes.ticket.Finish(Finish{})
	stayRes := receiveWait(t, stayWait)
	requireWaitError(t, stayRes, ErrRepublished)

	e.mu.Lock()
	oldHold := oldGone.holdCount
	oldInflight := oldGone.inflight
	_, stillExposed := e.scopes[gone]
	e.mu.Unlock()
	if oldHold != 0 || oldInflight != 0 {
		t.Fatalf("removed gone state = hold %d inflight %d, want 0/0", oldHold, oldInflight)
	}
	if _, ok := holdForTest(e, goneHolder); ok {
		t.Fatal("hold covering the removed scope survived Publish")
	}
	if stillExposed {
		t.Fatal("removed scope is still exposed")
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after Publish = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after Publish republish = %d, want 0", got)
	}
	stayOccupant.Finish(Finish{})
}

func TestPublishRaisedLimitGrantsThenRepublishesRest(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})

	out1 := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "first", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	out2 := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "second", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))

	// Raising 1 to 2 gives the first waiter the new slot; the second still
	// cannot fit and must re-check its frozen authorization.
	e.Publish(Config{key: {Concurrency: 2}})
	ticket := requireWaitResult(t, receiveWait(t, out1), 0)
	second := receiveWait(t, out2)
	requireWaitError(t, second, ErrRepublished)
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after raised publish = %d, want 2", got)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after republish = %d, want 0", got)
	}
	ticket.Finish(Finish{})
	occupant.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after finishes = %d, want 0", got)
	}
}

func TestPublishRateOnlyCancelsHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "u"}
	model := ScopeKey{Provider: "u", Model: "m"}
	e := newTestEngine(clock)
	e.Publish(Config{provider: {Concurrency: 1}, model: {Concurrency: 1}})
	holder := Holder{Session: "holder", Route: "r"}
	held := mustAcquire(t, e, holder, Want{Provider: "u", Model: "m"})
	finishWithHold(t, held, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u", Model: "m"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	rateOnly := Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 100}}}
	e.Publish(Config{provider: rateOnly, model: rateOnly})

	// With neither covered scope limiting concurrency, the hold is cancelled.
	// The request still needs a ticket to reserve its rate usage.
	if _, ok := holdForTest(e, holder); ok {
		t.Fatal("hold survived publishing rate-only limits for every covered scope")
	}
	result := receiveWait(t, out)
	if result.err != nil || result.ticket == nil {
		t.Fatalf("rate-only grant = (%v, %v), want a rate ticket", result.ticket, result.err)
	}
	result.ticket.Finish(Finish{})
}

func TestPublishShrinkKeepsInflight(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 3}})
	h1, h2, h3 := Holder{Session: "one", Route: "r"}, Holder{Session: "two", Route: "r"}, Holder{Session: "three", Route: "r"}
	t1 := mustAcquire(t, e, h1, Want{Provider: "u"})
	t2 := mustAcquire(t, e, h2, Want{Provider: "u"})
	t3 := mustAcquire(t, e, h3, Want{Provider: "u"})

	e.Publish(Config{key: {Concurrency: 1}})
	if got := inflightForTest(t, e, key); got != 3 {
		t.Fatalf("inflight after shrink = %d, want 3", got)
	}
	if _, err := e.TryAcquire(Holder{Session: "blocked", Route: "r"}, Want{Provider: "u"}); err == nil {
		t.Fatal("TryAcquire succeeded while three requests were over the new limit")
	} else {
		mustConcurrencyFull(t, err)
	}

	clock.set(engineT0.Add(10 * time.Second))
	t1.Finish(Finish{})
	if got := inflightForTest(t, e, key); got != 2 {
		t.Fatalf("inflight after first finish = %d, want 2", got)
	}
	clock.set(engineT0.Add(20 * time.Second))
	t2.Finish(Finish{})
	if got := inflightForTest(t, e, key); got != 1 {
		t.Fatalf("inflight after second finish = %d, want 1", got)
	}

	t3.Dispatched()
	t3.Finish(Finish{Hold: &Hold{
		StrongUntil: engineT0.Add(80 * time.Second),
		ExpiresAt:   engineT0.Add(300 * time.Second),
	}})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after strong hold = %d, want 1", got)
	}
	clock.set(engineT0.Add(79 * time.Second))
	if _, err := e.TryAcquire(Holder{Session: "before-strong", Route: "r"}, Want{Provider: "u"}); err == nil {
		t.Fatal("TryAcquire reclaimed a strong hold before StrongUntil")
	} else {
		mustConcurrencyFull(t, err)
	}
	clock.set(engineT0.Add(80 * time.Second))
	after := mustAcquire(t, e, Holder{Session: "after-strong", Route: "r"}, Want{Provider: "u"})
	if _, ok := holdForTest(e, h3); ok {
		t.Fatal("strong hold remained after StrongUntil")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after strong takeover = %d, want 1", got)
	}
	after.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after all finish = %d, want 0", got)
	}
}

// TestPublishShrinkSnapshotSurvivesRepublish covers a waiter that was already
// queued when the reduction landed (and another publication before it runs
// again): the captured excess is still visible for the request's next
// admission, and is not recomputed by the later publication.
func TestPublishShrinkSnapshotSurvivesRepublish(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 5}})
	tickets := make([]*Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("occ%d", i), Route: "r"}, Want{Provider: "u"})
		ticket.Dispatched()
		tickets = append(tickets, ticket)
	}

	out := startWaitAfter(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	e.Publish(Config{key: {Concurrency: 2}})
	requireWaitError(t, receiveWait(t, out), ErrRepublished)

	if full := tryAcquireFull(t, e, Holder{Session: "waiter", Route: "r"}, Want{Provider: "u"}); full.ShrinkExcess != 3 {
		t.Fatalf("excess after republish = %d, want 3", full.ShrinkExcess)
	}
	e.Publish(Config{key: {Concurrency: 1}})
	if full := tryAcquireFull(t, e, Holder{Session: "waiter", Route: "r"}, Want{Provider: "u"}); full.ShrinkExcess != 3 {
		t.Fatalf("excess before re-registration = %d, want the captured 3", full.ShrinkExcess)
	}
	for _, ticket := range tickets {
		ticket.Finish(Finish{})
	}
}

func TestPublishShrinkWaiterGetsSlotAfterOccupancyDrops(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 3}})
	h1, h2, h3 := Holder{Session: "one", Route: "r"}, Holder{Session: "two", Route: "r"}, Holder{Session: "three", Route: "r"}
	t1 := mustAcquire(t, e, h1, Want{Provider: "u"})
	t2 := mustAcquire(t, e, h2, Want{Provider: "u"})
	t3 := mustAcquire(t, e, h3, Want{Provider: "u"})

	e.Publish(Config{key: {Concurrency: 1}})
	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)

	t1.Finish(Finish{})
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters at occupancy 2 = %d, want still waiting", got)
	}
	t2.Finish(Finish{})
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters at the new limit = %d, want still waiting", got)
	}
	t3.Finish(Finish{})
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after occupancy dropped below limit = %d, want 1", got)
	}
	ticket.Finish(Finish{})
}

func TestPublishShrinkKeepsWeakHoldUntilNeeded(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 3}})
	holder := Holder{Session: "weak", Route: "r"}
	held := mustAcquire(t, e, holder, Want{Provider: "u"})
	finishWithHold(t, held, time.Time{}, engineT0.Add(300*time.Second))

	e.Publish(Config{key: {Concurrency: 1}})
	if _, ok := holdForTest(e, holder); !ok {
		t.Fatal("Publish shrink cancelled a weak hold instead of reclaiming it on demand")
	}
	next := mustAcquire(t, e, Holder{Session: "next", Route: "r"}, Want{Provider: "u"})
	if _, ok := holdForTest(e, holder); ok {
		t.Fatal("weak hold was not reclaimed when the next request needed its slot")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after weak reclaim = %d, want 1", got)
	}
	next.Finish(Finish{})
	e.DropHold(holder)
}

func TestWaitFirstAdmissibleInOrder(t *testing.T) {
	clock := newFakeClock(engineT0)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e := newTestEngine(clock)
	e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
	occupantA := mustAcquire(t, e, Holder{Session: "oa", Route: "r"}, Want{Provider: "a"})
	occupantB := mustAcquire(t, e, Holder{Session: "ob", Route: "r"}, Want{Provider: "b"})

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "a"}, {Provider: "b"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	occupantB.Finish(Finish{})

	ticket := requireWaitResult(t, receiveWait(t, out), 1)
	if got := occupancyForTest(e, b); got != 1 {
		t.Fatalf("b occupancy after grant = %d, want 1", got)
	}
	ticket.Finish(Finish{})
	occupantA.Finish(Finish{})
}

func TestSameHolderWaiterUsesOwnHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	holder := Holder{Session: "same", Route: "r"}
	running := mustAcquire(t, e, holder, Want{Provider: "u"})

	out := startWait(t, e, context.Background(),
		waitSpec(holder, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	waitForQueuedWaiters(t, e, 1)
	finishWithHold(t, running, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	if _, ok := holdForTest(e, holder); ok {
		t.Fatal("own hold remained after the same holder's waiter used it")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after own-hold grant = %d, want 1", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after own-hold grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after finish = %d, want 0", got)
	}
}

func TestWaitTimerUsesEarliestWake(t *testing.T) {
	clock := newFakeClock(engineT0)
	rateKey := ScopeKey{Provider: "rate"}
	holdKey := ScopeKey{Provider: "hold"}
	e := newTestEngine(clock)
	e.Publish(Config{
		rateKey: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}},
		holdKey: {Concurrency: 1},
	})
	sent := mustAcquire(t, e, Holder{Session: "rate-user", Route: "r"}, Want{Provider: "rate"})
	dispatchAndFinish(t, sent, nil)
	held := mustAcquire(t, e, Holder{Session: "hold-user", Route: "r"}, Want{Provider: "hold"})
	finishWithHold(t, held, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "waiter", Route: "r"},
			[]Want{{Provider: "rate"}, {Provider: "hold"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)

	// The rate window refills at 60.6s, while the hold turns weak at 60s; the
	// single timer must use the earlier of the two.
	wake := clock.lastTimerForTest()
	if wake == nil {
		t.Fatal("waiting with wakeable state scheduled no timer")
	}
	want := engineT0.Add(60 * time.Second)
	if !wake.at.Equal(want) {
		t.Fatalf("wake timer at %v, want %v", wake.at, want)
	}
	clock.Advance(60 * time.Second)
	ticket := requireWaitResult(t, receiveWait(t, out), 1)
	if got := occupancyForTest(e, holdKey); got != 1 {
		t.Fatalf("hold scope occupancy after weak takeover = %d, want 1", got)
	}
	ticket.Finish(Finish{})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after grant = %d, want 0", got)
	}
}

func TestWaitStaleTimerCallbackSafe(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	holder := Holder{Session: "holder", Route: "r"}
	held := mustAcquire(t, e, holder, Want{Provider: "u"})
	finishWithHold(t, held, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	out1 := startWait(t, e, ctx,
		waitSpec(Holder{Session: "stale", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	stale := clock.lastTimerForTest()
	cancel()
	requireWaitError(t, receiveWait(t, out1), context.Canceled)

	out2 := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "current", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	clock.fireForTest(stale)

	// The stale callback must neither grant early nor disarm the current timer.
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters after stale callback = %d, want 1", got)
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after stale callback = %d, want the strong hold", got)
	}
	clock.Advance(60 * time.Second)
	ticket := requireWaitResult(t, receiveWait(t, out2), 0)
	ticket.Finish(Finish{})
}

// A refill callback that is already due may not have acquired the engine lock
// yet when an unrelated state change reschedules the single timer. The due
// wake must still reach the queued request, and the stale callback must not
// grant a second time.
func TestWaitDueRateWakeSurvivesUnrelatedDispatch(t *testing.T) {
	clock := newFakeClock(engineT0)
	u := ScopeKey{Provider: "u"}
	otherKey := ScopeKey{Provider: "other"}
	e := newTestEngine(clock)
	e.Publish(Config{
		u:        {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
		otherKey: {Concurrency: 1},
	})
	sent := mustAcquire(t, e, Holder{Session: "sent", Route: "r"}, Want{Provider: "u"})
	dispatchAndFinish(t, sent, nil)
	other := mustAcquire(t, e, Holder{Session: "other", Route: "r"}, Want{Provider: "other"})
	defer other.Finish(Finish{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := startWaitAfter(t, e, ctx,
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	due := clock.lastTimerForTest()
	if due == nil {
		t.Fatal("rate-full waiter scheduled no timer")
	}
	clock.set(due.at)
	other.Dispatched()
	clock.fireForTest(due)
	if got := queuedWaitersForTest(e); got != 0 {
		t.Errorf("unrelated dispatch lost the due refill wake at %v; queued waiters = %d", due.at, got)
		cancel()
		requireWaitError(t, receiveWait(t, out), context.Canceled)
		return
	}
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	ticket.Finish(Finish{})
}

func TestWaitRequestedTargetHasNoLimit(t *testing.T) {
	clock := newFakeClock(engineT0)
	limited := ScopeKey{Provider: "limited"}
	e := newTestEngine(clock)
	e.Publish(Config{limited: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "limited"})

	// Both wants are unconfigured while another provider is full: an unlimited
	// request must not queue behind unrelated capacity.
	index, ticket, err := e.Wait(context.Background(),
		WaitSpec{Holder: Holder{Session: "free", Route: "r"},
			Wants: []Want{{Provider: "free-a"}, {Provider: "free-b"}}, Hot: -1},
		engineT0.Add(60*time.Second))
	if err != nil || index != 0 || ticket == nil {
		t.Fatalf("unlimited Wants Wait = (%d, %v, %v), want an accounting ticket", index, ticket, err)
	}
	ticket.Finish(Finish{})
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters for unlimited wants = %d, want 0", got)
	}
	occupant.Finish(Finish{})
}

func TestNoTimerWithoutWaiters(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "u"}: {Concurrency: 1}})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("Publish without waiters scheduled %d timers, want 0", got)
	}
	ticket := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})
	ticket.Dispatched()
	ticket.Finish(Finish{Hold: &Hold{
		StrongUntil: engineT0.Add(60 * time.Second),
		ExpiresAt:   engineT0.Add(300 * time.Second),
	}})
	e.DropHold(Holder{Session: "occupant", Route: "r"})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("Finish/DropHold without waiters scheduled %d timers, want 0", got)
	}

	out := startWait(t, e, context.Background(),
		waitSpec(Holder{Session: "immediate", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(60*time.Second))
	result := receiveWait(t, out)
	requireWaitResult(t, result, 0).Finish(Finish{})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("immediate grant left %d timers, want 0", got)
	}
}

func TestWaitCancelStopsWakeTimer(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "r"}, Want{Provider: "u"})
	finishWithHold(t, occupant, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	out := startWait(t, e, ctx,
		waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1),
		engineT0.Add(400*time.Second))
	waitForQueuedWaiters(t, e, 1)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("timers while waiting = %d, want 1", got)
	}
	cancel()
	requireWaitError(t, receiveWait(t, out), context.Canceled)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timer survived waiter cancellation: %d", got)
	}

	clock.Advance(400 * time.Second)
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after stale clock advance = %d, want 0", got)
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after stale clock advance = %d, want hold 1", got)
	}
	if _, ok := holdForTest(e, Holder{Session: "occupant", Route: "r"}); !ok {
		t.Fatal("hold disappeared after stale clock advance")
	}
	e.DropHold(Holder{Session: "occupant", Route: "r"})
}

func TestWaitStressNoLeak(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 4}})

	// Eight fixed waiters guarantee progress assertions: they never cancel and
	// their deadlines stay out of reach, so every released slot must eventually
	// reach them through a grant.
	const fixed = 8
	const randomWaiters = 24
	var held []*Ticket
	for i := 0; i < 4; i++ {
		held = append(held, mustAcquire(t, e, Holder{Session: "runner", Route: "r"}, Want{Provider: "u"}))
	}

	fixedOuts := make([]<-chan waitCallResult, fixed)
	for i := 0; i < fixed; i++ {
		fixedOuts[i] = startWaitAfter(t, e, context.Background(),
			waitSpec(Holder{Session: fmt.Sprintf("fixed-%d", i), Route: "r"}, []Want{{Provider: "u"}}, -1),
			engineT0.Add(3600*time.Second))
	}

	randomOuts := make([]<-chan waitCallResult, randomWaiters)
	cancels := make([]context.CancelFunc, randomWaiters)
	for i := 0; i < randomWaiters; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		randomOuts[i] = startWait(t, e, ctx,
			waitSpec(Holder{Session: fmt.Sprintf("random-%d", i), Route: "r"}, []Want{{Provider: "u"}}, -1),
			engineT0.Add(time.Duration(10+i%20)*time.Second))
		cancels[i] = cancel
	}
	waitForQueuedWaiters(t, e, fixed+randomWaiters)

	rng := rand.New(rand.NewSource(19))
	var granted int
	finishOne := func(ticket *Ticket) {
		if ticket != nil {
			granted++
			ticket.Finish(Finish{})
		}
	}
	for step := 0; step < randomWaiters; step++ {
		switch rng.Intn(3) {
		case 0:
			cancels[rng.Intn(randomWaiters)]()
		case 1:
			if len(held) > 0 {
				index := rng.Intn(len(held))
				held[index].Finish(Finish{})
				held = append(held[:index], held[index+1:]...)
			}
		case 2:
			clock.Advance(time.Duration(1+rng.Intn(20)) * time.Second)
		}
	}
	// Release the rest, expire every random deadline, and drain grants.
	for _, ticket := range held {
		ticket.Finish(Finish{})
	}
	held = nil
	// The fake clock's Advance runs the engine's wake timers, which expire the
	// short random deadlines and hand the freed slots to the fixed waiters.
	clock.Advance(400 * time.Second)

	// Collect every result without depending on which waiter the engine
	// granted first. A granted ticket occupies its slot until finished, so the
	// drain must keep finishing tickets as they arrive rather than awaiting one
	// specific waiter.
	allResults := make(chan waitCallResult, fixed+randomWaiters)
	for _, out := range fixedOuts {
		go func(out <-chan waitCallResult) { allResults <- <-out }(out)
	}
	for _, out := range randomOuts {
		go func(out <-chan waitCallResult) { allResults <- <-out }(out)
	}
	remaining := fixed + randomWaiters
	for remaining > 0 {
		select {
		case received := <-allResults:
			remaining--
			if received.ticket != nil {
				finishOne(received.ticket)
				continue
			}
			if !errors.Is(received.err, ErrWaitExpired) && !errors.Is(received.err, context.Canceled) {
				t.Fatalf("random waiter error = %v, want deadline or cancellation", received.err)
			}
		case <-time.After(5 * time.Second):
			e.mu.Lock()
			state := e.scopes[key]
			queued := queuedWaitersLockedForTest(e)
			t.Logf("stuck: remaining=%d inflight=%d holds=%d queued=%d len=%d timers=%d",
				remaining, state.inflight, len(e.holds), queued, len(e.waiters), clock.timerCount())
			e.mu.Unlock()
			t.Fatalf("%d waiters did not return", remaining)
		}
	}
	if granted < fixed {
		t.Fatalf("stress granted %d tickets, want at least %d", granted, fixed)
	}
	waitForQueuedWaiters(t, e, 0)
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after stress = %d, want 0", got)
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after stress = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after stress = %d, want 0", got)
	}
}

// TestShrinkRegistrationObservationSurvivesEquality: a request refused at
// registration while the captured excess is live keeps that observation after
// releases reach the new limit and the engine drops its shared snapshot.
func TestShrinkRegistrationObservationSurvivesEquality(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 5}})
	tickets := make([]*Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("reg%d", i), Route: "r"}, Want{Provider: "u"})
		ticket.Dispatched()
		tickets = append(tickets, ticket)
	}
	e.Publish(Config{key: {Concurrency: 2}})

	spec := waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1)
	spec.Shrink = ShrinkWatch{Provider: "u", Until: engineT0.Add(20 * time.Second)}
	out := startWait(t, e, context.Background(), spec, engineT0.Add(60*time.Second))
	// Registration must return the observation before granting anything under
	// the old deadline, so the caller can honor its earlier cache expiry.
	res := receiveWait(t, out)

	// Reach equality: the shared snapshot is dropped, but the waiter already
	// observed it at registration.
	for i := 0; i < 3; i++ {
		tickets[i].Finish(Finish{})
	}
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy at equality = %d, want 2", got)
	}

	tickets[3].Finish(Finish{})
	var observed *ShrinkObserved
	if res.ticket != nil || !errors.As(res.err, &observed) || observed.Excess != 3 {
		t.Fatalf("registration = %+v, want excess 3 without a grant", res)
	}
	for _, ticket := range tickets {
		ticket.Finish(Finish{})
	}
}

// TestShrinkPublicationObservationSurvivesDrain: a waiter already queued when
// the reduction lands receives that excess with its publication wake, even if
// other releases reach equality before the caller reads the result. A waiter
// arriving only after equality never inherits it.
func TestShrinkPublicationObservationSurvivesDrain(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "u"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 5}})
	tickets := make([]*Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("drain%d", i), Route: "r"}, Want{Provider: "u"})
		ticket.Dispatched()
		tickets = append(tickets, ticket)
	}

	spec := waitSpec(Holder{Session: "waiter", Route: "r"}, []Want{{Provider: "u"}}, -1)
	spec.Shrink = ShrinkWatch{Provider: "u", Until: engineT0.Add(20 * time.Second)}
	out := startWaitAfter(t, e, context.Background(), spec, engineT0.Add(60*time.Second))
	e.Publish(Config{key: {Concurrency: 2}})
	for i := 0; i < 3; i++ {
		tickets[i].Finish(Finish{})
	}
	res := receiveWait(t, out)
	var observed *ShrinkObserved
	if res.ticket != nil || !errors.As(res.err, &observed) || observed.Excess != 3 {
		t.Fatalf("publication = %+v, want excess 3 without a grant", res)
	}

	// A fresh waiter after equality sees no stale grace.
	lateSpec := waitSpec(Holder{Session: "late", Route: "r"}, []Want{{Provider: "u"}}, -1)
	lateSpec.Shrink = spec.Shrink
	late := startWaitAfter(t, e, context.Background(), lateSpec, engineT0.Add(60*time.Second))
	tickets[3].Finish(Finish{})
	lateTicket := requireWaitResult(t, receiveWait(t, late), 0)
	lateTicket.Finish(Finish{})
	tickets[4].Finish(Finish{})
}

func TestShrinkObservationBeforeReadyAlternate(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	key := ScopeKey{Provider: "u"}
	e.Publish(Config{key: {Concurrency: 2}})
	for i := range 2 {
		ticket := mustAcquire(t, e, Holder{Session: fmt.Sprint(i), Route: "r"}, Want{Provider: "u"})
		ticket.Dispatched()
		defer ticket.Finish(Finish{})
	}
	holder := Holder{Session: "affine", Route: "r"}
	if full := tryAcquireFull(t, e, holder, Want{Provider: "u"}); full.ShrinkExcess != 0 {
		t.Fatalf("pre-publication excess = %d", full.ShrinkExcess)
	}
	watch := ShrinkWatch{Provider: "u", Until: engineT0.Add(20 * time.Second)}
	e.Publish(Config{key: {Concurrency: 1}})
	ticket, err := e.TryAcquire(holder, Want{Provider: "alternate"}, watch)
	var observed *ShrinkObserved
	if ticket != nil || !errors.As(err, &observed) || observed.Excess != 1 {
		t.Fatalf("ready alternate got ticket %v and error %v instead of excess 1", ticket, err)
	}
	clock.Advance(20 * time.Second)
	ticket, err = e.TryAcquire(holder, Want{Provider: "alternate"}, watch)
	if err != nil || ticket == nil {
		t.Fatalf("expired affinity blocked alternate: %v", err)
	}
	ticket.Finish(Finish{})
}
