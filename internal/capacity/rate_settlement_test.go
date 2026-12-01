package capacity

import (
	"testing"
	"time"
)

func TestOversizeSettlementRevokesEstimateExpiry(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 230000})
	ticket.Dispatched()
	clock.set(rateT0.Add(500 * time.Millisecond))
	ticket.Finish(Finish{Tokens: ptr(int64(23000))})

	_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(2300*time.Millisecond))
	clock.set(rateT0.Add(2300 * time.Millisecond))
	next := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 1})
	next.Finish(Finish{})
}

func TestOversizeZeroSettlementDoesNotExtendNextSend(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	ticket := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 230000})
	ticket.Dispatched()
	clock.set(rateT0.Add(500 * time.Millisecond))
	ticket.Finish(Finish{Tokens: ptr(int64(0))})
	if got := oversizeCountForTest(e, key); got != 0 {
		t.Fatalf("oversize records after zero settlement = %d, want 0", got)
	}

	second := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 23000})
	dispatchAndFinish(t, second, nil)
	_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(2800*time.Millisecond))
	clock.set(rateT0.Add(2800 * time.Millisecond))
	next := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 1})
	next.Finish(Finish{})
}

func TestOversizeComboExpirySurvivesOtherRuleRemoval(t *testing.T) {
	for _, finish := range []string{"active", "keep estimate", "actual"} {
		t.Run(finish, func(t *testing.T) {
			e, clock := newRateEngine(rateT0)
			key := ScopeKey{Provider: "p"}
			tps := Rate{Unit: UnitTokens, Per: PerSecond, Limit: 10000}
			tpm := Rate{Unit: UnitTokens, Per: PerMinute, Limit: 10000}
			e.Publish(rateConfig("p", Limits{Rates: []Rate{tps, tpm}}))
			ticket := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 230000})
			ticket.Dispatched()
			switch finish {
			case "keep estimate":
				ticket.Finish(Finish{})
			case "actual":
				ticket.Finish(Finish{Tokens: ptr(int64(230000))})
			}
			clock.set(rateT0.Add(23 * time.Second))
			_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
			mustRateFullAt(t, err, rateT0.Add(1380*time.Second))
			if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 0 {
				t.Errorf("TPS usage at its expiry = %d, want 0", got)
			}
			if got := rateUsageForTest(e, key, UnitTokens, PerMinute); got != 230000 {
				t.Errorf("TPM usage before its expiry = %d, want 230000", got)
			}
			e.Publish(rateConfig("p", Limits{Rates: []Rate{tps}}))
			next := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 1})
			next.Finish(Finish{})
			ticket.Finish(Finish{})
		})
	}
}

func TestOversizeOverlappingSettlementsPreserveOtherContributions(t *testing.T) {
	for _, keepLast := range []bool{false, true} {
		t.Run(map[bool]string{false: "replace all estimates", true: "keep last estimate"}[keepLast], func(t *testing.T) {
			e, clock := newRateEngine(rateT0)
			key := ScopeKey{Provider: "p"}
			// A same-key limit reduction between reservation and send leaves all
			// three estimates active, each with its own proportional expiry.
			e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 1000000}}}))
			first := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 100000})
			second := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 200000})
			third := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 300000})
			e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
			first.Dispatched()
			second.Dispatched()
			third.Dispatched()
			clock.set(rateT0.Add(500 * time.Millisecond))
			first.Finish(Finish{Tokens: ptr(int64(0))})
			if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 500000 {
				t.Fatalf("usage after removing first estimate = %d, want 500000", got)
			}
			second.Finish(Finish{Tokens: ptr(int64(23000))})
			if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got != 323000 {
				t.Fatalf("usage with active and finished contributions = %d, want 323000", got)
			}
			expiry := rateT0.Add(2300 * time.Millisecond)
			if keepLast {
				third.Finish(Finish{})
				expiry = rateT0.Add(30 * time.Second)
			} else {
				third.Finish(Finish{Tokens: ptr(int64(11000))})
			}
			_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
			mustRateFullAt(t, err, expiry)
			clock.set(rateT0.Add(2 * time.Second))
			minimum := int64(23000)
			if keepLast {
				minimum = 323000
			}
			if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got < minimum {
				t.Fatalf("remaining usage = %d, want >= %d", got, minimum)
			}
			clock.set(expiry)
			next := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 1})
			next.Finish(Finish{})
		})
	}
}

func TestOversizeExpiredEstimateSettlementPreservesNewSend(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	old := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 23000})
	old.Dispatched()
	clock.set(rateT0.Add(2300 * time.Millisecond))
	newer := mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 30000})
	newer.Dispatched()
	old.Finish(Finish{Tokens: ptr(int64(0))})
	_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(5300*time.Millisecond))
	newer.Finish(Finish{})
}

func TestOversizeSettlementRecordsBoundedByActivePlusOne(t *testing.T) {
	e, clock := newRateEngine(rateT0)
	key := ScopeKey{Provider: "p"}
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 1000000000}}}))
	tickets := make([]*Ticket, 64)
	for i := range tickets {
		tickets[i] = mustAcquire(t, e, Holder{}, Want{Provider: "p", Tokens: 230000})
	}
	e.Publish(rateConfig("p", Limits{Rates: []Rate{{Unit: UnitTokens, Per: PerSecond, Limit: 10000}}}))
	for _, ticket := range tickets {
		ticket.Dispatched()
	}
	clock.set(rateT0.Add(500 * time.Millisecond))
	for i, ticket := range tickets {
		ticket.Finish(Finish{Tokens: ptr(int64(23000))})
		active := len(tickets) - i - 1
		if got := oversizeCountForTest(e, key); got > active+1 {
			t.Fatalf("settlement %d: records = %d, want <= active+1 = %d", i, got, active+1)
		}
		minimum := int64(active)*230000 + int64(i+1)*23000
		if got := rateUsageForTest(e, key, UnitTokens, PerSecond); got < minimum {
			t.Fatalf("settlement %d: usage = %d, want >= %d", i, got, minimum)
		}
	}
	_, err := e.TryAcquire(Holder{}, Want{Provider: "p", Tokens: 1})
	mustRateFullAt(t, err, rateT0.Add(2300*time.Millisecond))
	clock.set(rateT0.Add(2300 * time.Millisecond))
	if got := oversizeCountForTest(e, key); got != 0 {
		t.Fatalf("records after actual expiry = %d, want 0", got)
	}
}
