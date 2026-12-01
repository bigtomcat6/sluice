package store

import (
	"context"
	"database/sql"
)

// Retention policy (72h detail, 1000-day UTC facts): a terminal request is
// archived into its admission half-hour bucket and deleted only when its
// reliable terminal time and the end of that bucket are both at or before
// now-72h. Inflight or terminal rows without a reliable finish/recovery time
// are never deleted. Binding cleanup stays independently at 14 days.
const (
	bindingRetentionMS = int64(14 * 24 * 60 * 60 * 1000)
	retentionBatch     = 1_000
	// retentionWindowMS is a compatibility alias for tests and diagnostics;
	// request detail now follows the 72h usage window.
	retentionWindowMS = usageDetailRetentionMS
)

// RunRetention archives at most one batch of eligible terminal requests and
// deletes exactly those ids in the same transaction, then clears at most one
// batch of idle bindings. There is no terminal row cap and no identity pruning:
// a large recent history is retained as evidence, not silently dropped.
func (s *Store) RunRetention(ctx context.Context, nowMS int64) (int, error) {
	if nowMS < 0 {
		return 0, storeErr(CodeInvalidInput, "retention time invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()
	cutoff := nowMS - usageDetailRetentionMS
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id FROM request_records
		 WHERE status IN ('completed', 'failed', 'cancelled', 'interrupted')
		   AND COALESCE(finished_at_ms, recovered_at_ms) IS NOT NULL
		   AND COALESCE(finished_at_ms, recovered_at_ms) <= ?
		   AND ((started_at_ms/1800000)+1)*1800000 <= ?
		 ORDER BY COALESCE(finished_at_ms, recovered_at_ms) ASC, request_id ASC
		 LIMIT ?`, cutoff, cutoff, retentionBatch,
	)
	if err != nil {
		return 0, hotWriteError(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, hotWriteError(err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, hotWriteError(err)
	}
	archived, err := archiveUsageUTCBatch(ctx, tx, ids, nowMS)
	if err != nil {
		return 0, err
	}
	// A delete can remove a row the prefix already published. Register the bulk
	// fence before the DELETE so a concurrent warm or tick fails closed; only a
	// successful commit may then discard the prefix.
	var fence *snapshotUsageWriteFence
	if len(archived) > 0 {
		fence = s.beginSnapshotUsageBulk(ctx)
		defer fence.rollback()
	}
	for _, id := range archived {
		if _, err := tx.ExecContext(ctx, "DELETE FROM request_records WHERE request_id=?", id); err != nil {
			return 0, hotWriteError(err)
		}
	}
	n := int64(len(archived))

	b, err := deleteOldTurnBindings(ctx, tx, nowMS)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	fence.commit()
	return int(n + b), nil
}

// Inflight history is not perpetual binding activity, and has no cascading FK.
func deleteOldTurnBindings(ctx context.Context, tx *sql.Tx, nowMS int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM session_bindings WHERE rowid IN (SELECT rowid FROM session_bindings WHERE last_activity_at_ms < ? ORDER BY last_activity_at_ms,session_hash,endpoint_id LIMIT ?)`, nowMS-bindingRetentionMS, bindingCleanupBatch)
	if err != nil {
		return 0, hotWriteError(err)
	}
	n, err := res.RowsAffected()
	return n, hotWriteError(err)
}
