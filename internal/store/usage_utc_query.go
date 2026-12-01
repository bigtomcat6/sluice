package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"time"
)

const usageDetailRetentionMS = int64(72 * 60 * 60 * 1000)

// usageMaxMergedEntries bounds one consistent summary read. Exceeding it fails
// explicitly; it never truncates identities or silently folds them into Other.
const usageMaxMergedEntries = 500_000

type usageWeightedDimension struct {
	sort    string
	groups  map[string]*usageWeightedAccumulator
	unknown *usageWeightedAccumulator
}

func newUsageWeightedDimension(sortBy string) *usageWeightedDimension {
	return &usageWeightedDimension{sort: sortBy, groups: map[string]*usageWeightedAccumulator{}}
}

func (d *usageWeightedDimension) group(key string) (*usageWeightedAccumulator, error) {
	if acc, ok := d.groups[key]; ok {
		return acc, nil
	}
	if len(d.groups) >= usageMaxGroups {
		return nil, storeErr(CodeSnapshotOverflow, "usage grouping exceeds the read budget")
	}
	acc := &usageWeightedAccumulator{}
	d.groups[key] = acc
	return acc, nil
}

func usageFactIdentityKey(unit usageFactUnit) (string, bool) {
	return usageIdentity(unit.Provider)
}

func usageFactModelIdentity(unit usageFactUnit) (string, bool) {
	return usageIdentity(unit.Model)
}

func (d *usageWeightedDimension) addUnits(p usageParentFact, units []usageFactUnit, weight float64, identity func(usageFactUnit) (string, bool)) error {
	grouped := make(map[string][]usageUnitFact, 2)
	var unknown []usageUnitFact
	for _, unit := range units {
		key, known := identity(unit)
		if !known {
			unknown = append(unknown, unit.Fact)
			continue
		}
		grouped[key] = append(grouped[key], unit.Fact)
	}
	for key, facts := range grouped {
		acc, err := d.group(key)
		if err != nil {
			return err
		}
		if err := acc.addGroup(p, facts, weight); err != nil {
			return err
		}
	}
	if len(unknown) > 0 {
		if d.unknown == nil {
			d.unknown = &usageWeightedAccumulator{}
		}
		if err := d.unknown.addGroup(p, unknown, weight); err != nil {
			return err
		}
	}
	return nil
}

type usageWeightedDimensionResult struct {
	keys        []string
	top         []string
	otherNeeded bool
	unavailable bool
}

func (d *usageWeightedDimension) finalize() usageWeightedDimensionResult {
	result := usageWeightedDimensionResult{keys: make([]string, 0, len(d.groups))}
	values := make(map[string]float64, len(d.groups))
	present := make(map[string]bool, len(d.groups))
	for key, acc := range d.groups {
		metrics := acc.metrics()
		var metric UsageMetric
		if d.sort == "dispatch" {
			metric = metrics.DispatchConfirmed
		} else {
			metric = metrics.KnownTokens
		}
		// Only a numeric overflow makes the whole dimension unavailable. An
		// unknown or otherwise missing value keeps the group: it sorts last and
		// stays visible as its own row instead of discarding the ranking.
		if metric.Availability == usageNumericUnavailable {
			result.unavailable = true
			result.keys = []string{}
			return result
		}
		result.keys = append(result.keys, key)
		if value := usageWeightedSafeCount(metric); value != nil {
			values[key], present[key] = *value, true
		}
	}
	sort.Slice(result.keys, func(i, j int) bool {
		a, b := result.keys[i], result.keys[j]
		if present[a] && present[b] && values[a] != values[b] {
			return values[a] > values[b]
		}
		if present[a] != present[b] {
			return present[a]
		}
		return a < b
	})
	if len(result.keys) > 20 {
		result.top = append([]string(nil), result.keys[:20]...)
		result.otherNeeded = true
	} else {
		result.top = append([]string(nil), result.keys...)
	}
	return result
}

type usageMergedCollector struct {
	r            usageReadScope
	global       usageWeightedAccumulator
	buckets      []usageWeightedAccumulator
	seriesApprox []bool
	prov         *usageWeightedDimension
	model        *usageWeightedDimension
	ends         *usageWeightedDimension
	approx       bool
}

func newUsageMergedCollector(r usageReadScope) *usageMergedCollector {
	return &usageMergedCollector{
		r: r, buckets: make([]usageWeightedAccumulator, len(r.buckets)), seriesApprox: make([]bool, len(r.buckets)),
		prov: newUsageWeightedDimension(r.sort), model: newUsageWeightedDimension(r.sort), ends: newUsageWeightedDimension(r.sort),
	}
}

func usageSelectorMatchesFact(sel UsageSelector, identity *string) bool {
	key, known := usageIdentity(identity)
	return usageSelectorMatches(sel, key, known)
}

// factEntryMatches applies the parent and same-unit provider/model selectors
// before an entry is counted against the merged read budget. Archived entries
// keep every unit of a matching parent, because retry and token projections need
// the complete unit set; only non-matching parents or parents without one unit
// satisfying both selectors are skipped.
func (r usageReadScope) factEntryMatches(entry usageFactEntry) bool {
	if !r.entryParentMatches(entry) {
		return false
	}
	if !r.unitFilter() {
		return true
	}
	for _, unit := range entry.Units {
		if usageSelectorMatchesFact(r.provider, unit.Provider) && usageSelectorMatchesFact(r.model, unit.Model) {
			return true
		}
	}
	return false
}

func (c *usageMergedCollector) matchingUnits(entry usageFactEntry) []usageFactUnit {
	out := make([]usageFactUnit, 0, len(entry.Units))
	for _, unit := range entry.Units {
		if usageSelectorMatchesFact(c.r.provider, unit.Provider) && usageSelectorMatchesFact(c.r.model, unit.Model) {
			out = append(out, unit)
		}
	}
	return out
}

func usageOverlap(a, b, from, to int64) int64 {
	if a < from {
		a = from
	}
	if b > to {
		b = to
	}
	if b <= a {
		return 0
	}
	return b - a
}

// addEntry folds one detail point or archived bucket into cards, series and all
// three ranking dimensions. Only a fact is weighted; retained detail keeps its
// exact started_at placement.
func (r usageReadScope) entryParentMatches(entry usageFactEntry) bool {
	endpoint := entry.EndpointID
	return usageSelectorMatches(r.endpoint, endpoint, configuredIDRE.MatchString(endpoint)) &&
		(r.status == "" || r.status == entry.Status) &&
		(r.errorCode == "" || entry.ErrorCode != nil && r.errorCode == *entry.ErrorCode) &&
		(r.sessionHash == "" || r.sessionHash == entry.SessionHash)
}

func (c *usageMergedCollector) addEntry(entry usageFactEntry) error {
	if !c.r.entryParentMatches(entry) {
		return nil
	}
	matching := c.matchingUnits(entry)
	if c.r.unitFilter() && len(matching) == 0 {
		return nil
	}
	a, b := entry.interval()
	overlap := usageOverlap(a, b, c.r.fromMS, c.r.toMS)
	if overlap <= 0 {
		return nil
	}
	weight := float64(overlap) / float64(b-a)
	if entry.archived() && weight < 1 {
		c.approx = true
	}
	facts := make([]usageUnitFact, 0, len(matching))
	for _, unit := range matching {
		facts = append(facts, unit.Fact)
	}
	if err := c.global.addGroup(entry.Parent, facts, weight); err != nil {
		return err
	}
	first := sort.Search(len(c.r.buckets), func(i int) bool { return c.r.buckets[i].ToMS > a })
	for i := first; i < len(c.r.buckets) && c.r.buckets[i].FromMS < b; i++ {
		part := usageOverlap(a, b, c.r.buckets[i].FromMS, c.r.buckets[i].ToMS)
		if part <= 0 {
			continue
		}
		bucketWeight := float64(part) / float64(b-a)
		if err := c.buckets[i].addGroup(entry.Parent, facts, bucketWeight); err != nil {
			return err
		}
		if entry.archived() && bucketWeight < 1 {
			c.seriesApprox[i] = true
		}
	}
	if err := c.prov.addUnits(entry.Parent, matching, weight, usageFactIdentityKey); err != nil {
		return err
	}
	if err := c.model.addUnits(entry.Parent, matching, weight, usageFactModelIdentity); err != nil {
		return err
	}
	if key, known := usageIdentity(&entry.EndpointID); known {
		acc, err := c.ends.group(key)
		if err != nil {
			return err
		}
		return acc.addGroup(entry.Parent, facts, weight)
	}
	if c.ends.unknown == nil {
		c.ends.unknown = &usageWeightedAccumulator{}
	}
	return c.ends.unknown.addGroup(entry.Parent, facts, weight)
}

func factUnitsOutside(units []usageFactUnit, excluded map[string]bool, identity func(usageFactUnit) (string, bool)) []usageFactUnit {
	var out []usageFactUnit
	for _, unit := range units {
		key, known := identity(unit)
		if !known || excluded[key] {
			continue
		}
		out = append(out, unit)
	}
	return out
}

type usageWeightedOther struct {
	prov, model, endpoint                   *usageWeightedAccumulator
	provNeeded, modelNeeded, endpointNeeded bool
	provTop, modelTop, endpointTop          map[string]bool
}

func (c *usageMergedCollector) otherAggregate(entries []usageFactEntry, prov, model, ends usageWeightedDimensionResult) (*usageWeightedOther, error) {
	other := &usageWeightedOther{
		provNeeded: prov.otherNeeded, modelNeeded: model.otherNeeded, endpointNeeded: ends.otherNeeded,
		provTop: usageTopSet(prov.top), modelTop: usageTopSet(model.top), endpointTop: usageTopSet(ends.top),
	}
	if !other.provNeeded && !other.modelNeeded && !other.endpointNeeded {
		return other, nil
	}
	accumulator := func(target **usageWeightedAccumulator) *usageWeightedAccumulator {
		if *target == nil {
			*target = &usageWeightedAccumulator{}
		}
		return *target
	}
	for _, entry := range entries {
		if !c.r.entryParentMatches(entry) {
			continue
		}
		matching := c.matchingUnits(entry)
		if c.r.unitFilter() && len(matching) == 0 {
			continue
		}
		a, b := entry.interval()
		overlap := usageOverlap(a, b, c.r.fromMS, c.r.toMS)
		if overlap <= 0 {
			continue
		}
		weight := float64(overlap) / float64(b-a)
		if other.provNeeded {
			units := factUnitsOutside(matching, other.provTop, usageFactIdentityKey)
			if len(units) > 0 {
				facts := make([]usageUnitFact, 0, len(units))
				for _, unit := range units {
					facts = append(facts, unit.Fact)
				}
				if err := accumulator(&other.prov).addGroup(entry.Parent, facts, weight); err != nil {
					return nil, err
				}
			}
		}
		if other.modelNeeded {
			units := factUnitsOutside(matching, other.modelTop, usageFactModelIdentity)
			if len(units) > 0 {
				facts := make([]usageUnitFact, 0, len(units))
				for _, unit := range units {
					facts = append(facts, unit.Fact)
				}
				if err := accumulator(&other.model).addGroup(entry.Parent, facts, weight); err != nil {
					return nil, err
				}
			}
		}
		if other.endpointNeeded {
			if key, known := usageIdentity(&entry.EndpointID); known && !other.endpointTop[key] {
				facts := make([]usageUnitFact, 0, len(matching))
				for _, unit := range matching {
					facts = append(facts, unit.Fact)
				}
				if err := accumulator(&other.endpoint).addGroup(entry.Parent, facts, weight); err != nil {
					return nil, err
				}
			}
		}
	}
	return other, nil
}

func usageWeightedDimensionRanking(d *usageWeightedDimension, result usageWeightedDimensionResult, other *usageWeightedAccumulator) UsageRanking {
	if result.unavailable {
		return UsageRanking{Items: []UsageRank{}, Availability: usageNumericUnavailable}
	}
	items := make([]UsageRank, 0, len(result.top)+2)
	for _, key := range result.top {
		acc, ok := d.groups[key]
		if !ok {
			continue
		}
		items = append(items, UsageRank{Selector: UsageSelector{Mode: "key", Key: key}, Metrics: rankMetrics(acc.metrics())})
	}
	if result.otherNeeded {
		excluded := append([]string(nil), result.top...)
		sort.Strings(excluded)
		metrics := UsageMetrics{}
		if other != nil {
			metrics = other.metrics()
		}
		items = append(items, UsageRank{Selector: UsageSelector{Mode: "other", Excluded: excluded}, Metrics: rankMetrics(metrics)})
	}
	if d.unknown != nil && d.unknown.logical > 0 {
		items = append(items, UsageRank{Selector: UsageSelector{Mode: "unknown"}, Metrics: rankMetrics(d.unknown.metrics())})
	}
	availability := usageEmpty
	if len(items) > 0 {
		availability = usageAvailable
	}
	return UsageRanking{Items: items, Availability: availability}
}

// usageSummarySources returns full past local days that must come from the day
// cache and the remaining live intervals (retained detail plus any unexpired
// archived buckets). A full day is cached only when it ends at or before the
// 72h detail boundary; the day containing the boundary stays live so a late
// completion is never hidden behind a day prepared too early.
func usageSummarySources(r usageReadScope, nowMS int64) (cached []struct {
	Day      string
	From, To int64
}, live [][2]int64, err error) {
	if r.loc == nil {
		return nil, nil, storeErr(CodeInvalidInput, "usage timezone unavailable")
	}
	start := time.UnixMilli(r.fromMS).In(r.loc)
	year, month, day := start.Date()
	from, err := usageLocalMidnight(r.loc, year, month, day)
	if err != nil {
		return nil, nil, err
	}
	var intervals [][2]int64
	for from.UnixMilli() < r.toMS {
		nextYear, nextMonth, nextDay := usageCalendarDate(year, month, day, 1)
		to, err := usageLocalMidnight(r.loc, nextYear, nextMonth, nextDay)
		if err != nil {
			return nil, nil, err
		}
		dayStart, dayEnd := from.UnixMilli(), to.UnixMilli()
		first, last := dayStart, dayEnd
		if first < r.fromMS {
			first = r.fromMS
		}
		if last > r.toMS {
			last = r.toMS
		}
		if first < last {
			// Retention expires by UTC bucket start. Even a day beginning at
			// the cutoff can intersect an expired bucket; read that day live
			// instead of requiring a cache for its incomplete evidence.
			if usageDayCacheRequired(from.Format(time.DateOnly), r.loc.String(), r.fromMS, r.toMS, nowMS) {
				cached = append(cached, struct {
					Day      string
					From, To int64
				}{Day: from.Format(time.DateOnly), From: dayStart, To: dayEnd})
			} else {
				if len(intervals) > 0 && intervals[len(intervals)-1][1] == first {
					intervals[len(intervals)-1][1] = last
				} else {
					intervals = append(intervals, [2]int64{first, last})
				}
			}
		}
		year, month, day = nextYear, nextMonth, nextDay
		from = to
	}
	return cached, intervals, nil
}

func usageCalendarFilters(r usageReadScope) UsageCalendarQuery {
	return UsageCalendarQuery{
		Timezone: r.loc.String(), Endpoint: r.endpoint, Provider: r.provider, Model: r.model,
		Status: r.status, ErrorCode: r.errorCode, SessionHash: r.sessionHash,
	}
}

func collectUsageEntries(ctx context.Context, tx *sql.Tx, r usageReadScope, cached []struct {
	Day      string
	From, To int64
}, live [][2]int64, nowMS int64) ([]usageFactEntry, error) {
	var entries []usageFactEntry
	filters := usageCalendarFilters(r)
	type factIdentity struct {
		bucket      int64
		fingerprint string
	}
	seenFacts := map[factIdentity]bool{}
	appendEntry := func(entry usageFactEntry) error {
		if !r.factEntryMatches(entry) {
			return nil
		}
		if entry.BucketStartMS > 0 && entry.Fingerprint != "" {
			identity := factIdentity{bucket: entry.BucketStartMS, fingerprint: entry.Fingerprint}
			if seenFacts[identity] {
				return nil
			}
			seenFacts[identity] = true
		}
		if len(entries) >= usageMaxMergedEntries {
			return storeErr(CodeSnapshotOverflow, "usage evidence exceeds the read budget")
		}
		entries = append(entries, entry)
		return nil
	}
	if len(cached) > 0 {
		key, err := usageDayCacheKey(usageCalendarFilters(r))
		if err != nil {
			return nil, err
		}
		for _, day := range cached {
			payload, ok, err := readUsageDayCache(ctx, tx, key, r.loc.String(), day.Day, day.From, day.To)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, &UsageDayCacheNotReadyError{Day: day.Day}
			}
			for _, entry := range payload.Entries {
				if err := appendEntry(entry); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, interval := range live {
		scope := r
		scope.fromMS, scope.toMS = interval[0], interval[1]
		scope.endpoint = UsageSelector{Mode: "all"}
		scope.provider = UsageSelector{Mode: "all"}
		scope.model = UsageSelector{Mode: "all"}
		scope.status, scope.errorCode, scope.sessionHash = "", "", ""
		if err := usageEachParent(ctx, tx, scope, nil, func(p TurnRequestRecord, attempts []AttemptRecord) error {
			all, _, err := scope.resolveParent(p, attempts)
			if err != nil {
				return err
			}
			entry, err := usageFactEntriesFromParent(p, all, all)
			if err != nil {
				return err
			}
			return appendEntry(entry)
		}); err != nil {
			return nil, err
		}
		facts, err := readUsageFactsMatching(ctx, tx, interval[0], interval[1], &filters)
		if err != nil {
			return nil, err
		}
		for _, entry := range facts {
			if err := appendEntry(entry); err != nil {
				return nil, err
			}
		}
	}
	return entries, nil
}

func readUsageSummaryMerged(ctx context.Context, tx *sql.Tx, r usageReadScope, nowMS int64) (UsageAggregate, error) {
	usageReadHook(ctx, "before-first-select")
	cached, live, err := usageSummarySources(r, nowMS)
	if err != nil {
		return UsageAggregate{}, err
	}
	entries, err := collectUsageEntries(ctx, tx, r, cached, live, nowMS)
	if err != nil {
		return UsageAggregate{}, err
	}
	usageReadHook(ctx, "after-first-parent")
	collector := newUsageMergedCollector(r)
	for _, entry := range entries {
		if err := collector.addEntry(entry); err != nil {
			return UsageAggregate{}, err
		}
	}
	prov := collector.prov.finalize()
	model := collector.model.finalize()
	ends := collector.ends.finalize()
	other, err := collector.otherAggregate(entries, prov, model, ends)
	if err != nil {
		return UsageAggregate{}, err
	}
	series := make([]UsageSeries, len(r.buckets))
	for i, bucket := range r.buckets {
		series[i] = UsageSeries{Bucket: bucket, Metrics: trendMetrics(collector.buckets[i].metrics()), Approx: collector.seriesApprox[i]}
	}
	versions, err := usageSourceRevisionSet(ctx, tx, r.fromMS, r.toMS)
	if err != nil {
		return UsageAggregate{}, err
	}
	raw, err := json.Marshal(versions)
	if err != nil {
		return UsageAggregate{}, storeErr(CodeSchemaMalformed, "usage versions invalid")
	}
	digest := sha256.Sum256(raw)
	return UsageAggregate{
		Metrics:     collector.global.metrics(),
		Series:      series,
		Providers:   usageWeightedDimensionRanking(collector.prov, prov, other.prov),
		Models:      usageWeightedDimensionRanking(collector.model, model, other.model),
		Endpoints:   usageWeightedDimensionRanking(collector.ends, ends, other.endpoint),
		Approx:      collector.approx,
		DataVersion: hex.EncodeToString(digest[:]),
	}, nil
}

func usageDetailRange(r usageReadScope, nowMS int64) (int64, int64) {
	from, to := r.fromMS, r.toMS
	cutoff := nowMS - usageDetailRetentionMS
	if from < cutoff {
		from = cutoff
	}
	if to > nowMS {
		to = nowMS
	}
	if to <= from {
		return 0, 0
	}
	return from, to
}

// usageCoverageMetrics supplies the detail-boundary metadata used by the wire
// coverage object and the page/export boundary.
func usageCoverageBounds(nowMS int64) (detailFrom, detailTo int64) {
	detailFrom = nowMS - usageDetailRetentionMS
	if detailFrom < 0 {
		detailFrom = 0
	}
	return detailFrom, nowMS
}

func usageApproxWeight(entry usageFactEntry, from, to int64) float64 {
	a, b := entry.interval()
	overlap := usageOverlap(a, b, from, to)
	if overlap <= 0 {
		return 0
	}
	return float64(overlap) / float64(b-a)
}

func usageAddWeightedCount(dst *float64, value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return
	}
	*dst += value
}
