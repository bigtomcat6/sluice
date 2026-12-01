package quotavalue

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func qms(year int, month time.Month, day, hour, minute int) int64 {
	return time.Date(year, month, day, hour, minute, 0, 0, time.UTC).UnixMilli()
}

func f64v(value float64) *float64 { return &value }
func i64v(value int64) *int64     { return &value }

func pctObs(used, limit float64, reset int64) *Observation {
	percent := used
	if limit > 0 {
		percent = 100 * used / limit
	}
	return &Observation{Unit: "percent", Used: f64v(used), Limit: f64v(limit), UsedPercent: f64v(percent), ResetMS: &reset}
}

func absObs(used, limit float64, reset int64) *Observation {
	return &Observation{Unit: "credits", Used: f64v(used), Limit: f64v(limit), ResetMS: &reset}
}

func tokenDelta(bucket, prompt, cached, output int64) Delta {
	return Delta{ModelID: "deepseek-v4.1-flash", Upstream: "deepseek-flash", BucketMS: bucket, Requests: 1, Prompt: i64v(prompt), Cached: i64v(cached), Output: i64v(output)}
}

func failedDelta(bucket int64) Delta {
	return Delta{ModelID: "deepseek-v4.1-flash", Upstream: "deepseek-flash", BucketMS: bucket, Requests: 2, Failed: 2, Prompt: i64v(1000), Cached: i64v(0), Output: i64v(10)}
}

func priceLookup(provider, low, high *Rate) PriceLookup {
	copyRate := func(rate *Rate) *Rate {
		if rate == nil {
			return nil
		}
		copied := *rate
		return &copied
	}
	return func(modelID, upstream string, bucketMS int64) Quotes {
		if modelID == "unmapped" {
			return Quotes{}
		}
		return Quotes{Provider: copyRate(provider), Low: copyRate(low), High: copyRate(high)}
	}
}

func usdRate(input, hit, output float64) *Rate {
	return &Rate{Input: f64v(input), Hit: f64v(hit), Output: f64v(output), EffectiveMS: qms(2026, time.October, 21, 0, 0), Source: "provider"}
}

func deepRate(input, hit, output float64) *Rate {
	return &Rate{Input: f64v(input), Hit: f64v(hit), Output: f64v(output), EffectiveMS: qms(2026, time.October, 21, 0, 0), Source: "deepseek"}
}

func approx(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("got null, want %v", want)
	}
	if math.Abs(*got-want) > 1e-7*math.Max(1, math.Abs(want)) {
		t.Fatalf("got %v, want %v", *got, want)
	}
}

func approxBand(t *testing.T, band *Band, want float64) {
	t.Helper()
	if band == nil {
		t.Fatalf("got null band, want %v", want)
	}
	approx(t, &band.Value, want)
}

// twoReadCycle builds one baseline read and one measured read with the given
// percent level change. The delta belongs to the measured interval.
func twoReadCycle(start, reset int64, fromLevel, toLevel float64, delta *Delta) []Read {
	measured := start + 10*60*1000
	first := Read{AtMS: start, Observation: pctObs(fromLevel, 100, reset), Deltas: []Delta{}}
	second := Read{AtMS: measured, FromMS: &start, Observation: pctObs(toLevel, 100, reset), Deltas: []Delta{}}
	if delta != nil {
		second.Deltas = append(second.Deltas, *delta)
	}
	return []Read{first, second}
}

func TestCycleSplittingResetJumpAndNearZero(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	t.Run("reset postponement over half", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 10, 20, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		nextStart := base + 60*60*1000
		next := twoReadCycle(nextStart, base+8*3600*1000, 30, 40, &Delta{ModelID: "m", BucketMS: nextStart, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		reads = append(reads, next...)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
		if len(result.Cycles) != 2 {
			t.Fatalf("cycles = %d, want 2: %+v", len(result.Cycles), result.Cycles)
		}
	})

	t.Run("reset to near zero", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 10, 30, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		nextStart := base + 60*60*1000
		next := twoReadCycle(nextStart, base+5*3600*1000, 0, 10, &Delta{ModelID: "m", BucketMS: nextStart, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		reads = append(reads, next...)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
		if len(result.Cycles) != 2 {
			t.Fatalf("cycles = %d, want 2", len(result.Cycles))
		}
	})

	t.Run("ordinary drop is sliding and suppresses estimate", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 20, 10, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
		if len(result.Cycles) != 1 || !contains(result.Cycles[0].Flags, FlagSliding) {
			t.Fatalf("cycle flags = %+v, want sliding", result.Cycles)
		}
		if result.Cycles[0].Estimate != nil {
			t.Fatalf("sliding cycle created an estimate: %+v", result.Cycles[0].Estimate)
		}
	})

	t.Run("monthly half threshold is fifteen days", func(t *testing.T) {
		monthStart := qms(2026, time.November, 1, 0, 0)
		reads := twoReadCycle(monthStart, monthStart+30*24*3600*1000, 10, 20, &Delta{ModelID: "m", BucketMS: monthStart, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		nextStart := monthStart + 24*3600*1000
		next := twoReadCycle(nextStart, monthStart+46*24*3600*1000, 30, 40, &Delta{ModelID: "m", BucketMS: nextStart, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		reads = append(reads, next...)
		result := Estimate(Evidence{Vendor: "mistral", Window: "monthly-vibe", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
		if len(result.Cycles) != 2 {
			t.Fatalf("cycles = %d, want 2", len(result.Cycles))
		}
	})
}

func TestResetBoundaryWithoutNextResetSplitsAndKeepsValidInterval(t *testing.T) {
	atA := qms(2026, time.October, 26, 4, 50)
	resetA := qms(2026, time.October, 26, 5, 0)
	atB := qms(2026, time.October, 26, 5, 10)
	atC := qms(2026, time.October, 26, 5, 20)
	resetC := qms(2026, time.October, 26, 10, 0)
	reads := []Read{
		{AtMS: atA, Observation: pctObs(80, 100, resetA), Deltas: []Delta{}},
		// The first read after the boundary has no resets_at at all.
		{AtMS: atB, FromMS: i64v(atA), Observation: &Observation{Unit: "percent", Used: f64v(25), Limit: f64v(100), UsedPercent: f64v(25)}, Deltas: []Delta{tokenDelta(atA, 9_000_000, 0, 0)}},
		{AtMS: atC, FromMS: i64v(atB), Observation: pctObs(35, 100, resetC), Deltas: []Delta{tokenDelta(atB, 1_000_000, 0, 0)}},
	}
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, atC, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if len(result.Cycles) != 2 {
		t.Fatalf("cycles = %d, want 2: %+v", len(result.Cycles), result.Cycles)
	}
	second := result.Cycles[1]
	if second.StartMS != resetA {
		t.Fatalf("second start = %d, want reset boundary %d", second.StartMS, resetA)
	}
	if contains(second.Flags, FlagGap) || contains(second.Flags, FlagSliding) {
		t.Fatalf("second flags = %v, want neither gap nor sliding", second.Flags)
	}
	if second.AdvancePercent == nil || *second.AdvancePercent != 10 {
		t.Fatalf("second advance = %v, want 10", second.AdvancePercent)
	}
	// Only the 25→35 interval may be charged. The 9M-token delta belongs to the
	// interval that crossed the reset and must not leak into either cycle.
	approx(t, second.Provider.Value, 1)
	approxBand(t, second.Estimate.Money, 10)
}

func TestResetPostponedExactlyHalfSplits(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	firstReset := base + 5*3600*1000
	secondReset := firstReset + (5*3600*1000)/2
	reads := twoReadCycle(base, firstReset, 10, 20, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
	nextStart := base + 20*60*1000
	reads = append(reads, twoReadCycle(nextStart, secondReset, 30, 40, &Delta{ModelID: "m", BucketMS: nextStart, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})...)
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if len(result.Cycles) != 2 {
		t.Fatalf("cycles = %d, want 2 at exactly half a window", len(result.Cycles))
	}
}

func TestCrossResetIntervalIsExcludedAndGap(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reset := base + 10*60*1000
	from := base
	reads := []Read{
		{AtMS: base, Observation: pctObs(10, 100, reset), Deltas: []Delta{}},
		{AtMS: base + 20*60*1000, FromMS: &from, Observation: pctObs(30, 100, reset), Deltas: []Delta{tokenDelta(base, 1_000_000, 0, 0)}},
	}
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if len(result.Cycles) != 1 || !contains(result.Cycles[0].Flags, FlagGap) {
		t.Fatalf("flags = %+v, want gap", result.Cycles)
	}
	if result.Estimate.Combined != nil {
		t.Fatalf("gap cycle was pooled: %+v", result.Estimate.Combined)
	}
}

func TestDeltaNotLastLevelAndBounds(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reads := twoReadCycle(base, base+5*3600*1000, 20, 50, &Delta{ModelID: "deepseek-v4.1-flash", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), deepRate(1, 0.02, 4), deepRate(2, 0.04, 8)))
	if len(result.Cycles) != 1 {
		t.Fatalf("cycles = %d", len(result.Cycles))
	}
	cycle := result.Cycles[0]
	if cycle.AdvancePercent == nil || *cycle.AdvancePercent != 30 {
		t.Fatalf("advance = %v, want 30", cycle.AdvancePercent)
	}
	approx(t, cycle.Provider.Value, 1)
	approxBand(t, cycle.Estimate.Money, 1.0/0.30)
	approx(t, cycle.Estimate.Money.Low, 1.0/0.31)
	approx(t, cycle.Estimate.Money.High, 1.0/0.29)
	if cycle.Provider.Currency != CurrencyUSD || cycle.DeepSeek.Currency != CurrencyCNY {
		t.Fatalf("currencies = %q/%q", cycle.Provider.Currency, cycle.DeepSeek.Currency)
	}
}

func TestResolutionFromObservedDecimalPlaces(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reads := []Read{
		{AtMS: base, Observation: &Observation{Unit: "percent", Used: f64v(20.1), Limit: f64v(100), UsedPercent: f64v(20.1), ResetMS: i64v(base + 5*3600*1000)}, Deltas: []Delta{}},
		{AtMS: base + 10*60*1000, FromMS: i64v(base), Observation: &Observation{Unit: "percent", Used: f64v(50.3), Limit: f64v(100), UsedPercent: f64v(50.3), ResetMS: i64v(base + 5*3600*1000)}, Deltas: []Delta{tokenDelta(base, 1_000_000, 0, 0)}},
	}
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if result.Cycles[0].Resolution == nil || *result.Cycles[0].Resolution != 0.1 {
		t.Fatalf("resolution = %v, want 0.1", result.Cycles[0].Resolution)
	}
	approx(t, result.Cycles[0].Estimate.Money.Low, 1/((50.3-20.1)/100+0.001))
	approx(t, result.Cycles[0].Estimate.Money.High, 1/((50.3-20.1)/100-0.001))
}

func TestConfidenceFlags(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	price := priceLookup(usdRate(1, 0.1, 2), nil, nil)
	analyze := func(reads []Read) Cycle {
		t.Helper()
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if len(result.Cycles) != 1 {
			t.Fatalf("cycles = %d", len(result.Cycles))
		}
		return result.Cycles[0]
	}

	t.Run("low usage", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 20, 25, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		if cycle := analyze(reads); !contains(cycle.Flags, FlagLowUsage) {
			t.Fatalf("flags = %+v", cycle.Flags)
		}
	})

	t.Run("external when every request failed", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 20, 30, ptrDelta(failedDelta(base)))
		if cycle := analyze(reads); !contains(cycle.Flags, FlagExternal) {
			t.Fatalf("flags = %+v", cycle.Flags)
		}
	})

	t.Run("unknown usage over five percent", func(t *testing.T) {
		delta := Delta{ModelID: "m", BucketMS: base, Requests: 100, IncompleteUsage: 6, Prompt: i64v(1000), Cached: i64v(0), Output: i64v(10)}
		reads := twoReadCycle(base, base+5*3600*1000, 20, 30, &delta)
		if cycle := analyze(reads); !contains(cycle.Flags, FlagUnknownUsage) {
			t.Fatalf("flags = %+v", cycle.Flags)
		}
	})

	t.Run("incomplete interval", func(t *testing.T) {
		reads := twoReadCycle(base, base+5*3600*1000, 20, 30, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(100), Cached: i64v(0), Output: i64v(1)})
		reads[1].Incomplete = true
		if cycle := analyze(reads); !contains(cycle.Flags, FlagGap) {
			t.Fatalf("flags = %+v", cycle.Flags)
		}
	})
}

func ptrDelta(delta Delta) *Delta { return &delta }

func TestPooledEstimateAndFullThresholds(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	price := priceLookup(usdRate(1, 0.1, 2), nil, nil)
	build := func(currentLevel float64) []Read {
		var reads []Read
		for i, value := range []float64{1, 2} {
			start := base + int64(i)*2*3600*1000
			reset := start + 5*3600*1000
			cycle := twoReadCycle(start, reset, 0, 20, &Delta{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(int64(value * 1_000_000)), Cached: i64v(0), Output: i64v(0)})
			reads = append(reads, cycle...)
		}
		start := base + 4*3600*1000
		reset := start + 5*3600*1000
		current := twoReadCycle(start, reset, 0, currentLevel, &Delta{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
		return append(reads, current...)
	}

	t.Run("ten percent adds current to the pool", func(t *testing.T) {
		reads := build(10)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Full == nil || result.Estimate.Full.Source != "combined" {
			t.Fatalf("full = %+v", result.Estimate.Full)
		}
		// (1+2+1) / (0.20+0.20+0.10) = 8
		approxBand(t, result.Estimate.Full.Money, 8)
		if result.Estimate.Combined == nil || result.Estimate.Combined.Cycles != 3 || !result.Estimate.Combined.CurrentIncluded {
			t.Fatalf("combined = %+v", result.Estimate.Combined)
		}
	})

	t.Run("five percent stays out", func(t *testing.T) {
		reads := build(5)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		approxBand(t, result.Estimate.Full.Money, 7.5)
		if result.Estimate.Combined == nil || result.Estimate.Combined.Cycles != 2 || result.Estimate.Combined.CurrentIncluded {
			t.Fatalf("combined = %+v", result.Estimate.Combined)
		}
	})

	t.Run("thirty percent is used alone", func(t *testing.T) {
		reads := build(30)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Full == nil || result.Estimate.Full.Source != "current" {
			t.Fatalf("full = %+v", result.Estimate.Full)
		}
		approxBand(t, result.Estimate.Full.Money, 1.0/0.30)
	})
}

func TestExternalPerIntervalInsteadOfCycleAggregate(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reset := base + 5*3600*1000
	at1 := base + 10*60*1000
	at2 := base + 20*60*1000
	reads := []Read{
		{AtMS: base, Observation: pctObs(0, 100, reset), Deltas: []Delta{}},
		// 0→30 has no router evidence at all.
		{AtMS: at1, FromMS: i64v(base), Observation: pctObs(30, 100, reset), Deltas: []Delta{}},
		// 30→40 has a successful four-dollar interval.
		{AtMS: at2, FromMS: i64v(at1), Observation: pctObs(40, 100, reset), Deltas: []Delta{tokenDelta(at1, 4_000_000, 0, 0)}},
	}
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, at2, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	cycle := result.Cycles[0]
	if !contains(cycle.Flags, FlagExternal) {
		t.Fatalf("flags = %v, want external from the unexplained 0→30 interval", cycle.Flags)
	}
	if cycle.Tokens.Requests != 1 || cycle.Tokens.Failed != 0 {
		t.Fatalf("aggregate requests = %d failed = %d, want a successful request", cycle.Tokens.Requests, cycle.Tokens.Failed)
	}
	if result.Estimate.Full != nil && result.Estimate.Full.Money != nil {
		t.Fatalf("external cycle entered the full estimate: %+v", result.Estimate.Full.Money)
	}
}

func TestFullSelectionUsesLatestOccupancy(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	price := priceLookup(usdRate(1, 0.1, 2), nil, nil)
	build := func(firstLevel, lastLevel float64) []Read {
		var reads []Read
		delta := &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)}
		reads = append(reads, twoReadCycle(base, base+5*3600*1000, 0, 20, delta)...)
		// The prior cycle's reset falls inside the next sampling gap; a new
		// window then starts at firstLevel as its first observed baseline.
		reads = append(reads, twoReadCycle(base+2*3600*1000, base+3*3600*1000, 0, 20, delta)...)
		reads = append(reads, twoReadCycle(base+4*3600*1000, base+9*3600*1000, firstLevel, lastLevel, delta)...)
		return reads
	}

	t.Run("twenty to thirty-five selects current", func(t *testing.T) {
		reads := build(20, 35)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Full == nil || result.Estimate.Full.Source != "current" {
			t.Fatalf("full = %+v, want current selection", result.Estimate.Full)
		}
		approxBand(t, result.Estimate.Full.Money, 1.0/0.15)
		if result.Estimate.Combined == nil || result.Estimate.Combined.CurrentIncluded {
			t.Fatalf("combined = %+v, want prior cycles only", result.Estimate.Combined)
		}
		if result.Current == nil || result.Current.Cycle.Estimate == nil || result.Current.Cycle.Estimate.Money == nil {
			t.Fatalf("current = %+v", result.Current)
		}
		// The chart's full line and the conclusion share Estimate.Full.
		approx(t, &result.Current.Cycle.Estimate.Money.Value, result.Estimate.Full.Money.Value)
	})

	t.Run("exactly thirty selects current", func(t *testing.T) {
		reads := build(20, 30)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Full == nil || result.Estimate.Full.Source != "current" {
			t.Fatalf("full = %+v, want current selection at exactly 30%%", result.Estimate.Full)
		}
		approxBand(t, result.Estimate.Full.Money, 1.0/0.10)
		if result.Estimate.Combined == nil || result.Estimate.Combined.CurrentIncluded {
			t.Fatalf("combined = %+v, want current excluded at the direct threshold", result.Estimate.Combined)
		}
	})

	t.Run("exactly ten joins the pool", func(t *testing.T) {
		reads := build(0, 10)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		// (1+1+1)/(0.20+0.20+0.10) = 6
		approxBand(t, result.Estimate.Full.Money, 6)
		if result.Estimate.Combined == nil || !result.Estimate.Combined.CurrentIncluded || result.Estimate.Combined.Cycles != 3 {
			t.Fatalf("combined = %+v, want current included at exactly 10%%", result.Estimate.Combined)
		}
	})

	t.Run("low usage still excludes a twenty-five percent cycle", func(t *testing.T) {
		reads := build(20, 25)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		approxBand(t, result.Estimate.Full.Money, 5)
		if result.Estimate.Combined == nil || result.Estimate.Combined.CurrentIncluded {
			t.Fatalf("combined = %+v, want low-usage current excluded", result.Estimate.Combined)
		}
		if !contains(result.Cycles[len(result.Cycles)-1].Flags, FlagLowUsage) {
			t.Fatalf("flags = %v, want low_usage from sampled advance", result.Cycles[len(result.Cycles)-1].Flags)
		}
	})
}

func TestConclusionStates(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	price := priceLookup(usdRate(1, 0.1, 2), nil, nil)
	build := func(currentPrompt int64, currentLevel float64) []Read {
		var reads []Read
		for i := 0; i < 2; i++ {
			start := base + int64(i)*8*24*3600*1000
			reset := start + 7*24*3600*1000
			reads = append(reads, twoReadCycle(start, reset, 0, 10, &Delta{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})...)
		}
		start := base + 16*24*3600*1000
		reset := start + 7*24*3600*1000
		reads = append(reads, twoReadCycle(start, reset, 0, currentLevel, &Delta{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(currentPrompt), Cached: i64v(0), Output: i64v(0)})...)
		return reads
	}

	t.Run("normal", func(t *testing.T) {
		reads := build(5_000_000, 50)
		result := Estimate(Evidence{Vendor: "clinepass", Window: "weekly", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Conclusion != ConclusionNormal {
			t.Fatalf("conclusion = %q, ref = %+v, full = %+v", result.Estimate.Conclusion, result.Estimate.Reference, result.Estimate.Full)
		}
		if result.Estimate.Reference == nil || result.Estimate.Reference.Type != ReferenceHistory || result.Estimate.Reference.Cycles != 2 {
			t.Fatalf("reference = %+v", result.Estimate.Reference)
		}
	})

	t.Run("reduced needs both the value and upper bound below the reference", func(t *testing.T) {
		reads := build(1_000_000, 50)
		result := Estimate(Evidence{Vendor: "clinepass", Window: "weekly", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Conclusion != ConclusionReduced {
			t.Fatalf("conclusion = %q, full = %+v, ref = %+v", result.Estimate.Conclusion, result.Estimate.Full, result.Estimate.Reference)
		}
		if result.Estimate.DiffPercent == nil || *result.Estimate.DiffPercent > -79 || *result.Estimate.DiffPercent < -81 {
			t.Fatalf("diff = %v", result.Estimate.DiffPercent)
		}
	})

	t.Run("insufficient without a comparable reference", func(t *testing.T) {
		start := base
		reset := start + 7*24*3600*1000
		reads := twoReadCycle(start, reset, 0, 50, &Delta{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
		result := Estimate(Evidence{Vendor: "clinepass", Window: "weekly", Reads: reads}, 0, reads[len(reads)-1].AtMS, price)
		if result.Estimate.Conclusion != ConclusionInsufficient || result.Estimate.Reference != nil {
			t.Fatalf("conclusion = %q, ref = %+v", result.Estimate.Conclusion, result.Estimate.Reference)
		}
	})
}

func TestCurrentForecast(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	price := priceLookup(usdRate(1, 0.1, 2), nil, nil)
	makeReads := func(level float64) []Read {
		start := base
		reset := base + 5*3600*1000
		measured := base + 3600*1000
		return []Read{
			{AtMS: start, Observation: pctObs(20, 100, reset), Deltas: []Delta{}},
			{AtMS: measured, FromMS: &start, Observation: pctObs(level, 100, reset), Deltas: []Delta{{ModelID: "m", BucketMS: start, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)}}},
		}
	}

	t.Run("exhausts before reset", func(t *testing.T) {
		reads := makeReads(40)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, price)
		if result.Current == nil || result.Current.Forecast.State != ForecastExhausts || result.Current.Forecast.ExhaustsAtMS == nil {
			t.Fatalf("forecast = %+v", result.Current)
		}
		want := reads[1].AtMS + 3*3600*1000
		if *result.Current.Forecast.ExhaustsAtMS != want {
			t.Fatalf("exhausts at %d, want %d", *result.Current.Forecast.ExhaustsAtMS, want)
		}
		if result.Current.Forecast.Speed.Percent == nil || *result.Current.Forecast.Speed.Percent != 20 {
			t.Fatalf("speed = %+v", result.Current.Forecast.Speed)
		}
	})

	t.Run("remains with unused value", func(t *testing.T) {
		reads := makeReads(30)
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, price)
		if result.Current == nil || result.Current.Forecast.State != ForecastRemains {
			t.Fatalf("forecast = %+v", result.Current)
		}
		approx(t, result.Current.Forecast.AtResetUsedPercent, 70)
		approx(t, result.Current.Forecast.RemainingPercent, 30)
		approx(t, result.Current.Forecast.RemainingValue, 3)
		if result.Current.Forecast.RemainingTokens == nil || *result.Current.Forecast.RemainingTokens != 3_000_000 {
			t.Fatalf("remaining tokens = %v", result.Current.Forecast.RemainingTokens)
		}
	})

	t.Run("one read is unknown, measured zero is not", func(t *testing.T) {
		start := base
		reset := base + 5*3600*1000
		one := []Read{{AtMS: start, Observation: pctObs(0, 100, reset), Deltas: []Delta{}}}
		result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: one}, 0, start, price)
		if result.Current == nil || result.Current.Forecast.Measured || result.Current.Forecast.State != ForecastUnknown {
			t.Fatalf("one-read forecast = %+v", result.Current)
		}
		measured := start + 60*60*1000
		two := []Read{
			{AtMS: start, Observation: pctObs(0, 100, reset), Deltas: []Delta{}},
			{AtMS: measured, FromMS: &start, Observation: pctObs(0, 100, reset), Deltas: []Delta{}},
		}
		result = Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: two}, 0, measured, price)
		if result.Current == nil || !result.Current.Forecast.Measured || result.Current.Forecast.Speed.Percent == nil || *result.Current.Forecast.Speed.Percent != 0 {
			t.Fatalf("measured-zero forecast = %+v", result.Current)
		}
	})
}

func TestAbsoluteWindowAndLimitChange(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reset := base + 24*3600*1000
	reads := []Read{
		{AtMS: base, Observation: absObs(200, 1000, reset), Deltas: []Delta{}},
		{AtMS: base + 10*60*1000, FromMS: &base, Observation: absObs(700, 1000, reset), Deltas: []Delta{{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)}}},
	}
	result := Estimate(Evidence{Vendor: "amd-radeon-cloud", Window: "daily", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if len(result.Cycles) != 1 {
		t.Fatalf("cycles = %d", len(result.Cycles))
	}
	approxBand(t, result.Cycles[0].Estimate.Money, 1.0/0.5)

	reads[1].Observation = absObs(700, 2000, reset)
	result = Estimate(Evidence{Vendor: "amd-radeon-cloud", Window: "daily", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	if !contains(result.Cycles[0].Flags, FlagGap) || result.Cycles[0].Estimate != nil {
		t.Fatalf("limit change flags = %+v estimate=%+v", result.Cycles[0].Flags, result.Cycles[0].Estimate)
	}
}

func TestCachedUnknownIsBilledAsMiss(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	reads := twoReadCycle(base, base+5*3600*1000, 20, 40, &Delta{ModelID: "m", BucketMS: base, Requests: 1, CachedUnknown: 1, Prompt: i64v(1_000_000), Output: i64v(0)})
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), nil, nil))
	cycle := result.Cycles[0]
	approx(t, cycle.Provider.Value, 1)
	if cycle.Tokens.Cached == nil || *cycle.Tokens.Cached != 0 {
		t.Fatalf("cached = %v", cycle.Tokens.Cached)
	}
	if cycle.Tokens.Input == nil || *cycle.Tokens.Input != 1_000_000 {
		t.Fatalf("input = %v", cycle.Tokens.Input)
	}
}

func TestDeepSeekPeakSplitAndBasisFallback(t *testing.T) {
	offPeak := qms(2026, time.October, 24, 2, 0) // Saturday
	peak := qms(2026, time.October, 26, 2, 0)    // Monday
	start := qms(2026, time.October, 24, 0, 0)
	reset := qms(2026, time.November, 1, 0, 0)
	reads := []Read{
		{AtMS: start, Observation: pctObs(10, 100, reset), Deltas: []Delta{}},
		{AtMS: offPeak, FromMS: &start, Observation: pctObs(20, 100, reset), Deltas: []Delta{tokenDelta(offPeak, 1_000_000, 0, 0)}},
		{AtMS: peak, FromMS: &offPeak, Observation: pctObs(30, 100, reset), Deltas: []Delta{tokenDelta(peak, 1_000_000, 0, 0)}},
		{AtMS: peak + 10*60*1000, FromMS: &peak, Observation: pctObs(40, 100, reset), Deltas: []Delta{}},
	}
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[len(reads)-1].AtMS, priceLookup(nil, deepRate(1, 0.02, 4), deepRate(2, 0.04, 8)))
	cycle := result.Cycles[0]
	if result.PriceBasis != PriceBasisDeepSeek || result.Currency != CurrencyCNY {
		t.Fatalf("basis = %q currency = %q", result.PriceBasis, result.Currency)
	}
	approx(t, cycle.DeepSeek.Low, 2)
	approx(t, cycle.DeepSeek.High, 4)
	approx(t, cycle.DeepSeek.Value, 3)
	if cycle.Provider.Value != nil {
		t.Fatalf("provider value = %v, want null", *cycle.Provider.Value)
	}
}

func TestUnmappedModelHasNoFixedEstimate(t *testing.T) {
	base := qms(2026, time.October, 26, 0, 0)
	delta := Delta{ModelID: "unmapped", Upstream: "x", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)}
	reads := twoReadCycle(base, base+5*3600*1000, 20, 40, &delta)
	result := Estimate(Evidence{Vendor: "commandcode", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(usdRate(1, 0.1, 2), deepRate(1, 0.02, 4), deepRate(2, 0.04, 8)))
	if result.PriceBasis != PriceBasisNone || result.Estimate.Conclusion != ConclusionInsufficient {
		t.Fatalf("basis = %q conclusion = %q", result.PriceBasis, result.Estimate.Conclusion)
	}
	if result.Estimate.Full == nil || result.Estimate.Full.Money != nil || result.Estimate.Full.Tokens == nil {
		t.Fatalf("full = %+v", result.Estimate.Full)
	}
	cycle := result.Cycles[0]
	if cycle.Tokens.Unpriced == nil || *cycle.Tokens.Unpriced != 1_000_000 {
		t.Fatalf("unpriced = %v", cycle.Tokens.Unpriced)
	}
}

func TestOfficialReferenceAndTokenConversion(t *testing.T) {
	base := qms(2026, time.November, 26, 0, 0)
	reads := twoReadCycle(base, base+5*3600*1000, 0, 50, &Delta{ModelID: "m", BucketMS: base, Requests: 1, Prompt: i64v(1_000_000), Cached: i64v(0), Output: i64v(0)})
	provider := usdRate(2, 0.1, 2)
	result := Estimate(Evidence{Vendor: "opencode-go", Window: "rolling", Reads: reads}, 0, reads[1].AtMS, priceLookup(provider, deepRate(1, 0.02, 4), deepRate(2, 0.04, 8)))
	if result.Estimate.Reference == nil || result.Estimate.Reference.Type != ReferenceOfficial || result.Estimate.Reference.Value != 12 {
		t.Fatalf("reference = %+v", result.Estimate.Reference)
	}
	if result.Estimate.Reference.Tokens == nil || *result.Estimate.Reference.Tokens != 6_000_000 {
		t.Fatalf("reference tokens = %v", result.Estimate.Reference.Tokens)
	}
	if result.Estimate.Conclusion != ConclusionReduced {
		t.Fatalf("conclusion = %q, full = %+v", result.Estimate.Conclusion, result.Estimate.Full)
	}
}

func TestJSONIsStrictAndNonNil(t *testing.T) {
	result := Estimate(Evidence{}, 0, 0, nil)
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, want := range []string{`"cycles":[]`, `"limitations":["no_reads"]`, `"window_info"`, `"price_basis"`, `"current":null`, `"trial":null`} {
		if !strings.Contains(text, want) {
			t.Fatalf("JSON missing %s: %s", want, text)
		}
	}
	if strings.Contains(text, "NaN") || strings.Contains(text, "Inf") {
		t.Fatalf("unexpected JSON: %s", text)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
