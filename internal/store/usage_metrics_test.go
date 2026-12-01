package store

import (
	"errors"
	"math"
	"testing"
)

func metricInt(t *testing.T, m UsageMetric, want int64) {
	t.Helper()
	if m.Value == nil {
		t.Fatalf("metric value is nil, want %d", want)
	}
	if *m.Value != float64(want) {
		t.Fatalf("metric value = %v, want %d", *m.Value, want)
	}
	if *m.Value < 0 || *m.Value > float64(maxUsageSafeInteger) || math.Trunc(*m.Value) != *m.Value {
		t.Fatalf("metric value %v is not a safe integer", *m.Value)
	}
}

func sampleCount(t *testing.T, p *float64, want int64) {
	t.Helper()
	if p == nil {
		t.Fatalf("sample count is nil, want %d", want)
	}
	if *p != float64(want) {
		t.Fatalf("sample count = %v, want %d", *p, want)
	}
}

func ptrF(v float64) *float64 { return &v }

func requireUsageAvailability(t *testing.T, m UsageMetric, want UsageAvailability) {
	t.Helper()
	if m.Availability != want {
		t.Fatalf("availability = %q, want %q", m.Availability, want)
	}
}

func requireUsageSamples(t *testing.T, m UsageMetric, known, candidate, unknown int64) {
	t.Helper()
	sampleCount(t, m.KnownSamples, known)
	sampleCount(t, m.CandidateSamples, candidate)
	sampleCount(t, m.UnknownSamples, unknown)
}

func usageUnitForTest(dispatch *bool, status string, usage CompletionUsage) usageUnit {
	return usageUnit{
		View:         UsageUnitView{DispatchStarted: dispatch},
		Status:       status,
		FinishedAtMS: ptrI(2000),
		DurationMS:   ptrI(1000),
		TTFTMS:       ptrI(100),
		Usage:        usage,
	}
}

func usageParentForTest(status string, started, finished int64) TurnRequestRecord {
	return TurnRequestRecord{StartedAtMS: started, FinishedAtMS: ptrI(finished), Status: status}
}

func completeUsage(prompt, cached, output *int64, state string) CompletionUsage {
	return CompletionUsage{PromptTokens: prompt, CachedTokens: cached, OutputTokens: output, State: ptrStoreString(state)}
}

func TestUsageMetricsPartialAndSafe(t *testing.T) {
	t.Run("known tokens only prompt is a partial known sum", func(t *testing.T) {
		var acc usageAccumulator
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(10), nil, nil, "partial"))
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		metricInt(t, m.KnownTokens, 10)
		requireUsageAvailability(t, m.KnownTokens, "partial")
		requireUsageSamples(t, m.KnownTokens, 0, 1, 1)
		metricInt(t, m.Input, 10)
		requireUsageAvailability(t, m.Input, "available")
		requireUsageSamples(t, m.Input, 1, 1, 0)
		if m.Output.Value != nil || m.Output.Availability != "unknown" {
			t.Fatalf("all-unknown output = %+v", m.Output)
		}
		requireUsageSamples(t, m.Output, 0, 1, 1)
		if m.Cached.Value != nil || m.Cached.Availability != "unknown" {
			t.Fatalf("all-unknown cache = %+v", m.Cached)
		}
		metricInt(t, m.LogicalRequests, 1)
		metricInt(t, m.Completed, 1)
	})

	t.Run("zero prompt and cache pair keeps a zero denominator", func(t *testing.T) {
		var acc usageAccumulator
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(0), ptrI(0), ptrI(5), "complete"))
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		if m.CacheRate.Value != nil || m.CacheRate.Availability != "empty" {
			t.Fatalf("zero-denominator cache rate = %+v", m.CacheRate)
		}
		requireUsageSamples(t, m.CacheRate, 1, 1, 0)
		metricInt(t, m.Input, 0)
		metricInt(t, m.Cached, 0)
		metricInt(t, m.KnownTokens, 5)
		requireUsageAvailability(t, m.KnownTokens, "available")
		metricInt(t, m.InputOutputCoverage, 1)
	})

	t.Run("empty candidate sets distinguish zero from unknown", func(t *testing.T) {
		var acc usageAccumulator
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), nil, nil); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		metricInt(t, m.LogicalRequests, 1)
		metricInt(t, m.Completed, 1)
		metricInt(t, m.Input, 0)
		requireUsageAvailability(t, m.Input, "empty")
		requireUsageSamples(t, m.Input, 0, 0, 0)
		metricInt(t, m.KnownTokens, 0)
		requireUsageAvailability(t, m.KnownTokens, "empty")
		if m.InputOutputCoverage.Value != nil || m.InputOutputCoverage.Availability != "empty" {
			t.Fatalf("empty IO coverage = %+v", m.InputOutputCoverage)
		}
		if m.DispatchCoverage.Value != nil || m.DispatchCoverage.Availability != "empty" {
			t.Fatalf("empty dispatch coverage = %+v", m.DispatchCoverage)
		}
		metricInt(t, m.DispatchConfirmed, 0)
		requireUsageAvailability(t, m.DispatchConfirmed, "empty")
		if m.AttemptTTFT.Value != nil || m.AttemptTTFT.Availability != "empty" {
			t.Fatalf("empty attempt TTFT = %+v", m.AttemptTTFT)
		}
	})

	t.Run("retry uses all units while dispatch uses matching units", func(t *testing.T) {
		var acc usageAccumulator
		dispatched := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(5), nil, ptrI(5), "partial"))
		unknown := usageUnitForTest(nil, "completed", CompletionUsage{})
		all := []usageUnit{dispatched, unknown}
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{dispatched}, all); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		if m.RetrySucceeded.Value != nil || m.RetrySucceeded.Availability != "unknown" {
			t.Fatalf("undecidable retry = %+v", m.RetrySucceeded)
		}
		requireUsageSamples(t, m.RetrySucceeded, 0, 1, 1)
		metricInt(t, m.RetryUnknown, 1)
		requireUsageAvailability(t, m.RetryUnknown, "available")
		requireUsageSamples(t, m.RetryUnknown, 1, 1, 0)
		metricInt(t, m.DispatchConfirmed, 1)
		metricInt(t, m.DispatchUnknown, 0)
		requireUsageSamples(t, m.DispatchConfirmed, 1, 1, 0)
		metricInt(t, m.DispatchCoverage, 1)
	})

	t.Run("coverage and field samples separate known and unknown", func(t *testing.T) {
		var acc usageAccumulator
		first := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(10), ptrI(5), ptrI(20), "complete"))
		second := usageUnitForTest(nil, "completed", completeUsage(ptrI(30), nil, nil, "partial"))
		all := []usageUnit{first, second}
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), all, all); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		metricFrac := func(got UsageMetric, want float64) {
			t.Helper()
			if got.Value == nil || *got.Value != want {
				t.Fatalf("ratio = %+v, want %v", got.Value, want)
			}
		}
		metricFrac(m.DispatchCoverage, 0.5)
		requireUsageAvailability(t, m.DispatchCoverage, "partial")
		requireUsageSamples(t, m.DispatchCoverage, 1, 2, 1)
		metricInt(t, m.DispatchConfirmed, 1)
		requireUsageSamples(t, m.DispatchConfirmed, 2, 2, 0)
		metricInt(t, m.DispatchFalse, 0)
		metricInt(t, m.DispatchUnknown, 1)
		requireUsageSamples(t, m.DispatchUnknown, 2, 2, 0)
		metricInt(t, m.Input, 40)
		requireUsageAvailability(t, m.Input, "available")
		metricInt(t, m.Output, 20)
		requireUsageAvailability(t, m.Output, "partial")
		requireUsageSamples(t, m.Output, 1, 2, 1)
		metricInt(t, m.KnownTokens, 60)
		requireUsageAvailability(t, m.KnownTokens, "partial")
		requireUsageSamples(t, m.KnownTokens, 1, 2, 1)
		metricFrac(m.InputOutputCoverage, 0.5)
		requireUsageSamples(t, m.InputOutputCoverage, 1, 2, 1)
		metricFrac(m.CacheRate, 0.5)
		requireUsageSamples(t, m.CacheRate, 1, 2, 1)
	})

	t.Run("unsafe fields and sums are not rounded", func(t *testing.T) {
		var unsafe usageAccumulator
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(maxUsageSafeInteger+1), nil, ptrI(10), "complete"))
		if err := unsafe.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		m := unsafe.metrics()
		if m.Input.Value != nil || m.Input.Availability != "unknown" {
			t.Fatalf("unsafe input field = %+v", m.Input)
		}
		requireUsageSamples(t, m.Input, 0, 1, 1)
		metricInt(t, m.Output, 10)
		metricInt(t, m.KnownTokens, 10)
		requireUsageAvailability(t, m.KnownTokens, "partial")

		var overflow usageAccumulator
		first := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(maxUsageSafeInteger), ptrI(0), ptrI(maxUsageSafeInteger), "complete"))
		second := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(maxUsageSafeInteger), ptrI(0), ptrI(maxUsageSafeInteger), "complete"))
		all := []usageUnit{first, second}
		if err := overflow.addParent(usageParentForTest("completed", 1000, 2000), all, all); err != nil {
			t.Fatal(err)
		}
		m = overflow.metrics()
		for name, got := range map[string]UsageMetric{"input": m.Input, "output": m.Output, "known_tokens": m.KnownTokens, "cache_rate": m.CacheRate} {
			if got.Value != nil || got.Availability != "numeric_unavailable" {
				t.Fatalf("%s overflow = %+v", name, got)
			}
		}
		requireUsageSamples(t, m.Input, 2, 2, 0)
		requireUsageSamples(t, m.Output, 2, 2, 0)
		requireUsageSamples(t, m.KnownTokens, 2, 2, 0)
		requireUsageSamples(t, m.CacheRate, 2, 2, 0)
	})

	t.Run("unsafe count values become numeric unavailable without wrapping", func(t *testing.T) {
		unsafeValue := usageIntMetric(maxUsageSafeInteger+1, 2, 3, 1, usageAvailable)
		if unsafeValue.Value != nil || unsafeValue.Availability != "numeric_unavailable" {
			t.Fatalf("unsafe count = %+v", unsafeValue)
		}
		requireUsageSamples(t, unsafeValue, 2, 3, 1)

		var jsEdge usageAccumulator
		jsEdge.logical = maxUsageSafeInteger
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(7), nil, ptrI(3), "partial"))
		if err := jsEdge.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		if jsEdge.logical != maxUsageSafeInteger+1 {
			t.Fatalf("safe-edge counter = %d, want %d", jsEdge.logical, maxUsageSafeInteger+1)
		}
		m := jsEdge.metrics()
		if m.LogicalRequests.Value != nil || m.LogicalRequests.Availability != "numeric_unavailable" {
			t.Fatalf("JS-safe edge logical requests = %+v", m.LogicalRequests)
		}
		if m.LogicalRequests.KnownSamples != nil || m.LogicalRequests.CandidateSamples != nil || m.LogicalRequests.UnknownSamples == nil || *m.LogicalRequests.UnknownSamples != 0 {
			t.Fatalf("JS-safe edge samples = %+v", m.LogicalRequests)
		}
		metricInt(t, m.Completed, 1)
		requireUsageAvailability(t, m.Completed, "available")
		metricInt(t, m.Input, 7)
		requireUsageAvailability(t, m.Input, "available")

		var nativeEdge usageAccumulator
		nativeEdge.logical = math.MaxInt64
		nativeEdge.input.known = math.MaxInt64
		nativeEdge.input.candidate = math.MaxInt64
		nativeEdge.input.sum = math.MaxInt64
		nativeUnit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(1), nil, nil, "partial"))
		if err := nativeEdge.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{nativeUnit}, nil); err != nil {
			t.Fatal(err)
		}
		if nativeEdge.logical < 0 || nativeEdge.input.known < 0 || nativeEdge.input.candidate < 0 {
			t.Fatalf("native counter wrapped: logical=%d known=%d candidate=%d", nativeEdge.logical, nativeEdge.input.known, nativeEdge.input.candidate)
		}
		m = nativeEdge.metrics()
		if m.LogicalRequests.Value != nil || m.LogicalRequests.Availability != "numeric_unavailable" {
			t.Fatalf("native-edge logical requests = %+v", m.LogicalRequests)
		}
		if m.LogicalRequests.KnownSamples != nil || m.LogicalRequests.CandidateSamples != nil {
			t.Fatalf("native-edge logical samples = %+v", m.LogicalRequests)
		}
		if m.Input.Value != nil || m.Input.Availability != "numeric_unavailable" {
			t.Fatalf("native-edge input = %+v", m.Input)
		}
		metricInt(t, m.Completed, 1)
		requireUsageAvailability(t, m.Completed, "available")
	})

	t.Run("saturated token counters do not fabricate unknown samples", func(t *testing.T) {
		var acc usageAccumulator
		acc.input.candidate = math.MaxInt64
		acc.input.known = math.MaxInt64 - 1
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(0), nil, nil, "partial"))
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		got := acc.metrics().Input
		metricInt(t, got, 0)
		requireUsageAvailability(t, got, "partial")
		if got.KnownSamples != nil || got.CandidateSamples != nil || got.UnknownSamples != nil {
			t.Fatalf("saturated input samples = %+v", got)
		}
	})

	t.Run("saturated token counters preserve tracked unknown samples", func(t *testing.T) {
		var acc usageAccumulator
		acc.input = usageTokenTotal{
			known:     math.MaxInt64 - 1,
			candidate: math.MaxInt64,
			unknown:   1,
		}
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(0), nil, nil, "partial"))
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		got := acc.metrics().Input
		metricInt(t, got, 0)
		requireUsageAvailability(t, got, "partial")
		if got.KnownSamples != nil || got.CandidateSamples != nil {
			t.Fatalf("saturated input sample counts = %+v", got)
		}
		sampleCount(t, got.UnknownSamples, 1)
	})

	t.Run("saturated coverage counters keep independent unknown samples", func(t *testing.T) {
		var acc usageAccumulator
		acc.dispatchCandidates = math.MaxInt64
		acc.dispatchConfirmed = math.MaxInt64 - 1
		acc.dispatchUnknown = 1
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(nil, nil, nil, "partial"))
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		got := acc.metrics().DispatchCoverage
		requireUsageAvailability(t, got, "numeric_unavailable")
		if got.KnownSamples != nil || got.CandidateSamples != nil {
			t.Fatalf("saturated coverage samples = %+v", got)
		}
		sampleCount(t, got.UnknownSamples, 1)
	})

	t.Run("saturated aggregates do not infer completeness from equal counters", func(t *testing.T) {
		var acc usageAccumulator
		acc.input.candidate = math.MaxInt64
		acc.input.known = math.MaxInt64 - 1
		acc.output = usageTokenTotal{known: math.MaxInt64 - 1, candidate: math.MaxInt64}
		acc.cached = usageTokenTotal{known: math.MaxInt64 - 1, candidate: math.MaxInt64}
		acc.bothKnown = math.MaxInt64 - 1
		acc.cachePairs = math.MaxInt64 - 1
		acc.retryCandidate = math.MaxInt64
		acc.retryDecided = math.MaxInt64 - 1
		acc.retryUnknown = 1
		acc.performanceCandidate = math.MaxInt64
		acc.ttftKnown = math.MaxInt64 - 1
		acc.throughputKnown = math.MaxInt64 - 1
		acc.logicalElapsedCandidate = math.MaxInt64
		acc.logicalElapsedKnown = math.MaxInt64 - 1
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(0), ptrI(0), ptrI(5), "complete"))
		unit.FinishedAtMS, unit.DurationMS, unit.TTFTMS = ptrI(2000), ptrI(200), ptrI(0)
		if err := acc.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		for name, got := range map[string]UsageMetric{
			"input":        m.Input,
			"output":       m.Output,
			"cached":       m.Cached,
			"known tokens": m.KnownTokens,
			"io coverage":  m.InputOutputCoverage,
			"cache rate":   m.CacheRate,
			"throughput":   m.Throughput,
			"elapsed":      m.LogicalElapsed,
			"attempt ttft": m.AttemptTTFT,
		} {
			if got.KnownSamples != nil || got.CandidateSamples != nil {
				t.Fatalf("%s saturated sample counts = %+v", name, got)
			}
			if got.UnknownSamples != nil {
				t.Fatalf("%s fabricated unknown samples = %+v", name, got)
			}
		}
		requireUsageAvailability(t, m.Input, "partial")
		requireUsageAvailability(t, m.Output, "partial")
		requireUsageAvailability(t, m.Cached, "partial")
		requireUsageAvailability(t, m.KnownTokens, "partial")
		requireUsageAvailability(t, m.RetrySucceeded, "partial")
		requireUsageAvailability(t, m.Throughput, "partial")
		requireUsageAvailability(t, m.InputOutputCoverage, "numeric_unavailable")
		requireUsageAvailability(t, m.LogicalElapsed, "numeric_unavailable")
		requireUsageAvailability(t, m.AttemptTTFT, "numeric_unavailable")
		metricInt(t, m.Input, 0)
		metricInt(t, m.Output, 5)
		metricInt(t, m.Cached, 0)
		metricInt(t, m.KnownTokens, 5)
		if m.Throughput.Value == nil || *m.Throughput.Value != 25 {
			t.Fatalf("throughput value = %+v, want 25", m.Throughput.Value)
		}
		sampleCount(t, m.RetrySucceeded.UnknownSamples, 1)
	})

	t.Run("attempt performance uses eligible sums and T candidates", func(t *testing.T) {
		var acc usageAccumulator
		first := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(10), ptrI(5), ptrI(100), "complete"))
		first.FinishedAtMS, first.DurationMS, first.TTFTMS = ptrI(2000), ptrI(300), ptrI(50)
		second := usageUnitForTest(boolPtr(true), "failed", completeUsage(ptrI(20), ptrI(1), ptrI(5), "partial"))
		second.FinishedAtMS, second.DurationMS, second.TTFTMS = ptrI(2100), ptrI(100), ptrI(20)
		unknown := usageUnitForTest(nil, "completed", completeUsage(ptrI(30), nil, ptrI(7), "partial"))
		falseUnit := usageUnitForTest(boolPtr(false), "failed", completeUsage(ptrI(40), nil, ptrI(9), "partial"))
		all := []usageUnit{first, second, unknown, falseUnit}
		if err := acc.addParent(usageParentForTest("completed", 1000, 5000), all, all); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		metricInt(t, m.AttemptFailed, 1)
		metricInt(t, m.AttemptCancelled, 0)
		requireUsageAvailability(t, m.AttemptCancelled, "available")
		metricInt(t, m.AttemptInterrupted, 0)
		metricInt(t, m.AttemptTTFT, 35)
		requireUsageAvailability(t, m.AttemptTTFT, "available")
		requireUsageSamples(t, m.AttemptTTFT, 2, 2, 0)
		if m.Throughput.Value == nil || *m.Throughput.Value != 400 {
			t.Fatalf("throughput = %+v, want 400", m.Throughput.Value)
		}
		requireUsageAvailability(t, m.Throughput, "partial")
		requireUsageSamples(t, m.Throughput, 1, 2, 1)
		metricInt(t, m.LogicalElapsed, 4000)

		var noSample usageAccumulator
		unfinished := usageUnitForTest(boolPtr(true), "failed", CompletionUsage{})
		unfinished.FinishedAtMS, unfinished.DurationMS, unfinished.TTFTMS = nil, nil, nil
		if err := noSample.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{unfinished}, []usageUnit{unfinished}); err != nil {
			t.Fatal(err)
		}
		m = noSample.metrics()
		if m.AttemptTTFT.Value != nil || m.AttemptTTFT.Availability != "unknown" || m.Throughput.Value != nil || m.Throughput.Availability != "unknown" {
			t.Fatalf("candidate without qualified performance = %+v / %+v", m.AttemptTTFT, m.Throughput)
		}
		requireUsageSamples(t, m.AttemptTTFT, 0, 1, 1)

		var sums usageAccumulator
		early := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(1), nil, ptrI(maxUsageSafeInteger), "complete"))
		early.FinishedAtMS, early.DurationMS, early.TTFTMS = ptrI(2000), ptrI(300), ptrI(50)
		late := early
		if err := sums.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{early, late}, []usageUnit{early, late}); err != nil {
			t.Fatal(err)
		}
		m = sums.metrics()
		if m.Throughput.Value != nil || m.Throughput.Availability != "numeric_unavailable" {
			t.Fatalf("throughput output overflow = %+v", m.Throughput)
		}
		requireUsageSamples(t, m.Throughput, 2, 2, 0)

		var ttftSums usageAccumulator
		early = usageUnitForTest(boolPtr(true), "completed", CompletionUsage{})
		early.FinishedAtMS, early.DurationMS, early.TTFTMS = ptrI(2000), ptrI(maxUsageSafeInteger), ptrI(maxUsageSafeInteger)
		late = early
		if err := ttftSums.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{early, late}, []usageUnit{early, late}); err != nil {
			t.Fatal(err)
		}
		m = ttftSums.metrics()
		if m.AttemptTTFT.Value != nil || m.AttemptTTFT.Availability != "numeric_unavailable" {
			t.Fatalf("TTFT overflow = %+v", m.AttemptTTFT)
		}
		requireUsageSamples(t, m.AttemptTTFT, 2, 2, 0)
	})

	t.Run("retry predicates and real zero counts are available", func(t *testing.T) {
		var success usageAccumulator
		first := usageUnitForTest(boolPtr(true), "completed", CompletionUsage{})
		second := usageUnitForTest(boolPtr(true), "completed", CompletionUsage{})
		if err := success.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{first}, []usageUnit{first, second}); err != nil {
			t.Fatal(err)
		}
		m := success.metrics()
		metricInt(t, m.RetrySucceeded, 1)
		requireUsageAvailability(t, m.RetrySucceeded, "available")
		requireUsageSamples(t, m.RetrySucceeded, 1, 1, 0)
		metricInt(t, m.RetryUnknown, 0)
		requireUsageSamples(t, m.RetryUnknown, 1, 1, 0)

		var zero usageAccumulator
		falseUnit := usageUnitForTest(boolPtr(false), "failed", CompletionUsage{})
		if err := zero.addParent(usageParentForTest("completed", 1000, 2000), []usageUnit{falseUnit}, []usageUnit{falseUnit}); err != nil {
			t.Fatal(err)
		}
		m = zero.metrics()
		metricInt(t, m.DispatchConfirmed, 0)
		requireUsageAvailability(t, m.DispatchConfirmed, "available")
		requireUsageSamples(t, m.DispatchConfirmed, 1, 1, 0)
		metricInt(t, m.RetrySucceeded, 0)
		requireUsageAvailability(t, m.RetrySucceeded, "available")
		metricInt(t, m.AttemptFailed, 0)
		requireUsageAvailability(t, m.AttemptFailed, "empty")
	})
}

func TestUsageLogicalElapsedNotLegacyDuration(t *testing.T) {
	r := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(1800), DurationMS: ptrI(200), Status: "completed"}
	metricInt(t, LogicalElapsed(r), 800)
	requireUsageSamples(t, LogicalElapsed(r), 1, 1, 0)
	requireUsageAvailability(t, LogicalElapsed(r), "available")

	r.FinishedAtMS = nil
	r.RecoveredAtMS = ptrI(1900)
	if LogicalElapsed(r).Value != nil {
		t.Fatal("recovery is not finish")
	}
	requireUsageSamples(t, LogicalElapsed(r), 0, 1, 1)
	requireUsageAvailability(t, LogicalElapsed(r), "unknown")

	zero := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(1000), Status: "completed"}
	metricInt(t, LogicalElapsed(zero), 0)
	requireUsageAvailability(t, LogicalElapsed(zero), "available")

	negative := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(999), Status: "completed"}
	if LogicalElapsed(negative).Value != nil {
		t.Fatal("negative elapsed was clamped or exposed")
	}
	requireUsageAvailability(t, LogicalElapsed(negative), "unknown")

	inflight := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(1800), Status: "inflight"}
	if LogicalElapsed(inflight).Value != nil {
		t.Fatal("inflight request produced logical elapsed")
	}
	requireUsageSamples(t, LogicalElapsed(inflight), 0, 0, 0)
	requireUsageAvailability(t, LogicalElapsed(inflight), "empty")

	unsafe := TurnRequestRecord{StartedAtMS: 1000, FinishedAtMS: ptrI(maxUsageSafeInteger + 1), Status: "completed"}
	if LogicalElapsed(unsafe).Value != nil {
		t.Fatal("unsafe timestamp produced a logical elapsed value")
	}
	requireUsageAvailability(t, LogicalElapsed(unsafe), "unknown")

	var acc usageAccumulator
	for i := 0; i < 2; i++ {
		if err := acc.addParent(TurnRequestRecord{StartedAtMS: 0, FinishedAtMS: ptrI(maxUsageSafeInteger), Status: "completed"}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := acc.metrics().LogicalElapsed; got.Value != nil || got.Availability != "numeric_unavailable" {
		t.Fatalf("elapsed sum overflow = %+v", got)
	}
}

func TestUsageDispatchEvidence(t *testing.T) {
	zeroUsage := completeUsage(ptrI(0), nil, nil, "partial")
	if got, source, err := resolveDispatch(boolPtr(false), ptrI(200), zeroUsage); err == nil || got != nil || source != "" {
		t.Fatalf("false with response evidence = %v, %q, %v", got, source, err)
	}
	if _, _, err := resolveDispatch(boolPtr(false), nil, zeroUsage); err == nil {
		t.Fatal("false with usage evidence was accepted")
	}
	falseValue, source, err := resolveDispatch(boolPtr(false), ptrI(0), CompletionUsage{})
	if err != nil || falseValue == nil || *falseValue || source != "observed" {
		t.Fatalf("false observation = %v, %q, %v", falseValue, source, err)
	}
	if value, source, err := resolveDispatch(nil, ptrI(200), CompletionUsage{}); err != nil || value == nil || !*value || source != "response" {
		t.Fatalf("response evidence = %v, %q, %v", value, source, err)
	}
	for _, status := range []int64{0, 99, 600} {
		if value, source, err := resolveDispatch(nil, ptrI(status), CompletionUsage{}); err != nil || value != nil || source != "unknown" {
			t.Fatalf("status %d inferred dispatch = %v, %q, %v", status, value, source, err)
		}
	}
	if value, source, err := resolveDispatch(nil, nil, zeroUsage); err != nil || value == nil || !*value || source != "usage" {
		t.Fatalf("usage evidence = %v, %q, %v", value, source, err)
	}
	if value, source, err := resolveDispatch(nil, nil, completeUsage(nil, nil, nil, "missing")); err != nil || value != nil || source != "unknown" {
		t.Fatalf("missing usage inferred dispatch = %v, %q, %v", value, source, err)
	}
	var se *Error
	if _, _, err := resolveDispatch(boolPtr(false), nil, completeUsage(ptrI(-1), nil, nil, "complete")); !errors.As(err, &se) {
		t.Fatalf("corrupt usage evidence error = %v, want store error", err)
	}
}

func TestUsageMetricProjections(t *testing.T) {
	count := func(value int64, availability UsageAvailability) UsageMetric {
		v := float64(value)
		return UsageMetric{Value: &v, KnownSamples: ptrF(1), CandidateSamples: ptrF(1), UnknownSamples: ptrF(0), Availability: availability}
	}
	numeric := UsageMetric{Availability: "numeric_unavailable"}
	m := UsageMetrics{
		LogicalRequests:   count(2, "available"),
		DispatchConfirmed: count(1, "available"),
		DispatchFalse:     numeric,
		DispatchUnknown:   count(3, "available"),
		Input:             count(10, "available"),
		Output:            count(20, "partial"),
		Cached:            count(4, "empty"),
		KnownTokens:       count(30, "partial"),
	}
	trend := trendMetrics(m)
	if trend.LogicalRequests == nil || *trend.LogicalRequests != 2 || trend.DispatchConfirmed == nil || *trend.DispatchConfirmed != 1 || trend.DispatchUnknown == nil || *trend.DispatchUnknown != 3 {
		t.Fatalf("trend counts = %+v", trend)
	}
	if trend.CountsAvailability != "available" || trend.Input.Value != m.Input.Value || trend.KnownTokens.Value != m.KnownTokens.Value {
		t.Fatalf("trend projection = %+v", trend)
	}
	rank := rankMetrics(m)
	if rank.LogicalRequests == nil || *rank.LogicalRequests != 2 || rank.DispatchFalse != nil || rank.DispatchUnknown == nil || *rank.DispatchUnknown != 3 {
		t.Fatalf("rank counts = %+v", rank)
	}
	if rank.CountsAvailability != "numeric_unavailable" {
		t.Fatalf("rank counts availability = %q", rank.CountsAvailability)
	}
	if rank.Cached.Value != m.Cached.Value || rank.Output.Value != m.Output.Value {
		t.Fatal("rank projection recomputed token metrics")
	}
}
