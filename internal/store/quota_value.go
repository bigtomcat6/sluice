package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"sluice/internal/quotavalue"
)

// Quota-value evidence is a bounded read of migration 016's sampling tables.
// The estimator never queries SQLite itself: one call returns the ordered reads
// of exactly one provider incarnation plus the usage deltas attributed to those
// reads. Server-side bounds fail the whole request rather than returning a
// silently truncated history.
const (
	// quotaEvidenceMaxSpanMS is the largest requested display range. The store
	// may additionally load up to quotaEvidenceHistoryMonths before it so a
	// monthly window still has a historical reference.
	quotaEvidenceMaxSpanMS = int64(366 * 24 * 60 * 60 * 1000)
	// quotaEvidenceHistoryMonths is calendar months of extra history before the
	// requested range. Seven months cover three complete monthly cycles plus
	// their baselines and chart predecessors.
	quotaEvidenceHistoryMonths = 7
	// A provider sampled every ten minutes produces ~52,704 reads in 366 days;
	// 60,000 leaves room for a predecessor and duplicate timestamps while still
	// making a runaway history an explicit error.
	quotaEvidenceMaxReads = 60000
	// Deltas are one row per read/model/upstream/half-hour. This bound is well
	// above a year of ordinary multi-model traffic and still finite.
	quotaEvidenceMaxDeltas = 200000
	// The control layer offers window choices; more than 512 is not a UI-sized
	// answer and indicates an unexpected provider set.
	quotaEvidenceMaxChoices = 512
	// Evidence spans several months and can include tens of thousands of rows,
	// so it gets the same headroom class as a usage summary rather than the 1 s
	// snapshot bound.
	quotaEvidenceReadTimeout = 5 * time.Second
)

// ErrQuotaEvidenceLimit reports that the requested evidence exceeds a store
// bound. Callers may treat it as an explicit "narrow the range" condition; no
// partial rows are returned with it.
var ErrQuotaEvidenceLimit = errors.New("quota evidence exceeds its bound")

// ErrQuotaWindowNotFound reports that the provider has no sampled incarnation
// as of the requested end, no reads by then, or no observed value for the
// requested window in that incarnation. A window absent from an individual
// read is instead represented by that Read's nil Observation.
var ErrQuotaWindowNotFound = errors.New("quota window has no evidence")

type quotaEvidenceReadRow struct {
	readID     int64
	atMS       int64
	vendor     string
	fromMS     *int64
	incomplete bool
}

// ReadQuotaEvidence returns one provider window's sampling history for the
// requested display range plus the earlier baseline needed by the estimator.
//
// The provider incarnation (quota_sequences row) is the newest one opened at or
// before toMS. Reads from a later incarnation, or from an older incarnation
// with a different binding/credential fingerprint, are never bridged into this
// answer. All statements run in one read-only transaction so reads, window
// values and usage deltas describe the same SQLite snapshot while sampling
// writers continue.
//
// Reads are ordered by (checked_at_ms, read_id), ascending. The result includes
// the newest read before the effective load boundary as a predecessor when one
// exists. Each read's Observation is reconstructed from its own window change
// or the latest earlier change of the same sequence/window; reads that did not
// report the window have a nil Observation, and null numeric fields stay null
// rather than becoming zero. Deltas belong to the read whose interval closed
// them and are ordered by bucket, model id and upstream model. The predecessor
// read itself carries no deltas because its interval precedes the requested
// range.
func (s *Store) ReadQuotaEvidence(ctx context.Context, provider, window string, fromMS, toMS int64) (quotavalue.Evidence, error) {
	out := quotavalue.Evidence{Provider: provider, Window: window, Reads: []quotavalue.Read{}}
	if err := validateQuotaEvidenceQuery(provider, window, fromMS, toMS); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, quotaEvidenceReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	defer tx.Rollback()

	sequenceID, active, err := readQuotaEvidenceSequence(ctx, tx, provider, toMS)
	if err != nil {
		return out, err
	}
	out.SequenceID, out.Active = sequenceID, active
	loadFrom := quotaEvidenceLoadFrom(fromMS, toMS)
	reads, err := readQuotaEvidenceReads(ctx, tx, sequenceID, loadFrom, toMS)
	if err != nil {
		return out, err
	}
	if len(reads) == 0 {
		return out, ErrQuotaWindowNotFound
	}
	observations, deltaTargets, err := readQuotaEvidenceWindow(ctx, tx, sequenceID, window, reads)
	if err != nil {
		return out, err
	}
	if deltaTargets == nil {
		return out, ErrQuotaWindowNotFound
	}
	out.Vendor = reads[len(reads)-1].vendor
	out.Reads = make([]quotavalue.Read, len(reads))
	for i, row := range reads {
		out.Reads[i] = quotavalue.Read{
			AtMS:        row.atMS,
			FromMS:      row.fromMS,
			Incomplete:  row.incomplete,
			Observation: observations[i],
			Deltas:      []quotavalue.Delta{},
		}
	}
	if err := readQuotaEvidenceDeltas(ctx, tx, sequenceID, loadFrom, toMS, out.Reads, deltaTargets); err != nil {
		return out, err
	}
	if ctx.Err() != nil {
		return out, storeErr(CodeSnapshotTimeout, "quota evidence read exceeded its %s bound", quotaEvidenceReadTimeout)
	}
	if err := tx.Commit(); err != nil {
		return out, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	return out, nil
}

func validateQuotaEvidenceQuery(provider, window string, fromMS, toMS int64) error {
	if !configuredIDRE.MatchString(provider) || !validQuotaWindowID(window) ||
		fromMS < 0 || toMS <= fromMS || toMS-fromMS > quotaEvidenceMaxSpanMS {
		return storeErr(CodeInvalidInput, "quota evidence query invalid")
	}
	return nil
}

// quotaEvidenceLoadFrom chooses the earlier of the requested start and seven
// calendar months before the query end. Calendar months, not 30-day blocks, keep
// monthly-window history aligned with the vendor's own periods.
func quotaEvidenceLoadFrom(fromMS, toMS int64) int64 {
	historyStart := time.UnixMilli(toMS).UTC().AddDate(0, -quotaEvidenceHistoryMonths, 0).UnixMilli()
	loadFrom := historyStart
	if fromMS < loadFrom {
		loadFrom = fromMS
	}
	if loadFrom < 0 {
		loadFrom = 0
	}
	return loadFrom
}

// readQuotaEvidenceSequence selects the incarnation active at toMS. Its
// incarnation number is monotonic per provider, so the newest row opened no
// later than toMS is the one that owned the account then. active reports
// whether that row is still the provider's current incarnation; a retired
// sequence still supplies history but must not be presented as live.
func readQuotaEvidenceSequence(ctx context.Context, tx *sql.Tx, provider string, toMS int64) (sequenceID int64, active bool, err error) {
	var current int64
	err = tx.QueryRowContext(ctx,
		`SELECT sequence_id,current FROM quota_sequences WHERE provider_id=? AND opened_at_ms<=? ORDER BY incarnation DESC LIMIT 1`,
		provider, toMS,
	).Scan(&sequenceID, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrQuotaWindowNotFound
	}
	if err != nil {
		return 0, false, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	return sequenceID, current == 1, nil
}

const quotaEvidenceReadProjection = `read_id,checked_at_ms,vendor,interval_from_ms,interval_incomplete`

func scanQuotaEvidenceRead(scanner interface{ Scan(...any) error }) (quotaEvidenceReadRow, error) {
	var (
		row        quotaEvidenceReadRow
		from       sql.NullInt64
		incomplete int64
	)
	if err := scanner.Scan(&row.readID, &row.atMS, &row.vendor, &from, &incomplete); err != nil {
		return row, err
	}
	if from.Valid {
		value := from.Int64
		row.fromMS = &value
	}
	row.incomplete = incomplete != 0
	return row, nil
}

// readQuotaEvidenceReads loads the predecessor before loadFrom and every read in
// [loadFrom, toMS]. The predecessor is the newest read strictly before the
// boundary; including exactly one keeps interval starts and the first chart
// point grounded without loading the entire older history. Either limit is one
// over the cap so an oversized history is reported, never cut.
func readQuotaEvidenceReads(ctx context.Context, tx *sql.Tx, sequenceID, loadFrom, toMS int64) ([]quotaEvidenceReadRow, error) {
	var predecessor []quotaEvidenceReadRow
	err := func() error {
		row := tx.QueryRowContext(ctx,
			`SELECT `+quotaEvidenceReadProjection+` FROM quota_reads
			 WHERE sequence_id=? AND checked_at_ms<?
			 ORDER BY checked_at_ms DESC,read_id DESC LIMIT 1`,
			sequenceID, loadFrom,
		)
		read, err := scanQuotaEvidenceRead(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		predecessor = append(predecessor, read)
		return nil
	}()
	if err != nil {
		return nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	remaining := quotaEvidenceMaxReads - len(predecessor)
	if remaining < 0 {
		return nil, ErrQuotaEvidenceLimit
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+quotaEvidenceReadProjection+` FROM quota_reads
		 WHERE sequence_id=? AND checked_at_ms>=? AND checked_at_ms<=?
		 ORDER BY checked_at_ms,read_id LIMIT ?`,
		sequenceID, loadFrom, toMS, remaining+1,
	)
	if err != nil {
		return nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	defer rows.Close()
	reads := make([]quotaEvidenceReadRow, 0, remaining+1)
	for rows.Next() {
		row, err := scanQuotaEvidenceRead(rows)
		if err != nil {
			return nil, storeErr(CodeSchemaMalformed, "quota evidence row invalid")
		}
		reads = append(reads, row)
	}
	if err := rows.Err(); err != nil {
		return nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	if len(reads) > remaining {
		return nil, ErrQuotaEvidenceLimit
	}
	return append(predecessor, reads...), nil
}

const quotaEvidenceObservationProjection = `unit,used,window_limit,used_percent,resets_at_ms,currency`

type quotaEvidenceObserver interface {
	Scan(...any) error
}

func scanQuotaEvidenceObservation(scanner quotaEvidenceObserver) (quotavalue.Observation, error) {
	var (
		observation              quotavalue.Observation
		used, limit, usedPercent sql.NullFloat64
		resetMS                  sql.NullInt64
		currency                 sql.NullString
	)
	if err := scanner.Scan(&observation.Unit, &used, &limit, &usedPercent, &resetMS, &currency); err != nil {
		return observation, err
	}
	observation.Used = quotaEvidenceFloat(used)
	observation.Limit = quotaEvidenceFloat(limit)
	observation.UsedPercent = quotaEvidenceFloat(usedPercent)
	if resetMS.Valid {
		value := resetMS.Int64
		observation.ResetMS = &value
	}
	if currency.Valid {
		observation.Currency = currency.String
	}
	return observation, nil
}

func quotaEvidenceFloat(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	out := value.Float64
	return &out
}

// readQuotaEvidenceWindow reconstructs this window at every loaded read. A read
// is "present" only when quota_read_windows recorded that it reported the
// window; an unchanged present read carries the latest earlier change, while an
// absent read keeps a nil Observation even though the value is still carried
// forward for a later reappearance. The returned deltaTargets is nil when the
// requested window was never observed in this incarnation as of the last loaded
// read, which is a not-found rather than an empty evidence sheet.
func readQuotaEvidenceWindow(ctx context.Context, tx *sql.Tx, sequenceID int64, window string, reads []quotaEvidenceReadRow) ([]*quotavalue.Observation, map[int64]int, error) {
	first, last := reads[0], reads[len(reads)-1]
	observations := make([]*quotavalue.Observation, len(reads))

	var (
		current      quotavalue.Observation
		hasCurrent   bool
		baselineScan = `SELECT ` + quotaEvidenceObservationProjection + `
			FROM quota_window_changes c JOIN quota_reads r ON r.read_id=c.read_id
			WHERE c.sequence_id=? AND c.window_id=?
			  AND (r.checked_at_ms<? OR (r.checked_at_ms=? AND r.read_id<?))
			ORDER BY r.checked_at_ms DESC,r.read_id DESC LIMIT 1`
	)
	baseline, err := scanQuotaEvidenceObservation(tx.QueryRowContext(ctx, baselineScan,
		sequenceID, window, first.atMS, first.atMS, first.readID,
	))
	switch {
	case err == nil:
		current, hasCurrent = baseline, true
	case !errors.Is(err, sql.ErrNoRows):
		return nil, nil, storeErr(CodeSchemaMalformed, "quota evidence window invalid")
	}

	changes := make(map[int64]quotavalue.Observation)
	rows, err := tx.QueryContext(ctx,
		`SELECT c.read_id,`+quotaEvidenceObservationProjection+`
		 FROM quota_window_changes c JOIN quota_reads r ON r.read_id=c.read_id
		 WHERE c.sequence_id=? AND c.window_id=?
		   AND (r.checked_at_ms>? OR (r.checked_at_ms=? AND r.read_id>=?))
		   AND (r.checked_at_ms<? OR (r.checked_at_ms=? AND r.read_id<=?))
		 ORDER BY r.checked_at_ms,r.read_id LIMIT ?`,
		sequenceID, window, first.atMS, first.atMS, first.readID, last.atMS, last.atMS, last.readID, quotaEvidenceMaxReads+1,
	)
	if err != nil {
		return nil, nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	changeCount := 0
	for rows.Next() {
		var readID int64
		observation, err := scanQuotaEvidenceObservationWithID(rows, &readID)
		if err != nil {
			rows.Close()
			return nil, nil, storeErr(CodeSchemaMalformed, "quota evidence window invalid")
		}
		changes[readID] = observation
		changeCount++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	if changeCount > quotaEvidenceMaxReads {
		return nil, nil, ErrQuotaEvidenceLimit
	}

	present := make(map[int64]struct{}, len(reads))
	rows, err = tx.QueryContext(ctx,
		`SELECT w.read_id FROM quota_read_windows w JOIN quota_reads r ON r.read_id=w.read_id
		 WHERE w.window_id=? AND r.sequence_id=?
		   AND (r.checked_at_ms>? OR (r.checked_at_ms=? AND r.read_id>=?))
		   AND (r.checked_at_ms<? OR (r.checked_at_ms=? AND r.read_id<=?))`,
		window, sequenceID, first.atMS, first.atMS, first.readID, last.atMS, last.atMS, last.readID,
	)
	if err != nil {
		return nil, nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	for rows.Next() {
		var readID int64
		if err := rows.Scan(&readID); err != nil {
			rows.Close()
			return nil, nil, storeErr(CodeSchemaMalformed, "quota evidence window invalid")
		}
		present[readID] = struct{}{}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}

	known := hasCurrent || len(changes) > 0
	if !known {
		return nil, nil, nil
	}
	for i, read := range reads {
		change, changed := changes[read.readID]
		_, reported := present[read.readID]
		if changed {
			current, hasCurrent = change, true
		}
		if !reported {
			continue
		}
		if hasCurrent {
			observation := current
			observations[i] = &observation
		}
	}
	// Deltas are attached by read_id, not slice position: a regressed wall clock
	// can make read_id order differ from checked_at order.
	targets := make(map[int64]int, len(reads))
	for i, read := range reads {
		targets[read.readID] = i
	}
	return observations, targets, nil
}

// scanQuotaEvidenceObservationWithID is the explicit form for a projection that
// begins with read_id; the shared scanner intentionally handles only the
// observation columns.
func scanQuotaEvidenceObservationWithID(scanner quotaEvidenceObserver, readID *int64) (quotavalue.Observation, error) {
	var (
		observation              quotavalue.Observation
		used, limit, usedPercent sql.NullFloat64
		resetMS                  sql.NullInt64
		currency                 sql.NullString
	)
	if err := scanner.Scan(readID, &observation.Unit, &used, &limit, &usedPercent, &resetMS, &currency); err != nil {
		return observation, err
	}
	observation.Used = quotaEvidenceFloat(used)
	observation.Limit = quotaEvidenceFloat(limit)
	observation.UsedPercent = quotaEvidenceFloat(usedPercent)
	if resetMS.Valid {
		value := resetMS.Int64
		observation.ResetMS = &value
	}
	if currency.Valid {
		observation.Currency = currency.String
	}
	return observation, nil
}

const quotaEvidenceDeltaProjection = `d.read_id,d.model_id,d.upstream_model,d.bucket_start_ms,d.requests,d.prompt_tokens,d.cached_tokens,d.output_tokens,d.cached_unknown_requests,d.incomplete_usage_requests,d.failed_requests`

// readQuotaEvidenceDeltas attaches every usage group of the in-range reads.
// The predecessor is excluded: its delta describes the interval before it,
// outside the requested range. Query order is the output order within each read.
func readQuotaEvidenceDeltas(ctx context.Context, tx *sql.Tx, sequenceID, loadFrom, toMS int64, reads []quotavalue.Read, targets map[int64]int) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+quotaEvidenceDeltaProjection+`
		 FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id
		 WHERE r.sequence_id=? AND r.checked_at_ms>=? AND r.checked_at_ms<=?
		 ORDER BY r.checked_at_ms,r.read_id,d.bucket_start_ms,d.model_id,d.upstream_model LIMIT ?`,
		sequenceID, loadFrom, toMS, quotaEvidenceMaxDeltas+1,
	)
	if err != nil {
		return storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var (
			readID                               int64
			delta                                quotavalue.Delta
			prompt, cached, output               sql.NullInt64
			cachedUnknown, incompleteUse, failed int64
		)
		if err := rows.Scan(
			&readID, &delta.ModelID, &delta.Upstream, &delta.BucketMS, &delta.Requests,
			&prompt, &cached, &output, &cachedUnknown, &incompleteUse, &failed,
		); err != nil {
			return storeErr(CodeSchemaMalformed, "quota evidence delta invalid")
		}
		delta.CachedUnknown = cachedUnknown
		delta.IncompleteUsage = incompleteUse
		delta.Failed = failed
		if prompt.Valid {
			value := prompt.Int64
			delta.Prompt = &value
		}
		if cached.Valid {
			value := cached.Int64
			delta.Cached = &value
		}
		if output.Valid {
			value := output.Int64
			delta.Output = &value
		}
		index, ok := targets[readID]
		if !ok {
			// The join is the same snapshot and range as the read set; an
			// unmatched delta would mean a broken foreign-key surface.
			return storeErr(CodeSchemaMalformed, "quota evidence delta invalid")
		}
		reads[index].Deltas = append(reads[index].Deltas, delta)
		count++
	}
	if err := rows.Err(); err != nil {
		return storeErr(CodeSnapshotTimeout, "quota evidence read unavailable")
	}
	if count > quotaEvidenceMaxDeltas {
		return ErrQuotaEvidenceLimit
	}
	return nil
}

// ListQuotaWindows returns the selectable provider/window pairs of every active
// quota incarnation. Only identity and the latest read's vendor leave the
// store: no grants, balances, credentials or raw payload values are involved.
// Ordering is stable by provider then window; more than the fixed bound is an
// explicit limit error rather than a truncated list.
func (s *Store) ListQuotaWindows(ctx context.Context) ([]quotavalue.Choice, error) {
	choices := []quotavalue.Choice{}
	ctx, cancel := context.WithTimeout(ctx, quotaEvidenceReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return choices, storeErr(CodeSnapshotTimeout, "quota window list unavailable")
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT q.provider_id,
		        COALESCE((SELECT r.vendor FROM quota_reads r
		                  WHERE r.sequence_id=q.sequence_id
		                  ORDER BY r.checked_at_ms DESC,r.read_id DESC LIMIT 1),''),
		        s.window_id
		 FROM quota_sequences q JOIN quota_window_state s ON s.sequence_id=q.sequence_id
		 WHERE q.current=1
		 ORDER BY q.provider_id,s.window_id LIMIT ?`,
		quotaEvidenceMaxChoices+1,
	)
	if err != nil {
		return choices, storeErr(CodeSnapshotTimeout, "quota window list unavailable")
	}
	for rows.Next() {
		var choice quotavalue.Choice
		if err := rows.Scan(&choice.Provider, &choice.Vendor, &choice.Window); err != nil {
			rows.Close()
			return choices, storeErr(CodeSchemaMalformed, "quota window choice invalid")
		}
		choices = append(choices, choice)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return choices, storeErr(CodeSnapshotTimeout, "quota window list unavailable")
	}
	if len(choices) > quotaEvidenceMaxChoices {
		return []quotavalue.Choice{}, ErrQuotaEvidenceLimit
	}
	if ctx.Err() != nil {
		return []quotavalue.Choice{}, storeErr(CodeSnapshotTimeout, "quota window list exceeded its %s bound", quotaEvidenceReadTimeout)
	}
	if err := tx.Commit(); err != nil {
		return []quotavalue.Choice{}, storeErr(CodeSnapshotTimeout, "quota window list unavailable")
	}
	return choices, nil
}
