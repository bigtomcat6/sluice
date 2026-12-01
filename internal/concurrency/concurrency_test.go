package concurrency

import (
	"math"
	"testing"
	"time"
)

const (
	testMinute = int64(time.Minute / time.Millisecond)
	testHour   = int64(time.Hour / time.Millisecond)
)

func ptr[T any](value T) *T { return &value }

func completeAttempt(started, finished, output int64) Attempt {
	state := "complete"
	return Attempt{
		StartedAtMS:  started,
		FinishedAtMS: ptr(finished),
		Status:       "completed",
		OutputTokens: ptr(output),
		UsageState:   &state,
		TTFTMS:       ptr(int64(0)),
	}
}

func plainAttempt(started, finished int64, status string) Attempt {
	return Attempt{StartedAtMS: started, FinishedAtMS: ptr(finished), Status: status}
}

func levelByConcurrency(t *testing.T, levels []Level, concurrency int) Level {
	t.Helper()
	for _, level := range levels {
		if level.Concurrency == concurrency {
			return level
		}
	}
	t.Fatalf("missing level %d in %+v", concurrency, levels)
	return Level{}
}

func closeTo(t *testing.T, label string, got float64, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.01 {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func TestScalingFlatUsesOneThirtyFiveSecondTiers(t *testing.T) {
	// Three 15-minute tiers: 1, 2 then 3 concurrent lines, each at 1000 tok/s.
	attempts := []Attempt{
		completeAttempt(0, 45*testMinute, 2_700_000),
		completeAttempt(15*testMinute, 45*testMinute, 1_800_000),
		completeAttempt(30*testMinute, 45*testMinute, 900_000),
	}
	detail := Build("acme", attempts, 45*testMinute, 0, nil)
	if len(detail.Avg72.Levels) != 3 {
		t.Fatalf("levels = %+v", detail.Avg72.Levels)
	}
	if detail.Verdict.Kind != VerdictScalingFlat || detail.Verdict.Best == nil || *detail.Verdict.Best != 3 {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
	if detail.Verdict.BestTotalTPS == nil {
		t.Fatal("best_total_tps must be numeric")
	}
	closeTo(t, "best_total_tps", *detail.Verdict.BestTotalTPS, 3000)
	for _, level := range detail.Avg72.Levels {
		if level.SampleMS != 15*testMinute || !level.Enough {
			t.Fatalf("level = %+v", level)
		}
		closeTo(t, "total_tps", level.TotalTPS, float64(level.Concurrency)*1000)
		if level.LineTPS == nil {
			t.Fatalf("level %d line_tps must be known", level.Concurrency)
		}
		closeTo(t, "line_tps", *level.LineTPS, 1000)
	}
	// Today is the same 45-minute window here and must not repeat 72h-only data.
	if len(detail.Today.Series) != 2 {
		t.Fatalf("series = %+v", detail.Today.Series)
	}
}

func TestSaturatedKneeFlatAndDrop(t *testing.T) {
	flat := []Attempt{
		completeAttempt(0, 45*testMinute, 2_700_000),
		completeAttempt(15*testMinute, 45*testMinute, 1_800_000),
		plainAttempt(30*testMinute, 45*testMinute, "failed"),
	}
	detail := Build("acme", flat, 45*testMinute, 0, nil)
	if detail.Verdict.Kind != VerdictSaturatedFlat || detail.Verdict.Best == nil || *detail.Verdict.Best != 2 {
		t.Fatalf("flat verdict = %+v", detail.Verdict)
	}

	drop := []Attempt{
		completeAttempt(0, 45*testMinute, 2_700_000),
		completeAttempt(15*testMinute, 30*testMinute, 900_000),
		plainAttempt(30*testMinute, 45*testMinute, "failed"),
		plainAttempt(30*testMinute, 45*testMinute, "failed"),
	}
	detail = Build("acme", drop, 45*testMinute, 0, nil)
	if detail.Verdict.Kind != VerdictSaturatedDrop || detail.Verdict.Best == nil || *detail.Verdict.Best != 2 {
		t.Fatalf("drop verdict = %+v", detail.Verdict)
	}
}

func TestSingleLevelHasNullBest(t *testing.T) {
	detail := Build("acme", []Attempt{completeAttempt(0, 12*testMinute, 720_000)}, 12*testMinute, 0, nil)
	if detail.Verdict.Kind != VerdictSingle || detail.Verdict.Best != nil || detail.Verdict.BestTotalTPS != nil {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
	if len(detail.Avg72.Levels) != 1 || !detail.Avg72.Levels[0].Enough {
		t.Fatalf("levels = %+v", detail.Avg72.Levels)
	}
}

func TestAtLimitPrecedesAnUnknownLineRate(t *testing.T) {
	// Level 1 has one non-generating line. Level 2 adds 20 s of very fast
	// generation: total speed jumps to the peak while the endpoint line rate is
	// suppressed by the 30 s threshold. The configured cap must still win.
	attempts := []Attempt{
		plainAttempt(0, 45*testMinute, "failed"),
		completeAttempt(15*testMinute, 45*testMinute, 1_800_000),
	}
	attempts[1].TTFTMS = ptr(30*testMinute - 20_000)
	detail := Build("acme", attempts, 45*testMinute, 0, ptr(2))
	level2 := levelByConcurrency(t, detail.Avg72.Levels, 2)
	if level2.LineTPS != nil {
		t.Fatalf("line_tps = %v, want null", *level2.LineTPS)
	}
	if detail.Verdict.Kind != VerdictAtLimit || detail.Verdict.Best == nil || *detail.Verdict.Best != 2 {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
}

func TestScalingSlowingFallsBackWhenEndpointLineRateIsAbsent(t *testing.T) {
	// Level 1 has one non-generating line. Level 2 adds 20 s of generation plus
	// 30 min of busy time, so total speed rises to 1000 tok/s while the line
	// rate is suppressed by the 30 s generation threshold.
	attempts := []Attempt{
		plainAttempt(0, 45*testMinute, "failed"),
		completeAttempt(15*testMinute, 45*testMinute, 1_800_000),
	}
	attempts[1].TTFTMS = ptr(30*testMinute - 20_000)
	detail := Build("acme", attempts, 45*testMinute, 0, nil)
	level1 := levelByConcurrency(t, detail.Avg72.Levels, 1)
	level2 := levelByConcurrency(t, detail.Avg72.Levels, 2)
	closeTo(t, "level1 total", level1.TotalTPS, 0)
	closeTo(t, "level2 total", level2.TotalTPS, 1000)
	if level2.LineTPS != nil {
		t.Fatalf("line_tps = %v, want null", *level2.LineTPS)
	}
	if detail.Verdict.Kind != VerdictScalingSlowing || detail.Verdict.Best == nil || *detail.Verdict.Best != 2 {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
	// at_limit precedes the line-rate fallback even when both would apply.
	detail = Build("acme", attempts, 45*testMinute, 0, ptr(2))
	if detail.Verdict.Kind != VerdictAtLimit {
		t.Fatalf("limit verdict = %+v", detail.Verdict)
	}
}

func TestScalingSlowingWhenLineRateFallsBelowThreshold(t *testing.T) {
	// Level 1: 1000 tok/s on one line. Level 2: the same line plus a 100 tok/s
	// line, so total speed rises to 1100 while the line rate falls to 550.
	attempts := []Attempt{
		completeAttempt(0, 30*testMinute, 1_800_000),
		completeAttempt(15*testMinute, 30*testMinute, 90_000),
	}
	detail := Build("acme", attempts, 30*testMinute, 0, nil)
	level1 := levelByConcurrency(t, detail.Avg72.Levels, 1)
	level2 := levelByConcurrency(t, detail.Avg72.Levels, 2)
	closeTo(t, "level1 line", *level1.LineTPS, 1000)
	closeTo(t, "level2 line", *level2.LineTPS, 550)
	if detail.Verdict.Kind != VerdictScalingSlowing || detail.Verdict.Best == nil || *detail.Verdict.Best != 2 {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
}

func TestCappedSixteenAndConfiguredSeventeenNeverAssertLimit(t *testing.T) {
	attempts := make([]Attempt, 0, 20)
	for range 20 {
		attempts = append(attempts, plainAttempt(0, 12*testMinute, "failed"))
	}
	detail := Build("acme", attempts, 12*testMinute, 0, ptr(17))
	if len(detail.Avg72.Levels) != 1 || detail.Avg72.Levels[0].Concurrency != 16 {
		t.Fatalf("levels = %+v", detail.Avg72.Levels)
	}
	if detail.Verdict.Kind != VerdictSingle {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
	// Even an otherwise identical account with enough tiers cannot assert the
	// uncapped beyond-16 range from the capped published level.
	tiered := []Attempt{
		plainAttempt(0, 45*testMinute, "failed"),
	}
	for range 16 {
		tiered = append(tiered, plainAttempt(15*testMinute, 45*testMinute, "failed"))
	}
	detail = Build("acme", tiered, 45*testMinute, 0, ptr(17))
	for _, level := range detail.Avg72.Levels {
		if level.Concurrency > 16 {
			t.Fatalf("published level above cap: %+v", level)
		}
	}
	if detail.Verdict.Kind == VerdictAtLimit {
		t.Fatalf("configured 17 must not be inferred from capped 16: %+v", detail.Verdict)
	}
}

func TestExcludedAttemptsAndWindowClipping(t *testing.T) {
	now := int64(100 * testHour)
	interrupted := plainAttempt(now-10*testHour, now-9*testHour, "interrupted")
	open := Attempt{StartedAtMS: now - 8*testHour, Status: "inflight"}
	valid := completeAttempt(now-7*testHour, now-6*testHour, 3_600_000)
	// The 72h window clips this attempt to its last hour only.
	clipped := completeAttempt(now-73*testHour, now-71*testHour, 7_200_000)
	detail := Build("acme", []Attempt{interrupted, open, valid, clipped}, now, now-24*testHour, nil)
	if detail.Excluded.Interrupted != 1 || detail.Excluded.Open != 1 {
		t.Fatalf("excluded = %+v", detail.Excluded)
	}
	level1 := levelByConcurrency(t, detail.Avg72.Levels, 1)
	if level1.SampleMS != 2*testHour {
		t.Fatalf("clipped sample = %d, want %d", level1.SampleMS, 2*testHour)
	}
	if detail.Window.FromMS != now-72*testHour || detail.Window.ToMS != now {
		t.Fatalf("window = %+v", detail.Window)
	}
	// Only the in-day valid attempt contributes to today.
	closeTo(t, "today total", *detail.Today.Summary.TotalTPS, 1000)
	if detail.Today.Summary.BusyMS != testHour {
		t.Fatalf("today busy = %d", detail.Today.Summary.BusyMS)
	}
}

func TestBucketThresholdsAndBusyWeightedSummary(t *testing.T) {
	dayStart := int64(0)
	now := 2*BucketMS + BucketMS/2
	// First bucket is suppressed (<60s busy) but still contributes 2000 tok/s to
	// the summary. The second bucket is exactly 60s at 1000 tok/s.
	first := completeAttempt(0, 59_000, 118_000)
	second := completeAttempt(BucketMS, BucketMS+60_000, 60_000)
	detail := Build("acme", []Attempt{first, second}, now, dayStart, nil)
	if detail.Day.FromMS != dayStart || detail.Day.ToMS != now {
		t.Fatalf("day = %+v", detail.Day)
	}
	if len(detail.Today.Series) != 3 {
		t.Fatalf("series length = %d, want 3 with a partial tail", len(detail.Today.Series))
	}
	suppressed := detail.Today.Series[0]
	if suppressed.BusyMS != 59_000 || suppressed.AvgConcurrency != nil || suppressed.TotalTPS != nil || suppressed.LineTPS != nil {
		t.Fatalf("suppressed bucket = %+v", suppressed)
	}
	public := detail.Today.Series[1]
	if public.BusyMS != 60_000 || public.AvgConcurrency == nil || public.TotalTPS == nil || public.LineTPS == nil {
		t.Fatalf("public bucket = %+v", public)
	}
	closeTo(t, "public total", *public.TotalTPS, 1000)
	closeTo(t, "public line", *public.LineTPS, 1000)
	closeTo(t, "public concurrency", *public.AvgConcurrency, 1)
	empty := detail.Today.Series[2]
	if empty.BusyMS != 0 || empty.TotalTPS != nil || empty.AvgConcurrency != nil || empty.LineTPS != nil {
		t.Fatalf("empty tail = %+v", empty)
	}
	// (118000+60000) tokens / 119 s = 1495.8 tok/s. A weighted average of only
	// the public bucket would incorrectly be 1000.
	closeTo(t, "summary total", *detail.Today.Summary.TotalTPS, 178_000.0/119)
	closeTo(t, "summary line", *detail.Today.Summary.LineTPS, 178_000.0/119)
	closeTo(t, "summary concurrency", *detail.Today.Summary.AvgConcurrency, 1)
}

func TestLineRateUsesThirtySecondGenerationThreshold(t *testing.T) {
	now := 2 * testMinute
	short := completeAttempt(0, 2*testMinute, 90_000) // 120 s busy, 20 s generation
	short.TTFTMS = ptr[int64](100_000)
	detail := Build("acme", []Attempt{short}, now, 0, nil)
	bucket := detail.Today.Series[0]
	if bucket.BusyMS != 120_000 || bucket.TotalTPS == nil {
		t.Fatalf("bucket = %+v", bucket)
	}
	if bucket.LineTPS != nil {
		t.Fatalf("line_tps = %v, want null below 30 s generation", *bucket.LineTPS)
	}
	if detail.Today.Summary.LineTPS != nil {
		t.Fatalf("summary line_tps = %v, want null", *detail.Today.Summary.LineTPS)
	}
	level := detail.Avg72.Levels[0]
	if level.LineTPS != nil {
		t.Fatalf("level line_tps = %v, want null", *level.LineTPS)
	}
}

func TestGenerationExcludesUnsafeTokenCountsAndAllowsLargeRates(t *testing.T) {
	const safe = int64(1<<53 - 1)
	// A positive count above the shared JavaScript-safe bound cannot produce a
	// trustworthy rate, so the line stays busy but does not generate.
	unsafeCount := completeAttempt(0, testMinute, safe+1)
	detail := Build("acme", []Attempt{unsafeCount}, testMinute, 0, nil)
	level := detail.Avg72.Levels[0]
	closeTo(t, "unsafe total", level.TotalTPS, 0)
	if level.LineTPS != nil {
		t.Fatalf("unsafe line_tps = %v, want null", *level.LineTPS)
	}

	// Many valid short-generation lines can add up to a finite line rate above
	// the safe integer range while their individual safe counts stay exact.
	// 150 lines of 200 ms generation each provide the 30 s denominator and
	// 150 x (2^53-1) tokens: 5 x (2^53-1) tok/s.
	var lines []Attempt
	for range 150 {
		line := completeAttempt(0, 200, safe)
		line.TTFTMS = ptr(int64(0))
		lines = append(lines, line)
	}
	detail = Build("acme", lines, 200, 0, nil)
	level = detail.Avg72.Levels[0]
	if math.IsNaN(level.TotalTPS) || math.IsInf(level.TotalTPS, 0) || level.TotalTPS <= float64(safe) {
		t.Fatalf("large total_tps = %v", level.TotalTPS)
	}
	if level.LineTPS == nil || math.IsNaN(*level.LineTPS) || math.IsInf(*level.LineTPS, 0) || *level.LineTPS <= float64(safe) {
		t.Fatalf("large line_tps = %v", level.LineTPS)
	}
}

func TestExcludedInterruptedWithoutFinishCountsBoth(t *testing.T) {
	now := int64(100 * testHour)
	// A recovery-style row keeps status interrupted and has no finish; it is
	// both interrupted and still open, and each count is independent.
	recovered := Attempt{StartedAtMS: now - 2*testHour, Status: "interrupted"}
	finishedInterrupted := plainAttempt(now-3*testHour, now-2*testHour, "interrupted")
	open := Attempt{StartedAtMS: now - testHour, Status: "inflight"}
	detail := Build("acme", []Attempt{recovered, finishedInterrupted, open}, now, now-24*testHour, nil)
	if detail.Excluded.Interrupted != 2 || detail.Excluded.Open != 2 {
		t.Fatalf("excluded = %+v", detail.Excluded)
	}
}

func TestEmptyWindowsKeepExplicitUnknowns(t *testing.T) {
	detail := Build("acme", nil, 10*testHour, 10*testHour, nil)
	if detail.Avg72.Levels == nil || detail.Today.Series == nil || detail.Today.Levels == nil {
		t.Fatal("empty collections must be [] not null")
	}
	if detail.Avg72.Summary.BusyMS != 0 || detail.Avg72.Summary.AvgConcurrency != nil ||
		detail.Avg72.Summary.TotalTPS != nil || detail.Avg72.Summary.LineTPS != nil {
		t.Fatalf("summary = %+v", detail.Avg72.Summary)
	}
	if detail.Verdict.Kind != VerdictSingle || detail.Verdict.Best != nil || detail.Verdict.BestTotalTPS != nil {
		t.Fatalf("verdict = %+v", detail.Verdict)
	}
	if len(detail.Today.Series) != 0 {
		t.Fatalf("zero-length day series = %+v", detail.Today.Series)
	}
}
