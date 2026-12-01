package store

import (
	"context"
	"database/sql"
)

// usageVolumeMaxDays bounds one measurement to the widest distinct active
// date set the cache scheduler can request: a 1002-day custom selection plus
// the fourteen foreground days outside it.
const usageVolumeMaxDays = usageMaxDayBuckets + 14

// UsageCacheVolume reports how many source rows BuildUsageDay scans for each
// requested local date: detail parent and attempt rows in [day,next local
// midnight), plus archived group and unit rows whose half-hour bucket
// intersects the same interval. A requested date with no evidence is present
// with a zero count. The read is a single read-only snapshot on the isolated
// measurement connection, so it can never occupy a slot the snapshot or usage
// readers depend on. It writes nothing and never substitutes a cached value.
//
// nowMS is accepted for symmetry with BuildUsageDay. The day bounds and the
// same visible source rows, not an independently invented age cutoff, decide
// what is counted, so progress always follows the actual cache build.
func (s *Store) UsageCacheVolume(ctx context.Context, timezone string, days []string, nowMS int64) (map[string]int64, error) {
	if len(days) == 0 {
		return map[string]int64{}, nil
	}
	// Resolve every boundary before touching the read pool so an invalid date
	// never leaves a partially measured map behind. Duplicate dates collapse;
	// the map identity is the local calendar date.
	type dayRange struct {
		day      string
		from, to int64
	}
	ranges := make([]dayRange, 0, len(days))
	out := make(map[string]int64, len(days))
	for _, day := range days {
		if _, ok := out[day]; ok {
			continue
		}
		from, to, err := usageDayBounds(day, timezone)
		if err != nil {
			return nil, err
		}
		out[day] = 0
		ranges = append(ranges, dayRange{day: day, from: from, to: to})
	}
	if len(ranges) > usageVolumeMaxDays {
		return nil, storeErr(CodeInvalidInput, "usage volume day count invalid")
	}
	if s.measureDB == nil {
		return nil, storeErr(CodeOpenFailed, "store has no measurement pool")
	}
	ctx, cancel := context.WithTimeout(ctx, usageSummaryReadTimeout)
	defer cancel()
	tx, err := s.measureDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, usageReadFailure("usage volume unavailable")
	}
	defer tx.Rollback()
	// The three subqueries mirror BuildUsageDay: detail parents in the local
	// day, every attempt joined to such a parent, and archive groups/units
	// whose bucket intersects the day exactly as readUsageFactsMatching does.
	const countSQL = `SELECT
		(SELECT COUNT(*) FROM request_records p WHERE p.started_at_ms>=? AND p.started_at_ms<?)
		+ (SELECT COUNT(*) FROM request_records p JOIN request_attempts a ON a.request_id=p.request_id
		   WHERE p.started_at_ms>=? AND p.started_at_ms<?)
		+ (SELECT COUNT(*) FROM usage_utc_groups g WHERE g.bucket_start_ms>=? AND g.bucket_start_ms<?)
		+ (SELECT COUNT(*) FROM usage_utc_units u WHERE u.bucket_start_ms>=? AND u.bucket_start_ms<?)`
	for _, span := range ranges {
		if ctx.Err() != nil {
			return nil, usageReadFailure("usage volume read budget exceeded")
		}
		// Archive reads start at the half-hour bucket containing the local
		// midnight, exactly like readUsageFactsMatching.
		bucket := span.from / usageFactBucketMS * usageFactBucketMS
		var units int64
		if err := tx.QueryRowContext(ctx, countSQL,
			span.from, span.to, span.from, span.to, bucket, span.to, bucket, span.to).Scan(&units); err != nil {
			return nil, usageReadFailure("usage volume unavailable")
		}
		if units < 0 {
			return nil, storeErr(CodeSchemaMalformed, "usage volume invalid")
		}
		out[span.day] = units
	}
	if ctx.Err() != nil {
		return nil, usageReadFailure("usage volume read budget exceeded")
	}
	if err := tx.Commit(); err != nil {
		return nil, usageReadFailure("usage volume unavailable")
	}
	return out, nil
}
