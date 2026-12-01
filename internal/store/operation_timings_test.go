package store

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestOperationTimingsAggregateWindowAndReset(t *testing.T) {
	s := &Store{}
	for _, elapsed := range []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond} {
		s.ObserveOperation(OperationStartAttempt, elapsed)
	}
	s.ObserveOperation(OperationComplete, 5*time.Millisecond)
	s.ObserveOperation(OperationFinalizeFailover, 1500*time.Millisecond)

	got := s.TakeOperationTimings()
	wantNames := []OperationName{OperationStartAttempt, OperationComplete, OperationFinalizeFailover}
	if len(got) != len(wantNames) {
		t.Fatalf("timings = %+v", got)
	}
	for i, name := range wantNames {
		if got[i].Name != name {
			t.Fatalf("timings[%d] = %s, want %s", i, got[i].Name, name)
		}
	}
	start := got[0]
	if start.Count != 4 || start.Max != 40*time.Millisecond {
		t.Fatalf("start_attempt summary = %+v", start)
	}
	if start.P50 < 20*time.Millisecond || start.P50 > 21*time.Millisecond {
		t.Fatalf("start_attempt p50 = %v, want the 20ms bin's upper bound", start.P50)
	}
	if start.P99 != start.Max {
		t.Fatalf("start_attempt p99 = %v, want the nearby max %v", start.P99, start.Max)
	}
	for _, timing := range got[1:] {
		if timing.Count != 1 || timing.P50 != timing.Max || timing.P99 != timing.Max {
			t.Fatalf("single-sample summary = %+v", timing)
		}
	}

	if again := s.TakeOperationTimings(); len(again) != 0 {
		t.Fatalf("second take kept the previous window: %+v", again)
	}
	s.ObserveOperation(OperationFinishAttempt, 2*time.Millisecond)
	got = s.TakeOperationTimings()
	if len(got) != 1 || got[0].Name != OperationFinishAttempt || got[0].Count != 1 ||
		got[0].P50 != 2*time.Millisecond || got[0].P99 != 2*time.Millisecond || got[0].Max != 2*time.Millisecond {
		t.Fatalf("new window = %+v", got)
	}
}

func TestOperationTimingsBurstP99StaysSlow(t *testing.T) {
	s := &Store{}
	for range 100 {
		s.ObserveOperation(OperationComplete, 1500*time.Millisecond)
	}
	for range 4096 {
		s.ObserveOperation(OperationComplete, time.Millisecond)
	}

	got := s.TakeOperationTimings()
	if len(got) != 1 {
		t.Fatalf("timings = %+v", got)
	}
	if got[0].Count != 4196 || got[0].Max != 1500*time.Millisecond {
		t.Fatalf("summary lost the window count or max: %+v", got[0])
	}
	if got[0].P99 != 1500*time.Millisecond {
		t.Fatalf("p99 = %v, want the minute's slow bound; a later fast burst must not hide it", got[0].P99)
	}
}

func TestOperationTimingsHistogramBounds(t *testing.T) {
	s := &Store{}
	s.ObserveOperation(OperationComplete, 500*time.Microsecond)
	s.ObserveOperation(OperationComplete, 1500*time.Microsecond)

	got := s.TakeOperationTimings()
	if len(got) != 1 {
		t.Fatalf("timings = %+v", got)
	}
	// The 500us sample is reported by its 1us bin's upper bound, not exactly.
	if got[0].P50 != 501*time.Microsecond {
		t.Fatalf("p50 = %v, want the 500us bin's upper bound 501us", got[0].P50)
	}
	// The max sample's bin upper bound would exceed Max; it is clamped.
	if got[0].P99 != 1500*time.Microsecond || got[0].Max != 1500*time.Microsecond {
		t.Fatalf("p99/max = %v/%v, want 1500us/1500us", got[0].P99, got[0].Max)
	}
	if got[0].P50 > got[0].P99 || got[0].P99 > got[0].Max {
		t.Fatalf("estimates are not ordered and clamped: %+v", got[0])
	}
}

func TestOperationTimingsIgnoreUnknownAndNegative(t *testing.T) {
	s := &Store{}
	s.ObserveOperation(OperationName("not_a_store_operation"), time.Second)
	s.ObserveOperation(OperationStartAttempt, -time.Millisecond)
	if got := s.TakeOperationTimings(); len(got) != 0 {
		t.Fatalf("unknown or negative observations entered the window: %+v", got)
	}
}

func TestOperationTimingsConcurrentObservations(t *testing.T) {
	s := &Store{}
	const workers, perWorker = 8, 250
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				s.ObserveOperation(OperationRoutingSnapshotRead, 3*time.Millisecond)
			}
		}()
	}
	wg.Wait()
	got := s.TakeOperationTimings()
	want := []OperationTiming{{Name: OperationRoutingSnapshotRead, Count: workers * perWorker, P50: 3 * time.Millisecond, P99: 3 * time.Millisecond, Max: 3 * time.Millisecond}}
	if !slices.Equal(got, want) {
		t.Fatalf("timings = %+v, want %+v", got, want)
	}
}

func TestStoreOperationsRecordOneTimingPerCall(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()

	q := UsageCalendarQuery{
		Timezone: "UTC", Source: "utc",
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
	}
	key, err := UsageDayCacheKey(q)
	if err != nil {
		t.Fatal(err)
	}
	day := time.UnixMilli(in.StartedAtMS).UTC().Format(time.DateOnly)
	payload, err := s.BuildUsageDay(ctx, key, "UTC", day, in.StartedAtMS)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteUsageDayCache(ctx, key, payload); err != nil {
		t.Fatal(err)
	}

	if err := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); err != nil {
		t.Fatal(err)
	}
	out := attemptOutcome(in, 1, "completed")
	out.FinishedAtMS = in.StartedAtMS + 2000
	out.Usage = usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete")
	if err := s.FinishAttempt(ctx, out); err != nil {
		t.Fatal(err)
	}
	finished := in.StartedAtMS + 3000
	if err := s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes", Usage: out.Usage}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRoutingSnapshot(ctx, in.StartedAtMS); err != nil {
		t.Fatal(err)
	}

	counts := map[OperationName]int64{}
	for _, timing := range s.TakeOperationTimings() {
		if timing.Count < 1 || timing.P50 < 0 || timing.P99 < timing.P50 || timing.Max < timing.P99 {
			t.Fatalf("invalid timing summary: %+v", timing)
		}
		counts[timing.Name]++
	}
	for _, name := range []OperationName{
		OperationStartAttempt, OperationFinishAttempt, OperationComplete,
		OperationUsageDayCacheBuild, OperationUsageDayCacheWrite, OperationRoutingSnapshotRead,
	} {
		if counts[name] != 1 {
			t.Fatalf("%s recorded %d times, want once: %+v", name, counts[name], counts)
		}
	}
	if counts[OperationFinalizeFailover] != 0 {
		t.Fatalf("store timed the outer finalize call: %+v", counts)
	}
}

func TestStoreFinalizeFailoverTimingIsOuterOnly(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if err := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); err != nil {
		t.Fatal(err)
	}
	out := attemptOutcome(in, 1, "completed")
	out.FinishedAtMS = in.StartedAtMS + 2000
	provider, upstream := "a", "upstream"
	finished := in.StartedAtMS + 3000
	f := FailoverFinalization{
		Completion:        Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"},
		FinalAttempt:      &out,
		EffectiveProvider: &provider,
		EffectiveUpstream: &upstream,
		MoveBinding:       true,
		State:             "used",
	}
	if _, err := s.FinalizeFailover(ctx, f); err != nil {
		t.Fatal(err)
	}
	for _, timing := range s.TakeOperationTimings() {
		if timing.Name == OperationFinalizeFailover {
			t.Fatalf("store self-timed the outer finalize call: %+v", timing)
		}
	}

	s.ObserveOperation(OperationFinalizeFailover, 1500*time.Millisecond)
	want := []OperationTiming{{Name: OperationFinalizeFailover, Count: 1, P50: 1500 * time.Millisecond, P99: 1500 * time.Millisecond, Max: 1500 * time.Millisecond}}
	if got := s.TakeOperationTimings(); !slices.Equal(got, want) {
		t.Fatalf("outer timing = %+v, want %+v", got, want)
	}
}
