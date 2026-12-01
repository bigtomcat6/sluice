package store

import "math"

// usageWeightedToken is a merged token contribution whose counters can be
// fractional because an archived half-hour bucket may be split by a local day,
// a display bucket or a query boundary. A true integer overflow in the source
// facts remains numeric_unavailable; weighting never repairs it.
type usageWeightedToken struct {
	Sum       float64
	Known     float64
	Candidate float64
	Unknown   float64
	Overflow  bool
}

func (t *usageWeightedToken) addFact(f usageTokenFact, weight float64) {
	t.Known += float64(f.Known) * weight
	t.Candidate += float64(f.Candidate) * weight
	t.Unknown += float64(f.Unknown) * weight
	t.Overflow = t.Overflow || f.Overflow
	if !t.Overflow {
		t.Sum += float64(f.Sum) * weight
	}
	if !usageFiniteNonNegative(t.Sum) || !usageFiniteNonNegative(t.Known) || !usageFiniteNonNegative(t.Candidate) || !usageFiniteNonNegative(t.Unknown) {
		t.Overflow = true
	}
}

func usageFiniteNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= float64(maxUsageSafeInteger)
}

// usageWeightedAccumulator is the single merge target for retained detail and
// archived facts. Detail is added at weight 1; a fact contributes
// overlap_duration/1_800_000. All ratios are derived after summing weighted
// numerators and denominators.
type usageWeightedAccumulator struct {
	logical, completed, failed, cancelled, interrupted, inflight float64
	retryCandidate, retryDecided, retrySucceeded, retryUnknown   float64

	dispatchCandidates, dispatchConfirmed, dispatchFalse, dispatchUnknown float64
	attemptCandidates, attemptFailed, attemptCancelled                    float64
	attemptInterrupted, performanceCandidate                              float64

	input, output, cached                                           usageWeightedToken
	bothKnown, knownTokensUnknown                                   float64
	cachePairs, cachePromptSum, cacheCachedSum, cacheUnknown        float64
	cacheOverflow                                                   bool
	logicalElapsedCandidate, logicalElapsedKnown, logicalElapsedSum float64
	logicalElapsedUnknown                                           float64
	logicalElapsedOverflow                                          bool
	ttftKnown, ttftSum, ttftUnknown                                 float64
	ttftOverflow                                                    bool
	throughputKnown, throughputOutput, throughputGeneration         float64
	throughputUnknown                                               float64
	throughputOverflow                                              bool
	answerKnown, answerOutput, answerGeneration, answerUnknown      float64
	answerOverflow                                                  bool
}

func (a *usageWeightedAccumulator) addGroup(p usageParentFact, units []usageUnitFact, weight float64) error {
	if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
		return storeErr(CodeInvalidInput, "usage weight invalid")
	}
	a.addParentFact(p, weight)
	for _, unit := range units {
		a.addUnitFact(unit, weight)
	}
	return nil
}

func (a *usageWeightedAccumulator) addParentFact(p usageParentFact, w float64) {
	a.logical += float64(p.Logical) * w
	a.completed += float64(p.Completed) * w
	a.failed += float64(p.Failed) * w
	a.cancelled += float64(p.Cancelled) * w
	a.interrupted += float64(p.Interrupted) * w
	a.inflight += float64(p.Inflight) * w
	a.retryCandidate += float64(p.RetryCandidate) * w
	a.retryDecided += float64(p.RetryDecided) * w
	a.retrySucceeded += float64(p.RetrySucceeded) * w
	a.retryUnknown += float64(p.RetryUnknown) * w
	a.logicalElapsedCandidate += float64(p.ElapsedCandidate) * w
	a.logicalElapsedKnown += float64(p.ElapsedKnown) * w
	a.logicalElapsedUnknown += float64(p.ElapsedUnknown) * w
	a.logicalElapsedOverflow = a.logicalElapsedOverflow || p.ElapsedOverflow
	if !a.logicalElapsedOverflow {
		a.logicalElapsedSum += float64(p.ElapsedSum) * w
		if !usageFiniteNonNegative(a.logicalElapsedSum) {
			a.logicalElapsedOverflow = true
		}
	}
}

func (a *usageWeightedAccumulator) addUnitFact(u usageUnitFact, w float64) {
	a.dispatchCandidates += float64(u.DispatchCandidates) * w
	a.dispatchConfirmed += float64(u.DispatchConfirmed) * w
	a.dispatchFalse += float64(u.DispatchFalse) * w
	a.dispatchUnknown += float64(u.DispatchUnknown) * w
	a.attemptCandidates += float64(u.AttemptCandidates) * w
	a.attemptFailed += float64(u.AttemptFailed) * w
	a.attemptCancelled += float64(u.AttemptCancelled) * w
	a.attemptInterrupted += float64(u.AttemptInterrupted) * w
	a.performanceCandidate += float64(u.PerformanceCandidate) * w

	a.input.addFact(u.Input, w)
	a.output.addFact(u.Output, w)
	a.cached.addFact(u.Cached, w)
	a.bothKnown += float64(u.BothKnown) * w
	a.knownTokensUnknown += float64(u.KnownTokensUnknown) * w
	a.cachePairs += float64(u.CachePairs) * w
	a.cachePromptSum += float64(u.CachePrompt) * w
	a.cacheCachedSum += float64(u.CacheCached) * w
	a.cacheUnknown += float64(u.CacheUnknown) * w
	a.cacheOverflow = a.cacheOverflow || u.CacheOverflow
	if !usageFiniteNonNegative(a.cachePromptSum) || !usageFiniteNonNegative(a.cacheCachedSum) {
		a.cacheOverflow = true
	}

	a.ttftKnown += float64(u.TTFTKnown) * w
	a.ttftSum += float64(u.TTFTSum) * w
	a.ttftUnknown += float64(u.TTFTUnknown) * w
	a.ttftOverflow = a.ttftOverflow || u.TTFTOverflow
	if !usageFiniteNonNegative(a.ttftSum) {
		a.ttftOverflow = true
	}
	a.throughputKnown += float64(u.ThroughputKnown) * w
	a.throughputOutput += float64(u.ThroughputOutput) * w
	a.throughputGeneration += float64(u.ThroughputGeneration) * w
	a.throughputUnknown += float64(u.ThroughputUnknown) * w
	a.throughputOverflow = a.throughputOverflow || u.ThroughputOverflow
	if !usageFiniteNonNegative(a.throughputOutput) || !usageFiniteNonNegative(a.throughputGeneration) {
		a.throughputOverflow = true
	}
	a.answerKnown += float64(u.AnswerKnown) * w
	a.answerOutput += float64(u.AnswerOutput) * w
	a.answerGeneration += float64(u.AnswerGeneration) * w
	a.answerUnknown += float64(u.AnswerUnknown) * w
	a.answerOverflow = a.answerOverflow || u.AnswerOverflow
	if !usageFiniteNonNegative(a.answerOutput) || !usageFiniteNonNegative(a.answerGeneration) {
		a.answerOverflow = true
	}
}

func (a *usageWeightedAccumulator) metrics() UsageMetrics {
	parent := a.logical
	count := func(value, candidate float64) UsageMetric {
		availability := usageEmpty
		if candidate > 0 {
			availability = usageAvailable
		}
		return usageWeightedIntMetricComplete(value, candidate, availability)
	}
	retrySucceeded := usageWeightedSamples(0, 0, 0, usageEmpty)
	switch {
	case a.retryCandidate == 0:
	case a.retryDecided == 0:
		retrySucceeded = usageWeightedSamples(0, a.retryCandidate, a.retryUnknown, usageUnknown)
	case a.retryUnknown > 0 || a.retryDecided < a.retryCandidate:
		retrySucceeded = usageWeightedIntMetric(a.retrySucceeded, a.retryDecided, a.retryCandidate, a.retryUnknown, usagePartial)
	default:
		retrySucceeded = usageWeightedIntMetric(a.retrySucceeded, a.retryDecided, a.retryCandidate, 0, usageAvailable)
	}
	retryUnknownAvailability := usageEmpty
	if a.retryCandidate > 0 {
		retryUnknownAvailability = usageAvailable
	}
	retryUnknown := usageWeightedIntMetricComplete(a.retryUnknown, a.retryCandidate, retryUnknownAvailability)

	dispatchConfirmed := count(a.dispatchConfirmed, a.dispatchCandidates)
	dispatchFalse := count(a.dispatchFalse, a.dispatchCandidates)
	dispatchUnknown := count(a.dispatchUnknown, a.dispatchCandidates)
	dispatchCoverage := usageWeightedSamples(0, 0, 0, usageEmpty)
	if a.dispatchCandidates > 0 {
		known := a.dispatchConfirmed + a.dispatchFalse
		availability := usageAvailable
		if a.dispatchUnknown > 0 {
			availability = usagePartial
		}
		dispatchCoverage = usageWeightedRatioMetric(known, a.dispatchCandidates, known, a.dispatchCandidates, a.dispatchUnknown, availability)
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
		Input:               usageWeightedTokenMetric(a.input),
		Output:              usageWeightedTokenMetric(a.output),
		Cached:              usageWeightedTokenMetric(a.cached),
		KnownTokens:         a.knownTokensMetric(),
		InputOutputCoverage: a.inputOutputCoverageMetric(),
		CacheRate:           a.cacheRateMetric(),
		LogicalElapsed:      usageWeightedAverageMetric(a.logicalElapsedSum, a.logicalElapsedKnown, a.logicalElapsedCandidate, a.logicalElapsedUnknown, a.logicalElapsedOverflow),
		AttemptTTFT:         usageWeightedAverageMetric(a.ttftSum, a.ttftKnown, a.performanceCandidate, a.ttftUnknown, a.ttftOverflow),
		Throughput:          a.throughputMetric(),
		AnswerThroughput:    a.answerThroughputMetric(),
	}
}

func (a *usageWeightedAccumulator) knownTokensMetric() UsageMetric {
	candidate := a.input.Candidate
	unknown := a.knownTokensUnknown
	switch {
	case candidate == 0:
		return usageWeightedIntMetricComplete(0, 0, usageEmpty)
	case a.input.Known == 0 && a.output.Known == 0:
		return usageWeightedSamples(0, candidate, unknown, usageUnknown)
	}
	known := a.bothKnown
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	if a.input.Overflow || a.output.Overflow {
		return usageWeightedSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	sum := a.input.Sum + a.output.Sum
	if !usageFiniteNonNegative(sum) {
		return usageWeightedSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	return usageWeightedIntMetric(sum, known, candidate, unknown, availability)
}

func (a *usageWeightedAccumulator) inputOutputCoverageMetric() UsageMetric {
	candidate := a.input.Candidate
	if candidate == 0 {
		return usageWeightedSamples(0, 0, 0, usageEmpty)
	}
	availability := usagePartial
	if a.knownTokensUnknown == 0 {
		availability = usageAvailable
	}
	return usageWeightedRatioMetric(a.bothKnown, candidate, a.bothKnown, candidate, a.knownTokensUnknown, availability)
}

func (a *usageWeightedAccumulator) cacheRateMetric() UsageMetric {
	candidate := a.input.Candidate
	unknown := a.cacheUnknown
	switch {
	case candidate == 0:
		return usageWeightedSamples(0, 0, 0, usageEmpty)
	case a.cachePairs == 0:
		return usageWeightedSamples(0, candidate, unknown, usageUnknown)
	case a.cacheOverflow:
		return usageWeightedSamples(a.cachePairs, candidate, unknown, usageNumericUnavailable)
	case a.cachePromptSum == 0:
		return usageWeightedSamples(a.cachePairs, candidate, unknown, usageEmpty)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	return usageWeightedRatioMetric(a.cacheCachedSum, a.cachePromptSum, a.cachePairs, candidate, unknown, availability)
}

func (a *usageWeightedAccumulator) throughputMetric() UsageMetric {
	candidate := a.performanceCandidate
	unknown := a.throughputUnknown
	switch {
	case candidate == 0:
		return usageWeightedSamples(0, 0, 0, usageEmpty)
	case a.throughputKnown == 0:
		return usageWeightedSamples(0, candidate, unknown, usageUnknown)
	case a.throughputOverflow:
		return usageWeightedSamples(a.throughputKnown, candidate, unknown, usageNumericUnavailable)
	case a.throughputGeneration == 0:
		return usageWeightedSamples(a.throughputKnown, candidate, unknown, usageUnknown)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	value := 1000 * a.throughputOutput / a.throughputGeneration
	return usageWeightedFloatMetric(value, a.throughputKnown, candidate, unknown, availability)
}

func (a *usageWeightedAccumulator) answerThroughputMetric() UsageMetric {
	candidate := a.performanceCandidate
	unknown := a.answerUnknown
	switch {
	case candidate == 0:
		return usageWeightedSamples(0, 0, 0, usageEmpty)
	case a.answerKnown == 0:
		return usageWeightedSamples(0, candidate, unknown, usageUnknown)
	case a.answerOverflow:
		return usageWeightedSamples(a.answerKnown, candidate, unknown, usageNumericUnavailable)
	case a.answerGeneration == 0:
		return usageWeightedSamples(a.answerKnown, candidate, unknown, usageUnknown)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	value := 1000 * a.answerOutput / a.answerGeneration
	return usageWeightedFloatMetric(value, a.answerKnown, candidate, unknown, availability)
}

func usageWeightedTokenMetric(total usageWeightedToken) UsageMetric {
	switch {
	case total.Candidate == 0:
		return usageWeightedIntMetricComplete(0, 0, usageEmpty)
	case total.Known == 0:
		return usageWeightedSamples(0, total.Candidate, total.Unknown, usageUnknown)
	case total.Overflow:
		return usageWeightedSamples(total.Known, total.Candidate, total.Unknown, usageNumericUnavailable)
	}
	availability := usagePartial
	if total.Unknown == 0 {
		availability = usageAvailable
	}
	return usageWeightedIntMetric(total.Sum, total.Known, total.Candidate, total.Unknown, availability)
}

func usageWeightedSamples(known, candidate, unknown float64, availability UsageAvailability) UsageMetric {
	m := UsageMetric{Availability: availability}
	if usageFiniteNonNegative(known) {
		v := known
		m.KnownSamples = &v
	} else if availability == usageAvailable {
		m.Availability = usagePartial
	}
	if usageFiniteNonNegative(candidate) {
		v := candidate
		m.CandidateSamples = &v
	} else if availability == usageAvailable {
		m.Availability = usagePartial
	}
	if usageFiniteNonNegative(unknown) {
		v := unknown
		m.UnknownSamples = &v
	}
	return m
}

func usageWeightedIntMetric(value, known, candidate, unknown float64, availability UsageAvailability) UsageMetric {
	m := usageWeightedSamples(known, candidate, unknown, availability)
	if availability == usageNumericUnavailable || !usageFiniteNonNegative(value) {
		m.Availability = usageNumericUnavailable
		return m
	}
	v := value
	m.Value = &v
	return m
}

func usageWeightedIntMetricComplete(value, candidate float64, availability UsageAvailability) UsageMetric {
	// Every candidate was classified by construction; only the counter value
	// itself can be unavailable.
	m := usageWeightedSamples(candidate, candidate, 0, availability)
	if usageFiniteNonNegative(value) && availability != usageNumericUnavailable {
		v := value
		m.Value = &v
	} else {
		m.Availability = usageNumericUnavailable
	}
	return m
}

func usageWeightedFloatMetric(value, known, candidate, unknown float64, availability UsageAvailability) UsageMetric {
	m := usageWeightedSamples(known, candidate, unknown, availability)
	if availability != usageNumericUnavailable && usageFiniteNonNegative(value) {
		v := value
		m.Value = &v
	}
	return m
}

func usageWeightedRatioMetric(numerator, denominator, known, candidate, unknown float64, availability UsageAvailability) UsageMetric {
	if denominator <= 0 || !usageFiniteNonNegative(numerator) || !usageFiniteNonNegative(denominator) {
		return usageWeightedSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	return usageWeightedFloatMetric(numerator/denominator, known, candidate, unknown, availability)
}

func usageWeightedAverageMetric(sum, known, candidate, unknown float64, overflow bool) UsageMetric {
	switch {
	case candidate == 0:
		return usageWeightedSamples(0, 0, 0, usageEmpty)
	case known == 0:
		return usageWeightedSamples(0, candidate, unknown, usageUnknown)
	case overflow || !usageFiniteNonNegative(sum):
		return usageWeightedSamples(known, candidate, unknown, usageNumericUnavailable)
	}
	availability := usagePartial
	if unknown == 0 {
		availability = usageAvailable
	}
	return usageWeightedFloatMetric(sum/known, known, candidate, unknown, availability)
}

func usageWeightedSafeCount(m UsageMetric) *float64 {
	if m.Value == nil || !usageFiniteNonNegative(*m.Value) {
		return nil
	}
	v := *m.Value
	return &v
}
