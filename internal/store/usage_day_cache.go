package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// ErrUsageCacheNotReady is returned when a historical summary needs a complete
// local day that has no cache row valid for the current source revisions. The
// control layer maps it to 409 usage_cache_not_ready; it is never replaced by a
// synchronous full-range scan.
var ErrUsageCacheNotReady = errors.New("usage cache not ready")

// UsageDayCacheNotReadyError names the complete local day whose durable
// payload is missing or unusable. It unwraps to ErrUsageCacheNotReady so the
// control layer keeps its existing 409 contract while the cache service can
// enqueue a targeted rebuild instead of waiting for a synchronous scan.
type UsageDayCacheNotReadyError struct {
	Day string
}

func (e *UsageDayCacheNotReadyError) Error() string { return ErrUsageCacheNotReady.Error() }
func (e *UsageDayCacheNotReadyError) Unwrap() error { return ErrUsageCacheNotReady }

// ErrUsageCacheStale means the read snapshot used to build a day no longer
// matches the revisions observed at write time. The worker retries that day.
var ErrUsageCacheStale = errors.New("usage cache stale")

// usageDayPayload is the derived, timezone-scoped cache of one complete local
// day. It contains base statistics (not final ratios or Top20) and every
// retained detail/fact identity, unfiltered, so a later read can apply any
// filter to the same evidence.
type usageDayPayload struct {
	StatsVersion    int              `json:"stats_version"`
	Timezone        string           `json:"timezone"`
	Date            string           `json:"date"`
	FromMS          int64            `json:"from_ms"`
	ToMS            int64            `json:"to_ms"`
	SourceRevisions map[string]int64 `json:"source_versions"`
	Entries         []usageFactEntry `json:"entries"`
	Approximated    bool             `json:"approximated"`
}

// UsageDayCacheKey is the stable digest of the timezone and stats version.
// Filters, bucket, sort and relative range never change the day evidence, so
// they never create a second identity; filter-scoped answers are applied when
// the shared day is read.
func UsageDayCacheKey(q UsageCalendarQuery) (string, error) {
	return usageDayCacheKey(q)
}

func usageDayCacheKey(q UsageCalendarQuery) (string, error) {
	canonical, err := CanonicalUsageCalendarQuery(q)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(struct {
		Timezone     string `json:"timezone"`
		StatsVersion int    `json:"stats_version"`
	}{Timezone: canonical.Timezone, StatsVersion: usageStatsVersion})
	if err != nil {
		return "", storeErr(CodeInvalidInput, "usage cache key invalid")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func usageDayBounds(day, timezone string) (int64, int64, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return 0, 0, storeErr(CodeInvalidInput, "usage cache timezone invalid")
	}
	at, err := time.Parse(time.DateOnly, day)
	if err != nil || at.Format(time.DateOnly) != day {
		return 0, 0, storeErr(CodeInvalidInput, "usage cache date invalid")
	}
	year, month, date := at.Date()
	from, err := usageLocalMidnight(loc, year, month, date)
	if err != nil {
		return 0, 0, err
	}
	nextYear, nextMonth, nextDate := usageCalendarDate(year, month, date, 1)
	to, err := usageLocalMidnight(loc, nextYear, nextMonth, nextDate)
	if err != nil || !to.After(from) {
		return 0, 0, storeErr(CodeInvalidInput, "usage cache day boundary invalid")
	}
	return from.UnixMilli(), to.UnixMilli(), nil
}

// UsageDayBounds exposes one local day's exact UTC interval to the cache
// scheduler. It never changes the cache key or the query range.
func UsageDayBounds(day, timezone string) (int64, int64, error) {
	return usageDayBounds(day, timezone)
}

// usageDayCacheRequired reports whether one complete local day must be served
// from the derived day cache. A day is cacheable only when it is entirely
// older than the 72h detail boundary (so its evidence can no longer change
// from a late completion), starts inside the rolling 1000-day history window,
// and lies entirely inside the requesting range. Zero range bounds mean the
// day's own boundary. Everything else is read live, including today and the
// days intersecting the detail boundary.
func usageDayCacheRequired(day string, timezone string, fromMS, toMS, nowMS int64) bool {
	dayFrom, dayTo, err := usageDayBounds(day, timezone)
	if err != nil {
		return false
	}
	if fromMS == 0 {
		fromMS = dayFrom
	}
	if toMS == 0 {
		toMS = dayTo
	}
	return dayTo <= nowMS-usageDetailRetentionMS &&
		usageFactBucketStart(dayFrom) >= nowMS-usageHistoryRetentionMS &&
		dayFrom >= fromMS && dayTo <= toMS
}

// UsageDayCacheRequired exposes the same completeness rule used by summaries
// and the cache scheduler so neither side invents a second definition.
func UsageDayCacheRequired(day string, timezone string, fromMS, toMS, nowMS int64) bool {
	return usageDayCacheRequired(day, timezone, fromMS, toMS, nowMS)
}

func usageDayOf(nowMS int64, timezone string) (string, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return "", storeErr(CodeInvalidInput, "usage cache timezone invalid")
	}
	return time.UnixMilli(nowMS).In(loc).Format(time.DateOnly), nil
}

// BuildUsageDay reads retained detail, archived facts and the complete revision
// vector from one read snapshot. It writes nothing; the caller writes through
// WriteUsageDayCache, which revalidates the revisions in the write transaction.
func (s *Store) BuildUsageDay(ctx context.Context, cacheKey, timezone, day string, nowMS int64) (usageDayPayload, error) {
	defer s.observeOperationSince(OperationUsageDayCacheBuild, time.Now())
	var out usageDayPayload
	if len(cacheKey) != 64 || !validHex(cacheKey, 64) {
		return out, storeErr(CodeInvalidInput, "usage cache key invalid")
	}
	from, to, err := usageDayBounds(day, timezone)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, usageReadFailure("usage cache unavailable")
	}
	defer tx.Rollback()
	out = usageDayPayload{
		StatsVersion: usageStatsVersion, Timezone: timezone, Date: day, FromMS: from, ToMS: to,
		Entries: []usageFactEntry{},
	}
	versions, err := usageSourceRevisionSet(ctx, tx, from, to)
	if err != nil {
		return usageDayPayload{}, err
	}
	out.SourceRevisions = versions
	scope := usageReadScope{
		fromMS: from, toMS: to, endpoint: UsageSelector{Mode: "all"},
		provider: UsageSelector{Mode: "all"}, model: UsageSelector{Mode: "all"},
	}
	if err := usageEachParent(ctx, tx, scope, nil, func(p TurnRequestRecord, attempts []AttemptRecord) error {
		all, matching, err := scope.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		_ = matching
		entry, err := usageFactEntriesFromParent(p, all, all)
		if err != nil {
			return err
		}
		// Detail is exact; mark it explicitly as a point entry.
		entry.BucketStartMS = 0
		out.Entries = append(out.Entries, entry)
		return nil
	}); err != nil {
		return usageDayPayload{}, err
	}
	facts, err := readUsageFactsMatching(ctx, tx, from, to, nil)
	if err != nil {
		return usageDayPayload{}, err
	}
	out.Entries = append(out.Entries, facts...)
	for _, entry := range facts {
		if entry.BucketStartMS < from || entry.BucketStartMS+usageFactBucketMS > to {
			out.Approximated = true
		}
	}
	if ctx.Err() != nil {
		return usageDayPayload{}, usageReadFailure("usage cache read budget exceeded")
	}
	if err := tx.Commit(); err != nil {
		return usageDayPayload{}, usageReadFailure("usage cache unavailable")
	}
	return out, nil
}

// readUsageFacts loads every group/unit in buckets intersecting [from,to). The
// caller applies selectors in Go so provider/model must match the same unit and
// a high-cardinality identity set is never pruned to 4096.
func readUsageFacts(ctx context.Context, q schemaQueryer, from, to int64) ([]usageFactEntry, error) {
	return readUsageFactsMatching(ctx, q, from, to, nil)
}

// readUsageFactsMatching narrows the group set in SQL without collapsing unit
// cardinality. A provider/model predicate requires the same unit to satisfy
// both selectors; all units of a selected group are then available for the
// exact logical/retry and token projection.
func readUsageFactsMatching(ctx context.Context, q schemaQueryer, from, to int64, filter *UsageCalendarQuery) ([]usageFactEntry, error) {
	start := from / usageFactBucketMS * usageFactBucketMS
	where := []string{"g.bucket_start_ms>=?", "g.bucket_start_ms<?"}
	args := []any{start, to}
	if filter != nil {
		if sqlText, values, err := usageSelectorSQL("g", "endpoint_id", filter.Endpoint); err != nil {
			return nil, err
		} else if sqlText != "" {
			where = append(where, sqlText)
			args = append(args, values...)
		}
		for _, field := range []struct{ column, value string }{{"status", filter.Status}, {"error_code", filter.ErrorCode}, {"session_hash", filter.SessionHash}} {
			if field.value != "" {
				where = append(where, "g."+field.column+"=?")
				args = append(args, field.value)
			}
		}
		if filter.Provider.Mode != "all" || filter.Model.Mode != "all" {
			exists := []string{"u.bucket_start_ms=g.bucket_start_ms", "u.fingerprint=g.fingerprint"}
			if sqlText, values, err := usageSelectorSQL("u", "provider_id", filter.Provider); err != nil {
				return nil, err
			} else if sqlText != "" {
				exists = append(exists, sqlText)
				args = append(args, values...)
			}
			if sqlText, values, err := usageSelectorSQL("u", "model_id", filter.Model); err != nil {
				return nil, err
			} else if sqlText != "" {
				exists = append(exists, sqlText)
				args = append(args, values...)
			}
			where = append(where, "EXISTS (SELECT 1 FROM usage_utc_units u WHERE "+strings.Join(exists, " AND ")+")")
		}
	}
	rows, err := q.QueryContext(ctx,
		`SELECT g.bucket_start_ms,g.fingerprint,g.endpoint_id,g.status,g.error_code,g.session_hash,g.parent_stats,
		        u.ordinal,u.provider_id,u.model_id,u.unit_stats
		 FROM usage_utc_groups g
		 LEFT JOIN usage_utc_units u ON u.bucket_start_ms=g.bucket_start_ms AND u.fingerprint=g.fingerprint
		 WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY g.bucket_start_ms,g.fingerprint,u.ordinal`, args...)
	if err != nil {
		return nil, usageReadFailure("usage facts unavailable")
	}
	defer rows.Close()
	type key struct {
		bucket int64
		hash   string
	}
	var entries []usageFactEntry
	index := map[key]int{}
	for rows.Next() {
		var bucket int64
		var hash []byte
		var endpoint, status, session, parentRaw string
		var code sql.NullString
		var ordinal sql.NullInt64
		var provider, model, unitRaw sql.NullString
		if err := rows.Scan(&bucket, &hash, &endpoint, &status, &code, &session, &parentRaw, &ordinal, &provider, &model, &unitRaw); err != nil {
			return nil, storeErr(CodeSchemaMalformed, "usage facts unreadable")
		}
		k := key{bucket: bucket, hash: string(hash)}
		i, ok := index[k]
		if !ok {
			parent, err := decodeUsageParentFact(parentRaw)
			if err != nil {
				return nil, err
			}
			entry := usageFactEntry{
				BucketStartMS: bucket, Fingerprint: hex.EncodeToString(hash), EndpointID: endpoint, Status: status, SessionHash: session, Parent: parent,
				Units: []usageFactUnit{},
			}
			if code.Valid {
				entry.ErrorCode = &code.String
			}
			entries = append(entries, entry)
			i = len(entries) - 1
			index[k] = i
		}
		if ordinal.Valid {
			if !unitRaw.Valid {
				return nil, storeErr(CodeSchemaMalformed, "usage unit stats missing")
			}
			fact, err := decodeUsageUnitFact(unitRaw.String)
			if err != nil {
				return nil, err
			}
			unit := usageFactUnit{Fact: fact}
			if provider.Valid {
				unit.Provider = &provider.String
			}
			if model.Valid {
				unit.Model = &model.String
			}
			entries[i].Units = append(entries[i].Units, unit)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, storeErr(CodeSchemaMalformed, "usage facts unreadable")
	}
	return entries, nil
}

// WriteUsageDayCache revalidates every bucket revision in one write transaction
// before publishing the payload. A racing insert, completion, archive or expiry
// makes the build stale; the caller retries only the changed day.
func (s *Store) WriteUsageDayCache(ctx context.Context, cacheKey string, payload usageDayPayload) error {
	defer s.observeOperationSince(OperationUsageDayCacheWrite, time.Now())
	if payload.StatsVersion != usageStatsVersion || payload.Timezone == "" || payload.Date == "" {
		return storeErr(CodeInvalidInput, "usage cache payload invalid")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return storeErr(CodeInvalidInput, "usage cache payload invalid")
	}
	versions, err := json.Marshal(payload.SourceRevisions)
	if err != nil {
		return storeErr(CodeInvalidInput, "usage cache versions invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	current, err := usageSourceRevisionSet(ctx, tx, payload.FromMS, payload.ToMS)
	if err != nil {
		return err
	}
	if !sameRevisionSet(current, payload.SourceRevisions) {
		return ErrUsageCacheStale
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO usage_day_cache(cache_key,date,timezone,stats_version,source_versions,utc_from_ms,utc_to_ms,payload,generated_at_ms,approximated)
		 VALUES(?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(cache_key,date) DO UPDATE SET timezone=excluded.timezone,stats_version=excluded.stats_version,
		 source_versions=excluded.source_versions,utc_from_ms=excluded.utc_from_ms,utc_to_ms=excluded.utc_to_ms,
		 payload=excluded.payload,generated_at_ms=excluded.generated_at_ms,approximated=excluded.approximated`,
		cacheKey, payload.Date, payload.Timezone, payload.StatsVersion, string(versions), payload.FromMS, payload.ToMS, string(raw), s.nowMS(),
		boolInt(payload.Approximated))
	if err != nil {
		return hotWriteError(err)
	}
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	return nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func sameRevisionSet(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if got, ok := b[key]; !ok || got != value {
			return false
		}
	}
	return true
}

// ReadUsageDayCache returns a payload only when its key, timezone, version,
// bounds and complete source revision vector still match the current read
// snapshot. ok=false is a miss, not an error.
type usageCacheQueryer interface {
	schemaQueryer
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readUsageDayCache(ctx context.Context, q usageCacheQueryer, cacheKey, timezone, day string, from, to int64) (usageDayPayload, bool, error) {
	var raw, versionsRaw string
	var storedTZ, storedDate string
	var statsVersion int
	var storedFrom, storedTo int64
	err := q.QueryRowContext(ctx,
		`SELECT timezone,date,stats_version,source_versions,utc_from_ms,utc_to_ms,payload
		 FROM usage_day_cache WHERE cache_key=? AND date=?`, cacheKey, day,
	).Scan(&storedTZ, &storedDate, &statsVersion, &versionsRaw, &storedFrom, &storedTo, &raw)
	if err == sql.ErrNoRows {
		return usageDayPayload{}, false, nil
	}
	if err != nil {
		return usageDayPayload{}, false, usageReadFailure("usage cache unavailable")
	}
	var payload usageDayPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return usageDayPayload{}, false, nil
	}
	versions := map[string]int64{}
	if err := json.Unmarshal([]byte(versionsRaw), &versions); err != nil {
		return usageDayPayload{}, false, nil
	}
	if storedTZ != timezone || storedDate != day || statsVersion != usageStatsVersion || storedFrom != from || storedTo != to ||
		payload.StatsVersion != usageStatsVersion || payload.Timezone != timezone || payload.Date != day || payload.FromMS != from || payload.ToMS != to ||
		payload.Entries == nil || !sameRevisionSet(versions, payload.SourceRevisions) {
		return usageDayPayload{}, false, nil
	}
	current, err := usageSourceRevisionSet(ctx, q, from, to)
	if err != nil {
		return usageDayPayload{}, false, err
	}
	if !sameRevisionSet(current, versions) {
		return usageDayPayload{}, false, nil
	}
	for _, entry := range payload.Entries {
		if entry.BucketStartMS == 0 && entry.StartedAtMS == 0 {
			return usageDayPayload{}, false, nil
		}
	}
	return payload, true, nil
}

// ReadUsageDayCacheForQuery gives tests and the readiness projection a direct
// view of one valid day without exposing the payload over the wire.
func (s *Store) ReadUsageDayCacheForQuery(ctx context.Context, q UsageCalendarQuery, day string, nowMS int64) (usageDayPayload, bool, error) {
	key, err := usageDayCacheKey(q)
	if err != nil {
		return usageDayPayload{}, false, err
	}
	from, to, err := usageDayBounds(day, q.Timezone)
	if err != nil {
		return usageDayPayload{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return usageDayPayload{}, false, usageReadFailure("usage cache unavailable")
	}
	defer tx.Rollback()
	payload, ok, err := readUsageDayCache(ctx, tx, key, q.Timezone, day, from, to)
	if err != nil {
		return usageDayPayload{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return usageDayPayload{}, false, usageReadFailure("usage cache unavailable")
	}
	return payload, ok, nil
}

// UsageDayState reports whether one local day is ready and its source-version
// digest. It never returns the large payload.
func (s *Store) UsageDayState(ctx context.Context, q UsageCalendarQuery, day string) (ready bool, dataVersion string, err error) {
	payload, ok, err := s.ReadUsageDayCacheForQuery(ctx, q, day, s.nowMS())
	if err != nil || !ok {
		return false, "", err
	}
	return usageDayVersion(payload.SourceRevisions)
}

func usageDayVersion(versions map[string]int64) (bool, string, error) {
	raw, err := json.Marshal(versions)
	if err != nil {
		return false, "", storeErr(CodeSchemaMalformed, "usage cache versions invalid")
	}
	sum := sha256.Sum256(raw)
	return true, hex.EncodeToString(sum[:]), nil
}

// UsageDayVersions validates only the requested derived days in one bounded
// read snapshot. It reads row metadata and the current source revisions, never
// the payload, so a corrupt or oversized payload cannot hide a valid version
// from the scheduler. Missing, mismatched and stale days are omitted.
func (s *Store) UsageDayVersions(ctx context.Context, q UsageCalendarQuery, days []string) (map[string]string, error) {
	key, err := usageDayCacheKey(q)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, usageReadFailure("usage cache unavailable")
	}
	defer tx.Rollback()
	versions := make(map[string]string, len(days))
	for _, day := range days {
		from, to, err := usageDayBounds(day, q.Timezone)
		if err != nil || from < 0 {
			continue
		}
		var timezone, date string
		var statsVersion int
		var versionsRaw string
		var storedFrom, storedTo int64
		err = tx.QueryRowContext(ctx,
			`SELECT timezone,date,stats_version,source_versions,utc_from_ms,utc_to_ms
			 FROM usage_day_cache WHERE cache_key=? AND date=?`, key, day,
		).Scan(&timezone, &date, &statsVersion, &versionsRaw, &storedFrom, &storedTo)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, usageReadFailure("usage cache unavailable")
		}
		if timezone != q.Timezone || date != day || statsVersion != usageStatsVersion || storedFrom != from || storedTo != to {
			continue
		}
		stored := map[string]int64{}
		if err := json.Unmarshal([]byte(versionsRaw), &stored); err != nil {
			continue
		}
		current, err := usageSourceRevisionSet(ctx, tx, from, to)
		if err != nil {
			return nil, err
		}
		if !sameRevisionSet(current, stored) {
			continue
		}
		_, version, err := usageDayVersion(stored)
		if err != nil {
			return nil, err
		}
		versions[day] = version
	}
	if err := tx.Commit(); err != nil {
		return nil, usageReadFailure("usage cache unavailable")
	}
	return versions, nil
}

// EvictUsageDayCache removes inactive derived days only. Facts and retained
// detail are never touched; a removed day is rebuildable from them.
func (s *Store) EvictUsageDayCache(ctx context.Context, keepKeys []string, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, storeErr(CodeInvalidInput, "usage cache eviction limit invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()
	query := `SELECT cache_key,date FROM usage_day_cache`
	var args []any
	if len(keepKeys) > 0 {
		placeholders := make([]string, len(keepKeys))
		for i, key := range keepKeys {
			placeholders[i] = "?"
			args = append(args, key)
		}
		query += ` WHERE cache_key NOT IN (` + strings.Join(placeholders, ",") + `)`
	}
	query += ` ORDER BY generated_at_ms,cache_key,date LIMIT ?`
	args = append(args, limit)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, hotWriteError(err)
	}
	type cacheKey struct{ key, date string }
	var keys []cacheKey
	for rows.Next() {
		var k cacheKey
		if err := rows.Scan(&k.key, &k.date); err != nil {
			rows.Close()
			return 0, hotWriteError(err)
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, hotWriteError(err)
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, "DELETE FROM usage_day_cache WHERE cache_key=? AND date=?", k.key, k.date); err != nil {
			return 0, hotWriteError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	return len(keys), nil
}

func sortedDays(days []string) []string {
	sort.Strings(days)
	return days
}
