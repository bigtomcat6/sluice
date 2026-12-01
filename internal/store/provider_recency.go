package store

import (
	"context"
	"database/sql"
)

// maxProviderRecencyRows is the fixed response item bound from the routing
// policy contract. The read fetches one extra row only to report truncation.
const maxProviderRecencyRows = 4096

// ProviderRecencyRow is one completed model/provider pair and its most recent
// completed attempt start time.
type ProviderRecencyRow struct {
	Model, Provider string
	LastUsedMS      int64
}

// ProviderRecency reads completed usage recency in one read-only transaction.
// "Used" is a completed attempt's MAX(started_at_ms), unioned with completed
// legacy parent rows that have no attempt record. Failed attempts and parents
// with attempts are never counted. oldestMS is the earliest retained request
// record (including non-completed rows), or nil when the store has none.
func (s *Store) ProviderRecency(ctx context.Context, limit int) (rows []ProviderRecencyRow, oldestMS *int64, truncated bool, err error) {
	if limit < 1 || limit > maxProviderRecencyRows {
		return nil, nil, false, storeErr(CodeInvalidInput, "provider recency limit invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read unavailable")
	}
	defer tx.Rollback()
	const query = `WITH recency(model_id,provider_id,started_at_ms) AS (
		SELECT a.model_id,a.provider_id,a.started_at_ms FROM request_attempts a WHERE a.status='completed'
		UNION ALL
		SELECT p.model_id,p.provider_id,p.started_at_ms FROM request_records p
		WHERE p.status='completed' AND p.attempt_count=0 AND p.failover_state='none'
		  AND NOT EXISTS(SELECT 1 FROM request_attempts a WHERE a.request_id=p.request_id)
	)
	SELECT model_id,provider_id,MAX(started_at_ms) AS last_used_ms
	FROM recency GROUP BY model_id,provider_id
	ORDER BY last_used_ms DESC,model_id ASC,provider_id ASC LIMIT ?`
	result, err := tx.QueryContext(ctx, query, limit+1)
	if err != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read unavailable")
	}
	defer result.Close()
	rows = make([]ProviderRecencyRow, 0, limit)
	for result.Next() {
		var row ProviderRecencyRow
		if err := result.Scan(&row.Model, &row.Provider, &row.LastUsedMS); err != nil {
			return nil, nil, false, storeErr(CodeSchemaMalformed, "provider recency metadata unreadable")
		}
		if len(rows) == limit {
			truncated = true
			break
		}
		rows = append(rows, row)
	}
	if err := result.Err(); err != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read unavailable")
	}
	var oldest sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT MIN(started_at_ms) FROM request_records").Scan(&oldest); err != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read unavailable")
	}
	if ctx.Err() != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read exceeded its bound")
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, false, storeErr(CodeSnapshotTimeout, "provider recency read unavailable")
	}
	if oldest.Valid {
		value := oldest.Int64
		oldestMS = &value
	}
	return rows, oldestMS, truncated, nil
}
