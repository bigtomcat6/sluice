package store

import "math"

const maxUsageSafeInteger int64 = 1<<53 - 1

type usageUnit struct {
	View               UsageUnitView
	Status             string
	FinishedAtMS       *int64
	DurationMS, TTFTMS *int64
	// AnswerGenerationMS is the relay-frozen delivery window. NULL means the
	// stream/count certification failed; token counts never stand in for it.
	AnswerGenerationMS *int64
	Usage              CompletionUsage
}

type usageTokenTotal struct {
	known, candidate, unknown int64
	sum                       int64
	overflow                  bool
}

func (t *usageTokenTotal) add(value int64) {
	if t.overflow {
		return
	}
	sum, ok := usageCheckedAdd(t.sum, value)
	if !ok {
		t.overflow = true
		return
	}
	t.sum = sum
}

type usageAccumulator struct {
	logical, completed, failed, cancelled, interrupted, inflight           int64
	retryCandidate, retryDecided, retrySucceeded, retryUnknown             int64
	dispatchCandidates, dispatchConfirmed, dispatchFalse, dispatchUnknown  int64
	attemptCandidates, attemptFailed, attemptCancelled, attemptInterrupted int64
	input, output, cached                                                  usageTokenTotal
	bothKnown, knownTokensUnknown                                          int64
	cachePairs, cachePromptSum, cacheCachedSum                             int64
	cacheUnknown                                                           int64
	cacheOverflow                                                          bool
	logicalElapsedCandidate, logicalElapsedKnown, logicalElapsedSum        int64
	logicalElapsedUnknown                                                  int64
	logicalElapsedOverflow                                                 bool
	performanceCandidate, ttftKnown, ttftSum                               int64
	ttftUnknown                                                            int64
	ttftOverflow                                                           bool
	throughputKnown, throughputOutput, throughputGeneration                int64
	throughputUnknown                                                      int64
	throughputOverflow                                                     bool
	answerKnown, answerOutput, answerGeneration                            int64
	answerUnknown                                                          int64
	answerOverflow                                                         bool
}

// addParent folds one logical parent and its already-resolved units. matching is
// the unit subset selected by the request filters; all is the complete parent
// unit set used only for the logical retry result.
func (a *usageAccumulator) addParent(r TurnRequestRecord, matching []usageUnit, all []usageUnit) error {
	if !validHotField("status", r.Status) {
		return storeErr(CodeSchemaMalformed, "usage parent status invalid")
	}
	usageAddCount(&a.logical, 1)
	switch r.Status {
	case "completed":
		usageAddCount(&a.completed, 1)
	case "failed":
		usageAddCount(&a.failed, 1)
	case "cancelled":
		usageAddCount(&a.cancelled, 1)
	case "interrupted":
		usageAddCount(&a.interrupted, 1)
	case "inflight":
		usageAddCount(&a.inflight, 1)
	}

	if r.Status == "completed" {
		usageAddCount(&a.retryCandidate, 1)
		confirmed, _, unknown := usageDispatchCounts(all)
		dispatchTotal, dispatchTotalSafe := usageCheckedAdd(confirmed, unknown)
		switch {
		case confirmed >= 2:
			usageAddCount(&a.retryDecided, 1)
			usageAddCount(&a.retrySucceeded, 1)
		case dispatchTotalSafe && dispatchTotal < 2:
			usageAddCount(&a.retryDecided, 1)
		default:
			usageAddCount(&a.retryUnknown, 1)
		}
	}

	if r.Status != "inflight" {
		usageAddCount(&a.logicalElapsedCandidate, 1)
		if elapsed, ok := usageLogicalElapsedValue(r); ok {
			if sum, safe := usageCheckedAdd(a.logicalElapsedSum, elapsed); safe {
				a.logicalElapsedSum = sum
				usageAddCount(&a.logicalElapsedKnown, 1)
			} else {
				a.logicalElapsedOverflow = true
				usageAddCount(&a.logicalElapsedKnown, 1)
			}
		} else {
			usageAddCount(&a.logicalElapsedUnknown, 1)
		}
	}

	for _, unit := range matching {
		if !validHotField("status", unit.Status) {
			return storeErr(CodeSchemaMalformed, "usage unit status invalid")
		}
		usageAddCount(&a.dispatchCandidates, 1)
		dispatch := unit.View.DispatchStarted
		if dispatch == nil {
			usageAddCount(&a.dispatchUnknown, 1)
			continue
		}
		if !*dispatch {
			usageAddCount(&a.dispatchFalse, 1)
			continue
		}
		usageAddCount(&a.dispatchConfirmed, 1)
		usageAddCount(&a.attemptCandidates, 1)
		switch unit.Status {
		case "failed":
			usageAddCount(&a.attemptFailed, 1)
		case "cancelled":
			usageAddCount(&a.attemptCancelled, 1)
		case "interrupted":
			usageAddCount(&a.attemptInterrupted, 1)
		}
		if unit.Status == "inflight" {
			continue
		}
		usageAddCount(&a.performanceCandidate, 1)
		ttftQualified := false
		throughputQualified := false
		answerQualified := false
		if unit.FinishedAtMS != nil {
			ttft, ttftOK := usageSafeNonNegative(unit.TTFTMS)
			duration, durationOK := usageSafeNonNegative(unit.DurationMS)
			if ttftOK && durationOK && ttft <= duration {
				ttftQualified = true
				usageAddCount(&a.ttftKnown, 1)
				if !a.ttftOverflow {
					if sum, ok := usageCheckedAdd(a.ttftSum, ttft); ok {
						a.ttftSum = sum
					} else {
						a.ttftOverflow = true
					}
				}
			}
			if unit.Status == "completed" && unit.Usage.State != nil && *unit.Usage.State == "complete" {
				output, outputOK := usageSafeNonNegative(unit.Usage.OutputTokens)
				ttft, ttftOK := usageSafeNonNegative(unit.TTFTMS)
				duration, durationOK := usageSafeNonNegative(unit.DurationMS)
				if outputOK && output > 0 && ttftOK && durationOK && duration >= ttft && duration-ttft >= 200 {
					throughputQualified = true
					usageAddCount(&a.throughputKnown, 1)
					if !a.throughputOverflow {
						nextOutput, outputSafe := usageCheckedAdd(a.throughputOutput, output)
						nextGeneration, generationSafe := usageCheckedAdd(a.throughputGeneration, duration-ttft)
						if outputSafe && generationSafe {
							a.throughputOutput, a.throughputGeneration = nextOutput, nextGeneration
						} else {
							a.throughputOverflow = true
						}
					}
				}
				// Answer throughput reuses the same success/complete candidate but
				// needs the relay-certified frozen window and a same-observation
				// reasoning pair. A missing window is never repaired from counts.
				reasoning, reasoningOK := usageSafeNonNegative(unit.Usage.ReasoningTokens)
				answer, answerOK := usageSafeNonNegative(unit.AnswerGenerationMS)
				if outputOK && reasoningOK && reasoning <= output && output-reasoning > 0 && answerOK && answer >= 200 {
					answerQualified = true
					usageAddCount(&a.answerKnown, 1)
					if !a.answerOverflow {
						nextOutput, outputSafe := usageCheckedAdd(a.answerOutput, output-reasoning)
						nextGeneration, generationSafe := usageCheckedAdd(a.answerGeneration, answer)
						if outputSafe && generationSafe {
							a.answerOutput, a.answerGeneration = nextOutput, nextGeneration
						} else {
							a.answerOverflow = true
						}
					}
				}
			}
		}
		if !ttftQualified {
			usageAddCount(&a.ttftUnknown, 1)
		}
		if !throughputQualified {
			usageAddCount(&a.throughputUnknown, 1)
		}
		if !answerQualified {
			usageAddCount(&a.answerUnknown, 1)
		}
	}

	for _, unit := range matching {
		if unit.View.DispatchStarted != nil && !*unit.View.DispatchStarted {
			continue
		}
		usageAddCount(&a.input.candidate, 1)
		usageAddCount(&a.output.candidate, 1)
		usageAddCount(&a.cached.candidate, 1)
		prompt, promptOK := usageSafeNonNegative(unit.Usage.PromptTokens)
		if promptOK {
			usageAddCount(&a.input.known, 1)
			a.input.add(prompt)
		} else {
			usageAddCount(&a.input.unknown, 1)
		}
		output, outputOK := usageSafeNonNegative(unit.Usage.OutputTokens)
		if outputOK {
			usageAddCount(&a.output.known, 1)
			a.output.add(output)
		} else {
			usageAddCount(&a.output.unknown, 1)
		}
		cached, cachedOK := usageSafeNonNegative(unit.Usage.CachedTokens)
		if cachedOK {
			usageAddCount(&a.cached.known, 1)
			a.cached.add(cached)
		} else {
			usageAddCount(&a.cached.unknown, 1)
		}
		if promptOK && outputOK {
			usageAddCount(&a.bothKnown, 1)
		} else {
			usageAddCount(&a.knownTokensUnknown, 1)
		}
		if promptOK && cachedOK && cached <= prompt {
			usageAddCount(&a.cachePairs, 1)
			if !a.cacheOverflow {
				nextPrompt, promptSafe := usageCheckedAdd(a.cachePromptSum, prompt)
				nextCached, cachedSafe := usageCheckedAdd(a.cacheCachedSum, cached)
				if promptSafe && cachedSafe {
					a.cachePromptSum, a.cacheCachedSum = nextPrompt, nextCached
				} else {
					a.cacheOverflow = true
				}
			}
		} else {
			usageAddCount(&a.cacheUnknown, 1)
		}
	}
	return nil
}

func usageDispatchCounts(units []usageUnit) (confirmed, failed, unknown int64) {
	for _, unit := range units {
		switch {
		case unit.View.DispatchStarted == nil:
			usageAddCount(&unknown, 1)
		case *unit.View.DispatchStarted:
			usageAddCount(&confirmed, 1)
		default:
			usageAddCount(&failed, 1)
		}
	}
	return confirmed, failed, unknown
}

// resolveDispatch turns one unit's direct observation and historical fallback
// evidence into a tri-state dispatch claim. False is never inferred from a
// missing response, and contradictory positive evidence is a data error.
func resolveDispatch(observed *bool, upstreamStatus *int64, u CompletionUsage) (*bool, string, error) {
	positiveUsage, err := usagePositiveEvidence(u)
	if err != nil {
		return nil, "", err
	}
	if observed != nil {
		if !*observed && (positiveUsage || usageResponseEvidence(upstreamStatus)) {
			return nil, "", storeErr(CodeSchemaMalformed, "dispatch evidence contradicts observation")
		}
		value := *observed
		return &value, "observed", nil
	}
	if usageResponseEvidence(upstreamStatus) {
		value := true
		return &value, "response", nil
	}
	if positiveUsage {
		value := true
		return &value, "usage", nil
	}
	return nil, "unknown", nil
}

func usageResponseEvidence(status *int64) bool {
	return status != nil && *status >= 100 && *status <= 599
}

func usagePositiveEvidence(u CompletionUsage) (bool, error) {
	if u.State == nil || (*u.State != "complete" && *u.State != "partial") {
		return false, nil
	}
	fields := []*int64{u.PromptTokens, u.CachedTokens, u.OutputTokens}
	any := false
	for _, field := range fields {
		if field == nil {
			continue
		}
		if *field < 0 {
			return false, storeErr(CodeSchemaMalformed, "usage evidence invalid")
		}
		any = true
	}
	if !any {
		return false, nil
	}
	if u.PromptTokens != nil && u.CachedTokens != nil && *u.CachedTokens > *u.PromptTokens {
		return false, storeErr(CodeSchemaMalformed, "usage evidence invalid")
	}
	return true, nil
}

func usageLogicalElapsedValue(r TurnRequestRecord) (int64, bool) {
	if r.Status == "inflight" || r.FinishedAtMS == nil {
		return 0, false
	}
	started, startOK := usageSafeNonNegative(&r.StartedAtMS)
	finished, finishOK := usageSafeNonNegative(r.FinishedAtMS)
	if !startOK || !finishOK || finished < started {
		return 0, false
	}
	return finished - started, true
}

// LogicalElapsed is the actual admission-to-finish wall interval. The legacy
// duration_ms field is deliberately ignored, and a recovery time is not a
// finish time.
func LogicalElapsed(r TurnRequestRecord) UsageMetric {
	if r.Status == "inflight" {
		return usageMetricSamples(0, 0, 0, usageEmpty)
	}
	elapsed, ok := usageLogicalElapsedValue(r)
	if !ok {
		return usageMetricSamples(0, 1, 1, usageUnknown)
	}
	return usageIntMetricComplete(elapsed, 1, 1, usageAvailable)
}

func (a *usageAccumulator) metrics() UsageMetrics {
	parent := a.logical
	count := func(value, candidate int64) UsageMetric {
		availability := usageEmpty
		if candidate > 0 {
			availability = usageAvailable
		}
		return usageIntMetricComplete(value, candidate, candidate, availability)
	}
	retrySucceeded := usageMetricSamples(0, 0, 0, usageEmpty)
	switch {
	case a.retryCandidate == 0:
	case a.retryDecided == 0:
		retrySucceeded = usageMetricSamples(0, a.retryCandidate, a.retryUnknown, usageUnknown)
	case a.retryUnknown > 0 || a.retryDecided < a.retryCandidate:
		retrySucceeded = usageIntMetric(a.retrySucceeded, a.retryDecided, a.retryCandidate, a.retryUnknown, usagePartial)
	default:
		retrySucceeded = usageIntMetric(a.retrySucceeded, a.retryDecided, a.retryCandidate, 0, usageAvailable)
	}
	retryUnknownAvailability := usageEmpty
	if a.retryCandidate > 0 {
		retryUnknownAvailability = usageAvailable
	}
	retryUnknown := usageIntMetricComplete(a.retryUnknown, a.retryCandidate, a.retryCandidate, retryUnknownAvailability)

	dispatchConfirmed := count(a.dispatchConfirmed, a.dispatchCandidates)
	dispatchFalse := count(a.dispatchFalse, a.dispatchCandidates)
	dispatchUnknown := count(a.dispatchUnknown, a.dispatchCandidates)
	dispatchCoverage := usageMetricSamples(0, 0, 0, usageEmpty)
	if a.dispatchCandidates > 0 {
		known := a.dispatchConfirmed
		usageAddCount(&known, a.dispatchFalse)
		availability := usageAvailable
		if a.dispatchUnknown > 0 {
			availability = usagePartial
		}
		dispatchCoverage = usageRatioMetric(known, a.dispatchCandidates, known, a.dispatchCandidates, a.dispatchUnknown, availability)
	}

	return UsageMetrics{
		LogicalRequests:     count(a.logical, parent),
		Completed:           count(a.completed, parent),
		Failed:              count(a.failed, parent),
		Cancelled:           count(a.cancelled, parent),
		Interrupted:         count(a.interrupted, parent),
		Inflight:            count(a.inflight, parent),
		RetrySucceeded:      retrySucceeded,
		RetryUnknown:        retryUnknown,
		DispatchConfirmed:   dispatchConfirmed,
		DispatchFalse:       dispatchFalse,
		DispatchUnknown:     dispatchUnknown,
		DispatchCoverage:    dispatchCoverage,
		AttemptFailed:       count(a.attemptFailed, a.attemptCandidates),
		AttemptCancelled:    count(a.attemptCancelled, a.attemptCandidates),
		AttemptInterrupted:  count(a.attemptInterrupted, a.attemptCandidates),
		Input:               usageTokenMetric(a.input),
		Output:              usageTokenMetric(a.output),
		Cached:              usageTokenMetric(a.cached),
		KnownTokens:         a.knownTokensMetric(),
		InputOutputCoverage: a.inputOutputCoverageMetric(),
		CacheRate:           a.cacheRateMetric(),
		LogicalElapsed:      usageAverageMetric(a.logicalElapsedSum, a.logicalElapsedKnown, a.logicalElapsedCandidate, a.logicalElapsedUnknown, a.logicalElapsedOverflow),
		AttemptTTFT:         usageAverageMetric(a.ttftSum, a.ttftKnown, a.performanceCandidate, a.ttftUnknown, a.ttftOverflow),
		Throughput:          a.throughputMetric(),
		AnswerThroughput:    a.answerThroughputMetric(),
	}
}

func (a *usageAccumulator) knownTokensMetric() UsageMetric {
	candidate := a.input.candidate
	unknown := a.knownTokensUnknown
	switch {
	case candidate == 0:
		return usageIntMetricComplete(0, 0, 0, usageEmpty)
	case a.input.known == 0 && a.output.known == 0:
		return usageMetricSamples(0, candidate, unknown, usageUnknown)
	}
	known := a.bothKnown
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	if a.input.overflow || a.output.overflow {
		return usageMetricSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	sum, ok := usageCheckedAdd(a.input.sum, a.output.sum)
	if !ok {
		return usageMetricSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	return usageIntMetric(sum, known, candidate, unknown, availability)
}

func (a *usageAccumulator) inputOutputCoverageMetric() UsageMetric {
	candidate := a.input.candidate
	if candidate == 0 {
		return usageMetricSamples(0, 0, 0, usageEmpty)
	}
	availability := usagePartial
	if a.knownTokensUnknown == 0 {
		availability = usageAvailable
	}
	return usageRatioMetric(a.bothKnown, candidate, a.bothKnown, candidate, a.knownTokensUnknown, availability)
}

func (a *usageAccumulator) cacheRateMetric() UsageMetric {
	candidate := a.input.candidate
	unknown := a.cacheUnknown
	switch {
	case candidate == 0:
		return usageMetricSamples(0, 0, 0, usageEmpty)
	case a.cachePairs == 0:
		return usageMetricSamples(0, candidate, unknown, usageUnknown)
	case a.cacheOverflow:
		return usageMetricSamples(a.cachePairs, candidate, unknown, usageNumericUnavailable)
	case a.cachePromptSum == 0:
		return usageMetricSamples(a.cachePairs, candidate, unknown, usageEmpty)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	return usageRatioMetric(a.cacheCachedSum, a.cachePromptSum, a.cachePairs, candidate, unknown, availability)
}

func (a *usageAccumulator) throughputMetric() UsageMetric {
	candidate := a.performanceCandidate
	unknown := a.throughputUnknown
	switch {
	case candidate == 0:
		return usageMetricSamples(0, 0, 0, usageEmpty)
	case a.throughputKnown == 0:
		return usageMetricSamples(0, candidate, unknown, usageUnknown)
	case a.throughputOverflow:
		return usageMetricSamples(a.throughputKnown, candidate, unknown, usageNumericUnavailable)
	case a.throughputGeneration == 0:
		return usageMetricSamples(a.throughputKnown, candidate, unknown, usageUnknown)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	value := 1000 * float64(a.throughputOutput) / float64(a.throughputGeneration)
	return usageFloatMetric(value, a.throughputKnown, candidate, unknown, availability)
}

// answerThroughputMetric is 1000*Σ(output-reasoning)/Σ(answer_generation_ms) over
// the same completed/complete candidates as Throughput. The numerator and
// denominator come only from units whose relay window and same-observation
// reasoning pair both certified, so an unknown window stays unknown.
func (a *usageAccumulator) answerThroughputMetric() UsageMetric {
	candidate := a.performanceCandidate
	unknown := a.answerUnknown
	switch {
	case candidate == 0:
		return usageMetricSamples(0, 0, 0, usageEmpty)
	case a.answerKnown == 0:
		return usageMetricSamples(0, candidate, unknown, usageUnknown)
	case a.answerOverflow:
		return usageMetricSamples(a.answerKnown, candidate, unknown, usageNumericUnavailable)
	case a.answerGeneration == 0:
		return usageMetricSamples(a.answerKnown, candidate, unknown, usageUnknown)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	value := 1000 * float64(a.answerOutput) / float64(a.answerGeneration)
	return usageFloatMetric(value, a.answerKnown, candidate, unknown, availability)
}

func usageTokenMetric(total usageTokenTotal) UsageMetric {
	switch {
	case total.candidate == 0:
		return usageIntMetricComplete(0, 0, 0, usageEmpty)
	case total.known == 0:
		return usageMetricSamples(0, total.candidate, total.unknown, usageUnknown)
	case total.overflow:
		return usageMetricSamples(total.known, total.candidate, total.unknown, usageNumericUnavailable)
	}
	availability := usagePartial
	if total.unknown == 0 {
		availability = usageAvailable
	}
	return usageIntMetric(total.sum, total.known, total.candidate, total.unknown, availability)
}

func usageCheckedAdd(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > maxUsageSafeInteger-b {
		return 0, false
	}
	return a + b, true
}

// usageAddCount folds a non-negative count without wrapping a native int64.
// Counts above the JS-safe bound are already unrepresentable, so saturation
// preserves that state for usageIntMetric to report.
func usageAddCount(p *int64, n int64) {
	if n <= 0 {
		return
	}
	if *p > math.MaxInt64-n {
		*p = math.MaxInt64
		return
	}
	*p += n
}

func usageSafeNonNegative(v *int64) (int64, bool) {
	if v == nil || *v < 0 || *v > maxUsageSafeInteger {
		return 0, false
	}
	return *v, true
}

func usageSamplePtr(n int64) *int64 {
	if n < 0 || n > maxUsageSafeInteger {
		return nil
	}
	return &n
}

// usageMetricSamples keeps known, candidate and unknown sample counts
// independent. A counter at the saturation cap no longer proves how many
// candidates were unknown, so that ambiguous zero becomes nil and cannot look
// complete. Callers that know the classification is total use
// usageMetricSamplesComplete instead.
func usageMetricSamples(known, candidate, unknown int64, availability UsageAvailability) UsageMetric {
	m := UsageMetric{Availability: availability}
	if known <= maxUsageSafeInteger {
		v := float64(known)
		m.KnownSamples = &v
	}
	if candidate <= maxUsageSafeInteger {
		v := float64(candidate)
		m.CandidateSamples = &v
	}
	if known > maxUsageSafeInteger || candidate > maxUsageSafeInteger {
		if unknown == 0 {
			unknown = -1
		}
		if m.Availability == usageAvailable {
			m.Availability = usagePartial
		}
	}
	if unknown >= 0 && unknown <= maxUsageSafeInteger {
		v := float64(unknown)
		m.UnknownSamples = &v
	}
	return m
}

func usageMetricSamplesComplete(known, candidate int64, availability UsageAvailability) UsageMetric {
	m := UsageMetric{Availability: availability}
	if known <= maxUsageSafeInteger {
		v := float64(known)
		m.KnownSamples = &v
	}
	if candidate <= maxUsageSafeInteger {
		v := float64(candidate)
		m.CandidateSamples = &v
	}
	zero := float64(0)
	m.UnknownSamples = &zero
	return m
}

func usageIntValue(value int64) *float64 {
	if value < 0 || value > maxUsageSafeInteger {
		return nil
	}
	f := float64(value)
	return &f
}

func usageIntMetric(value, known, candidate, unknown int64, availability UsageAvailability) UsageMetric {
	m := usageMetricSamples(known, candidate, unknown, availability)
	if availability == usageNumericUnavailable || value < 0 || value > maxUsageSafeInteger {
		m.Availability = usageNumericUnavailable
		return m
	}
	m.Value = usageIntValue(value)
	return m
}

func usageIntMetricComplete(value, known, candidate int64, availability UsageAvailability) UsageMetric {
	m := usageMetricSamplesComplete(known, candidate, availability)
	if availability == usageNumericUnavailable || value < 0 || value > maxUsageSafeInteger {
		m.Availability = usageNumericUnavailable
		return m
	}
	m.Value = usageIntValue(value)
	return m
}

func usageFloatMetric(value float64, known, candidate, unknown int64, availability UsageAvailability) UsageMetric {
	m := usageMetricSamples(known, candidate, unknown, availability)
	if availability != usageNumericUnavailable && !math.IsNaN(value) && !math.IsInf(value, 0) {
		m.Value = &value
	}
	return m
}

func usageRatioMetric(numerator, denominator, known, candidate, unknown int64, availability UsageAvailability) UsageMetric {
	if denominator <= 0 || numerator < 0 || numerator > maxUsageSafeInteger || denominator > maxUsageSafeInteger {
		return usageMetricSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	return usageFloatMetric(float64(numerator)/float64(denominator), known, candidate, unknown, availability)
}

func usageAverageMetric(sum, known, candidate, unknown int64, overflow bool) UsageMetric {
	switch {
	case candidate == 0:
		return usageMetricSamples(0, 0, 0, usageEmpty)
	case known == 0:
		return usageMetricSamples(0, candidate, unknown, usageUnknown)
	case known > maxUsageSafeInteger || overflow:
		return usageMetricSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	return usageFloatMetric(float64(sum)/float64(known), known, candidate, unknown, availability)
}

func usageMetricSafeInt(m UsageMetric) *int64 {
	if m.Value == nil || math.IsNaN(*m.Value) || math.IsInf(*m.Value, 0) || *m.Value < 0 || *m.Value > float64(maxUsageSafeInteger) || math.Trunc(*m.Value) != *m.Value {
		return nil
	}
	value := int64(*m.Value)
	return &value
}

func usageCountsAvailability(metrics ...UsageMetric) UsageAvailability {
	available, partial, unknown, empty := false, false, false, false
	for _, metric := range metrics {
		switch metric.Availability {
		case usageNumericUnavailable:
			return usageNumericUnavailable
		case usagePartial:
			partial = true
		case usageUnknown:
			unknown = true
		case usageAvailable:
			available = true
		case usageEmpty:
			empty = true
		}
	}
	switch {
	case partial:
		return usagePartial
	case unknown:
		return usageUnknown
	case available:
		return usageAvailable
	case empty:
		return usageEmpty
	}
	return usageEmpty
}

func trendMetrics(m UsageMetrics) UsageTrendMetrics {
	return UsageTrendMetrics{
		LogicalRequests:    usageWeightedSafeCount(m.LogicalRequests),
		DispatchConfirmed:  usageWeightedSafeCount(m.DispatchConfirmed),
		DispatchUnknown:    usageWeightedSafeCount(m.DispatchUnknown),
		CountsAvailability: usageCountsAvailability(m.LogicalRequests, m.DispatchConfirmed, m.DispatchUnknown),
		Input:              m.Input,
		Output:             m.Output,
		KnownTokens:        m.KnownTokens,
	}
}

func rankMetrics(m UsageMetrics) UsageRankMetrics {
	return UsageRankMetrics{
		LogicalRequests:    usageWeightedSafeCount(m.LogicalRequests),
		DispatchConfirmed:  usageWeightedSafeCount(m.DispatchConfirmed),
		DispatchFalse:      usageWeightedSafeCount(m.DispatchFalse),
		DispatchUnknown:    usageWeightedSafeCount(m.DispatchUnknown),
		CountsAvailability: usageCountsAvailability(m.LogicalRequests, m.DispatchConfirmed, m.DispatchFalse, m.DispatchUnknown),
		Input:              m.Input,
		Output:             m.Output,
		Cached:             m.Cached,
		KnownTokens:        m.KnownTokens,
	}
}
