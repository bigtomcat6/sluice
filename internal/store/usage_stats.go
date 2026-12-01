package store

import (
	"encoding/json"
	"math"
)

// usageStatsVersion versions the persisted parent/unit base counters. A bump
// means old day-cache and fact payloads must not be projected with the current
// meaning; the reader refuses an unknown version instead of guessing.
const usageStatsVersion = 1

// usageFactBucketMS is the durable UTC aggregation interval. A request belongs
// to the bucket containing its admission time, never its completion time.
const usageFactBucketMS = int64(30 * 60 * 1000)

func usageFactBucketStart(at int64) int64 {
	if at < 0 {
		return -((-at + usageFactBucketMS - 1) / usageFactBucketMS * usageFactBucketMS)
	}
	return at / usageFactBucketMS * usageFactBucketMS
}

// usageTokenFact is the exact, unweighted base token contribution of one unit.
// Sums stay integers in durable facts; a weighted query multiplies them by a
// fraction of a 30-minute UTC bucket and keeps the fraction until projection.
type usageTokenFact struct {
	Sum       int64 `json:"sum"`
	Known     int64 `json:"known"`
	Candidate int64 `json:"candidate"`
	Unknown   int64 `json:"unknown"`
	Overflow  bool  `json:"overflow,omitempty"`
}

// usageParentFact is the logical-request contribution of one archived parent
// group: result counts, the retry decision made from the complete unit set and
// the logical wall interval. It never depends on provider/model filters.
type usageParentFact struct {
	Logical     int64 `json:"logical"`
	Completed   int64 `json:"completed"`
	Failed      int64 `json:"failed"`
	Cancelled   int64 `json:"cancelled"`
	Interrupted int64 `json:"interrupted"`
	Inflight    int64 `json:"inflight"`

	RetryCandidate int64 `json:"retry_candidate"`
	RetryDecided   int64 `json:"retry_decided"`
	RetrySucceeded int64 `json:"retry_succeeded"`
	RetryUnknown   int64 `json:"retry_unknown"`

	ElapsedCandidate int64 `json:"elapsed_candidate"`
	ElapsedKnown     int64 `json:"elapsed_known"`
	ElapsedSum       int64 `json:"elapsed_sum"`
	ElapsedUnknown   int64 `json:"elapsed_unknown"`
	ElapsedOverflow  bool  `json:"elapsed_overflow,omitempty"`
}

// usageUnitFact is the dispatch, attempt, token and performance contribution of
// one provider/model unit. Qualification is decided once when the fact is
// created so a later weighted merge cannot turn an unknown into a zero.
type usageUnitFact struct {
	DispatchCandidates int64 `json:"dispatch_candidates"`
	DispatchConfirmed  int64 `json:"dispatch_confirmed"`
	DispatchFalse      int64 `json:"dispatch_false"`
	DispatchUnknown    int64 `json:"dispatch_unknown"`

	AttemptCandidates    int64 `json:"attempt_candidates"`
	AttemptFailed        int64 `json:"attempt_failed"`
	AttemptCancelled     int64 `json:"attempt_cancelled"`
	AttemptInterrupted   int64 `json:"attempt_interrupted"`
	PerformanceCandidate int64 `json:"performance_candidates"`

	Input              usageTokenFact `json:"input"`
	Output             usageTokenFact `json:"output"`
	Cached             usageTokenFact `json:"cached"`
	BothKnown          int64          `json:"both_known"`
	KnownTokensUnknown int64          `json:"known_tokens_unknown"`

	CachePairs    int64 `json:"cache_pairs"`
	CachePrompt   int64 `json:"cache_prompt_sum"`
	CacheCached   int64 `json:"cache_cached_sum"`
	CacheUnknown  int64 `json:"cache_unknown"`
	CacheOverflow bool  `json:"cache_overflow,omitempty"`

	TTFTKnown    int64 `json:"ttft_known"`
	TTFTSum      int64 `json:"ttft_sum"`
	TTFTUnknown  int64 `json:"ttft_unknown"`
	TTFTOverflow bool  `json:"ttft_overflow,omitempty"`

	ThroughputKnown      int64 `json:"throughput_known"`
	ThroughputOutput     int64 `json:"throughput_output"`
	ThroughputGeneration int64 `json:"throughput_generation"`
	ThroughputUnknown    int64 `json:"throughput_unknown"`
	ThroughputOverflow   bool  `json:"throughput_overflow,omitempty"`

	AnswerKnown      int64 `json:"answer_known"`
	AnswerOutput     int64 `json:"answer_output"`
	AnswerGeneration int64 `json:"answer_generation"`
	AnswerUnknown    int64 `json:"answer_unknown"`
	AnswerOverflow   bool  `json:"answer_overflow,omitempty"`
}

// usageFactGroup is one archived UTC group. Its identity is the same logical
// parent shape the legacy calendar used: endpoint, parent result and the
// complete ordered provider/model unit list.
type usageFactGroup struct {
	BucketStartMS int64
	EndpointID    string
	Status        string
	ErrorCode     *string
	SessionHash   string
	Parent        usageParentFact
	Units         []usageFactUnit
}

type usageFactUnit struct {
	Provider *string
	Model    *string
	Fact     usageUnitFact
}

// usageFactEntry is one input to a merged history read. A fact entry covers a
// whole UTC half-hour bucket; a detail entry is one exact request at
// StartedAtMS. The two sets are mutually exclusive by construction.
// Fingerprint is the durable group identity inside that bucket. A bucket that
// intersects two local days is present in both day payloads, so a merged read
// uses this identity to count the immutable fact only once.
type usageFactEntry struct {
	BucketStartMS int64  // non-zero only for archived facts
	StartedAtMS   int64  // non-zero only for retained detail
	Fingerprint   string `json:",omitempty"`
	EndpointID    string
	Status        string
	ErrorCode     *string
	SessionHash   string
	Parent        usageParentFact
	Units         []usageFactUnit
}

func (e usageFactEntry) interval() (int64, int64) {
	if e.BucketStartMS > 0 {
		return e.BucketStartMS, e.BucketStartMS + usageFactBucketMS
	}
	return e.StartedAtMS, e.StartedAtMS + 1
}

func (e usageFactEntry) archived() bool { return e.BucketStartMS > 0 }

// usageFactEntriesFromParent projects one retained request and its already
// resolved units. all supplies the complete unit list for the retry decision;
// matching is the filter-selected subset that contributes unit statistics.
func usageFactEntriesFromParent(r TurnRequestRecord, matching, all []usageUnit) (usageFactEntry, error) {
	if !validHotField("status", r.Status) {
		return usageFactEntry{}, storeErr(CodeSchemaMalformed, "usage parent status invalid")
	}
	entry := usageFactEntry{
		StartedAtMS: r.StartedAtMS, EndpointID: r.EndpointID, Status: r.Status,
		ErrorCode: r.ErrorCode, SessionHash: r.SessionHash,
	}
	p := &entry.Parent
	usageAddCount(&p.Logical, 1)
	switch r.Status {
	case "completed":
		usageAddCount(&p.Completed, 1)
	case "failed":
		usageAddCount(&p.Failed, 1)
	case "cancelled":
		usageAddCount(&p.Cancelled, 1)
	case "interrupted":
		usageAddCount(&p.Interrupted, 1)
	case "inflight":
		usageAddCount(&p.Inflight, 1)
	}
	if r.Status == "completed" {
		usageAddCount(&p.RetryCandidate, 1)
		confirmed, _, unknown := usageDispatchCounts(all)
		dispatchTotal, safe := usageCheckedAdd(confirmed, unknown)
		switch {
		case confirmed >= 2:
			usageAddCount(&p.RetryDecided, 1)
			usageAddCount(&p.RetrySucceeded, 1)
		case safe && dispatchTotal < 2:
			usageAddCount(&p.RetryDecided, 1)
		default:
			usageAddCount(&p.RetryUnknown, 1)
		}
	}
	if r.Status != "inflight" {
		usageAddCount(&p.ElapsedCandidate, 1)
		if elapsed, ok := usageLogicalElapsedValue(r); ok {
			usageAddCount(&p.ElapsedKnown, 1)
			if !p.ElapsedOverflow {
				if sum, safe := usageCheckedAdd(p.ElapsedSum, elapsed); safe {
					p.ElapsedSum = sum
				} else {
					p.ElapsedOverflow = true
				}
			}
		} else {
			usageAddCount(&p.ElapsedUnknown, 1)
		}
	}
	entry.Units = make([]usageFactUnit, 0, len(matching))
	for _, unit := range matching {
		fact, err := usageUnitFactFrom(unit)
		if err != nil {
			return usageFactEntry{}, err
		}
		entry.Units = append(entry.Units, usageFactUnit{
			Provider: unit.View.Provider, Model: unit.View.Model, Fact: fact,
		})
	}
	return entry, nil
}

func usageUnitFactFrom(unit usageUnit) (usageUnitFact, error) {
	if !validHotField("status", unit.Status) {
		return usageUnitFact{}, storeErr(CodeSchemaMalformed, "usage unit status invalid")
	}
	var f usageUnitFact
	usageAddCount(&f.DispatchCandidates, 1)
	dispatch := unit.View.DispatchStarted
	switch {
	case dispatch == nil:
		usageAddCount(&f.DispatchUnknown, 1)
	case !*dispatch:
		usageAddCount(&f.DispatchFalse, 1)
	default:
		usageAddCount(&f.DispatchConfirmed, 1)
		usageAddCount(&f.AttemptCandidates, 1)
		switch unit.Status {
		case "failed":
			usageAddCount(&f.AttemptFailed, 1)
		case "cancelled":
			usageAddCount(&f.AttemptCancelled, 1)
		case "interrupted":
			usageAddCount(&f.AttemptInterrupted, 1)
		}
	}
	if dispatch != nil && *dispatch && unit.Status != "inflight" {
		usageAddCount(&f.PerformanceCandidate, 1)
		ttftQualified, throughputQualified, answerQualified := false, false, false
		if unit.FinishedAtMS != nil {
			ttft, ttftOK := usageSafeNonNegative(unit.TTFTMS)
			duration, durationOK := usageSafeNonNegative(unit.DurationMS)
			if ttftOK && durationOK && ttft <= duration {
				ttftQualified = true
				usageAddCount(&f.TTFTKnown, 1)
				if !f.TTFTOverflow {
					if sum, ok := usageCheckedAdd(f.TTFTSum, ttft); ok {
						f.TTFTSum = sum
					} else {
						f.TTFTOverflow = true
					}
				}
			}
			if unit.Status == "completed" && unit.Usage.State != nil && *unit.Usage.State == "complete" {
				output, outputOK := usageSafeNonNegative(unit.Usage.OutputTokens)
				if outputOK && output > 0 && ttftOK && durationOK && duration >= ttft && duration-ttft >= 200 {
					throughputQualified = true
					usageAddCount(&f.ThroughputKnown, 1)
					if !f.ThroughputOverflow {
						nextOutput, outputSafe := usageCheckedAdd(f.ThroughputOutput, output)
						nextGeneration, generationSafe := usageCheckedAdd(f.ThroughputGeneration, duration-ttft)
						if outputSafe && generationSafe {
							f.ThroughputOutput, f.ThroughputGeneration = nextOutput, nextGeneration
						} else {
							f.ThroughputOverflow = true
						}
					}
				}
				reasoning, reasoningOK := usageSafeNonNegative(unit.Usage.ReasoningTokens)
				answer, answerOK := usageSafeNonNegative(unit.AnswerGenerationMS)
				if outputOK && reasoningOK && reasoning <= output && output-reasoning > 0 && answerOK && answer >= 200 {
					answerQualified = true
					usageAddCount(&f.AnswerKnown, 1)
					if !f.AnswerOverflow {
						nextOutput, outputSafe := usageCheckedAdd(f.AnswerOutput, output-reasoning)
						nextGeneration, generationSafe := usageCheckedAdd(f.AnswerGeneration, answer)
						if outputSafe && generationSafe {
							f.AnswerOutput, f.AnswerGeneration = nextOutput, nextGeneration
						} else {
							f.AnswerOverflow = true
						}
					}
				}
			}
		}
		if !ttftQualified {
			usageAddCount(&f.TTFTUnknown, 1)
		}
		if !throughputQualified {
			usageAddCount(&f.ThroughputUnknown, 1)
		}
		if !answerQualified {
			usageAddCount(&f.AnswerUnknown, 1)
		}
	}
	// Token candidates include unknown dispatch (legacy rows carry no
	// observation) and exclude an explicit false dispatch.
	if dispatch != nil && !*dispatch {
		return f, nil
	}
	usageAddCount(&f.Input.Candidate, 1)
	usageAddCount(&f.Output.Candidate, 1)
	usageAddCount(&f.Cached.Candidate, 1)
	prompt, promptOK := usageSafeNonNegative(unit.Usage.PromptTokens)
	if promptOK {
		usageAddCount(&f.Input.Known, 1)
		usageTokenFactAdd(&f.Input, prompt)
	} else {
		usageAddCount(&f.Input.Unknown, 1)
	}
	output, outputOK := usageSafeNonNegative(unit.Usage.OutputTokens)
	if outputOK {
		usageAddCount(&f.Output.Known, 1)
		usageTokenFactAdd(&f.Output, output)
	} else {
		usageAddCount(&f.Output.Unknown, 1)
	}
	cached, cachedOK := usageSafeNonNegative(unit.Usage.CachedTokens)
	if cachedOK {
		usageAddCount(&f.Cached.Known, 1)
		usageTokenFactAdd(&f.Cached, cached)
	} else {
		usageAddCount(&f.Cached.Unknown, 1)
	}
	if promptOK && outputOK {
		usageAddCount(&f.BothKnown, 1)
	} else {
		usageAddCount(&f.KnownTokensUnknown, 1)
	}
	if promptOK && cachedOK && cached <= prompt {
		usageAddCount(&f.CachePairs, 1)
		if !f.CacheOverflow {
			nextPrompt, promptSafe := usageCheckedAdd(f.CachePrompt, prompt)
			nextCached, cachedSafe := usageCheckedAdd(f.CacheCached, cached)
			if promptSafe && cachedSafe {
				f.CachePrompt, f.CacheCached = nextPrompt, nextCached
			} else {
				f.CacheOverflow = true
			}
		}
	} else {
		usageAddCount(&f.CacheUnknown, 1)
	}
	return f, nil
}

func usageTokenFactAdd(t *usageTokenFact, value int64) {
	if t.Overflow {
		return
	}
	if sum, ok := usageCheckedAdd(t.Sum, value); ok {
		t.Sum = sum
	} else {
		t.Overflow = true
	}
}

// usageTokenFactMerge folds other into t with overflow preserved.
func usageTokenFactMerge(t *usageTokenFact, other usageTokenFact) {
	mergeCount(&t.Known, other.Known)
	mergeCount(&t.Candidate, other.Candidate)
	mergeCount(&t.Unknown, other.Unknown)
	if other.Overflow {
		t.Overflow = true
	}
	if !t.Overflow {
		if sum, ok := usageCheckedAdd(t.Sum, other.Sum); ok {
			t.Sum = sum
		} else {
			t.Overflow = true
		}
	} else {
		t.Sum = 0
	}
}

func usageParentFactMerge(t *usageParentFact, other usageParentFact) {
	for _, pair := range []struct {
		dst *int64
		src int64
	}{
		{&t.Logical, other.Logical}, {&t.Completed, other.Completed}, {&t.Failed, other.Failed},
		{&t.Cancelled, other.Cancelled}, {&t.Interrupted, other.Interrupted}, {&t.Inflight, other.Inflight},
		{&t.RetryCandidate, other.RetryCandidate}, {&t.RetryDecided, other.RetryDecided},
		{&t.RetrySucceeded, other.RetrySucceeded}, {&t.RetryUnknown, other.RetryUnknown},
		{&t.ElapsedCandidate, other.ElapsedCandidate}, {&t.ElapsedKnown, other.ElapsedKnown},
		{&t.ElapsedUnknown, other.ElapsedUnknown},
	} {
		mergeCount(pair.dst, pair.src)
	}
	if other.ElapsedOverflow {
		t.ElapsedOverflow = true
	}
	if !t.ElapsedOverflow {
		if sum, ok := usageCheckedAdd(t.ElapsedSum, other.ElapsedSum); ok {
			t.ElapsedSum = sum
		} else {
			t.ElapsedOverflow = true
		}
	} else {
		t.ElapsedSum = 0
	}
}

func usageUnitFactMerge(t *usageUnitFact, other usageUnitFact) {
	for _, pair := range []struct {
		dst *int64
		src int64
	}{
		{&t.DispatchCandidates, other.DispatchCandidates}, {&t.DispatchConfirmed, other.DispatchConfirmed},
		{&t.DispatchFalse, other.DispatchFalse}, {&t.DispatchUnknown, other.DispatchUnknown},
		{&t.AttemptCandidates, other.AttemptCandidates}, {&t.AttemptFailed, other.AttemptFailed},
		{&t.AttemptCancelled, other.AttemptCancelled}, {&t.AttemptInterrupted, other.AttemptInterrupted},
		{&t.PerformanceCandidate, other.PerformanceCandidate},
		{&t.BothKnown, other.BothKnown}, {&t.KnownTokensUnknown, other.KnownTokensUnknown},
		{&t.CachePairs, other.CachePairs}, {&t.CachePrompt, other.CachePrompt},
		{&t.CacheCached, other.CacheCached}, {&t.CacheUnknown, other.CacheUnknown},
		{&t.TTFTKnown, other.TTFTKnown}, {&t.TTFTSum, other.TTFTSum}, {&t.TTFTUnknown, other.TTFTUnknown},
		{&t.ThroughputKnown, other.ThroughputKnown}, {&t.ThroughputOutput, other.ThroughputOutput},
		{&t.ThroughputGeneration, other.ThroughputGeneration}, {&t.ThroughputUnknown, other.ThroughputUnknown},
		{&t.AnswerKnown, other.AnswerKnown}, {&t.AnswerOutput, other.AnswerOutput},
		{&t.AnswerGeneration, other.AnswerGeneration}, {&t.AnswerUnknown, other.AnswerUnknown},
	} {
		mergeCount(pair.dst, pair.src)
	}
	usageTokenFactMerge(&t.Input, other.Input)
	usageTokenFactMerge(&t.Output, other.Output)
	usageTokenFactMerge(&t.Cached, other.Cached)
	t.CacheOverflow = t.CacheOverflow || other.CacheOverflow
	t.TTFTOverflow = t.TTFTOverflow || other.TTFTOverflow
	t.ThroughputOverflow = t.ThroughputOverflow || other.ThroughputOverflow
	t.AnswerOverflow = t.AnswerOverflow || other.AnswerOverflow
}

// mergeCount keeps counters monotonic and fails the operation instead of
// wrapping when a durable fact would exceed the JavaScript-safe bound.
func mergeCount(dst *int64, src int64) {
	if src <= 0 {
		return
	}
	if *dst > math.MaxInt64-src {
		*dst = math.MaxInt64
		return
	}
	*dst += src
}

func decodeUsageParentFact(raw string) (usageParentFact, error) {
	var p usageParentFact
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return p, storeErr(CodeSchemaMalformed, "usage parent stats unreadable")
	}
	if !validUsageParentFact(p) {
		return p, storeErr(CodeSchemaMalformed, "usage parent stats invalid")
	}
	return p, nil
}

func decodeUsageUnitFact(raw string) (usageUnitFact, error) {
	var u usageUnitFact
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		return u, storeErr(CodeSchemaMalformed, "usage unit stats unreadable")
	}
	if !validUsageUnitFact(u) {
		return u, storeErr(CodeSchemaMalformed, "usage unit stats invalid")
	}
	return u, nil
}

func validUsageParentFact(p usageParentFact) bool {
	nonNegative := p.Logical >= 0 && p.Completed >= 0 && p.Failed >= 0 && p.Cancelled >= 0 &&
		p.Interrupted >= 0 && p.Inflight >= 0 && p.RetryCandidate >= 0 && p.RetryDecided >= 0 &&
		p.RetrySucceeded >= 0 && p.RetryUnknown >= 0 && p.ElapsedCandidate >= 0 && p.ElapsedKnown >= 0 &&
		p.ElapsedSum >= 0 && p.ElapsedUnknown >= 0
	return nonNegative && p.Logical <= maxUsageSafeInteger && p.Completed+p.Failed+p.Cancelled+p.Interrupted+p.Inflight <= p.Logical
}

func validUsageUnitFact(u usageUnitFact) bool {
	return u.DispatchCandidates >= 0 && u.AttemptCandidates >= 0 && u.PerformanceCandidate >= 0 &&
		validUsageTokenFact(u.Input) && validUsageTokenFact(u.Output) && validUsageTokenFact(u.Cached)
}

func validUsageTokenFact(t usageTokenFact) bool {
	return t.Sum >= 0 && t.Known >= 0 && t.Candidate >= 0 && t.Unknown >= 0 && t.Known <= t.Candidate && t.Unknown <= t.Candidate
}
