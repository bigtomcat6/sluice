package app

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/session"
	"sluice/internal/store"
)

// usageValueProvider builds one configured provider for the estimate seam. The
// models map is copied so each test can assert the exact compile-time default
// wiring without leaking across cases.
func usageValueProvider(id, base, api string, models map[string]configured.ModelSpec) configured.ProviderSpec {
	if api == "" {
		api = "openai-compatible"
	}
	if models == nil {
		models = map[string]configured.ModelSpec{}
	}
	for modelID, spec := range models {
		if spec.Limit.Context < 1 {
			spec.Limit.Context = 1
		}
		if spec.Limit.Output < 1 {
			spec.Limit.Output = 1
		}
		models[modelID] = spec
	}
	return configured.ProviderSpec{
		ID: id, Name: id, API: api, BaseURL: base,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "USAGE_VALUE_TEST_KEY"},
		Models:     models,
	}
}

func usageValueRuntime(t *testing.T, providers ...configured.ProviderSpec) *session.Runtime {
	t.Helper()
	return samplingRuntime(t, providers...)
}

type fakeUsageValueStore struct {
	groups       []store.UsageValueGroup
	err          error
	calls        int
	gotProviders []string
	gotCutoff    time.Time
}

func (f *fakeUsageValueStore) ReadUsageValueGroups(_ context.Context, providers []string, cutoff time.Time) ([]store.UsageValueGroup, error) {
	f.calls++
	f.gotProviders = append([]string(nil), providers...)
	f.gotCutoff = cutoff
	return f.groups, f.err
}

type fakeUsageValueCatalog struct {
	histories     map[string][]modelcatalog.DatedListPrice
	baseCalls     []string
	upstreamCalls []string
}

func (f *fakeUsageValueCatalog) CaptureListPriceHistory(base string) func(string) []modelcatalog.DatedListPrice {
	f.baseCalls = append(f.baseCalls, base)
	return func(upstream string) []modelcatalog.DatedListPrice {
		f.upstreamCalls = append(f.upstreamCalls, base+"\x00"+upstream)
		if f.histories == nil {
			return nil
		}
		return f.histories[base+"\x00"+upstream]
	}
}

func usageValuePrice(price *modelcatalog.ListPrice, captured time.Time) modelcatalog.DatedListPrice {
	entry := modelcatalog.DatedListPrice{CapturedAtMS: captured.UnixMilli()}
	if price != nil {
		entry.Price = price
	}
	return entry
}

func usageValueUSDPrice(input, cacheRead, output, cacheWrite string) *modelcatalog.ListPrice {
	price := &modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000}
	if input != "" {
		price.Input = quotaValueTestString(input)
	}
	if cacheRead != "" {
		price.CacheRead = quotaValueTestString(cacheRead)
	}
	if output != "" {
		price.Output = quotaValueTestString(output)
	}
	if cacheWrite != "" {
		price.CacheWrite = quotaValueTestString(cacheWrite)
	}
	return price
}

// usageValueTermTokens builds one knowledge profile with explicit per-term
// candidate counts. CachePairValid is proved only by the prompt/cached terms.
func usageValueTermTokens(candidates, prompt, cached, output, promptKnown, cachedKnown, outputKnown int64) store.UsageValueTokens {
	tokens := store.UsageValueTokens{
		Candidates: candidates, Prompt: prompt, Cached: cached, Output: output,
		PromptKnown: promptKnown, CachedKnown: cachedKnown, OutputKnown: outputKnown,
		Valid: true,
	}
	tokens.Known = promptKnown == candidates && cachedKnown == candidates && outputKnown == candidates
	tokens.CachePairValid = promptKnown == candidates && cachedKnown == candidates && cached <= prompt
	return tokens
}

func usageValueKnownTokens(candidates, prompt, cached, output int64) store.UsageValueTokens {
	return usageValueTermTokens(candidates, prompt, cached, output, candidates, candidates, candidates)
}

func usageValueAmountUSD(value float64) *float64 { return &value }

func usageValueAssertAmount(t *testing.T, got control.UsageValueAmount, status string, usd *float64) {
	t.Helper()
	if got.Status != status {
		t.Fatalf("status = %q, want %q", got.Status, status)
	}
	if usd == nil {
		if got.USD != nil {
			t.Fatalf("USD = %v, want null", *got.USD)
		}
		return
	}
	if got.USD == nil {
		t.Fatalf("USD is null, want %v", *usd)
	}
	if math.Abs(*got.USD-*usd) > 1e-9 {
		t.Fatalf("USD = %v, want %v", *got.USD, *usd)
	}
}

func TestUsageValueForControlPricesBothPeriods(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(3, 1_000_000, 200_000, 100_000),
		Last30Days: usageValueKnownTokens(1, 500_000, 100_000, 50_000),
	}}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		"https://acme.example/v1\x00wire-flash": {
			usageValuePrice(usageValueUSDPrice("2", "0.5", "4", ""), now),
		},
	}}
	provider := usageValueProvider("acme", "https://acme.example/v1", "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	nowCalls := 0
	read := usageValueForControl(fakeStore, runtime, catalog, func() time.Time {
		nowCalls++
		return now
	})
	response, err := read(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if nowCalls != 1 {
		t.Fatalf("now calls = %d, want 1", nowCalls)
	}
	if fakeStore.calls != 1 {
		t.Fatalf("store calls = %d, want 1", fakeStore.calls)
	}
	if !reflect.DeepEqual(fakeStore.gotProviders, []string{"acme"}) {
		t.Fatalf("providers = %v", fakeStore.gotProviders)
	}
	if !fakeStore.gotCutoff.Equal(now) {
		t.Fatalf("cutoff = %v, want %v", fakeStore.gotCutoff, now)
	}
	if len(response.Accounts) != 1 || response.Accounts[0].ProviderID != "acme" {
		t.Fatalf("accounts = %+v", response.Accounts)
	}
	account := response.Accounts[0]
	usageValueAssertAmount(t, account.Cumulative, "complete", usageValueAmountUSD(2.1))
	usageValueAssertAmount(t, account.Last30Days, "complete", usageValueAmountUSD(1.05))
	if !reflect.DeepEqual(catalog.baseCalls, []string{"https://acme.example/v1"}) {
		t.Fatalf("catalog base calls = %v", catalog.baseCalls)
	}
	if !reflect.DeepEqual(catalog.upstreamCalls, []string{"https://acme.example/v1\x00wire-flash"}) {
		t.Fatalf("catalog upstream calls = %v", catalog.upstreamCalls)
	}
}

func TestUsageValueForControlUsesNewestCaptureOnly(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	older := usageValuePrice(usageValueUSDPrice("1", "0.1", "2", ""), now.Add(-24*time.Hour))
	newest := usageValuePrice(nil, now)
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
		Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
	}}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		"https://acme.example/v1\x00wire-flash": {older, newest},
	}}
	provider := usageValueProvider("acme", "https://acme.example/v1", "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	account := response.Accounts[0]
	// The newest capture is a nil-price barrier; the older valid price must not
	// be backdated into the current estimate.
	usageValueAssertAmount(t, account.Cumulative, "unavailable", nil)
	usageValueAssertAmount(t, account.Last30Days, "unavailable", nil)
}

func TestUsageValueForControlFiltersQuotaAndCanonicalProviders(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeUsageValueStore{}
	catalog := &fakeUsageValueCatalog{}
	providers := []configured.ProviderSpec{
		usageValueProvider("acme", "https://acme.example/v1", "openai-compatible",
			map[string]configured.ModelSpec{"m": {WireModel: "wire-m"}}),
		// quota.Supported reports true for this exact base, so it must be
		// excluded from the additive account list.
		usageValueProvider("opencode", "https://opencode.ai/zen/go/v1", "openai-compatible",
			map[string]configured.ModelSpec{"m": {WireModel: "wire-m"}}),
		// The canonical OpenDesign base is not quota.Supported by the fixed
		// readers, but the Core's separate login coordinator gives it quota
		// evidence, so it is excluded by the same canonicalization the quota
		// path uses.
		usageValueProvider("opendesign", modelcatalog.OpenDesignBaseURL, "openai-compatible",
			map[string]configured.ModelSpec{"m": {WireModel: "wire-m"}}),
	}
	runtime := usageValueRuntime(t, providers...)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(response.Accounts) != 1 || response.Accounts[0].ProviderID != "acme" {
		t.Fatalf("accounts = %+v", response.Accounts)
	}
	if !reflect.DeepEqual(fakeStore.gotProviders, []string{"acme"}) {
		t.Fatalf("store providers = %v", fakeStore.gotProviders)
	}
	if len(catalog.baseCalls) != 0 {
		t.Fatalf("catalog was queried for a no-usage provider: %v", catalog.baseCalls)
	}
}

func TestUsageValueForControlEmptyVersusStoreFailure(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	provider := usageValueProvider("acme", "https://acme.example/v1", "openai-compatible",
		map[string]configured.ModelSpec{"m": {WireModel: "wire-m"}})
	runtime := usageValueRuntime(t, provider)
	catalog := &fakeUsageValueCatalog{}

	emptyStore := &fakeUsageValueStore{}
	response, err := usageValueForControl(emptyStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("empty read: %v", err)
	}
	if len(response.Accounts) != 1 {
		t.Fatalf("empty accounts = %+v", response.Accounts)
	}
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(0))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(0))
	if len(catalog.baseCalls) != 0 {
		t.Fatalf("empty store still queried the catalog: %v", catalog.baseCalls)
	}

	failingStore := &fakeUsageValueStore{err: errors.New("private db failure")}
	response, err = usageValueForControl(failingStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err == nil {
		t.Fatal("store failure was converted into a successful estimate")
	}
	if len(response.Accounts) != 0 {
		t.Fatalf("failing accounts = %+v", response.Accounts)
	}
	// A store failure must reach the existing control 503/no-store path, not
	// replace the GUI's last good state with unavailable placeholder rows.
	if len(catalog.baseCalls) != 0 {
		t.Fatalf("failing store still queried the catalog: %v", catalog.baseCalls)
	}
}

func TestUsageValueForControlUsesCurrentModelMapping(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
		Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
	}}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		"https://acme.example/v1\x00new-wire": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
	}}
	provider := usageValueProvider("acme", "https://acme.example/v1", "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "new-wire"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// The estimate uses the current saved model mapping for both retained and
	// archived evidence; a historical dispatch wire is not a pricing barrier.
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(3))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(3))
	if !reflect.DeepEqual(catalog.upstreamCalls, []string{"https://acme.example/v1\x00new-wire"}) {
		t.Fatalf("catalog upstream calls = %v", catalog.upstreamCalls)
	}
}

func TestUsageValueForControlCacheWriteRules(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	group := store.UsageValueGroup{
		ProviderID: "acme", ModelID: "claude",
		Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
		Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
	}

	t.Run("anthropic missing write rate", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{group}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00claude-wire": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		}}
		provider := usageValueProvider("acme", base, "anthropic-messages",
			map[string]configured.ModelSpec{"claude": {WireModel: "claude-wire"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// Anthropic's non-read input includes cache writes. Without a proven
		// write rate the estimate cannot be exact, so it is left unknown.
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
	})

	t.Run("anthropic equal write rate", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{group}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00claude-wire": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", "3"), now)},
		}}
		provider := usageValueProvider("acme", base, "anthropic-messages",
			map[string]configured.ModelSpec{"claude": {WireModel: "claude-wire"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(3))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(3))
	})

	t.Run("anthropic different write rate", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{group}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00claude-wire": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", "3.75"), now)},
		}}
		provider := usageValueProvider("acme", base, "anthropic-messages",
			map[string]configured.ModelSpec{"claude": {WireModel: "claude-wire"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
	})

	t.Run("non-anthropic without write quote", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(3))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(3))
	})

	t.Run("chat distinct write rate keeps known cached and output", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 200_000, 500_000),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 200_000, 500_000),
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("2", "0.5", "4", "3"), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// The non-read prompt contains an unpriced write split, so input is
		// undecidable; cached (0.1) and output (2) remain exactly priceable.
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(2.1))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(2.1))
	})

	t.Run("chat equal write rate stays complete", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 200_000, 500_000),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 200_000, 500_000),
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("2", "0.5", "4", "2"), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(3.7))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(3.7))
	})
}

func TestUsageValueForControlPartialSum(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{
		{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
		},
		{
			ProviderID: "acme", ModelID: "router-other",
			Cumulative: usageValueKnownTokens(1, 500_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 500_000, 0, 0),
		},
	}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		// wire-other has no capture at all: the group is a known unpriceable.
	}}
	provider := usageValueProvider("acme", base, "openai-compatible",
		map[string]configured.ModelSpec{
			"router-flash": {WireModel: "wire-flash"},
			"router-other": {WireModel: "wire-other"},
		})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(3))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(3))
}

func TestUsageValueForControlMissingSiblingKeepsKnownSubgroup(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{
		{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
		},
		{
			// Same model identity, but the dispatched attempt has no usage.
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueTermTokens(1, 0, 0, 0, 0, 0, 0),
			Last30Days: usageValueTermTokens(1, 0, 0, 0, 0, 0, 0),
		},
	}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
	}}
	provider := usageValueProvider("acme", base, "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// The fully known subgroup remains priced; the missing sibling is explicit
	// partial, never a reason to erase the known record.
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(3))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(3))
}

func TestUsageValueForControlUnknownCountsAndMissingModel(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"

	t.Run("incomplete output keeps known input", func(t *testing.T) {
		tokens := usageValueTermTokens(1, 1_000_000, 0, 0, 1, 1, 0)
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: tokens,
			Last30Days: tokens,
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// Prompt and cache are complete; output is unknown, so the known input
		// contribution survives with an explicit partial status.
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(3))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(3))
	})

	t.Run("all terms unknown is not zero", func(t *testing.T) {
		tokens := usageValueTermTokens(1, 0, 0, 0, 0, 0, 0)
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: tokens,
			Last30Days: tokens,
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
	})

	t.Run("archived mixed terms keep only complete output", func(t *testing.T) {
		tokens := usageValueTermTokens(2, 17, 2, 8, 2, 1, 2)
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: tokens,
			Last30Days: tokens,
		}}}
		catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
			base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
		}}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// Output covers both candidates and prices exactly. The cached count
		// covers only one candidate, so neither a partial cache amount nor a
		// non-read input split may be inferred.
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(0.00012))
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(0.00012))
	})

	t.Run("missing model", func(t *testing.T) {
		fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
			ProviderID: "acme", ModelID: "ghost",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
		}}}
		catalog := &fakeUsageValueCatalog{}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		runtime := usageValueRuntime(t, provider)
		response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
		usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
	})

	t.Run("unknown protocol", func(t *testing.T) {
		// A compiled graph always carries a canonical protocol API, so the
		// unknown-protocol path is exercised at the valuation seam directly.
		group := store.UsageValueGroup{
			ProviderID: "acme", ModelID: "router-flash",
			Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
			Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
		}
		provider := usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
		value, status := usageValueGroupValue(group, group.Cumulative, provider, "unknown-protocol", false, nil)
		if status != usageValueUnavailable || value != 0 {
			t.Fatalf("unknown protocol value=%v status=%q", value, status)
		}
	})
}

func TestUsageValueForControlNoAccountsSkipsStore(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeUsageValueStore{}
	catalog := &fakeUsageValueCatalog{}
	provider := usageValueProvider("opencode", "https://opencode.ai/zen/go/v1", "openai-compatible",
		map[string]configured.ModelSpec{"m": {WireModel: "wire-m"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(response.Accounts) != 0 {
		t.Fatalf("accounts = %+v", response.Accounts)
	}
	if fakeStore.calls != 0 {
		t.Fatalf("store calls = %d, want 0", fakeStore.calls)
	}
	if len(catalog.baseCalls) != 0 {
		t.Fatalf("catalog calls = %v", catalog.baseCalls)
	}
}

func TestUsageValueForControlZeroTokenCandidatesAreExactZero(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(2, 0, 0, 0),
		Last30Days: usageValueKnownTokens(1, 0, 0, 0),
	}}}
	catalog := &fakeUsageValueCatalog{}
	provider := usageValueProvider("acme", base, "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(0))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(0))
	if len(catalog.baseCalls) != 0 {
		t.Fatalf("zero-token candidates still queried the catalog: %v", catalog.baseCalls)
	}
}

func TestUsageValueForControlUsesCurrentMappingForArchivedEvidence(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
		Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
	}}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
	}}
	provider := usageValueProvider("acme", base, "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Both archived and retained evidence use the exact current saved model
	// mapping; no historical wire is required and no neighbor is guessed.
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "complete", usageValueAmountUSD(3))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "complete", usageValueAmountUSD(3))
	if !reflect.DeepEqual(catalog.upstreamCalls, []string{base + "\x00wire-flash"}) {
		t.Fatalf("catalog upstream calls = %v", catalog.upstreamCalls)
	}
}

func TestUsageValueForControlNilCatalogDistinguishesEmptyFromUnknown(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
		Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
	}}}
	providers := []configured.ProviderSpec{
		usageValueProvider("acme", base, "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}}),
		usageValueProvider("empty", "https://empty.example/v1", "openai-compatible",
			map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}}),
	}
	runtime := usageValueRuntime(t, providers...)

	response, err := usageValueForControl(fakeStore, runtime, nil, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(response.Accounts) != 2 || response.Accounts[0].ProviderID != "acme" || response.Accounts[1].ProviderID != "empty" {
		t.Fatalf("accounts = %+v", response.Accounts)
	}
	// Usage with no catalog is unknown, while a provider with no usage at all
	// is a real zero. Both rows stay visible.
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
	usageValueAssertAmount(t, response.Accounts[1].Cumulative, "complete", usageValueAmountUSD(0))
	usageValueAssertAmount(t, response.Accounts[1].Last30Days, "complete", usageValueAmountUSD(0))
}

func TestUsageValueForControlInvalidCachePairIsUnpriced(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
		ProviderID: "acme", ModelID: "router-flash",
		Cumulative: usageValueTermTokens(1, 10, 99, 5, 1, 1, 1),
		Last30Days: usageValueTermTokens(1, 10, 99, 5, 1, 1, 1),
	}}}
	catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
		base + "\x00wire-flash": {usageValuePrice(usageValueUSDPrice("3", "0.3", "15", ""), now)},
	}}
	provider := usageValueProvider("acme", base, "openai-compatible",
		map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
	runtime := usageValueRuntime(t, provider)

	response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// The prompt/cached split is invalid, so input stays unpriced. Cached and
	// output remain independently exact and keep the group explicitly partial.
	usageValueAssertAmount(t, response.Accounts[0].Cumulative, "partial", usageValueAmountUSD(0.0001047))
	usageValueAssertAmount(t, response.Accounts[0].Last30Days, "partial", usageValueAmountUSD(0.0001047))
}

func TestUsageValueForControlRejectsNonUSDOrWrongUnitPrice(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	const base = "https://acme.example/v1"
	for name, price := range map[string]*modelcatalog.ListPrice{
		"eur":       {Currency: "EUR", PerTokens: 1_000_000, Input: quotaValueTestString("3")},
		"per-token": {Currency: "USD", PerTokens: 1, Input: quotaValueTestString("3")},
		"negative":  {Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("-3")},
	} {
		t.Run(name, func(t *testing.T) {
			fakeStore := &fakeUsageValueStore{groups: []store.UsageValueGroup{{
				ProviderID: "acme", ModelID: "router-flash",
				Cumulative: usageValueKnownTokens(1, 1_000_000, 0, 0),
				Last30Days: usageValueKnownTokens(1, 1_000_000, 0, 0),
			}}}
			catalog := &fakeUsageValueCatalog{histories: map[string][]modelcatalog.DatedListPrice{
				base + "\x00wire-flash": {usageValuePrice(price, now)},
			}}
			provider := usageValueProvider("acme", base, "openai-compatible",
				map[string]configured.ModelSpec{"router-flash": {WireModel: "wire-flash"}})
			runtime := usageValueRuntime(t, provider)
			response, err := usageValueForControl(fakeStore, runtime, catalog, func() time.Time { return now })(context.Background())
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			usageValueAssertAmount(t, response.Accounts[0].Cumulative, "unavailable", nil)
			usageValueAssertAmount(t, response.Accounts[0].Last30Days, "unavailable", nil)
		})
	}
}

func TestUsageValueForControlNilRuntime(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	fakeStore := &fakeUsageValueStore{}
	catalog := &fakeUsageValueCatalog{}
	response, err := usageValueForControl(fakeStore, nil, catalog, func() time.Time { return now })(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(response.Accounts) != 0 {
		t.Fatalf("accounts = %+v", response.Accounts)
	}
	if fakeStore.calls != 0 {
		t.Fatalf("store calls = %d, want 0", fakeStore.calls)
	}
}
