package capacity

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// switchProjection puts every provider used by these tests on one origin, so a
// request for any of them is an account switch while another is active.
func switchProjection(on bool) UpstreamConfig {
	return UpstreamConfig{AccountExclusive: on, ProviderUpstreams: map[string]string{
		"a": "https://same.invalid",
		"b": "https://same.invalid",
		"c": "https://same.invalid",
	}}
}

// splitSwitchProjection keeps B on a different origin so its concurrency or
// rate state can be filled before B is moved onto the exclusive origin.
func splitSwitchProjection() UpstreamConfig {
	return UpstreamConfig{AccountExclusive: true, ProviderUpstreams: map[string]string{
		"a": "https://same.invalid",
		"b": "https://other.invalid",
		"c": "https://same.invalid",
	}}
}

func requireEntryFull(t *testing.T, entry EntryLoad, retry bool) *Full {
	t.Helper()
	if entry.Full == nil {
		t.Fatalf("entry %+v was not full", entry.Want)
	}
	if (entry.Full.RetryAt != nil) != retry {
		t.Fatalf("full entry RetryAt = %v, want retry=%t", entry.Full.RetryAt, retry)
	}
	return entry.Full
}

func requireFullError(t *testing.T, err error, retry bool) *Full {
	t.Helper()
	var full *Full
	if !errors.As(err, &full) || full == nil {
		t.Fatalf("error = %v, want *Full", err)
	}
	if (full.RetryAt != nil) != retry {
		t.Fatalf("Full.RetryAt = %v, want retry=%t", full.RetryAt, retry)
	}
	return full
}

// A request that only asks for the inactive account of one origin is a switch
// waiter: concurrency and rate allow it, only the active account does not. Once
// it is queued, later admissions to the active account must not keep the origin
// alive forever; the origin drains and the switch waiter takes it immediately.
func TestAccountExclusiveSwitchWaiterGatesNewActiveAdmissions(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(nil, exclusiveProjection(true))

	a1 := accountAcquire(t, e, "a", "one")
	a2 := accountAcquire(t, e, "a", "one")
	if !a1.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("an already admitted A send lost its authorization")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deadline := engineT0.Add(60 * time.Second)
	switchOut := startWaitAfter(t, e, ctx, WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1}, deadline)

	inspection := e.Inspect(Holder{Session: "late"}, []Want{accountWant("a", "one"), accountWant("b", "two")})
	requireEntryFull(t, inspection.Entries[0], false)
	requireEntryFull(t, inspection.Entries[1], false)

	newcomer := Holder{Session: "late"}
	if _, err := e.TryAcquire(newcomer, accountWant("a", "one")); err == nil {
		t.Fatal("a later A TryAcquire was admitted while a B switch waiter was queued")
	}
	leaf := SelectNode{Key: "a", Kind: "leaf", Want: wantPtr(accountWant("a", "one"))}
	if _, _, err := e.SelectAcquire(newcomer, leaf); err == nil {
		t.Fatal("a later A SelectAcquire was admitted while a B switch waiter was queued")
	}

	// Hot priority must not let a newer A waiter bypass the switch waiter.
	hotOut := startWaitAfter(t, e, ctx, WaitSpec{Holder: Holder{Session: "hot"}, Wants: []Want{accountWant("a", "one")}, Hot: 0}, deadline)
	select {
	case result := <-hotOut:
		if result.ticket != nil {
			result.ticket.Finish(Finish{})
		}
		t.Fatalf("hot A waiter was granted while B waited: %+v", result)
	default:
	}

	// Earlier admitted A traffic is unaffected and drains normally. The switch
	// must wait for the whole origin, not just one ticket.
	a1.Finish(Finish{})
	select {
	case result := <-switchOut:
		if result.ticket != nil {
			result.ticket.Finish(Finish{})
		}
		t.Fatalf("B was granted with an A ticket still live: %+v", result)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := e.TryAcquire(newcomer, accountWant("a", "one")); err == nil {
		t.Fatal("a later A arrival slipped in between A completions")
	}

	// The last release hands the empty origin to B synchronously, ahead of the
	// already queued hot A request.
	a2.Finish(Finish{})
	switchTicket := requireWaitResult(t, receiveWait(t, switchOut), 0)
	if !switchTicket.AuthorizeSend("b", "m", "https://same.invalid", "two") {
		t.Fatal("granted B ticket was not authorized to send")
	}

	// Symmetric: with B now active, A is the inactive account again.
	if _, err := e.TryAcquire(newcomer, accountWant("a", "one")); err == nil {
		t.Fatal("A was admitted while B was the active account")
	}

	cancel()
	requireWaitError(t, receiveWait(t, hotOut), context.Canceled)

	// Once B has finished and nothing is queued, the origin is free again.
	switchTicket.Finish(Finish{})
	after := mustAcquire(t, e, Holder{Session: "after"}, accountWant("a", "one"))
	after.Finish(Finish{})
}

// The handoff is symmetric, and multiple waiters leave one at a time in queue
// order instead of letting a new active-account arrival extend the origin.
func TestAccountExclusiveSwitchHandoffIsSymmetricAndOrdered(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(nil, switchProjection(true))

	b := accountAcquire(t, e, "b", "two")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deadline := engineT0.Add(60 * time.Second)
	aOut := startWaitAfter(t, e, ctx, WaitSpec{Holder: Holder{Session: "switch-a"}, Wants: []Want{accountWant("a", "one")}, Hot: -1}, deadline)
	cOut := startWaitAfter(t, e, ctx, WaitSpec{Holder: Holder{Session: "switch-c"}, Wants: []Want{accountWant("c", "three")}, Hot: -1}, deadline)

	inspection := e.Inspect(Holder{Session: "probe"}, []Want{accountWant("b", "two"), accountWant("a", "one"), accountWant("c", "three")})
	for index := range inspection.Entries {
		requireEntryFull(t, inspection.Entries[index], false)
	}
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("b", "two")); err == nil {
		t.Fatal("a new B arrival took the origin while A and C waited to switch")
	}

	b.Finish(Finish{})
	aTicket := requireWaitResult(t, receiveWait(t, aOut), 0)
	if !aTicket.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("first switch ticket was not authorized")
	}
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
		t.Fatal("a later A arrival was admitted while C still waited")
	}
	requireEntryFull(t, e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0], false)

	aTicket.Finish(Finish{})
	cTicket := requireWaitResult(t, receiveWait(t, cOut), 0)
	if !cTicket.AuthorizeSend("c", "m", "https://same.invalid", "three") {
		t.Fatal("second switch ticket was not authorized")
	}
	cTicket.Finish(Finish{})

	after := mustAcquire(t, e, Holder{Session: "after"}, accountWant("a", "one"))
	after.Finish(Finish{})
}

// Concurrency-full alternate: the queued request cannot use the empty origin
// yet, so it must not hold back active-account traffic. Once the alternate
// frees, the same queued request starts gating and takes the handoff.
func TestAccountExclusiveSwitchFullAlternateDoesNotGate(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	cfg := Config{{Provider: "b"}: {Concurrency: 1}}
	e.Publish(cfg, splitSwitchProjection())

	a := accountAcquire(t, e, "a", "one")
	busyB := accountAcquire(t, e, "b", "two")
	e.Publish(cfg, switchProjection(true))

	out := startWaitAfter(t, e, context.Background(),
		WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
		engineT0.Add(60*time.Second))
	if entry := e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0]; entry.Full != nil {
		t.Fatalf("concurrency-full alternate still gated the active account: %+v", entry)
	}
	newA := mustAcquire(t, e, Holder{Session: "new-a"}, accountWant("a", "one"))
	newA.Finish(Finish{})

	busyB.Finish(Finish{})
	requireEntryFull(t, e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0], false)
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
		t.Fatal("the alternate became eligible but the active account was still admitted")
	}

	a.Finish(Finish{})
	bTicket := requireWaitResult(t, receiveWait(t, out), 0)
	if !bTicket.AuthorizeSend("b", "m", "https://same.invalid", "two") {
		t.Fatal("granted switch ticket was not authorized")
	}
	bTicket.Finish(Finish{})
}

// A waiter that can also use the active account is not a switch waiter. Even
// while it is queued behind a rate-full active account, new active admissions
// keep their natural rate-full reason rather than an exclusivity hold.
func TestAccountExclusiveSwitchActiveEligibleWaiterDoesNotGate(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{
		{Provider: "a"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 2}}},
	}, exclusiveProjection(true))

	sent := accountAcquire(t, e, "a", "one")
	dispatchAndFinish(t, sent, nil)
	live := accountAcquire(t, e, "a", "one")

	out := startWaitAfter(t, e, context.Background(),
		WaitSpec{Holder: Holder{Session: "either"}, Wants: []Want{accountWant("a", "one"), accountWant("b", "two")}, Hot: -1},
		engineT0.Add(60*time.Second))
	requireEntryFull(t, e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0], true)
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
		t.Fatal("rate-full A admission unexpectedly succeeded")
	} else {
		requireFullError(t, err, true)
	}

	live.Finish(Finish{})
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	ticket.Finish(Finish{})
}

// Rate-full alternate behaves like a concurrency-full one: no gate until the
// refill makes the switch possible, then the waiter takes the handoff.
func TestAccountExclusiveSwitchRateFullAlternateWaitsForRefill(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	cfg := Config{{Provider: "b"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}}}
	e.Publish(cfg, splitSwitchProjection())
	busyB := accountAcquire(t, e, "b", "two")
	dispatchAndFinish(t, busyB, nil)
	e.Publish(cfg, switchProjection(true))
	a := accountAcquire(t, e, "a", "one")

	out := startWaitAfter(t, e, context.Background(),
		WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
		engineT0.Add(120*time.Second))
	if entry := e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0]; entry.Full != nil {
		t.Fatalf("rate-full alternate still gated the active account: %+v", entry)
	}
	early := mustAcquire(t, e, Holder{Session: "new-a"}, accountWant("a", "one"))
	early.Finish(Finish{})

	clock.Advance(61 * time.Second)
	requireEntryFull(t, e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0], false)
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
		t.Fatal("rate refill made the switch eligible but A was still admitted")
	}

	a.Finish(Finish{})
	ticket := requireWaitResult(t, receiveWait(t, out), 0)
	ticket.Finish(Finish{})
}

// The original shared wait budget still bounds a switch waiter. An active
// stream older than that budget keeps its authorization and resumes as soon as
// the switch waiter expires.
func TestAccountExclusiveSwitchExpiryLetsActiveStreamContinue(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "a"}: {Concurrency: 2}}, exclusiveProjection(true))
	stream := accountAcquire(t, e, "a", "one")
	stream.Dispatched()

	deadline := engineT0.Add(60 * time.Second)
	out := startWaitAfter(t, e, context.Background(),
		WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1}, deadline)
	requireEntryFull(t, e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0], false)

	clock.Advance(60 * time.Second)
	requireWaitError(t, receiveWait(t, out), ErrWaitExpired)
	if !stream.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("active stream lost its authorization when the switch waiter expired")
	}
	if entry := e.Inspect(Holder{Session: "probe"}, []Want{accountWant("a", "one")}).Entries[0]; entry.Full != nil {
		t.Fatalf("expired switch waiter still gated the active account: %+v", entry)
	}

	resumed := mustAcquire(t, e, Holder{Session: "resumed"}, accountWant("a", "one"))
	resumed.Finish(Finish{})
	stream.Finish(Finish{})
}

// Cancellation, publication and disabling exclusivity all remove the pending
// handoff without waiting for the active account to drain.
func TestAccountExclusiveSwitchWaiterLifecycleClearsGate(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(nil, exclusiveProjection(true))
		a := accountAcquire(t, e, "a", "one")
		ctx, cancel := context.WithCancel(context.Background())
		out := startWaitAfter(t, e, ctx,
			WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
			engineT0.Add(60*time.Second))
		if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
			t.Fatal("A was admitted while the switch waiter was queued")
		}
		cancel()
		requireWaitError(t, receiveWait(t, out), context.Canceled)
		next := mustAcquire(t, e, Holder{Session: "probe"}, accountWant("a", "one"))
		next.Finish(Finish{})
		a.Finish(Finish{})
	})

	t.Run("publish", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(nil, exclusiveProjection(true))
		a := accountAcquire(t, e, "a", "one")
		out := startWaitAfter(t, e, context.Background(),
			WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
			engineT0.Add(60*time.Second))
		if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
			t.Fatal("A was admitted while the switch waiter was queued")
		}
		e.Publish(nil, exclusiveProjection(true))
		requireWaitError(t, receiveWait(t, out), ErrRepublished)
		next := mustAcquire(t, e, Holder{Session: "probe"}, accountWant("a", "one"))
		next.Finish(Finish{})
		a.Finish(Finish{})
	})

	t.Run("disable", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(nil, exclusiveProjection(true))
		a := accountAcquire(t, e, "a", "one")
		out := startWaitAfter(t, e, context.Background(),
			WaitSpec{Holder: Holder{Session: "switch"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
			engineT0.Add(60*time.Second))
		if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
			t.Fatal("A was admitted while the switch waiter was queued")
		}
		e.Publish(nil, exclusiveProjection(false))
		bTicket := requireWaitResult(t, receiveWait(t, out), 0)
		bTicket.Finish(Finish{})
		next := mustAcquire(t, e, Holder{Session: "probe"}, accountWant("a", "one"))
		next.Finish(Finish{})
		a.Finish(Finish{})
	})
}

// A tree waiter follows the same gate and handoff as a legacy want list.
func TestAccountExclusiveSwitchWaitSelectHandsOff(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(nil, switchProjection(true))
	a := accountAcquire(t, e, "a", "one")
	leaf := func(provider, key string) SelectNode {
		want := accountWant(provider, key)
		return SelectNode{Key: provider, Kind: "leaf", Want: &want}
	}
	root := SelectNode{Key: "pool", Kind: "sequential", Children: []SelectNode{leaf("b", "two"), leaf("c", "three")}}
	out := startWaitSelectAfter(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "tree"}, Root: root},
		engineT0.Add(60*time.Second))
	if _, err := e.TryAcquire(Holder{Session: "probe"}, accountWant("a", "one")); err == nil {
		t.Fatal("A was admitted while a tree switch waiter was queued")
	}

	a.Finish(Finish{})
	ticket := requireWaitSelectTicket(t, receiveWaitSelect(t, out), "b")
	ticket.Finish(Finish{})
}

// A request that was already queued before the switch waiter keeps its normal
// order. A slot freed on the still-active account must serve it instead of
// staying closed for every queued request.
func TestAccountExclusiveSwitchEarlierActiveWaiterKeepsFreedSlot(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "a"}: {Concurrency: 2}}, switchProjection(true))

	a1 := accountAcquire(t, e, "a", "one")
	a2 := accountAcquire(t, e, "a", "one")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	deadline := engineT0.Add(60 * time.Second)
	olderOut := startWaitAfter(t, e, ctx,
		WaitSpec{Holder: Holder{Session: "older-a"}, Wants: []Want{accountWant("a", "one")}, Hot: -1}, deadline)
	switchOut := startWaitAfter(t, e, ctx,
		WaitSpec{Holder: Holder{Session: "switch-b"}, Wants: []Want{accountWant("b", "two")}, Hot: -1}, deadline)

	a1.Finish(Finish{})
	olderTicket := requireWaitResult(t, receiveWait(t, olderOut), 0)
	if !olderTicket.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("earlier active-account waiter lost authorization")
	}
	select {
	case result := <-switchOut:
		if result.ticket != nil {
			result.ticket.Finish(Finish{})
		}
		t.Fatalf("switch waiter took the origin before the earlier A waiter: %+v", result)
	default:
	}

	olderTicket.Finish(Finish{})
	a2.Finish(Finish{})
	switchTicket := requireWaitResult(t, receiveWait(t, switchOut), 0)
	if !switchTicket.AuthorizeSend("b", "m", "https://same.invalid", "two") {
		t.Fatal("granted switch ticket was not authorized to send")
	}
	switchTicket.Finish(Finish{})
}

// Hot priority may not preempt the oldest queued switch waiter during the
// drain or the empty-origin handoff. Once that handoff is taken, ordinary hot
// priority still grants the remaining waiter.
func TestAccountExclusiveSwitchHotLaterWaiterDoesNotPreemptHandoff(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(nil, switchProjection(true))

	a := accountAcquire(t, e, "a", "one")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deadline := engineT0.Add(60 * time.Second)
	oldestOut := startWaitAfter(t, e, ctx,
		WaitSpec{Holder: Holder{Session: "oldest-b"}, Wants: []Want{accountWant("b", "two")}, Hot: -1}, deadline)
	hotOut := startWaitAfter(t, e, ctx,
		WaitSpec{Holder: Holder{Session: "hot-c"}, Wants: []Want{accountWant("c", "three")}, Hot: 0}, deadline)

	a.Finish(Finish{})
	select {
	case result := <-oldestOut:
		oldest := requireWaitResult(t, result, 0)
		if !oldest.AuthorizeSend("b", "m", "https://same.invalid", "two") {
			t.Fatal("oldest handoff ticket was not authorized")
		}
		select {
		case result := <-hotOut:
			if result.ticket != nil {
				result.ticket.Finish(Finish{})
			}
			t.Fatalf("later hot waiter preempted the oldest handoff: %+v", result)
		default:
		}
		oldest.Finish(Finish{})
		hot := requireWaitResult(t, receiveWait(t, hotOut), 0)
		hot.Finish(Finish{})
	case result := <-hotOut:
		if result.ticket != nil {
			result.ticket.Finish(Finish{})
		}
		t.Fatalf("later hot waiter preempted the oldest handoff: %+v", result)
	case <-time.After(time.Second):
		t.Fatal("oldest switch waiter was not granted after the origin drained")
	}
}

// Cancellation is visible to the engine only when the waiting goroutine takes
// the lock. Until then a canceled waiter must not close the gate nor receive
// the handoff, and its exit must still wake the queue.
func TestAccountExclusiveSwitchCanceledWaiterIsIgnoredBeforeRemoval(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(nil, switchProjection(true))
	origin := "https://same.invalid"

	a := accountAcquire(t, e, "a", "one")
	ctx, cancel := context.WithCancel(context.Background())
	out := startWaitAfter(t, e, ctx,
		WaitSpec{Holder: Holder{Session: "canceled"}, Wants: []Want{accountWant("b", "two")}, Hot: -1},
		engineT0.Add(60*time.Second))

	e.mu.Lock()
	cancel()
	// The waiting goroutine is blocked on e.mu, so this is exactly the window
	// where a canceled waiter is still in the queue.
	if !e.accountAdmissionAllowedLocked(accountWant("a", "one"), clock.Now(), nil, nil) {
		e.mu.Unlock()
		t.Fatal("canceled switch waiter still closed the active account")
	}
	a.finishLocked(Finish{}, clock.Now())
	e.grantLocked(clock.Now())
	if group := e.groups[origin]; group != nil {
		e.mu.Unlock()
		t.Fatalf("canceled waiter took the handoff: %+v", group.accounts)
	}
	e.mu.Unlock()

	requireWaitError(t, receiveWait(t, out), context.Canceled)
	next := mustAcquire(t, e, Holder{Session: "after"}, accountWant("a", "one"))
	next.Finish(Finish{})
}

// If B cancels after the queue has already passed over A, a fresh gate check
// must not let a newcomer take the last A slot ahead of that queued request.
func TestAccountExclusiveSwitchCancelDuringArrivalPreservesQueuePriority(t *testing.T) {
	for _, entry := range []string{"TryAcquire", "SelectAcquire", "Wait", "WaitSelect"} {
		t.Run(entry, func(t *testing.T) {
			clock := newFakeClock(engineT0)
			e := newTestEngine(clock)
			e.Publish(Config{{Provider: "a"}: {Concurrency: 2}}, switchProjection(true))
			active := accountAcquire(t, e, "a", "one")
			defer active.Finish(Finish{})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switchCtx, cancelSwitch := context.WithCancel(ctx)
			defer cancelSwitch()
			deadline := engineT0.Add(60 * time.Second)
			a := accountWant("a", "one")
			leaf := SelectNode{Key: "a", Kind: "leaf", Want: &a}
			switchOut := startWaitAfter(t, e, switchCtx,
				WaitSpec{Holder: Holder{Session: "switch-b"}, Wants: []Want{accountWant("b", "two")}, Hot: -1}, deadline)
			olderOut := startWaitAfter(t, e, ctx,
				WaitSpec{Holder: Holder{Session: "queued-a"}, Wants: []Want{a}, Hot: -1}, deadline)

			// The first read starts the arrival and the second re-arms the
			// wake timer. B cannot remove itself while that arrival holds e.mu.
			e.mu.Lock()
			reads := 0
			e.clock.Now = func() time.Time {
				reads++
				if reads == 2 {
					cancelSwitch()
				}
				return clock.Now()
			}
			e.mu.Unlock()

			newcomer := Holder{Session: "new-a"}
			var ticket *Ticket
			var err error
			var receiveNew func() *Ticket
			switch entry {
			case "TryAcquire":
				ticket, err = e.TryAcquire(newcomer, a)
			case "SelectAcquire":
				_, ticket, err = e.SelectAcquire(newcomer, leaf)
			case "Wait":
				out := startWaitAfter(t, e, ctx, WaitSpec{Holder: newcomer, Wants: []Want{a}, Hot: -1}, deadline)
				receiveNew = func() *Ticket { return requireWaitResult(t, receiveWait(t, out), 0) }
			case "WaitSelect":
				out := startWaitSelectAfter(t, e, ctx, SelectWaitSpec{Holder: newcomer, Root: leaf}, deadline)
				receiveNew = func() *Ticket { return requireWaitSelectTicket(t, receiveWaitSelect(t, out), "a") }
			}
			if ticket != nil {
				ticket.Finish(Finish{})
				t.Fatal("new A took the last slot before queued A")
			}
			if receiveNew == nil {
				requireFullError(t, err, false)
			}
			requireWaitError(t, receiveWait(t, switchOut), context.Canceled)
			older := requireWaitResult(t, receiveWait(t, olderOut), 0)
			older.Finish(Finish{})
			if receiveNew != nil {
				receiveNew().Finish(Finish{})
			}
		})
	}
}

// BenchmarkAccountExclusiveSwitchGateManyActiveWaiters keeps the gate's hold
// observation proportional to actual switch candidates rather than every
// queued request. A regression here shows up as one global sort per waiter.
func BenchmarkAccountExclusiveSwitchGateManyActiveWaiters(b *testing.B) {
	e := newTestEngine(newFakeClock(engineT0))
	e.Publish(Config{{Provider: "a"}: {Concurrency: 1}}, switchProjection(true))
	active, err := e.TryAcquire(Holder{Session: "active"}, accountWant("a", "one"))
	if err != nil || active == nil {
		b.Fatalf("active acquire: %v", err)
	}
	defer active.Finish(Finish{})

	scope := &scopeState{concurrency: 1}
	e.ledger[ScopeKey{Provider: "cached"}] = scope
	e.mu.Lock()
	for i := 0; i < 512; i++ {
		holder := Holder{Session: fmt.Sprintf("hold-%d", i)}
		e.holds[holder] = &holdRecord{
			holder:    holder,
			seq:       uint64(i),
			strong:    engineT0.Add(-time.Second),
			expiresAt: engineT0.Add(time.Hour),
			scopes:    []*scopeState{scope},
		}
	}
	for i := 0; i < 120; i++ {
		e.waitSeq++
		e.waiters = append(e.waiters, &waiter{
			holder:   Holder{Session: fmt.Sprintf("wait-%d", i)},
			wants:    []Want{accountWant("a", "one")},
			hot:      -1,
			deadline: engineT0.Add(time.Hour),
			ch:       make(chan waitResult, 1),
			order:    e.waitSeq,
		})
	}
	e.mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	wants := []Want{accountWant("a", "one")}
	for i := 0; i < b.N; i++ {
		if entry := e.Inspect(Holder{Session: "probe"}, wants).Entries[0]; entry.Full == nil {
			b.Fatal("active account unexpectedly admitted")
		}
	}
}

func wantPtr(w Want) *Want { return &w }
