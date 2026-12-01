// Package concurrency derives per-account concurrency/throughput curves from
// durable upstream attempt intervals. It is pure: the store supplies attempt
// facts and the caller owns every window boundary.
package concurrency

import (
	"sort"
	"time"
)

const (
	// WindowMS is the fixed 72-hour account-average window.
	WindowMS = int64(72 * time.Hour / time.Millisecond)
	// BucketMS is the fixed 30-minute today-series bucket.
	BucketMS = int64(30 * time.Minute / time.Millisecond)
	// LevelCap merges every concurrency at or above it into the final tier.
	LevelCap = 16

	// EnoughSampleMS is the minimum 72-hour tier duration used by a verdict.
	EnoughSampleMS = int64(10 * time.Minute / time.Millisecond)
	// BucketBusyMS is the minimum bucket busy time that may publish a value.
	BucketBusyMS = int64(60 * time.Second / time.Millisecond)
	// LineGenerationMS is the minimum generation time for a published line rate.
	LineGenerationMS = int64(30 * time.Second / time.Millisecond)
	// generationIntervalMS is the existing success/complete speed qualification.
	generationIntervalMS = int64(200)

	// maxSafeInteger mirrors internal/store.usage_metrics.go's JavaScript-safe
	// bound. A persisted count or timestamp above it cannot qualify a line.
	maxSafeInteger int64 = 1<<53 - 1

	// SaturationRatio marks a tier whose total throughput is effectively peak.
	SaturationRatio = 0.95
	// DropRatio separates a flat saturation plateau from a real drop.
	DropRatio = 0.9
	// LineFlatRatio keeps a scaling tier "flat" only while its line rate holds.
	LineFlatRatio = 0.85
)

// Verdict kinds are the closed control value set.
const (
	VerdictSingle         = "single"
	VerdictSaturatedDrop  = "saturated_drop"
	VerdictSaturatedFlat  = "saturated_flat"
	VerdictAtLimit        = "at_limit"
	VerdictScalingFlat    = "scaling_flat"
	VerdictScalingSlowing = "scaling_slowing"
)

// Attempt is the durable request_attempts evidence used here. A nil
// FinishedAtMS is an open interval; recovered_at_ms is deliberately never a
// substitute because that would invent runtime a process restart did not run.
type Attempt struct {
	StartedAtMS  int64
	FinishedAtMS *int64
	Status       string
	OutputTokens *int64
	UsageState   *string
	TTFTMS       *int64
}

// Choice is one selectable account. The vendor is the same value the
// quota-value dropdown uses; the display name stays a GUI projection.
type Choice struct {
	Provider string `json:"provider"`
	Vendor   string `json:"vendor"`
}

type Window struct {
	FromMS int64 `json:"from_ms"`
	ToMS   int64 `json:"to_ms"`
}

type Level struct {
	Concurrency int      `json:"concurrency"`
	SampleMS    int64    `json:"sample_ms"`
	TotalTPS    float64  `json:"total_tps"`
	LineTPS     *float64 `json:"line_tps"`
	Enough      bool     `json:"enough"`
}

type Summary struct {
	BusyMS         int64    `json:"busy_ms"`
	AvgConcurrency *float64 `json:"avg_concurrency"`
	TotalTPS       *float64 `json:"total_tps"`
	LineTPS        *float64 `json:"line_tps"`
}

type Bucket struct {
	StartMS        int64    `json:"start_ms"`
	BusyMS         int64    `json:"busy_ms"`
	AvgConcurrency *float64 `json:"avg_concurrency"`
	TotalTPS       *float64 `json:"total_tps"`
	LineTPS        *float64 `json:"line_tps"`
}

type Levels struct {
	Levels  []Level `json:"levels"`
	Summary Summary `json:"summary"`
}

type Today struct {
	Levels  []Level  `json:"levels"`
	Summary Summary  `json:"summary"`
	Series  []Bucket `json:"series"`
}

type Verdict struct {
	Kind         string   `json:"kind"`
	Best         *int     `json:"best"`
	BestTotalTPS *float64 `json:"best_total_tps"`
}

type Excluded struct {
	Interrupted int `json:"interrupted"`
	Open        int `json:"open"`
}

type Detail struct {
	Provider         string   `json:"provider"`
	AsOfMS           int64    `json:"as_of_ms"`
	LimitConcurrency *int     `json:"limit_concurrency"`
	Window           Window   `json:"window"`
	Day              Window   `json:"day"`
	Avg72            Levels   `json:"avg72"`
	Today            Today    `json:"today"`
	Verdict          Verdict  `json:"verdict"`
	Excluded         Excluded `json:"excluded"`
}

type accumulator struct {
	sampleMS, concMS, genLineMS int64
	tokens                      float64
}

func (a *accumulator) add(dt int64, concurrency, generation int, rate float64) {
	if dt <= 0 || concurrency <= 0 {
		return
	}
	a.sampleMS += dt
	a.concMS += int64(concurrency) * dt
	a.genLineMS += int64(generation) * dt
	// rate is tokens/second and dt is milliseconds.
	a.tokens += rate * float64(dt) / 1000
}

func (a *accumulator) summary() Summary {
	out := Summary{BusyMS: a.sampleMS}
	if a.sampleMS > 0 {
		out.AvgConcurrency = floatPtr(float64(a.concMS) / float64(a.sampleMS))
		out.TotalTPS = floatPtr(float64(a.tokens) * 1000 / float64(a.sampleMS))
	}
	if a.genLineMS >= LineGenerationMS {
		out.LineTPS = floatPtr(float64(a.tokens) * 1000 / float64(a.genLineMS))
	}
	return out
}

func (a *accumulator) levels() []Level {
	out := make([]Level, 0, LevelCap)
	if a.sampleMS <= 0 {
		return out
	}
	level := Level{
		SampleMS: a.sampleMS,
		TotalTPS: float64(a.tokens) * 1000 / float64(a.sampleMS),
		Enough:   a.sampleMS >= EnoughSampleMS,
	}
	if a.genLineMS >= LineGenerationMS {
		level.LineTPS = floatPtr(float64(a.tokens) * 1000 / float64(a.genLineMS))
	}
	return []Level{level}
}

// Build computes both windows for one provider. All four boundaries are
// explicit milliseconds so the caller can keep validation and the read on one
// observed clock.
func Build(provider string, attempts []Attempt, nowMS, dayStartMS int64, limitConcurrency *int) Detail {
	windowFrom := nowMS - WindowMS
	detail := Detail{
		Provider:         provider,
		AsOfMS:           nowMS,
		LimitConcurrency: limitConcurrency,
		Window:           Window{FromMS: windowFrom, ToMS: nowMS},
		Day:              Window{FromMS: dayStartMS, ToMS: nowMS},
		Avg72:            Levels{Levels: []Level{}, Summary: Summary{}},
		Today:            Today{Levels: []Level{}, Summary: Summary{}, Series: []Bucket{}},
		Verdict:          Verdict{Kind: VerdictSingle},
	}
	detail.Excluded.Interrupted, detail.Excluded.Open = excludedCounts(attempts, windowFrom, nowMS)

	windowLevels := scanLevels(attempts, windowFrom, nowMS)
	detail.Avg72 = windowLevels

	todayLevels, series := scanToday(attempts, dayStartMS, nowMS)
	detail.Today = Today{Levels: todayLevels.Levels, Summary: todayLevels.Summary, Series: series}
	detail.Verdict = verdictOf(detail.Avg72.Levels, limitConcurrency)
	return detail
}

func excludedCounts(attempts []Attempt, fromMS, toMS int64) (interrupted, open int) {
	for _, attempt := range attempts {
		if attempt.StartedAtMS > toMS {
			continue
		}
		if attempt.Status == "interrupted" {
			if attempt.FinishedAtMS == nil || *attempt.FinishedAtMS > fromMS {
				interrupted++
			}
		}
		// The two predicates are independent: a recovery-style row can be both
		// interrupted and still open, and each exclusion is counted once.
		if attempt.FinishedAtMS == nil {
			open++
		}
	}
	return interrupted, open
}

func scanLevels(attempts []Attempt, fromMS, toMS int64) Levels {
	accs := make(map[int]*accumulator, LevelCap)
	scan(attempts, fromMS, toMS, func(start, end int64, concurrency, generation int, rate float64) {
		level := concurrency
		if level > LevelCap {
			level = LevelCap
		}
		acc := accs[level]
		if acc == nil {
			acc = &accumulator{}
			accs[level] = acc
		}
		acc.add(end-start, concurrency, generation, rate)
	})
	keys := make([]int, 0, len(accs))
	for key := range accs {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	out := Levels{Levels: make([]Level, 0, len(keys)), Summary: Summary{}}
	var total accumulator
	for _, key := range keys {
		acc := accs[key]
		levels := acc.levels()
		if len(levels) == 0 {
			continue
		}
		level := levels[0]
		level.Concurrency = key
		out.Levels = append(out.Levels, level)
		total.sampleMS += acc.sampleMS
		total.concMS += acc.concMS
		total.genLineMS += acc.genLineMS
		total.tokens += acc.tokens
	}
	out.Summary = total.summary()
	return out
}

func scanToday(attempts []Attempt, fromMS, toMS int64) (Levels, []Bucket) {
	series := []Bucket{}
	levels := Levels{Levels: []Level{}, Summary: Summary{}}
	if toMS <= fromMS {
		return levels, series
	}
	bucketCount := int((toMS - fromMS + BucketMS - 1) / BucketMS)
	buckets := make([]accumulator, bucketCount)
	accs := make(map[int]*accumulator, LevelCap)
	var total accumulator
	scan(attempts, fromMS, toMS, func(start, end int64, concurrency, generation int, rate float64) {
		level := concurrency
		if level > LevelCap {
			level = LevelCap
		}
		acc := accs[level]
		if acc == nil {
			acc = &accumulator{}
			accs[level] = acc
		}
		dt := end - start
		acc.add(dt, concurrency, generation, rate)
		total.add(dt, concurrency, generation, rate)
		// A segment may span bucket boundaries; every raw bucket keeps its own
		// c >= 1 totals so a later summary can still weight a suppressed one.
		for cursor := start; cursor < end; {
			index := int((cursor - fromMS) / BucketMS)
			if index < 0 || index >= len(buckets) {
				break
			}
			bucketEnd := fromMS + int64(index+1)*BucketMS
			if bucketEnd > end {
				bucketEnd = end
			}
			buckets[index].add(bucketEnd-cursor, concurrency, generation, rate)
			cursor = bucketEnd
		}
	})
	keys := make([]int, 0, len(accs))
	for key := range accs {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	for _, key := range keys {
		levelAcc := accs[key]
		levelValues := levelAcc.levels()
		if len(levelValues) == 0 {
			continue
		}
		level := levelValues[0]
		level.Concurrency = key
		levels.Levels = append(levels.Levels, level)
	}
	levels.Summary = total.summary()
	series = make([]Bucket, len(buckets))
	for index := range buckets {
		bucket := Bucket{StartMS: fromMS + int64(index)*BucketMS}
		acc := &buckets[index]
		bucket.BusyMS = acc.sampleMS
		if acc.sampleMS >= BucketBusyMS {
			bucket.AvgConcurrency = floatPtr(float64(acc.concMS) / float64(acc.sampleMS))
			bucket.TotalTPS = floatPtr(float64(acc.tokens) * 1000 / float64(acc.sampleMS))
			if acc.genLineMS >= LineGenerationMS {
				bucket.LineTPS = floatPtr(float64(acc.tokens) * 1000 / float64(acc.genLineMS))
			}
		}
		series[index] = bucket
	}
	return levels, series
}

func verdictOf(levels []Level, limitConcurrency *int) Verdict {
	enough := make([]Level, 0, len(levels))
	for _, level := range levels {
		if level.Enough {
			enough = append(enough, level)
		}
	}
	if len(enough) < 2 {
		return Verdict{Kind: VerdictSingle}
	}
	peak := enough[0].TotalTPS
	for _, level := range enough[1:] {
		if level.TotalTPS > peak {
			peak = level.TotalTPS
		}
	}
	knee := enough[0]
	for _, level := range enough {
		if level.TotalTPS >= SaturationRatio*peak {
			knee = level
			break
		}
	}
	first, last := enough[0], enough[len(enough)-1]
	if knee.Concurrency < last.Concurrency {
		kind := VerdictSaturatedFlat
		if last.TotalTPS < DropRatio*peak {
			kind = VerdictSaturatedDrop
		}
		return Verdict{Kind: kind, Best: intPtr(knee.Concurrency), BestTotalTPS: floatPtr(knee.TotalTPS)}
	}
	if limitConcurrency != nil && last.Concurrency >= *limitConcurrency {
		return Verdict{Kind: VerdictAtLimit, Best: intPtr(last.Concurrency), BestTotalTPS: floatPtr(last.TotalTPS)}
	}
	// A tier with enough busy time but a suppressed endpoint line rate has no
	// honest scaling comparison; publish the specified slowing fallback rather
	// than treating the missing denominator as zero.
	if first.LineTPS == nil || last.LineTPS == nil || *last.LineTPS < LineFlatRatio**first.LineTPS {
		return Verdict{Kind: VerdictScalingSlowing, Best: intPtr(last.Concurrency), BestTotalTPS: floatPtr(last.TotalTPS)}
	}
	return Verdict{Kind: VerdictScalingFlat, Best: intPtr(last.Concurrency), BestTotalTPS: floatPtr(last.TotalTPS)}
}

type scanEvent struct {
	at          int64
	concurrency int
	generation  int
	rateDelta   float64
}

// scan walks only maximal segments where the active attempt set is unchanged.
// It clips every interval before the walk, so a segment never crosses a window.
func scan(attempts []Attempt, fromMS, toMS int64, visit func(start, end int64, concurrency, generation int, rate float64)) {
	if toMS <= fromMS {
		return
	}
	events := make([]scanEvent, 0, len(attempts)*2)
	for _, attempt := range attempts {
		if attempt.Status == "interrupted" || attempt.FinishedAtMS == nil {
			continue
		}
		finished := *attempt.FinishedAtMS
		if finished <= attempt.StartedAtMS {
			continue
		}
		start, end := attempt.StartedAtMS, finished
		if start < fromMS {
			start = fromMS
		}
		if end > toMS {
			end = toMS
		}
		if start >= end {
			continue
		}
		events = append(events,
			scanEvent{at: start, concurrency: 1},
			scanEvent{at: end, concurrency: -1},
		)
		if generationStart, rate, ok := generationOf(attempt); ok {
			generationStart, generationEnd := generationStart, finished
			if generationStart < fromMS {
				generationStart = fromMS
			}
			if generationEnd > toMS {
				generationEnd = toMS
			}
			if generationStart < generationEnd {
				events = append(events,
					scanEvent{at: generationStart, generation: 1, rateDelta: rate},
					scanEvent{at: generationEnd, generation: -1, rateDelta: -rate},
				)
			}
		}
	}
	if len(events) == 0 {
		return
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at < events[j].at })
	concurrency, generation := 0, 0
	rate := 0.0
	last := fromMS
	for index := 0; index < len(events); {
		at := events[index].at
		if at > last && concurrency > 0 {
			if generation == 0 {
				rate = 0
			}
			visit(last, at, concurrency, generation, rate)
		}
		for index < len(events) && events[index].at == at {
			event := events[index]
			concurrency += event.concurrency
			generation += event.generation
			rate += event.rateDelta
			index++
		}
		last = at
	}
}

// generationOf reuses the existing "速度" success/complete qualification,
// including its JavaScript-safe count and duration bounds: a persisted positive
// token count above that bound is not a trustworthy rate. The returned start is
// the first generated token; recovered_at_ms is never used.
func generationOf(attempt Attempt) (int64, float64, bool) {
	if attempt.Status != "completed" || attempt.FinishedAtMS == nil ||
		attempt.OutputTokens == nil || attempt.UsageState == nil || *attempt.UsageState != "complete" || attempt.TTFTMS == nil {
		return 0, 0, false
	}
	finished, ttft, output := *attempt.FinishedAtMS, *attempt.TTFTMS, *attempt.OutputTokens
	if attempt.StartedAtMS < 0 || attempt.StartedAtMS > maxSafeInteger || finished < 0 || finished > maxSafeInteger ||
		ttft < 0 || ttft > maxSafeInteger || output <= 0 || output > maxSafeInteger || finished <= attempt.StartedAtMS {
		return 0, 0, false
	}
	duration := finished - attempt.StartedAtMS
	if ttft > duration || duration-ttft < generationIntervalMS {
		return 0, 0, false
	}
	generationMS := duration - ttft
	return attempt.StartedAtMS + ttft, float64(output) * 1000 / float64(generationMS), true
}

func floatPtr(value float64) *float64 { return &value }
func intPtr(value int) *int           { return &value }
