package app

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/quotavalue"
	"sluice/internal/store"
)

type fakeQuotaValueCatalog struct {
	history []modelcatalog.DatedListPrice
	calls   []string
}

func (f *fakeQuotaValueCatalog) CaptureListPriceHistory(base string) func(string) []modelcatalog.DatedListPrice {
	return func(upstream string) []modelcatalog.DatedListPrice {
		f.calls = append(f.calls, base+"\x00"+upstream)
		return f.history
	}
}

type fakeQuotaValueStore struct {
	choices    []quotavalue.Choice
	choicesErr error
	evidence   quotavalue.Evidence
	detailErr  error
	got        [4]any
}

func (f *fakeQuotaValueStore) ListQuotaWindows(context.Context) ([]quotavalue.Choice, error) {
	return f.choices, f.choicesErr
}

func (f *fakeQuotaValueStore) ReadQuotaEvidence(_ context.Context, provider, window string, fromMS, toMS int64) (quotavalue.Evidence, error) {
	f.got = [4]any{provider, window, fromMS, toMS}
	return f.evidence, f.detailErr
}

func quotaValueTestString(value string) *string { return &value }

func quotaValueTestFloat(value float64) *float64 { return &value }
func quotaValueTestInt(value int64) *int64       { return &value }

func TestQuotaValuePriceLookupUsesCapturedSnapshots(t *testing.T) {
	provider := configured.ProviderSpec{
		ID: "acme", Name: "Acme", API: "openai-compatible", BaseURL: "https://catalog.invalid/v1",
		Models: map[string]configured.ModelSpec{"router-flash": {Limit: configured.Limit{Context: 1, Output: 1}, WireModel: "ds-flash"}},
	}
	firstCapture := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	secondCapture := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	first := modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("1.5"), CacheRead: quotaValueTestString("0.3"), Output: quotaValueTestString("3")}
	second := modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("2"), CacheRead: quotaValueTestString("0.4"), Output: quotaValueTestString("4")}
	catalog := &fakeQuotaValueCatalog{history: []modelcatalog.DatedListPrice{
		{CapturedAtMS: firstCapture.UnixMilli(), Price: &first},
		{CapturedAtMS: secondCapture.UnixMilli(), Price: &second},
	}}
	reads := []quotavalue.Read{{Deltas: []quotavalue.Delta{
		{ModelID: "deepseek-v4.1-flash", Upstream: "ds-flash", BucketMS: firstCapture.Add(time.Hour).UnixMilli()},
		{ModelID: "deepseek-v4.1-flash", Upstream: "removed-model", BucketMS: firstCapture.Add(time.Hour).UnixMilli()},
	}}}
	prices, limited := quotaValueProviderPrices(catalog, provider, true, reads)
	if limited {
		t.Fatal("in-capture usage reported a history limitation")
	}
	if !reflect.DeepEqual(catalog.calls, []string{"https://catalog.invalid/v1\x00ds-flash"}) {
		t.Fatalf("catalog calls=%v", catalog.calls)
	}
	lookup := quotaValuePriceLookup(prices)

	quotes := lookup("deepseek-v4.1-flash", "ds-flash", firstCapture.Add(time.Hour).UnixMilli())
	if quotes.Provider == nil || quotes.Provider.Input == nil || *quotes.Provider.Input != 1.5 ||
		quotes.Provider.Hit == nil || *quotes.Provider.Hit != 0.3 || quotes.Provider.Output == nil || *quotes.Provider.Output != 3 ||
		quotes.Provider.EffectiveMS != firstCapture.UnixMilli() {
		t.Fatalf("first capture quotes=%+v", quotes.Provider)
	}
	if quotes.Low == nil || quotes.High == nil {
		t.Fatalf("dated DeepSeek quotes missing: %+v", quotes)
	}
	quotes = lookup("deepseek-v4.1-flash", "ds-flash", secondCapture.Add(time.Hour).UnixMilli())
	if quotes.Provider == nil || quotes.Provider.Input == nil || *quotes.Provider.Input != 2 || quotes.Provider.EffectiveMS != secondCapture.UnixMilli() {
		t.Fatalf("second capture quotes=%+v", quotes.Provider)
	}
	// A bucket before every retained capture stays unpriced; the later capture
	// is never backdated.
	quotes = lookup("deepseek-v4.1-flash", "ds-flash", firstCapture.Add(-time.Hour).UnixMilli())
	if quotes.Provider != nil {
		t.Fatalf("provider price was backdated: %+v", quotes.Provider)
	}
	if quotes.Low == nil || quotes.High == nil {
		t.Fatalf("DeepSeek price should remain available: %+v", quotes)
	}
	// The same early bucket is reported as an explicit bounded-history limit.
	oldReads := []quotavalue.Read{{Deltas: []quotavalue.Delta{{
		ModelID: "deepseek-v4.1-flash", Upstream: "ds-flash", BucketMS: firstCapture.Add(-time.Hour).UnixMilli(),
	}}}}
	if _, limited := quotaValueProviderPrices(catalog, provider, true, oldReads); !limited {
		t.Fatal("usage before the retained history was not reported")
	}
	// An untrusted identity never asks the catalog at all.
	calls := len(catalog.calls)
	if prices, limited := quotaValueProviderPrices(catalog, provider, false, reads); prices != nil || limited || len(catalog.calls) != calls {
		t.Fatalf("untrusted lookup prices=%v limited=%v calls=%v", prices, limited, catalog.calls)
	}
}

func TestQuotaValueForControlWiresStoreAndEstimate(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeQuotaValueStore{
		choices:  []quotavalue.Choice{{Provider: "acme", Vendor: "opencode-go", Window: "rolling"}},
		evidence: quotavalue.Evidence{Provider: "acme", Vendor: "opencode-go", Window: "rolling"},
	}
	api := quotaValueForControl(fakeStore, nil, &fakeQuotaValueCatalog{})
	choices, err := api.Choices(context.Background())
	if err != nil || len(choices) != 1 || choices[0].Provider != "acme" {
		t.Fatalf("choices=%+v err=%v", choices, err)
	}
	query := control.QuotaValueQuery{Provider: "acme", Window: "rolling", FromMS: now.Add(-93 * 24 * time.Hour).UnixMilli(), ToMS: now.UnixMilli()}
	result, err := api.Detail(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fakeStore.got, [4]any{"acme", "rolling", query.FromMS, query.ToMS}) {
		t.Fatalf("store query=%v", fakeStore.got)
	}
	if result.Provider != "acme" || result.Window != "rolling" || result.FromMS != query.FromMS || result.ToMS != query.ToMS {
		t.Fatalf("result=%+v", result)
	}
}

func quotaValueHasLimitation(result quotavalue.Result, want string) bool {
	for _, limitation := range result.Limitations {
		if limitation == want {
			return true
		}
	}
	return false
}

// TestQuotaValueRejectsRetiredOrChangedIdentity pins the two leakage paths: a
// retired sequence must not look live, and a reused provider id whose current
// vendor/base differs must not inherit the retired account's catalog prices.
func TestQuotaValueRejectsRetiredOrChangedIdentity(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	reset := now.Add(4 * time.Hour).UnixMilli()
	observation := func(percent float64) *quotavalue.Observation {
		return &quotavalue.Observation{Unit: "percent", UsedPercent: quotaValueTestFloat(percent), Limit: quotaValueTestFloat(100), ResetMS: &reset}
	}
	evidence := quotavalue.Evidence{
		Provider: "acme", Vendor: "opencode-go", Window: "rolling", Active: true, SequenceID: 1,
		Reads: []quotavalue.Read{
			{AtMS: now.Add(-2 * time.Hour).UnixMilli(), Observation: observation(5)},
			{AtMS: now.Add(-time.Hour).UnixMilli(), FromMS: quotaValueTestInt(now.Add(-2 * time.Hour).UnixMilli()), Observation: observation(20), Deltas: []quotavalue.Delta{{
				ModelID: "deepseek-v4.1-flash", Upstream: "upstream", BucketMS: now.Add(-time.Hour).UnixMilli(),
			}}},
		},
	}
	price := modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("1"), CacheRead: quotaValueTestString("0.1"), Output: quotaValueTestString("2")}
	t.Setenv("QUOTA_VALUE_TEST_KEY", "synthetic-quota-value-key")
	query := control.QuotaValueQuery{Provider: "acme", Window: "rolling", FromMS: now.Add(-93 * 24 * time.Hour).UnixMilli(), ToMS: now.UnixMilli()}
	run := func(base string, active bool, captured time.Time) (quotavalue.Result, *fakeQuotaValueCatalog) {
		t.Helper()
		candidate := evidence
		candidate.Active = active
		provider := configured.ProviderSpec{
			ID: "acme", Name: "Acme", API: "openai-compatible", BaseURL: base,
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_VALUE_TEST_KEY"},
			Models:     map[string]configured.ModelSpec{"router-flash": {Limit: configured.Limit{Context: 1, Output: 1}, WireModel: "upstream"}},
		}
		catalog := &fakeQuotaValueCatalog{history: []modelcatalog.DatedListPrice{{CapturedAtMS: captured.UnixMilli(), Price: &price}}}
		sampler := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, samplingRuntime(t, provider))
		sampler.Seed(context.Background())
		api := quotaValueForControl(&fakeQuotaValueStore{evidence: candidate}, sampler, catalog)
		result, err := api.Detail(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		return result, catalog
	}

	// Retired sequence: readings stay in Cycles, but no live current view and
	// no price lookup at all.
	retired, catalog := run("https://opencode.ai/zen/go/v1", false, now.Add(-3*time.Hour))
	if retired.Current != nil || len(retired.Cycles) == 0 {
		t.Fatalf("retired current=%+v cycles=%d", retired.Current, len(retired.Cycles))
	}
	if len(catalog.calls) != 0 || !quotaValueHasLimitation(retired, "quota_sequence_retired") {
		t.Fatalf("retired calls=%v limitations=%v", catalog.calls, retired.Limitations)
	}

	// Same provider id now points at another vendor: the old OpenCode evidence
	// must not borrow Zro's current catalog price.
	changed, catalog := run("https://zro.moonmath.ai/v1", true, now.Add(-3*time.Hour))
	if changed.Current != nil || len(changed.Cycles) == 0 {
		t.Fatalf("changed current=%+v cycles=%d", changed.Current, len(changed.Cycles))
	}
	if len(catalog.calls) != 0 || !quotaValueHasLimitation(changed, "provider_identity_unverified") {
		t.Fatalf("changed calls=%v limitations=%v", catalog.calls, changed.Limitations)
	}

	// Active and still matching the configured identity: the live view and the
	// captured price are allowed, and no identity limitation is emitted.
	live, catalog := run("https://opencode.ai/zen/go/v1", true, now.Add(-3*time.Hour))
	if live.Current == nil || len(catalog.calls) != 1 {
		t.Fatalf("live current=%+v calls=%v", live.Current, catalog.calls)
	}
	if quotaValueHasLimitation(live, "quota_sequence_retired") || quotaValueHasLimitation(live, "provider_identity_unverified") ||
		quotaValueHasLimitation(live, "provider_price_history_limited") {
		t.Fatalf("live limitations=%v", live.Limitations)
	}

	// A current identity whose retained capture starts after the used bucket
	// says so explicitly instead of backdating that capture.
	limited, catalog := run("https://opencode.ai/zen/go/v1", true, now)
	if limited.Current == nil || len(catalog.calls) != 1 || !quotaValueHasLimitation(limited, "provider_price_history_limited") {
		t.Fatalf("limited current=%+v calls=%v limitations=%v", limited.Current, catalog.calls, limited.Limitations)
	}
}

func TestQuotaValueFailureMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrQuotaWindowNotFound, http.StatusNotFound, "quota_value_not_found"},
		{store.ErrQuotaEvidenceLimit, http.StatusUnprocessableEntity, "quota_value_limit"},
		{&store.Error{Code: store.CodeInvalidInput}, http.StatusBadRequest, "invalid_request"},
		{errors.New("other"), http.StatusServiceUnavailable, "quota_value_unavailable"},
	} {
		var configError *control.ConfigError
		if !errors.As(quotaValueFailure(tc.err), &configError) || configError.Status != tc.status || configError.Code != tc.code {
			t.Fatalf("%v mapped to %+v", tc.err, configError)
		}
	}
}

func TestQuotaValueProviderRateRejectsMixedCurrencyAndMalformedPrice(t *testing.T) {
	valid := modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("1"), Output: quotaValueTestString("2")}
	if rate, ok := quotaValueProviderRate(valid); !ok || rate.Input == nil || rate.Hit != nil || rate.Output == nil {
		t.Fatalf("valid partial rate=%+v ok=%v", rate, ok)
	}
	for _, price := range []modelcatalog.ListPrice{
		{Currency: "EUR", PerTokens: 1_000_000, Input: quotaValueTestString("1")},
		{Currency: "USD", PerTokens: 1000, Input: quotaValueTestString("1")},
		{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("not-a-number")},
		{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("-1")},
		{Currency: "USD", PerTokens: 1_000_000},
	} {
		if _, ok := quotaValueProviderRate(price); ok {
			t.Fatalf("accepted price %+v", price)
		}
	}
}
