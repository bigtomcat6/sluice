package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// usageMaxGroups bounds each ranking dimension's distinct identity set. The
// reader fails the whole summary rather than returning a truncated ranking.
const usageMaxGroups = 4096

// A summary traverses every matching parent and builds cards, the series and
// three rankings in one read transaction. It needs more headroom than the
// shared snapshot/page/calendar read bound, but remains a hard bound.
const usageSummaryReadTimeout = 5 * time.Second

var errUsagePageStop = errors.New("usage page complete")

// usageReadHookKey carries the deterministic read-boundary hook used by the
// single-read test. Production callers never set it.
type usageReadHookKey struct{}

func usageReadHook(ctx context.Context, stage string) {
	if hook, ok := ctx.Value(usageReadHookKey{}).(func(string)); ok {
		hook(stage)
	}
}

type usageReadScope struct {
	fromMS, toMS                   int64
	buckets                        []UsageBucket
	sort                           string
	endpoint, provider, model      UsageSelector
	status, errorCode, sessionHash string
	loc                            *time.Location
	nowMS                          int64
}

func newUsageReadScope(scope UsageScope) (usageReadScope, error) {
	kind := scope.Query.Bucket
	if kind != "hour" && kind != "day" {
		return usageReadScope{}, storeErr(CodeInvalidInput, "usage scope invalid")
	}
	if scope.FromMS < 0 || scope.ToMS <= scope.FromMS || scope.ToMS-scope.FromMS > usageSpanLimit(kind).Milliseconds() || len(scope.Buckets) == 0 || len(scope.Buckets) > usageBucketLimit(kind) {
		return usageReadScope{}, storeErr(CodeInvalidInput, "usage scope invalid")
	}
	switch scope.Query.Sort {
	case "tokens", "dispatch":
	default:
		return usageReadScope{}, storeErr(CodeInvalidInput, "usage sort invalid")
	}
	endpoint, err := canonicalUsageSelector(scope.Query.Endpoint)
	if err != nil {
		return usageReadScope{}, err
	}
	provider, err := canonicalUsageSelector(scope.Query.Provider)
	if err != nil {
		return usageReadScope{}, err
	}
	model, err := canonicalUsageSelector(scope.Query.Model)
	if err != nil {
		return usageReadScope{}, err
	}
	loc, err := time.LoadLocation(scope.Query.Time.Timezone)
	if err != nil {
		return usageReadScope{}, storeErr(CodeInvalidInput, "usage timezone invalid")
	}
	return usageReadScope{
		fromMS: scope.FromMS, toMS: scope.ToMS, buckets: scope.Buckets, sort: scope.Query.Sort,
		endpoint: endpoint, provider: provider, model: model,
		status: scope.Query.Status, errorCode: scope.Query.ErrorCode, sessionHash: scope.Query.SessionHash,
		loc: loc, nowMS: scope.NowMS,
	}, nil
}

func (r usageReadScope) unitFilter() bool {
	return r.provider.Mode != "all" || r.model.Mode != "all"
}

func usageSelectorSQL(alias, column string, sel UsageSelector) (string, []any, error) {
	ref := alias + "." + column
	switch sel.Mode {
	case "all":
		return "", nil, nil
	case "key":
		return ref + "=?", []any{sel.Key}, nil
	case "unknown":
		// Missing identity, never a reserved literal key.
		return "(" + ref + " IS NULL OR " + ref + "='')", nil, nil
	case "other":
		placeholders := make([]string, len(sel.Excluded))
		args := make([]any, len(sel.Excluded))
		for i, key := range sel.Excluded {
			placeholders[i] = "?"
			args[i] = key
		}
		return "(" + ref + " IS NOT NULL AND " + ref + "<>'' AND " + ref + " NOT IN (" + strings.Join(placeholders, ",") + "))", args, nil
	default:
		return "", nil, storeErr(CodeInvalidInput, "usage selector invalid")
	}
}

func (r usageReadScope) unitPredicate() (string, []any, bool, error) {
	providerAttempt, providerAttemptArgs, err := usageSelectorSQL("ua", "provider_id", r.provider)
	if err != nil {
		return "", nil, false, err
	}
	modelAttempt, modelAttemptArgs, err := usageSelectorSQL("ua", "model_id", r.model)
	if err != nil {
		return "", nil, false, err
	}
	providerParent, providerParentArgs, err := usageSelectorSQL("p", "provider_id", r.provider)
	if err != nil {
		return "", nil, false, err
	}
	modelParent, modelParentArgs, err := usageSelectorSQL("p", "model_id", r.model)
	if err != nil {
		return "", nil, false, err
	}
	if providerAttempt == "" && modelAttempt == "" {
		return "", nil, false, nil
	}
	attempt := "EXISTS (SELECT 1 FROM request_attempts ua WHERE ua.request_id=p.request_id"
	args := make([]any, 0, len(providerAttemptArgs)+len(modelAttemptArgs)+len(providerParentArgs)+len(modelParentArgs))
	if providerAttempt != "" {
		attempt += " AND " + providerAttempt
		args = append(args, providerAttemptArgs...)
	}
	if modelAttempt != "" {
		attempt += " AND " + modelAttempt
		args = append(args, modelAttemptArgs...)
	}
	attempt += ")"
	compat := "p.attempt_count=0 AND p.failover_state='none'"
	if providerParent != "" {
		compat += " AND " + providerParent
		args = append(args, providerParentArgs...)
	}
	if modelParent != "" {
		compat += " AND " + modelParent
		args = append(args, modelParentArgs...)
	}
	return "(" + attempt + " OR (" + compat + "))", args, true, nil
}

func (r usageReadScope) parentSQL(page *UsagePageInput) (string, []any, error) {
	where := []string{"p.started_at_ms>=?", "p.started_at_ms<?"}
	args := []any{r.fromMS, r.toMS}
	endpointSQL, endpointArgs, err := usageSelectorSQL("p", "endpoint_id", r.endpoint)
	if err != nil {
		return "", nil, err
	}
	if endpointSQL != "" {
		where = append(where, endpointSQL)
		args = append(args, endpointArgs...)
	}
	if r.status != "" {
		where = append(where, "p.status=?")
		args = append(args, r.status)
	}
	if r.errorCode != "" {
		where = append(where, "p.error_code=?")
		args = append(args, r.errorCode)
	}
	if r.sessionHash != "" {
		where = append(where, "p.session_hash=?")
		args = append(args, r.sessionHash)
	}
	unitSQL, unitArgs, required, err := r.unitPredicate()
	if err != nil {
		return "", nil, err
	}
	if required {
		where = append(where, unitSQL)
		args = append(args, unitArgs...)
	}
	if page != nil && page.AfterTimeMS != nil {
		where = append(where, "(p.started_at_ms<? OR (p.started_at_ms=? AND p.request_id>?))")
		args = append(args, *page.AfterTimeMS, *page.AfterTimeMS, page.AfterID)
	}
	query := "SELECT " +
		hotProjectionForAlias(expectedColumns["request_records"], "p") + "," +
		hotProjectionForAlias(expectedColumns["request_attempts"], "a") +
		" FROM request_records p LEFT JOIN request_attempts a ON a.request_id=p.request_id WHERE " +
		strings.Join(where, " AND ") +
		" ORDER BY p.started_at_ms DESC,p.request_id ASC"
	return query, args, nil
}

// usageParentSQL exposes the exact parent read for query-plan checks.
func usageParentSQL(scope UsageScope, page *UsagePageInput) (string, []any, error) {
	r, err := newUsageReadScope(scope)
	if err != nil {
		return "", nil, err
	}
	return r.parentSQL(page)
}

type usageValueScanner struct{ values []any }

func (s usageValueScanner) Scan(dest ...any) error {
	if len(dest) != len(s.values) {
		return storeErr(CodeSchemaMalformed, "usage row width invalid")
	}
	for i := range dest {
		target, ok := dest[i].(*any)
		if !ok {
			return storeErr(CodeSchemaMalformed, "usage row destination invalid")
		}
		*target = s.values[i]
	}
	return nil
}

func scanUsageJoined(rows *sql.Rows) (TurnRequestRecord, *AttemptRecord, error) {
	parentValues := make([]any, len(expectedColumns["request_records"]))
	attemptValues := make([]any, len(expectedColumns["request_attempts"]))
	dest := make([]any, 0, len(parentValues)+len(attemptValues))
	for i := range parentValues {
		dest = append(dest, &parentValues[i])
	}
	for i := range attemptValues {
		dest = append(dest, &attemptValues[i])
	}
	if err := rows.Scan(dest...); err != nil {
		return TurnRequestRecord{}, nil, err
	}
	parent, err := scanTurnRequest(usageValueScanner{values: parentValues})
	if err != nil {
		return TurnRequestRecord{}, nil, err
	}
	if attemptValues[0] == nil {
		return parent, nil, nil
	}
	attempt, err := scanAttempt(usageValueScanner{values: attemptValues})
	if err != nil {
		return TurnRequestRecord{}, nil, err
	}
	return parent, &attempt, nil
}

func usageReadFailure(detail string) error {
	return storeErr(CodeSnapshotTimeout, "%s", detail)
}

func usageEachParent(ctx context.Context, tx *sql.Tx, r usageReadScope, page *UsagePageInput, fn func(TurnRequestRecord, []AttemptRecord) error) error {
	query, args, err := r.parentSQL(page)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return usageReadFailure("usage read unavailable")
	}
	defer rows.Close()
	var current TurnRequestRecord
	var attempts []AttemptRecord
	have := false
	flush := func() error {
		if !have {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return usageReadFailure("usage read budget exceeded")
		}
		sort.Slice(attempts, func(i, j int) bool { return attempts[i].Number < attempts[j].Number })
		if err := fn(current, attempts); err != nil {
			return err
		}
		have = false
		attempts = nil
		return nil
	}
	for rows.Next() {
		if ctx.Err() != nil {
			return usageReadFailure("usage read budget exceeded")
		}
		parent, attempt, err := scanUsageJoined(rows)
		if err != nil {
			if ctx.Err() != nil {
				return usageReadFailure("usage read budget exceeded")
			}
			var se *Error
			if errors.As(err, &se) {
				return err
			}
			return storeErr(CodeSchemaMalformed, "usage metadata unreadable")
		}
		if !have {
			current, have = parent, true
		} else if parent.RequestID != current.RequestID {
			if err := flush(); err != nil {
				if errors.Is(err, errUsagePageStop) {
					return nil
				}
				return err
			}
			current, have = parent, true
		}
		if attempt != nil {
			attempts = append(attempts, *attempt)
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return usageReadFailure("usage read budget exceeded")
		}
		return storeErr(CodeSchemaMalformed, "usage metadata unreadable")
	}
	if err := flush(); err != nil {
		if errors.Is(err, errUsagePageStop) {
			return nil
		}
		return err
	}
	return nil
}

func usageParentMode(p TurnRequestRecord, attempts int) (string, error) {
	malformed := func() (string, error) {
		return "", storeErr(CodeSchemaMalformed, "usage attempt metadata invalid")
	}
	// The legacy compatibility unit exists only for an attempt-free
	// single-dispatch parent. A failover local failure keeps its logical row but
	// has no unit and therefore no synthetic dispatch.
	if int64(attempts) != p.AttemptCount || p.AttemptCount < 0 || p.AttemptCount > MaxAttempts {
		return malformed()
	}
	switch {
	case p.AttemptCount == 0:
		switch p.FailoverState {
		case "", "none":
			return "compat", nil
		case "failed", "all_cooling":
			if p.Status == "inflight" {
				return malformed()
			}
			return "none", nil
		default:
			return malformed()
		}
	case p.AttemptCount <= MaxAttempts:
		switch p.FailoverState {
		case "attempting":
			// StartAttempt writes this while the parent is inflight. Startup
			// recovery later marks the parent and unfinished attempts
			// interrupted in one transaction but intentionally leaves
			// failover_state='attempting'. Only that recovered shape is valid
			// outside inflight; it carries the recovery stamp and still has no
			// finish time.
			switch p.Status {
			case "inflight":
			case "interrupted":
				if p.RecoveredAtMS == nil || p.FinishedAtMS != nil {
					return malformed()
				}
			default:
				return malformed()
			}
		case "used", "not_needed", "failed":
			if p.Status == "inflight" {
				return malformed()
			}
			// Any request with two or more recorded attempts actually used
			// failover, so not_needed can only describe one attempt.
			if p.AttemptCount >= 2 && p.FailoverState == "not_needed" {
				return malformed()
			}
		default:
			return malformed()
		}
		return "attempts", nil
	default:
		return malformed()
	}
}

func usageIntCopy(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func usageStringPtr(v string) *string {
	s := v
	return &s
}

func usageIdentity(v *string) (string, bool) {
	if v == nil || !configuredIDRE.MatchString(*v) {
		return "", false
	}
	return *v, true
}

func usageUnitFromAttempt(a AttemptRecord) (usageUnit, error) {
	usage := CompletionUsage{PromptTokens: a.PromptTokens, CachedTokens: a.CachedTokens, OutputTokens: a.OutputTokens, ReasoningTokens: a.ReasoningTokens, State: a.UsageState}
	dispatch, source, err := resolveDispatch(a.DispatchStarted, a.UpstreamStatus, usage)
	if err != nil {
		return usageUnit{}, err
	}
	number := a.Number
	var duration *int64
	if a.FinishedAtMS != nil && *a.FinishedAtMS >= a.StartedAtMS {
		d := *a.FinishedAtMS - a.StartedAtMS
		duration = &d
	}
	return usageUnit{
		View: UsageUnitView{
			Number: &number, Provider: usageStringPtr(a.Provider), Model: usageStringPtr(a.Model),
			UpstreamModel: usageStringPtr(a.UpstreamModel), DispatchStarted: dispatch, EvidenceSource: source,
		},
		Status: a.Status, FinishedAtMS: usageIntCopy(a.FinishedAtMS), DurationMS: duration,
		TTFTMS: usageIntCopy(a.TTFTMS), AnswerGenerationMS: usageIntCopy(a.AnswerGenerationMS), Usage: usage,
	}, nil
}

func usageUnitFromParent(p TurnRequestRecord) (usageUnit, error) {
	dispatch, source, err := resolveDispatch(p.DispatchStarted, p.UpstreamStatus, CompletionUsage{
		PromptTokens: p.PromptTokens, CachedTokens: p.CachedTokens, OutputTokens: p.OutputTokens, ReasoningTokens: p.ReasoningTokens, State: p.UsageState,
	})
	if err != nil {
		return usageUnit{}, err
	}
	return usageUnit{
		View: UsageUnitView{
			Number: nil, Provider: usageStringPtr(p.ProviderID), Model: usageStringPtr(p.ModelID),
			UpstreamModel: usageStringPtr(p.UpstreamModel), DispatchStarted: dispatch, EvidenceSource: source,
		},
		Status: p.Status, FinishedAtMS: usageIntCopy(p.FinishedAtMS), DurationMS: usageIntCopy(p.DurationMS),
		TTFTMS: usageIntCopy(p.TTFTMS), AnswerGenerationMS: usageIntCopy(p.AnswerGenerationMS),
		Usage: CompletionUsage{
			PromptTokens: p.PromptTokens, CachedTokens: p.CachedTokens, OutputTokens: p.OutputTokens,
			ReasoningTokens: p.ReasoningTokens, State: p.UsageState,
		},
	}, nil
}

func usageSelectorMatches(sel UsageSelector, identity string, known bool) bool {
	switch sel.Mode {
	case "all":
		return true
	case "key":
		return known && identity == sel.Key
	case "unknown":
		return !known
	case "other":
		return known && !slicesContains(sel.Excluded, identity)
	default:
		return false
	}
}

func slicesContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (r usageReadScope) resolveParent(p TurnRequestRecord, attempts []AttemptRecord) ([]usageUnit, []usageUnit, error) {
	mode, err := usageParentMode(p, len(attempts))
	if err != nil {
		return nil, nil, err
	}
	all := make([]usageUnit, 0, len(attempts))
	switch mode {
	case "attempts":
		for i, attempt := range attempts {
			if attempt.RequestID != p.RequestID || attempt.Number != int64(i+1) {
				return nil, nil, storeErr(CodeSchemaMalformed, "usage attempt order invalid")
			}
			unit, err := usageUnitFromAttempt(attempt)
			if err != nil {
				return nil, nil, err
			}
			all = append(all, unit)
		}
	case "compat":
		unit, err := usageUnitFromParent(p)
		if err != nil {
			return nil, nil, err
		}
		all = append(all, unit)
	case "none":
	default:
		return nil, nil, storeErr(CodeSchemaMalformed, "usage parent metadata invalid")
	}
	matching := make([]usageUnit, 0, len(all))
	for _, unit := range all {
		provider, providerKnown := usageIdentity(unit.View.Provider)
		model, modelKnown := usageIdentity(unit.View.Model)
		if usageSelectorMatches(r.provider, provider, providerKnown) && usageSelectorMatches(r.model, model, modelKnown) {
			matching = append(matching, unit)
		}
	}
	return all, matching, nil
}

func usageBucketIndex(buckets []UsageBucket, at int64) int {
	i := sort.Search(len(buckets), func(i int) bool { return buckets[i].ToMS > at })
	if i < len(buckets) && buckets[i].FromMS <= at {
		return i
	}
	return -1
}

type usageDimension struct {
	sort    string
	groups  map[string]*usageAccumulator
	unknown *usageAccumulator
}

func newUsageDimension(sortBy string) *usageDimension {
	return &usageDimension{sort: sortBy, groups: map[string]*usageAccumulator{}}
}

func (d *usageDimension) group(key string) (*usageAccumulator, error) {
	if acc, ok := d.groups[key]; ok {
		return acc, nil
	}
	if len(d.groups) >= usageMaxGroups {
		return nil, storeErr(CodeSnapshotOverflow, "usage grouping exceeds the read budget")
	}
	acc := &usageAccumulator{}
	d.groups[key] = acc
	return acc, nil
}

func (d *usageDimension) addParent(p TurnRequestRecord, matching, all []usageUnit, identity func(usageUnit) (string, bool)) error {
	grouped := make(map[string][]usageUnit, 2)
	var unknown []usageUnit
	for _, unit := range matching {
		key, known := identity(unit)
		if !known {
			unknown = append(unknown, unit)
			continue
		}
		grouped[key] = append(grouped[key], unit)
	}
	for key, units := range grouped {
		acc, err := d.group(key)
		if err != nil {
			return err
		}
		if err := acc.addParent(p, units, all); err != nil {
			return err
		}
	}
	if len(unknown) > 0 {
		if d.unknown == nil {
			d.unknown = &usageAccumulator{}
		}
		if err := d.unknown.addParent(p, unknown, all); err != nil {
			return err
		}
	}
	return nil
}

type usageDimensionResult struct {
	keys        []string
	top         []string
	otherNeeded bool
	unavailable bool
}

func (d *usageDimension) finalize() usageDimensionResult {
	result := usageDimensionResult{keys: make([]string, 0, len(d.groups))}
	values := make(map[string]int64, len(d.groups))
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
		if value := usageMetricSafeInt(metric); value != nil {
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

func usageProviderIdentity(unit usageUnit) (string, bool) { return usageIdentity(unit.View.Provider) }
func usageModelIdentity(unit usageUnit) (string, bool)    { return usageIdentity(unit.View.Model) }

func usageEndpointIdentity(p TurnRequestRecord) (string, bool) {
	if !configuredIDRE.MatchString(p.EndpointID) {
		return "", false
	}
	return p.EndpointID, true
}

type usageSummaryCollector struct {
	r       usageReadScope
	global  usageAccumulator
	buckets []usageAccumulator
	prov    *usageDimension
	model   *usageDimension
	ends    *usageDimension
}

func newUsageSummaryCollector(r usageReadScope) *usageSummaryCollector {
	return &usageSummaryCollector{
		r: r, buckets: make([]usageAccumulator, len(r.buckets)),
		prov: newUsageDimension(r.sort), model: newUsageDimension(r.sort), ends: newUsageDimension(r.sort),
	}
}

func (c *usageSummaryCollector) addParent(p TurnRequestRecord, attempts []AttemptRecord) error {
	all, matching, err := c.r.resolveParent(p, attempts)
	if err != nil {
		return err
	}
	if c.r.unitFilter() && len(matching) == 0 {
		return nil
	}
	if err := c.global.addParent(p, matching, all); err != nil {
		return err
	}
	index := usageBucketIndex(c.r.buckets, p.StartedAtMS)
	if index < 0 {
		return storeErr(CodeSchemaMalformed, "usage bucket coverage invalid")
	}
	if err := c.buckets[index].addParent(p, matching, all); err != nil {
		return err
	}
	if err := c.prov.addParent(p, matching, all, usageProviderIdentity); err != nil {
		return err
	}
	if err := c.model.addParent(p, matching, all, usageModelIdentity); err != nil {
		return err
	}
	key, known := usageEndpointIdentity(p)
	if !known {
		if c.ends.unknown == nil {
			c.ends.unknown = &usageAccumulator{}
		}
		return c.ends.unknown.addParent(p, matching, all)
	}
	acc, err := c.ends.group(key)
	if err != nil {
		return err
	}
	return acc.addParent(p, matching, all)
}

func usageUnitsOutside(units []usageUnit, excluded map[string]bool, identity func(usageUnit) (string, bool)) []usageUnit {
	var out []usageUnit
	for _, unit := range units {
		key, known := identity(unit)
		if !known || excluded[key] {
			continue
		}
		out = append(out, unit)
	}
	return out
}

func usageDimensionRanking(d *usageDimension, result usageDimensionResult, other *usageAccumulator) UsageRanking {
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

type usageOtherAggregate struct {
	prov, model, endpoint                   *usageAccumulator
	provNeeded, modelNeeded, endpointNeeded bool
	provTop, modelTop, endpointTop          map[string]bool
}

func usageTopSet(keys []string) map[string]bool {
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key] = true
	}
	return out
}

func (c *usageSummaryCollector) otherAggregate(ctx context.Context, tx *sql.Tx, prov, model, ends usageDimensionResult) (*usageOtherAggregate, error) {
	// Other is a second pass over the same read snapshot. Summing the first
	// pass's per-key accumulators would count a parent once per group and would
	// make Other's logical request count wrong.
	other := &usageOtherAggregate{
		provNeeded: prov.otherNeeded, modelNeeded: model.otherNeeded, endpointNeeded: ends.otherNeeded,
		provTop: usageTopSet(prov.top), modelTop: usageTopSet(model.top), endpointTop: usageTopSet(ends.top),
	}
	if !other.provNeeded && !other.modelNeeded && !other.endpointNeeded {
		return other, nil
	}
	accumulator := func(target **usageAccumulator) *usageAccumulator {
		if *target == nil {
			*target = &usageAccumulator{}
		}
		return *target
	}
	if err := usageEachParent(ctx, tx, c.r, nil, func(p TurnRequestRecord, attempts []AttemptRecord) error {
		all, matching, err := c.r.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		if c.r.unitFilter() && len(matching) == 0 {
			return nil
		}
		if other.provNeeded {
			units := usageUnitsOutside(matching, other.provTop, usageProviderIdentity)
			if len(units) > 0 {
				if err := accumulator(&other.prov).addParent(p, units, all); err != nil {
					return err
				}
			}
		}
		if other.modelNeeded {
			units := usageUnitsOutside(matching, other.modelTop, usageModelIdentity)
			if len(units) > 0 {
				if err := accumulator(&other.model).addParent(p, units, all); err != nil {
					return err
				}
			}
		}
		if other.endpointNeeded {
			key, known := usageEndpointIdentity(p)
			if known && !other.endpointTop[key] {
				if err := accumulator(&other.endpoint).addParent(p, matching, all); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return other, nil
}

func (s *Store) readUsageSummary(ctx context.Context, tx *sql.Tx, r usageReadScope) (UsageAggregate, error) {
	return readUsageSummaryMerged(ctx, tx, r, r.nowMS)
}

// ReadUsageSummary reads cards, series and all three rankings from one SQLite
// read transaction. Grouping is bounded; exceeding the key budget fails the
// whole read instead of returning a partial ranking.
func (s *Store) ReadUsageSummary(ctx context.Context, scope UsageScope) (UsageAggregate, error) {
	r, err := newUsageReadScope(scope)
	if err != nil {
		return UsageAggregate{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UsageAggregate{}, usageReadFailure("usage read unavailable")
	}
	defer tx.Rollback()
	got, err := s.readUsageSummary(ctx, tx, r)
	if err != nil {
		return UsageAggregate{}, err
	}
	if ctx.Err() != nil {
		return UsageAggregate{}, usageReadFailure("usage read budget exceeded")
	}
	if err := tx.Commit(); err != nil {
		return UsageAggregate{}, usageReadFailure("usage read unavailable")
	}
	return got, nil
}

// QueryUsageRequests reads one logical-request page by parent start time and
// request id, within a single read transaction.
func (s *Store) QueryUsageRequests(ctx context.Context, page UsagePageInput) (UsagePage, error) {
	r, err := newUsageReadScope(page.Scope)
	if err != nil {
		return UsagePage{}, err
	}
	if page.Limit < 1 || page.Limit > 100 {
		return UsagePage{}, storeErr(CodeInvalidInput, "usage page limit invalid")
	}
	if page.AfterTimeMS == nil {
		if page.AfterID != "" {
			return UsagePage{}, storeErr(CodeInvalidInput, "usage page boundary invalid")
		}
	} else if *page.AfterTimeMS < r.fromMS || *page.AfterTimeMS >= r.toMS || !validHex(page.AfterID, 32) {
		return UsagePage{}, storeErr(CodeInvalidInput, "usage page boundary invalid")
	}
	detailFrom, detailTo := usageDetailRange(r, r.nowMS)
	if detailFrom == 0 {
		return UsagePage{Items: []UsageRow{}, More: false}, nil
	}
	detailScope := r
	detailScope.fromMS, detailScope.toMS = detailFrom, detailTo
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UsagePage{}, usageReadFailure("usage read unavailable")
	}
	defer tx.Rollback()
	items := make([]UsageRow, 0, page.Limit)
	more := false
	seen := 0
	if err := usageEachParent(ctx, tx, detailScope, &page, func(p TurnRequestRecord, attempts []AttemptRecord) error {
		all, matching, err := detailScope.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		if detailScope.unitFilter() && len(matching) == 0 {
			return nil
		}
		if seen == page.Limit {
			more = true
			return errUsagePageStop
		}
		seen++
		var acc usageAccumulator
		if err := acc.addParent(p, matching, all); err != nil {
			return err
		}
		metrics := acc.metrics()
		elapsed := LogicalElapsed(p)
		units := make([]UsageUnitView, 0, len(matching))
		for _, unit := range matching {
			units = append(units, unit.View)
		}
		items = append(items, UsageRow{
			Request: p, MatchingUnits: units, Metrics: metrics,
			LogicalElapsedMS: usageMetricSafeInt(elapsed), LogicalElapsedAvailability: elapsed.Availability,
		})
		return nil
	}); err != nil {
		return UsagePage{}, err
	}
	if ctx.Err() != nil {
		return UsagePage{}, usageReadFailure("usage read budget exceeded")
	}
	if err := tx.Commit(); err != nil {
		return UsagePage{}, usageReadFailure("usage read unavailable")
	}
	return UsagePage{Items: items, More: more}, nil
}
