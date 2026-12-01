package capacity

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type selectWaitCallResult struct {
	selection Selection
	ticket    *Ticket
	err       error
}

func startWaitSelect(t *testing.T, e *Engine, ctx context.Context, spec SelectWaitSpec, deadline time.Time) <-chan selectWaitCallResult {
	t.Helper()
	out := make(chan selectWaitCallResult, 1)
	go func() {
		selection, ticket, err := e.WaitSelect(ctx, spec, deadline)
		out <- selectWaitCallResult{selection: selection, ticket: ticket, err: err}
	}()
	return out
}

func startWaitSelectAfter(t *testing.T, e *Engine, ctx context.Context, spec SelectWaitSpec, deadline time.Time) <-chan selectWaitCallResult {
	t.Helper()
	out := startWaitSelect(t, e, ctx, spec, deadline)
	waitForQueuedHolder(t, e, spec.Holder)
	return out
}

func receiveWaitSelect(t *testing.T, out <-chan selectWaitCallResult) selectWaitCallResult {
	t.Helper()
	select {
	case result := <-out:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("WaitSelect did not return")
		return selectWaitCallResult{}
	}
}

func requireWaitSelectTicket(t *testing.T, result selectWaitCallResult, provider string) *Ticket {
	t.Helper()
	if result.err != nil {
		t.Fatalf("WaitSelect error = %v, want a ticket", result.err)
	}
	if result.ticket == nil {
		t.Fatal("WaitSelect returned no ticket")
	}
	if result.selection.Want.Provider != provider || result.ticket.provider != provider {
		t.Fatalf("WaitSelect selected %s, ticket %s, want %s",
			result.selection.Want.Provider, result.ticket.provider, provider)
	}
	return result.ticket
}

func requireWaitSelectError(t *testing.T, result selectWaitCallResult, want error) {
	t.Helper()
	if result.ticket != nil {
		t.Fatalf("WaitSelect returned ticket %+v with error %v", result.ticket, result.err)
	}
	if !errors.Is(result.err, want) {
		t.Fatalf("WaitSelect error = %v, want %v", result.err, want)
	}
}

func allocationTreeWaitRoot() SelectNode {
	return selectionGroupForTest("root", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""))
}

func requireAllocationLedgerClean(t *testing.T, e *Engine, keys ...ScopeKey) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, key := range keys {
		state := e.scopes[key]
		if state == nil {
			continue
		}
		if state.pending != 0 || state.inflight != 0 || state.holdCount != 0 {
			t.Fatalf("%+v after wait = pending %d inflight %d holds %d, want 0",
				key, state.pending, state.inflight, state.holdCount)
		}
		for combo := range state.rates {
			if state.rates[combo].pending != 0 {
				t.Fatalf("%+v combo %d rate pending = %d, want 0",
					key, combo, state.rates[combo].pending)
			}
		}
	}
	if len(e.waiters) != 0 {
		t.Fatalf("%d waiters left after wait", len(e.waiters))
	}
}

// TestAllocationWaitRejectsInvalidTree pins that a structurally empty tree is
// a local input error, not a capacity wait: nothing is queued or timed.
func TestAllocationWaitRejectsInvalidTree(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})

	selection, ticket, err := e.WaitSelect(context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"},
			Root: SelectNode{Key: "root", Kind: "balanced"}},
		engineT0.Add(60*time.Second))
	if err == nil {
		t.Fatal("WaitSelect accepted an empty balanced tree")
	}
	var full *Full
	if errors.As(err, &full) {
		t.Fatalf("WaitSelect input error = %T %v, want not capacity full", err, err)
	}
	if ticket != nil || selection.Want.Provider != "" || len(selection.Path) != 0 {
		t.Fatalf("WaitSelect input error returned selection %+v ticket %+v", selection, ticket)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("invalid tree queued %d waiters, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("invalid tree armed %d timers, want 0", got)
	}
}

// TestAllocationWaitSnapshotWaiting pins that queued tree waiters remain
// visible through the existing snapshot contract: each leaf scope counts once,
// while a bound root counts only its one target.
func TestAllocationWaitSnapshotWaiting(t *testing.T) {
	t.Run("bound root names only its target", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		a := ScopeKey{Provider: "a"}
		b := ScopeKey{Provider: "b"}
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		root := SelectNode{Key: "root", Kind: "bound", Children: []SelectNode{
			selectionLeafForTest("a", "a", ""),
		}}
		out := startWaitSelectAfter(t, e, ctx,
			SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))

		snapshot := e.Snapshot(MaxSnapshotHolds)
		if got := snapshotScopeForTest(t, snapshot, a).Waiting; got != 1 {
			t.Fatalf("a waiting = %d, want the bound tree waiter", got)
		}
		if got := snapshotScopeForTest(t, snapshot, b).Waiting; got != 0 {
			t.Fatalf("b waiting = %d, want 0 for a target outside the bound root", got)
		}
		cancel()
		requireWaitSelectError(t, receiveWaitSelect(t, out), context.Canceled)
		occupant.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
	})

	t.Run("first root names only its current entry", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		a := ScopeKey{Provider: "a"}
		b := ScopeKey{Provider: "b"}
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		root := selectionGroupForTest("root", "first",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))
		out := startWaitSelectAfter(t, e, ctx,
			SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))

		snapshot := e.Snapshot(MaxSnapshotHolds)
		if got := snapshotScopeForTest(t, snapshot, a).Waiting; got != 1 {
			t.Fatalf("a waiting = %d, want the current first entry", got)
		}
		if got := snapshotScopeForTest(t, snapshot, b).Waiting; got != 0 {
			t.Fatalf("b waiting = %d, want 0 for a hidden backup", got)
		}
		cancel()
		requireWaitSelectError(t, receiveWaitSelect(t, out), context.Canceled)
		occupant.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
	})

	t.Run("balanced root names every leaf once", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		a := ScopeKey{Provider: "a"}
		b := ScopeKey{Provider: "b"}
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupantA := mustAcquire(t, e, Holder{Session: "occupant-a", Route: "route"}, Want{Provider: "a"})
		occupantB := mustAcquire(t, e, Holder{Session: "occupant-b", Route: "route"}, Want{Provider: "b"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""),
			selectionLeafForTest("a-again", "a", ""))
		out := startWaitSelectAfter(t, e, ctx,
			SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))

		snapshot := e.Snapshot(MaxSnapshotHolds)
		if got := snapshotScopeForTest(t, snapshot, a).Waiting; got != 1 {
			t.Fatalf("a waiting = %d, want one waiter despite the repeated leaf", got)
		}
		if got := snapshotScopeForTest(t, snapshot, b).Waiting; got != 1 {
			t.Fatalf("b waiting = %d, want one", got)
		}
		cancel()
		requireWaitSelectError(t, receiveWaitSelect(t, out), context.Canceled)
		occupantA.Finish(Finish{})
		occupantB.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
	})
}

// TestAllocationWaitImmediateGrant pins that an already sendable frozen tree is
// granted at registration, using the same ratio tie rule as SelectAcquire and
// taking exactly one leaf's ticket.
func TestAllocationWaitImmediateGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e.Publish(Config{a: {Concurrency: 2}, b: {Concurrency: 2}})
	seedsA := seedSelectionTicketsForTest(t, e, "a", "", 1)
	seedsB := seedSelectionTicketsForTest(t, e, "b", "", 1)

	out := startWaitSelect(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: allocationTreeWaitRoot()},
		engineT0.Add(60*time.Second))
	result := receiveWaitSelect(t, out)
	ticket := requireWaitSelectTicket(t, result, "a")
	assertSelectionForTest(t, "immediate grant", result.selection, "a", "",
		[]string{"root", "a"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "ratio"}})
	if pendingA, _, _ := allocationCountsForTest(t, e, a); pendingA != 2 {
		t.Fatalf("a pending after immediate grant = %d, want the seed plus one ticket", pendingA)
	}
	if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 1 {
		t.Fatalf("b pending after immediate grant = %d, want the seed only", pendingB)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after immediate grant = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after immediate grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
	for _, seed := range append(seedsA, seedsB...) {
		seed.Finish(Finish{})
	}
	requireAllocationLedgerClean(t, e, a, b)
}

// TestAllocationWaitRebalancesOnGrant pins that a queued tree is re-evaluated
// against the grant-time ledger: two holds expire at one wake, making both
// members sendable, and the current ratios choose B even though A is first in
// the frozen array.
func TestAllocationWaitRebalancesOnGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e.Publish(Config{a: {Concurrency: 2}, b: {Concurrency: 3}})

	// A is full with one active request and one hold; B is full with one active
	// request and two holds. All three holds expire at the same instant, so the
	// fifth second frees both entries in one grant pass: a 1/2 vs b 1/3.
	wakeAt := engineT0.Add(30 * time.Second)
	activeA := mustAcquire(t, e, Holder{Session: "active-a", Route: "route"}, Want{Provider: "a"})
	heldA := mustAcquire(t, e, Holder{Session: "hold-a", Route: "route"}, Want{Provider: "a"})
	finishWithHold(t, heldA, wakeAt, wakeAt)
	activeB := mustAcquire(t, e, Holder{Session: "active-b", Route: "route"}, Want{Provider: "b"})
	heldB1 := mustAcquire(t, e, Holder{Session: "hold-b1", Route: "route"}, Want{Provider: "b"})
	finishWithHold(t, heldB1, wakeAt, wakeAt)
	heldB2 := mustAcquire(t, e, Holder{Session: "hold-b2", Route: "route"}, Want{Provider: "b"})
	finishWithHold(t, heldB2, wakeAt, wakeAt)

	root := selectionGroupForTest("root", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""))
	deadline := engineT0.Add(60 * time.Second)
	out := startWaitSelectAfter(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
		deadline)
	wake := clock.lastTimerForTest()
	if wake == nil || !wake.at.Equal(wakeAt) {
		t.Fatalf("initial wake = %v, want the shared hold expiry %v", wake, wakeAt)
	}

	clock.Advance(wakeAt.Sub(engineT0))
	result := receiveWaitSelect(t, out)
	ticket := requireWaitSelectTicket(t, result, "b")
	assertSelectionForTest(t, "rebalanced grant", result.selection, "b", "",
		[]string{"root", "b"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})
	if pendingA, _, _ := allocationCountsForTest(t, e, a); pendingA != 1 {
		t.Fatalf("a pending after rebalanced grant = %d, want the active request only", pendingA)
	}
	if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 2 {
		t.Fatalf("b pending after rebalanced grant = %d, want active plus one ticket", pendingB)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after rebalanced grant = %d, want 0", got)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after rebalanced grant = %d, want 0", got)
	}
	ticket.Finish(Finish{})
	activeA.Finish(Finish{})
	activeB.Finish(Finish{})
	requireAllocationLedgerClean(t, e, a, b)
}

// TestAllocationBoundWaitOnlyTarget pins §6.1: a bound root has exactly one
// target, so an idle sibling outside it never receives the ticket, and only
// that target's release or the shared deadline ends the wait.
func TestAllocationBoundWaitOnlyTarget(t *testing.T) {
	root := SelectNode{Key: "root", Kind: "bound", Children: []SelectNode{
		selectionLeafForTest("a", "a", ""),
	}}

	t.Run("idle external member is not granted", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		a := ScopeKey{Provider: "a"}
		b := ScopeKey{Provider: "b"}
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})

		out := startWaitSelectAfter(t, e, context.Background(),
			SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))
		freeB := mustAcquire(t, e, Holder{Session: "other", Route: "route"}, Want{Provider: "b"})
		if got := queuedWaitersForTest(e); got != 1 {
			t.Fatalf("queued bound waiter while b is free = %d, want still waiting for a", got)
		}
		occupant.Finish(Finish{})

		result := receiveWaitSelect(t, out)
		ticket := requireWaitSelectTicket(t, result, "a")
		if freeB.provider != "b" {
			t.Fatalf("external ticket provider = %s, want b", freeB.provider)
		}
		assertSelectionForTest(t, "bound grant", result.selection, "a", "",
			[]string{"root", "a"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "bound"}})
		freeB.Finish(Finish{})
		ticket.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after bound grant = %d, want 0", got)
		}
	})

	t.Run("deadline does not migrate to an idle member", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		a := ScopeKey{Provider: "a"}
		b := ScopeKey{Provider: "b"}
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})

		deadline := engineT0.Add(60 * time.Second)
		out := startWaitSelectAfter(t, e, context.Background(),
			SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
			deadline)
		wake := clock.lastTimerForTest()
		if wake == nil || !wake.at.Equal(deadline) {
			t.Fatalf("bound wake = %v, want only the deadline %v", wake, deadline)
		}
		clock.Advance(60 * time.Second)

		requireWaitSelectError(t, receiveWaitSelect(t, out), ErrWaitExpired)
		if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 0 {
			t.Fatalf("idle b pending after bound deadline = %d, want 0", pendingB)
		}
		if got := occupancyForTest(e, a); got != 1 {
			t.Fatalf("a occupancy after bound deadline = %d, want the occupant only", got)
		}
		occupant.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after bound deadline = %d, want 0", got)
		}
	})
}

// TestAllocationWaitGrantCancellation repeats the three ownership boundaries:
// context cancellation, the shared deadline, and publication. Each result is
// exactly one delivered ticket or one returned ticket, and the granted slot is
// handed to the next waiter without leaving queue, timer, rate or hold state.
func TestAllocationWaitGrantCancellation(t *testing.T) {
	root := SelectNode{Key: "root", Kind: "balanced", Children: []SelectNode{
		selectionLeafForTest("a", "a", ""),
	}}
	config := Config{{Provider: "a"}: {
		Concurrency: 1,
		Rates:       []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 100}},
	}}
	a := ScopeKey{Provider: "a"}

	t.Run("cancellation racing grant refunds to the next waiter", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			clock := newFakeClock(engineT0)
			e := newTestEngine(clock)
			e.Publish(config)
			occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
			gate := newGateContext()
			first := startWaitSelectAfter(t, e, gate, SelectWaitSpec{
				Holder: Holder{Session: "canceled", Route: "route"},
				Root:   root,
			}, engineT0.Add(60*time.Second))
			second := startWaitSelectAfter(t, e, context.Background(), SelectWaitSpec{
				Holder: Holder{Session: "next", Route: "route"},
				Root:   root,
			}, engineT0.Add(120*time.Second))

			occupant.Finish(Finish{})
			<-gate.entered
			gate.cancel()

			firstResult := receiveWaitSelect(t, first)
			requireWaitSelectError(t, firstResult, context.Canceled)
			secondTicket := requireWaitSelectTicket(t, receiveWaitSelect(t, second), "a")
			if got := occupancyForTest(e, a); got != 1 {
				t.Fatalf("iteration %d occupancy after cancellation = %d, want the next ticket", i, got)
			}
			secondTicket.Finish(Finish{})
			requireAllocationLedgerClean(t, e, a)
			if got := clock.timerCount(); got != 0 {
				t.Fatalf("iteration %d timers after cancellation = %d, want 0", i, got)
			}
		}
	})

	t.Run("deadline racing grant refunds without extending the budget", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			clock := newFakeClock(engineT0)
			e := newTestEngine(clock)
			e.Publish(config)
			occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
			gate := newGateContext()
			firstDeadline := engineT0.Add(60 * time.Second)
			first := startWaitSelectAfter(t, e, gate, SelectWaitSpec{
				Holder: Holder{Session: "deadline", Route: "route"},
				Root:   root,
			}, firstDeadline)
			second := startWaitSelectAfter(t, e, context.Background(), SelectWaitSpec{
				Holder: Holder{Session: "later", Route: "route"},
				Root:   root,
			}, engineT0.Add(120*time.Second))

			occupant.Finish(Finish{})
			<-gate.entered
			clock.set(firstDeadline)
			gate.releaseWithoutCancel()

			requireWaitSelectError(t, receiveWaitSelect(t, first), ErrWaitExpired)
			secondTicket := requireWaitSelectTicket(t, receiveWaitSelect(t, second), "a")
			secondTicket.Finish(Finish{})
			requireAllocationLedgerClean(t, e, a)
			if got := clock.timerCount(); got != 0 {
				t.Fatalf("iteration %d timers after deadline race = %d, want 0", i, got)
			}
		}
	})

	t.Run("publication republishes a queued tree without a ticket", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
		out := startWaitSelectAfter(t, e, context.Background(), SelectWaitSpec{
			Holder: Holder{Session: "waiter", Route: "route"},
			Root:   root,
		}, engineT0.Add(60*time.Second))

		e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
		requireWaitSelectError(t, receiveWaitSelect(t, out), ErrRepublished)
		occupant.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a)
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after publication republish = %d, want 0", got)
		}
	})

	t.Run("publication raised limit grants one tree ticket", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
		out := startWaitSelectAfter(t, e, context.Background(), SelectWaitSpec{
			Holder: Holder{Session: "waiter", Route: "route"},
			Root:   root,
		}, engineT0.Add(60*time.Second))

		e.Publish(Config{{Provider: "a"}: {Concurrency: 2}})
		ticket := requireWaitSelectTicket(t, receiveWaitSelect(t, out), "a")
		if got := queuedWaitersForTest(e); got != 0 {
			t.Fatalf("queued waiters after publication grant = %d, want 0", got)
		}
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after publication grant = %d, want 0", got)
		}
		ticket.Finish(Finish{})
		occupant.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a)
	})

	t.Run("publication racing grant grants or republishes exactly once", func(t *testing.T) {
		for i := 0; i < 12; i++ {
			clock := newFakeClock(engineT0)
			e := newTestEngine(clock)
			e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
			occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
			out := startWaitSelectAfter(t, e, context.Background(), SelectWaitSpec{
				Holder: Holder{Session: "waiter", Route: "route"},
				Root:   root,
			}, engineT0.Add(60*time.Second))

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				occupant.Finish(Finish{})
			}()
			go func() {
				defer wg.Done()
				<-start
				e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
			}()
			close(start)

			result := receiveWaitSelect(t, out)
			wg.Wait()
			switch {
			case result.err != nil:
				requireWaitSelectError(t, result, ErrRepublished)
			case result.ticket != nil:
				result.ticket.Finish(Finish{})
			default:
				t.Fatalf("iteration %d publication race returned neither a ticket nor ErrRepublished", i)
			}
			requireAllocationLedgerClean(t, e, a)
			if got := clock.timerCount(); got != 0 {
				t.Fatalf("iteration %d timers after publication race = %d, want 0", i, got)
			}
		}
	})
}

// TestAllocationWaitFrozenTree pins that the queue owns a deep copy of the
// frozen tree: later changes to the caller's child slice, child entries or
// pointed-to Want values cannot change the queued selection.
func TestAllocationWaitFrozenTree(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
	occupantA := mustAcquire(t, e, Holder{Session: "occupant-a", Route: "route"}, Want{Provider: "a"})
	occupantB := mustAcquire(t, e, Holder{Session: "occupant-b", Route: "route"}, Want{Provider: "b"})

	wantA := &Want{Provider: "a"}
	children := []SelectNode{
		{Key: "a", Kind: "leaf", Want: wantA},
		selectionLeafForTest("b", "b", ""),
	}
	root := SelectNode{Key: "root", Kind: "balanced", Children: children}
	out := startWaitSelectAfter(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root},
		engineT0.Add(60*time.Second))

	// Mutate every aliasing boundary of the caller's tree after enqueue, and
	// advance the capacity clock within the same wait budget. Capacity time
	// progress must not rebuild the frozen structure.
	wantA.Provider = "b"
	children[0] = SelectNode{Key: "mutated", Kind: "leaf", Want: &Want{Provider: "b"}}
	root.Children = root.Children[:1]
	clock.Advance(30 * time.Second)

	occupantA.Finish(Finish{})
	result := receiveWaitSelect(t, out)
	ticket := requireWaitSelectTicket(t, result, "a")
	assertSelectionForTest(t, "frozen grant", result.selection, "a", "",
		[]string{"root", "a"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "ratio"}})
	if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 1 {
		t.Fatalf("b pending after frozen grant = %d, want the occupant only", pendingB)
	}
	occupantB.Finish(Finish{})
	ticket.Finish(Finish{})
	requireAllocationLedgerClean(t, e, a, b)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after frozen grant = %d, want 0", got)
	}
}

// TestAllocationWaitLegacyCoexistence pins that the tree queue shares the
// existing priority rules without changing them: a legacy waiter's hot target
// still wins its wake, and ordinary waiters stay FIFO across both kinds.
func TestAllocationWaitLegacyCoexistence(t *testing.T) {
	root := SelectNode{Key: "root", Kind: "bound", Children: []SelectNode{
		selectionLeafForTest("a", "a", ""),
	}}
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}

	t.Run("legacy hot keeps priority over an earlier tree waiter", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{a: {Concurrency: 1}, b: {Concurrency: 1}})
		occupantA := mustAcquire(t, e, Holder{Session: "occupant-a", Route: "route"}, Want{Provider: "a"})
		occupantB := mustAcquire(t, e, Holder{Session: "occupant-b", Route: "route"}, Want{Provider: "b"})

		treeOut := startWaitSelectAfter(t, e, context.Background(),
			SelectWaitSpec{Holder: Holder{Session: "tree", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))
		hotSpec := WaitSpec{
			Holder: Holder{Session: "hot", Route: "route"},
			Wants:  []Want{{Provider: "b"}, {Provider: "a"}},
			Hot:    1,
		}
		hotOut := startWaitAfter(t, e, context.Background(), hotSpec, engineT0.Add(60*time.Second))

		occupantA.Finish(Finish{})
		hotTicket := requireWaitResult(t, receiveWait(t, hotOut), 1)
		if hotTicket.provider != "a" {
			t.Fatalf("hot ticket provider = %s, want a", hotTicket.provider)
		}
		if got := queuedWaitersForTest(e); got != 1 {
			t.Fatalf("queued waiters after hot grant = %d, want the tree waiter", got)
		}
		hotTicket.Finish(Finish{})

		treeTicket := requireWaitSelectTicket(t, receiveWaitSelect(t, treeOut), "a")
		if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 1 {
			t.Fatalf("b pending while only a is bound = %d, want the occupant only", pendingB)
		}
		treeTicket.Finish(Finish{})
		occupantB.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a, b)
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after mixed hot grant = %d, want 0", got)
		}
	})

	t.Run("ordinary legacy and tree waiters keep FIFO order", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{a: {Concurrency: 1}})
		occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})

		treeOut := startWaitSelectAfter(t, e, context.Background(),
			SelectWaitSpec{Holder: Holder{Session: "tree", Route: "route"}, Root: root},
			engineT0.Add(60*time.Second))
		legacySpec := WaitSpec{Holder: Holder{Session: "legacy", Route: "route"}, Wants: []Want{{Provider: "a"}}, Hot: -1}
		legacyOut := startWaitAfter(t, e, context.Background(), legacySpec, engineT0.Add(60*time.Second))

		occupant.Finish(Finish{})
		treeTicket := requireWaitSelectTicket(t, receiveWaitSelect(t, treeOut), "a")
		if got := queuedWaitersForTest(e); got != 1 {
			t.Fatalf("queued waiters after FIFO tree grant = %d, want the legacy waiter", got)
		}
		treeTicket.Finish(Finish{})
		legacyTicket := requireWaitResult(t, receiveWait(t, legacyOut), 0)
		legacyTicket.Finish(Finish{})
		requireAllocationLedgerClean(t, e, a)
		if got := clock.timerCount(); got != 0 {
			t.Fatalf("timers after FIFO grant = %d, want 0", got)
		}
	})
}

// TestAllocationWaitWakesEveryLeaf pins the queued wake computation: with A
// concurrency-full (no RetryAt), B rate-full late and C rate-full first, the
// single timer must use C's refill instead of the first entry's nil reason or
// the shared deadline.
func TestAllocationWaitWakesEveryLeaf(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	c := ScopeKey{Provider: "c"}
	e.Publish(Config{
		a: {Concurrency: 1},
		b: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}},
		c: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
	})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
	sentB := mustAcquire(t, e, Holder{Session: "sent-b", Route: "route"}, Want{Provider: "b"})
	dispatchAndFinish(t, sentB, nil)
	sentC := mustAcquire(t, e, Holder{Session: "sent-c", Route: "route"}, Want{Provider: "c"})
	dispatchAndFinish(t, sentC, nil)

	root := selectionGroupForTest("root", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""),
		selectionLeafForTest("c", "c", ""))
	deadline := engineT0.Add(120 * time.Second)
	out := startWaitSelectAfter(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root}, deadline)

	// Per-second usage expires at 1.01s; per-minute usage at 60.6s. A has no
	// retry instant at all, so only a scan of every leaf can pick 1.01s.
	refill := engineT0.Add(time.Second + 10*time.Millisecond)
	wake := clock.lastTimerForTest()
	if wake == nil || !wake.at.Equal(refill) {
		t.Fatalf("queued wake = %v, want the earliest leaf refill %v (deadline %v)", wake, refill, deadline)
	}
	clock.Advance(refill.Sub(engineT0))

	result := receiveWaitSelect(t, out)
	ticket := requireWaitSelectTicket(t, result, "c")
	assertSelectionForTest(t, "refill grant", result.selection, "c", "",
		[]string{"root", "c"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "c", Comparison: "count"}})
	if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 0 {
		t.Fatalf("b pending after c refill grant = %d, want 0", pendingB)
	}
	ticket.Finish(Finish{})
	occupant.Finish(Finish{})
	requireAllocationLedgerClean(t, e, a, b, c)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after leaf refill grant = %d, want 0", got)
	}
}

// TestAllocationWaitWakeIgnoresHiddenBackup pins that a first node's hidden
// HTTP backup cannot become the current entry because its rate timer moved the
// clock: only the exposed current entry and the deadline may schedule a wake.
func TestAllocationWaitWakeIgnoresHiddenBackup(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	a := ScopeKey{Provider: "a"}
	b := ScopeKey{Provider: "b"}
	e.Publish(Config{
		a: {Concurrency: 1},
		b: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
	})
	occupant := mustAcquire(t, e, Holder{Session: "occupant", Route: "route"}, Want{Provider: "a"})
	sentB := mustAcquire(t, e, Holder{Session: "sent-b", Route: "route"}, Want{Provider: "b"})
	dispatchAndFinish(t, sentB, nil)

	root := selectionGroupForTest("root", "first",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""))
	deadline := engineT0.Add(60 * time.Second)
	out := startWaitSelectAfter(t, e, context.Background(),
		SelectWaitSpec{Holder: Holder{Session: "waiter", Route: "route"}, Root: root}, deadline)

	wake := clock.lastTimerForTest()
	if wake == nil || !wake.at.Equal(deadline) {
		t.Fatalf("first wake = %v, want the deadline %v while the backup stays hidden", wake, deadline)
	}
	// The backup's own refill is earlier than the deadline, but it must not
	// become this first node's current entry just because the clock advanced.
	clock.set(engineT0.Add(time.Second + 10*time.Millisecond))
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("hidden backup changed the queue at its refill: queued = %d, want 1", got)
	}
	if pendingB, _, _ := allocationCountsForTest(t, e, b); pendingB != 0 {
		t.Fatalf("hidden b pending after refill instant = %d, want 0", pendingB)
	}

	clock.Advance(deadline.Sub(clock.Now()))
	requireWaitSelectError(t, receiveWaitSelect(t, out), ErrWaitExpired)
	occupant.Finish(Finish{})
	requireAllocationLedgerClean(t, e, a, b)
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("timers after hidden-backup deadline = %d, want 0", got)
	}
}
