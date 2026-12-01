package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
)

// UsageStorageBudgetBytes is the soft budget for the metadata database. It is
// not a hard write limit: complete 72h detail, 1000-day facts and every filter
// identity take priority, and the API reports over_budget instead of deleting
// evidence or truncating the database.
const UsageStorageBudgetBytes = int64(1 << 30)

type UsageStorageStatus struct {
	BudgetBytes int64
	UsedBytes   *int64
	State       string
}

// UsageStorage measures the current file length of the DB, WAL and SHM. Missing
// sidecars count as zero; any other stat failure makes the usage unavailable
// rather than a misleading smaller number.
func (s *Store) UsageStorage() UsageStorageStatus {
	out := UsageStorageStatus{BudgetBytes: UsageStorageBudgetBytes, State: "unavailable"}
	if s.path == "" {
		return out
	}
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(s.path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return out
		}
		if !info.Mode().IsRegular() || info.Size() < 0 {
			return out
		}
		total += info.Size()
	}
	used := total
	out.UsedBytes = &used
	if used <= UsageStorageBudgetBytes {
		out.State = "within_budget"
	} else {
		out.State = "over_budget"
	}
	return out
}

// usageStorageBreakdownSQL aggregates dbstat per owning usage table. The
// sqlite_schema CROSS JOIN keeps sqlite_schema outermost and pushes the
// name=? constraint into dbstat, so only the four owners' tables and indexes
// (including autoindexes) are scanned instead of every btree in the file.
// aggregate=TRUE is deliberately not used: it walks a whole btree inside one
// SQLite step, so a cancelled read could not release the measurement snapshot
// until that btree completed. Per-page rows let the VDBE loop observe
// interruption between pages. The tbl_name IN list is the complete attribution
// scope; every other page stays in the caller's unknown remainder.
const usageStorageBreakdownSQL = `SELECT sc.tbl_name, sum(d.pgsize)
		 FROM sqlite_schema sc
		 CROSS JOIN dbstat d
		 WHERE d.name = sc.name
		   AND sc.type IN ('table','index')
		   AND sc.tbl_name IN ('request_records','request_attempts','usage_utc_groups','usage_utc_units')
		 GROUP BY sc.tbl_name`

// UsageStorageBreakdown attributes the database pages allocated to live
// request detail (request_records/request_attempts and their indexes) to
// recentBytes and the durable UTC archive (usage_utc_groups/usage_utc_units and
// their indexes) to compressedBytes. The returned remainder is unknownBytes:
// WAL and SHM, freelist pages, schema/cache/other tables, and any page that
// dbstat cannot attribute. The caller's usedBytes stays authoritative, so all
// three parts always sum exactly to it.
//
// The measurement is one bounded read-only snapshot over dbstat on the isolated
// measurement connection when the SQLite build supports it. An unsupported
// dbstat, a failed read, or an attribution that exceeds the measured total
// returns ok=false with no breakdown; this read never fails a status request,
// never fabricates zero bytes, and never occupies a normal reader's pool slot.
func (s *Store) UsageStorageBreakdown(ctx context.Context, usedBytes int64) (recentBytes, compressedBytes, unknownBytes int64, ok bool) {
	if usedBytes < 0 || s.measureDB == nil {
		return 0, 0, 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.measureDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, 0, false
	}
	defer tx.Rollback()
	// dbstat names every btree (table, index, autoindex), including overflow
	// pages. Join through sqlite_schema so an autoindex is attributed to the
	// table that owns it; only the four usage owners are scanned, and every
	// other page stays unattributed in the unknown remainder. Rows are per
	// page, so cancellation is observed between steps and the measurement
	// transaction is released promptly.
	rows, err := tx.QueryContext(ctx, usageStorageBreakdownSQL)
	if err != nil {
		return 0, 0, 0, false
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		var bytes int64
		if err := rows.Scan(&table, &bytes); err != nil {
			return 0, 0, 0, false
		}
		switch table {
		case "request_records", "request_attempts":
			recentBytes += bytes
		case "usage_utc_groups", "usage_utc_units":
			compressedBytes += bytes
		}
	}
	if rows.Err() != nil || ctx.Err() != nil {
		return 0, 0, 0, false
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, false
	}
	if recentBytes < 0 || compressedBytes < 0 || recentBytes+compressedBytes > usedBytes {
		return 0, 0, 0, false
	}
	unknownBytes = usedBytes - recentBytes - compressedBytes
	return recentBytes, compressedBytes, unknownBytes, true
}

// CheckpointUsageWAL performs one bounded passive checkpoint. It never waits
// for readers indefinitely and never truncates or vacuums the database; busy
// is reported to the caller instead of being treated as data loss.
func (s *Store) CheckpointUsageWAL(ctx context.Context) error {
	if s.db == nil {
		return storeErr(CodeInvalidInput, "store unavailable")
	}
	var busy, logFrames, checkpointed int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return hotWriteError(err)
	}
	return nil
}
