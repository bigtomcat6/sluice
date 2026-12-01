package app

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/opendesign"
	"sluice/internal/quota"
	"sluice/internal/quotavalue"
	"sluice/internal/session"
)

const (
	// quotaExpiringStaleAfter is the display freshness bound for a cached quota
	// report. Background sampling runs every ten minutes, so twenty minutes
	// admits one missed round without pretending an old observation is current.
	quotaExpiringStaleAfter = 20 * time.Minute
	// quotaExpiringValueTTL bounds one unit-value estimate. The value view is
	// display-only; recomputing it on every refresh would repeatedly scan
	// months of evidence. Only the unit value is cached, never a row's
	// remaining balance from the reset forecast.
	quotaExpiringValueTTL = 10 * time.Minute
	// quotaExpiringMaxRows is the fixed response row bound. The control layer
	// additionally refuses an envelope above 64 KiB.
	quotaExpiringMaxRows = 200
	// quotaExpiringValueSpanMS mirrors the quota-value detail default range.
	quotaExpiringValueSpanMS = int64(93 * 24 * time.Hour / time.Millisecond)
	// quotaExpiringValueCacheMax bounds process-lifetime keys across account
	// changes. A larger set drops stale estimates rather than growing forever.
	quotaExpiringValueCacheMax = 512
)

// quotaCacheReader is the read-only quota cache surface. The production
// implementation is *quota.Service; tests inject a narrow double.
type quotaCacheReader interface {
	Cached(quota.CacheScope) (quota.Report, bool)
}

// quotaExpiringIdentityReader exposes only currently provable account scopes
// for an exact immutable publication. It never resolves a credential.
type quotaExpiringIdentityReader interface {
	trustedIdentities(context.Context, *configured.View) map[string]quotaTrustedIdentity
}

// quotaExpiringEstimator returns the estimated full-window USD value of one
// window (the value of 100% usage), or nil when the existing estimator has no
// usable answer. The adapter multiplies it by the current row's remaining
// percent; it never uses the reset-time forecast balance.
type quotaExpiringEstimator interface {
	unitValueUSD(context.Context, configured.ProviderSpec, quota.CacheScope, quota.Window, int64, time.Time) *float64
}

type quotaExpiringValueKey struct {
	provider, window, revision, base, vendor, binding, digest string
	credential                                                credentialsRef
	identity                                                  [32]byte
	sequence                                                  int64
}

// credentialsRef is a comparable copy of credentials.Ref. Keeping the quota
// scope's source reference and resolved identity in the value cache key means
// an account switch or an in-place credential rotation under the same provider
// id never reuses a previous window's unit value.
type credentialsRef struct {
	kind, env, path, provider string
}

func quotaExpiringRef(ref credentials.Ref) credentialsRef {
	return credentialsRef{kind: ref.Kind, env: ref.Env, path: ref.Path, provider: ref.ProviderID}
}

type quotaExpiringValue struct {
	value *float64
	at    time.Time
}

type quotaExpiringControl struct {
	runtime    *session.Runtime
	loadView   func(context.Context) (*configured.View, bool)
	cache      quotaCacheReader
	identities quotaExpiringIdentityReader
	estimator  quotaExpiringEstimator
	now        func() time.Time

	mu     sync.Mutex
	values map[quotaExpiringValueKey]quotaExpiringValue
}

func (q *quotaExpiringControl) view(ctx context.Context) (*configured.View, bool) {
	if q.loadView != nil {
		return q.loadView(ctx)
	}
	return quotaView(ctx, q.runtime)
}

// quotaExpiringForControl wires the read-only list. It never resolves a
// credential or triggers a quota refresh; missing identity evidence is an
// empty answer, never a fallback to another account.
func quotaExpiringForControl(runtime *session.Runtime, cache quotaCacheReader, identities quotaExpiringIdentityReader, st quotaValueStore, catalog quotaValueCatalog, now func() time.Time) control.QuotaExpiringAPI {
	handler := &quotaExpiringControl{
		runtime:    runtime,
		cache:      cache,
		identities: identities,
		estimator: &quotaExpiringValueEstimator{
			store:   st,
			catalog: catalog,
		},
		now:    now,
		values: map[quotaExpiringValueKey]quotaExpiringValue{},
	}
	return handler.QuotaExpiringAPI()
}

// QuotaExpiringAPI returns the control boundary for this read-only list.
func (q *quotaExpiringControl) QuotaExpiringAPI() control.QuotaExpiringAPI {
	return control.QuotaExpiringAPI{List: q.list}
}

func (q *quotaExpiringControl) clock() time.Time {
	if q.now != nil {
		return q.now().UTC()
	}
	return time.Now().UTC()
}

// list iterates only the current configuration's providers. Each row requires
// both the trusted in-memory sampler identity and a cache entry produced under
// that exact identity; a missing or rotated credential yields no row.
func (q *quotaExpiringControl) list(ctx context.Context, withinHours int) ([]control.QuotaExpiringWindow, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	view, checked := q.view(ctx)
	if !checked || view == nil || view.Graph() == nil || q.identities == nil {
		return nil, errors.New("quota expiring unavailable")
	}
	providers := view.Graph().Providers()
	identities := q.identities.trustedIdentities(ctx, view)
	revision := view.Revision()
	now := q.clock()
	limit := now.Add(time.Duration(withinHours) * time.Hour)
	rows := make([]control.QuotaExpiringWindow, 0, len(providers))
	for _, spec := range providers {
		identity, ok := identities[spec.ID]
		if !ok {
			continue
		}
		vendor, base := quotaExpiringAccount(spec)
		if vendor == "" {
			continue
		}
		scope := quota.CacheScope{
			Provider:            spec.ID,
			BaseURL:             base,
			Vendor:              vendor,
			ConfigRevision:      revision,
			Credential:          spec.Credential,
			CredentialDigest:    spec.CredentialDigest,
			BindingRevision:     identity.binding,
			ResolvedIdentity:    identity.digest,
			HasResolvedIdentity: true,
		}
		report, ok := q.cache.Cached(scope)
		if !ok || report.Provider != spec.ID || report.Vendor != vendor || report.ConfigRevision != revision {
			continue
		}
		// CheckedAt moves on every read attempt, including failures. UpdatedAt
		// moves only when a real observation produced or last validated these
		// windows, so it is the only truthful "data time" and freshness input.
		observed := report.UpdatedAt
		if observed == nil {
			continue
		}
		stale := now.Sub(*observed) > quotaExpiringStaleAfter
		checkedAt := observed.UTC().Format(time.RFC3339)
		for _, window := range report.Windows {
			if window.Informational || window.ResetsAt == nil {
				continue
			}
			resets := window.ResetsAt.UTC()
			if !resets.After(now) || resets.After(limit) {
				continue
			}
			used, ok := quotaExpiringUsedPercent(window)
			if !ok {
				continue
			}
			rows = append(rows, control.QuotaExpiringWindow{
				Provider:          spec.ID,
				ProviderName:      quotaExpiringProviderName(spec),
				WindowID:          window.ID,
				Period:            quotaExpiringPeriod(window),
				UsedPercent:       used,
				ResetsAt:          resets.Format(time.RFC3339),
				CheckedAt:         checkedAt,
				Stale:             stale,
				RemainingValueUSD: q.value(ctx, spec, scope, window, used, identity.sequence, now),
			})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].ResetsAt != rows[j].ResetsAt {
			return rows[i].ResetsAt < rows[j].ResetsAt
		}
		if rows[i].Provider != rows[j].Provider {
			return rows[i].Provider < rows[j].Provider
		}
		return rows[i].WindowID < rows[j].WindowID
	})
	if len(rows) != 0 {
		// Evidence reads may have seen a live sequence that retired during
		// valuation. The same final fence also covers warm value-cache hits
		// and rows with no estimate. Never hold it during valuation.
		if current, checked := q.view(ctx); !checked || current != view {
			return rows[:0], ctx.Err()
		}
		live := q.identities.trustedIdentities(ctx, view)
		rows = slices.DeleteFunc(rows, func(row control.QuotaExpiringWindow) bool {
			return live[row.Provider] != identities[row.Provider]
		})
	}
	if len(rows) > quotaExpiringMaxRows {
		rows = rows[:quotaExpiringMaxRows]
	}
	return rows, ctx.Err()
}

// quotaExpiringAccount projects the exact account address a cache entry uses.
// OpenDesign readers use the canonical base and vendor even when the saved
// provider URL is a documented equivalent.
func quotaExpiringAccount(spec configured.ProviderSpec) (string, string) {
	if base, canonical := opendesign.CanonicalBase(spec.BaseURL); canonical {
		return "opendesign", base
	}
	if vendor := quota.Vendor(spec.BaseURL); vendor != "" {
		return vendor, spec.BaseURL
	}
	return "", ""
}

func quotaExpiringProviderName(spec configured.ProviderSpec) string {
	if name := strings.TrimSpace(spec.Name); name != "" {
		return name
	}
	return spec.ID
}

// quotaExpiringUsedPercent returns the observed or directly derived level. It
// never invents a percent from a missing limit or a non-finite number.
func quotaExpiringUsedPercent(window quota.Window) (float64, bool) {
	value := math.NaN()
	switch {
	case window.UsedPercent != nil:
		value = *window.UsedPercent
	case window.Used != nil && window.Limit != nil && *window.Limit > 0:
		value = *window.Used / *window.Limit * 100
	default:
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return math.Min(100, math.Max(0, value)), true
}

// quotaExpiringPeriod follows the reader-proven duration when present, then
// falls back to the shipped window id spellings. Unknown stays explicit.
func quotaExpiringPeriod(window quota.Window) string {
	if window.DurationSeconds != nil && *window.DurationSeconds > 0 {
		duration := time.Duration(*window.DurationSeconds) * time.Second
		switch {
		case duration < 12*time.Hour:
			return "short"
		case duration < 48*time.Hour:
			return "day"
		case duration <= 240*time.Hour:
			return "week"
		default:
			return "month"
		}
	}
	id := strings.ToLower(window.ID)
	switch {
	case strings.Contains(id, "rolling"), strings.Contains(id, "five"), strings.Contains(id, "5h"), strings.Contains(id, "hour"):
		return "short"
	case strings.Contains(id, "daily"), strings.Contains(id, "day"):
		return "day"
	case strings.Contains(id, "weekly"), strings.Contains(id, "week"):
		return "week"
	case strings.Contains(id, "monthly"), strings.Contains(id, "month"):
		return "month"
	default:
		return "unknown"
	}
}

// value returns the current row's remaining USD value from a cached unit
// value. The unit value is the estimated value of the full window; the row's
// observed used percent decides how much of it remains now.
func (q *quotaExpiringControl) value(ctx context.Context, spec configured.ProviderSpec, scope quota.CacheScope, window quota.Window, used float64, sequence int64, now time.Time) *float64 {
	key := quotaExpiringValueKey{
		provider: spec.ID, window: window.ID, revision: scope.ConfigRevision,
		base: scope.BaseURL, vendor: scope.Vendor, binding: scope.BindingRevision,
		digest: scope.CredentialDigest, credential: quotaExpiringRef(scope.Credential),
		identity: scope.ResolvedIdentity, sequence: sequence,
	}
	q.mu.Lock()
	if cached, ok := q.values[key]; ok && now.Sub(cached.at) < quotaExpiringValueTTL {
		q.mu.Unlock()
		return quotaExpiringRemainingValue(cached.value, used)
	}
	q.mu.Unlock()
	unit := q.estimator.unitValueUSD(ctx, spec, scope, window, sequence, now)
	if ctx.Err() != nil {
		return nil
	}
	q.mu.Lock()
	if q.values == nil {
		q.values = map[quotaExpiringValueKey]quotaExpiringValue{}
	}
	if len(q.values) >= quotaExpiringValueCacheMax {
		for existing, cached := range q.values {
			if now.Sub(cached.at) >= quotaExpiringValueTTL {
				delete(q.values, existing)
			}
		}
		if len(q.values) >= quotaExpiringValueCacheMax {
			q.values = map[quotaExpiringValueKey]quotaExpiringValue{}
		}
	}
	q.values[key] = quotaExpiringValue{value: copyQuotaExpiringValue(unit), at: now}
	q.mu.Unlock()
	return quotaExpiringRemainingValue(unit, used)
}

func quotaExpiringRemainingValue(unit *float64, used float64) *float64 {
	if unit == nil || !finiteFloat(*unit) || *unit < 0 {
		return nil
	}
	remaining := math.Min(100, math.Max(0, 100-used))
	value := *unit * remaining / 100
	if !finiteFloat(value) {
		return nil
	}
	return &value
}

func finiteFloat(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func copyQuotaExpiringValue(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

type quotaExpiringValueEstimator struct {
	store   quotaValueStore
	catalog quotaValueCatalog
}

// unitValueUSD returns the existing estimator's full-window USD value. The
// evidence must belong to the same live sequence and vendor as the verified
// cached report; a retired, missing or cross-identity sequence yields no value
// instead of a borrowed one.
func (e *quotaExpiringValueEstimator) unitValueUSD(ctx context.Context, spec configured.ProviderSpec, scope quota.CacheScope, window quota.Window, sequence int64, now time.Time) *float64 {
	if e.store == nil || scope.Vendor == "" || window.ID == "" || sequence == 0 {
		return nil
	}
	toMS := now.UnixMilli()
	fromMS := toMS - quotaExpiringValueSpanMS + 1
	evidence, err := e.store.ReadQuotaEvidence(ctx, spec.ID, window.ID, fromMS, toMS)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	if !evidence.Active || evidence.SequenceID != sequence || evidence.Provider != spec.ID ||
		evidence.Window != window.ID || evidence.Vendor != scope.Vendor {
		return nil
	}
	prices, _ := quotaValueProviderPrices(e.catalog, spec, true, evidence.Reads)
	result := quotavalue.Estimate(evidence, fromMS, toMS, quotaValuePriceLookup(prices))
	if result.Currency != quotavalue.CurrencyUSD || result.Estimate.Full == nil || result.Estimate.Full.Money == nil {
		return nil
	}
	return copyQuotaExpiringValue(&result.Estimate.Full.Money.Value)
}
