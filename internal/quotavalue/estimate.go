package quotavalue

// Estimate builds the full quota-value view for one evidence window. Reads
// outside [fromMS, toMS] remain available for history; only intersecting cycles
// are returned. An empty or invalid range yields an explicit empty result, not
// an error, because Estimate has no partial-success error channel.
func Estimate(e Evidence, fromMS, toMS int64, prices PriceLookup) Result {
	result := Result{
		Provider:    e.Provider,
		Vendor:      e.Vendor,
		Window:      e.Window,
		WindowInfo:  windowProfile(e.Vendor, e.Window),
		FromMS:      fromMS,
		ToMS:        toMS,
		Cycles:      []Cycle{},
		Limitations: []string{},
	}
	if fromMS < 0 {
		fromMS = 0
	}
	reads := orderReads(e.Reads)
	if len(reads) == 0 {
		result.Estimate.Conclusion = ConclusionInsufficient
		result.Limitations = append(result.Limitations, "no_reads")
		return result
	}
	if result.ToMS <= 0 {
		result.ToMS = reads[len(reads)-1].AtMS
	}
	if fromMS > result.ToMS {
		result.Estimate.Conclusion = ConclusionInsufficient
		result.Limitations = append(result.Limitations, "invalid_range")
		return result
	}
	asOf := result.ToMS
	result.AsOfMS = asOf

	cycles := buildCycles(reads, result.WindowInfo)
	if len(cycles) == 0 {
		result.Estimate.Conclusion = ConclusionInsufficient
		return result
	}
	for _, cycle := range cycles {
		applyCycleValues(cycle, reads, prices)
	}
	setCycleBounds(cycles, asOf, result.WindowInfo)

	selected := selectCycles(cycles, fromMS, result.ToMS)
	basis := chooseBasis(selected)
	if basis == PriceBasisNone && len(selected) == 0 {
		basis = chooseBasis(cycles)
	}
	result.PriceBasis = basis
	result.Currency = basisCurrency(basis)

	// The current cycle is the last in-progress period. It may be absent when
	// the requested range ends at a reset boundary.
	var current *cycleState
	if last := cycles[len(cycles)-1]; last.inProgress {
		current = last
	}

	pools := map[string]cyclePool{
		PriceBasisProvider: poolBasis(cycles, current, asOf, result.WindowInfo.Period, PriceBasisProvider),
		PriceBasisDeepSeek: poolBasis(cycles, current, asOf, result.WindowInfo.Period, PriceBasisDeepSeek),
	}
	tokenPool := poolTokens(cycles, current, asOf, result.WindowInfo.Period)
	full := selectFull(current, basis, pools, tokenPool)
	result.Estimate.Full = full

	for _, cycle := range cycles {
		raw := basisValue(cycle, basis)
		cycle.ownMoney = ownFull(cycle, raw)
		cycle.ownToken = ownTokenFull(cycle)
		if cycle.ownMoney != nil || cycle.ownToken != nil {
			cycle.estimate = &CycleEstimate{Money: cycle.ownMoney, Tokens: cycle.ownToken}
		}
		switch basis {
		case PriceBasisProvider:
			cycle.tokens.Unpriced = cycle.provider.UnpricedTokens
		case PriceBasisDeepSeek:
			cycle.tokens.Unpriced = cycle.deepSeek.UnpricedTokens
		default:
			cycle.tokens.Unpriced = cycle.tokens.Total
		}
		if basis != PriceBasisNone && cycle.tokens.Unpriced == nil && cycle.tokens.Total != nil {
			cycle.tokens.Unpriced = tokenPtr(0)
		}
	}

	var forecast Forecast
	if current != nil {
		ownMoney, ownTokens := current.ownMoney, current.ownToken
		if !cycleEligible(current) {
			ownMoney, ownTokens = nil, nil
		}
		forecast = buildForecast(current, result.WindowInfo, fullMoney(full), fullTokens(full), ownMoney, ownTokens, result.Currency)
	}
	for _, cycle := range cycles {
		var (
			fraction float64
			known    bool
		)
		if cycle == current {
			if forecast.State == ForecastUnknown {
				continue
			}
			fraction, known = remainingFraction(cycle, &forecast)
		} else {
			fraction, known = remainingFraction(cycle, nil)
		}
		setCycleUnused(cycle, fraction, known, pools[PriceBasisProvider], pools[PriceBasisDeepSeek])
	}

	reference := buildReference(e, full, basis, result.Currency, current, cycles, asOf)
	result.Estimate.Reference = reference.ref
	result.Estimate.DiffPercent = reference.diffPercent
	result.Estimate.Conclusion = reference.conclusion
	if reference.conclusion == "" {
		result.Estimate.Conclusion = ConclusionInsufficient
	}
	if combined := combinedView(basis, pools, tokenPool); combined != nil {
		result.Estimate.Combined = combined
	}

	for _, cycle := range selected {
		result.Cycles = append(result.Cycles, cycleView(cycle))
	}
	if current != nil && containsCycle(selected, current) {
		view := cycleView(current)
		chart := buildChart(current, reads, basis, prices, result.Currency)
		result.Current = &Current{Cycle: view, Forecast: forecast, Chart: chart}
	}

	result.Limitations = resultLimitations(result, reference, basis)
	return result
}

func fullMoney(full *Full) *Band {
	if full == nil {
		return nil
	}
	return full.Money
}

func fullTokens(full *Full) *TokenBand {
	if full == nil {
		return nil
	}
	return full.Tokens
}

func containsCycle(cycles []*cycleState, target *cycleState) bool {
	for _, cycle := range cycles {
		if cycle == target {
			return true
		}
	}
	return false
}

func selectCycles(cycles []*cycleState, fromMS, toMS int64) []*cycleState {
	out := make([]*cycleState, 0, len(cycles))
	for _, cycle := range cycles {
		if fromMS > 0 && cycle.end < fromMS {
			continue
		}
		if toMS > 0 && cycle.start > toMS {
			continue
		}
		out = append(out, cycle)
	}
	return out
}

// chooseBasis follows the fixed-price preference order: complete provider USD
// first, then complete mapped DeepSeek low CNY, otherwise no fixed basis.
func chooseBasis(cycles []*cycleState) string {
	known := false
	providerAll := true
	deepSeekAll := true
	for _, cycle := range cycles {
		if cycle == nil || cycle.tokens.Total == nil || *cycle.tokens.Total <= 0 {
			continue
		}
		known = true
		if !cycle.providerComplete {
			providerAll = false
		}
		if !cycle.deepseekLowComplete {
			deepSeekAll = false
		}
	}
	switch {
	case !known:
		return PriceBasisNone
	case providerAll:
		return PriceBasisProvider
	case deepSeekAll:
		return PriceBasisDeepSeek
	default:
		return PriceBasisNone
	}
}

func combinedView(basis string, pools map[string]cyclePool, tokens tokenPool) *Combined {
	out := &Combined{}
	chosen := cyclePool{}
	if basis != PriceBasisNone {
		if pool, ok := pools[basis]; ok && pool.money != nil {
			out.Money = pool.money
			chosen = pool
		}
	}
	out.Tokens = tokens.tokens
	if out.Money == nil && out.Tokens == nil {
		return nil
	}
	if out.Money != nil {
		out.Cycles = chosen.cycles
		out.CurrentIncluded = chosen.currentIncluded
		out.StartMS = chosen.startMS
		out.EndMS = chosen.endMS
	} else {
		out.Cycles = tokens.cycles
		out.CurrentIncluded = tokens.currentIncluded
	}
	return out
}

func setCycleBounds(cycles []*cycleState, asOfMS int64, info WindowInfo) {
	for _, cycle := range cycles {
		start := cycle.observedStart
		if cycle.reset != nil && info.DurationMS > 0 {
			start = *cycle.reset - info.DurationMS
			if start < 0 {
				start = 0
			}
			if start > cycle.observedStart {
				start = cycle.observedStart
			}
		}
		cycle.start = start
	}
	for i, cycle := range cycles {
		end := cycle.observedEnd
		if cycle.reset != nil && *cycle.reset >= cycle.observedStart {
			end = *cycle.reset
		}
		if i+1 < len(cycles) {
			next := cycles[i+1]
			end = next.observedStart
			if cycle.reset != nil && *cycle.reset >= cycle.observedStart && *cycle.reset <= next.observedStart {
				end = *cycle.reset
			}
			if end < cycle.observedStart {
				end = cycle.observedEnd
			}
		}
		cycle.end = end
	}
	for i := 1; i < len(cycles); i++ {
		if cycles[i].start < cycles[i-1].end {
			cycles[i].start = cycles[i-1].end
		}
		if cycles[i].start > cycles[i].observedStart {
			cycles[i].start = cycles[i].observedStart
		}
	}
	last := cycles[len(cycles)-1]
	last.inProgress = (last.reset == nil || *last.reset > asOfMS) && last.observedEnd <= asOfMS
}

func cycleView(c *cycleState) Cycle {
	view := Cycle{
		StartMS:     c.start,
		EndMS:       c.end,
		ResetMS:     c.reset,
		InProgress:  c.inProgress,
		Unit:        c.unit,
		Limit:       c.limit,
		Used:        c.used,
		UsedPercent: c.usedPc,
		Flags:       c.flagList(),
		Tokens:      c.tokens,
		DeepSeek:    c.deepSeek,
		Provider:    c.provider,
		Estimate:    c.estimate,
	}
	view.DeepSeek.Currency = CurrencyCNY
	view.Provider.Currency = CurrencyUSD
	view.DeepSeek.Complete = c.actualComplete
	view.Provider.Complete = c.providerComplete
	if c.advanceKnown {
		view.AdvancePercent = finitePtr(c.advance * 100)
		view.Resolution = finitePtr(c.resolution)
	}
	return view
}

func buildChart(c *cycleState, reads []orderedRead, basis string, prices PriceLookup, currency string) []ChartPoint {
	points := make([]ChartPoint, 0, len(c.reads))
	if c == nil {
		return points
	}
	var cumulativeValue float64
	var cumulativeTokens int64
	valueOK := basis != PriceBasisNone
	tokensOK := true
	first := true
	var previous *Observation
	for _, index := range c.reads {
		read := reads[index]
		if !first {
			if read.FromMS != nil && !intervalCrossesResetAt(previous, reads[index-1].AtMS, read.AtMS) {
				if basis != PriceBasisNone {
					value, ok := fixedReadValue(read.Deltas, basis, prices)
					if ok {
						cumulativeValue += value
					} else {
						valueOK = false
					}
				}
				tokens, ok := readTokens(read.Deltas)
				if ok {
					cumulativeTokens += tokens
				} else {
					tokensOK = false
				}
			}
		}
		point := ChartPoint{AtMS: read.AtMS, UsedPercent: nil}
		if read.Observation != nil {
			point.UsedPercent = read.Observation.UsedPercent
			if point.UsedPercent == nil && read.Observation.Used != nil && read.Observation.Limit != nil && *read.Observation.Limit > 0 {
				point.UsedPercent = finitePtr(100 * *read.Observation.Used / *read.Observation.Limit)
			}
		}
		if valueOK {
			point.Value = finitePtr(cumulativeValue)
			point.Currency = currency
		}
		if tokensOK {
			point.Tokens = tokenPtr(cumulativeTokens)
		}
		points = append(points, point)
		previous = read.Observation
		first = false
	}
	return points
}

func fixedReadValue(deltas []Delta, basis string, prices PriceLookup) (float64, bool) {
	if prices == nil {
		return 0, false
	}
	var value float64
	ok := true
	for _, delta := range deltas {
		if delta.Prompt == nil || delta.Output == nil {
			ok = false
			continue
		}
		miss := *delta.Prompt
		hit := int64(0)
		if delta.Cached != nil {
			hit = *delta.Cached
			miss -= hit
			if miss < 0 {
				miss = 0
			}
		}
		quotes := prices(delta.ModelID, delta.Upstream, delta.BucketMS)
		rate := quotes.Provider
		if basis == PriceBasisDeepSeek {
			rate = quotes.Low
		}
		component, _, componentOK := componentValue(rate, miss, hit, *delta.Output)
		value += component
		ok = ok && componentOK
	}
	return value, ok
}

func readTokens(deltas []Delta) (int64, bool) {
	var total int64
	ok := true
	for _, delta := range deltas {
		if delta.Prompt == nil || delta.Output == nil {
			ok = false
			continue
		}
		total = safeAdd(total, safeAdd(*delta.Prompt, *delta.Output))
	}
	return total, ok
}

func resultLimitations(result Result, reference referenceResult, basis string) []string {
	out := []string{"deepseek_peak_utc_weekdays_excludes_holidays", "cached_unknown_as_miss", "official_reference_only_opencode_go"}
	switch basis {
	case PriceBasisProvider:
		out = append(out, "fixed_price_provider_usd")
	case PriceBasisDeepSeek:
		out = append(out, "fixed_price_deepseek_low_cny")
	default:
		out = append(out, "fixed_price_unavailable")
	}
	if result.WindowInfo.DurationMS <= 0 {
		out = append(out, "window_duration_unverified")
	}
	if reference.ref != nil && reference.ref.Type == ReferenceHistory {
		out = append(out, "history_reference_median")
	}
	if !reference.currencyKept {
		out = append(out, "official_reference_currency_mismatch")
	}
	return out
}
