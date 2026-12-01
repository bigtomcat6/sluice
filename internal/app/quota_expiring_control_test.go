package app

import (
	"context"
	"crypto/sha256"
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/quota"
	"sluice/internal/quotavalue"
	"sluice/internal/session"
)

type fakeQuotaExpiringIdentities struct {
	values map[string]quotaTrustedIdentity
}

func (f *fakeQuotaExpiringIdentities) trustedIdentities(context.Context, *configured.View) map[string]quotaTrustedIdentity {
	return maps.Clone(f.values)
}

type fakeQuotaExpiringCache struct {
	reports []quotaExpiringCachedReport
	scopes  []quota.CacheScope
}

type quotaExpiringCachedReport struct {
	scope  quota.CacheScope
	report quota.Report
}

func (f *fakeQuotaExpiringCache) Cached(scope quota.CacheScope) (quota.Report, bool) {
	f.scopes = append(f.scopes, scope)
	for _, entry := range f.reports {
		if entry.scope == scope {
			return entry.report, true
		}
	}
	return quota.Report{}, false
}

type fakeQuotaExpiringEstimator struct {
	values  map[string]float64
	scopes  []quota.CacheScope
	calls   int
	missing map[string]bool
	onRead  func()
}

func (f *fakeQuotaExpiringEstimator) unitValueUSD(_ context.Context, spec configured.ProviderSpec, scope quota.CacheScope, window quota.Window, _ int64, _ time.Time) *float64 {
	f.calls++
	f.scopes = append(f.scopes, scope)
	if f.onRead != nil {
		f.onRead()
	}
	key := spec.ID + "\x00" + window.ID
	if f.missing[key] {
		return nil
	}
	value, ok := f.values[key]
	if !ok {
		return nil
	}
	return &value
}

func quotaExpiringTestFloat(value float64) *float64    { return &value }
func quotaExpiringTestInt(value int64) *int64          { return &value }
func quotaExpiringTestTime(value time.Time) *time.Time { return &value }
func quotaExpiringTestIdentity(provider string) quotaTrustedIdentity {
	return quotaTrustedIdentity{
		digest:   sha256.Sum256([]byte(provider + "\x00expiring-test")),
		sequence: 1,
	}
}

func quotaExpiringTestView(t *testing.T, providers []configured.ProviderSpec, revision string) (*configured.View, *session.Runtime) {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr: "127.0.0.1:18101", ControlAddr: "127.0.0.1:18102", Schema4: true, Providers: providers,
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, revision)
	if err != nil {
		t.Fatal(err)
	}
	return view, session.NewRuntime(view)
}

func quotaExpiringProvider(id, name, base, digest string) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID: id, Name: name, API: "openai-compatible", BaseURL: base,
		Credential:       credentials.Ref{Kind: credentials.KindEnv, Env: strings.ToUpper(id) + "_KEY"},
		CredentialDigest: digest,
		Models:           map[string]configured.ModelSpec{"m": {WireModel: "m", Limit: configured.Limit{Context: 1000, Output: 100}}},
	}
}

func quotaExpiringReport(provider, vendor, revision string, checkedAt time.Time, windows ...quota.Window) quota.Report {
	updated := checkedAt
	return quota.Report{
		Provider: provider, Vendor: vendor, ConfigRevision: revision, Status: "ready",
		CheckedAt: checkedAt, UpdatedAt: &updated, Windows: windows,
	}
}

func quotaExpiringScopeFor(spec configured.ProviderSpec, identity quotaTrustedIdentity, revision string) quota.CacheScope {
	return quota.CacheScope{
		Provider:            spec.ID,
		BaseURL:             spec.BaseURL,
		Vendor:              quota.Vendor(spec.BaseURL),
		ConfigRevision:      revision,
		Credential:          spec.Credential,
		CredentialDigest:    spec.CredentialDigest,
		BindingRevision:     identity.binding,
		ResolvedIdentity:    identity.digest,
		HasResolvedIdentity: true,
	}
}

func TestQuotaExpiringControlListsSoonestFirstAndFiltersWithinHours(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	revision := strings.Repeat("a", 64)
	providers := []configured.ProviderSpec{
		quotaExpiringProvider("p1", "Alpha", "https://opencode.ai/zen/go/v1", ""),
		quotaExpiringProvider("p2", "Beta", "https://opencode.ai/zen/go/v1", ""),
		quotaExpiringProvider("p3", "Gamma", "https://opencode.ai/zen/go/v1", ""),
	}
	view, _ := quotaExpiringTestView(t, providers, revision)
	identities := &fakeQuotaExpiringIdentities{values: map[string]quotaTrustedIdentity{
		"p1": quotaExpiringTestIdentity("p1"),
		"p2": quotaExpiringTestIdentity("p2"),
		"p3": quotaExpiringTestIdentity("p3"),
	}}
	vendor := quota.Vendor(providers[0].BaseURL)
	cache := &fakeQuotaExpiringCache{reports: []quotaExpiringCachedReport{
		{scope: quotaExpiringScopeFor(providers[0], identities.values["p1"], revision), report: quotaExpiringReport("p1", vendor, revision, now.Add(-time.Minute),
			quota.Window{ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(59), ResetsAt: quotaExpiringTestTime(now.Add(6 * time.Hour))})},
		{scope: quotaExpiringScopeFor(providers[1], identities.values["p2"], revision), report: quotaExpiringReport("p2", vendor, revision, now.Add(-time.Minute),
			quota.Window{ID: "monthly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(78), ResetsAt: quotaExpiringTestTime(now.Add(72 * time.Hour))})},
		{scope: quotaExpiringScopeFor(providers[2], identities.values["p3"], revision), report: quotaExpiringReport("p3", vendor, revision, now.Add(-time.Minute),
			quota.Window{ID: "rolling", Unit: "percent", UsedPercent: quotaExpiringTestFloat(20), ResetsAt: quotaExpiringTestTime(now.Add(2 * time.Hour))})},
	}}
	estimator := &fakeQuotaExpiringEstimator{values: map[string]float64{"p3\x00rolling": 15}}
	control := &quotaExpiringControl{loadView: func(context.Context) (*configured.View, bool) { return view, true }, cache: cache, identities: identities, estimator: estimator, now: func() time.Time { return now }}
	windows, err := control.list(context.Background(), 168)
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != 3 {
		t.Fatalf("within 168 windows=%+v", windows)
	}
	if got := []string{windows[0].Provider, windows[1].Provider, windows[2].Provider}; got[0] != "p3" || got[1] != "p1" || got[2] != "p2" {
		t.Fatalf("order=%v", got)
	}
	if got := []string{windows[0].Period, windows[1].Period, windows[2].Period}; got[0] != "short" || got[1] != "week" || got[2] != "month" {
		t.Fatalf("periods=%v", got)
	}
	if windows[0].ProviderName != "Gamma" || windows[0].UsedPercent != 20 ||
		windows[0].ResetsAt != now.Add(2*time.Hour).Format(time.RFC3339) {
		t.Fatalf("first row=%+v", windows[0])
	}
	if windows[0].CheckedAt != now.Add(-time.Minute).Format(time.RFC3339) || windows[0].Stale {
		t.Fatalf("checked/stale=%v %v", windows[0].CheckedAt, windows[0].Stale)
	}
	if windows[0].RemainingValueUSD == nil || math.Abs(*windows[0].RemainingValueUSD-12) > 1e-9 {
		t.Fatalf("p3 value=%v", windows[0].RemainingValueUSD)
	}
	for index, scope := range cache.scopes {
		if !scope.HasResolvedIdentity || scope.ResolvedIdentity == ([32]byte{}) {
			t.Fatalf("scope %d has no resolved identity: %+v", index, scope)
		}
		if scope.Vendor != vendor || scope.Credential.Kind != credentials.KindEnv {
			t.Fatalf("scope %d lost identity: %+v", index, scope)
		}
	}

	soon, err := control.list(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(soon) != 1 || soon[0].Provider != "p3" || soon[0].RemainingValueUSD == nil || math.Abs(*soon[0].RemainingValueUSD-12) > 1e-9 {
		t.Fatalf("within 5=%+v", soon)
	}
}

func TestQuotaExpiringControlUsesObservationTimeAndUnitValue(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	revision := strings.Repeat("b", 64)
	providers := []configured.ProviderSpec{
		quotaExpiringProvider("p1", "Alpha", "https://opencode.ai/zen/go/v1", ""),
		quotaExpiringProvider("p2", "Beta", "https://opencode.ai/zen/go/v1", ""),
	}
	view, _ := quotaExpiringTestView(t, providers, revision)
	identities := &fakeQuotaExpiringIdentities{values: map[string]quotaTrustedIdentity{
		"p1": quotaExpiringTestIdentity("p1"), "p2": quotaExpiringTestIdentity("p2"),
	}}
	vendor := quota.Vendor(providers[0].BaseURL)
	// p1's last read attempt was 25m ago but its observation is 19m old: the
	// row is not stale. p2's observation is only 19m old by CheckedAt but its
	// UpdatedAt is 25m old: the row is stale.
	observed69 := now.Add(-19 * time.Minute)
	observed69p2 := now.Add(-25 * time.Minute)
	cache := &fakeQuotaExpiringCache{reports: []quotaExpiringCachedReport{
		{scope: quotaExpiringScopeFor(providers[0], identities.values["p1"], revision), report: quota.Report{
			Provider: "p1", Vendor: vendor, ConfigRevision: revision, Status: "ready",
			CheckedAt: now.Add(-25 * time.Minute), UpdatedAt: &observed69,
			Windows: []quota.Window{{ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(59), ResetsAt: quotaExpiringTestTime(now.Add(6 * time.Hour))}},
		}},
		{scope: quotaExpiringScopeFor(providers[1], identities.values["p2"], revision), report: quota.Report{
			Provider: "p2", Vendor: vendor, ConfigRevision: revision, Status: "ready",
			CheckedAt: now.Add(-19 * time.Minute), UpdatedAt: &observed69p2,
			Windows: []quota.Window{{ID: "monthly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(78), ResetsAt: quotaExpiringTestTime(now.Add(72 * time.Hour))}},
		}},
	}}
	estimator := &fakeQuotaExpiringEstimator{values: map[string]float64{"p1\x00weekly": 30}}
	control := &quotaExpiringControl{loadView: func(context.Context) (*configured.View, bool) { return view, true }, cache: cache, identities: identities, estimator: estimator, now: func() time.Time { return now }}
	windows, err := control.list(context.Background(), 168)
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != 2 {
		t.Fatalf("windows=%+v", windows)
	}
	if !windows[1].Stale || windows[0].Stale {
		t.Fatalf("stale flags=%v %v", windows[0].Stale, windows[1].Stale)
	}
	if windows[0].CheckedAt != observed69.Format(time.RFC3339) || windows[1].CheckedAt != observed69p2.Format(time.RFC3339) {
		t.Fatalf("checked_at must be the observation time: %q %q", windows[0].CheckedAt, windows[1].CheckedAt)
	}
	if windows[0].RemainingValueUSD == nil || math.Abs(*windows[0].RemainingValueUSD-12.3) > 1e-9 {
		t.Fatalf("p1 value=%v", windows[0].RemainingValueUSD)
	}
}

func TestQuotaExpiringControlValueCacheIsPartitionedByAccount(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	revA := strings.Repeat("c", 64)
	digestA := strings.Repeat("1", 64)
	providerA := quotaExpiringProvider("p1", "Alpha", "https://opencode.ai/zen/go/v1", digestA)
	viewA, _ := quotaExpiringTestView(t, []configured.ProviderSpec{providerA}, revA)
	identitiesA := &fakeQuotaExpiringIdentities{values: map[string]quotaTrustedIdentity{"p1": quotaExpiringTestIdentity("p1")}}
	vendor := quota.Vendor(providerA.BaseURL)
	cache := &fakeQuotaExpiringCache{reports: []quotaExpiringCachedReport{
		{scope: quotaExpiringScopeFor(providerA, identitiesA.values["p1"], revA), report: quotaExpiringReport("p1", vendor, revA, now,
			quota.Window{ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(0), ResetsAt: quotaExpiringTestTime(now.Add(6 * time.Hour))})},
	}}
	estimator := &fakeQuotaExpiringEstimator{values: map[string]float64{"p1\x00weekly": 10}}
	current := viewA
	identities := identitiesA
	control := &quotaExpiringControl{loadView: func(context.Context) (*configured.View, bool) { return current, true }, cache: cache, identities: identities, estimator: estimator, now: func() time.Time { return now }}
	first, err := control.list(context.Background(), 168)
	if err != nil || len(first) != 1 || first[0].RemainingValueUSD == nil || math.Abs(*first[0].RemainingValueUSD-10) > 1e-9 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	if estimator.calls != 1 || estimator.scopes[0].ResolvedIdentity != identitiesA.values["p1"].digest {
		t.Fatalf("first estimator calls=%d scopes=%+v", estimator.calls, estimator.scopes)
	}
	if _, err := control.list(context.Background(), 168); err != nil {
		t.Fatal(err)
	}
	if estimator.calls != 1 {
		t.Fatalf("same identity recomputed: calls=%d", estimator.calls)
	}
	now = now.Add(11 * time.Minute)
	if _, err := control.list(context.Background(), 168); err != nil {
		t.Fatal(err)
	}
	if estimator.calls != 2 || estimator.scopes[1].ResolvedIdentity != identitiesA.values["p1"].digest {
		t.Fatalf("expired estimate was not recomputed under the same identity: calls=%d scopes=%+v", estimator.calls, estimator.scopes)
	}

	identitiesB := &fakeQuotaExpiringIdentities{values: map[string]quotaTrustedIdentity{
		// Same provider id, same source reference and revision, but a rotated
		// in-memory digest and sequence: account A's cache must not be reused.
		"p1": {digest: sha256.Sum256([]byte("p1\x00rotated")), sequence: 2},
	}}
	cache.reports = []quotaExpiringCachedReport{
		{scope: quotaExpiringScopeFor(providerA, identitiesB.values["p1"], revA), report: quotaExpiringReport("p1", vendor, revA, now,
			quota.Window{ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(10), ResetsAt: quotaExpiringTestTime(now.Add(6 * time.Hour))})},
	}
	control.identities = identitiesB
	third, err := control.list(context.Background(), 168)
	if err != nil || len(third) != 1 || third[0].RemainingValueUSD == nil || math.Abs(*third[0].RemainingValueUSD-9) > 1e-9 {
		t.Fatalf("third=%+v err=%v", third, err)
	}
	if estimator.calls != 3 || estimator.scopes[2].ResolvedIdentity != identitiesB.values["p1"].digest {
		t.Fatalf("rotated identity reused old value: calls=%d scopes=%+v", estimator.calls, estimator.scopes)
	}
}

func TestQuotaExpiringValueEstimatorRequiresMatchingSequence(t *testing.T) {
	now := time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)
	base := now.Add(-time.Hour).UnixMilli()
	reset := now.Add(4 * time.Hour)
	level := func(used float64) *quotavalue.Observation {
		return &quotavalue.Observation{Unit: "percent", UsedPercent: quotaExpiringTestFloat(used), Limit: quotaExpiringTestFloat(100), ResetMS: quotaExpiringTestInt(reset.UnixMilli())}
	}
	evidence := quotavalue.Evidence{
		SequenceID: 1, Provider: "p1", Vendor: "commandcode", Window: "rolling", Active: true,
		Reads: []quotavalue.Read{
			{AtMS: base, Observation: level(20), Deltas: []quotavalue.Delta{}},
			{AtMS: now.UnixMilli(), FromMS: quotaExpiringTestInt(base), Observation: level(30), Deltas: []quotavalue.Delta{{
				ModelID: "m", Upstream: "m", BucketMS: base, Requests: 1,
				Prompt: quotaExpiringTestInt(1_000_000), Cached: quotaExpiringTestInt(0), Output: quotaExpiringTestInt(0),
			}}},
		},
	}
	one, tenth, two := "1", "0.1", "2"
	catalog := &fakeQuotaValueCatalog{history: []modelcatalog.DatedListPrice{{
		CapturedAtMS: base,
		Price:        &modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: &one, CacheRead: &tenth, Output: &two},
	}}}
	provider := configured.ProviderSpec{
		ID: "p1", BaseURL: "https://api.commandcode.ai/provider/v1",
		Models: map[string]configured.ModelSpec{"m": {WireModel: "m"}},
	}
	store := &fakeQuotaValueStore{evidence: evidence}
	estimator := &quotaExpiringValueEstimator{store: store, catalog: catalog}
	scope := quota.CacheScope{Provider: "p1", BaseURL: provider.BaseURL, Vendor: "commandcode", ConfigRevision: strings.Repeat("e", 64), Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "TASK6_UNIT_TEST"}}
	value := estimator.unitValueUSD(context.Background(), provider, scope, quota.Window{ID: "rolling"}, 1, now)
	if value == nil || *value != 10 {
		t.Fatalf("unit value=%v", value)
	}
	// The row uses the current 30% usage against the $10 unit value: $7 now.
	// The reset forecast ($3) is deliberately not used for the row balance.
	if current := quotaExpiringRemainingValue(value, 30); current == nil || math.Abs(*current-7) > 1e-9 {
		t.Fatalf("current remaining value=%v", current)
	}
	if forecastLike := quotaExpiringRemainingValue(value, 70); forecastLike == nil || math.Abs(*forecastLike-3) > 1e-9 {
		t.Fatalf("forecast-like value=%v", forecastLike)
	}
	if value := estimator.unitValueUSD(context.Background(), provider, scope, quota.Window{ID: "rolling"}, 2, now); value != nil {
		t.Fatalf("retired sequence produced a unit value: %v", value)
	}
}

func TestQuotaExpiringControlReadsTheRealQuotaCacheWithoutASecondVendorRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	revision := strings.Repeat("e", 64)
	const syntheticKey = "expiring-test-key"
	provider := managedSamplingFixture(t, quotaExpiringProvider("p1", "Alpha", "https://opencode.ai/zen/go/v1", ""), syntheticKey)
	_, runtime := quotaExpiringTestView(t, []configured.ProviderSpec{provider}, revision)
	sampler := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, runtime)
	service := quota.New()
	service.SetCompletionObserver(sampler.Observe)
	reads := 0
	key := sha256.Sum256([]byte(syntheticKey))
	service.GetPrepared(ctx, quota.ReadRequest{
		Provider: provider.ID, ConfigRevision: revision, BaseURL: provider.BaseURL, Vendor: "opencode-go",
		Identity: key, ResolvedIdentity: key, Credential: provider.Credential, CredentialDigest: provider.CredentialDigest,
		Read: func(context.Context) quota.Report {
			reads++
			return quota.Report{Status: "ready", UpdatedAt: quotaExpiringTestTime(now), Windows: []quota.Window{{
				ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(59),
				ResetsAt: quotaExpiringTestTime(now.Add(6 * time.Hour)),
			}, {
				ID: "monthly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(59),
				ResetsAt: quotaExpiringTestTime(now.Add(72 * time.Hour)),
			}}}
		},
	}, false)
	if err := service.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sampler.processQueue(ctx)
	estimator := &fakeQuotaExpiringEstimator{values: map[string]float64{"p1\x00weekly": 10, "p1\x00monthly": 20}}
	control := &quotaExpiringControl{runtime: runtime, cache: service, identities: sampler, estimator: estimator, now: func() time.Time { return now }}
	windows, err := control.list(ctx, 24)
	if err != nil || len(windows) != 1 || windows[0].Provider != "p1" || windows[0].Period != "week" || windows[0].RemainingValueUSD == nil {
		t.Fatalf("windows=%+v err=%v", windows, err)
	}
	// Retire the real sampler sequence during the uncached monthly valuation.
	// The weekly estimate was a warm hit, but it too must be filtered out.
	estimator.onRead = func() {
		unlock := sampler.lockScope(ctx, provider.ID)
		sampler.breakScopes(provider.ID)
		unlock()
	}
	windows, err = control.list(ctx, 168)
	if err != nil || len(windows) != 0 || estimator.calls != 2 {
		t.Fatalf("retirement leaked rows or bypassed warm estimate: rows=%+v calls=%d err=%v", windows, estimator.calls, err)
	}
	if reads != 1 {
		t.Fatalf("expiring list performed another vendor read: reads=%d", reads)
	}
}

func TestQuotaExpiringControlRejectsUnpinnedAccountAfterFailedSample(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	provider := samplingProvider(t, "p1", "https://api.commandcode.ai/provider/v1", "SYNTHETIC_EXPIRING_KEY")
	runtime := samplingRuntime(t, provider)
	service := quota.New()
	sampler := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, runtime)
	service.SetCompletionObserver(sampler.Observe)
	var reads int
	sampler.BindQuery(func(ctx context.Context, spec configured.ProviderSpec, rev string, _ bool, _ ...func(context.Context) string) quota.Report {
		key, err := credentials.Resolve(ctx, spec.Credential)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(key))
		return service.GetPrepared(ctx, quota.ReadRequest{
			Provider: spec.ID, ConfigRevision: rev, BaseURL: spec.BaseURL, Vendor: "commandcode",
			Credential: spec.Credential, Identity: digest, ResolvedIdentity: digest, SamplingGeneration: sampler.order(),
			Read: func(context.Context) quota.Report {
				reads++
				if key == "synthetic-replacement" {
					return quota.Report{Status: "auth_required"}
				}
				return quota.Report{Status: "ready", Windows: []quota.Window{{
					ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(10), ResetsAt: quotaExpiringTestTime(now.Add(time.Hour)),
				}}}
			},
		}, false)
	})
	sampler.sampleRound(ctx)
	if err := service.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sampler.processQueue(ctx)
	if sampler.scopes[provider.ID].sequence == 0 {
		t.Fatal("account A did not establish its sequence")
	}
	api := quotaExpiringForControl(runtime, service, sampler, nil, nil, func() time.Time { return now })
	t.Setenv(provider.Credential.Env, "synthetic-replacement")
	for _, phase := range []string{"before any read of B", "after failed sample of B"} {
		if phase == "after failed sample of B" {
			sampler.sampleRound(ctx)
			if err := service.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			sampler.processQueue(ctx)
			if reads != 2 || sampler.scopes[provider.ID].sequence == 0 {
				t.Fatalf("failed B must leave historical A scope to test the guard: reads=%d", reads)
			}
		}
		if rows, err := api.List(ctx, 12); err != nil || len(rows) != 0 {
			t.Errorf("%s: returned previous account's rows: %+v, %v", phase, rows, err)
		}
	}
	if reads != 2 {
		t.Fatalf("list initiated a vendor read: reads=%d", reads)
	}
}

func TestQuotaExpiringControlDropsRetiredRowsDuringValuation(t *testing.T) {
	for _, change := range []string{"sequence", "publication"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			rev := strings.Repeat("a", 64)
			provider := quotaExpiringProvider("p1", "A", "https://opencode.ai/zen/go/v1", "")
			view, _ := quotaExpiringTestView(t, []configured.ProviderSpec{provider}, rev)
			next, _ := quotaExpiringTestView(t, []configured.ProviderSpec{provider}, strings.Repeat("b", 64))
			identity := quotaExpiringTestIdentity(provider.ID)
			identities := &fakeQuotaExpiringIdentities{values: map[string]quotaTrustedIdentity{provider.ID: identity}}
			cache := &fakeQuotaExpiringCache{reports: []quotaExpiringCachedReport{{
				scope: quotaExpiringScopeFor(provider, identity, rev),
				report: quotaExpiringReport(provider.ID, "opencode-go", rev, now,
					quota.Window{ID: "weekly", Unit: "percent", UsedPercent: quotaExpiringTestFloat(10), ResetsAt: quotaExpiringTestTime(now.Add(time.Hour))}),
			}}}
			estimator := &fakeQuotaExpiringEstimator{values: map[string]float64{"p1\x00weekly": 10}, onRead: func() {
				// Simulate an estimate already reading the old scope when the
				// binding retires. Its completed result still belongs to A.
				if change == "publication" {
					view = next
				} else {
					identity.sequence++
					identities.values[provider.ID] = identity
				}
			}}
			q := &quotaExpiringControl{loadView: func(context.Context) (*configured.View, bool) { return view, true }, cache: cache, identities: identities, estimator: estimator, now: func() time.Time { return now }}
			if rows, err := q.list(ctx, 12); err != nil || len(rows) != 0 {
				t.Fatalf("retired binding escaped with its valuation: %+v, %v", rows, err)
			}
		})
	}
}
