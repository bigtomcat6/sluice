package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"sort"
)

// UsageHistoryRetentionDays is the durable UTC fact window, measured in
// elapsed 24-hour days rather than local calendar dates.
const UsageHistoryRetentionDays = 1000

const usageHistoryRetentionMS = int64(UsageHistoryRetentionDays * 24 * 60 * 60 * 1000)

// bumpUsageSourceRevision increments one UTC bucket's monotonic revision. Rows
// are never deleted: an empty bucket that later receives data, or a fact that
// expires, must not reset the version and let an old cache match again.
func bumpUsageSourceRevision(ctx context.Context, tx *sql.Tx, bucket int64) error {
	if bucket < 0 || bucket%usageFactBucketMS != 0 {
		return storeErr(CodeSchemaMalformed, "usage bucket invalid")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO usage_source_versions(bucket_start_ms,revision) VALUES(?,1)
		 ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1`, bucket)
	return hotWriteError(err)
}

type usageFactIdentity struct {
	EndpointID  string      `json:"endpoint_id"`
	Status      string      `json:"status"`
	ErrorCode   *string     `json:"error_code"`
	SessionHash string      `json:"session_hash"`
	Units       [][]*string `json:"units"`
}

func usageFactFingerprint(p TurnRequestRecord, units []usageUnit) ([]byte, string, error) {
	pairs := make([][]*string, 0, len(units))
	for _, unit := range units {
		pairs = append(pairs, []*string{unit.View.Provider, unit.View.Model})
	}
	signature, err := json.Marshal(pairs)
	if err != nil {
		return nil, "", storeErr(CodeSchemaMalformed, "usage unit signature invalid")
	}
	identity, err := json.Marshal(usageFactIdentity{
		EndpointID: p.EndpointID, Status: p.Status, ErrorCode: p.ErrorCode,
		SessionHash: p.SessionHash, Units: pairs,
	})
	if err != nil {
		return nil, "", storeErr(CodeSchemaMalformed, "usage group identity invalid")
	}
	sum := sha256.Sum256(identity)
	return sum[:], string(signature), nil
}

// archiveUsageUTCBatch folds every request's complete base contribution into
// the UTC half-hour bucket containing its admission time. The caller deletes
// the same request ids in the same transaction; a failure leaves both the facts
// and the detail untouched, so a rerun cannot duplicate a request.
func archiveUsageUTCBatch(ctx context.Context, tx *sql.Tx, ids []string, nowMS int64) ([]string, error) {
	revisions := map[int64]bool{}
	var archived []string
	for _, id := range ids {
		p, err := scanTurnRequest(tx.QueryRowContext(ctx, "SELECT "+hotProjection("request_records")+" FROM request_records WHERE request_id=?", id))
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+hotProjection("request_attempts")+" FROM request_attempts WHERE request_id=? ORDER BY attempt_no", id)
		if err != nil {
			return nil, hotWriteError(err)
		}
		var attempts []AttemptRecord
		for rows.Next() {
			a, err := scanAttempt(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			attempts = append(attempts, a)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, hotWriteError(err)
		}
		all, _, err := (usageReadScope{provider: UsageSelector{Mode: "all"}, model: UsageSelector{Mode: "all"}}).resolveParent(p, attempts)
		if err != nil {
			// Malformed legacy attempt metadata has no reliable archive
			// contribution. Keep the detail instead of deleting unaccounted
			// evidence; a maintenance rerun will retry it.
			continue
		}
		entry, err := usageFactEntriesFromParent(p, all, all)
		if err != nil {
			continue
		}
		bucket := usageFactBucketStart(p.StartedAtMS)
		if err := mergeUsageFactGroup(ctx, tx, bucket, entry); err != nil {
			return nil, err
		}
		revisions[bucket] = true
		archived = append(archived, id)
	}
	for bucket := range revisions {
		if err := bumpUsageSourceRevision(ctx, tx, bucket); err != nil {
			return nil, err
		}
	}
	if err := advanceUsageUTCHighWater(ctx, tx, nowMS); err != nil {
		return nil, err
	}
	return archived, nil
}

func mergeUsageFactGroup(ctx context.Context, tx *sql.Tx, bucket int64, entry usageFactEntry) error {
	fingerprint, signature, err := usageFactFingerprint(TurnRequestRecord{
		EndpointID: entry.EndpointID, Status: entry.Status, ErrorCode: entry.ErrorCode, SessionHash: entry.SessionHash,
	}, usageUnitsFromFactUnits(entry.Units))
	if err != nil {
		return err
	}
	parentRaw, err := json.Marshal(entry.Parent)
	if err != nil {
		return storeErr(CodeSchemaMalformed, "usage parent stats invalid")
	}
	var storedParent, storedSignature, storedEndpoint, storedStatus, storedSession string
	var storedError sql.NullString
	err = tx.QueryRowContext(ctx,
		"SELECT parent_stats,unit_signature,endpoint_id,status,session_hash,error_code FROM usage_utc_groups WHERE bucket_start_ms=? AND fingerprint=?",
		bucket, fingerprint,
	).Scan(&storedParent, &storedSignature, &storedEndpoint, &storedStatus, &storedSession, &storedError)
	if err != nil && err != sql.ErrNoRows {
		return hotWriteError(err)
	}
	if err == nil {
		if storedSignature != signature || storedEndpoint != entry.EndpointID || storedStatus != entry.Status || storedSession != entry.SessionHash ||
			(storedError.Valid != (entry.ErrorCode != nil)) || (entry.ErrorCode != nil && storedError.String != *entry.ErrorCode) {
			return storeErr(CodeSchemaMalformed, "usage UTC group identity conflict")
		}
		parent, err := decodeUsageParentFact(storedParent)
		if err != nil {
			return err
		}
		usageParentFactMerge(&parent, entry.Parent)
		parentRaw, err = json.Marshal(parent)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "usage parent stats invalid")
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO usage_utc_groups(bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats)
		 VALUES(?,?,?,?,?,?,?,?)
		 ON CONFLICT(bucket_start_ms,fingerprint) DO UPDATE SET parent_stats=excluded.parent_stats`,
		bucket, fingerprint, entry.EndpointID, entry.Status, entry.ErrorCode, entry.SessionHash, signature, string(parentRaw),
	); err != nil {
		return hotWriteError(err)
	}
	for ordinal, unit := range entry.Units {
		raw, err := json.Marshal(unit.Fact)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "usage unit stats invalid")
		}
		var storedProvider, storedModel sql.NullString
		var storedUnit string
		err = tx.QueryRowContext(ctx,
			"SELECT provider_id,model_id,unit_stats FROM usage_utc_units WHERE bucket_start_ms=? AND fingerprint=? AND ordinal=?",
			bucket, fingerprint, ordinal,
		).Scan(&storedProvider, &storedModel, &storedUnit)
		if err != nil && err != sql.ErrNoRows {
			return hotWriteError(err)
		}
		if err == nil {
			if storedProvider.Valid != (unit.Provider != nil) || storedModel.Valid != (unit.Model != nil) ||
				(unit.Provider != nil && storedProvider.String != *unit.Provider) || (unit.Model != nil && storedModel.String != *unit.Model) {
				return storeErr(CodeSchemaMalformed, "usage UTC unit identity conflict")
			}
			fact, err := decodeUsageUnitFact(storedUnit)
			if err != nil {
				return err
			}
			usageUnitFactMerge(&fact, unit.Fact)
			raw, err = json.Marshal(fact)
			if err != nil {
				return storeErr(CodeSchemaMalformed, "usage unit stats invalid")
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO usage_utc_units(bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats)
			 VALUES(?,?,?,?,?,?)
			 ON CONFLICT(bucket_start_ms,fingerprint,ordinal) DO UPDATE SET unit_stats=excluded.unit_stats`,
			bucket, fingerprint, ordinal, unit.Provider, unit.Model, string(raw),
		); err != nil {
			return hotWriteError(err)
		}
	}
	return nil
}

func usageUnitsFromFactUnits(units []usageFactUnit) []usageUnit {
	out := make([]usageUnit, len(units))
	for i, unit := range units {
		out[i] = usageUnit{View: UsageUnitView{Provider: unit.Provider, Model: unit.Model}}
	}
	return out
}

func advanceUsageUTCHighWater(ctx context.Context, tx *sql.Tx, nowMS int64) error {
	if nowMS < 0 {
		return storeErr(CodeInvalidInput, "usage UTC time invalid")
	}
	_, err := tx.ExecContext(ctx, "UPDATE usage_utc_meta SET high_water_ms=MAX(high_water_ms,?)", nowMS)
	return hotWriteError(err)
}

// RunUsageUTCRetention expires facts and derived days outside the 1000-day UTC
// window. The revision bump keeps a late cache from resurfacing an expired
// bucket; facts themselves are the only durable history and are never pruned by
// filter cardinality.
func (s *Store) RunUsageUTCRetention(ctx context.Context, nowMS int64) (int, error) {
	if nowMS < 0 {
		return 0, storeErr(CodeInvalidInput, "usage UTC retention time invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()
	cutoff := nowMS - usageHistoryRetentionMS
	rows, err := tx.QueryContext(ctx,
		"SELECT DISTINCT bucket_start_ms FROM usage_utc_groups WHERE bucket_start_ms<? ORDER BY bucket_start_ms LIMIT 512", cutoff)
	if err != nil {
		return 0, hotWriteError(err)
	}
	var buckets []int64
	for rows.Next() {
		var bucket int64
		if err := rows.Scan(&bucket); err != nil {
			rows.Close()
			return 0, hotWriteError(err)
		}
		buckets = append(buckets, bucket)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, hotWriteError(err)
	}
	removed := 0
	for _, bucket := range buckets {
		res, err := tx.ExecContext(ctx, "DELETE FROM usage_utc_groups WHERE bucket_start_ms=?", bucket)
		if err != nil {
			return 0, hotWriteError(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, hotWriteError(err)
		}
		removed += int(n)
		if err := bumpUsageSourceRevision(ctx, tx, bucket); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM usage_day_cache WHERE utc_to_ms<=?", cutoff); err != nil {
		return 0, hotWriteError(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE usage_utc_meta SET high_water_ms=MAX(high_water_ms,?)", nowMS); err != nil {
		return 0, hotWriteError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	return removed, nil
}

// usageSourceRevisionSet reads the complete revision vector for every UTC
// bucket that intersects [from,to), including buckets that have never had data.
// A missing row is the stable zero; the key is still part of the vector so a
// later first insert invalidates the day.
func usageSourceRevisionSet(ctx context.Context, q schemaQueryer, from, to int64) (map[string]int64, error) {
	out := map[string]int64{}
	if to <= from {
		return out, nil
	}
	start := from / usageFactBucketMS * usageFactBucketMS
	for bucket := start; bucket < to; bucket += usageFactBucketMS {
		out[formatInt64(bucket)] = 0
	}
	rows, err := q.QueryContext(ctx,
		"SELECT bucket_start_ms,revision FROM usage_source_versions WHERE bucket_start_ms>=? AND bucket_start_ms<?", start, to)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var bucket, revision int64
		if err := rows.Scan(&bucket, &revision); err != nil {
			return nil, hotWriteError(err)
		}
		out[formatInt64(bucket)] = revision
	}
	return out, hotWriteError(rows.Err())
}

func formatInt64(v int64) string {
	// strconv.AppendInt would needlessly allocate through a package import in
	// several hot call sites; the values are non-negative bucket starts.
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func sortedRevisionKeys(versions map[string]int64) []string {
	keys := make([]string, 0, len(versions))
	for key := range versions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
