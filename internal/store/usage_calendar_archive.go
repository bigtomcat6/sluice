package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

const calendarCounterColumns = "input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown"

func (t calendarTokenTotals) values() []any {
	return []any{t.input.sum, t.input.known, t.input.candidate, t.input.unknown, t.input.overflow, t.output.sum, t.output.known, t.output.candidate, t.output.unknown, t.output.overflow, t.bothKnown, t.tokensUnknown}
}
func (t *calendarTokenTotals) dest() []any {
	return []any{&t.input.sum, &t.input.known, &t.input.candidate, &t.input.unknown, &t.input.overflow, &t.output.sum, &t.output.known, &t.output.candidate, &t.output.unknown, &t.output.overflow, &t.bothKnown, &t.tokensUnknown}
}
func calendarAssignments() string {
	var out []string
	for _, c := range strings.Split(calendarCounterColumns, ",") {
		out = append(out, c+"=excluded."+c)
	}
	return strings.Join(out, ",")
}
func calendarCutoff(day string) string {
	at, _ := time.Parse(time.DateOnly, day)
	return at.AddDate(0, 0, 1-CalendarRetentionDays).Format(time.DateOnly)
}
func calendarHighWater(ctx context.Context, tx *sql.Tx, nowMS int64) (string, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE usage_calendar_meta SET high_water_date=MAX(high_water_date,?)", calendarDate(nowMS)); err != nil {
		return "", hotWriteError(err)
	}
	var day string
	err := tx.QueryRowContext(ctx, "SELECT high_water_date FROM usage_calendar_meta WHERE singleton=1").Scan(&day)
	return day, hotWriteError(err)
}
func archiveUsageCalendarBatch(ctx context.Context, tx *sql.Tx, ids []string, nowMS int64) error {
	high, err := calendarHighWater(ctx, tx, nowMS)
	if err != nil {
		return err
	}
	cutoff := calendarCutoff(high)
	for _, id := range ids {
		p, err := scanTurnRequest(tx.QueryRowContext(ctx, "SELECT "+hotProjection("request_records")+" FROM request_records WHERE request_id=?", id))
		if err != nil {
			return err
		}
		var storedDay sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT date FROM usage_calendar_request_days WHERE request_id=?", id).Scan(&storedDay); err != nil {
			return hotWriteError(err)
		}
		if !storedDay.Valid {
			continue
		}
		day := storedDay.String
		if day < cutoff || day > high {
			continue
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+hotProjection("request_attempts")+" FROM request_attempts WHERE request_id=? ORDER BY attempt_no", id)
		if err != nil {
			return hotWriteError(err)
		}
		var attempts []AttemptRecord
		for rows.Next() {
			a, err := scanAttempt(rows)
			if err != nil {
				rows.Close()
				return err
			}
			attempts = append(attempts, a)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return hotWriteError(err)
		}
		scope := usageReadScope{provider: UsageSelector{Mode: "all"}, model: UsageSelector{Mode: "all"}}
		units, _, err := scope.resolveParent(p, attempts)
		if err != nil {
			return err
		}
		var tokens calendarTokenTotals
		tokens.add(units)
		if err := calendarAddDay(ctx, tx, day, tokens); err != nil {
			return err
		}
		pairs := make([][2]*string, 0, len(units))
		for _, u := range units {
			pairs = append(pairs, [2]*string{u.View.Provider, u.View.Model})
		}
		signature, _ := json.Marshal(pairs)
		identity, _ := json.Marshal([]any{p.EndpointID, p.Status, p.ErrorCode, p.SessionHash, pairs})
		key := sha256.Sum256(identity)
		var count int64
		var stored, storedEndpoint, storedStatus, storedSession string
		var storedError sql.NullString
		err = tx.QueryRowContext(ctx, "SELECT logical_requests,unit_signature,endpoint_id,status,session_hash,error_code FROM usage_calendar_groups WHERE date=? AND fingerprint=?", day, key[:]).Scan(&count, &stored, &storedEndpoint, &storedStatus, &storedSession, &storedError)
		if err != nil && err != sql.ErrNoRows {
			return hotWriteError(err)
		}
		if err == nil && (stored != string(signature) || storedEndpoint != p.EndpointID || storedStatus != p.Status || storedSession != p.SessionHash || (storedError.Valid != (p.ErrorCode != nil)) || (p.ErrorCode != nil && storedError.String != *p.ErrorCode)) {
			return storeErr(CodeSchemaMalformed, "calendar group identity conflict")
		}
		usageAddCount(&count, 1)
		_, err = tx.ExecContext(ctx, `INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(date,fingerprint) DO UPDATE SET logical_requests=excluded.logical_requests`, day, key[:], p.EndpointID, p.Status, p.ErrorCode, p.SessionHash, string(signature), count)
		if err != nil {
			return hotWriteError(err)
		}
		for i, u := range units {
			var total, delta calendarTokenTotals
			var storedProvider, storedModel sql.NullString
			delta.add([]usageUnit{u})
			err := tx.QueryRowContext(ctx, "SELECT provider_id,model_id,"+calendarCounterColumns+" FROM usage_calendar_units WHERE date=? AND fingerprint=? AND ordinal=?", day, key[:], i).Scan(append([]any{&storedProvider, &storedModel}, total.dest()...)...)
			if err != nil && err != sql.ErrNoRows {
				return hotWriteError(err)
			}
			if err == nil && (storedProvider.Valid != (u.View.Provider != nil) || storedModel.Valid != (u.View.Model != nil) || (u.View.Provider != nil && storedProvider.String != *u.View.Provider) || (u.View.Model != nil && storedModel.String != *u.View.Model)) {
				return storeErr(CodeSchemaMalformed, "calendar unit identity conflict")
			}
			total.merge(delta)
			args := append([]any{day, key[:], i, u.View.Provider, u.View.Model}, total.values()...)
			_, err = tx.ExecContext(ctx, "INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,"+calendarCounterColumns+") VALUES("+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+") ON CONFLICT(date,fingerprint,ordinal) DO UPDATE SET "+calendarAssignments(), args...)
			if err != nil {
				return hotWriteError(err)
			}
		}
	}
	var groups int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_calendar_groups").Scan(&groups); err != nil {
		return hotWriteError(err)
	}
	if groups > CalendarMaxFilterGroups {
		if _, err := pruneCalendarGroups(ctx, tx, "1=1", nil, groups-CalendarMaxFilterGroups, true); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM usage_calendar_days WHERE date<?", cutoff)
	return hotWriteError(err)
}
func calendarAddDay(ctx context.Context, tx *sql.Tx, day string, delta calendarTokenTotals) error {
	var n int64
	var total calendarTokenTotals
	err := tx.QueryRowContext(ctx, "SELECT logical_requests,"+calendarCounterColumns+" FROM usage_calendar_days WHERE date=?", day).Scan(append([]any{&n}, total.dest()...)...)
	if err != nil && err != sql.ErrNoRows {
		return hotWriteError(err)
	}
	usageAddCount(&n, 1)
	total.merge(delta)
	args := append([]any{day, n, 0}, total.values()...)
	_, err = tx.ExecContext(ctx, "INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,"+calendarCounterColumns+") VALUES("+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+") ON CONFLICT(date) DO UPDATE SET logical_requests=excluded.logical_requests,"+calendarAssignments(), args...)
	return hotWriteError(err)
}
func pruneCalendarGroups(ctx context.Context, tx *sql.Tx, predicate string, args []any, limit int, mark bool) (int, error) {
	args = append(args, limit)
	rows, err := tx.QueryContext(ctx, "SELECT date,fingerprint FROM usage_calendar_groups WHERE "+predicate+" ORDER BY date,fingerprint LIMIT ?", args...)
	if err != nil {
		return 0, hotWriteError(err)
	}
	type key struct {
		day  string
		hash []byte
	}
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.day, &k.hash); err != nil {
			rows.Close()
			return 0, hotWriteError(err)
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, hotWriteError(err)
	}
	for _, k := range keys {
		if mark {
			if _, err := tx.ExecContext(ctx, "UPDATE usage_calendar_days SET filtered_pruned=1 WHERE date=?", k.day); err != nil {
				return 0, hotWriteError(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM usage_calendar_groups WHERE date=? AND fingerprint=?", k.day, k.hash); err != nil {
			return 0, hotWriteError(err)
		}
	}
	return len(keys), nil
}
func (s *Store) RunUsageCalendarRetention(ctx context.Context, nowMS int64) (int, error) {
	if nowMS < 0 {
		return 0, storeErr(CodeInvalidInput, "calendar retention time invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, hotWriteError(err)
	}
	defer tx.Rollback()
	high, err := calendarHighWater(ctx, tx, nowMS)
	if err != nil {
		return 0, err
	}
	cutoff := calendarCutoff(high)
	n, err := pruneCalendarGroups(ctx, tx, "date<?", []any{cutoff}, 1000, false)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM usage_calendar_days WHERE date<?", cutoff)
	if err != nil {
		return 0, hotWriteError(err)
	}
	days, err := res.RowsAffected()
	if err != nil {
		return 0, hotWriteError(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, hotWriteError(err)
	}
	return n + int(days), nil
}
