package quotavalue

import "math"

// applyCycleValues aggregates token composition and the three price bases for
// one cycle. Money remains a partial sum when a rate or a token group is
// unknown; Complete is false in that case so it can never enter a pooled full
// estimate.
func applyCycleValues(c *cycleState, reads []orderedRead, prices PriceLookup) {
	c.tokens = TokenSplit{}
	c.deepSeek = MoneySplit{Currency: CurrencyCNY}
	c.provider = MoneySplit{Currency: CurrencyUSD}

	var (
		prompt, cached, output int64
		hasPrompt, hasOutput   bool
		covered                bool
	)
	c.providerComplete = true
	c.deepseekLowComplete = true
	c.deepseekHighComplete = true
	c.actualComplete = true
	c.tokensKnown = true

	for _, index := range c.intervals {
		read := reads[index]
		if read.FromMS == nil {
			// A read with no owned interval contributes no usage to this cycle.
			continue
		}
		for _, delta := range read.Deltas {
			c.tokens.Requests += delta.Requests
			c.tokens.Failed += delta.Failed
			c.tokens.IncompleteUsage += delta.IncompleteUsage
			c.tokens.CachedUnknown += delta.CachedUnknown
			covered = true
			applyDeltaTokens(&prompt, &cached, &output, &hasPrompt, &hasOutput, &c.tokens, delta)
			applyDeltaMoney(c, delta, prices)
			c.tokens.Missing = c.tokens.Missing || delta.Prompt == nil || delta.Output == nil
		}
	}
	if !covered {
		c.tokens.Missing = false
	}
	if c.tokens.Requests == 0 && !c.tokens.Missing {
		hasPrompt, hasOutput = true, true
	}
	if !hasPrompt || !hasOutput || c.tokens.Missing {
		c.tokens.Input, c.tokens.Cached, c.tokens.Output, c.tokens.Total = nil, nil, nil, nil
		c.tokens.Missing = true
		c.tokensKnown = false
		c.providerComplete = false
		c.deepseekLowComplete = false
		c.deepseekHighComplete = false
		c.actualComplete = false
	} else {
		input := prompt - cached
		if input < 0 {
			input = 0
		}
		total := prompt + output
		c.tokens.Input = tokenPtr(input)
		c.tokens.Cached = tokenPtr(cached)
		c.tokens.Output = tokenPtr(output)
		c.tokens.Total = tokenPtr(total)
	}
	if c.tokens.Requests > 0 && float64(c.tokens.IncompleteUsage)/float64(c.tokens.Requests) > 0.05 {
		c.flag(FlagUnknownUsage)
	}
	for _, index := range c.intervals {
		if intervalExternal(c, reads, index) {
			c.flag(FlagExternal)
			break
		}
	}
}

// intervalExternal reports one complete measured interval that advanced by at
// least one resolution tick while every attributed attempt failed or was
// interrupted. It checks intervals rather than the cycle aggregate so external
// usage stays visible even when another interval of the same cycle contains
// successful router traffic.
func intervalExternal(c *cycleState, reads []orderedRead, index int) bool {
	if c == nil || c.resolution <= 0 || index <= 0 || index >= len(reads) {
		return false
	}
	read, previous := reads[index], reads[index-1]
	if read.FromMS == nil || read.Incomplete || read.Observation == nil || previous.Observation == nil {
		return false
	}
	if intervalCrossesResetAt(previous.Observation, previous.AtMS, read.AtMS) {
		return false
	}
	from, to := c.level(previous.Observation), c.level(read.Observation)
	if from == nil || to == nil || *to-*from < c.resolution {
		return false
	}
	var requests, failed int64
	for _, delta := range read.Deltas {
		requests = safeAdd(requests, delta.Requests)
		failed = safeAdd(failed, delta.Failed)
	}
	return requests == failed
}

func applyDeltaTokens(prompt, cached, output *int64, hasPrompt, hasOutput *bool, split *TokenSplit, delta Delta) {
	if delta.Prompt == nil || delta.Output == nil {
		return
	}
	*hasPrompt, *hasOutput = true, true
	*prompt += safeAdd(*delta.Prompt, 0)
	*output += safeAdd(*delta.Output, 0)
	if delta.Cached != nil {
		*cached += safeAdd(*delta.Cached, 0)
	}
}

func applyDeltaMoney(c *cycleState, delta Delta, prices PriceLookup) {
	if delta.Prompt == nil || delta.Output == nil {
		return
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
	// A nil Cached with CachedUnknown requests means the whole prompt is
	// billed as uncached input; the known cache total is never guessed.
	if hit < 0 {
		hit = 0
	}
	output := *delta.Output
	total := miss + hit + output
	if total < 0 {
		total = 0
	}
	if prices == nil {
		addUnpriced(&c.provider, total)
		addUnpriced(&c.deepSeek, total)
		c.providerComplete = false
		c.deepseekLowComplete = false
		c.deepseekHighComplete = false
		c.actualComplete = false
		return
	}
	quotes := prices(delta.ModelID, delta.Upstream, delta.BucketMS)
	provider := quotes.Provider
	deepLow := quotes.Low
	deepHigh := quotes.High

	providerValue, providerUnpriced, providerOK := componentValue(provider, miss, hit, output)
	if provider != nil {
		addMoneyValue(&c.provider.Value, providerValue)
	}
	if !providerOK {
		addUnpriced(&c.provider, providerUnpriced)
		c.providerComplete = false
	}
	if !completeRate(provider) {
		c.providerComplete = false
	}

	lowValue, lowUnpriced, lowOK := componentValue(deepLow, miss, hit, output)
	highValue, _, highOK := componentValue(deepHigh, miss, hit, output)
	if deepLow != nil {
		addMoneyValue(&c.deepSeek.Low, lowValue)
	}
	if deepHigh != nil {
		addMoneyValue(&c.deepSeek.High, highValue)
	}
	if lowOK && highOK {
		if IsDeepSeekPeak(delta.BucketMS) {
			addMoneyValue(&c.deepSeek.Value, highValue)
		} else {
			addMoneyValue(&c.deepSeek.Value, lowValue)
		}
	}
	if !completeRate(deepLow) {
		c.deepseekLowComplete = false
		addUnpriced(&c.deepSeek, lowUnpriced)
	}
	if !completeRate(deepHigh) {
		c.deepseekHighComplete = false
		c.actualComplete = false
	}
}

// componentValue prices the three components independently. ok means every
// positive token class had a finite nonnegative rate; unpriced counts tokens
// whose class had none.
func componentValue(rate *Rate, miss, hit, output int64) (value float64, unpriced int64, ok bool) {
	ok = true
	if rate == nil {
		return 0, miss + hit + output, false
	}
	if miss > 0 {
		if price := ratePrice(rate.Input); price != nil {
			value += float64(miss) * *price / 1e6
		} else {
			unpriced += miss
			ok = false
		}
	}
	if hit > 0 {
		if price := ratePrice(rate.Hit); price != nil {
			value += float64(hit) * *price / 1e6
		} else {
			unpriced += hit
			ok = false
		}
	}
	if output > 0 {
		if price := ratePrice(rate.Output); price != nil {
			value += float64(output) * *price / 1e6
		} else {
			unpriced += output
			ok = false
		}
	}
	return value, unpriced, ok
}

func completeRate(rate *Rate) bool {
	return rate != nil && rate.Input != nil && rate.Hit != nil && rate.Output != nil &&
		finite(*rate.Input) && finite(*rate.Hit) && finite(*rate.Output) &&
		*rate.Input >= 0 && *rate.Hit >= 0 && *rate.Output >= 0
}

func ratePrice(price *float64) *float64 {
	if price == nil || !finite(*price) || *price < 0 {
		return nil
	}
	return price
}

func addMoneyValue(total **float64, value float64) {
	if !finite(value) {
		return
	}
	if *total == nil {
		v := value
		*total = &v
		return
	}
	**total += value
}

func addUnpriced(split *MoneySplit, tokens int64) {
	if tokens <= 0 {
		return
	}
	if split.UnpricedTokens == nil {
		v := safeInt(tokens)
		split.UnpricedTokens = &v
		return
	}
	*split.UnpricedTokens = safeInt(*split.UnpricedTokens + tokens)
}

func tokenPtr(value int64) *int64 {
	value = safeInt(value)
	return &value
}

func safeInt(value int64) int64 {
	if value > maxSafeInteger {
		return maxSafeInteger
	}
	if value < 0 {
		return 0
	}
	return value
}

func safeAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
