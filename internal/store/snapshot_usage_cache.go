package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"time"
)

// The routing snapshot's UTC-day provider aggregate is split into an immutable
// prefix and an indexed tail so the 1 Hz read does not rescan the whole day.
// Only a Core-owned writer Store enables this; independent reads keep the
// existing whole-day aggregate, and nothing is persisted.
const (
	// snapshotUsageLookbackMS is the frozen horizon: rows that started later
	// than now-lookback are always re-read by the tick, so a late/backdated
	// write can never hide inside the prefix.
	snapshotUsageLookbackMS = int64(5 * time.Minute / time.Millisecond)
	// snapshotUsageWarmInterval bounds how often an otherwise idle background
	// warm re-reads the cut and folds the newly frozen range.
	snapshotUsageWarmInterval = int64(30 * time.Second / time.Millisecond)
	// snapshotUsageWarmTimeout bounds one background prefix read. It is larger
	// than the tick bound because the cold rebuild scans the whole day once.
	snapshotUsageWarmTimeout = 5 * time.Second
	// snapshotUsageWarmTick is how often the single worker checks whether the
	// prefix is due for a cold rebuild or a small fold.
	snapshotUsageWarmTick = time.Second
)

// snapshotUsagePrefix is one published immutable [start, cut) aggregate.
type snapshotUsagePrefix struct {
	day             string
	start, cut, end int64
	providers       []ProviderDayStats
	gen             uint64
}

// snapshotUsageDayError is a same-day semantic failure that must keep today's
// aggregate omitted until a later warm proves the day readable again.
type snapshotUsageDayError struct {
	day string
	err error
}

// snapshotUsageTickHookKey, snapshotUsageWarmHookKey, snapshotUsagePinHookKey
// and snapshotUsageWriteHookKey carry deterministic boundary hooks used by
// tests. Production callers never set them.
type snapshotUsageTickHookKey struct{}
type snapshotUsageWarmHookKey struct{}
type snapshotUsagePinHookKey struct{}
type snapshotUsageWriteHookKey struct{}

func snapshotUsageWarmHook(ctx context.Context, stage string) {
	if hook, ok := ctx.Value(snapshotUsageWarmHookKey{}).(func(string)); ok {
		hook(stage)
	}
}

// snapshotUsagePinHook runs after the tick has pinned the prefix it will merge
// and before its first SQLite read. A test uses it to publish a prefix in that
// window and prove the tick ignores it.
func snapshotUsagePinHook(ctx context.Context) {
	if hook, ok := ctx.Value(snapshotUsagePinHookKey{}).(func()); ok {
		hook()
	}
}

// snapshotUsageWriteHook runs after a write has registered its fence and
// before the transaction commits. A test uses it to hold a range-overlapping
// write open while a warm reads.
func snapshotUsageWriteHook(ctx context.Context, stage string) {
	if hook, ok := ctx.Value(snapshotUsageWriteHookKey{}).(func(string)); ok {
		hook(stage)
	}
}

// EnableSnapshotUsageCache turns on the in-memory prefix for a Core-owned
// writer store. It must be called once after recovery, before the snapshot
// producer starts reading; a store that never enables it keeps the previous
// whole-day aggregate.
func (s *Store) EnableSnapshotUsageCache() {
	if s == nil {
		return
	}
	s.usageEnabled.Store(true)
	s.resetSnapshotUsageWarm()
}

// StartSnapshotUsageCache enables the prefix and runs the single background
// warm/advance worker until ctx is canceled or the Store is closed. Core calls
// this once after Open and recovery, before the snapshot producer starts.
func (s *Store) StartSnapshotUsageCache(ctx context.Context) {
	if s == nil {
		return
	}
	s.EnableSnapshotUsageCache()
	s.usageMu.Lock()
	if s.usageStarted {
		s.usageMu.Unlock()
		return
	}
	s.usageStarted = true
	runCtx, cancel := context.WithCancel(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	s.usageCancel, s.usageStop, s.usageDone = cancel, stop, done
	s.usageMu.Unlock()
	go func() {
		defer close(done)
		_ = s.WarmSnapshotUsage(runCtx)
		ticker := time.NewTicker(snapshotUsageWarmTick)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				_ = s.WarmSnapshotUsage(runCtx)
			}
		}
	}()
}

// stopSnapshotUsageWarm stops and joins the background worker before the pools
// close. A Store that never started it is unaffected.
func (s *Store) stopSnapshotUsageWarm() {
	if s == nil {
		return
	}
	s.usageMu.Lock()
	cancel, stop, done := s.usageCancel, s.usageStop, s.usageDone
	s.usageCancel, s.usageStop, s.usageDone = nil, nil, nil
	s.usageStarted = false
	s.usageMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
}

// WarmSnapshotUsage advances the in-memory day prefix from the general read
// pool. Core calls it in the background once at startup and thereafter at most
// once per tick; it never runs on the snapshot connection and never blocks the
// snapshot read.
func (s *Store) WarmSnapshotUsage(ctx context.Context) error {
	if s == nil || !s.usageEnabled.Load() {
		return nil
	}
	return s.warmSnapshotUsage(ctx)
}

// snapshotUsageWarmFence covers writes that finish after a warm claims its
// range. The bound narrows once the WAL snapshot yields the actual cutoff.
type snapshotUsageWarmFence struct {
	cut, earliestCommit int64
}

// SnapshotUsageCacheError reports the last background warm failure, if any. A
// cold prefix is otherwise silent by design; Core may log this for diagnosis.
func (s *Store) SnapshotUsageCacheError() error {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.usageLastErr
}

func (s *Store) recordSnapshotUsageWarm(err error) {
	s.usageMu.Lock()
	s.usageLastErr = err
	s.usageMu.Unlock()
}

func (s *Store) resetSnapshotUsageWarm() {
	s.usageMu.Lock()
	s.usageLastWarmMS = 0
	s.usageMu.Unlock()
}

// snapshotUsageWriteFence keeps one write's affected range visible to a
// concurrent warm or snapshot builder until the transaction is durably
// finished. A nil fence is a no-op, so every write path can defer rollback.
type snapshotUsageWriteFence struct {
	store  *Store
	id     uint64
	active bool
}

func (f *snapshotUsageWriteFence) commit()   { f.finish(true) }
func (f *snapshotUsageWriteFence) rollback() { f.finish(false) }

// Keep a committed write visible to the active warm after removing it from
// the pending registry. Only writes overlapping the published cut discard the
// existing prefix: a write in the proposed band may still belong to its tail.
func (f *snapshotUsageWriteFence) finish(committed bool) {
	if f == nil || !f.active {
		return
	}
	f.active = false
	s := f.store
	s.usageMu.Lock()
	if committed {
		started := s.usageFences[f.id]
		if prefix := s.usagePrefix.Load(); started < 0 || (prefix != nil && started < prefix.cut) {
			s.usageGen.Add(1)
			s.usagePrefix.Store(nil)
			s.usageLastWarmMS = 0
		}
		if warm := s.usageWarmFence; warm != nil && started < warm.cut {
			warm.earliestCommit = min(warm.earliestCommit, started)
		}
	}
	delete(s.usageFences, f.id)
	s.usageMu.Unlock()
}

// Register even writes in the current tail: a warm can claim that range while
// the transaction is still pending.
func (s *Store) beginSnapshotUsageWrite(ctx context.Context, starts ...int64) *snapshotUsageWriteFence {
	if s == nil || !s.usageEnabled.Load() {
		return nil
	}
	earliest := int64(math.MaxInt64)
	for _, startedMS := range starts {
		if startedMS >= 0 && startedMS < earliest {
			earliest = startedMS
		}
	}
	if earliest == math.MaxInt64 {
		return nil
	}
	return s.registerSnapshotUsageFence(ctx, earliest, "overlap")
}

// beginSnapshotUsageBulk registers a write whose rows are not bounded by start
// time (retention deletes, interrupted recovery). While it is pending no warm
// may publish and no tick may use a prefix, because either could mix a
// pre-commit read with post-commit data.
func (s *Store) beginSnapshotUsageBulk(ctx context.Context) *snapshotUsageWriteFence {
	if s == nil || !s.usageEnabled.Load() {
		return nil
	}
	return s.registerSnapshotUsageFence(ctx, -1, "bulk")
}

func (s *Store) registerSnapshotUsageFence(ctx context.Context, started int64, stage string) *snapshotUsageWriteFence {
	s.usageMu.Lock()
	if s.usageFences == nil {
		s.usageFences = make(map[uint64]int64)
	}
	s.usageFenceNext++
	id := s.usageFenceNext
	s.usageFences[id] = started
	s.usageMu.Unlock()
	snapshotUsageWriteHook(ctx, stage)
	return &snapshotUsageWriteFence{store: s, id: id, active: true}
}

// snapshotUsageFencedBeforeLocked checks pending writes under usageMu.
func (s *Store) snapshotUsageFencedBeforeLocked(cut int64) bool {
	for _, started := range s.usageFences {
		if started < 0 || started < cut {
			return true
		}
	}
	return false
}

func (s *Store) snapshotUsagePrefixUsable(prefix *snapshotUsagePrefix) bool {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.usagePrefix.Load() == prefix && s.usageGen.Load() == prefix.gen && !s.snapshotUsageFencedBeforeLocked(prefix.cut)
}

func (s *Store) clearSnapshotUsageWarmFence() {
	s.usageMu.Lock()
	s.usageWarmFence = nil
	s.usageMu.Unlock()
}

func utcDayBounds(nowMS int64) (string, int64, int64) {
	now := time.UnixMilli(nowMS).UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return start.Format(time.DateOnly), start.UnixMilli(), start.AddDate(0, 0, 1).UnixMilli()
}

// pinSnapshotUsage captures the published prefix before the snapshot
// transaction performs its first SQLite read. A prefix published later was
// built from a different read snapshot: it may omit a row this transaction can
// see while its cut has already passed that row, so merging it would silently
// undercount. The caller must recheck the pointer and generation after the read.
func (s *Store) pinSnapshotUsage(ctx context.Context) *snapshotUsagePrefix {
	if !s.usageEnabled.Load() {
		return nil
	}
	prefix := s.usagePrefix.Load()
	snapshotUsagePinHook(ctx)
	return prefix
}

// readSnapshotProviders fills the table's UTC-day provider aggregate. With the
// cache disabled it is the original whole-day query; with it enabled a tick
// reads only [cut, midnight) and merges the pinned prefix, or omits today's
// field entirely while cold/invalid instead of doing prefix I/O here.
func (s *Store) readSnapshotProviders(ctx context.Context, tx *sql.Tx, nowMS int64, prefix *snapshotUsagePrefix, d *RoutingSnapshotData) error {
	day, start, end := utcDayBounds(nowMS)
	if !s.usageEnabled.Load() {
		providers, err := readProviderDayStats(ctx, tx, start, end)
		if err != nil {
			return err
		}
		d.UsageDay = day
		d.Providers = providers
		return nil
	}
	// A same-day semantic failure means the day's own data is invalid, not just
	// unavailable: fail closed with the validation error so the caller can
	// report unavailable rather than a partial or stale day. It applies even
	// when no prefix was published, because a failed warm may be why the cache
	// is cold.
	if err := s.snapshotUsageDayErrorFor(day); err != nil {
		return err
	}
	if prefix == nil || prefix.day != day {
		d.UsageDay = ""
		d.UsageTodayOmitted = true
		return nil
	}
	// A pending overlapping or bulk write may not be visible in this snapshot
	// even though the prefix has already frozen the range it changes. Omitting
	// today is fail-closed; publishing would undercount or double count.
	s.usageMu.Lock()
	fenced := s.snapshotUsageFencedBeforeLocked(prefix.cut)
	s.usageMu.Unlock()
	if fenced {
		d.UsageDay = ""
		d.UsageTodayOmitted = true
		return nil
	}
	if hook, ok := ctx.Value(snapshotUsageTickHookKey{}).(func(int64, int64)); ok {
		hook(prefix.cut, prefix.end)
	}
	tail, err := readProviderDayStats(ctx, tx, prefix.cut, prefix.end)
	if err != nil {
		s.recordSnapshotUsageDayError(day, err)
		return err
	}
	// Recheck after the read: a prefix built after the pin was not necessarily
	// built from data this snapshot sees, and a write that committed during the
	// read must not leave a prefix/tail pair that predates it.
	if !s.snapshotUsagePrefixUsable(prefix) {
		d.UsageDay = ""
		d.UsageTodayOmitted = true
		return nil
	}
	merged, err := mergeProviderDayStats(prefix.providers, tail)
	if err != nil {
		return err
	}
	d.UsageDay = day
	d.Providers = merged
	return nil
}

func (s *Store) warmSnapshotUsage(ctx context.Context) error {
	if s.readDB == nil {
		return nil
	}
	nowMS := s.nowMS()
	if !s.snapshotUsageWarmDue(nowMS) {
		return nil
	}
	if !s.usageWarmMu.TryLock() {
		return nil
	}
	defer s.usageWarmMu.Unlock()
	// Re-check under the single-flight lock; another warm may have advanced.
	nowMS = s.nowMS()
	if !s.snapshotUsageWarmDue(nowMS) {
		return nil
	}
	day, start, end := utcDayBounds(nowMS)
	// Claim before the first SQL read pins the WAL. Midnight bounds any
	// in-flight candidate, independent of the lookback or a wall-clock rollback.
	warm := &snapshotUsageWarmFence{cut: end, earliestCommit: math.MaxInt64}
	s.usageMu.Lock()
	old := s.usagePrefix.Load()
	gen := s.usageGen.Load()
	s.usageWarmFence = warm
	s.usageMu.Unlock()
	defer s.clearSnapshotUsageWarmFence()

	readCtx, cancel := context.WithTimeout(ctx, snapshotUsageWarmTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(readCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snapshotUsageWarmError(ctx, readCtx, err)
	}
	defer tx.Rollback()
	cut, err := snapshotUsageCut(readCtx, tx, start, end, nowMS)
	if err != nil {
		return snapshotUsageWarmError(ctx, readCtx, err)
	}
	// A pending or committed write in the resolved band might be missing from
	// this WAL view. Tail-only writes do not need to delay publication.
	s.usageMu.Lock()
	warm.cut = cut
	conflict := warm.earliestCommit < cut || s.snapshotUsageFencedBeforeLocked(cut)
	s.usageMu.Unlock()
	if conflict {
		return nil
	}
	var providers []ProviderDayStats
	if old != nil && old.day == day && old.cut <= cut {
		snapshotUsageWarmHook(ctx, "prefix")
		delta, err := readProviderDayStats(readCtx, tx, old.cut, cut)
		if err != nil {
			s.recordSnapshotUsageDayError(day, err)
			return err
		}
		providers, err = mergeProviderDayStats(old.providers, delta)
		if err != nil {
			s.recordSnapshotUsageDayError(day, err)
			return err
		}
	} else {
		snapshotUsageWarmHook(ctx, "prefix")
		providers, err = readProviderDayStats(readCtx, tx, start, cut)
		if err != nil {
			s.recordSnapshotUsageDayError(day, err)
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return snapshotUsageWarmError(ctx, readCtx, err)
	}
	s.publishSnapshotUsage(warm, old, &snapshotUsagePrefix{day: day, start: start, cut: cut, end: end, providers: providers, gen: gen})
	return nil
}

// publishSnapshotUsage stores next only while the generation and the prefix it
// was advanced from are both unchanged; otherwise the next tick stays omitted
// and a later warm retries from the then-current state.
func (s *Store) publishSnapshotUsage(warm *snapshotUsageWarmFence, old, next *snapshotUsagePrefix) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if !s.usageEnabled.Load() || s.usageGen.Load() != next.gen || s.usagePrefix.Load() != old ||
		warm.earliestCommit < next.cut || s.snapshotUsageFencedBeforeLocked(next.cut) {
		return
	}
	s.usagePrefix.Store(next)
	s.usageLastWarmMS = s.nowMS()
	if s.usageDayErr != nil && s.usageDayErr.day == next.day {
		s.usageDayErr = nil
	}
}

// recordSnapshotUsageDayError keeps a same-day semantic failure (malformed day
// metadata or an overflowing aggregate) so a tick fails closed instead of
// publishing an incomplete day as if it were complete. Transient read failures
// are not recorded: the last valid prefix plus a fresh tail stays correct.
func (s *Store) recordSnapshotUsageDayError(day string, err error) {
	if err == nil || !snapshotUsageSemanticError(err) {
		return
	}
	s.usageMu.Lock()
	s.usageDayErr = &snapshotUsageDayError{day: day, err: err}
	s.usageMu.Unlock()
}

// snapshotUsageDayErrorFor returns the recorded semantic failure for day only;
// a previous day's failure must never suppress today's aggregate.
func (s *Store) snapshotUsageDayErrorFor(day string) error {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if s.usageDayErr != nil && s.usageDayErr.day == day {
		return s.usageDayErr.err
	}
	return nil
}

// snapshotUsageSemanticError reports whether err means the day's own data is
// invalid rather than merely unavailable right now.
func snapshotUsageSemanticError(err error) bool {
	return storeCode(err, CodeSchemaMalformed) || storeCode(err, CodeSnapshotOverflow)
}

func (s *Store) snapshotUsageWarmDue(nowMS int64) bool {
	old := s.usagePrefix.Load()
	day, _, _ := utcDayBounds(nowMS)
	if old == nil || old.day != day {
		return true
	}
	if s.usageGen.Load() != old.gen {
		return true
	}
	s.usageMu.Lock()
	last := s.usageLastWarmMS
	s.usageMu.Unlock()
	return last == 0 || nowMS < last || nowMS-last >= snapshotUsageWarmInterval
}

// snapshotUsageCut is the earliest start time that is still mutable today; the
// five-minute lookback keeps rows just written re-readable even when nothing is
// in flight.
func snapshotUsageCut(ctx context.Context, tx *sql.Tx, start, end, nowMS int64) (int64, error) {
	cut := nowMS - snapshotUsageLookbackMS
	if cut < start {
		cut = start
	}
	for i, query := range []string{
		`SELECT MIN(started_at_ms) FROM request_records WHERE status='inflight' AND started_at_ms>=? AND started_at_ms<?`,
		`SELECT MIN(started_at_ms) FROM request_attempts WHERE status='inflight' AND started_at_ms>=? AND started_at_ms<?`,
	} {
		var min sql.NullInt64
		if err := tx.QueryRowContext(ctx, query, start, end).Scan(&min); err != nil {
			return 0, err
		}
		if i == 0 {
			snapshotUsageWarmHook(ctx, "cut-read") // the first SELECT has pinned the WAL
		}
		if min.Valid && min.Int64 < cut {
			cut = min.Int64
		}
	}
	if cut > end {
		cut = end
	}
	if cut < start {
		cut = start
	}
	return cut, nil
}

func snapshotUsageWarmError(parent, readCtx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case parent.Err() != nil:
		return fmt.Errorf("store snapshot usage warm: %w", parent.Err())
	case readCtx.Err() != nil:
		return fmt.Errorf("store snapshot usage warm: %w", readCtx.Err())
	default:
		return classify(err)
	}
}

// providerDayStatsSQL is the single validated provider aggregate for one
// [?, ?) dispatch-start range. Attempts are attributed by their own
// started_at_ms and attempt-free parents by the request's start, so a
// cross-midnight attempt belongs to the day it actually dispatched.
func providerDayStatsSQL(source string) string {
	const complete = `usage_state='complete' AND typeof(prompt_tokens)='integer' AND prompt_tokens>=0 AND typeof(cached_tokens)='integer' AND cached_tokens>=0 AND typeof(output_tokens)='integer' AND output_tokens>=0`
	return `WITH dispatch_rows AS (` + source + `) SELECT
		CASE WHEN typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB))<=64 THEN provider_id ELSE NULL END AS provider,
		COUNT(*), SUM(CASE WHEN status IN ('failed','cancelled','interrupted') THEN 1 ELSE 0 END),
		SUM(CASE WHEN ` + complete + ` THEN 1 ELSE 0 END),
		SUM(CASE WHEN ` + complete + ` THEN 0 ELSE 1 END),
		SUM(CASE WHEN ` + complete + ` THEN prompt_tokens ELSE 0 END),
		SUM(CASE WHEN ` + complete + ` THEN cached_tokens ELSE 0 END),
		SUM(CASE WHEN ` + complete + ` THEN output_tokens ELSE 0 END),
		MAX(CASE WHEN typeof(started_at_ms)='integer' AND started_at_ms>=0
			AND typeof(status)='text' AND status IN ('inflight','completed','failed','cancelled','interrupted')
			AND (usage_state IS NULL OR (typeof(usage_state)='text' AND usage_state IN ('complete','partial','missing','invalid')))
			AND (prompt_tokens IS NULL OR (typeof(prompt_tokens)='integer' AND prompt_tokens>=0))
			AND (cached_tokens IS NULL OR (typeof(cached_tokens)='integer' AND cached_tokens>=0))
			AND (output_tokens IS NULL OR (typeof(output_tokens)='integer' AND output_tokens>=0))
			AND (cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
			THEN 0 ELSE 1 END)
		FROM dispatch_rows WHERE started_at_ms >= ? AND started_at_ms < ? GROUP BY provider`
}

func readProviderDayStats(ctx context.Context, tx *sql.Tx, from, to int64) ([]ProviderDayStats, error) {
	providers := []ProviderDayStats{}
	if from >= to {
		return providers, nil
	}
	source, err := dispatchRowsSource(ctx, tx)
	if err != nil {
		return nil, routingAggregateError(err)
	}
	rows, err := tx.QueryContext(ctx, providerDayStatsSQL(source), from, to)
	if err != nil {
		return nil, routingAggregateError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p ProviderDayStats
		var provider any
		var invalid int64
		if err := rows.Scan(&provider, &p.Requests, &p.Errors, &p.CompleteUsageRequests, &p.UnknownUsageRequests, &p.PromptTokens, &p.CachedTokens, &p.OutputTokens, &invalid); err != nil {
			return nil, err
		}
		if invalid != 0 || !validHotField("provider_id", provider) {
			return nil, storeErr(CodeSchemaMalformed, "day aggregate metadata invalid")
		}
		p.ProviderID = provider.(string)
		providers = append(providers, p)
	}
	if err := rows.Err(); err != nil {
		return nil, routingAggregateError(err)
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i].ProviderID < providers[j].ProviderID })
	return providers, nil
}

// mergeProviderDayStats adds two validated provider aggregates with the same
// checked integer semantic as the SQL SUM: overflow fails the whole read.
func mergeProviderDayStats(prefix, tail []ProviderDayStats) ([]ProviderDayStats, error) {
	merged := make(map[string]*ProviderDayStats, len(prefix)+len(tail))
	for _, group := range [][]ProviderDayStats{prefix, tail} {
		for _, p := range group {
			cur, ok := merged[p.ProviderID]
			if !ok {
				copied := p
				merged[p.ProviderID] = &copied
				continue
			}
			if err := addProviderDayStats(cur, p); err != nil {
				return nil, err
			}
		}
	}
	out := make([]ProviderDayStats, 0, len(merged))
	for _, p := range merged {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProviderID < out[j].ProviderID })
	return out, nil
}

func addProviderDayStats(dst *ProviderDayStats, src ProviderDayStats) error {
	if dst.ProviderID != src.ProviderID {
		return storeErr(CodeSchemaMalformed, "day aggregate identity changed")
	}
	for _, field := range []struct {
		dst *int64
		src int64
	}{
		{&dst.Requests, src.Requests}, {&dst.Errors, src.Errors},
		{&dst.CompleteUsageRequests, src.CompleteUsageRequests}, {&dst.UnknownUsageRequests, src.UnknownUsageRequests},
		{&dst.PromptTokens, src.PromptTokens}, {&dst.CachedTokens, src.CachedTokens}, {&dst.OutputTokens, src.OutputTokens},
	} {
		if field.src > 0 && *field.dst > math.MaxInt64-field.src {
			return storeErr(CodeSnapshotOverflow, "token aggregate exceeds int64")
		}
		*field.dst += field.src
	}
	return nil
}
