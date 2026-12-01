package capacity

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// inspectEntryForTest returns one entry by input position.
func inspectEntryForTest(t *testing.T, inspection Inspection, index int) EntryLoad {
	t.Helper()
	if len(inspection.Entries) <= index {
		t.Fatalf("inspection has %d entries, want index %d", len(inspection.Entries), index)
	}
	return inspection.Entries[index]
}

// inspectScopeLoadForTest asserts the whole ScopeLoad shape, including the
// plan's Effective formula. Explicit values keep the engine state as the
// oracle rather than recomputing the implementation.
func inspectScopeLoadForTest(t *testing.T, label string, got ScopeLoad, wantConcurrency *int64, inflight, pending, held, own, reclaim, effective int64) {
	t.Helper()
	switch {
	case wantConcurrency == nil && got.Concurrency != nil:
		t.Fatalf("%s Concurrency = %d, want nil", label, *got.Concurrency)
	case wantConcurrency != nil && got.Concurrency == nil:
		t.Fatalf("%s Concurrency = nil, want %d", label, *wantConcurrency)
	case wantConcurrency != nil && *got.Concurrency != *wantConcurrency:
		t.Fatalf("%s Concurrency = %d, want %d", label, *got.Concurrency, *wantConcurrency)
	}
	if got.Inflight != inflight || got.Pending != pending || got.Held != held ||
		got.OwnReusable != own || got.ReclaimableWeak != reclaim || got.Effective != effective {
		t.Fatalf("%s = %+v, want inflight=%d pending=%d held=%d own=%d reclaim=%d effective=%d",
			label, got, inflight, pending, held, own, reclaim, effective)
	}
	if got.Effective != got.Inflight+got.Pending+got.Held-got.OwnReusable-got.ReclaimableWeak {
		t.Fatalf("%s Effective = %d, formula gives %d", label, got.Effective,
			got.Inflight+got.Pending+got.Held-got.OwnReusable-got.ReclaimableWeak)
	}
}

// inspectEngineStateForTest serializes every piece of state Inspect must leave
// alone: holds and their owners, ledger counters, the complete rate ledger
// (including expired records), configured scopes, the wait queue and timer,
// the sequence counter and the clock instant.
func inspectEngineStateForTest(e *Engine, clock *fakeClock) string {
	e.mu.Lock()
	defer e.mu.Unlock()

	var out strings.Builder
	fmt.Fprintf(&out, "seq=%d generation=%d timer=%t now=%d timers=%d\n",
		e.seq, e.waitTimerGen, e.waitTimerStop != nil, clock.Now().UnixNano(), clock.timerCount())

	names := make(map[*scopeState]string, len(e.ledger))
	keys := make([]ScopeKey, 0, len(e.ledger))
	for key, state := range e.ledger {
		keys = append(keys, key)
		names[state] = key.Provider + "\x00" + key.Model
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Provider != keys[j].Provider {
			return keys[i].Provider < keys[j].Provider
		}
		return keys[i].Model < keys[j].Model
	})

	configured := make([]ScopeKey, 0, len(e.scopes))
	for key := range e.scopes {
		configured = append(configured, key)
	}
	sort.Slice(configured, func(i, j int) bool {
		if configured[i].Provider != configured[j].Provider {
			return configured[i].Provider < configured[j].Provider
		}
		return configured[i].Model < configured[j].Model
	})
	fmt.Fprintf(&out, "configured=")
	for _, key := range configured {
		fmt.Fprintf(&out, " %s/%s=>%s", key.Provider, key.Model, names[e.scopes[key]])
	}
	out.WriteString("\n")

	for _, key := range keys {
		state := e.ledger[key]
		fmt.Fprintf(&out, "state %s/%s concurrency=%d pending=%d inflight=%d holds=%d retired=%t\n",
			key.Provider, key.Model, state.concurrency, state.pending, state.inflight, state.holdCount, state.retired)
		for combo := 0; combo < rateComboCount; combo++ {
			usage := &state.rates[combo]
			fmt.Fprintf(&out, " rate%d limit=%d pending=%d carry=%d@%d",
				combo, usage.limit, usage.pending, usage.carry.amount, usage.carry.end.UnixNano())
			for slot := range usage.buckets {
				bucket := usage.buckets[slot]
				if bucket.amount != 0 || !bucket.end.IsZero() {
					fmt.Fprintf(&out, " bucket%d=%d@%d", slot, bucket.amount, bucket.end.UnixNano())
				}
			}
			active := make([]string, 0, len(usage.oversize.active))
			for reservation, event := range usage.oversize.active {
				active = append(active, fmt.Sprintf("%p=%d@%d", reservation, event.amount, event.expiresAt.UnixNano()))
			}
			sort.Strings(active)
			fmt.Fprintf(&out, " active=[%s] finished=%d@%d\n",
				strings.Join(active, " "), usage.oversize.finished.amount, usage.oversize.finished.expiresAt.UnixNano())
		}
	}

	holders := make([]Holder, 0, len(e.holds))
	for holder := range e.holds {
		holders = append(holders, holder)
	}
	sort.Slice(holders, func(i, j int) bool {
		if holders[i].Session != holders[j].Session {
			return holders[i].Session < holders[j].Session
		}
		return holders[i].Route < holders[j].Route
	})
	fmt.Fprintf(&out, "holds=%d\n", len(holders))
	for _, holder := range holders {
		rec := e.holds[holder]
		scopeNames := make([]string, 0, len(rec.scopes))
		for _, state := range rec.scopes {
			scopeNames = append(scopeNames, names[state])
		}
		fmt.Fprintf(&out, " hold %s/%s provider=%s model=%s seq=%d idle=%d strong=%d expires=%d scopes=%v\n",
			holder.Session, holder.Route, rec.provider, rec.model, rec.seq,
			rec.idleSince.UnixNano(), rec.strong.UnixNano(), rec.expiresAt.UnixNano(), scopeNames)
	}

	fmt.Fprintf(&out, "waiters=%d\n", len(e.waiters))
	for _, waiter := range e.waiters {
		fmt.Fprintf(&out, " waiter %s/%s hot=%d deadline=%d state=%d wants=%v\n",
			waiter.holder.Session, waiter.holder.Route, waiter.hot,
			waiter.deadline.UnixNano(), waiter.state, waiter.wants)
	}
	return out.String()
}

// TestAllocationInspectIsPure is T05's purity RED: two consecutive Inspect
// calls must leave holders, live holds, ledger counters, raw rate records
// (including expired ones), the wait queue/timer and the clock instant intact.
func TestAllocationInspectIsPure(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m"}
	e.Publish(Config{
		provider: {
			Concurrency: 2,
			Rates: []Rate{
				{Unit: UnitRequests, Per: PerSecond, Limit: 4},
				{Unit: UnitTokens, Per: PerSecond, Limit: 100},
			},
		},
		model: {Concurrency: 2},
	})

	owner := Holder{Session: "owner", Route: "route"}
	first := mustAcquire(t, e, owner, Want{Provider: "p", Model: "m", Tokens: 10})
	first.Dispatched()
	first.Finish(Finish{
		Tokens: ptr(int64(10)),
		Hold: &Hold{
			StrongUntil: engineT0.Add(60 * time.Second),
			ExpiresAt:   engineT0.Add(5 * time.Minute),
		},
	})
	pending := mustAcquire(t, e, Holder{Session: "pending", Route: "route"}, Want{Provider: "p", Model: "m", Tokens: 3})
	// Move past both one-second buckets. Inspect must treat them as expired for
	// admission but leave the raw records in place.
	clock.Advance(2 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiterHolder := Holder{Session: "waiter", Route: "route"}
	result := startWaitAfter(t, e, ctx, WaitSpec{
		Holder: waiterHolder,
		Wants:  []Want{{Provider: "p", Model: "m", Tokens: 1}},
		Hot:    -1,
	}, engineT0.Add(time.Minute))

	// Make the queued request admissible without granting it: a pure Inspect
	// must not run the grant pass for the newly free slot.
	e.mu.Lock()
	for _, state := range []*scopeState{e.ledger[provider], e.ledger[model]} {
		if state.pending > 0 {
			state.pending--
		}
	}
	e.mu.Unlock()

	before := inspectEngineStateForTest(e, clock)
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters before Inspect = %d, want 1", got)
	}

	firstInspection := e.Inspect(waiterHolder, []Want{{Provider: "p", Model: "m", Tokens: 1}})
	secondInspection := e.Inspect(waiterHolder, []Want{{Provider: "p", Model: "m", Tokens: 1}})

	entry := inspectEntryForTest(t, firstInspection, 0)
	if !entry.Known || entry.Full != nil || entry.Provider.Held != 1 || entry.Provider.Pending != 0 ||
		entry.Provider.Effective != 1 {
		t.Fatalf("Inspect observed entry = %+v, want a known, non-full view of the live hold", entry)
	}
	if len(secondInspection.Entries) != 1 {
		t.Fatalf("second inspection entries = %d, want 1", len(secondInspection.Entries))
	}

	after := inspectEngineStateForTest(e, clock)
	if before != after {
		t.Fatalf("Inspect changed engine state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if got := queuedWaitersForTest(e); got != 1 {
		t.Fatalf("queued waiters after Inspect = %d, want 1", got)
	}
	select {
	case got := <-result:
		t.Fatalf("Inspect granted the queued waiter: %+v", got)
	default:
	}
	if _, ok := holdForTest(e, owner); !ok {
		t.Fatal("Inspect removed the live owner hold")
	}

	cancel()
	select {
	case got := <-result:
		if got.ticket != nil {
			got.ticket.Finish(Finish{})
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not exit after cancellation")
	}
	pending.Finish(Finish{})
	e.DropHold(owner)
}

// TestAllocationEffectiveOccupancy is T05's holder-relative RED: own holds are
// reusable, strong holds are not reclaimable, only the weak shares a real
// admission would reclaim are deducted, expired holds are logically free, and
// each observation agrees with the following TryAcquire.
func TestAllocationEffectiveOccupancy(t *testing.T) {
	provider := ScopeKey{Provider: "p"}

	t.Run("own hold is reusable", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{provider: {Concurrency: 1}})
		holder := Holder{Session: "own", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, holder, Want{Provider: "p"}),
			engineT0.Add(60*time.Second), engineT0.Add(5*time.Minute))

		inspection := e.Inspect(holder, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if !entry.Known || entry.Full != nil {
			t.Fatalf("own-hold entry = %+v, want known and not full", entry)
		}
		inspectScopeLoadForTest(t, "own provider", entry.Provider, ptr(int64(1)), 0, 0, 1, 1, 0, 0)
		if _, ok := holdForTest(e, holder); !ok {
			t.Fatal("Inspect consumed the own hold")
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 1 {
			t.Fatalf("after Inspect = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
		}

		ticket := mustAcquire(t, e, holder, Want{Provider: "p"})
		if _, ok := holdForTest(e, holder); ok {
			t.Fatal("actual own-hold reuse left the hold behind")
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 0 {
			t.Fatalf("after reuse = pending %d inflight %d holds %d, want 1/0/0", pending, inflight, holds)
		}
		ticket.Finish(Finish{})
	})

	t.Run("strong hold is not reclaimable", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{provider: {Concurrency: 1}})
		owner := Holder{Session: "owner", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, owner, Want{Provider: "p"}),
			engineT0.Add(60*time.Second), engineT0.Add(5*time.Minute))
		other := Holder{Session: "other", Route: "route"}

		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full == nil || entry.Full.RetryAt != nil {
			t.Fatalf("strong-hold Full = %+v, want concurrency full with nil RetryAt", entry.Full)
		}
		inspectScopeLoadForTest(t, "strong provider", entry.Provider, ptr(int64(1)), 0, 0, 1, 0, 0, 1)
		if _, ok := holdForTest(e, owner); !ok {
			t.Fatal("Inspect reclaimed a strong hold")
		}
		_, err := e.TryAcquire(other, Want{Provider: "p"})
		mustConcurrencyFull(t, err)
		if _, ok := holdForTest(e, owner); !ok {
			t.Fatal("failed admission removed the strong hold")
		}
		e.DropHold(owner)
	})

	t.Run("weak hold is reclaimed when needed", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{provider: {Concurrency: 1}})
		owner := Holder{Session: "owner", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, owner, Want{Provider: "p"}),
			engineT0.Add(60*time.Second), engineT0.Add(5*time.Minute))
		other := Holder{Session: "other", Route: "route"}
		clock.set(engineT0.Add(60 * time.Second))

		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full != nil {
			t.Fatalf("weak-hold entry is full: %+v", entry.Full)
		}
		inspectScopeLoadForTest(t, "weak provider", entry.Provider, ptr(int64(1)), 0, 0, 1, 0, 1, 0)
		if _, ok := holdForTest(e, owner); !ok {
			t.Fatal("Inspect reclaimed the weak hold")
		}

		ticket := mustAcquire(t, e, other, Want{Provider: "p"})
		if _, ok := holdForTest(e, owner); ok {
			t.Fatal("actual admission did not reclaim the weak hold")
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 0 {
			t.Fatalf("after weak reclaim = pending %d inflight %d holds %d, want 1/0/0", pending, inflight, holds)
		}
		ticket.Finish(Finish{})
	})

	t.Run("weak hold is kept when the request already fits", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{provider: {Concurrency: 3}})
		owner := Holder{Session: "owner", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, owner, Want{Provider: "p"}),
			time.Time{}, engineT0.Add(5*time.Minute))
		other := Holder{Session: "other", Route: "route"}

		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full != nil {
			t.Fatalf("roomy entry is full: %+v", entry.Full)
		}
		inspectScopeLoadForTest(t, "roomy provider", entry.Provider, ptr(int64(3)), 0, 0, 1, 0, 0, 1)

		ticket := mustAcquire(t, e, other, Want{Provider: "p"})
		if _, ok := holdForTest(e, owner); !ok {
			t.Fatal("admission reclaimed a weak hold the request did not need")
		}
		ticket.Finish(Finish{})
		e.DropHold(owner)
	})

	t.Run("only the weak shares the trial needs", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		modelOne := ScopeKey{Provider: "p", Model: "m1"}
		modelTwo := ScopeKey{Provider: "p", Model: "m2"}
		e.Publish(Config{
			provider: {Concurrency: 2},
			modelOne: {Concurrency: 1},
			modelTwo: {Concurrency: 1},
		})
		first := Holder{Session: "first", Route: "route"}
		second := Holder{Session: "second", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, first, Want{Provider: "p", Model: "m1"}),
			time.Time{}, engineT0.Add(5*time.Minute))
		finishWithHold(t, mustAcquire(t, e, second, Want{Provider: "p", Model: "m2"}),
			time.Time{}, engineT0.Add(5*time.Minute))
		third := Holder{Session: "third", Route: "route"}

		inspection := e.Inspect(third, []Want{{Provider: "p", Model: "m1"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full != nil {
			t.Fatalf("shared-scope entry is full: %+v", entry.Full)
		}
		inspectScopeLoadForTest(t, "shared provider", entry.Provider, ptr(int64(2)), 0, 0, 2, 0, 1, 1)
		inspectScopeLoadForTest(t, "shared m1", entry.Model, ptr(int64(1)), 0, 0, 1, 0, 1, 0)
		if _, ok := holdForTest(e, first); !ok {
			t.Fatal("Inspect reclaimed the first weak hold")
		}
		if _, ok := holdForTest(e, second); !ok {
			t.Fatal("Inspect reclaimed the second weak hold")
		}

		ticket := mustAcquire(t, e, third, Want{Provider: "p", Model: "m1"})
		if _, ok := holdForTest(e, first); ok {
			t.Fatal("actual admission did not reclaim the needed weak hold")
		}
		if _, ok := holdForTest(e, second); !ok {
			t.Fatal("actual admission reclaimed the unrelated weak hold")
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 1 {
			t.Fatalf("provider after shared reclaim = pending %d inflight %d holds %d, want 1/0/1", pending, inflight, holds)
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, modelTwo); pending != 0 || inflight != 0 || holds != 1 {
			t.Fatalf("m2 after shared reclaim = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
		}
		ticket.Finish(Finish{})
		e.DropHold(second)
	})

	t.Run("expired hold is logically free", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		e := newTestEngine(clock)
		e.Publish(Config{provider: {Concurrency: 1}})
		owner := Holder{Session: "owner", Route: "route"}
		finishWithHold(t, mustAcquire(t, e, owner, Want{Provider: "p"}),
			engineT0.Add(60*time.Second), engineT0.Add(10*time.Second))
		other := Holder{Session: "other", Route: "route"}
		clock.set(engineT0.Add(10 * time.Second))

		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full != nil {
			t.Fatalf("expired-hold entry is full: %+v", entry.Full)
		}
		inspectScopeLoadForTest(t, "expired provider", entry.Provider, ptr(int64(1)), 0, 0, 0, 0, 0, 0)
		if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 1 {
			t.Fatalf("raw state after Inspect = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
		}

		ticket := mustAcquire(t, e, other, Want{Provider: "p"})
		if _, ok := holdForTest(e, owner); ok {
			t.Fatal("actual admission did not purge the expired hold")
		}
		ticket.Finish(Finish{})
	})

	t.Run("rate full matches admission", func(t *testing.T) {
		e, _ := newRateEngine(engineT0)
		e.Publish(Config{provider: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}})
		first := mustAcquire(t, e, Holder{Session: "first", Route: "route"}, Want{Provider: "p"})
		other := Holder{Session: "other", Route: "route"}

		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full == nil || entry.Full.RetryAt == nil {
			t.Fatalf("rate-full Full = %+v, want a retry instant", entry.Full)
		}
		inspectScopeLoadForTest(t, "rate-only provider", entry.Provider, nil, 0, 1, 0, 0, 0, 1)

		_, err := e.TryAcquire(other, Want{Provider: "p"})
		full := mustRateFull(t, err)
		if !full.RetryAt.Equal(*entry.Full.RetryAt) {
			t.Fatalf("Inspect retry = %v, TryAcquire retry = %v", *entry.Full.RetryAt, *full.RetryAt)
		}
		first.Finish(Finish{})
	})

	t.Run("expired rate window is logically free", func(t *testing.T) {
		e, clock := newRateEngine(engineT0)
		combo, ok := rateComboIndex(UnitRequests, PerSecond)
		if !ok {
			t.Fatal("request/second combo is not registered")
		}
		e.Publish(Config{provider: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}})
		first := mustAcquire(t, e, Holder{Session: "first", Route: "route"}, Want{Provider: "p"})
		first.Dispatched()
		first.Finish(Finish{})
		clock.set(engineT0.Add(2 * time.Second))

		state := allocationStateForTest(t, e, provider)
		bucketAmount := func() int64 {
			var amount int64
			for _, bucket := range state.rates[combo].buckets {
				amount += bucket.amount
			}
			return amount
		}
		if got := bucketAmount(); got != 1 {
			t.Fatalf("raw request bucket before Inspect = %d, want 1", got)
		}
		other := Holder{Session: "other", Route: "route"}
		inspection := e.Inspect(other, []Want{{Provider: "p"}})
		entry := inspectEntryForTest(t, inspection, 0)
		if entry.Full != nil {
			t.Fatalf("expired-rate entry is full: %+v", entry.Full)
		}
		inspectScopeLoadForTest(t, "expired rate provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
		if got := bucketAmount(); got != 1 {
			t.Fatalf("Inspect pruned the raw request bucket to %d, want 1", got)
		}
		ticket := mustAcquire(t, e, other, Want{Provider: "p"})
		ticket.Finish(Finish{})
	})
}

// TestAllocationInspectOneInstant is T05's one-instant RED: every entry shares
// one clock reading, unlimited/rate-only targets still show real occupancy,
// and a ratio denominator exists only for a configured concurrency limit.
func TestAllocationInspectOneInstant(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	rateOnly := ScopeKey{Provider: "q"}
	idle := ScopeKey{Provider: "r"}
	modelOnly := ScopeKey{Provider: "s", Model: "ms"}
	e.Publish(Config{
		provider:  {Concurrency: 4},
		rateOnly:  {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 10}}},
		idle:      {Concurrency: 3},
		modelOnly: {Concurrency: 2},
	})

	mustAcquire(t, e, Holder{Session: "m1", Route: "route"}, Want{Provider: "p", Model: "m1"})
	dispatched := mustAcquire(t, e, Holder{Session: "m2", Route: "route"}, Want{Provider: "p", Model: "m2"})
	dispatched.Dispatched()
	mustAcquire(t, e, Holder{Session: "m3", Route: "route"}, Want{Provider: "q", Model: "m3"})
	mustAcquire(t, e, Holder{Session: "m4", Route: "route"}, Want{Provider: "u", Model: "m4"})

	wants := []Want{
		{Provider: "p", Model: "m1"},
		{Provider: "p", Model: "m2"},
		{Provider: "q", Model: "m3"},
		{Provider: "u", Model: "m4"},
		{Provider: "ghost", Model: "missing"},
		{Provider: "r"},
		{Provider: "s", Model: "ms"},
	}
	observer := Holder{Session: "observer", Route: "route"}

	instant := engineT0.Add(10 * time.Minute)
	calls := 0
	e.mu.Lock()
	originalNow := e.clock.Now
	e.clock.Now = func() time.Time {
		calls++
		return instant.Add(time.Duration(calls-1) * time.Second)
	}
	e.mu.Unlock()
	inspection := e.Inspect(observer, wants)
	e.mu.Lock()
	e.clock.Now = originalNow
	e.mu.Unlock()

	if calls != 1 {
		t.Fatalf("Inspect read the clock %d times, want one shared AsOf", calls)
	}
	if !inspection.AsOf.Equal(instant) {
		t.Fatalf("Inspection.AsOf = %v, want %v", inspection.AsOf, instant)
	}
	if len(inspection.Entries) != len(wants) {
		t.Fatalf("inspection entries = %d, want %d", len(inspection.Entries), len(wants))
	}
	for i, want := range wants {
		if got := inspection.Entries[i].Want; got != want {
			t.Fatalf("entry %d Want = %+v, want %+v", i, got, want)
		}
	}

	entry := inspectEntryForTest(t, inspection, 0)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("p/m1 entry = %+v, want known and not full", entry)
	}
	inspectScopeLoadForTest(t, "p/m1 provider", entry.Provider, ptr(int64(4)), 1, 1, 0, 0, 0, 2)
	inspectScopeLoadForTest(t, "p/m1 model", entry.Model, nil, 0, 1, 0, 0, 0, 1)

	entry = inspectEntryForTest(t, inspection, 1)
	inspectScopeLoadForTest(t, "p/m2 provider", entry.Provider, ptr(int64(4)), 1, 1, 0, 0, 0, 2)
	inspectScopeLoadForTest(t, "p/m2 model", entry.Model, nil, 1, 0, 0, 0, 0, 1)

	entry = inspectEntryForTest(t, inspection, 2)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("rate-only entry = %+v, want known and not full", entry)
	}
	inspectScopeLoadForTest(t, "rate-only provider", entry.Provider, nil, 0, 1, 0, 0, 0, 1)
	inspectScopeLoadForTest(t, "rate-only model", entry.Model, nil, 0, 1, 0, 0, 0, 1)

	entry = inspectEntryForTest(t, inspection, 3)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("unlimited entry = %+v, want known real occupancy", entry)
	}
	inspectScopeLoadForTest(t, "unlimited provider", entry.Provider, nil, 0, 1, 0, 0, 0, 1)
	inspectScopeLoadForTest(t, "unlimited model", entry.Model, nil, 0, 1, 0, 0, 0, 1)

	entry = inspectEntryForTest(t, inspection, 4)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("cold entry = %+v, want a known zero and not full", entry)
	}
	inspectScopeLoadForTest(t, "cold provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
	inspectScopeLoadForTest(t, "cold model", entry.Model, nil, 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 5)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("configured idle entry = %+v, want known zero", entry)
	}
	inspectScopeLoadForTest(t, "configured idle provider", entry.Provider, ptr(int64(3)), 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 6)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("model-only entry = %+v, want known zero", entry)
	}
	inspectScopeLoadForTest(t, "model-only provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
	inspectScopeLoadForTest(t, "model-only model", entry.Model, ptr(int64(2)), 0, 0, 0, 0, 0, 0)

	t.Run("removed target remains a known zero", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		key := ScopeKey{Provider: "gone"}
		e.Publish(Config{key: {Concurrency: 1}})
		before := e.Inspect(Holder{}, []Want{{Provider: "gone"}}).Entries[0]
		if !before.Known {
			t.Fatal("configured zero state is not known")
		}
		inspectScopeLoadForTest(t, "removed target before", before.Provider, ptr(int64(1)), 0, 0, 0, 0, 0, 0)

		e.Publish(Config{})
		if !allocationStateGoneForTest(e, key) {
			t.Fatal("removed target state was not collected")
		}
		after := e.Inspect(Holder{}, []Want{{Provider: "gone"}}).Entries[0]
		if !after.Known || after.Full != nil {
			t.Fatalf("collected removed target = %+v, want a known zero", after)
		}
		inspectScopeLoadForTest(t, "removed target after", after.Provider, nil, 0, 0, 0, 0, 0, 0)
	})
}

// TestAllocationInspectColdTargets is T05's known-zero RED: with every real
// ticket in the T04 ledger, a valid target absent from it is an authoritative
// zero. Only a want with no target or an unavailable engine yields unknown.
func TestAllocationInspectColdTargets(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	providerOnly := ScopeKey{Provider: "r"}
	modelOnly := ScopeKey{Provider: "s", Model: "ms"}
	coldRate := ScopeKey{Provider: "cold-rate"}
	e.Publish(Config{
		providerOnly: {Concurrency: 3},
		modelOnly:    {Concurrency: 2},
		coldRate:     {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 2}}},
	})

	wants := []Want{
		{Provider: "cold", Model: "missing"},
		{Provider: "cold-rate"},
		{Provider: "r", Model: "absent"},
		{Provider: "s"},
		{Provider: "s", Model: "ms"},
	}
	inspection := e.Inspect(Holder{}, wants)
	if len(inspection.Entries) != len(wants) {
		t.Fatalf("inspection entries = %d, want %d", len(inspection.Entries), len(wants))
	}

	entry := inspectEntryForTest(t, inspection, 0)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("cold unlimited entry = %+v, want a known zero", entry)
	}
	inspectScopeLoadForTest(t, "cold unlimited provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
	inspectScopeLoadForTest(t, "cold unlimited model", entry.Model, nil, 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 1)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("cold rate-only entry = %+v, want a known zero", entry)
	}
	inspectScopeLoadForTest(t, "cold rate-only provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 2)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("provider-only entry = %+v, want a known zero for the absent model", entry)
	}
	inspectScopeLoadForTest(t, "provider-only provider", entry.Provider, ptr(int64(3)), 0, 0, 0, 0, 0, 0)
	inspectScopeLoadForTest(t, "provider-only absent model", entry.Model, nil, 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 3)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("provider-only config entry = %+v, want a known zero provider", entry)
	}
	inspectScopeLoadForTest(t, "absent provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)

	entry = inspectEntryForTest(t, inspection, 4)
	if !entry.Known || entry.Full != nil {
		t.Fatalf("model-only config entry = %+v, want known zero occupancy", entry)
	}
	inspectScopeLoadForTest(t, "absent model provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
	inspectScopeLoadForTest(t, "model-only model", entry.Model, ptr(int64(2)), 0, 0, 0, 0, 0, 0)

	t.Run("finished unlimited ticket leaves a known zero", func(t *testing.T) {
		provider := ScopeKey{Provider: "ticket"}
		model := ScopeKey{Provider: "ticket", Model: "tm"}
		ticket := mustAcquire(t, e, Holder{Session: "ticket", Route: "route"}, Want{Provider: "ticket", Model: "tm", Tokens: 1})
		ticket.Dispatched()
		ticket.Finish(Finish{})
		for _, key := range []ScopeKey{provider, model} {
			if !allocationStateGoneForTest(e, key) {
				t.Fatalf("finished unlimited state %+v was not collected", key)
			}
		}

		entry := e.Inspect(Holder{}, []Want{{Provider: "ticket", Model: "tm"}}).Entries[0]
		if !entry.Known || entry.Full != nil {
			t.Fatalf("collected ticket target = %+v, want a known zero", entry)
		}
		inspectScopeLoadForTest(t, "collected ticket provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
		inspectScopeLoadForTest(t, "collected ticket model", entry.Model, nil, 0, 0, 0, 0, 0, 0)
	})

	t.Run("want without a target stays unknown", func(t *testing.T) {
		for _, want := range []Want{{}, {Model: "m"}} {
			entry := e.Inspect(Holder{}, []Want{want}).Entries[0]
			if entry.Known || entry.Full != nil {
				t.Fatalf("targetless want %+v = %+v, want unknown", want, entry)
			}
			inspectScopeLoadForTest(t, "targetless provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
			inspectScopeLoadForTest(t, "targetless model", entry.Model, nil, 0, 0, 0, 0, 0, 0)
		}
	})

	t.Run("unavailable engine stays unknown", func(t *testing.T) {
		var nilEngine *Engine
		entry := nilEngine.Inspect(Holder{}, []Want{{Provider: "cold"}}).Entries[0]
		if entry.Known || entry.Full != nil {
			t.Fatalf("nil-engine entry = %+v, want unknown", entry)
		}
		inspectScopeLoadForTest(t, "nil-engine provider", entry.Provider, nil, 0, 0, 0, 0, 0, 0)
		inspectScopeLoadForTest(t, "nil-engine model", entry.Model, nil, 0, 0, 0, 0, 0, 0)
	})
}
