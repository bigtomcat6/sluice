package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

type calendarDayRead struct {
	logical, raw, archived int64
	tokens                 calendarTokenTotals
	pruned, evidence       bool
	drillInvalid           bool
}

func (s *Store) ReadUsageCalendar(ctx context.Context, in UsageCalendarQuery, now time.Time) (UsageCalendarData, error) {
	q, err := CanonicalUsageCalendarQuery(in)
	if err != nil {
		return UsageCalendarData{}, err
	}
	if q.Source == "legacy" {
		return s.readUsageCalendarLegacy(ctx, q, now)
	}
	return s.readUsageCalendarUTC(ctx, q, now)
}

type utcCalendarDay struct {
	logical  float64
	tokens   usageWeightedAccumulator
	raw      bool
	archived bool
	approx   bool
}

func (s *Store) readUsageCalendarUTC(ctx context.Context, q UsageCalendarQuery, now time.Time) (UsageCalendarData, error) {
	var out UsageCalendarData
	loc, err := time.LoadLocation(q.Timezone)
	if err != nil {
		return out, storeErr(CodeInvalidInput, "calendar timezone invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, usageReadFailure("calendar unavailable")
	}
	defer tx.Rollback()
	var evidenceFrom int64
	if err := tx.QueryRowContext(ctx, "SELECT evidence_from_ms FROM usage_utc_meta WHERE singleton=1").Scan(&evidenceFrom); err != nil {
		return out, usageReadFailure("calendar metadata unavailable")
	}
	nowMS := now.UnixMilli()
	out.Today = time.UnixMilli(nowMS).In(loc).Format(time.DateOnly)
	out.RetentionDays = UsageHistoryRetentionDays
	out.Source = "utc"
	tz := q.Timezone
	out.Timezone = &tz
	out.StatsVersion = usageStatsVersion
	first := calendarStart(out.Today)
	firstMS, _, err := usageDayBounds(first, q.Timezone)
	if err != nil {
		return out, storeErr(CodeSchemaMalformed, "calendar day invalid")
	}
	days := map[string]*utcCalendarDay{}
	dayAt := func(day string) *utcCalendarDay {
		if days[day] == nil {
			days[day] = &utcCalendarDay{}
		}
		return days[day]
	}
	// Retained detail is exact at its real admission time.
	scope := usageReadScope{
		fromMS: firstMS, toMS: nowMS + 1, endpoint: q.Endpoint, provider: q.Provider, model: q.Model,
		status: q.Status, errorCode: q.ErrorCode, sessionHash: q.SessionHash, loc: loc, nowMS: nowMS,
	}
	if err := usageEachParent(ctx, tx, scope, nil, func(p TurnRequestRecord, attempts []AttemptRecord) error {
		all, matching, err := scope.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		if scope.unitFilter() && len(matching) == 0 {
			return nil
		}
		day := time.UnixMilli(p.StartedAtMS).In(loc).Format(time.DateOnly)
		if day < first || day > out.Today {
			return nil
		}
		entry, err := usageFactEntriesFromParent(p, matching, all)
		if err != nil {
			return err
		}
		st := dayAt(day)
		st.logical += float64(entry.Parent.Logical)
		facts := make([]usageUnitFact, 0, len(entry.Units))
		for _, unit := range entry.Units {
			facts = append(facts, unit.Fact)
		}
		if err := st.tokens.addGroup(entry.Parent, facts, 1); err != nil {
			return err
		}
		st.raw = true
		return nil
	}); err != nil {
		return UsageCalendarData{}, err
	}
	// Archived facts are distributed across the one or two local days their
	// half-hour bucket intersects.
	facts, err := readUsageFactsMatching(ctx, tx, firstMS, nowMS+1, &q)
	if err != nil {
		return UsageCalendarData{}, err
	}
	for _, entry := range facts {
		parent := TurnRequestRecord{EndpointID: entry.EndpointID, Status: entry.Status, ErrorCode: entry.ErrorCode, SessionHash: entry.SessionHash}
		if !q.parentMatches(parent) {
			continue
		}
		matching := make([]usageFactUnit, 0, len(entry.Units))
		for _, unit := range entry.Units {
			if usageSelectorMatchesFact(q.Provider, unit.Provider) && usageSelectorMatchesFact(q.Model, unit.Model) {
				matching = append(matching, unit)
			}
		}
		if (q.Provider.Mode != "all" || q.Model.Mode != "all") && len(matching) == 0 {
			continue
		}
		bucketStart := entry.BucketStartMS
		bucketEnd := bucketStart + usageFactBucketMS
		firstDay := time.UnixMilli(bucketStart).In(loc).Format(time.DateOnly)
		lastDay := time.UnixMilli(bucketEnd - 1).In(loc).Format(time.DateOnly)
		addPart := func(day string, from, to int64) error {
			if day < first || day > out.Today || to <= from {
				return nil
			}
			weight := float64(to-from) / float64(usageFactBucketMS)
			st := dayAt(day)
			st.logical += float64(entry.Parent.Logical) * weight
			facts := make([]usageUnitFact, 0, len(matching))
			for _, unit := range matching {
				facts = append(facts, unit.Fact)
			}
			if err := st.tokens.addGroup(entry.Parent, facts, weight); err != nil {
				return err
			}
			st.archived = true
			if weight < 1 {
				st.approx = true
			}
			return nil
		}
		if firstDay == lastDay {
			if err := addPart(firstDay, bucketStart, bucketEnd); err != nil {
				return UsageCalendarData{}, err
			}
			continue
		}
		_, split, err := usageDayBounds(firstDay, q.Timezone)
		if err != nil {
			return UsageCalendarData{}, err
		}
		if err := addPart(firstDay, bucketStart, split); err != nil {
			return UsageCalendarData{}, err
		}
		if err := addPart(lastDay, split, bucketEnd); err != nil {
			return UsageCalendarData{}, err
		}
	}
	versions, err := usageSourceRevisionSet(ctx, tx, firstMS, nowMS+1)
	if err != nil {
		return UsageCalendarData{}, err
	}
	rawVersions, err := json.Marshal(versions)
	if err != nil {
		return UsageCalendarData{}, storeErr(CodeSchemaMalformed, "calendar versions invalid")
	}
	digest := sha256.Sum256(append(rawVersions, []byte(q.Timezone)...))
	out.DataVersion = hex.EncodeToString(digest[:])
	evidenceDay := time.UnixMilli(evidenceFrom).In(loc).Format(time.DateOnly)
	out.CoverageStarted = evidenceDay
	if out.CoverageStarted < first {
		out.CoverageStarted = first
	}
	if out.CoverageStarted > out.Today {
		out.CoverageStarted = out.Today
	}
	cutoff := nowMS - usageDetailRetentionMS
	start, _ := time.Parse(time.DateOnly, first)
	end, _ := time.Parse(time.DateOnly, out.Today)
	for at := start; !at.After(end); at = at.AddDate(0, 0, 1) {
		day := at.Format(time.DateOnly)
		st := dayAt(day)
		fromMS, toMS, err := usageDayBounds(day, q.Timezone)
		if err != nil {
			return UsageCalendarData{}, err
		}
		metrics := st.tokens.metrics()
		item := UsageCalendarDay{
			Date: day, CountsAvailability: usageAvailable, KnownTokens: metrics.KnownTokens,
			Coverage: "complete", FilterCoverage: "complete", DetailState: "none", Approx: st.approx,
		}
		value := st.logical
		if usageFiniteNonNegative(value) {
			item.LogicalRequests = &value
		} else {
			item.CountsAvailability = usageNumericUnavailable
		}
		if day < out.CoverageStarted {
			// Evidence before the retained-evidence start is never proof of a
			// complete day: surviving detail or facts are partial, and a day with
			// no surviving evidence is missing.
			if st.raw || st.archived {
				item.Coverage = "partial"
			} else {
				item.Coverage = "missing"
			}
		} else if day == out.CoverageStarted || day == out.Today {
			item.Coverage = "partial"
		}
		switch {
		case st.raw && st.archived:
			item.DetailState = "partial"
		case st.raw:
			item.DetailState = "retained"
		case st.archived:
			item.DetailState = "summary_only"
		}
		detailFrom := fromMS
		if detailFrom < cutoff {
			detailFrom = cutoff
		}
		detailTo := toMS
		if detailTo > nowMS {
			detailTo = nowMS
		}
		if st.raw && detailFrom < detailTo {
			item.Drill = &UsageCalendarDrill{FromMS: detailFrom, ToMS: detailTo}
		}
		if item.Coverage != "complete" || item.DetailState == "summary_only" {
			if item.DetailState == "retained" {
				item.DetailState = "unknown"
			}
		}
		out.Days = append(out.Days, item)
	}
	if err := tx.Commit(); err != nil {
		return UsageCalendarData{}, usageReadFailure("calendar read unavailable")
	}
	return out, nil
}

// readUsageCalendarLegacy reads only the old local-date archive. It never
// merges retained request detail, so an old day cannot be counted twice and a
// missing legacy metric is never filled with a new value.
func (s *Store) readUsageCalendarLegacy(ctx context.Context, q UsageCalendarQuery, now time.Time) (UsageCalendarData, error) {
	var out UsageCalendarData
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, usageReadFailure("calendar unavailable")
	}
	defer tx.Rollback()
	var high string
	if err := tx.QueryRowContext(ctx, "SELECT enabled_date,high_water_date FROM usage_calendar_meta WHERE singleton=1").Scan(&out.CoverageStarted, &high); err != nil {
		return out, usageReadFailure("calendar metadata unavailable")
	}
	usageReadHook(ctx, "calendar_metadata")
	out.Today = calendarDate(now.UnixMilli())
	out.RetentionDays = CalendarRetentionDays
	out.Source = "legacy"
	out.StatsVersion = usageStatsVersion
	first := calendarStart(out.Today)
	cutoff := calendarCutoff(high)
	days := map[string]*calendarDayRead{}
	dayAt := func(day string) *calendarDayRead {
		if days[day] == nil {
			days[day] = &calendarDayRead{}
		}
		return days[day]
	}
	rows, err := tx.QueryContext(ctx, "SELECT date,logical_requests,filtered_pruned,"+calendarCounterColumns+" FROM usage_calendar_days WHERE date>=? AND date<=? AND date>=?", first, out.Today, cutoff)
	if err != nil {
		return out, usageReadFailure("calendar days unavailable")
	}
	for rows.Next() {
		var day string
		var count int64
		var pruned bool
		var totals calendarTokenTotals
		if err := rows.Scan(append([]any{&day, &count, &pruned}, totals.dest()...)...); err != nil {
			rows.Close()
			return out, usageReadFailure("calendar days unreadable")
		}
		d := dayAt(day)
		d.pruned = pruned
		d.evidence = true
		if q.all() {
			d.logical = count
			d.archived = count
			d.tokens = totals
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, usageReadFailure("calendar read interrupted")
	}
	if !q.all() {
		where, args, err := calendarGroupWhere(q, first, out.Today, cutoff)
		if err != nil {
			return out, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT g.date,g.fingerprint,g.endpoint_id,g.status,g.error_code,g.session_hash,g.logical_requests,u.ordinal,u.provider_id,u.model_id,`+calendarUnitColumns()+` FROM usage_calendar_groups g LEFT JOIN usage_calendar_units u ON u.date=g.date AND u.fingerprint=g.fingerprint WHERE `+where+` ORDER BY g.date,g.fingerprint,u.ordinal`, args...)
		if err != nil {
			return out, usageReadFailure("calendar groups unavailable")
		}
		counted := map[string]bool{}
		for rows.Next() {
			var day, endpoint, status, session string
			var hash []byte
			var code, provider, model sql.NullString
			var count int64
			var ordinal sql.NullInt64
			counters := make([]sql.NullInt64, 12)
			dest := []any{&day, &hash, &endpoint, &status, &code, &session, &count, &ordinal, &provider, &model}
			for i := range counters {
				dest = append(dest, &counters[i])
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return out, usageReadFailure("calendar group unreadable")
			}
			p := TurnRequestRecord{EndpointID: endpoint, Status: status, SessionHash: session}
			if code.Valid {
				p.ErrorCode = &code.String
			}
			if !q.parentMatches(p) {
				continue
			}
			unitMatches := ordinal.Valid && usageSelectorMatches(q.Provider, provider.String, provider.Valid) && usageSelectorMatches(q.Model, model.String, model.Valid)
			if !unitMatches && (q.Provider.Mode != "all" || q.Model.Mode != "all") {
				continue
			}
			d := dayAt(day)
			key := day + string(hash)
			if !counted[key] {
				usageAddCount(&d.logical, count)
				usageAddCount(&d.archived, count)
				counted[key] = true
			}
			if ordinal.Valid {
				var total calendarTokenTotals
				ptrs := total.dest()
				for i, v := range counters {
					if !v.Valid {
						rows.Close()
						return out, usageReadFailure("calendar counter missing")
					}
					switch p := ptrs[i].(type) {
					case *int64:
						*p = v.Int64
					case *bool:
						*p = v.Int64 == 1
					}
				}
				d.tokens.merge(total)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, usageReadFailure("calendar read interrupted")
		}
	}
	start, _ := time.Parse(time.DateOnly, first)
	end, _ := time.Parse(time.DateOnly, out.Today)
	for at := start; !at.After(end); at = at.AddDate(0, 0, 1) {
		day := at.Format(time.DateOnly)
		d := dayAt(day)
		m := d.tokens.metrics()
		item := UsageCalendarDay{Date: day, LogicalRequests: usageFloatPtr(float64(d.logical)), CountsAvailability: usageAvailable, KnownTokens: m.KnownTokens, Coverage: "complete", FilterCoverage: "complete", DetailState: "none"}
		if item.LogicalRequests == nil {
			item.CountsAvailability = usageNumericUnavailable
		}
		if day <= out.CoverageStarted || day == out.Today {
			item.Coverage = "partial"
		}
		if day < out.CoverageStarted && !d.evidence {
			item.Coverage = "missing"
		}
		if day < cutoff {
			item.Coverage = "missing"
		}
		if d.pruned && !q.all() {
			item.FilterCoverage = "pruned"
		}
		switch {
		case d.archived > 0:
			item.DetailState = "summary_only"
		case d.evidence:
			item.DetailState = "none"
		}
		out.Days = append(out.Days, item)
	}
	raw, err := json.Marshal(out.Days)
	if err != nil {
		return UsageCalendarData{}, storeErr(CodeSchemaMalformed, "calendar data invalid")
	}
	digest := sha256.Sum256(append([]byte(out.Today+"\x00"+out.CoverageStarted+"\x00"), raw...))
	out.DataVersion = hex.EncodeToString(digest[:])
	if err := tx.Commit(); err != nil {
		return UsageCalendarData{}, usageReadFailure("calendar read unavailable")
	}
	return out, nil
}

func usageFloatPtr(v float64) *float64 {
	if !usageFiniteNonNegative(v) {
		return nil
	}
	return &v
}

// usageCalendarSortDays keeps the wire order chronological even when a map is
// used internally.
func usageCalendarSortDays(days []UsageCalendarDay) {
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
}

func calendarUnitColumns() string {
	var s string
	for i, c := range strings.Split(calendarCounterColumns, ",") {
		if i > 0 {
			s += ","
		}
		s += "u." + c
	}
	return s
}

func calendarGroupWhere(q UsageCalendarQuery, first, last, cutoff string) (string, []any, error) {
	parts := []string{"g.date>=?", "g.date<=?", "g.date>=?"}
	args := []any{first, last, cutoff}
	for _, dim := range []struct {
		alias, column string
		selector      UsageSelector
	}{{"g", "endpoint_id", q.Endpoint}, {"u", "provider_id", q.Provider}, {"u", "model_id", q.Model}} {
		sql, values, err := usageSelectorSQL(dim.alias, dim.column, dim.selector)
		if err != nil {
			return "", nil, err
		}
		if sql != "" {
			parts = append(parts, sql)
			args = append(args, values...)
		}
	}
	if q.Provider.Mode != "all" || q.Model.Mode != "all" {
		parts = append(parts, "u.ordinal IS NOT NULL")
	}
	for _, field := range []struct{ column, value string }{{"status", q.Status}, {"error_code", q.ErrorCode}, {"session_hash", q.SessionHash}} {
		if field.value != "" {
			parts = append(parts, "g."+field.column+"=?")
			args = append(args, field.value)
		}
	}
	return strings.Join(parts, " AND "), args, nil
}
