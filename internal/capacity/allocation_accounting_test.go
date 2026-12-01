package capacity

import (
	"context"
	"testing"
	"time"
)

// allocationCountsForTest returns the accounting counters of one target. The
// provider and model keys are separate so a shared provider total can be
// checked beside an isolated public-model count.
func allocationCountsForTest(t *testing.T, e *Engine, key ScopeKey) (pending, inflight, holds int) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.ledger[key]
	if state == nil {
		t.Fatalf("accounting state %+v is missing", key)
	}
	return state.pending, state.inflight, state.holdCount
}

func allocationStateForTest(t *testing.T, e *Engine, key ScopeKey) *scopeState {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.ledger[key]
	if state == nil {
		t.Fatalf("accounting state %+v is missing", key)
	}
	return state
}

func allocationStateGoneForTest(e *Engine, key ScopeKey) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ledger[key] == nil
}

// TestAllocationUnlimitedInflightSurvivesPublish is T04's unlimited-target
// accounting RED: an unconfigured target must produce a real ticket whose
// pending reservation moves once to inflight and survives adding, changing and
// removing its limits until Finish releases it.
func TestAllocationUnlimitedInflightSurvivesPublish(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m1"}
	holder := Holder{Session: "unlimited", Route: "route-a"}

	ticket := mustAcquire(t, e, holder, Want{Provider: "p", Model: "m1", Tokens: 1})
	providerState := allocationStateForTest(t, e, provider)
	modelState := allocationStateForTest(t, e, model)

	for _, key := range []ScopeKey{provider, model} {
		if pending, inflight, holds := allocationCountsForTest(t, e, key); pending != 1 || inflight != 0 || holds != 0 {
			t.Fatalf("%+v after unlimited admission = pending %d inflight %d holds %d, want 1/0/0", key, pending, inflight, holds)
		}
	}
	if scopes := e.Snapshot(0).Scopes; len(scopes) != 0 {
		t.Fatalf("unlimited accounting exposed %d configured scopes, want none", len(scopes))
	}

	ticket.Dispatched()
	ticket.Dispatched()
	for _, key := range []ScopeKey{provider, model} {
		if pending, inflight, _ := allocationCountsForTest(t, e, key); pending != 0 || inflight != 1 {
			t.Fatalf("%+v after Dispatched = pending %d inflight %d, want 0/1", key, pending, inflight)
		}
	}

	e.Publish(Config{provider: {Concurrency: 2}})
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 1 {
		t.Fatalf("provider after adding a limit = pending %d inflight %d, want 0/1", pending, inflight)
	}
	e.Publish(Config{provider: {Concurrency: 1}})
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 1 {
		t.Fatalf("provider after changing its limit = pending %d inflight %d, want 0/1", pending, inflight)
	}
	e.Publish(Config{})
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 1 {
		t.Fatalf("provider after cancelling its limit = pending %d inflight %d, want 0/1", pending, inflight)
	}
	if e.scopes[provider] != nil {
		t.Fatal("cancelled provider limit is still exposed as configured")
	}
	e.Publish(Config{model: {Concurrency: 3}})
	if pending, inflight, _ := allocationCountsForTest(t, e, model); pending != 0 || inflight != 1 {
		t.Fatalf("model after re-adding a limit = pending %d inflight %d, want 0/1", pending, inflight)
	}

	ticket.Finish(Finish{})
	ticket.Finish(Finish{})
	ticket.Dispatched()
	for _, state := range []*scopeState{providerState, modelState} {
		if state.pending != 0 || state.inflight != 0 {
			t.Fatalf("ticket's state after Finish = pending %d inflight %d, want 0/0", state.pending, state.inflight)
		}
	}
	e.Publish(Config{})
	for _, key := range []ScopeKey{provider, model} {
		if !allocationStateGoneForTest(e, key) {
			t.Fatalf("idle unconfigured state %+v was not reclaimed", key)
		}
	}
}

// TestAllocationSharedScopeCounting is T04's shared-scope RED: every real
// ticket shares the provider total regardless of route or branch, while each
// public model has its own isolated model scope. Wait grants use the same
// ledger as TryAcquire.
func TestAllocationSharedScopeCounting(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	modelA := ScopeKey{Provider: "p", Model: "m1"}
	modelB := ScopeKey{Provider: "p", Model: "m2"}
	otherProvider := ScopeKey{Provider: "q"}
	otherModel := ScopeKey{Provider: "q", Model: "m1"}

	first := mustAcquire(t, e, Holder{Session: "s1", Route: "route-a"}, Want{Provider: "p", Model: "m1", Tokens: 1})
	second := mustAcquire(t, e, Holder{Session: "s2", Route: "route-b"}, Want{Provider: "p", Model: "m1", Tokens: 1})
	index, waited, err := e.Wait(context.Background(), WaitSpec{
		Holder: Holder{Session: "s3", Route: "route-c"},
		Wants:  []Want{{Provider: "p", Model: "m1", Tokens: 1}},
		Hot:    -1,
	}, engineT0.Add(time.Minute))
	if err != nil || index != 0 || waited == nil {
		t.Fatalf("unlimited Wait = (%d, %v, %v), want a real ticket", index, waited, err)
	}
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 3 || inflight != 0 {
		t.Fatalf("provider after three routes = pending %d inflight %d, want 3/0", pending, inflight)
	}
	if pending, inflight, _ := allocationCountsForTest(t, e, modelA); pending != 3 || inflight != 0 {
		t.Fatalf("m1 after three routes = pending %d inflight %d, want 3/0", pending, inflight)
	}

	fourth := mustAcquire(t, e, Holder{Session: "s4", Route: "route-d"}, Want{Provider: "p", Model: "m2", Tokens: 1})
	fifth := mustAcquire(t, e, Holder{Session: "s5", Route: "route-e"}, Want{Provider: "q", Model: "m1", Tokens: 1})
	if pending, _, _ := allocationCountsForTest(t, e, provider); pending != 4 {
		t.Fatalf("provider p after another public model = pending %d, want 4", pending)
	}
	if pending, _, _ := allocationCountsForTest(t, e, modelB); pending != 1 {
		t.Fatalf("m2 pending = %d, want 1", pending)
	}
	if pending, _, _ := allocationCountsForTest(t, e, modelA); pending != 3 {
		t.Fatalf("m1 changed by another model/provider = pending %d, want 3", pending)
	}
	if pending, _, _ := allocationCountsForTest(t, e, otherProvider); pending != 1 {
		t.Fatalf("provider q pending = %d, want 1", pending)
	}
	if pending, _, _ := allocationCountsForTest(t, e, otherModel); pending != 1 {
		t.Fatalf("provider q model m1 pending = %d, want 1", pending)
	}

	first.Dispatched()
	second.Dispatched()
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 2 || inflight != 2 {
		t.Fatalf("provider after two dispatches = pending %d inflight %d, want 2/2", pending, inflight)
	}
	if pending, inflight, _ := allocationCountsForTest(t, e, modelA); pending != 1 || inflight != 2 {
		t.Fatalf("m1 after two dispatches = pending %d inflight %d, want 1/2", pending, inflight)
	}
	waited.Dispatched()
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 3 {
		t.Fatalf("provider after wait dispatch = pending %d inflight %d, want 1/3", pending, inflight)
	}
	first.Finish(Finish{})
	if pending, inflight, _ := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 2 {
		t.Fatalf("provider after one finish = pending %d inflight %d, want 1/2", pending, inflight)
	}

	providerState := allocationStateForTest(t, e, provider)
	modelState := allocationStateForTest(t, e, modelA)
	for _, ticket := range []*Ticket{second, waited, fourth, fifth} {
		ticket.Finish(Finish{})
	}
	if providerState.pending != 0 || providerState.inflight != 0 {
		t.Fatalf("provider after all finishes = pending %d inflight %d, want 0/0", providerState.pending, providerState.inflight)
	}
	if modelState.pending != 0 || modelState.inflight != 0 {
		t.Fatalf("m1 after all finishes = pending %d inflight %d, want 0/0", modelState.pending, modelState.inflight)
	}
	for _, key := range []ScopeKey{provider, modelA, modelB, otherProvider, otherModel} {
		if !allocationStateGoneForTest(e, key) {
			t.Fatalf("idle unconfigured scope %+v was not reclaimed", key)
		}
	}
}

// TestAllocationAccountingDoesNotChangeLegacyHolds is T04's compatibility RED:
// existing strong/weak hold reclamation, own-hold reuse, rate reserve/refund/
// settle and the Snapshot shape keep their old behavior while every ticket is
// accounted for exactly once.
func TestAllocationAccountingDoesNotChangeLegacyHolds(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	provider := ScopeKey{Provider: "p"}
	e.Publish(Config{provider: {Concurrency: 1}})
	held := Holder{Session: "held", Route: "route"}

	first := mustAcquire(t, e, held, Want{Provider: "p"})
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 0 {
		t.Fatalf("after admission = pending %d inflight %d holds %d, want 1/0/0", pending, inflight, holds)
	}
	first.Dispatched()
	first.Finish(Finish{Hold: &Hold{StrongUntil: engineT0.Add(60 * time.Second), ExpiresAt: engineT0.Add(300 * time.Second)}})
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 1 {
		t.Fatalf("after strong hold = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
	}

	other := Holder{Session: "other", Route: "route"}
	_, err := e.TryAcquire(other, Want{Provider: "p"})
	mustConcurrencyFull(t, err)
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 1 {
		t.Fatalf("full trial changed counters = pending %d inflight %d holds %d", pending, inflight, holds)
	}

	clock.set(engineT0.Add(60 * time.Second))
	second := mustAcquire(t, e, other, Want{Provider: "p"})
	if _, ok := holdForTest(e, held); ok {
		t.Fatal("weak hold was not reclaimed at StrongUntil")
	}
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 0 {
		t.Fatalf("after reclaim = pending %d inflight %d holds %d, want 1/0/0", pending, inflight, holds)
	}

	second.Dispatched()
	second.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	second.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(301 * time.Second)}})
	second.Dispatched()
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 1 {
		t.Fatalf("repeated Finish = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
	}

	reused := mustAcquire(t, e, other, Want{Provider: "p"})
	if _, ok := holdForTest(e, other); ok {
		t.Fatal("own hold survived its reuse")
	}
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 1 || inflight != 0 || holds != 0 {
		t.Fatalf("own-hold reuse = pending %d inflight %d holds %d, want 1/0/0", pending, inflight, holds)
	}
	reused.Finish(Finish{})

	e.DropHold(other)
	e.DropHold(other)
	if pending, inflight, holds := allocationCountsForTest(t, e, provider); pending != 0 || inflight != 0 || holds != 0 {
		t.Fatalf("after DropHold = pending %d inflight %d holds %d, want 0/0/0", pending, inflight, holds)
	}

	rateOnly := ScopeKey{Provider: "rate"}
	e.Publish(Config{
		provider: {Concurrency: 1},
		rateOnly: {Rates: []Rate{
			{Unit: UnitRequests, Per: PerSecond, Limit: 2},
			{Unit: UnitTokens, Per: PerSecond, Limit: 100},
		}},
	})
	rateTicket := mustAcquire(t, e, Holder{Session: "rate", Route: "route"}, Want{Provider: "rate", Tokens: 5})
	rateState := allocationStateForTest(t, e, rateOnly)
	requestCombo, _ := rateComboIndex(UnitRequests, PerSecond)
	tokenCombo, _ := rateComboIndex(UnitTokens, PerSecond)
	if pending, inflight, _ := allocationCountsForTest(t, e, rateOnly); pending != 1 || inflight != 0 {
		t.Fatalf("rate-only admission = pending %d inflight %d, want 1/0", pending, inflight)
	}
	if rateState.rates[requestCombo].pending != 1 || rateState.rates[tokenCombo].pending != 5 {
		t.Fatalf("rate pending = requests %d tokens %d, want 1/5", rateState.rates[requestCombo].pending, rateState.rates[tokenCombo].pending)
	}
	rateTicket.Finish(Finish{})
	if rateState.rates[requestCombo].pending != 0 || rateState.rates[tokenCombo].pending != 0 {
		t.Fatalf("cancelled rate reservation = requests %d tokens %d, want 0/0",
			rateState.rates[requestCombo].pending, rateState.rates[tokenCombo].pending)
	}

	rateTicket = mustAcquire(t, e, Holder{Session: "rate-2", Route: "route"}, Want{Provider: "rate", Tokens: 5})
	rateTicket.Dispatched()
	rateTicket.Finish(Finish{Tokens: ptr(int64(5))})
	if pending, inflight, _ := allocationCountsForTest(t, e, rateOnly); pending != 0 || inflight != 0 {
		t.Fatalf("settled rate-only ticket = pending %d inflight %d, want 0/0", pending, inflight)
	}
	snapshot := e.Snapshot(0)
	var scope ScopeSnapshot
	found := false
	for _, candidate := range snapshot.Scopes {
		if candidate.Key == rateOnly {
			scope, found = candidate, true
			break
		}
	}
	if !found {
		t.Fatal("configured rate-only scope is missing from Snapshot")
	}
	if scope.Concurrency != 0 || scope.InFlight != 0 {
		t.Fatalf("rate-only Snapshot = concurrency %d inflight %d, want 0/0", scope.Concurrency, scope.InFlight)
	}
	if len(scope.Rates) != 2 {
		t.Fatalf("rate-only Snapshot rates = %d, want 2", len(scope.Rates))
	}

	unlimited := mustAcquire(t, e, Holder{Session: "unlimited", Route: "route"}, Want{Provider: "free", Model: "m", Tokens: 1})
	if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "free"}); pending != 1 || inflight != 0 {
		t.Fatalf("unlimited admission = pending %d inflight %d, want 1/0", pending, inflight)
	}
	unlimited.Finish(Finish{})
	if !allocationStateGoneForTest(e, ScopeKey{Provider: "free"}) {
		t.Fatal("finished unlimited target was not reclaimed")
	}
}
