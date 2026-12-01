package quotavalue

import (
	"math"
	"sort"
)

// basisValue returns this cycle's raw used value under one price basis. It is
// nil unless every token class is priced by a complete rate.
func basisValue(c *cycleState, basis string) *float64 {
	switch basis {
	case PriceBasisProvider:
		if !c.providerComplete {
			return nil
		}
		return c.provider.Value
	case PriceBasisDeepSeek:
		if !c.deepseekLowComplete {
			return nil
		}
		return c.deepSeek.Low
	default:
		return nil
	}
}

func basisCurrency(basis string) string {
	switch basis {
	case PriceBasisProvider:
		return CurrencyUSD
	case PriceBasisDeepSeek:
		return CurrencyCNY
	default:
		return ""
	}
}

func cycleEligible(c *cycleState) bool {
	if c == nil || !c.advanceKnown || c.advance <= 0 {
		return false
	}
	for _, flag := range []string{FlagLowUsage, FlagExternal, FlagGap, FlagSliding} {
		if c.hasFlag(flag) {
			return false
		}
	}
	return true
}

// ownFull is the V/d band for this cycle. Empty or zero usage never creates an
// estimate, even if a price rate happens to be available.
func ownFull(c *cycleState, raw *float64) *Band {
	if c == nil || raw == nil || !c.advanceKnown || c.advance <= 0 ||
		c.tokens.Requests <= 0 || c.tokens.Total == nil || *c.tokens.Total <= 0 {
		return nil
	}
	value := *raw / c.advance
	band := &Band{Value: value}
	epsilon := c.resolution / c.scale
	if epsilon > 0 && finite(epsilon) {
		band.Low = finitePtr(*raw / (c.advance + epsilon))
		if c.advance > epsilon {
			band.High = finitePtr(*raw / (c.advance - epsilon))
		}
	}
	return band
}

func ownTokenFull(c *cycleState) *TokenBand {
	if c == nil || !c.advanceKnown || c.advance <= 0 ||
		c.tokens.Requests <= 0 || c.tokens.Total == nil || *c.tokens.Total <= 0 {
		return nil
	}
	band := &TokenBand{Value: roundToken(float64(*c.tokens.Total) / c.advance)}
	epsilon := c.resolution / c.scale
	if epsilon > 0 && finite(epsilon) {
		band.Low = tokenBandPtr(float64(*c.tokens.Total) / (c.advance + epsilon))
		if c.advance > epsilon {
			band.High = tokenBandPtr(float64(*c.tokens.Total) / (c.advance - epsilon))
		}
	}
	return band
}

// occupancy is the latest observed level as a fraction of the window limit. It
// includes usage that happened before this sequence's first read, unlike
// advance, so threshold selection uses it to describe how much of the window is
// actually used now.
func (c *cycleState) occupancy() (float64, bool) {
	if c == nil || c.lastLevel == nil || c.scale <= 0 {
		return 0, false
	}
	value := *c.lastLevel / c.scale
	if !finite(value) {
		return 0, false
	}
	return value, true
}

// selectCurrentBasis reports whether a current cycle belongs in the pooled
// estimate: it must be eligible and its latest occupancy must be at least ten
// percent but below the direct-selection threshold.
func selectCurrentBasis(c *cycleState) bool {
	occupancy, known := c.occupancy()
	return known && occupancy >= 0.10 && occupancy < 0.30 && cycleEligible(c)
}

type cyclePool struct {
	money           *Band
	cycles          int
	startMS         *int64
	endMS           *int64
	currentIncluded bool
}

// poolBasis builds ΣV / Σd for the recent eligible cycles of one price basis.
// The current cycle is included only in the .10–.30 occupancy band; at .30 or
// more it is used directly instead of being pooled.
func poolBasis(cycles []*cycleState, current *cycleState, asOfMS int64, period, basis string) cyclePool {
	start := recentWindowStart(asOfMS, period)
	var (
		sumValue float64
		sumD     float64
		sumE     float64
		count    int
		minStart int64
		maxEnd   int64
		included bool
	)
	for _, cycle := range cycles {
		if cycle == nil || cycle.inProgress {
			continue
		}
		if !cycleEligible(cycle) || cycle.end < start {
			continue
		}
		if basisValue(cycle, basis) == nil {
			continue
		}
		if count == 0 || cycle.start < minStart {
			minStart = cycle.start
		}
		if count == 0 || cycle.end > maxEnd {
			maxEnd = cycle.end
		}
		sumValue += *basisValue(cycle, basis)
		sumD += cycle.advance
		sumE += cycle.resolution / cycle.scale
		count++
	}
	if selectCurrentBasis(current) && basisValue(current, basis) != nil {
		if count == 0 || current.start < minStart {
			minStart = current.start
		}
		if count == 0 || current.end > maxEnd {
			maxEnd = current.end
		}
		sumValue += *basisValue(current, basis)
		sumD += current.advance
		sumE += current.resolution / current.scale
		count++
		included = true
	}
	if count == 0 || sumD <= 0 {
		return cyclePool{}
	}
	money := bandFromSums(sumValue, sumD, sumE)
	pool := cyclePool{money: money, cycles: count, currentIncluded: included}
	pool.startMS = finiteIntPtr(minStart)
	pool.endMS = finiteIntPtr(maxEnd)
	return pool
}

func bandFromSums(value, advance, epsilon float64) *Band {
	if !finite(value) || !finite(advance) || advance <= 0 {
		return nil
	}
	band := &Band{Value: value / advance}
	if epsilon > 0 && finite(epsilon) {
		band.Low = finitePtr(value / (advance + epsilon))
		if advance > epsilon {
			band.High = finitePtr(value / (advance - epsilon))
		}
	}
	return band
}

type tokenPool struct {
	tokens          *TokenBand
	cycles          int
	currentIncluded bool
}

func poolTokens(cycles []*cycleState, current *cycleState, asOfMS int64, period string) tokenPool {
	start := recentWindowStart(asOfMS, period)
	var (
		sumTokens float64
		sumD      float64
		sumE      float64
		count     int
		included  bool
	)
	add := func(cycle *cycleState) bool {
		if cycle == nil || !cycle.advanceKnown || cycle.advance <= 0 || !cycle.tokensKnown ||
			cycle.tokens.Total == nil || cycle.tokens.Requests <= 0 {
			return false
		}
		sumTokens += float64(*cycle.tokens.Total)
		sumD += cycle.advance
		sumE += cycle.resolution / cycle.scale
		count++
		return true
	}
	for _, cycle := range cycles {
		if cycle == nil || cycle.inProgress || !cycleEligible(cycle) || cycle.end < start {
			continue
		}
		add(cycle)
	}
	if selectCurrentBasis(current) {
		included = add(current)
	}
	if count == 0 || sumD <= 0 {
		return tokenPool{}
	}
	pool := tokenPool{cycles: count, currentIncluded: included}
	if band := bandFromSums(sumTokens, sumD, sumE); band != nil {
		pool.tokens = &TokenBand{
			Value: roundToken(band.Value),
			Low:   tokenBandPtrValue(band.Low),
			High:  tokenBandPtrValue(band.High),
		}
	}
	return pool
}

func selectFull(current *cycleState, fixedBasis string, pools map[string]cyclePool, tokenPool tokenPool) *Full {
	full := &Full{}
	moneyCurrent, tokenCurrent := false, false
	if current != nil && cycleEligible(current) {
		if occupancy, known := current.occupancy(); known && occupancy >= 0.30 {
			if raw := basisValue(current, fixedBasis); raw != nil {
				full.Money = ownFull(current, raw)
				moneyCurrent = full.Money != nil
			}
			full.Tokens = ownTokenFull(current)
			tokenCurrent = full.Tokens != nil
		}
	}
	if full.Money == nil {
		if pool, ok := pools[fixedBasis]; ok {
			full.Money = pool.money
		}
	}
	if full.Tokens == nil {
		full.Tokens = tokenPool.tokens
	}
	if full.Money == nil && full.Tokens == nil {
		return nil
	}
	switch {
	case full.Money != nil && moneyCurrent:
		full.Source = "current"
	case full.Money != nil:
		full.Source = "combined"
	case tokenCurrent:
		full.Source = "current"
	default:
		full.Source = "combined"
	}
	return full
}

type referenceResult struct {
	ref          *Reference
	diffPercent  *float64
	conclusion   string
	currencyKept bool
}

func buildReference(e Evidence, full *Full, fixedBasis, currency string, current *cycleState, cycles []*cycleState, asOfMS int64) referenceResult {
	out := referenceResult{conclusion: ConclusionInsufficient, currencyKept: true}
	if full == nil || full.Money == nil || full.Money.Value <= 0 {
		return out
	}
	official := OpenCodeGoReference(e.Vendor, e.Window, asOfMS)
	if official != nil {
		if official.Currency == currency {
			ref := &Reference{
				Type:       ReferenceOfficial,
				Value:      official.Value,
				Currency:   official.Currency,
				Source:     official.Source,
				SourceDate: official.SourceDate,
			}
			ref.Tokens = officialTokens(official, fixedBasis, current)
			out.ref = ref
			out.conclusion = conclusionFor(full.Money, ref)
			fillDiff(&out, full.Money, ref)
			return out
		}
		out.currencyKept = false
	}

	anchor := asOfMS
	if current != nil {
		anchor = current.start
	}
	var values []float64
	for _, cycle := range cycles {
		if cycle == nil || cycle == current || cycle.inProgress || !cycleEligible(cycle) {
			continue
		}
		if cycle.end > anchor {
			continue
		}
		if raw := basisValue(cycle, fixedBasis); raw != nil {
			if band := ownFull(cycle, raw); band != nil {
				values = append(values, band.Value)
			}
		}
	}
	if len(values) == 0 {
		return out
	}
	sort.Float64s(values)
	median := values[len(values)/2]
	if len(values)%2 == 0 {
		median = (values[len(values)/2-1] + values[len(values)/2]) / 2
	}
	ref := &Reference{
		Type:     ReferenceHistory,
		Value:    median,
		Currency: currency,
		Source:   "history_median",
		Cycles:   len(values),
	}
	out.ref = ref
	out.conclusion = conclusionFor(full.Money, ref)
	fillDiff(&out, full.Money, ref)
	return out
}

func conclusionFor(full *Band, ref *Reference) string {
	if full == nil || ref == nil || ref.Value <= 0 {
		return ConclusionInsufficient
	}
	reduced := full.Value <= 0.94*ref.Value && full.High != nil && *full.High < 0.97*ref.Value
	if reduced {
		return ConclusionReduced
	}
	return ConclusionNormal
}

func fillDiff(out *referenceResult, full *Band, ref *Reference) {
	if full == nil || ref == nil || ref.Value <= 0 {
		return
	}
	out.diffPercent = finitePtr((full.Value/ref.Value - 1) * 100)
}

// officialTokens converts a published money value through the current cycle's
// complete provider token composition. It never guesses a composition from an
// older cycle.
func officialTokens(official *OfficialReference, basis string, current *cycleState) *int64 {
	if official == nil || basis != PriceBasisProvider || current == nil ||
		!current.providerComplete || current.tokens.Total == nil || *current.tokens.Total <= 0 ||
		current.provider.Value == nil || *current.provider.Value <= 0 {
		return nil
	}
	perToken := *current.provider.Value / float64(*current.tokens.Total)
	if perToken <= 0 {
		return nil
	}
	return tokenBandPtrValue(finitePtr(official.Value / perToken))
}

// buildForecast uses only the measured advance over the observed span plus the
// latest occupancy. It never assumes spend before the first observation.
func buildForecast(current *cycleState, info WindowInfo, fullMoney *Band, fullTokens *TokenBand, ownMoney *Band, ownTokens *TokenBand, currency string) Forecast {
	forecast := Forecast{State: ForecastUnknown, Speed: Speed{Unit: speedUnit(info.Period)}}
	if current == nil || !current.advanceKnown || current.firstLevel == nil || current.lastLevel == nil || current.scale <= 0 {
		return forecast
	}
	span := current.observedEnd - current.observedStart
	if span <= 0 {
		return forecast
	}
	forecast.Measured = true
	rate := current.advance / float64(span)
	unitMS := float64(durationDay)
	if speedUnit(info.Period) == SpeedHour {
		unitMS = float64(durationHour)
	}
	perUnitAdvance := rate * unitMS
	forecast.Speed.Percent = finitePtr(perUnitAdvance * 100)
	for _, band := range []*Band{ownMoney, fullMoney} {
		if band != nil {
			forecast.Speed.Value = finitePtr(band.Value * perUnitAdvance)
			forecast.Speed.Currency = currency
			break
		}
	}
	for _, band := range []*TokenBand{ownTokens, fullTokens} {
		if band != nil {
			forecast.Speed.Tokens = finitePtr(float64(band.Value) * perUnitAdvance)
			break
		}
	}
	if current.reset == nil || *current.reset <= current.observedEnd {
		return forecast
	}
	remainingMS := float64(*current.reset - current.observedEnd)
	if !finite(remainingMS) || remainingMS <= 0 {
		return forecast
	}
	latestFraction := *current.lastLevel / current.scale
	if latestFraction >= 1 {
		forecast.State = ForecastExhausts
		at := current.observedEnd
		forecast.ExhaustsAtMS = &at
		return forecast
	}
	valueFull := ownMoney
	if valueFull == nil {
		valueFull = fullMoney
	}
	tokenFull := ownTokens
	if tokenFull == nil {
		tokenFull = fullTokens
	}
	if rate > 0 {
		toFullMS := (1 - latestFraction) / rate
		if toFullMS <= remainingMS {
			forecast.State = ForecastExhausts
			at := current.observedEnd + int64(math.Round(toFullMS))
			forecast.ExhaustsAtMS = finiteIntPtr(at)
			return forecast
		}
	}
	if rate < 0 {
		return forecast
	}
	fraction := latestFraction + rate*remainingMS
	if fraction > 1 {
		fraction = 1
	}
	if fraction < 0 {
		fraction = 0
	}
	forecast.State = ForecastRemains
	forecast.AtResetUsed = finitePtr(fraction * current.scale)
	forecast.AtResetUsedPercent = finitePtr(fraction * 100)
	forecast.RemainingPercent = finitePtr((1 - fraction) * 100)
	if valueFull != nil {
		forecast.AtResetValue = finitePtr(valueFull.Value * fraction)
		forecast.RemainingValue = finitePtr(valueFull.Value * (1 - fraction))
	}
	if tokenFull != nil {
		forecast.RemainingTokens = tokenBandPtr(float64(tokenFull.Value) * (1 - fraction))
	}
	return forecast
}

func setCycleUnused(c *cycleState, remainingFraction float64, known bool, providerPool, deepSeekPool cyclePool) {
	if c == nil || !known {
		return
	}
	if remainingFraction < 0 {
		remainingFraction = 0
	}
	if remainingFraction > 1 {
		remainingFraction = 1
	}
	var providerFull *Band
	if cycleEligible(c) {
		providerFull = ownFull(c, basisValue(c, PriceBasisProvider))
	}
	if providerFull == nil {
		providerFull = providerPool.money
	}
	if providerFull != nil {
		c.provider.Unused = finitePtr(providerFull.Value * remainingFraction)
	}
	var deepSeekFull *Band
	if cycleEligible(c) {
		deepSeekFull = ownFull(c, basisValue(c, PriceBasisDeepSeek))
	}
	if deepSeekFull == nil {
		deepSeekFull = deepSeekPool.money
	}
	if deepSeekFull != nil {
		c.deepSeek.Unused = finitePtr(deepSeekFull.Value * remainingFraction)
	}
}

func remainingFraction(c *cycleState, forecast *Forecast) (float64, bool) {
	if forecast != nil {
		switch forecast.State {
		case ForecastRemains:
			if forecast.RemainingPercent == nil {
				return 0, false
			}
			return *forecast.RemainingPercent / 100, true
		case ForecastExhausts:
			return 0, true
		}
	}
	if c == nil || c.lastLevel == nil || c.scale <= 0 {
		return 0, false
	}
	fraction := 1 - *c.lastLevel/c.scale
	if fraction < 0 {
		return 0, true
	}
	if fraction > 1 {
		return 1, true
	}
	return fraction, true
}

func finitePtr(value float64) *float64 {
	if !finite(value) {
		return nil
	}
	return &value
}

func finiteIntPtr(value int64) *int64 { return &value }

func roundToken(value float64) int64 {
	if !finite(value) || value <= 0 {
		return 0
	}
	if value >= float64(maxSafeInteger) {
		return maxSafeInteger
	}
	return int64(math.Round(value))
}

func tokenBandPtr(value float64) *int64 {
	if !finite(value) || value < 0 {
		return nil
	}
	if value >= float64(maxSafeInteger) {
		v := maxSafeInteger
		return &v
	}
	v := int64(math.Round(value))
	return &v
}

func tokenBandPtrValue(value *float64) *int64 {
	if value == nil {
		return nil
	}
	return tokenBandPtr(*value)
}
