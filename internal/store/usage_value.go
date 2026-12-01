package store

import (
	"context"
	"database/sql"
	"sort"
	"time"
)

// usageValueRecentMS is the exact trailing window for Last30Days. Thirty days
// is a whole number of durable fact buckets, so both window edges stay aligned
// to the same UTC half-hour boundary as the normalized cutoff.
const usageValueRecentMS = int64(30 * 24 * time.Hour / time.Millisecond)

// usageValueFactBatchMS bounds one archived-fact read batch. The reader folds
// each batch into the group totals and releases it before the next batch, so a
// long cumulative window never holds every archived entry at once.
const usageValueFactBatchMS = int64(7 * 24 * time.Hour / time.Millisecond)

// usageValueMaxGroups bounds the group map. It is deliberately above the
// control layer's account bound: one account can hold several models and
// knowledge subgroups, while this keeps the one-shot read's memory finite.
const usageValueMaxGroups = 65_536

// UsageValueTokens is the exact token contribution of one knowledge-homogeneous
// provider/model group inside one window.
//
// Candidates counts the token-bearing units (confirmed and unknown dispatch,
// never an explicit no-send). Prompt, Cached and Output are the sums of known
// values only; an unknown candidate is never folded in as zero. The *Known
// counts are the number of candidates that supplied that term, so a caller can
// price each term only when its count covers every candidate. Known is true
// only when every candidate supplied all three token counts and no sum
// overflowed; it does not itself require a valid cache split. CachePairValid is
// true only when every candidate had a comparable prompt/cached pair
// (cached <= prompt) and no cache counter overflowed; it is independent of
// Output completeness. Valid is false when a source sum overflowed or the three
// per-candidate counters disagree, making every term unusable.
type UsageValueTokens struct {
	Candidates     int64
	Prompt         int64
	Cached         int64
	Output         int64
	PromptKnown    int64
	CachedKnown    int64
	OutputKnown    int64
	Known          bool
	CachePairValid bool
	Valid          bool
}

// UsageValueGroup is one provider/model identity with its cumulative and
// trailing-30-day token evidence. Every group is recovered from retained
// request detail and durable UTC facts before the same cutoff; the two windows
// therefore describe one shared as-of snapshot.
//
// ModelID is the exact stored public model identity and is empty when the
// source unit never carried a valid identity. Pricing always uses the current
// saved model mapping, so a historical dispatch wire is not part of this
// identity or of any group. Archived UTC facts do not retain an upstream model.
//
// A provider/model can appear in more than one group when its evidence has
// different term-completeness profiles. Keeping those subgroups separate lets
// a fully known record remain priceable beside another record whose usage is
// unavailable, instead of one missing attempt making the whole identity
// unknown. Within one subgroup each *Known count is either zero or the full
// Candidates count, so its sums can be priced exactly.
//
// Groups exist only for requested provider IDs and only for provider/model
// identities present in evidence. A group may have Candidates == 0 when every
// observed unit was an explicit no-dispatch; that is an exact zero, while an
// absent provider has no group at all and must not be read as zero.
type UsageValueGroup struct {
	ProviderID string
	ModelID    string
	Cumulative UsageValueTokens
	Last30Days UsageValueTokens
}

// usageValueProfile is the term-completeness profile of one folded fact. A
// true term means every candidate in that fact supplied that value; false means
// at least one candidate did not. Valid false marks an overflow or inconsistent
// candidate counters, so no term from that fact may be priced.
type usageValueProfile struct {
	valid                             bool
	prompt, cached, output, cachePair bool
}

func (p usageValueProfile) rank() int {
	rank := 0
	if p.valid {
		rank |= 16
	}
	if p.prompt {
		rank |= 8
	}
	if p.cached {
		rank |= 4
	}
	if p.output {
		rank |= 2
	}
	if p.cachePair {
		rank |= 1
	}
	return rank
}

func usageValueFactProfile(f usageUnitFact) usageValueProfile {
	if f.Input.Overflow || f.Output.Overflow || f.Cached.Overflow ||
		f.Input.Candidate != f.Output.Candidate || f.Input.Candidate != f.Cached.Candidate {
		return usageValueProfile{}
	}
	return usageValueProfile{
		valid:     true,
		prompt:    f.Input.Known == f.Input.Candidate,
		cached:    f.Cached.Known == f.Cached.Candidate,
		output:    f.Output.Known == f.Output.Candidate,
		cachePair: !f.CacheOverflow && f.CachePairs == f.Input.Candidate,
	}
}

// usageValueKey keeps the provider/model identity plus the exact
// completeness profile. Facts with different profiles are never merged, so a
// known term cannot be diluted by an unknown one.
type usageValueKey struct {
	provider, model string
	profile         usageValueProfile
}

// usageValueTotals folds usageUnitFact counters into one window. Missing is not
// tracked separately from known counters: a candidate either contributed a
// known value or it did not, and comparing the known counters with Candidates
// is the completeness fact.
type usageValueTotals struct {
	tokens UsageValueTokens

	promptKnown, cachedKnown, outputKnown int64
	cachePairs                            int64

	overflow      bool
	mismatch      bool
	cacheOverflow bool
}

func (t *usageValueTotals) add(f usageUnitFact) {
	if f.Input.Overflow || f.Output.Overflow || f.Cached.Overflow {
		t.overflow = true
	}
	if f.CacheOverflow {
		t.cacheOverflow = true
	}
	// The three token candidate counters are written together. If durable
	// evidence disagrees, the group cannot be compared as one population.
	if f.Input.Candidate != f.Output.Candidate || f.Input.Candidate != f.Cached.Candidate {
		t.mismatch = true
	}
	t.addCount(&t.tokens.Candidates, f.Input.Candidate)
	t.addCount(&t.promptKnown, f.Input.Known)
	t.addCount(&t.cachedKnown, f.Cached.Known)
	t.addCount(&t.outputKnown, f.Output.Known)
	t.addCount(&t.cachePairs, f.CachePairs)

	// A source overflow makes every sum in this fact unusable. Stop adding
	// sums and keep the last checked value; Known and CachePairValid carry the
	// failure instead of a wrapped or silently truncated total.
	if t.overflow {
		return
	}
	if !usageValueAdd(&t.tokens.Prompt, f.Input.Sum) {
		t.overflow = true
		return
	}
	if !usageValueAdd(&t.tokens.Cached, f.Cached.Sum) {
		t.overflow = true
		return
	}
	if !usageValueAdd(&t.tokens.Output, f.Output.Sum) {
		t.overflow = true
	}
}

func (t *usageValueTotals) addCount(dst *int64, value int64) {
	if value <= 0 {
		return
	}
	if *dst > maxUsageSafeInteger-value {
		t.overflow = true
		return
	}
	*dst += value
}

func usageValueAdd(dst *int64, value int64) bool {
	if value < 0 {
		return false
	}
	sum, ok := usageCheckedAdd(*dst, value)
	if !ok {
		return false
	}
	*dst = sum
	return true
}

func (t *usageValueTotals) result() UsageValueTokens {
	out := t.tokens
	out.PromptKnown = t.promptKnown
	out.CachedKnown = t.cachedKnown
	out.OutputKnown = t.outputKnown
	out.Valid = !t.overflow && !t.mismatch
	out.Known = out.Valid &&
		out.PromptKnown == out.Candidates &&
		out.CachedKnown == out.Candidates &&
		out.OutputKnown == out.Candidates
	out.CachePairValid = out.Valid && !t.cacheOverflow &&
		t.cachePairs == out.Candidates &&
		out.Prompt >= out.Cached
	return out
}

type usageValueGroupTotals struct {
	cumulative, recent usageValueTotals
}

type usageValueCollector struct {
	wanted map[string]bool
	groups map[usageValueKey]*usageValueGroupTotals
}

func newUsageValueCollector(wanted map[string]bool) *usageValueCollector {
	return &usageValueCollector{wanted: wanted, groups: map[usageValueKey]*usageValueGroupTotals{}}
}

func (c *usageValueCollector) add(provider, model string, recent bool, f usageUnitFact) error {
	key := usageValueKey{provider: provider, model: model, profile: usageValueFactProfile(f)}
	acc := c.groups[key]
	if acc == nil {
		if len(c.groups) >= usageValueMaxGroups {
			return storeErr(CodeSnapshotOverflow, "usage value grouping exceeds the read budget")
		}
		acc = &usageValueGroupTotals{}
		c.groups[key] = acc
	}
	acc.cumulative.add(f)
	if recent {
		acc.recent.add(f)
	}
	return nil
}

func (c *usageValueCollector) result() []UsageValueGroup {
	type item struct {
		key   usageValueKey
		group UsageValueGroup
	}
	items := make([]item, 0, len(c.groups))
	for key, acc := range c.groups {
		items = append(items, item{key: key, group: UsageValueGroup{
			ProviderID: key.provider, ModelID: key.model,
			Cumulative: acc.cumulative.result(), Last30Days: acc.recent.result(),
		}})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.group.ProviderID != b.group.ProviderID {
			return a.group.ProviderID < b.group.ProviderID
		}
		if a.group.ModelID != b.group.ModelID {
			return a.group.ModelID < b.group.ModelID
		}
		return a.key.profile.rank() < b.key.profile.rank()
	})
	groups := make([]UsageValueGroup, len(items))
	for i, entry := range items {
		groups[i] = entry.group
	}
	return groups
}

func (c *usageValueCollector) addRetainedUnit(u usageUnit, recent bool) error {
	provider, ok := usageIdentity(u.View.Provider)
	if !ok || !c.wanted[provider] {
		return nil
	}
	model, _ := usageIdentity(u.View.Model)
	fact, err := usageUnitFactFrom(u)
	if err != nil {
		return err
	}
	return c.add(provider, model, recent, fact)
}

// addRetained folds retained request detail. usageEachParent streams one
// logical request at a time and resolveParent applies the existing
// attempt-or-legacy attribution, so a failover parent is never counted both as
// attempts and as a compatibility parent. The group window follows the parent
// admission bucket, which is the durable fact placement rule.
func (c *usageValueCollector) addRetained(ctx context.Context, tx *sql.Tx, from, to, recentFrom int64) error {
	scope := usageReadScope{
		fromMS: from, toMS: to,
		endpoint: UsageSelector{Mode: "all"}, provider: UsageSelector{Mode: "all"}, model: UsageSelector{Mode: "all"},
	}
	return usageEachParent(ctx, tx, scope, nil, func(p TurnRequestRecord, attempts []AttemptRecord) error {
		bucket := usageFactBucketStart(p.StartedAtMS)
		if bucket < from || bucket >= to {
			return nil
		}
		all, _, err := scope.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		recent := bucket >= recentFrom
		for _, unit := range all {
			if err := c.addRetainedUnit(unit, recent); err != nil {
				return err
			}
		}
		return nil
	})
}

// addArchived folds durable UTC facts in bounded batches. Retained detail and
// archived facts are disjoint by construction: archival writes the fact and
// deletes the matching detail row in the same transaction. Batching only bounds
// memory; the whole read keeps one transaction snapshot.
func (c *usageValueCollector) addArchived(ctx context.Context, tx *sql.Tx, from, to, recentFrom int64) error {
	for start := from; start < to; start += usageValueFactBatchMS {
		end := start + usageValueFactBatchMS
		if end > to {
			end = to
		}
		facts, err := readUsageFacts(ctx, tx, start, end)
		if err != nil {
			return err
		}
		for _, entry := range facts {
			if entry.BucketStartMS < from || entry.BucketStartMS >= to {
				continue
			}
			recent := entry.BucketStartMS >= recentFrom
			for _, unit := range entry.Units {
				provider, ok := usageIdentity(unit.Provider)
				if !ok || !c.wanted[provider] {
					continue
				}
				model, _ := usageIdentity(unit.Model)
				// Archive rows do not retain an upstream model; pricing uses
				// the current saved mapping exactly as for retained detail.
				if err := c.add(provider, model, recent, unit.Fact); err != nil {
					return err
				}
			}
		}
		if ctx.Err() != nil {
			return usageReadFailure("usage read budget exceeded")
		}
	}
	return nil
}

func usageValueProviderSet(providerIDs []string) (map[string]bool, error) {
	wanted := make(map[string]bool, len(providerIDs))
	for _, id := range providerIDs {
		if !configuredIDRE.MatchString(id) {
			return nil, storeErr(CodeInvalidInput, "usage value provider invalid")
		}
		wanted[id] = true
	}
	return wanted, nil
}

// ReadUsageValueGroups reads the token evidence behind the additive USD
// estimate for the requested providers. The read is one bounded, read-only
// snapshot and uses only retained request detail plus durable UTC facts; the
// legacy local-calendar tables and the day cache are never consulted.
//
// Cutoff is normalized down to the durable 30-minute UTC bucket boundary, so
// both windows can be split exactly even though archived facts are
// bucket-granular: Cumulative contains every admission bucket wholly before
// cutoff and Last30Days contains [cutoff-30d, cutoff). The same normalized
// cutoff is used for both windows (one shared as-of). Evidence older than the
// store's 1000-day UTC retention floor is not available.
func (s *Store) ReadUsageValueGroups(ctx context.Context, providerIDs []string, cutoff time.Time) ([]UsageValueGroup, error) {
	wanted, err := usageValueProviderSet(providerIDs)
	if err != nil {
		return nil, err
	}
	cutoffMS := cutoff.UnixMilli()
	if cutoffMS <= 0 {
		return nil, storeErr(CodeInvalidInput, "usage value cutoff invalid")
	}
	cutoffMS = usageFactBucketStart(cutoffMS)
	if len(wanted) == 0 || cutoffMS <= 0 {
		return []UsageValueGroup{}, nil
	}

	// The earliest surviving fact is one retention window before the current
	// maintenance clock. Using the smaller of cutoff and now keeps a future
	// cutoff from skipping evidence that is still retained today.
	asOf := cutoffMS
	if now := s.nowMS(); now < asOf {
		asOf = now
	}
	fromMS := int64(0)
	if floor := asOf - usageHistoryRetentionMS; floor > 0 {
		fromMS = usageFactBucketStart(floor)
	}
	recentFrom := cutoffMS - usageValueRecentMS

	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, usageReadFailure("usage value unavailable")
	}
	defer tx.Rollback()
	collector := newUsageValueCollector(wanted)
	if err := collector.addRetained(ctx, tx, fromMS, cutoffMS, recentFrom); err != nil {
		return nil, err
	}
	if err := collector.addArchived(ctx, tx, fromMS, cutoffMS, recentFrom); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, usageReadFailure("usage read budget exceeded")
	}
	if err := tx.Commit(); err != nil {
		return nil, usageReadFailure("usage read unavailable")
	}
	return collector.result(), nil
}
