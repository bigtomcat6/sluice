package capacity

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Advance only forwards, between clock reads within an engine critical section,
// without delivering callbacks that may already be waiting for the engine lock.
func advanceOnClockReadForTest(e *Engine, clock *fakeClock, read int, at time.Time) func() {
	e.mu.Lock()
	reads := 0
	e.clock.Now = func() time.Time {
		reads++
		if reads == read {
			clock.set(at)
		}
		return clock.Now()
	}
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		e.clock.Now = clock.Now
		e.mu.Unlock()
	}
}

// Regression from the round-1 re-review: the last rate trial sees just before
// refill, but timer selection sees the refill already due and discards its wake.
func TestWaitRefillBecomesDueDuringGrantPass(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{
		{Provider: "u"}:     {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
		{Provider: "other"}: {Concurrency: 1},
	})
	sent := mustAcquire(t, e, Holder{Session: "sent"}, Want{Provider: "u"})
	dispatchAndFinish(t, sent, nil)
	other := mustAcquire(t, e, Holder{Session: "other"}, Want{Provider: "other"})
	defer other.Finish(Finish{})
	deadline := engineT0.Add(60 * time.Second)
	out := startWaitAfter(t, e, context.Background(),
		WaitSpec{Holder: Holder{Session: "waiter"}, Wants: []Want{{Provider: "u"}}, Hot: -1}, deadline)
	due := clock.lastTimerForTest()
	clock.set(due.at.Add(-time.Nanosecond))
	restore := advanceOnClockReadForTest(e, clock, 6, due.at)
	other.Dispatched()
	restore()

	// A coherent earlier snapshot may have rearmed the refill rather than
	// granting it yet. Deliver that timer too, not just the now-stale callback.
	clock.set(due.at)
	clock.fireForTest(due)
	clock.Advance(0)
	if got := queuedWaitersForTest(e); got != 0 {
		t.Errorf("refill wake was lost during the grant pass: %d waiter still queued at %v", got, due.at)
		clock.Advance(deadline.Sub(clock.Now()))
	}
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	ticket.Finish(Finish{})
}

// Every timer entrance shares the same grant/scheduling decision. Sweep the
// forward clock step across its reads, including before the very first timer
// is armed; an old callback alone cannot protect that registration case.
func TestWaitWakeRearmAcrossClockProgress(t *testing.T) {
	for _, event := range []string{"rate", "strong-to-weak", "hold-expiry"} {
		for _, entrance := range []string{"dispatch", "finish", "drop-hold", "acquire", "register", "cancel", "refund", "timer", "publish"} {
			for read := 1; read <= 8; read++ {
				t.Run(fmt.Sprintf("%s/%s/read-%d", event, entrance, read), func(t *testing.T) {
					clock := newFakeClock(engineT0)
					e := newTestEngine(clock)
					cfg := Config{{Provider: "other"}: {Concurrency: 1}}
					dueAt := engineT0.Add(time.Second + 10*time.Millisecond)
					if event == "rate" {
						cfg[ScopeKey{Provider: "u"}] = Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}
					} else {
						cfg[ScopeKey{Provider: "u"}] = Limits{Concurrency: 1}
					}
					e.Publish(cfg)
					held := mustAcquire(t, e, Holder{Session: "held"}, Want{Provider: "u"})
					if event == "rate" {
						dispatchAndFinish(t, held, nil)
					} else {
						expires := engineT0.Add(300 * time.Second)
						if event == "hold-expiry" {
							expires = dueAt
						}
						finishWithHold(t, held, dueAt, expires)
					}
					other := mustAcquire(t, e, Holder{Session: "other"}, Want{Provider: "other"})
					defer other.Finish(Finish{})
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					spec := WaitSpec{Holder: Holder{Session: "waiter"}, Wants: []Want{{Provider: "u"}}, Hot: -1}
					deadline := engineT0.Add(60 * time.Second)
					var out <-chan waitCallResult
					if entrance != "register" {
						out = startWaitAfter(t, e, ctx, spec, deadline)
					}

					var neighbor <-chan waitCallResult
					neighborCtx, cancelNeighbor := context.WithCancel(context.Background())
					defer cancelNeighbor()
					gate := newGateContext()
					if entrance == "cancel" || entrance == "timer" || entrance == "refund" {
						var ctx context.Context = neighborCtx
						neighborDeadline := deadline
						if entrance == "timer" {
							neighborDeadline = dueAt.Add(-time.Nanosecond)
						} else if entrance == "refund" {
							ctx = gate
						}
						neighbor = startWaitAfter(t, e, ctx,
							WaitSpec{Holder: Holder{Session: "neighbor"}, Wants: []Want{{Provider: "other"}}, Hot: -1}, neighborDeadline)
						if entrance == "refund" {
							other.Finish(Finish{})
							<-gate.entered
						}
					}
					oldTimer := clock.lastTimerForTest()
					clock.set(dueAt.Add(-time.Nanosecond))
					restore := advanceOnClockReadForTest(e, clock, read, dueAt)
					switch entrance {
					case "dispatch":
						other.Dispatched()
					case "finish":
						other.Finish(Finish{})
					case "drop-hold":
						e.DropHold(Holder{Session: "unrelated"})
					case "acquire":
						_, err := e.TryAcquire(Holder{Session: "new"}, Want{Provider: "other"})
						mustConcurrencyFull(t, err)
					case "register":
						out = startWait(t, e, ctx, spec, deadline)
						// Wait until registration has completed even if it granted.
						limit := time.Now().Add(2 * time.Second)
						for {
							e.mu.Lock()
							registered := e.waitTimerStop != nil || e.scopes[ScopeKey{Provider: "u"}].rates[0].pending > 0 || e.scopes[ScopeKey{Provider: "u"}].inflight+e.scopes[ScopeKey{Provider: "u"}].pending > 0
							e.mu.Unlock()
							if registered {
								break
							}
							if time.Now().After(limit) {
								t.Fatal("Wait never registered")
							}
							time.Sleep(time.Millisecond)
						}
					case "cancel":
						cancelNeighbor()
						requireWaitError(t, receiveWait(t, neighbor), context.Canceled)
					case "refund":
						gate.cancel()
						requireWaitError(t, receiveWait(t, neighbor), context.Canceled)
					case "timer":
						clock.fireForTest(oldTimer)
						requireWaitError(t, receiveWait(t, neighbor), ErrWaitExpired)
					case "publish":
						e.Publish(cfg)
					}
					restore()
					clock.set(dueAt)
					if oldTimer != nil {
						clock.fireForTest(oldTimer)
					}
					clock.Advance(0)
					if got := queuedWaitersForTest(e); got != 0 {
						t.Errorf("%d waiter still queued at its capacity event after rearm", got)
						cancel()
						res := receiveWait(t, out)
						if res.ticket != nil {
							res.ticket.Finish(Finish{})
						}
						return
					}
					res := receiveWait(t, out)
					if entrance == "publish" && res.err == ErrRepublished {
						// Publication before the event must recheck authorization,
						// not leave the request queued behind a discarded callback.
						requireWaitError(t, res, ErrRepublished)
					} else {
						ticket := requireWaitResult(t, res, 0)
						ticket.Finish(Finish{})
					}
					if got := clock.timerCount(); got != 0 {
						t.Fatalf("%d timers survived the last waiter", got)
					}
				})
			}
		}
	}
}
