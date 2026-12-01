package capacity

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func snapshotScopeForTest(t *testing.T, snapshot Snapshot, key ScopeKey) ScopeSnapshot {
	t.Helper()
	for _, scope := range snapshot.Scopes {
		if scope.Key == key {
			return scope
		}
	}
	t.Fatalf("snapshot has no scope %+v: %+v", key, snapshot.Scopes)
	return ScopeSnapshot{}
}

func snapshotHoldForTest(t *testing.T, snapshot Snapshot, holder Holder) HoldSnapshot {
	t.Helper()
	for _, hold := range snapshot.Holds {
		if hold.Holder == holder {
			return hold
		}
	}
	t.Fatalf("snapshot has no hold %+v: %+v", holder, snapshot.Holds)
	return HoldSnapshot{}
}

// A snapshot may run while a waiter is queued. It must not grant that waiter,
// purge records or move the engine's single wake timer.
func TestSnapshotReadOnlyDoesNotGrantOrArm(t *testing.T) {
	clock := newFakeClock(engineT0)
	engine := newTestEngine(clock)
	key := ScopeKey{Provider: "p"}
	engine.Publish(Config{key: {Concurrency: 1}})

	ticket := mustAcquire(t, engine, Holder{Session: "holder", Route: "r"}, Want{Provider: "p"})
	ticket.Dispatched()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := startWaitAfter(t, engine, ctx, WaitSpec{
		Holder: Holder{Session: "waiter", Route: "r"},
		Wants:  []Want{{Provider: "p"}},
		Hot:    -1,
	}, engineT0.Add(60*time.Second))

	// Simulate capacity becoming free without the normal grant path. A
	// read-only snapshot must observe the free slot but leave the waiter queued.
	engine.mu.Lock()
	engine.scopes[key].inflight = 0
	engine.mu.Unlock()
	engine.mu.Lock()
	generation := engine.waitTimerGen
	engine.mu.Unlock()
	timers := clock.timerCount()

	snapshot := engine.Snapshot(MaxSnapshotHolds)
	scope := snapshotScopeForTest(t, snapshot, key)
	if scope.InFlight != 0 || scope.Waiting != 1 {
		t.Fatalf("scope = %+v, want 0 in-flight and 1 waiting", scope)
	}
	select {
	case granted := <-result:
		t.Fatalf("snapshot granted the waiter: %+v", granted)
	default:
	}
	engine.mu.Lock()
	afterGeneration := engine.waitTimerGen
	queued := queuedWaitersLockedForTest(engine)
	engine.mu.Unlock()
	if afterGeneration != generation || queued != 1 || clock.timerCount() != timers {
		t.Fatalf("snapshot changed wait state: generation %d→%d queued=%d timers=%d→%d", generation, afterGeneration, queued, timers, clock.timerCount())
	}

	cancel()
	select {
	case <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	engine.mu.Lock()
	engine.scopes[key].inflight = 1
	engine.mu.Unlock()
	ticket.Finish(Finish{})
}

func TestSnapshotHoldExpiryStrengthAndRemoval(t *testing.T) {
	clock := newFakeClock(engineT0)
	engine := newTestEngine(clock)
	key := ScopeKey{Provider: "p"}
	engine.Publish(Config{key: {Concurrency: 3}})

	strong := Holder{Session: "strong", Route: "r"}
	weak := Holder{Session: "weak", Route: "r"}
	strongTicket := mustAcquire(t, engine, strong, Want{Provider: "p", Model: "m1"})
	finishWithHold(t, strongTicket, engineT0.Add(30*time.Second), engineT0.Add(time.Minute))
	weakTicket := mustAcquire(t, engine, weak, Want{Provider: "p", Model: "m1"})
	finishWithHold(t, weakTicket, time.Time{}, engineT0.Add(time.Minute))

	snapshot := engine.Snapshot(MaxSnapshotHolds)
	if snapshot.HoldsTotal != 2 {
		t.Fatalf("holds total = %d, want 2", snapshot.HoldsTotal)
	}
	scope := snapshotScopeForTest(t, snapshot, key)
	if scope.StrongHolds != 1 || scope.WeakHolds != 1 {
		t.Fatalf("hold counts = strong %d weak %d, want 1/1", scope.StrongHolds, scope.WeakHolds)
	}
	if hold := snapshotHoldForTest(t, snapshot, strong); !hold.Strong || hold.Provider != "p" || hold.Model != "m1" || !hold.ExpiresAt.Equal(engineT0.Add(time.Minute)) {
		t.Fatalf("strong hold = %+v", hold)
	}
	if hold := snapshotHoldForTest(t, snapshot, weak); hold.Strong {
		t.Fatalf("weak hold reported strong: %+v", hold)
	}

	clock.Advance(40 * time.Second)
	snapshot = engine.Snapshot(MaxSnapshotHolds)
	scope = snapshotScopeForTest(t, snapshot, key)
	if scope.StrongHolds != 0 || scope.WeakHolds != 2 {
		t.Fatalf("after strong expiry = strong %d weak %d, want 0/2", scope.StrongHolds, scope.WeakHolds)
	}
	engine.DropHold(strong)
	snapshot = engine.Snapshot(MaxSnapshotHolds)
	if snapshot.HoldsTotal != 1 || snapshotScopeForTest(t, snapshot, key).WeakHolds != 1 {
		t.Fatalf("after removal = %+v", snapshot)
	}

	clock.Advance(30 * time.Second)
	snapshot = engine.Snapshot(MaxSnapshotHolds)
	if snapshot.HoldsTotal != 0 || len(snapshot.Holds) != 0 {
		t.Fatalf("expired holds remain visible: %+v", snapshot.Holds)
	}
	e := engine
	e.mu.Lock()
	retained := len(e.holds)
	e.mu.Unlock()
	if retained != 1 {
		t.Fatalf("snapshot pruned expired engine state: holds = %d, want 1", retained)
	}
}

func TestSnapshotHoldsCapAndTotal(t *testing.T) {
	clock := newFakeClock(engineT0)
	engine := newTestEngine(clock)
	engine.Publish(Config{{Provider: "p"}: {Concurrency: 400}})
	for i := 0; i < 300; i++ {
		holder := Holder{Session: fmt.Sprintf("%064x", i), Route: "r"}
		ticket := mustAcquire(t, engine, holder, Want{Provider: "p", Model: "m"})
		ticket.Dispatched()
		ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(time.Hour)}})
	}

	snapshot := engine.Snapshot(MaxSnapshotHolds)
	if len(snapshot.Holds) != MaxSnapshotHolds || snapshot.HoldsTotal != 300 {
		t.Fatalf("holds = %d total %d, want %d/300", len(snapshot.Holds), snapshot.HoldsTotal, MaxSnapshotHolds)
	}
	for i := 1; i < len(snapshot.Holds); i++ {
		if snapshot.Holds[i-1].Holder.Session >= snapshot.Holds[i].Holder.Session {
			t.Fatal("hold rows are not ordered by session")
		}
	}
	limited := engine.Snapshot(10)
	if len(limited.Holds) != 10 || limited.HoldsTotal != 300 {
		t.Fatalf("limited snapshot = %d/%d, want 10/300", len(limited.Holds), limited.HoldsTotal)
	}
	empty := engine.Snapshot(0)
	if len(empty.Holds) != 0 || empty.HoldsTotal != 300 {
		t.Fatalf("zero snapshot = %d/%d, want 0/300", len(empty.Holds), empty.HoldsTotal)
	}
}

func TestSnapshotWaitingDedupAndModelMetadata(t *testing.T) {
	clock := newFakeClock(engineT0)
	engine := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	m1 := ScopeKey{Provider: "p", Model: "m1"}
	m2 := ScopeKey{Provider: "p", Model: "m2"}
	other := ScopeKey{Provider: "p", Model: "other"}
	engine.Publish(Config{
		provider: {Concurrency: 1},
		m1:       {Concurrency: 1},
		m2:       {Concurrency: 1},
		other:    {Concurrency: 1},
	})
	holder := Holder{Session: "holder", Route: "r"}
	ticket := mustAcquire(t, engine, holder, Want{Provider: "p", Model: "m1"})
	ticket.Dispatched()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := startWaitAfter(t, engine, ctx, WaitSpec{
		Holder: Holder{Session: "waiter", Route: "r"},
		Wants:  []Want{{Provider: "p", Model: "m1"}, {Provider: "p", Model: "m2"}, {Provider: "p", Model: "m1"}},
		Hot:    -1,
	}, engineT0.Add(60*time.Second))

	snapshot := engine.Snapshot(MaxSnapshotHolds)
	if got := snapshotScopeForTest(t, snapshot, provider).Waiting; got != 1 {
		t.Fatalf("provider waiting = %d, want 1 (deduplicated wants)", got)
	}
	if got := snapshotScopeForTest(t, snapshot, m1).Waiting; got != 1 {
		t.Fatalf("m1 waiting = %d, want 1", got)
	}
	if got := snapshotScopeForTest(t, snapshot, m2).Waiting; got != 1 {
		t.Fatalf("m2 waiting = %d, want 1", got)
	}
	if got := snapshotScopeForTest(t, snapshot, other).Waiting; got != 0 {
		t.Fatalf("unrelated model waiting = %d, want 0", got)
	}
	providerScope := snapshotScopeForTest(t, snapshot, provider)
	if providerScope.Key.Model != "" {
		t.Fatalf("provider scope model = %q, want empty", providerScope.Key.Model)
	}

	ticket.Finish(Finish{})
	var granted waitCallResult
	select {
	case granted = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request was not granted")
	}
	if granted.err != nil || granted.index != 0 || granted.ticket == nil {
		t.Fatalf("grant = %+v", granted)
	}
	granted.ticket.Dispatched()
	granted.ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(time.Minute)}})
	hold := snapshotHoldForTest(t, engine.Snapshot(MaxSnapshotHolds), Holder{Session: "waiter", Route: "r"})
	if hold.Provider != "p" || hold.Model != "m1" || hold.Strong {
		t.Fatalf("wait-granted hold metadata = %+v", hold)
	}
}

func TestSnapshotRateUsageAndRetryBoundaries(t *testing.T) {
	t.Run("request window", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 2}}}})

		first := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
		first.Dispatched()
		snapshot := engine.Snapshot(MaxSnapshotHolds)
		scope := snapshotScopeForTest(t, snapshot, key)
		if len(scope.Rates) != 1 || scope.Rates[0].Used != 1 || scope.RetryAt != nil {
			t.Fatalf("after one = %+v, want used 1 and no retry", scope)
		}
		second := mustAcquire(t, engine, Holder{Session: "two", Route: "r"}, Want{Provider: "p"})
		second.Dispatched()
		combo, _ := rateComboIndex(UnitRequests, PerSecond)
		want := bucketExpiry(bucketEnd(engineT0, 10*time.Millisecond), combo)
		snapshot = engine.Snapshot(MaxSnapshotHolds)
		scope = snapshotScopeForTest(t, snapshot, key)
		if scope.Rates[0].Used != 2 || scope.RetryAt == nil || !scope.RetryAt.Equal(want) {
			t.Fatalf("after two = %+v, want retry %v", scope, want)
		}
		clock.Advance(want.Sub(engineT0))
		snapshot = engine.Snapshot(MaxSnapshotHolds)
		scope = snapshotScopeForTest(t, snapshot, key)
		if scope.Rates[0].Used != 0 || scope.RetryAt != nil {
			t.Fatalf("after window = %+v, want no usage or retry", scope)
		}
		first.Finish(Finish{})
		second.Finish(Finish{})
	})

	t.Run("pending reservation does not expire or dispatch", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10}}}})
		ticket := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p", Tokens: 10})
		snapshot := engine.Snapshot(MaxSnapshotHolds)
		scope := snapshotScopeForTest(t, snapshot, key)
		if len(scope.Rates) != 1 || scope.Rates[0].Used != 10 || !scope.Rates[0].UsedUnknown || scope.RetryAt != nil {
			t.Fatalf("pending = %+v, want used 10 unknown and no retry", scope)
		}
		engine.mu.Lock()
		pending := engine.scopes[key].rates[2].pending
		engine.mu.Unlock()
		if pending != 10 {
			t.Fatalf("snapshot changed pending = %d, want 10", pending)
		}
		clock.Advance(time.Hour)
		snapshot = engine.Snapshot(MaxSnapshotHolds)
		scope = snapshotScopeForTest(t, snapshot, key)
		if scope.Rates[0].Used != 10 || !scope.Rates[0].UsedUnknown || scope.RetryAt != nil {
			t.Fatalf("pending after clock jump = %+v, want unchanged", scope)
		}
		ticket.Finish(Finish{})
	})

	t.Run("request pending is exact and holds retry", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 20}}}})

		held := make([]*Ticket, 0, 19)
		for i := 0; i < 19; i++ {
			ticket := mustAcquire(t, engine, Holder{Session: fmt.Sprintf("held-%d", i), Route: "r"}, Want{Provider: "p"})
			ticket.Dispatched()
			held = append(held, ticket)
		}
		defer func() {
			for _, ticket := range held {
				ticket.Finish(Finish{})
			}
		}()

		// A request reservation is exactly one request, so its count is known.
		// It still has no natural expiry, so it withholds a refill instant.
		pending := mustAcquire(t, engine, Holder{Session: "pending", Route: "r"}, Want{Provider: "p"})
		scope := snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if len(scope.Rates) != 1 || scope.Rates[0].Used != 20 || scope.Rates[0].UsedUnknown {
			t.Fatalf("request pending = %+v, want exact used 20", scope)
		}
		if scope.RetryAt != nil {
			t.Fatalf("request pending retry = %v, want nil while the reservation has no natural expiry", scope.RetryAt)
		}

		// Refunding an unsent reservation releases exactly its one request.
		pending.Finish(Finish{})
		scope = snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 19 || scope.Rates[0].UsedUnknown || scope.RetryAt != nil {
			t.Fatalf("after refund = %+v, want exact used 19 and no retry", scope)
		}

		// Dispatch moves the same reservation into the window without double counting.
		second := mustAcquire(t, engine, Holder{Session: "second", Route: "r"}, Want{Provider: "p"})
		second.Dispatched()
		combo, _ := rateComboIndex(UnitRequests, PerMinute)
		want := bucketExpiry(bucketEnd(engineT0, 600*time.Millisecond), combo)
		scope = snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 20 || scope.Rates[0].UsedUnknown || scope.RetryAt == nil || !scope.RetryAt.Equal(want) {
			t.Fatalf("dispatched = %+v, want exact used 20 and retry %v", scope, want)
		}
		clock.Advance(want.Sub(engineT0))
		scope = snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 0 || scope.Rates[0].UsedUnknown || scope.RetryAt != nil {
			t.Fatalf("after window = %+v, want no usage or retry", scope)
		}
		second.Finish(Finish{})
	})

	t.Run("oversize expiry", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10}}}})
		ticket := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p", Tokens: 100})
		ticket.Dispatched()
		want := engineT0.Add(10 * time.Second)
		scope := snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 100 || scope.RetryAt == nil || !scope.RetryAt.Equal(want) {
			t.Fatalf("oversize = %+v, want used 100 retry %v", scope, want)
		}
		clock.Advance(9 * time.Second)
		scope = snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 100 || scope.RetryAt == nil || !scope.RetryAt.Equal(want) {
			t.Fatalf("before oversize expiry = %+v", scope)
		}
		clock.Advance(2 * time.Second)
		scope = snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.Rates[0].Used != 0 || scope.RetryAt != nil {
			t.Fatalf("after oversize expiry = %+v", scope)
		}
		engine.mu.Lock()
		active := len(engine.scopes[key].rates[2].oversize.active)
		engine.mu.Unlock()
		if active != 1 {
			t.Fatalf("snapshot pruned expired oversize state: active = %d, want 1", active)
		}
		ticket.Finish(Finish{})
	})

	t.Run("latest full rule", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Rates: []Rate{
			{Unit: UnitRequests, Per: PerSecond, Limit: 1},
			{Unit: UnitRequests, Per: PerMinute, Limit: 1},
		}}})
		ticket := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
		ticket.Dispatched()
		combo, _ := rateComboIndex(UnitRequests, PerMinute)
		want := bucketExpiry(bucketEnd(engineT0, 600*time.Millisecond), combo)
		scope := snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.RetryAt == nil || !scope.RetryAt.Equal(want) {
			t.Fatalf("two full rules retry = %v, want latest %v", scope.RetryAt, want)
		}
		ticket.Finish(Finish{})
	})

	t.Run("concurrency blocks natural refill", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		engine := newTestEngine(clock)
		key := ScopeKey{Provider: "p"}
		engine.Publish(Config{key: {Concurrency: 1, Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}})
		ticket := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
		ticket.Dispatched()
		scope := snapshotScopeForTest(t, engine.Snapshot(MaxSnapshotHolds), key)
		if scope.RetryAt != nil {
			t.Fatalf("concurrency-full scope retry = %v, want nil", scope.RetryAt)
		}
		ticket.Finish(Finish{})
	})
}

func TestSnapshotReadsClockOnce(t *testing.T) {
	clock := newFakeClock(engineT0)
	calls := 0
	engine := New(Clock{Now: func() time.Time {
		calls++
		return clock.Now()
	}, AfterFunc: clock.AfterFunc})
	engine.Publish(Config{{Provider: "p"}: {Concurrency: 1}})
	ticket := mustAcquire(t, engine, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
	ticket.Dispatched()
	calls = 0
	_ = engine.Snapshot(MaxSnapshotHolds)
	if calls != 1 {
		t.Fatalf("snapshot read the clock %d times, want 1", calls)
	}
	ticket.Finish(Finish{})
}
