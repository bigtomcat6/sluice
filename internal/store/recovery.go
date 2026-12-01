package store

import "context"

// RecoverInterrupted marks every leftover inflight request as interrupted with
// an unknown downstream commit state and stamps recovered_at_ms.
//
// It never marks a leftover successful and never fabricates a finish time,
// dispatch, duration, TTFT or usage count/state. In the same
// transaction it conservatively MAX-advances activity at the frozen key, never
// changing the provider. Repeated recovery is
// idempotent because only `inflight` rows are selected, and there is no replay
// hook: the transaction mutates existing rows in place.
func (s *Store) RecoverInterrupted(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()

	recoveredAt := s.nowMS()
	if recoveredAt < 0 {
		return storeErr(CodeInvalidInput, "recovery time invalid")
	}
	if err := validateHotRows(ctx, tx, latestVersion()); err != nil {
		return err
	}

	// Recovery rewrites status/usage contribution in bulk, so a concurrent warm
	// must fail closed for the whole transaction: it can neither publish a
	// prefix nor let the tick merge one while these rows may still be
	// pre-commit. Registering before the first UPDATE closes that window, and
	// only a successful commit with actually affected rows discards the prefix.
	fence := s.beginSnapshotUsageBulk(ctx)
	defer fence.rollback()

	// MAX-advance surviving frozen keys only. Neither the row's provider nor
	// the current selection participates, and absent bindings stay absent.
	if _, err := tx.ExecContext(ctx,
		`UPDATE session_bindings SET last_activity_at_ms = MAX(last_activity_at_ms, ?)
		 WHERE EXISTS (
			SELECT 1 FROM request_records r
			WHERE r.status = 'inflight'
			  AND r.session_hash = session_bindings.session_hash
			  AND r.endpoint_id = session_bindings.endpoint_id
		 )`, recoveredAt,
	); err != nil {
		return hotWriteError(err)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE request_records
		 SET status = 'interrupted', downstream_commit_state = 'unknown', recovered_at_ms = ?
		 WHERE status = 'inflight'`, recoveredAt,
	)
	if err != nil {
		return hotWriteError(err)
	}
	recovered, err := res.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	attempts, err := tx.ExecContext(ctx, "UPDATE request_attempts SET status='interrupted',downstream_commit_state='unknown',recovered_at_ms=? WHERE status='inflight'", recoveredAt)
	if err != nil {
		return hotWriteError(err)
	}
	recoveredAttempts, err := attempts.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	if recoveredAttempts > 0 {
		// Recovery is a terminal transition like a normal finish: a stamped
		// attempt whose interval was already closed gets its single contribution
		// in this transaction. Rows without a stamp stay unclassified.
		if err := attachRecoveredQuotaUsageTx(ctx, tx, recoveredAt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	// An attempt row can be the only change (a terminal parent may still have
	// an inflight attempt), so its count alone must invalidate.
	if recovered > 0 || recoveredAttempts > 0 {
		fence.commit()
	}
	return nil
}
