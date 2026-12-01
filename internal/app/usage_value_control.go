package app

import (
	"context"
	"math"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/modelcatalog"
	"sluice/internal/opendesign"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/session"
	"sluice/internal/store"
)

// usageValueStore is the evidence surface for the additive USD estimate.
// Keeping the interface local makes the control wiring testable without SQLite
// while the production store remains the only implementation.
type usageValueStore interface {
	ReadUsageValueGroups(context.Context, []string, time.Time) ([]store.UsageValueGroup, error)
}

const (
	usageValueComplete    = "complete"
	usageValuePartial     = "partial"
	usageValueUnavailable = "unavailable"
)

// usageValueCatalogCache captures each needed endpoint once per request so the
// estimate reads one immutable snapshot per base even when several accounts
// share an endpoint.
type usageValueCatalogCache struct {
	catalog  quotaValueCatalog
	lookups  map[string]func(string) []modelcatalog.DatedListPrice
	captured map[string]bool
	rates    map[string]usageValueRate
	rated    map[string]bool
}

func newUsageValueCatalogCache(catalog quotaValueCatalog) *usageValueCatalogCache {
	return &usageValueCatalogCache{
		catalog:  catalog,
		lookups:  map[string]func(string) []modelcatalog.DatedListPrice{},
		captured: map[string]bool{},
		rates:    map[string]usageValueRate{},
		rated:    map[string]bool{},
	}
}

func (c *usageValueCatalogCache) history(base string) func(string) []modelcatalog.DatedListPrice {
	if c == nil || c.catalog == nil {
		return nil
	}
	if !c.captured[base] {
		c.captured[base] = true
		c.lookups[base] = c.catalog.CaptureListPriceHistory(base)
	}
	return c.lookups[base]
}

// rate resolves one base/wire pair once per request. Both periods use the same
// newest capture, so repeating the lookup would only duplicate work.
func (c *usageValueCatalogCache) rate(base, wire string) (usageValueRate, bool) {
	if c == nil {
		return usageValueRate{}, false
	}
	key := base + "\x00" + wire
	if !c.rated[key] {
		c.rated[key] = true
		value, ok := usageValueNewestRate(c.history(base), wire)
		if ok {
			c.rates[key] = value
		}
	}
	value, ok := c.rates[key]
	return value, ok
}

// usageValueForControl reads one published configuration, enumerates the
// providers that have no quota evidence (the complement of the quota readers
// and the canonical OpenDesign login path), and prices their retained token
// groups with the newest captured USD list-price snapshot. It never converts a
// currency, never queries a vendor, and never fails the whole list because one
// account cannot be priced.
func usageValueForControl(st usageValueStore, runtime *session.Runtime, catalog quotaValueCatalog, now func() time.Time) func(context.Context) (control.UsageValueResponse, error) {
	return func(ctx context.Context) (control.UsageValueResponse, error) {
		result := control.UsageValueResponse{Accounts: []control.UsageValueAccount{}}
		if runtime == nil {
			return result, nil
		}
		view := runtime.Load()
		if view == nil || view.Graph() == nil {
			return result, nil
		}
		providers := usageValueNoQuotaProviders(view)
		if len(providers) == 0 {
			return result, nil
		}
		if st == nil {
			for _, provider := range providers {
				result.Accounts = append(result.Accounts, control.UsageValueAccount{
					ProviderID: provider.ID,
					Cumulative: control.UsageValueAmount{Status: usageValueUnavailable},
					Last30Days: control.UsageValueAmount{Status: usageValueUnavailable},
				})
			}
			return result, nil
		}
		clock := now
		if clock == nil {
			clock = time.Now
		}
		// One shared cutoff for both windows; the store aligns it to the
		// durable UTC 30-minute boundary itself.
		cutoff := clock()
		ids := make([]string, len(providers))
		for i, provider := range providers {
			ids[i] = provider.ID
		}
		groups, err := st.ReadUsageValueGroups(ctx, ids, cutoff)
		if err != nil {
			// A failed evidence read is not an estimate. Return the error so the
			// control handler keeps its 503/no-store contract and the GUI keeps
			// its last good rows instead of replacing them with unavailable
			// placeholders. Per-window unavailable is reserved for successful
			// reads whose evidence cannot be priced exactly.
			return control.UsageValueResponse{Accounts: []control.UsageValueAccount{}}, err
		}
		byProvider := make(map[string][]store.UsageValueGroup, len(providers))
		for _, group := range groups {
			byProvider[group.ProviderID] = append(byProvider[group.ProviderID], group)
		}
		prices := newUsageValueCatalogCache(catalog)
		for _, provider := range providers {
			result.Accounts = append(result.Accounts, usageValueAccount(provider, byProvider[provider.ID], prices))
		}
		return result, nil
	}
}

// usageValueNoQuotaProviders keeps only providers that have no quota query:
// neither a fixed quota reader nor the canonical OpenDesign login coordinator
// covers them. The canonicalization mirrors the quota sampling path exactly.
func usageValueNoQuotaProviders(view *configured.View) []configured.ProviderSpec {
	var providers []configured.ProviderSpec
	for _, spec := range view.Graph().Providers() {
		if quota.Supported(spec.BaseURL) {
			continue
		}
		if _, canonical := opendesign.CanonicalBase(spec.BaseURL); canonical {
			continue
		}
		providers = append(providers, spec)
	}
	return providers
}

func usageValueAccount(provider configured.ProviderSpec, groups []store.UsageValueGroup, prices *usageValueCatalogCache) control.UsageValueAccount {
	protocolID, protocolOK := configured.ProtocolForAPI(provider.API)
	return control.UsageValueAccount{
		ProviderID: provider.ID,
		Cumulative: usageValuePeriodAmount(groups, provider, protocolID, protocolOK, prices, false),
		Last30Days: usageValuePeriodAmount(groups, provider, protocolID, protocolOK, prices, true),
	}
}

// usageValuePeriodAmount prices one window across every group of an account.
// A period with no candidate-bearing group is a real zero; a period where some
// groups price and others cannot (or one independently priced contribution is
// undecidable) is partial; a nonempty period where none prices is unavailable.
func usageValuePeriodAmount(groups []store.UsageValueGroup, provider configured.ProviderSpec, protocolID protocol.ID, protocolOK bool, prices *usageValueCatalogCache, recent bool) control.UsageValueAmount {
	var sum float64
	var priced, unpriced, hasUsage bool
	for _, group := range groups {
		tokens := group.Cumulative
		if recent {
			tokens = group.Last30Days
		}
		if tokens.Candidates == 0 {
			continue
		}
		hasUsage = true
		value, status := usageValueGroupValue(group, tokens, provider, protocolID, protocolOK, prices)
		switch status {
		case usageValueComplete:
			if !usageValueFiniteAdd(&sum, value) {
				unpriced = true
				continue
			}
			priced = true
		case usageValuePartial:
			if !usageValueFiniteAdd(&sum, value) {
				unpriced = true
				continue
			}
			priced, unpriced = true, true
		default:
			unpriced = true
		}
	}
	switch {
	case !hasUsage:
		return control.UsageValueAmount{USD: usageValueAmountPtr(0), Status: usageValueComplete}
	case !priced:
		return control.UsageValueAmount{Status: usageValueUnavailable}
	case unpriced:
		return control.UsageValueAmount{USD: usageValueAmountPtr(sum), Status: usageValuePartial}
	default:
		return control.UsageValueAmount{USD: usageValueAmountPtr(sum), Status: usageValueComplete}
	}
}

// usageValueGroupValue prices one group's window. It returns complete when every
// needed term is exactly known, partial when at least one independently known
// contribution can be priced while another is undecidable, and unavailable when
// no contribution can be priced. A current model mapping is required for both
// retained and archived evidence; historical dispatch wires take no part.
func usageValueGroupValue(group store.UsageValueGroup, tokens store.UsageValueTokens, provider configured.ProviderSpec, protocolID protocol.ID, protocolOK bool, prices *usageValueCatalogCache) (float64, string) {
	if tokens.Candidates == 0 {
		return 0, usageValueComplete
	}
	if !tokens.Valid || !protocolOK {
		return 0, usageValueUnavailable
	}
	modelSpec, ok := provider.Models[group.ModelID]
	if !ok || group.ModelID == "" {
		return 0, usageValueUnavailable
	}
	wire := modelSpec.WireModel
	if wire == "" {
		wire = group.ModelID
	}
	promptComplete := tokens.PromptKnown == tokens.Candidates
	cachedComplete := tokens.CachedKnown == tokens.Candidates
	outputComplete := tokens.OutputKnown == tokens.Candidates
	if promptComplete && cachedComplete && outputComplete && tokens.CachePairValid &&
		tokens.Prompt == 0 && tokens.Cached == 0 && tokens.Output == 0 {
		// Exact zero needs no price, so a missing capture is not an error.
		return 0, usageValueComplete
	}
	rate, ok := prices.rate(provider.BaseURL, wire)
	if !ok {
		return 0, usageValueUnavailable
	}
	inputCost, inputKnown := usageValueInputCost(tokens, protocolID, rate)
	cachedCost, cachedKnown := usageValueTermCost(tokens.Cached, tokens.CachedKnown, tokens.Candidates, rate.cacheRead)
	outputCost, outputKnown := usageValueTermCost(tokens.Output, tokens.OutputKnown, tokens.Candidates, rate.output)
	if !inputKnown && !cachedKnown && !outputKnown {
		return 0, usageValueUnavailable
	}
	var value float64
	for _, contribution := range []struct {
		cost  float64
		known bool
	}{{inputCost, inputKnown}, {cachedCost, cachedKnown}, {outputCost, outputKnown}} {
		if !contribution.known {
			continue
		}
		if !usageValueFiniteAdd(&value, contribution.cost) {
			return 0, usageValueUnavailable
		}
	}
	value /= 1_000_000
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, usageValueUnavailable
	}
	if inputKnown && cachedKnown && outputKnown {
		return value, usageValueComplete
	}
	// An undecidable term is only partial when some independently known
	// contribution carries tokens. A lone incomplete term beside known zero
	// terms is unavailable, never a silent zero.
	if inputKnown && tokens.Prompt > tokens.Cached ||
		cachedKnown && tokens.Cached > 0 ||
		outputKnown && tokens.Output > 0 {
		return value, usageValuePartial
	}
	return 0, usageValueUnavailable
}

// usageValueInputCost prices the non-read prompt portion only when the exact
// prompt/cached split is complete. A present cache-write quote that differs from
// input makes the blend undecidable even on Chat/OpenRouter; Anthropic always
// needs a write rate equal to input because its non-read prompt includes cache
// writes.
func usageValueInputCost(tokens store.UsageValueTokens, protocolID protocol.ID, rate usageValueRate) (float64, bool) {
	if tokens.PromptKnown != tokens.Candidates || tokens.CachedKnown != tokens.Candidates || !tokens.CachePairValid {
		return 0, false
	}
	nonRead := tokens.Prompt - tokens.Cached
	if nonRead < 0 {
		return 0, false
	}
	if nonRead == 0 {
		return 0, true
	}
	if rate.input == nil {
		return 0, false
	}
	if protocolID == protocol.AnthropicMessages {
		if rate.cacheWrite == nil || *rate.cacheWrite != *rate.input {
			return 0, false
		}
	} else if rate.cacheWrite != nil && *rate.cacheWrite != *rate.input {
		return 0, false
	}
	return usageValueTokenCost(nonRead, rate.input)
}

// usageValueTermCost prices one term only when its known count covers every
// candidate. A zero token sum is an exact zero and never needs a rate.
func usageValueTermCost(tokens, known, candidates int64, rate *float64) (float64, bool) {
	if known != candidates {
		return 0, false
	}
	return usageValueTokenCost(tokens, rate)
}

// usageValueNewestRate resolves the newest captured snapshot for one exact wire
// model. A newest nil price is a barrier: an older capture is never backdated.
func usageValueNewestRate(history func(string) []modelcatalog.DatedListPrice, wire string) (usageValueRate, bool) {
	if history == nil {
		return usageValueRate{}, false
	}
	entries := history(wire)
	if len(entries) == 0 || entries[len(entries)-1].Price == nil {
		return usageValueRate{}, false
	}
	price := *entries[len(entries)-1].Price
	if price.Currency != "USD" || price.PerTokens != 1_000_000 {
		return usageValueRate{}, false
	}
	input, okInput := quotaValuePriceValue(price.Input)
	cacheRead, okRead := quotaValuePriceValue(price.CacheRead)
	output, okOutput := quotaValuePriceValue(price.Output)
	cacheWrite, okWrite := quotaValuePriceValue(price.CacheWrite)
	if !okInput || !okRead || !okOutput || !okWrite {
		return usageValueRate{}, false
	}
	return usageValueRate{input: input, cacheRead: cacheRead, output: output, cacheWrite: cacheWrite}, true
}

// usageValueRate is one capture's validated USD per-million components. A nil
// component is unknown, never zero; it is only allowed when no tokens of that
// class are priced.
type usageValueRate struct {
	input, cacheRead, output, cacheWrite *float64
}

// usageValueTokenCost multiplies a token count by its per-million rate. A zero
// count never requires the rate; a nonzero count with an unknown rate is not
// priceable. The value is dollars per one million tokens.
func usageValueTokenCost(tokens int64, rate *float64) (float64, bool) {
	if tokens == 0 {
		return 0, true
	}
	if rate == nil {
		return 0, false
	}
	cost := float64(tokens) * *rate
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return 0, false
	}
	return cost, true
}

func usageValueFiniteAdd(sum *float64, value float64) bool {
	next := *sum + value
	if math.IsNaN(next) || math.IsInf(next, 0) || next < 0 {
		return false
	}
	*sum = next
	return true
}

// usageValueAmountPtr returns an addressable copy for the nullable wire field.
func usageValueAmountPtr(value float64) *float64 { return &value }
