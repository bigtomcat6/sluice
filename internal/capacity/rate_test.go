package capacity

import (
	"errors"
	"testing"
	"time"
)

var rateT0 = engineT0

func newRateEngine(start time.Time) (*Engine, *fakeClock) {
	clock := newFakeClock(start)
	return newTestEngine(clock), clock
}

func rateConfig(provider string, limits Limits) Config {
	return Config{{Provider: provider}: limits}
}

func mustRateFull(t *testing.T, err error) *Full {
	t.Helper()
	if err == nil {
		t.Fatal("TryAcquire succeeded, want rate full")
	}
	var full *Full
	if !errors.As(err, &full) {
		t.Fatalf("TryAcquire error = %T %v, want *Full", err, err)
	}
	if full.Error() != "provider_capacity_full" {
		t.Fatalf("Full error text = %q, want provider_capacity_full", full.Error())
	}
	if full.RetryAt == nil {
		t.Fatal("rate full RetryAt = nil, want a time")
	}
	return full
}

func mustRateFullAt(t *testing.T, err error, want time.Time) *Full {
	t.Helper()
	full := mustRateFull(t, err)
	if !full.RetryAt.Equal(want) {
		t.Fatalf("rate full RetryAt = %v, want %v", full.RetryAt, want)
	}
	return full
}

func dispatchAndFinish(t *testing.T, ticket *Ticket, tokens *int64) {
	t.Helper()
	ticket.Dispatched()
	ticket.Finish(Finish{Tokens: tokens})
}

func rateUsageForTest(e *Engine, key ScopeKey, unit Unit, per Window) int64 {
	combo, ok := rateComboIndex(unit, per)
	if !ok {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	return state.usedLocked(combo, e.clock.Now())
}

// oversizeCountForTest returns the largest per-combination record count.
func oversizeCountForTest(e *Engine, key ScopeKey) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	now := e.clock.Now()
	count := 0
	for combo := range state.rates {
		if n := len(state.rates[combo].oversize.events(now)); n > count {
			count = n
		}
	}
	return count
}

func usageEntriesForTest(e *Engine, key ScopeKey) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	now := e.clock.Now()
	entries := 0
	for combo := range state.rates {
		usage := &state.rates[combo]
		usage.pruneCarry(combo, now)
		for i := range usage.buckets {
			if usage.buckets[i].amount != 0 {
				entries++
			}
		}
		if usage.carry.amount != 0 {
			entries++
		}
		if usage.pending != 0 {
			entries++
		}
		entries += len(usage.oversize.events(now))
	}
	return entries
}

func TestRequestsPerMinute(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 60}}}))
	for i := 0; i < 60; i++ {
		ticket := mustAcquire(t, e, Holder{Session: "rpm", Route: "r"}, Want{Provider: "p"})
		dispatchAndFinish(t, ticket, nil)
	}
	_, err := e.TryAcquire(Holder{Session: "rpm", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(60*time.Second+600*time.Millisecond))

	clock.set(rateT0.Add(60*time.Second + 599*time.Millisecond))
	_, err = e.TryAcquire(Holder{Session: "rpm", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(60*time.Second+600*time.Millisecond))

	clock.set(rateT0.Add(60*time.Second + 600*time.Millisecond))
	ticket := mustAcquire(t, e, Holder{Session: "rpm", Route: "r"}, Want{Provider: "p"})
	ticket.Finish(Finish{})
	if got := rateUsageForTest(e, ScopeKey{Provider: "p"}, UnitRequests, PerMinute); got != 0 {
		t.Fatalf("requests/minute usage after the window = %d, want 0", got)
	}
}

func TestRequestsPerSecond(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 2}}}))
	for i := 0; i < 2; i++ {
		ticket := mustAcquire(t, e, Holder{Session: "rps", Route: "r"}, Want{Provider: "p"})
		dispatchAndFinish(t, ticket, nil)
	}
	_, err := e.TryAcquire(Holder{Session: "rps", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(time.Second+10*time.Millisecond))

	clock.set(rateT0.Add(time.Second + 10*time.Millisecond))
	ticket := mustAcquire(t, e, Holder{Session: "rps", Route: "r"}, Want{Provider: "p"})
	ticket.Finish(Finish{})
}

func TestTokensSettleToActual(t *testing.T) {
	t.Run("lower actual frees tokens", func(t *testing.T) {
		e, clock := newRateEngine(rateT0)
		e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerMinute, Limit: 10000}}}))
		ticket := mustAcquire(t, e, Holder{Session: "tokens", Route: "r"}, Want{Provider: "p", Tokens: 6000})
		clock.set(rateT0.Add(100 * time.Millisecond))
		dispatchAndFinish(t, ticket, ptr(int64(3000)))

		seven := mustAcquire(t, e, Holder{Session: "tokens", Route: "r"}, Want{Provider: "p", Tokens: 7000})
		dispatchAndFinish(t, seven, nil)
		_, err := e.TryAcquire(Holder{Session: "tokens", Route: "r"}, Want{Provider: "p", Tokens: 1})
		mustRateFull(t, err)
	})

	t.Run("higher actual consumes tokens", func(t *testing.T) {
		e, clock := newRateEngine(rateT0)
		e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerMinute, Limit: 10000}}}))
		ticket := mustAcquire(t, e, Holder{Session: "tokens", Route: "r"}, Want{Provider: "p", Tokens: 6000})
		clock.set(rateT0.Add(100 * time.Millisecond))
		dispatchAndFinish(t, ticket, ptr(int64(9000)))

		_, err := e.TryAcquire(Holder{Session: "tokens", Route: "r"}, Want{Provider: "p", Tokens: 2000})
		mustRateFull(t, err)
	})
}

func TestOversizeOnlyWhenEmpty(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 230000})
	dispatchAndFinish(t, ticket, nil)

	clock.set(rateT0.Add(22*time.Second + 999*time.Millisecond))
	_, err := e.TryAcquire(Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(23*time.Second))

	clock.set(rateT0.Add(23 * time.Second))
	ticket = mustAcquire(t, e, Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 1})
	ticket.Finish(Finish{})
}

func TestOversizeWaitsForEmptyWindow(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	first := mustAcquire(t, e, Holder{Session: "first", Route: "r"}, Want{Provider: "p", Tokens: 1})
	dispatchAndFinish(t, first, nil)

	clock.set(rateT0.Add(500 * time.Millisecond))
	_, err := e.TryAcquire(Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 230000})
	mustRateFullAt(t, err, rateT0.Add(time.Second+10*time.Millisecond))

	clock.set(rateT0.Add(time.Second + 10*time.Millisecond))
	ticket := mustAcquire(t, e, Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 230000})
	ticket.Finish(Finish{})
}

func TestOversizeExpiryRoundsUpMillisecond(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 40001})
	dispatchAndFinish(t, ticket, nil)

	clock.set(rateT0.Add(4 * time.Second))
	_, err := e.TryAcquire(Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(4*time.Second+time.Millisecond))

	clock.set(rateT0.Add(4*time.Second + time.Millisecond))
	ticket = mustAcquire(t, e, Holder{Session: "oversize", Route: "r"}, Want{Provider: "p", Tokens: 1})
	ticket.Finish(Finish{})
}

func TestSettleBeyondLimitExtends(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 8000})
	ticket.Dispatched()
	clock.set(rateT0.Add(500 * time.Millisecond))
	ticket.Finish(Finish{Tokens: ptr(int64(23000))})

	clock.set(rateT0.Add(2*time.Second + 299*time.Millisecond))
	_, err := e.TryAcquire(Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(2300*time.Millisecond))

	clock.set(rateT0.Add(2300 * time.Millisecond))
	ticket = mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 1})
	ticket.Finish(Finish{})
}

func TestSettleAfterWindowStillExtends(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 8000})
	ticket.Dispatched()
	clock.set(rateT0.Add(2 * time.Second))
	ticket.Finish(Finish{Tokens: ptr(int64(230000))})

	clock.set(rateT0.Add(22*time.Second + 999*time.Millisecond))
	_, err := e.TryAcquire(Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(23*time.Second))

	clock.set(rateT0.Add(23 * time.Second))
	ticket = mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 1})
	ticket.Finish(Finish{})
}

func TestSettleAfterWindowWithinLimitIgnored(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 8000})
	ticket.Dispatched()
	clock.set(rateT0.Add(2 * time.Second))
	ticket.Finish(Finish{Tokens: ptr(int64(9000))})

	// The send's segment slid out, and the actual value did not exceed the limit,
	// so it is not recorded again and no oversize record was created.
	if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 0 {
		t.Fatalf("tokens/seconds usage after ignored late settlement = %d, want 0", got)
	}
	if got := oversizeCountForTest(e, key); got != 0 {
		t.Fatalf("oversize records after ignored late settlement = %d, want 0", got)
	}
	next := mustAcquire(t, e, Holder{Session: "settle", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	next.Finish(Finish{})
}

func TestPendingReservationDoesNotExpire(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}))
	first := mustAcquire(t, e, Holder{Session: "pending", Route: "r"}, Want{Provider: "p"})

	clock.set(rateT0.Add(1500 * time.Millisecond))
	_, err := e.TryAcquire(Holder{Session: "second", Route: "r"}, Want{Provider: "p"})
	_ = mustRateFullAt(t, err, rateT0.Add(2510*time.Millisecond))
	if got := rateUsageForTest(e, ScopeKey{Provider: "p"}, UnitRequests, PerSecond); got != 1 {
		t.Fatalf("requests/second usage for pending ticket = %d, want 1", got)
	}

	first.Dispatched()
	clock.set(rateT0.Add(2 * time.Second))
	_, err = e.TryAcquire(Holder{Session: "second", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(2510*time.Millisecond))

	clock.set(rateT0.Add(2510 * time.Millisecond))
	second := mustAcquire(t, e, Holder{Session: "second", Route: "r"}, Want{Provider: "p"})
	first.Finish(Finish{})
	second.Finish(Finish{})
}

func TestPendingReservationRefund(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerMinute, Limit: 10000}}}))
	reserved := mustAcquire(t, e, Holder{Session: "pending", Route: "r"}, Want{Provider: "p", Tokens: 6000})
	reserved.Finish(Finish{})

	clock.set(rateT0.Add(time.Second))
	ticket := mustAcquire(t, e, Holder{Session: "pending", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	ticket.Finish(Finish{})
}

func TestFailedKeepsEstimate(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerMinute, Limit: 10000}}}))
	failed := mustAcquire(t, e, Holder{Session: "failed", Route: "r"}, Want{Provider: "p", Tokens: 6000})
	dispatchAndFinish(t, failed, nil)

	clock.set(rateT0.Add(time.Second))
	four := mustAcquire(t, e, Holder{Session: "failed", Route: "r"}, Want{Provider: "p", Tokens: 4000})
	dispatchAndFinish(t, four, nil)
	_, err := e.TryAcquire(Holder{Session: "failed", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFull(t, err)
}

func TestUndispatchedRefundsUsage(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{
		{Unit: UnitRequests, Per: PerSecond, Limit: 1},
		{Unit: UnitTokens, Per: PerMinute, Limit: 10000},
	}}))
	ticket := mustAcquire(t, e, Holder{Session: "undispatched", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	ticket.Finish(Finish{Tokens: ptr(int64(10000))})

	clock.set(rateT0.Add(time.Second))
	next := mustAcquire(t, e, Holder{Session: "undispatched", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	next.Finish(Finish{})
}

func TestRetryAtIsLatestFailingRule(t *testing.T) {
	start := rateT0.Add(-30 * time.Second)
	e, clock := newRateEngine(start)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m"}

	// The 35000-token model send happens while only the model's TPM rule exists,
	// so it is not blocked and stays in that window until t0+30.6s.
	e.Publish(Config{model: {Rates: []Rate{{Unit: UnitTokens, Per: PerMinute, Limit: 35000}}}})
	heavy := mustAcquire(t, e, Holder{Session: "old", Route: "r"}, Want{Provider: "p", Model: "m", Tokens: 35000})
	dispatchAndFinish(t, heavy, nil)

	// Sixty provider-only sends at t0 fill provider RPS (release 1.01s) and RPM
	// (release 60.6s) without touching the model. At probe time the failing rules
	// are checked in this order: provider RPS 1.01s, provider RPM 60.6s, model TPS
	// passes (its window is empty and the probe is oversize), model TPM 30.6s.
	// The latest of all failing rules is 60.6s; first-failing is 1.01s and
	// last-failing is 30.6s, so this same fixture rejects both mutations.
	clock.set(rateT0)
	e.Publish(Config{
		provider: {Rates: []Rate{
			{Unit: UnitRequests, Per: PerSecond, Limit: 60},
			{Unit: UnitRequests, Per: PerMinute, Limit: 60},
		}},
		model: {Rates: []Rate{
			{Unit: UnitTokens, Per: PerSecond, Limit: 1},
			{Unit: UnitTokens, Per: PerMinute, Limit: 35000},
		}},
	})
	for i := 0; i < 60; i++ {
		ticket := mustAcquire(t, e, Holder{Session: "fill", Route: "r"}, Want{Provider: "p"})
		dispatchAndFinish(t, ticket, nil)
	}
	_, err := e.TryAcquire(Holder{Session: "probe", Route: "r"}, Want{Provider: "p", Model: "m", Tokens: 1000})
	mustRateFullAt(t, err, rateT0.Add(60*time.Second+600*time.Millisecond))
}

func TestConcurrencyAndRateFullHasNilRetryAt(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{
		Concurrency: 1,
		Rates:       []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}},
	}))
	holder := mustAcquire(t, e, Holder{Session: "strong", Route: "r"}, Want{Provider: "p"})
	holder.Dispatched()
	clock.set(rateT0.Add(100 * time.Millisecond))
	holder.Finish(Finish{Hold: &Hold{
		StrongUntil: rateT0.Add(60 * time.Second),
		ExpiresAt:   rateT0.Add(300 * time.Second),
	}})

	_, err := e.TryAcquire(Holder{Session: "other", Route: "r"}, Want{Provider: "p"})
	mustConcurrencyFull(t, err)
}

func TestRateFullDoesNotReclaimHold(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{
		Concurrency: 1,
		Rates:       []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}},
	}))
	holder := mustAcquire(t, e, Holder{Session: "weak", Route: "r"}, Want{Provider: "p"})
	holder.Dispatched()
	holder.Finish(Finish{Hold: &Hold{ExpiresAt: rateT0.Add(300 * time.Second)}})
	clock.set(rateT0.Add(time.Millisecond))

	_, err := e.TryAcquire(Holder{Session: "other", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(time.Second+10*time.Millisecond))
	if _, ok := holdForTest(e, Holder{Session: "weak", Route: "r"}); !ok {
		t.Fatal("rate-full admission reclaimed the weak hold")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after rate-full admission = %d, want 1", got)
	}
}

func TestClockJumpExpiresUsageAndHolds(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{
		Concurrency: 1,
		Rates: []Rate{
			{Unit: UnitRequests, Per: PerSecond, Limit: 1},
			{Unit: UnitTokens, Per: PerMinute, Limit: 10000},
		},
	}))
	old := mustAcquire(t, e, Holder{Session: "old", Route: "r"}, Want{Provider: "p", Tokens: 6000})
	old.Dispatched()
	old.Finish(Finish{Hold: &Hold{ExpiresAt: rateT0.Add(300 * time.Second)}})
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("fake clock has %d timers before jump, want 0", got)
	}

	clock.set(rateT0.Add(10 * time.Minute))
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("clock jump ran %d timers, want none", got)
	}
	fresh := mustAcquire(t, e, Holder{Session: "fresh", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	fresh.Finish(Finish{})
}

func TestAllCombosAccountBeforeRulePublish(t *testing.T) {
	e, _ := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Concurrency: 2}))
	for i := 0; i < 2; i++ {
		ticket := mustAcquire(t, e, Holder{Session: "early", Route: "r"}, Want{Provider: "p", Tokens: 5000})
		dispatchAndFinish(t, ticket, nil)
	}
	for _, combo := range []struct {
		unit Unit
		per  Window
	}{{UnitRequests, PerSecond}, {UnitRequests, PerMinute}, {UnitTokens, PerSecond}, {UnitTokens, PerMinute}} {
		want := int64(2)
		if combo.unit == UnitTokens {
			want = 10000
		}
		if got := rateUsageForTest(e, key, combo.unit, combo.per); got != want {
			t.Fatalf("%s/%s usage before rules = %d, want %d", combo.unit, combo.per, got, want)
		}
	}

	e.Publish(rateConfig("p", Limits{
		Concurrency: 2,
		Rates: []Rate{
			{Unit: UnitRequests, Per: PerMinute, Limit: 2},
			{Unit: UnitTokens, Per: PerMinute, Limit: 10000},
		},
	}))
	_, err := e.TryAcquire(Holder{Session: "early", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(60*time.Second+600*time.Millisecond))
}

func TestPublishPreservesRateStateForSameKeyAndNewKeyStartsEmpty(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	rpm := Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}}
	e.Publish(rateConfig("p", rpm))
	old := mustAcquire(t, e, Holder{Session: "p", Route: "r"}, Want{Provider: "p"})
	dispatchAndFinish(t, old, nil)

	e.Publish(Config{
		{Provider: "p"}: rpm,
		{Provider: "q"}: rpm,
	})
	_, err := e.TryAcquire(Holder{Session: "p", Route: "r"}, Want{Provider: "p"})
	mustRateFullAt(t, err, rateT0.Add(60*time.Second+600*time.Millisecond))

	clock.set(rateT0.Add(time.Second))
	fresh := mustAcquire(t, e, Holder{Session: "q", Route: "r"}, Want{Provider: "q"})
	fresh.Finish(Finish{})
}

func TestPublishRecreatedKeyStartsRateEmpty(t *testing.T) {
	e, _ := newRateEngine(rateT0)
	rpm := Limits{Rates: []Rate{{Unit: UnitRequests, Per: PerMinute, Limit: 1}}}
	e.Publish(rateConfig("p", rpm))
	old := mustAcquire(t, e, Holder{Session: "p", Route: "r"}, Want{Provider: "p"})
	dispatchAndFinish(t, old, nil)

	e.Publish(Config{})
	e.Publish(rateConfig("p", rpm))
	fresh := mustAcquire(t, e, Holder{Session: "p", Route: "r"}, Want{Provider: "p"})
	fresh.Finish(Finish{})
}

func TestOversizeMergesConservativelyWithinInflightBound(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{
		Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}},
	}))

	first := mustAcquire(t, e, Holder{Session: "first", Route: "r"}, Want{Provider: "p", Tokens: 8000})
	first.Dispatched()
	clock.set(rateT0.Add(time.Second + 10*time.Millisecond))
	second := mustAcquire(t, e, Holder{Session: "second", Route: "r"}, Want{Provider: "p", Tokens: 8000})
	second.Dispatched()

	clock.set(rateT0.Add(1100 * time.Millisecond))
	first.Finish(Finish{Tokens: ptr(int64(23000))})
	if got, bound := oversizeCountForTest(e, key), inflightForTest(t, e, key)+1; got > bound {
		t.Fatalf("oversize records after first settlement = %d, want <= inflight+1 = %d", got, bound)
	}
	clock.set(rateT0.Add(1200 * time.Millisecond))
	second.Finish(Finish{Tokens: ptr(int64(23000))})
	if got, bound := oversizeCountForTest(e, key), inflightForTest(t, e, key)+1; got > bound {
		t.Fatalf("oversize records after both settlements = %d, want <= inflight+1 = %d", got, bound)
	}

	clock.set(rateT0.Add(2500 * time.Millisecond))
	// Merging may only overcount: both sends' records are live here.
	if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got < 46000 {
		t.Fatalf("tokens/seconds usage after conservative merge = %d, want >= 46000", got)
	}
	_, err := e.TryAcquire(Holder{Session: "next", Route: "r"}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(3310*time.Millisecond))

	clock.set(rateT0.Add(3310 * time.Millisecond))
	next := mustAcquire(t, e, Holder{Session: "next", Route: "r"}, Want{Provider: "p", Tokens: 1})
	next.Finish(Finish{})
}

func TestBucketReuseKeepsPreviousGeneration(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	first := mustAcquire(t, e, Holder{Session: "first", Route: "r"}, Want{Provider: "p", Tokens: 1})
	dispatchAndFinish(t, first, nil)

	// The first use's wheel slot is reused one full turn later (+1s), while
	// its bucket is still live by the conservative +10ms margin. Its amount must
	// be carried, not overwritten: at 1.002s both uses together count.
	clock.set(rateT0.Add(1001 * time.Millisecond))
	second := mustAcquire(t, e, Holder{Session: "second", Route: "r"}, Want{Provider: "p", Tokens: 1})
	dispatchAndFinish(t, second, nil)
	clock.set(rateT0.Add(1002 * time.Millisecond))
	if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 2 {
		t.Fatalf("tokens/seconds usage after slot reuse = %d, want 2", got)
	}
	_, err := e.TryAcquire(Holder{Session: "probe", Route: "r"}, Want{Provider: "p", Tokens: 10000})
	mustRateFull(t, err)
	exact := mustAcquire(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p", Tokens: 9998})
	exact.Finish(Finish{})

	clock.set(rateT0.Add(1010 * time.Millisecond))
	if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 1 {
		t.Fatalf("tokens/seconds usage after carried bucket expiry = %d, want 1", got)
	}
}

func TestRateMemoryBounded(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Concurrency: 1024}))
	// Four combinations, each with 100 fixed buckets, one carry slot, one pending
	// counter, and one oversize amount/expiry entry.
	bound := rateComboCount * (BucketsPerWindow + 3)

	for i := 0; i < 100000; i++ {
		clock.set(rateT0.Add(time.Duration(i) * 500 * time.Microsecond))
		ticket := mustAcquire(t, e, Holder{Session: "memory", Route: "r"}, Want{Provider: "p", Tokens: 1})
		dispatchAndFinish(t, ticket, nil)
		if got := usageEntriesForTest(e, key); got > bound {
			t.Fatalf("iteration %d: usage entries = %d, want <= %d", i, got, bound)
		}
	}
	if got := inflightForTest(t, e, key); got != 0 {
		t.Fatalf("inflight after memory loop = %d, want 0", got)
	}
	if got := usageEntriesForTest(e, key); got == 0 {
		t.Fatal("memory loop recorded no usage entries; the helper would not detect growth")
	}
}
