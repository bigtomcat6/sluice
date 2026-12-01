package capacity

import (
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

var engineT0 = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

func newTestEngine(clock *fakeClock) *Engine {
	return New(Clock{Now: clock.Now, AfterFunc: clock.AfterFunc})
}

func mustAcquire(t *testing.T, e *Engine, h Holder, w Want) *Ticket {
	t.Helper()
	ticket, err := e.TryAcquire(h, w)
	if err != nil {
		t.Fatalf("TryAcquire(%+v, %+v): %v", h, w, err)
	}
	if ticket == nil {
		t.Fatalf("TryAcquire(%+v, %+v) returned a nil ticket", h, w)
	}
	return ticket
}

func mustConcurrencyFull(t *testing.T, err error) *Full {
	t.Helper()
	if err == nil {
		t.Fatal("TryAcquire succeeded, want concurrency full")
	}
	var full *Full
	if !errors.As(err, &full) {
		t.Fatalf("TryAcquire error = %T %v, want *Full", err, err)
	}
	if full.Error() != "provider_capacity_full" {
		t.Fatalf("Full error text = %q, want provider_capacity_full", full.Error())
	}
	if full.RetryAt != nil {
		t.Fatalf("concurrency full RetryAt = %v, want nil", full.RetryAt)
	}
	return full
}

func occupancyForTest(e *Engine, key ScopeKey) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	// A request occupies its concurrency slot from admission, before dispatch.
	return state.inflight + state.pending + state.holdCount
}

// inflightForTest reports admitted occupancy without holds, the same value the
// pre-T04 engine kept in inflight alone.
func inflightForTest(t *testing.T, e *Engine, key ScopeKey) int {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	return state.inflight + state.pending
}

func holdsForTest(e *Engine) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.holds)
}

func shrinkExcessForTest(e *Engine, key ScopeKey) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.scopes[key]
	if state == nil {
		return 0
	}
	return e.shrink[state]
}

func holdForTest(e *Engine, h Holder) (*holdRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec, ok := e.holds[h]
	return rec, ok
}

func finishWithHold(t *testing.T, ticket *Ticket, strongUntil, expiresAt time.Time) {
	t.Helper()
	ticket.Dispatched()
	ticket.Finish(Finish{Hold: &Hold{StrongUntil: strongUntil, ExpiresAt: expiresAt}})
}

func TestNewDefaultsClock(t *testing.T) {
	e := New(Clock{})
	if e.clock.Now == nil || e.clock.AfterFunc == nil {
		t.Fatalf("zero clock fields = %+v, want defaults", e.clock)
	}
	if e.clock.Now().IsZero() {
		t.Fatal("default clock returned the zero time")
	}

	fixed := engineT0
	e = New(Clock{Now: func() time.Time { return fixed }})
	if got := e.clock.Now(); !got.Equal(fixed) {
		t.Fatalf("custom Now = %v, want %v", got, fixed)
	}
}

func TestConcurrencyBothScopes(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m1"}
	e := newTestEngine(clock)
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})

	h1, h2 := Holder{Session: "s1", Route: "r"}, Holder{Session: "s2", Route: "r"}
	t1 := mustAcquire(t, e, h1, Want{Provider: "p", Model: "m1"})
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy after first = %d, want 1", got)
	}
	if got := occupancyForTest(e, provider); got != 1 {
		t.Fatalf("provider occupancy after first = %d, want 1", got)
	}

	_, err := e.TryAcquire(h2, Want{Provider: "p", Model: "m1"})
	mustConcurrencyFull(t, err)
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy after full = %d, want 1", got)
	}

	t3 := mustAcquire(t, e, h2, Want{Provider: "p", Model: "m2"})
	if got := occupancyForTest(e, provider); got != 2 {
		t.Fatalf("provider occupancy after m2 = %d, want 2", got)
	}
	if _, ok := e.scopes[ScopeKey{Provider: "p", Model: "m2"}]; ok {
		t.Fatal("unconfigured m2 scope was created")
	}

	_, err = e.TryAcquire(Holder{Session: "s3", Route: "r"}, Want{Provider: "p", Model: "m2"})
	mustConcurrencyFull(t, err)
	if got := occupancyForTest(e, provider); got != 2 {
		t.Fatalf("provider occupancy after provider full = %d, want 2", got)
	}

	t1.Finish(Finish{})
	t3.Finish(Finish{})
	if got := occupancyForTest(e, provider); got != 0 {
		t.Fatalf("provider occupancy after finish = %d, want 0", got)
	}
	if got := occupancyForTest(e, model); got != 0 {
		t.Fatalf("model occupancy after finish = %d, want 0", got)
	}
}

func TestStrongHoldBlocksOthers(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h1 := Holder{Session: "holder", Route: "r"}

	t1 := mustAcquire(t, e, h1, Want{Provider: "p"})
	finishWithHold(t, t1, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after strong hold = %d, want 1", got)
	}

	clock.set(engineT0.Add(59 * time.Second))
	h2 := Holder{Session: "other", Route: "r"}
	_, err := e.TryAcquire(h2, Want{Provider: "p"})
	mustConcurrencyFull(t, err)
	if _, ok := holdForTest(e, h1); !ok {
		t.Fatal("strong hold was reclaimed")
	}

	clock.set(engineT0.Add(60 * time.Second))
	t2 := mustAcquire(t, e, h2, Want{Provider: "p"})
	if _, ok := holdForTest(e, h1); ok {
		t.Fatal("weak hold was not reclaimed at StrongUntil")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after takeover = %d, want 1", got)
	}
	t2.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after finish = %d, want 0", got)
	}
}

func TestOwnHoldReused(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p", Model: "m1"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h := Holder{Session: "own", Route: "r"}

	t1 := mustAcquire(t, e, h, Want{Provider: "p", Model: "m1"})
	finishWithHold(t, t1, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after hold = %d, want 1", got)
	}
	if _, ok := holdForTest(e, h); !ok {
		t.Fatal("setup hold is missing")
	}

	clock.set(engineT0.Add(10 * time.Second))
	t2 := mustAcquire(t, e, h, Want{Provider: "p", Model: "m1"})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy using own hold = %d, want 1", got)
	}
	if _, ok := holdForTest(e, h); ok {
		t.Fatal("own hold remained after it converted to running")
	}
	t2.Finish(Finish{})
}

func TestWeakHoldReclaimedOldestIdleFirst(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 2}})
	h1, h2 := Holder{Session: "oldest", Route: "r"}, Holder{Session: "newer", Route: "r"}

	t1 := mustAcquire(t, e, h1, Want{Provider: "p"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))

	clock.set(engineT0.Add(5 * time.Second))
	t2 := mustAcquire(t, e, h2, Want{Provider: "p"})
	finishWithHold(t, t2, time.Time{}, engineT0.Add(305*time.Second))

	clock.set(engineT0.Add(10 * time.Second))
	h3 := Holder{Session: "newcomer", Route: "r"}
	t3 := mustAcquire(t, e, h3, Want{Provider: "p"})
	if _, ok := holdForTest(e, h1); ok {
		t.Fatal("oldest idle hold was not reclaimed first")
	}
	if _, ok := holdForTest(e, h2); !ok {
		t.Fatal("newer hold was reclaimed before the oldest")
	}
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after oldest reclaim = %d, want 2", got)
	}
	t3.Finish(Finish{})
}

func TestWeakHoldReclaimedByIdleNotCreation(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 2}})

	// The first-created hold finishes later, so creation order and idle order
	// disagree. The reclaim must remove the one idle longer, not the older
	// registration.
	first := Holder{Session: "created-first", Route: "r"}
	t1 := mustAcquire(t, e, first, Want{Provider: "p"})

	second := Holder{Session: "created-second", Route: "r"}
	t2 := mustAcquire(t, e, second, Want{Provider: "p"})

	clock.set(engineT0.Add(5 * time.Second))
	t2.Dispatched()
	t2.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})

	clock.set(engineT0.Add(10 * time.Second))
	t1.Dispatched()
	t1.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})

	newcomer := Holder{Session: "newcomer", Route: "r"}
	t3 := mustAcquire(t, e, newcomer, Want{Provider: "p"})
	if _, ok := holdForTest(e, second); ok {
		t.Fatal("the longer-idle hold was not reclaimed first")
	}
	if _, ok := holdForTest(e, first); !ok {
		t.Fatal("the later-idle hold was reclaimed")
	}
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after reclaim = %d, want 2", got)
	}
	t3.Finish(Finish{})
	e.DropHold(first)
}

func TestNoReclaimWhenStillFull(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m1"}
	e := newTestEngine(clock)
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})

	weak := Holder{Session: "weak", Route: "r"}
	t1 := mustAcquire(t, e, weak, Want{Provider: "p", Model: "m2"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))

	strong := Holder{Session: "strong", Route: "r"}
	t2 := mustAcquire(t, e, strong, Want{Provider: "p", Model: "m1"})
	finishWithHold(t, t2, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
	if _, ok := holdForTest(e, weak); !ok {
		t.Fatal("setup weak hold is missing")
	}
	if _, ok := holdForTest(e, strong); !ok {
		t.Fatal("setup strong hold is missing")
	}

	_, err := e.TryAcquire(Holder{Session: "newcomer", Route: "r"}, Want{Provider: "p", Model: "m1"})
	mustConcurrencyFull(t, err)
	if _, ok := holdForTest(e, weak); !ok {
		t.Fatal("weak hold was reclaimed even though the model scope stayed full")
	}
	if _, ok := holdForTest(e, strong); !ok {
		t.Fatal("strong hold was reclaimed")
	}
	if got := occupancyForTest(e, provider); got != 2 {
		t.Fatalf("provider occupancy = %d, want 2", got)
	}
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy = %d, want 1", got)
	}
}

func TestHoldExpires(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h1 := Holder{Session: "holder", Route: "r"}

	t1 := mustAcquire(t, e, h1, Want{Provider: "p"})
	finishWithHold(t, t1, engineT0.Add(300*time.Second), engineT0.Add(300*time.Second))
	_, err := e.TryAcquire(Holder{Session: "other", Route: "r"}, Want{Provider: "p"})
	mustConcurrencyFull(t, err)

	clock.set(engineT0.Add(300 * time.Second))
	t2 := mustAcquire(t, e, Holder{Session: "after", Route: "r"}, Want{Provider: "p"})
	if _, ok := holdForTest(e, h1); ok {
		t.Fatal("expired hold remained")
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after expiry = %d, want 1", got)
	}
	t2.Finish(Finish{})
}

func TestDispatchElsewhereDropsHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	u, p := ScopeKey{Provider: "u"}, ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{
		u: {Concurrency: 2},
		p: {Concurrency: 2},
	})
	h := Holder{Session: "roamer", Route: "r"}

	t1 := mustAcquire(t, e, h, Want{Provider: "u"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, u); got != 1 {
		t.Fatalf("u occupancy after hold = %d, want 1", got)
	}

	t2 := mustAcquire(t, e, h, Want{Provider: "p"})
	if _, ok := holdForTest(e, h); ok {
		t.Fatal("hold survived a dispatch to another provider")
	}
	if got := occupancyForTest(e, u); got != 0 {
		t.Fatalf("u occupancy after moving = %d, want 0", got)
	}
	if got := occupancyForTest(e, p); got != 1 {
		t.Fatalf("p occupancy after acquire = %d, want 1", got)
	}
	t2.Finish(Finish{})
}

func TestNoConfigDropsHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h := Holder{Session: "s", Route: "r"}

	t1 := mustAcquire(t, e, h, Want{Provider: "p"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))

	ticket, err := e.TryAcquire(h, Want{Provider: "unconfigured", Model: "m"})
	if ticket == nil || err != nil {
		t.Fatalf("unlimited TryAcquire = (%v, %v), want an accounting ticket", ticket, err)
	}
	ticket.Finish(Finish{})
	if _, ok := holdForTest(e, h); ok {
		t.Fatal("own hold survived an unconfigured target")
	}
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after unconfigured target = %d, want 0", got)
	}
}

func TestOneHoldPerHolder(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 2}})
	h := Holder{Session: "same", Route: "r"}

	t1 := mustAcquire(t, e, h, Want{Provider: "p"})
	t2 := mustAcquire(t, e, h, Want{Provider: "p"})
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("two running occupancy = %d, want 2", got)
	}

	t1.Dispatched()
	t1.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after first finish = %d, want 2", got)
	}

	t2.Dispatched()
	t2.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(301 * time.Second)}})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after both finish = %d, want 1", got)
	}
	if got := holdsForTest(e); got != 1 {
		t.Fatalf("holds after both finish = %d, want 1", got)
	}
	rec, ok := holdForTest(e, h)
	if !ok {
		t.Fatal("replacement hold is missing")
	}
	if !rec.expiresAt.Equal(engineT0.Add(301 * time.Second)) {
		t.Fatalf("replacement hold expires at %v, want the later finish", rec.expiresAt)
	}
}

func TestNoHoldWhenScopeOverLimit(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 3}})
	t1 := mustAcquire(t, e, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
	t2 := mustAcquire(t, e, Holder{Session: "two", Route: "r"}, Want{Provider: "p"})
	t3 := mustAcquire(t, e, Holder{Session: "three", Route: "r"}, Want{Provider: "p"})
	if got := occupancyForTest(e, key); got != 3 {
		t.Fatalf("initial occupancy = %d, want 3", got)
	}

	e.Publish(Config{key: {Concurrency: 1}})
	if got := inflightForTest(t, e, key); got != 3 {
		t.Fatalf("published shrink interrupted %d inflight requests, want 3", got)
	}

	finishWithHold(t, t1, engineT0.Add(60*time.Second), engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, key); got != 2 {
		t.Fatalf("occupancy after first finish = %d, want 2", got)
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after over-limit finish = %d, want 0", got)
	}

	_, err := e.TryAcquire(Holder{Session: "blocked", Route: "r"}, Want{Provider: "p"})
	mustConcurrencyFull(t, err)

	t2.Dispatched()
	t2.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after second finish = %d, want 1", got)
	}
	// Occupancy now equals the new limit, so this release must not hold either.
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds at the new limit = %d, want 0", got)
	}

	t3.Dispatched()
	t3.Finish(Finish{Hold: &Hold{
		StrongUntil: engineT0.Add(60 * time.Second),
		ExpiresAt:   engineT0.Add(300 * time.Second),
	}})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after recovery hold = %d, want 1", got)
	}
	if got := holdsForTest(e); got != 1 {
		t.Fatalf("holds after recovery = %d, want 1", got)
	}

	e.DropHold(Holder{Session: "three", Route: "r"})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after drop = %d, want 0", got)
	}
}

// tryAcquireFull probes one admission that must be concurrency-full.
func tryAcquireFull(t *testing.T, e *Engine, h Holder, w Want) *Full {
	t.Helper()
	ticket, err := e.TryAcquire(h, w)
	if ticket != nil {
		ticket.Finish(Finish{})
	}
	return mustConcurrencyFull(t, err)
}

// TestPublishShrinkSnapshotOnlyForRealProviderExcess pins the captured excess
// to dispatched provider work: the first finite publication below the actual
// inflight count captures the difference, the same snapshot remains visible
// until inflight falls back to the new limit, and it is never renewed by later
// publications.
func TestPublishShrinkSnapshotOnlyForRealProviderExcess(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 5}})
	tickets := make([]*Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("s%d", i), Route: "r"}, Want{Provider: "p"})
		ticket.Dispatched()
		tickets = append(tickets, ticket)
	}

	e.Publish(Config{key: {Concurrency: 2}})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 3 {
		t.Fatalf("captured excess = %d, want 3", full.ShrinkExcess)
	}

	// An overlapping reduction must not recompute the captured snapshot.
	e.Publish(Config{key: {Concurrency: 1}})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 3 {
		t.Fatalf("republished excess = %d, want the original 3", full.ShrinkExcess)
	}
	e.Publish(Config{key: {Concurrency: 1}})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 3 {
		t.Fatalf("same-limit republish renewed excess = %d, want 3", full.ShrinkExcess)
	}

	tickets[0].Finish(Finish{})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 3 {
		t.Fatalf("excess after one finish = %d, want 3", full.ShrinkExcess)
	}
	// Raising back to 2 while still over keeps the original captured excess;
	// it is not a new reduction and must not be recomputed.
	e.Publish(Config{key: {Concurrency: 2}})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 3 {
		t.Fatalf("raise while over renewed excess = %d, want 3", full.ShrinkExcess)
	}
	tickets[1].Finish(Finish{})
	tickets[2].Finish(Finish{})
	if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 0 {
		t.Fatalf("excess at the new limit = %d, want no snapshot", full.ShrinkExcess)
	}
	tickets[3].Finish(Finish{})
	tickets[4].Finish(Finish{})
}

// TestPublishShrinkSnapshotCountsOnlyDispatchedProviderWork keeps pending
// reservations, cache holds and model-only reductions out of the snapshot.
func TestPublishShrinkSnapshotCountsOnlyDispatchedProviderWork(t *testing.T) {
	t.Run("pending is not active", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		key := ScopeKey{Provider: "p"}
		e := newTestEngine(clock)
		e.Publish(Config{key: {Concurrency: 5}})
		pending := make([]*Ticket, 0, 3)
		for i := 0; i < 3; i++ {
			pending = append(pending, mustAcquire(t, e, Holder{Session: fmt.Sprintf("p%d", i), Route: "r"}, Want{Provider: "p"}))
		}
		e.Publish(Config{key: {Concurrency: 2}})
		if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 0 {
			t.Fatalf("pending work captured excess = %d, want 0", full.ShrinkExcess)
		}
		for _, ticket := range pending {
			ticket.Finish(Finish{})
		}
	})

	t.Run("model scope is not a provider reduction", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		provider := ScopeKey{Provider: "p"}
		model := ScopeKey{Provider: "p", Model: "m"}
		e := newTestEngine(clock)
		e.Publish(Config{model: {Concurrency: 3}})
		tickets := make([]*Ticket, 0, 3)
		for i := 0; i < 3; i++ {
			ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("m%d", i), Route: "r"}, Want{Provider: "p", Model: "m"})
			ticket.Dispatched()
			tickets = append(tickets, ticket)
		}
		e.Publish(Config{model: {Concurrency: 1}})
		if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p", Model: "m"}); full.ShrinkExcess != 0 {
			t.Fatalf("model-only reduction captured excess = %d, want 0", full.ShrinkExcess)
		}
		if got := shrinkExcessForTest(e, provider); got != 0 {
			t.Fatalf("provider snapshot appeared for model-only reduction: %d", got)
		}
		for _, ticket := range tickets {
			ticket.Finish(Finish{})
		}
	})

	t.Run("unlimited to finite counts", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		key := ScopeKey{Provider: "p"}
		e := newTestEngine(clock)
		e.Publish(Config{})
		tickets := make([]*Ticket, 0, 3)
		for i := 0; i < 3; i++ {
			ticket := mustAcquire(t, e, Holder{Session: fmt.Sprintf("u%d", i), Route: "r"}, Want{Provider: "p"})
			ticket.Dispatched()
			tickets = append(tickets, ticket)
		}
		e.Publish(Config{key: {Concurrency: 2}})
		if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 1 {
			t.Fatalf("unlimited to finite excess = %d, want 1", full.ShrinkExcess)
		}
		for _, ticket := range tickets {
			ticket.Finish(Finish{})
		}
	})

	t.Run("no overage has no snapshot", func(t *testing.T) {
		clock := newFakeClock(engineT0)
		key := ScopeKey{Provider: "p"}
		e := newTestEngine(clock)
		e.Publish(Config{key: {Concurrency: 5}})
		first := mustAcquire(t, e, Holder{Session: "one", Route: "r"}, Want{Provider: "p"})
		first.Dispatched()
		second := mustAcquire(t, e, Holder{Session: "two", Route: "r"}, Want{Provider: "p"})
		second.Dispatched()
		e.Publish(Config{key: {Concurrency: 3}})
		third := mustAcquire(t, e, Holder{Session: "three", Route: "r"}, Want{Provider: "p"})
		if full := tryAcquireFull(t, e, Holder{Session: "probe", Route: "r"}, Want{Provider: "p"}); full.ShrinkExcess != 0 {
			t.Fatalf("reduction without overage captured excess = %d, want 0", full.ShrinkExcess)
		}
		third.Finish(Finish{})
		second.Finish(Finish{})
		first.Finish(Finish{})
		// A later fresh reduction to the current actual work has no excess.
		e.Publish(Config{key: {Concurrency: 1}})
		if got := shrinkExcessForTest(e, key); got != 0 {
			t.Fatalf("fresh empty reduction captured excess = %d, want 0", got)
		}
	})
}

func TestUndispatchedTicketRefunds(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h := Holder{Session: "cancel", Route: "r"}

	ticket := mustAcquire(t, e, h, Want{Provider: "p"})
	ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after undispatched finish = %d, want 0", got)
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after undispatched finish = %d, want 0", got)
	}

	t2 := mustAcquire(t, e, Holder{Session: "next", Route: "r"}, Want{Provider: "p"})
	t2.Finish(Finish{})
}

func TestFinishIdempotent(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 2}})
	h := Holder{Session: "once", Route: "r"}

	ticket := mustAcquire(t, e, h, Want{Provider: "p"})
	ticket.Dispatched()
	ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	rec, ok := holdForTest(e, h)
	if !ok {
		t.Fatal("first finish did not hold")
	}
	ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(301 * time.Second)}})
	ticket.Dispatched()
	again, ok := holdForTest(e, h)
	if !ok || !again.expiresAt.Equal(rec.expiresAt) {
		t.Fatalf("second finish changed the hold to %+v, want %v", again, rec.expiresAt)
	}
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy after repeated finish = %d, want 1", got)
	}

	lateHolder := Holder{Session: "late", Route: "r"}
	late := mustAcquire(t, e, lateHolder, Want{Provider: "p"})
	late.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	late.Dispatched()
	late.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(301 * time.Second)}})
	if _, ok := holdForTest(e, lateHolder); ok {
		t.Fatal("undispatched finish later allowed a hold")
	}
}

func TestNoHoldWithoutConcurrencyScope(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}}})
	h := Holder{Session: "rate-only", Route: "r"}

	ticket := mustAcquire(t, e, h, Want{Provider: "p"})
	ticket.Dispatched()
	ticket.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(300 * time.Second)}})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy without a concurrency scope = %d, want 0", got)
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds without a concurrency scope = %d, want 0", got)
	}
}

func TestPublishRemovalCancelsHoldsAndReleasesOldTickets(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 2}})

	h1 := Holder{Session: "hold", Route: "r"}
	t1 := mustAcquire(t, e, h1, Want{Provider: "p"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))

	h2 := Holder{Session: "inflight", Route: "r"}
	t2 := mustAcquire(t, e, h2, Want{Provider: "p"})
	e.mu.Lock()
	old := e.scopes[key]
	e.mu.Unlock()
	if old == nil {
		t.Fatal("scope state missing before removal")
	}

	e.Publish(Config{})
	if _, ok := holdForTest(e, h1); ok {
		t.Fatal("removed scope kept a hold")
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after removal = %d, want 0", got)
	}
	if _, ok := e.scopes[key]; ok {
		t.Fatal("removed scope state remained configured")
	}

	e.Publish(Config{key: {Concurrency: 1}})
	e.mu.Lock()
	fresh := e.scopes[key]
	oldPending, oldInflight := old.pending, old.inflight
	e.mu.Unlock()
	if fresh == nil || fresh != old {
		t.Fatalf("re-added scope state = %p, want the live state %p", fresh, old)
	}
	if oldPending != 1 || oldInflight != 0 {
		t.Fatalf("removed live state = pending %d inflight %d, want 1/0", oldPending, oldInflight)
	}

	// The unsent ticket still occupies the re-added limit until it finishes.
	_, err := e.TryAcquire(Holder{Session: "blocked", Route: "r"}, Want{Provider: "p"})
	mustConcurrencyFull(t, err)

	t2.Dispatched()
	t2.Finish(Finish{})
	e.mu.Lock()
	oldPending, oldInflight = old.pending, old.inflight
	e.mu.Unlock()
	if oldPending != 0 || oldInflight != 0 {
		t.Fatalf("old ticket after Finish = pending %d inflight %d, want 0/0", oldPending, oldInflight)
	}

	t3 := mustAcquire(t, e, Holder{Session: "fresh", Route: "r"}, Want{Provider: "p"})
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("fresh scope occupancy = %d, want 1", got)
	}
	t3.Finish(Finish{})
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("fresh scope occupancy after finish = %d, want 0", got)
	}
}

func TestDropHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	key := ScopeKey{Provider: "p"}
	e := newTestEngine(clock)
	e.Publish(Config{key: {Concurrency: 1}})
	h := Holder{Session: "drop", Route: "r"}

	t1 := mustAcquire(t, e, h, Want{Provider: "p"})
	finishWithHold(t, t1, time.Time{}, engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, key); got != 1 {
		t.Fatalf("occupancy before drop = %d, want 1", got)
	}
	e.DropHold(h)
	if got := occupancyForTest(e, key); got != 0 {
		t.Fatalf("occupancy after drop = %d, want 0", got)
	}
	e.DropHold(h)
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("repeated drop left %d holds", got)
	}

	t2 := mustAcquire(t, e, Holder{Session: "after", Route: "r"}, Want{Provider: "p"})
	t2.Finish(Finish{})
}

func TestNilTicketNoop(t *testing.T) {
	var ticket *Ticket
	ticket.Dispatched()
	ticket.Finish(Finish{Tokens: ptr(int64(10)), Hold: &Hold{ExpiresAt: engineT0}})

	var e *Engine
	e.Publish(Config{})
	e.DropHold(Holder{Session: "nil", Route: "r"})
	if got, err := e.TryAcquire(Holder{Session: "nil", Route: "r"}, Want{Provider: "p"}); got != nil || err != nil {
		t.Fatalf("nil engine TryAcquire = (%v, %v), want (nil, nil)", got, err)
	}

	var full *Full
	if full.Error() != "provider_capacity_full" {
		t.Fatalf("nil Full error = %q", full.Error())
	}
}

func ptr[T any](v T) *T { return &v }

func TestPublishSurvivingLayerWithoutLimitKeepsHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m"}
	e := newTestEngine(clock)
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})
	h := Holder{Session: "layered", Route: "r"}

	ticket := mustAcquire(t, e, h, Want{Provider: "p", Model: "m"})
	finishWithHold(t, ticket, time.Time{}, engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, provider); got != 1 {
		t.Fatalf("provider occupancy before publish = %d, want 1", got)
	}
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy before publish = %d, want 1", got)
	}

	// The model scope still exists but now has a rate rule and no concurrency
	// limit. Plan Task 5 cancels a hold only when a covered range was removed
	// or when no covered range limits concurrency any more; the provider still
	// limits, so the hold and its slots are preserved.
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
	})
	if _, ok := holdForTest(e, h); !ok {
		t.Fatal("hold was cancelled while its provider scope still has a limit")
	}
	if got := occupancyForTest(e, provider); got != 1 {
		t.Fatalf("provider occupancy after publish = %d, want 1", got)
	}

	// Re-adding the model limit keeps the same preserved hold.
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy after re-adding its limit = %d, want 1", got)
	}
	if got := occupancyForTest(e, provider); got != 1 {
		t.Fatalf("provider occupancy after re-adding the model limit = %d, want 1", got)
	}

	// Removing the whole model scope cancels every hold covering it, even when
	// the provider layer would still be limited.
	e.Publish(Config{provider: {Concurrency: 2}})
	if _, ok := holdForTest(e, h); ok {
		t.Fatal("hold survived its model scope being removed")
	}
	if got := occupancyForTest(e, provider); got != 0 {
		t.Fatalf("provider occupancy after model removal = %d, want 0", got)
	}
	if got := occupancyForTest(e, model); got != 0 {
		t.Fatalf("removed model occupancy = %d, want 0", got)
	}
}

func TestPublishRemovedModelCancelsWholeHold(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "p"}
	model := ScopeKey{Provider: "p", Model: "m"}
	e := newTestEngine(clock)
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})
	h := Holder{Session: "layered-removed", Route: "r"}

	ticket := mustAcquire(t, e, h, Want{Provider: "p", Model: "m"})
	finishWithHold(t, ticket, time.Time{}, engineT0.Add(300*time.Second))
	if got := occupancyForTest(e, model); got != 1 {
		t.Fatalf("model occupancy before removal = %d, want 1", got)
	}

	// Publish of a removed scope cancels every hold covering it, even when the
	// provider layer would still be limited.
	e.Publish(Config{provider: {Concurrency: 2}})
	if _, ok := holdForTest(e, h); ok {
		t.Fatal("hold survived its model scope being removed")
	}
	if got := occupancyForTest(e, provider); got != 0 {
		t.Fatalf("provider occupancy after model removal = %d, want 0", got)
	}
	if got := occupancyForTest(e, model); got != 0 {
		t.Fatalf("removed model occupancy = %d, want 0", got)
	}

	// The removed model layer must not come back into a new hold when re-added.
	e.Publish(Config{
		provider: {Concurrency: 2},
		model:    {Concurrency: 1},
	})
	if got := occupancyForTest(e, model); got != 0 {
		t.Fatalf("re-added model occupancy = %d, want 0", got)
	}
	if got := occupancyForTest(e, provider); got != 0 {
		t.Fatalf("provider occupancy after re-add = %d, want 0", got)
	}
}

func TestConcurrentAcquireFinishNoLeak(t *testing.T) {
	clock := newFakeClock(engineT0)
	provider := ScopeKey{Provider: "p"}
	m1 := ScopeKey{Provider: "p", Model: "m1"}
	m2 := ScopeKey{Provider: "p", Model: "m2"}
	e := newTestEngine(clock)
	e.Publish(Config{
		provider: {Concurrency: 6},
		m1:       {Concurrency: 4},
		m2:       {Concurrency: 3},
	})

	const workers, loops = 50, 200
	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(worker + 1)))
			holder := Holder{Session: fmt.Sprintf("session-%d", worker%5), Route: "route"}
			<-start
			for loop := 0; loop < loops; loop++ {
				want := Want{Provider: "p"}
				switch rng.Intn(3) {
				case 0:
					want.Model = "m1"
				case 1:
					want.Model = "m2"
				}
				ticket, err := e.TryAcquire(holder, want)
				if err != nil {
					var full *Full
					if !errors.As(err, &full) {
						fail(err)
					}
					continue
				}
				if ticket == nil {
					fail(errNilTicketForLimitedWant)
					continue
				}
				switch rng.Intn(4) {
				case 0:
					ticket.Finish(Finish{})
				case 1:
					ticket.Dispatched()
					ticket.Finish(Finish{})
				default:
					ticket.Dispatched()
					expires := clock.Now().Add(time.Duration(10+rng.Intn(50)) * time.Second)
					hold := &Hold{ExpiresAt: expires}
					if rng.Intn(2) == 0 {
						hold.StrongUntil = clock.Now().Add(time.Duration(1+rng.Intn(10)) * time.Second)
					}
					ticket.Finish(Finish{Hold: hold})
				}
				if rng.Intn(10) == 0 {
					e.DropHold(holder)
				}
			}
		}(worker)
	}
	close(start)
	wg.Wait()

	mu.Lock()
	err := firstErr
	mu.Unlock()
	if err != nil {
		t.Fatalf("concurrent operation failed: %v", err)
	}
	if got := clock.timerCount(); got != 0 {
		t.Fatalf("concurrency-only engine scheduled %d timers, want none", got)
	}

	clock.Advance(time.Hour)
	cleanup := mustAcquire(t, e, Holder{Session: "cleanup", Route: "route"}, Want{Provider: "p", Model: "m1"})
	cleanup.Finish(Finish{})
	for _, key := range []ScopeKey{provider, m1, m2} {
		if got := occupancyForTest(e, key); got != 0 {
			t.Fatalf("scope %+v occupancy after clock jump = %d, want 0", key, got)
		}
		if got := inflightForTest(t, e, key); got != 0 {
			t.Fatalf("scope %+v inflight after finish = %d, want 0", key, got)
		}
	}
	if got := holdsForTest(e); got != 0 {
		t.Fatalf("holds after clock jump = %d, want 0", got)
	}
}

var errNilTicketForLimitedWant = errors.New("limited want returned a nil ticket")
