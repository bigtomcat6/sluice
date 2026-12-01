package app

import (
	"context"
	"errors"
	"math"
	"strconv"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/modelcatalog"
	"sluice/internal/quotavalue"
	"sluice/internal/store"
)

// quotaValueStore is the evidence surface the estimator needs. Keeping the
// interface local makes the control wiring testable without SQLite while the
// production store remains the only implementation.
type quotaValueStore interface {
	ReadQuotaEvidence(context.Context, string, string, int64, int64) (quotavalue.Evidence, error)
	ListQuotaWindows(context.Context) ([]quotavalue.Choice, error)
}

// quotaValueCatalog is the dated price snapshot surface. Production is the
// modelcatalog service; each request takes one immutable endpoint snapshot.
type quotaValueCatalog interface {
	CaptureListPriceHistory(base string) func(upstream string) []modelcatalog.DatedListPrice
}

func quotaValueForControl(st quotaValueStore, sampler *quotaSampling, catalog quotaValueCatalog) control.QuotaValueAPI {
	return control.QuotaValueAPI{
		Choices: func(ctx context.Context) ([]quotavalue.Choice, error) {
			choices, err := st.ListQuotaWindows(ctx)
			if err != nil {
				return nil, quotaValueFailure(err)
			}
			return choices, nil
		},
		Detail: func(ctx context.Context, query control.QuotaValueQuery) (quotavalue.Result, error) {
			var before *configured.View
			if sampler != nil {
				// The later scope check runs behind the publication fence, even
				// if this atomic load sees a view still being published.
				before = sampler.runtime.Load()
			}
			evidence, err := st.ReadQuotaEvidence(ctx, query.Provider, query.Window, query.FromMS, query.ToMS)
			if err != nil {
				return quotavalue.Result{}, quotaValueFailure(err)
			}
			spec, trusted := quotaValueVerifiedProvider(ctx, sampler, before, query.Provider, evidence)
			prices, historyLimited := quotaValueProviderPrices(catalog, spec, trusted, evidence.Reads)
			result := quotavalue.Estimate(evidence, query.FromMS, query.ToMS, quotaValuePriceLookup(prices))
			if !trusted {
				result.Current = nil
				limitation := "provider_identity_unverified"
				if !evidence.Active {
					limitation = "quota_sequence_retired"
				}
				result.Limitations = append(result.Limitations, limitation)
			}
			if historyLimited {
				result.Limitations = append(result.Limitations, "provider_price_history_limited")
			}
			return result, nil
		},
	}
}

func quotaValueFailure(err error) error {
	switch {
	case errors.Is(err, store.ErrQuotaWindowNotFound):
		return historyFailure(404, "quota_value_not_found")
	case errors.Is(err, store.ErrQuotaEvidenceLimit):
		return historyFailure(422, "quota_value_limit")
	}
	var storeError *store.Error
	if errors.As(err, &storeError) {
		switch storeError.Code {
		case store.CodeInvalidInput:
			return historyFailure(400, "invalid_request")
		}
	}
	return historyFailure(503, "quota_value_unavailable")
}

// quotaValuePrice is one catalog capture's validated provider rate. known is
// false when that capture still matched the endpoint but no longer listed a
// usable price for the upstream; it is a barrier, so an older capture cannot
// silently price later buckets.
type quotaValuePrice struct {
	snapshotMS int64
	rate       quotavalue.Rate
	known      bool
}

// quotaValuePriceLookup resolves DeepSeek's dated official CNY rates and the
// provider's captured USD catalog snapshots independently. It never converts a
// currency, never borrows a price from after the bucket, and never reaches past
// a later capture that stopped listing the upstream.
func quotaValuePriceLookup(providerPrices map[string][]quotaValuePrice) quotavalue.PriceLookup {
	return func(modelID, upstream string, bucketMS int64) quotavalue.Quotes {
		low, high := quotavalue.DeepSeekQuotes(modelID, bucketMS)
		quotes := quotavalue.Quotes{Low: low, High: high}
		history := providerPrices[upstream]
		for i := len(history) - 1; i >= 0; i-- {
			if bucketMS < history[i].snapshotMS {
				continue
			}
			if history[i].known {
				rate := history[i].rate
				quotes.Provider = &rate
			}
			break
		}
		return quotes
	}
}

// quotaValueProviderPrices loads the bounded captured price history for at most
// one exact catalog lookup per upstream that both appears in the evidence and is
// still configured for this provider. Callers pass trusted=false for a retired
// sequence or a changed configured identity; then no catalog price is borrowed
// at all. historyLimited reports that some needed bucket predates every captured
// snapshot for its upstream, which is an explicit limitation rather than a
// reason to backdate a later price.
func quotaValueProviderPrices(catalog quotaValueCatalog, provider configured.ProviderSpec, trusted bool, reads []quotavalue.Read) (map[string][]quotaValuePrice, bool) {
	if !trusted || catalog == nil {
		return nil, false
	}
	configuredUpstreams := make(map[string]struct{}, len(provider.Models))
	for modelID, spec := range provider.Models {
		wire := spec.WireModel
		if wire == "" {
			wire = modelID
		}
		configuredUpstreams[wire] = struct{}{}
	}
	needed := make(map[string]int64)
	for _, read := range reads {
		for _, delta := range read.Deltas {
			if _, ok := configuredUpstreams[delta.Upstream]; !ok {
				continue
			}
			if earliest, ok := needed[delta.Upstream]; !ok || delta.BucketMS < earliest {
				needed[delta.Upstream] = delta.BucketMS
			}
		}
	}
	if len(needed) == 0 {
		return nil, false
	}
	lookupHistory := catalog.CaptureListPriceHistory(provider.BaseURL)
	if lookupHistory == nil {
		return nil, false
	}
	prices := make(map[string][]quotaValuePrice, len(needed))
	historyLimited := false
	for upstream, earliest := range needed {
		history := lookupHistory(upstream)
		dated := make([]quotaValuePrice, 0, len(history))
		for _, entry := range history {
			price := quotaValuePrice{snapshotMS: entry.CapturedAtMS}
			if entry.Price != nil {
				if rate, ok := quotaValueProviderRate(*entry.Price); ok {
					rate.EffectiveMS = entry.CapturedAtMS
					price.rate, price.known = *rate, true
				}
			}
			dated = append(dated, price)
		}
		if len(dated) > 0 && earliest < dated[0].snapshotMS {
			historyLimited = true
		}
		prices[upstream] = dated
	}
	return prices, historyLimited
}

// Verify after the SQLite snapshot, so a slow history read does not hold up
// publication or scope writers. The same view and the exact verified sequence
// must still be current; a vendor match alone proves neither endpoint nor key.
func quotaValueVerifiedProvider(ctx context.Context, sampler *quotaSampling, before *configured.View, provider string, evidence quotavalue.Evidence) (configured.ProviderSpec, bool) {
	if before == nil || !evidence.Active || evidence.SequenceID == 0 || evidence.Vendor == "" {
		return configured.ProviderSpec{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, quotaSampleRecordTimeout)
	defer cancel()
	unlock := sampler.lockScope(ctx, provider)
	if unlock == nil {
		return configured.ProviderSpec{}, false
	}
	defer unlock()
	if sampler.runtime.Load() != before {
		return configured.ProviderSpec{}, false
	}
	spec, revision, ok := sampler.publishedSpec(provider)
	if !ok || samplingAccount(spec).vendor != evidence.Vendor {
		return configured.ProviderSpec{}, false
	}
	sampler.mu.Lock()
	scope := sampler.scopes[provider]
	unavailable := sampler.closed || sampler.broken[provider]
	sampler.mu.Unlock()
	if unavailable || scope.sequence != evidence.SequenceID {
		return configured.ProviderSpec{}, false
	}
	// The source may have rotated since the last sampled or dispatched use,
	// without a new routing view. Reuse A's local-only identity calculation.
	verified, ok := sampler.verifiedScope(ctx, spec, revision)
	return spec, ok && verified.fingerprint == scope.fingerprint
}

// quotaValueProviderRate accepts only the documented USD per-million list-price
// shape. Cache write pricing is not a request token class here and is ignored;
// a missing component stays unknown rather than being replaced by a different
// column.
func quotaValueProviderRate(price modelcatalog.ListPrice) (*quotavalue.Rate, bool) {
	if price.Currency != "USD" || price.PerTokens != 1_000_000 {
		return nil, false
	}
	input, okInput := quotaValuePriceValue(price.Input)
	hit, okHit := quotaValuePriceValue(price.CacheRead)
	output, okOutput := quotaValuePriceValue(price.Output)
	if !okInput || !okHit || !okOutput || input == nil && hit == nil && output == nil {
		return nil, false
	}
	return &quotavalue.Rate{Input: input, Hit: hit, Output: output, Source: modelcatalog.ListSourceModelsDev}, true
}

// quotaValuePriceValue treats an absent list-price component as unknown. A
// supplied value must be finite and nonnegative; one malformed component
// rejects the whole row instead of silently pricing part of the traffic.
func quotaValuePriceValue(raw *string) (*float64, bool) {
	if raw == nil {
		return nil, true
	}
	value, err := strconv.ParseFloat(*raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil, false
	}
	return &value, true
}
