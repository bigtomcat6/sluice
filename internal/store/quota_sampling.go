package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"sluice/internal/quota"
)

const (
	quotaSamplingKeyBytes = 32
	quotaBucketMS         = int64(30 * 60 * 1000)
	quotaIncompleteGapMS  = int64(72 * 60 * 60 * 1000)
	quotaMaxWindows       = 64
	quotaMaxWindowIDBytes = 128
	quotaMaxUnitBytes     = 64
	quotaMaxCurrencyBytes = 8
	quotaMaxRevisionBytes = 128
	quotaMaxVendorBytes   = 64
	// Each expired read cascades into four fact tables under one writer lock.
	quotaRetentionBatch = 256
)

// QuotaSamplingKey returns this database's persisted random HMAC key. The key
// is generated with crypto/rand on first use and never leaves the database:
// callers HMAC provider/binding identity locally and store only the digest.
// Concurrent first calls converge on the one inserted row.
func (s *Store) QuotaSamplingKey(ctx context.Context) ([32]byte, error) {
	var out [32]byte
	var key []byte
	err := s.db.QueryRowContext(ctx, `SELECT hmac_key FROM quota_sampling_meta WHERE singleton=1`).Scan(&key)
	if err == nil {
		return quotaSamplingKey(out, key)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, hotWriteError(err)
	}

	var generated [32]byte
	if _, err := rand.Read(generated[:]); err != nil {
		return out, storeErr(CodeQuotaSamplingKey, "random sampling key unavailable")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO quota_sampling_meta(singleton,hmac_key) VALUES(1,?) ON CONFLICT(singleton) DO NOTHING`,
		generated[:],
	); err != nil {
		return out, hotWriteError(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT hmac_key FROM quota_sampling_meta WHERE singleton=1`).Scan(&key); err != nil {
		return out, hotWriteError(err)
	}
	return quotaSamplingKey(out, key)
}

func quotaSamplingKey(out [32]byte, key []byte) ([32]byte, error) {
	if len(key) != quotaSamplingKeyBytes {
		return out, storeErr(CodeSchemaMalformed, "quota sampling key invalid")
	}
	copy(out[:], key)
	return out, nil
}

// ObserveQuotaScope returns the durable sequence for this provider and scope
// fingerprint. A matching current fingerprint keeps the same sequence; a
// changed fingerprint, a broken scope or a missing current sequence opens the
// next incarnation. Scope identity remains the caller's responsibility; the
// store only guarantees that one explicit sequence is never silently reused.
func (s *Store) ObserveQuotaScope(ctx context.Context, provider string, fingerprint [32]byte) (int64, error) {
	if !configuredIDRE.MatchString(provider) {
		return 0, storeErr(CodeInvalidInput, "quota provider invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()

	var sequenceID, incarnation int64
	var stored []byte
	err = tx.QueryRowContext(ctx,
		`SELECT sequence_id,fingerprint,incarnation FROM quota_sequences WHERE provider_id=? AND current=1`,
		provider,
	).Scan(&sequenceID, &stored, &incarnation)
	next := int64(1)
	switch {
	case err == nil && bytes.Equal(stored, fingerprint[:]):
		// A read-only observation still ends the immediate transaction; rolling
		// back a transaction that wrote nothing is the smallest correct action.
		return sequenceID, nil
	case err == nil:
		if _, err := tx.ExecContext(ctx, `UPDATE quota_sequences SET current=0 WHERE sequence_id=?`, sequenceID); err != nil {
			return 0, hotWriteError(err)
		}
		if incarnation == math.MaxInt64 {
			return 0, storeErr(CodeInvalidInput, "quota incarnations exhausted")
		}
		next = incarnation + 1
	case errors.Is(err, sql.ErrNoRows):
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(incarnation),0) FROM quota_sequences WHERE provider_id=?`, provider,
		).Scan(&incarnation); err != nil {
			return 0, hotWriteError(err)
		}
		if incarnation == math.MaxInt64 {
			return 0, storeErr(CodeInvalidInput, "quota incarnations exhausted")
		}
		next = incarnation + 1
	default:
		return 0, hotWriteError(err)
	}

	openedAt := s.nowMS()
	if openedAt < 0 {
		return 0, storeErr(CodeInvalidInput, "quota observation time invalid")
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO quota_sequences(provider_id,fingerprint,incarnation,current,opened_at_ms) VALUES(?,?,?,1,?)`,
		provider, fingerprint[:], next, openedAt,
	)
	if err != nil {
		return 0, hotWriteError(err)
	}
	sequenceID, err = res.LastInsertId()
	if err != nil {
		return 0, hotWriteError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	return sequenceID, nil
}

// BreakQuotaScope closes the provider's current sequence without opening a
// successor. The next ObserveQuotaScope always opens the next incarnation, even
// for a fingerprint that previously matched.
func (s *Store) BreakQuotaScope(ctx context.Context, provider string) error {
	return s.BreakQuotaScopes(ctx, provider)
}

// BreakQuotaScopes retires accounts atomically while the caller excludes new
// observations. A publication can replace many providers but needs one writer.
func (s *Store) BreakQuotaScopes(ctx context.Context, providers ...string) error {
	for _, provider := range providers {
		if !configuredIDRE.MatchString(provider) {
			return storeErr(CodeInvalidInput, "quota provider invalid")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	for _, provider := range providers {
		if _, err := tx.ExecContext(ctx, `UPDATE quota_sequences SET current=0 WHERE provider_id=? AND current=1`, provider); err != nil {
			return hotWriteError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	return nil
}

// quotaWindowValue is the exact deduped window surface. Nil stays unknown;
// empty currency is the vendor's omitted state and is stored as NULL.
type quotaWindowValue struct {
	unit        string
	used        *float64
	limit       *float64
	remaining   *float64
	usedPercent *float64
	limited     *bool
	resetsAtMS  *int64
	currency    *string
}

func reportQuotaWindowValue(w quota.Window) quotaWindowValue {
	out := quotaWindowValue{unit: w.Unit, used: w.Used, limit: w.Limit, remaining: w.Remaining, usedPercent: w.UsedPercent, limited: w.Limited}
	if w.ResetsAt != nil {
		ms := w.ResetsAt.UTC().UnixMilli()
		out.resetsAtMS = &ms
	}
	if w.Currency != "" {
		currency := w.Currency
		out.currency = &currency
	}
	return out
}

func (v quotaWindowValue) equal(other quotaWindowValue) bool {
	return v.unit == other.unit &&
		equalFloat(v.used, other.used) &&
		equalFloat(v.limit, other.limit) &&
		equalFloat(v.remaining, other.remaining) &&
		equalFloat(v.usedPercent, other.usedPercent) &&
		equalBool(v.limited, other.limited) &&
		equalInt64(v.resetsAtMS, other.resetsAtMS) &&
		equalString(v.currency, other.currency)
}

func equalFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalBool(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func quotaWindowArgs(v quotaWindowValue) []any {
	return []any{
		v.unit,
		nullableFloat(v.used),
		nullableFloat(v.limit),
		nullableFloat(v.remaining),
		nullableFloat(v.usedPercent),
		nullableBool(v.limited),
		nullableInt64(v.resetsAtMS),
		nullableString(v.currency),
	}
}

func nullableFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableBool(v *bool) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableString(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

// RecordQuotaRead stores one successful ready/partial read atomically with its
// deduped window changes and the usage facts of terminal attempts that finished
// in this read's interval. Unsupported/auth-failed reports are intentionally
// ignored. The caller's sequence must still be current.
func (s *Store) RecordQuotaRead(ctx context.Context, sequenceID int64, report quota.Report) error {
	if report.Status != "ready" && report.Status != "partial" {
		// Unsupported, auth-required and no-subscription observations are not
		// quota samples and must not create pressure or history.
		return nil
	}
	if sequenceID <= 0 || !configuredIDRE.MatchString(report.Provider) {
		return storeErr(CodeInvalidInput, "quota read invalid")
	}
	checkedAt := report.CheckedAt.UTC().UnixMilli()
	if checkedAt < 0 {
		return storeErr(CodeInvalidInput, "quota checked time invalid")
	}
	if !validQuotaText(report.Vendor, quotaMaxVendorBytes) ||
		!validQuotaText(report.ConfigRevision, quotaMaxRevisionBytes) ||
		!validQuotaText(report.BindingRevision, quotaMaxRevisionBytes) {
		return storeErr(CodeInvalidInput, "quota revision invalid")
	}
	if len(report.Windows) > quotaMaxWindows {
		return storeErr(CodeInvalidInput, "quota window count invalid")
	}
	windows := make([]quotaWindowSample, 0, len(report.Windows))
	seen := make(map[string]bool, len(report.Windows))
	for _, w := range report.Windows {
		// Informational windows are display-only budgets the credential does
		// not spend. Skip them before sample-specific validation so an
		// unusable secondary can never reject a valid primary observation.
		if w.Informational {
			continue
		}
		if !validQuotaWindowID(w.ID) || !validQuotaText(w.Unit, quotaMaxUnitBytes) ||
			(w.Currency != "" && !validQuotaText(w.Currency, quotaMaxCurrencyBytes)) ||
			seen[w.ID] || !validQuotaWindowNumbers(w) {
			return storeErr(CodeInvalidInput, "quota window invalid")
		}
		seen[w.ID] = true
		windows = append(windows, quotaWindowSample{id: w.ID, value: reportQuotaWindowValue(w)})
	}

	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()

	var storedProvider string
	var current int64
	if err := tx.QueryRowContext(ctx,
		`SELECT provider_id,current FROM quota_sequences WHERE sequence_id=?`, sequenceID,
	).Scan(&storedProvider, &current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storeErr(CodeQuotaSequenceStale, "quota sequence is not current")
		}
		return hotWriteError(err)
	}
	if storedProvider != report.Provider {
		return storeErr(CodeInvalidInput, "quota sequence provider differs")
	}
	if current != 1 {
		return storeErr(CodeQuotaSequenceStale, "quota sequence is not current")
	}

	var previous sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT last_read_ms FROM quota_sequences WHERE sequence_id=?`, sequenceID,
	).Scan(&previous); err != nil {
		return hotWriteError(err)
	}
	advance := !previous.Valid || checkedAt > previous.Int64
	// A duplicate timestamp can still be a real observation: retain its window
	// values in read order but do not manufacture a zero-width interval. A
	// regressed timestamp is stale and must not replace newer window state.
	applyWindows := !previous.Valid || checkedAt >= previous.Int64
	var intervalFrom any
	incomplete := int64(0)
	if previous.Valid && checkedAt > previous.Int64 {
		intervalFrom = previous.Int64
		if checkedAt-previous.Int64 > quotaIncompleteGapMS {
			incomplete = 1
		}
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO quota_reads(sequence_id,provider_id,checked_at_ms,status,vendor,config_revision,binding_revision,interval_from_ms,interval_incomplete) VALUES(?,?,?,?,?,?,?,?,?)`,
		sequenceID, report.Provider, checkedAt, report.Status, report.Vendor, report.ConfigRevision, report.BindingRevision, intervalFrom, incomplete,
	)
	if err != nil {
		return hotWriteError(err)
	}
	readID, err := res.LastInsertId()
	if err != nil {
		return hotWriteError(err)
	}

	if !applyWindows {
		// A regressed wall-clock observation is still retained as read evidence,
		// but it must not move the boundary or replace newer window state.
		if err := tx.Commit(); err != nil {
			return hotWriteError(err)
		}
		return nil
	}
	if advance {
		if _, err := tx.ExecContext(ctx, `UPDATE quota_sequences SET last_read_ms=? WHERE sequence_id=?`, checkedAt, sequenceID); err != nil {
			return hotWriteError(err)
		}
	}
	for _, w := range windows {
		if err := writeQuotaWindowTx(ctx, tx, readID, sequenceID, checkedAt, w.id, w.value); err != nil {
			return err
		}
	}
	if intervalFrom != nil {
		attempts, err := quotaIntervalAttemptsTx(ctx, tx, report.Provider, previous.Int64, checkedAt)
		if err != nil {
			return err
		}
		known := make([]quotaTerminalAttempt, 0, len(attempts))
		unknown := false
		for _, attempt := range attempts {
			switch {
			case attempt.sequenceID == 0:
				// A terminal attempt for this provider cannot be assigned to any
				// sequence. Never charge it to the current interval, but the usage
				// coverage of the interval is no longer complete.
				unknown = true
			case attempt.sequenceID == sequenceID:
				known = append(known, attempt)
			default:
				// An explicit other sequence belongs to that sequence's own
				// interval; do not penalize this one.
			}
		}
		if unknown {
			if _, err := tx.ExecContext(ctx, `UPDATE quota_reads SET interval_incomplete=1 WHERE read_id=?`, readID); err != nil {
				return hotWriteError(err)
			}
		}
		if err := addQuotaUsageAttributionsTx(ctx, tx, known, readID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	return nil
}

func validQuotaText(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validQuotaWindowID(id string) bool {
	return len(id) > 0 && len(id) <= quotaMaxWindowIDBytes && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func validQuotaWindowNumbers(w quota.Window) bool {
	for _, v := range []*float64{w.Used, w.Limit, w.Remaining, w.UsedPercent} {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0)) {
			return false
		}
	}
	return true
}

type quotaWindowSample struct {
	id    string
	value quotaWindowValue
}

func writeQuotaWindowTx(ctx context.Context, tx *sql.Tx, readID, sequenceID, checkedAtMS int64, windowID string, value quotaWindowValue) error {
	stored, _, err := loadQuotaWindowStateTx(ctx, tx, sequenceID, windowID)
	changed := false
	switch {
	case err == nil:
		changed = !stored.equal(value)
		if !changed {
			// Retention can remove every old observation of a window that was
			// absent for a while. Its current state is still the dedupe baseline,
			// but the first reappearance needs its own reconstructable value.
			var hasHistory bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_window_changes WHERE sequence_id=? AND window_id=?)`, sequenceID, windowID).Scan(&hasHistory); err != nil {
				return hotWriteError(err)
			}
			changed = !hasHistory
		}
	case errors.Is(err, sql.ErrNoRows):
		changed = true
	default:
		return err
	}
	if changed {
		args := append([]any{readID, sequenceID, windowID}, quotaWindowArgs(value)...)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO quota_window_changes(read_id,sequence_id,window_id,unit,used,window_limit,remaining,used_percent,limited,resets_at_ms,currency) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			args...,
		); err != nil {
			return hotWriteError(err)
		}
	}
	args := append([]any{sequenceID, windowID}, quotaWindowArgs(value)...)
	args = append(args, checkedAtMS)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO quota_window_state(sequence_id,window_id,unit,used,window_limit,remaining,used_percent,limited,resets_at_ms,currency,last_checked_at_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(sequence_id,window_id) DO UPDATE SET unit=excluded.unit,used=excluded.used,window_limit=excluded.window_limit,remaining=excluded.remaining,used_percent=excluded.used_percent,limited=excluded.limited,resets_at_ms=excluded.resets_at_ms,currency=excluded.currency,last_checked_at_ms=excluded.last_checked_at_ms`,
		args...,
	); err != nil {
		return hotWriteError(err)
	}
	changedValue := int64(0)
	if changed {
		changedValue = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO quota_read_windows(read_id,window_id,changed) VALUES(?,?,?)`,
		readID, windowID, changedValue,
	); err != nil {
		return hotWriteError(err)
	}
	return nil
}

func loadQuotaWindowStateTx(ctx context.Context, tx *sql.Tx, sequenceID int64, windowID string) (quotaWindowValue, int64, error) {
	var (
		out                                 quotaWindowValue
		used, limit, remaining, usedPercent sql.NullFloat64
		limited, resetsAt                   sql.NullInt64
		currency                            sql.NullString
		lastChecked                         int64
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT unit,used,window_limit,remaining,used_percent,limited,resets_at_ms,currency,last_checked_at_ms FROM quota_window_state WHERE sequence_id=? AND window_id=?`,
		sequenceID, windowID,
	).Scan(&out.unit, &used, &limit, &remaining, &usedPercent, &limited, &resetsAt, &currency, &lastChecked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, 0, err
		}
		return out, 0, hotWriteError(err)
	}
	if used.Valid {
		v := used.Float64
		out.used = &v
	}
	if limit.Valid {
		v := limit.Float64
		out.limit = &v
	}
	if remaining.Valid {
		v := remaining.Float64
		out.remaining = &v
	}
	if usedPercent.Valid {
		v := usedPercent.Float64
		out.usedPercent = &v
	}
	if limited.Valid {
		v := limited.Int64 != 0
		out.limited = &v
	}
	if resetsAt.Valid {
		v := resetsAt.Int64
		out.resetsAtMS = &v
	}
	if currency.Valid {
		v := currency.String
		out.currency = &v
	}
	return out, lastChecked, nil
}

const quotaTerminalStatusSQL = `('completed','failed','cancelled','interrupted')`

type quotaTerminalAttempt struct {
	requestID string
	attemptNo int64
	provider  string
	// sequenceID is zero when the attempt's scope is unclassified (NULL).
	sequenceID    int64
	modelID       string
	upstreamModel string
	startedAtMS   int64
	terminalMS    int64
	status        string
	promptTokens  *int64
	cachedTokens  *int64
	outputTokens  *int64
	usageState    *string
}

const quotaTerminalAttemptProjection = `SELECT a.request_id,a.attempt_no,a.quota_sequence_id,a.model_id,a.upstream_model,a.started_at_ms,COALESCE(a.finished_at_ms,a.recovered_at_ms),a.status,a.prompt_tokens,a.cached_tokens,a.output_tokens,a.usage_state,a.provider_id FROM request_attempts a`

func loadQuotaTerminalAttemptsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]quotaTerminalAttempt, error) {
	rows, err := tx.QueryContext(ctx, quotaTerminalAttemptProjection+" WHERE "+where+" ORDER BY a.request_id,a.attempt_no", args...)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	var out []quotaTerminalAttempt
	for rows.Next() {
		var (
			a                      quotaTerminalAttempt
			sequence               sql.NullInt64
			terminal               sql.NullInt64
			prompt, cached, output sql.NullInt64
			usageState             sql.NullString
		)
		if err := rows.Scan(&a.requestID, &a.attemptNo, &sequence, &a.modelID, &a.upstreamModel, &a.startedAtMS, &terminal, &a.status, &prompt, &cached, &output, &usageState, &a.provider); err != nil {
			return nil, hotWriteError(err)
		}
		if !terminal.Valid {
			continue
		}
		if sequence.Valid && sequence.Int64 > 0 {
			a.sequenceID = sequence.Int64
		}
		a.terminalMS = terminal.Int64
		if prompt.Valid {
			v := prompt.Int64
			a.promptTokens = &v
		}
		if cached.Valid {
			v := cached.Int64
			a.cachedTokens = &v
		}
		if output.Valid {
			v := output.Int64
			a.outputTokens = &v
		}
		if usageState.Valid {
			v := usageState.String
			a.usageState = &v
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func quotaIntervalAttemptsTx(ctx context.Context, tx *sql.Tx, provider string, fromMS, toMS int64) ([]quotaTerminalAttempt, error) {
	return loadQuotaTerminalAttemptsTx(ctx, tx,
		`a.provider_id=? AND a.status IN `+quotaTerminalStatusSQL+`
		 AND COALESCE(a.finished_at_ms,a.recovered_at_ms)>? AND COALESCE(a.finished_at_ms,a.recovered_at_ms)<=?
		 AND NOT EXISTS (SELECT 1 FROM quota_attempt_attributions x WHERE x.request_id=a.request_id AND x.attempt_no=a.attempt_no)`,
		provider, fromMS, toMS,
	)
}

type quotaUsageKey struct {
	readID        int64
	sequenceID    int64
	modelID       string
	upstreamModel string
	bucketStartMS int64
}

type quotaUsageTotals struct {
	requests        int64
	promptTokens    *int64
	cachedTokens    *int64
	outputTokens    *int64
	cachedUnknown   int64
	incompleteUsage int64
	failed          int64
}

func addKnownToken(dst **int64, value *int64) {
	if value == nil {
		return
	}
	if *dst == nil {
		v := *value
		*dst = &v
		return
	}
	**dst += *value
}

// addQuotaUsageAttributionsTx inserts the exactly-once attribution ledger and
// then adds each newly attributed attempt to its interval's grouped delta. A
// fixedReadID is used by the sampling transaction, which already selected the
// interval; zero asks the helper to find the matching closed interval for a
// late terminal transition.
func addQuotaUsageAttributionsTx(ctx context.Context, tx *sql.Tx, attempts []quotaTerminalAttempt, fixedReadID int64) error {
	groups := map[quotaUsageKey]*quotaUsageTotals{}
	for _, a := range attempts {
		if a.terminalMS < 0 || a.sequenceID <= 0 {
			continue
		}
		readID := fixedReadID
		if readID == 0 {
			if err := tx.QueryRowContext(ctx,
				`SELECT read_id FROM quota_reads
				 WHERE sequence_id=? AND interval_from_ms IS NOT NULL AND interval_from_ms<? AND checked_at_ms>=?
				 ORDER BY read_id DESC LIMIT 1`,
				a.sequenceID, a.terminalMS, a.terminalMS,
			).Scan(&readID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return hotWriteError(err)
			}
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO quota_attempt_attributions(request_id,attempt_no,sequence_id,read_id,terminal_ms) VALUES(?,?,?,?,?) ON CONFLICT(request_id,attempt_no) DO NOTHING`,
			a.requestID, a.attemptNo, a.sequenceID, readID, a.terminalMS,
		)
		if err != nil {
			return hotWriteError(err)
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return hotWriteError(err)
		}
		if inserted == 0 {
			continue
		}
		key := quotaUsageKey{readID: readID, sequenceID: a.sequenceID, modelID: a.modelID, upstreamModel: a.upstreamModel, bucketStartMS: (a.startedAtMS / quotaBucketMS) * quotaBucketMS}
		totals := groups[key]
		if totals == nil {
			totals = &quotaUsageTotals{}
			groups[key] = totals
		}
		totals.requests++
		addKnownToken(&totals.promptTokens, a.promptTokens)
		addKnownToken(&totals.cachedTokens, a.cachedTokens)
		addKnownToken(&totals.outputTokens, a.outputTokens)
		if a.cachedTokens == nil {
			totals.cachedUnknown++
		}
		if a.usageState == nil || *a.usageState != "complete" {
			totals.incompleteUsage++
		}
		if a.status == "failed" || a.status == "interrupted" {
			totals.failed++
		}
	}
	for key, totals := range groups {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO quota_usage_deltas(read_id,sequence_id,model_id,upstream_model,bucket_start_ms,requests,prompt_tokens,cached_tokens,output_tokens,cached_unknown_requests,incomplete_usage_requests,failed_requests)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(read_id,model_id,upstream_model,bucket_start_ms) DO UPDATE SET
			 requests=requests+excluded.requests,
			 prompt_tokens=CASE WHEN prompt_tokens IS NULL AND excluded.prompt_tokens IS NULL THEN NULL ELSE COALESCE(prompt_tokens,0)+COALESCE(excluded.prompt_tokens,0) END,
			 cached_tokens=CASE WHEN cached_tokens IS NULL AND excluded.cached_tokens IS NULL THEN NULL ELSE COALESCE(cached_tokens,0)+COALESCE(excluded.cached_tokens,0) END,
			 output_tokens=CASE WHEN output_tokens IS NULL AND excluded.output_tokens IS NULL THEN NULL ELSE COALESCE(output_tokens,0)+COALESCE(excluded.output_tokens,0) END,
			 cached_unknown_requests=cached_unknown_requests+excluded.cached_unknown_requests,
			 incomplete_usage_requests=incomplete_usage_requests+excluded.incomplete_usage_requests,
			 failed_requests=failed_requests+excluded.failed_requests`,
			key.readID, key.sequenceID, key.modelID, key.upstreamModel, key.bucketStartMS,
			totals.requests, nullableInt64(totals.promptTokens), nullableInt64(totals.cachedTokens), nullableInt64(totals.outputTokens),
			totals.cachedUnknown, totals.incompleteUsage, totals.failed,
		); err != nil {
			return hotWriteError(err)
		}
	}
	return nil
}

func attachQuotaTerminalTx(ctx context.Context, tx *sql.Tx, requestID string, attemptNo int64) error {
	attempts, err := loadQuotaTerminalAttemptsTx(ctx, tx,
		`a.request_id=? AND a.attempt_no=? AND a.status IN `+quotaTerminalStatusSQL,
		requestID, attemptNo,
	)
	if err != nil {
		return err
	}
	return attachLoadedQuotaTerminalAttemptsTx(ctx, tx, attempts)
}

func attachRecoveredQuotaUsageTx(ctx context.Context, tx *sql.Tx, recoveredAt int64) error {
	attempts, err := loadQuotaTerminalAttemptsTx(ctx, tx,
		`a.status='interrupted' AND a.recovered_at_ms=?`,
		recoveredAt,
	)
	if err != nil {
		return err
	}
	return attachLoadedQuotaTerminalAttemptsTx(ctx, tx, attempts)
}

// attachLoadedQuotaTerminalAttemptsTx attributes only explicitly stamped
// attempts. A NULL sequence is conservatively charged nowhere, but the matching
// already-closed interval is marked incomplete so an unknown attempt is never
// silently presented as complete coverage.
func attachLoadedQuotaTerminalAttemptsTx(ctx context.Context, tx *sql.Tx, attempts []quotaTerminalAttempt) error {
	known := make([]quotaTerminalAttempt, 0, len(attempts))
	for _, attempt := range attempts {
		if attempt.sequenceID == 0 {
			if err := markQuotaIntervalIncompleteTx(ctx, tx, attempt.provider, attempt.terminalMS); err != nil {
				return err
			}
			continue
		}
		known = append(known, attempt)
	}
	return addQuotaUsageAttributionsTx(ctx, tx, known, 0)
}

func markQuotaIntervalIncompleteTx(ctx context.Context, tx *sql.Tx, provider string, terminalMS int64) error {
	var readID int64
	err := tx.QueryRowContext(ctx,
		`SELECT read_id FROM quota_reads
		 WHERE provider_id=? AND interval_from_ms IS NOT NULL AND interval_from_ms<? AND checked_at_ms>=?
		 ORDER BY read_id DESC LIMIT 1`,
		provider, terminalMS, terminalMS,
	).Scan(&readID)
	if errors.Is(err, sql.ErrNoRows) {
		// No closed interval covers this event; a baseline read is never
		// penalized for usage that predates it.
		return nil
	}
	if err != nil {
		return hotWriteError(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE quota_reads SET interval_incomplete=1 WHERE read_id=?`, readID); err != nil {
		return hotWriteError(err)
	}
	return nil
}

type quotaBaselineTarget struct {
	readID     int64
	sequenceID int64
	checkedAt  int64
	windowID   string
}

// copyQuotaWindowBaselinesTx preserves the last pre-cutoff value for every
// window whose first retained observation has no change row of its own. The
// value is attached to that retained read, so the old read and its other facts
// can expire while the first retained read still reconstructs its window value.
func copyQuotaWindowBaselinesTx(ctx context.Context, tx *sql.Tx, cutoffMS int64) error {
	rows, err := tx.QueryContext(ctx,
		`WITH active_anchor(sequence_id,last_read_id,last_checked_ms) AS (
			SELECT r.sequence_id,MAX(r.read_id),MAX(r.checked_at_ms)
			FROM quota_reads r JOIN quota_sequences q ON q.sequence_id=r.sequence_id
			WHERE q.current=1 GROUP BY r.sequence_id
		 ), retained AS (
			SELECT r.read_id,r.sequence_id,r.checked_at_ms
			FROM quota_reads r LEFT JOIN active_anchor l ON l.sequence_id=r.sequence_id
			WHERE r.checked_at_ms>=? OR r.read_id=l.last_read_id OR r.checked_at_ms=l.last_checked_ms
		 )
		 SELECT r.read_id,r.sequence_id,r.checked_at_ms,w.window_id
		 FROM retained r JOIN quota_read_windows w ON w.read_id=r.read_id
		 WHERE NOT EXISTS (SELECT 1 FROM quota_window_changes c WHERE c.read_id=r.read_id AND c.window_id=w.window_id)
		   AND NOT EXISTS (
		     SELECT 1 FROM retained earlier
		     JOIN quota_read_windows ew ON ew.read_id=earlier.read_id AND ew.window_id=w.window_id
		     WHERE earlier.sequence_id=r.sequence_id
		       AND (earlier.checked_at_ms<r.checked_at_ms OR (earlier.checked_at_ms=r.checked_at_ms AND earlier.read_id<r.read_id))
		   )
		 ORDER BY r.sequence_id,w.window_id,r.checked_at_ms,r.read_id`,
		cutoffMS,
	)
	if err != nil {
		return hotWriteError(err)
	}
	var targets []quotaBaselineTarget
	for rows.Next() {
		var target quotaBaselineTarget
		if err := rows.Scan(&target.readID, &target.sequenceID, &target.checkedAt, &target.windowID); err != nil {
			rows.Close()
			return hotWriteError(err)
		}
		targets = append(targets, target)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return hotWriteError(err)
	}
	for _, target := range targets {
		value, ok, err := previousQuotaWindowChangeTx(ctx, tx, target.sequenceID, target.windowID, target.checkedAt, target.readID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		args := append([]any{target.readID, target.sequenceID, target.windowID}, quotaWindowArgs(value)...)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO quota_window_changes(read_id,sequence_id,window_id,unit,used,window_limit,remaining,used_percent,limited,resets_at_ms,currency) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			args...,
		); err != nil {
			return hotWriteError(err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE quota_read_windows SET changed=1 WHERE read_id=? AND window_id=?`,
			target.readID, target.windowID,
		); err != nil {
			return hotWriteError(err)
		}
	}
	return nil
}

func previousQuotaWindowChangeTx(ctx context.Context, tx *sql.Tx, sequenceID int64, windowID string, checkedAtMS, readID int64) (quotaWindowValue, bool, error) {
	var (
		out                                 quotaWindowValue
		used, limit, remaining, usedPercent sql.NullFloat64
		limited, resetsAt                   sql.NullInt64
		currency                            sql.NullString
	)
	err := tx.QueryRowContext(ctx,
		`SELECT c.unit,c.used,c.window_limit,c.remaining,c.used_percent,c.limited,c.resets_at_ms,c.currency
		 FROM quota_window_changes c JOIN quota_reads r ON r.read_id=c.read_id
		 WHERE c.sequence_id=? AND c.window_id=?
		   AND (r.checked_at_ms<? OR (r.checked_at_ms=? AND c.read_id<?))
		 ORDER BY r.checked_at_ms DESC,c.read_id DESC LIMIT 1`,
		sequenceID, windowID, checkedAtMS, checkedAtMS, readID,
	).Scan(&out.unit, &used, &limit, &remaining, &usedPercent, &limited, &resetsAt, &currency)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, hotWriteError(err)
	}
	if used.Valid {
		v := used.Float64
		out.used = &v
	}
	if limit.Valid {
		v := limit.Float64
		out.limit = &v
	}
	if remaining.Valid {
		v := remaining.Float64
		out.remaining = &v
	}
	if usedPercent.Valid {
		v := usedPercent.Float64
		out.usedPercent = &v
	}
	if limited.Valid {
		v := limited.Int64 != 0
		out.limited = &v
	}
	if resetsAt.Valid {
		v := resetsAt.Int64
		out.resetsAtMS = &v
	}
	if currency.Valid {
		v := currency.String
		out.currency = &v
	}
	return out, true, nil
}

// PurgeQuotaSamplesBefore deletes at most one retention batch of old quota
// reads, cascading their window changes, deltas and attribution ledger. The
// newest read of every sequence is retained as the durable interval predecessor
// and restart baseline; quota_window_state is independent of read retention so
// dedupe never loses the last observed window. The app drains by repeating the
// call with the same cutoff.
func (s *Store) PurgeQuotaSamplesBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	cutoffMS := cutoff.UTC().UnixMilli()
	if cutoffMS < 0 {
		return 0, storeErr(CodeInvalidInput, "quota purge time invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()
	// Before any old change row is cascaded away, preserve the last value that
	// predates the first retained observation of every window. This keeps the
	// first retained read reconstructable without retaining its old read fact.
	if err := copyQuotaWindowBaselinesTx(ctx, tx, cutoffMS); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM quota_reads WHERE read_id IN (
		 WITH active_anchor(sequence_id,last_read_id,last_checked_ms) AS (
			SELECT r.sequence_id,MAX(r.read_id),MAX(r.checked_at_ms)
			FROM quota_reads r JOIN quota_sequences q ON q.sequence_id=r.sequence_id
			WHERE q.current=1 GROUP BY r.sequence_id
		 )
		 SELECT r.read_id FROM quota_reads r LEFT JOIN active_anchor l ON l.sequence_id=r.sequence_id
		 WHERE r.checked_at_ms<?
		   AND (l.last_read_id IS NULL OR (r.read_id<>l.last_read_id AND r.checked_at_ms<>l.last_checked_ms))
		 ORDER BY r.checked_at_ms,r.read_id LIMIT ?)`,
		cutoffMS, quotaRetentionBatch,
	)
	if err != nil {
		return 0, hotWriteError(err)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, hotWriteError(err)
	}
	// A retired sequence has no restart or future-read dedupe need. Once its
	// reads are gone, drop its cursor and per-window state instead of
	// accumulating an empty history forever.
	if _, err := tx.ExecContext(ctx,
		`UPDATE quota_sequences SET last_read_ms=NULL WHERE current=0
		 AND NOT EXISTS (SELECT 1 FROM quota_reads r WHERE r.sequence_id=quota_sequences.sequence_id)`,
	); err != nil {
		return 0, hotWriteError(err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM quota_window_state WHERE sequence_id IN (
			SELECT q.sequence_id FROM quota_sequences q
			WHERE q.current=0 AND NOT EXISTS (SELECT 1 FROM quota_reads r WHERE r.sequence_id=q.sequence_id)
		)`,
	); err != nil {
		return 0, hotWriteError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	return deleted, nil
}
