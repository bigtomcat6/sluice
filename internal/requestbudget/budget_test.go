package requestbudget

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
)

func TestLimitForHonoursSmallMachinesAndFallback(t *testing.T) {
	cases := []struct {
		memory int64
		known  bool
		want   int64
	}{
		{memory: 0, known: false, want: FallbackBudget},
		{memory: 0, known: true, want: FallbackBudget},
		{memory: 1 << 20, known: true, want: 1 << 15},
		{memory: 2 << 30, known: true, want: 64 << 20},
		{memory: 16 << 30, known: true, want: DefaultHardCap},
		{memory: 64 << 30, known: true, want: DefaultHardCap},
	}
	for _, c := range cases {
		if got := LimitFor(c.memory, c.known); got != c.want {
			t.Fatalf("LimitFor(%d, %v) = %d, want %d", c.memory, c.known, got, c.want)
		}
	}
}

func TestReserveIsNonBlockingAndExact(t *testing.T) {
	// A 1 MiB budget admits small reservations and refuses a third unit.
	budget := NewBudget(1 << 20)
	one := (&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()
	if err := one.ReserveRepresentation(512 << 10); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if one.Representation() != 512<<10 {
		t.Fatalf("representation = %d", one.Representation())
	}
	// Idempotent and monotonic: equal and smaller values add nothing, a
	// larger one adds only the difference.
	if err := one.ReserveRepresentation(512 << 10); err != nil {
		t.Fatal(err)
	}
	if err := one.ReserveRepresentation(256 << 10); err != nil {
		t.Fatal(err)
	}
	if err := one.ReserveRepresentation(768 << 10); err != nil {
		t.Fatal(err)
	}
	other := (&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()
	if err := other.ReserveRepresentation(256 << 10); err != nil {
		t.Fatalf("second holder should fit exactly: %v", err)
	}
	third := (&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()
	if err := third.ReserveRepresentation(1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("third holder err = %v, want ErrNoSpace", err)
	}
	one.Release()
	if budget.Held() != 256<<10 {
		t.Fatalf("held = %d, want 256 KiB", budget.Held())
	}
	one.Release() // idempotent
	if budget.Held() != 256<<10 {
		t.Fatalf("double release changed the budget: %d", budget.Held())
	}
	other.Release()
	if budget.Held() != 0 {
		t.Fatalf("held after release = %d", budget.Held())
	}
}

func TestRepresentationAboveHardCapRefusedBeforeAllocation(t *testing.T) {
	budget := NewBudget(DefaultHardCap)
	hold := (&Limits{HardCap: DefaultHardCap, Budget: budget}).NewHold()
	if err := hold.ReserveRepresentation(DefaultHardCap + 1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("over hard cap err = %v, want ErrNoSpace", err)
	}
	if budget.Held() != 0 || hold.Representation() != 0 {
		t.Fatal("refused reservation changed state")
	}
}

func TestOverRefundBreaksTheBudget(t *testing.T) {
	budget := NewBudget(1 << 20)
	hold := (&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()
	if err := hold.ReserveRepresentation(1 << 19); err != nil {
		t.Fatal(err)
	}
	budget.release(1 << 20)
	if !budget.Broken() || budget.Held() != 0 {
		t.Fatalf("over-refund left broken=%v held=%d", budget.Broken(), budget.Held())
	}
	if err := ((&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()).ReserveRepresentation(1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("broken budget admitted bytes: %v", err)
	}
}

func TestReleaseAfterExplicitRefusalIsStillExactlyOnce(t *testing.T) {
	budget := NewBudget(4)
	hold := (&Limits{HardCap: 4, Budget: budget}).NewHold()
	for _, n := range []int64{1, 2, 3} {
		if err := hold.ReserveRepresentation(n); err != nil {
			t.Fatalf("reserve %d: %v", n, err)
		}
	}
	if err := hold.ReserveRepresentation(5); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("growth past room err = %v", err)
	}
	hold.Release()
	if budget.Held() != 0 {
		t.Fatalf("held = %d", budget.Held())
	}
	if err := hold.ReserveRepresentation(1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("released hold accepted a reservation: %v", err)
	}
}

func TestContextCarriesTheHold(t *testing.T) {
	budget := NewBudget(8)
	hold := (&Limits{HardCap: 8, Budget: budget}).NewHold()
	ctx := WithHold(context.Background(), hold)
	if got := FromContext(ctx); got != hold {
		t.Fatal("hold identity changed")
	}
	if got := FromContext(context.Background()); got != nil {
		t.Fatal("unexpected hold on a plain context")
	}
	if got := FromContext(nil); got != nil {
		t.Fatal("nil context returned a hold")
	}
}

func TestConcurrentHoldsNeverExceedTheLimit(t *testing.T) {
	// A 1 MiB hold against an 8 MiB budget admits at most eight concurrent
	// requests. Every holder keeps its reservation until all have tried, so the
	// shared total is what the budget must bound.
	const limit = 8 << 20
	budget := NewBudget(limit)
	const holders = 32
	var wg sync.WaitGroup
	var admitted int64
	var mu sync.Mutex
	holds := make([]*Hold, holders)
	attempted := make(chan struct{}, holders)
	release := make(chan struct{})
	for i := 0; i < holders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hold := (&Limits{HardCap: 1 << 20, Budget: budget}).NewHold()
			if err := hold.ReserveRepresentation(1 << 20); err == nil {
				mu.Lock()
				admitted++
				mu.Unlock()
				holds[i] = hold
			}
			attempted <- struct{}{}
			<-release
		}(i)
	}
	for i := 0; i < holders; i++ {
		<-attempted
	}
	mu.Lock()
	got := admitted
	mu.Unlock()
	if got < 1 || got > limit/(1<<20) {
		t.Fatalf("admitted %d holders, want 1..%d", got, limit/(1<<20))
	}
	if held := budget.Held(); held != got*(1<<20) || held > limit {
		t.Fatalf("held = %d after %d admissions (limit %d)", held, got, limit)
	}
	close(release)
	wg.Wait()
	for _, h := range holds {
		if h != nil {
			h.Release()
		}
	}
	if budget.Held() != 0 {
		t.Fatalf("held after all releases = %d", budget.Held())
	}
}

func TestJSONRewriteBoundIsCoveringAndSaturating(t *testing.T) {
	for _, n := range []int64{0, 1, 1024, 1 << 20, 50 << 20} {
		bound := JSONRewriteBound(n)
		if bound < 6*n || bound < n {
			t.Fatalf("bound(%d) = %d is not covering", n, bound)
		}
	}
	if JSONRewriteBound(1<<62) != math.MaxInt64 {
		t.Fatal("saturating bound did not saturate")
	}
}

func TestProductionLimitsUseTheFixedHardCap(t *testing.T) {
	limits := ProductionLimits()
	if limits.HardCap != DefaultHardCap || limits.Budget == nil {
		t.Fatalf("production limits = %+v", limits)
	}
	if limits.Budget != Default() {
		t.Fatal("production limits do not share the process budget")
	}
	if err := limits.ReserveMeasured(DefaultHardCap + 1); !errors.Is(err, ErrOverHardCap) {
		t.Fatalf("over hard cap = %v", err)
	}
}
