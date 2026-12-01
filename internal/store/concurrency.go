package store

import (
	"context"
	"database/sql"
	"time"
)

// Concurrency evidence is a bounded read of request_attempts. The pure
// concurrency package owns every window and verdict decision; the store only
// returns the durable intervals that can touch the requested range.
const (
	concurrencyLookbackMS      = int64(time.Hour / time.Millisecond)
	concurrencyEvidenceTimeout = 5 * time.Second
	concurrencyEvidenceMaxRows = 250_000
	concurrencyChoicesMaxRows  = 4096
)

// ConcurrencyEvidenceAttempt is one recorded upstream interval. RecoveredAtMS is
// deliberately absent: an interrupted interval or one without finished_at_ms
// must stay visible as such so the caller can exclude it explicitly.
type ConcurrencyEvidenceAttempt struct {
	StartedAtMS  int64
	FinishedAtMS *int64
	Status       string
	OutputTokens *int64
	UsageState   *string
	TTFTMS       *int64
}

// ConcurrencyProviderCount orders account choices without publishing a count.
type ConcurrencyProviderCount struct {
	Provider string
	Count    int64
}

func validateConcurrencyRange(provider string, fromMS, toMS int64) error {
	if provider == "" || len(provider) > 64 || fromMS < 0 || toMS <= fromMS {
		return storeErr(CodeInvalidInput, "invalid concurrency evidence query")
	}
	return nil
}

func concurrencyFloor(fromMS int64) int64 {
	if fromMS < concurrencyLookbackMS {
		return 0
	}
	return fromMS - concurrencyLookbackMS
}

// ReadConcurrencyEvidence returns one provider's attempts whose start lies in
// the inclusive [from-1h,to] index range. The extra hour is intentional: it
// lets a call that began just before the window be clipped instead of silently
// dropped, matching the fixed scan contract. A start older than that lookback
// remains an explicit known omission; recovered_at_ms is never substituted for
// a missing finish.
//
// The single read-only transaction keeps the row evidence on one SQLite
// snapshot while routing writers continue.
func (s *Store) ReadConcurrencyEvidence(ctx context.Context, provider string, fromMS, toMS int64) ([]ConcurrencyEvidenceAttempt, error) {
	out := []ConcurrencyEvidenceAttempt{}
	if err := validateConcurrencyRange(provider, fromMS, toMS); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, concurrencyEvidenceTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, storeErr(CodeSnapshotTimeout, "concurrency evidence read unavailable")
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT started_at_ms,finished_at_ms,status,output_tokens,usage_state,ttft_ms
		 FROM request_attempts
		 WHERE provider_id=? AND started_at_ms>=? AND started_at_ms<=?
		 ORDER BY started_at_ms ASC`,
		provider, concurrencyFloor(fromMS), toMS)
	if err != nil {
		return out, storeErr(CodeSchemaMalformed, "concurrency evidence read failed")
	}
	defer rows.Close()
	for rows.Next() {
		if len(out) >= concurrencyEvidenceMaxRows {
			return []ConcurrencyEvidenceAttempt{}, storeErr(CodeSchemaMalformed, "concurrency evidence exceeds its bound")
		}
		var row ConcurrencyEvidenceAttempt
		var finished, output, ttft sql.NullInt64
		var usage sql.NullString
		if err := rows.Scan(&row.StartedAtMS, &finished, &row.Status, &output, &usage, &ttft); err != nil {
			return []ConcurrencyEvidenceAttempt{}, storeErr(CodeSchemaMalformed, "concurrency evidence row invalid")
		}
		if finished.Valid {
			value := finished.Int64
			row.FinishedAtMS = &value
		}
		if output.Valid {
			value := output.Int64
			row.OutputTokens = &value
		}
		if ttft.Valid {
			value := ttft.Int64
			row.TTFTMS = &value
		}
		if usage.Valid {
			value := usage.String
			row.UsageState = &value
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return []ConcurrencyEvidenceAttempt{}, storeErr(CodeSchemaMalformed, "concurrency evidence read failed")
	}
	return out, nil
}

// ListConcurrencyProviders returns providers with at least one counted attempt
// whose clipped interval has nonzero overlap with [from,to). Counted here means
// the same row class the detail scan uses: not interrupted and with a real
// finished_at_ms. The floor stays inclusive so a call that began in the
// lookback hour but was still running inside the window remains selectable;
// a start at or after `to` can only clip to zero width and is not a call.
// Ordering is call-count descending then provider ascending, so equal-size
// accounts are deterministic.
func (s *Store) ListConcurrencyProviders(ctx context.Context, fromMS, toMS int64) ([]ConcurrencyProviderCount, error) {
	out := []ConcurrencyProviderCount{}
	if fromMS < 0 || toMS <= fromMS {
		return out, storeErr(CodeInvalidInput, "invalid concurrency evidence range")
	}
	ctx, cancel := context.WithTimeout(ctx, concurrencyEvidenceTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, storeErr(CodeSnapshotTimeout, "concurrency choices read unavailable")
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT provider_id,COUNT(*) FROM request_attempts
		 WHERE started_at_ms>=? AND started_at_ms<?
		   AND status<>'interrupted' AND finished_at_ms IS NOT NULL AND finished_at_ms>started_at_ms AND finished_at_ms>?
		 GROUP BY provider_id
		 ORDER BY COUNT(*) DESC,provider_id ASC`,
		concurrencyFloor(fromMS), toMS, fromMS)
	if err != nil {
		return out, storeErr(CodeSchemaMalformed, "concurrency choices read failed")
	}
	defer rows.Close()
	for rows.Next() {
		if len(out) >= concurrencyChoicesMaxRows {
			return []ConcurrencyProviderCount{}, storeErr(CodeSchemaMalformed, "concurrency choices exceed their bound")
		}
		var row ConcurrencyProviderCount
		if err := rows.Scan(&row.Provider, &row.Count); err != nil {
			return []ConcurrencyProviderCount{}, storeErr(CodeSchemaMalformed, "concurrency choices row invalid")
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return []ConcurrencyProviderCount{}, storeErr(CodeSchemaMalformed, "concurrency choices read failed")
	}
	return out, nil
}
