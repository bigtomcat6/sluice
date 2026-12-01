package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

var calendarColumns = map[string][]columnSpec{
	"usage_calendar_meta": {
		{name: "singleton", declType: "INTEGER", notNull: true, pk: 1},
		{name: "enabled_date", declType: "TEXT", notNull: true, pk: 0},
		{name: "high_water_date", declType: "TEXT", notNull: true, pk: 0},
	},
	"usage_calendar_request_days": {
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "date", declType: "TEXT", notNull: false, pk: 0},
	},
	"usage_calendar_days": {
		{name: "date", declType: "TEXT", notNull: true, pk: 1},
		{name: "logical_requests", declType: "INTEGER", notNull: true, pk: 0},
		{name: "filtered_pruned", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_sum", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_candidate", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_unknown", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_overflow", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_sum", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_candidate", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_unknown", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_overflow", declType: "INTEGER", notNull: true, pk: 0},
		{name: "both_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "tokens_unknown", declType: "INTEGER", notNull: true, pk: 0},
	},
	"usage_calendar_groups": {
		{name: "date", declType: "TEXT", notNull: true, pk: 1},
		{name: "fingerprint", declType: "BLOB", notNull: true, pk: 2},
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 0},
		{name: "status", declType: "TEXT", notNull: true, pk: 0},
		{name: "error_code", declType: "TEXT", notNull: false, pk: 0},
		{name: "session_hash", declType: "TEXT", notNull: true, pk: 0},
		{name: "unit_signature", declType: "TEXT", notNull: true, pk: 0},
		{name: "logical_requests", declType: "INTEGER", notNull: true, pk: 0},
	},
	"usage_calendar_units": {
		{name: "date", declType: "TEXT", notNull: true, pk: 1},
		{name: "fingerprint", declType: "BLOB", notNull: true, pk: 2},
		{name: "ordinal", declType: "INTEGER", notNull: true, pk: 3},
		{name: "provider_id", declType: "TEXT", notNull: false, pk: 0},
		{name: "model_id", declType: "TEXT", notNull: false, pk: 0},
		{name: "input_sum", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_candidate", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_unknown", declType: "INTEGER", notNull: true, pk: 0},
		{name: "input_overflow", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_sum", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_candidate", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_unknown", declType: "INTEGER", notNull: true, pk: 0},
		{name: "output_overflow", declType: "INTEGER", notNull: true, pk: 0},
		{name: "both_known", declType: "INTEGER", notNull: true, pk: 0},
		{name: "tokens_unknown", declType: "INTEGER", notNull: true, pk: 0},
	},
}
var expectedColumnsV7 = func() map[string][]columnSpec {
	out := map[string][]columnSpec{}
	for k, v := range expectedColumnsV6 {
		out[k] = v
	}
	for k, v := range calendarColumns {
		out[k] = v
	}
	return out
}()
var expectedIndexesV7 = func() map[string]indexSpec {
	out := map[string]indexSpec{}
	for k, v := range expectedIndexesV6 {
		out[k] = v
	}
	out["idx_usage_calendar_request_date"] = indexSpec{table: "usage_calendar_request_days", columns: []indexColumnSpec{{name: "date", coll: "BINARY"}, {name: "request_id", coll: "BINARY"}}}
	return out
}()

func calendarDate(at int64) string { return time.UnixMilli(at).In(time.Local).Format(time.DateOnly) }
func validCalendarDate(day string) bool {
	at, err := time.Parse(time.DateOnly, day)
	return err == nil && at.Format(time.DateOnly) == day
}
func insertCalendarRequestDate(ctx context.Context, tx *sql.Tx, id string, at int64) error {
	var day any = calendarDate(at)
	// An unrepresentable historical clock remains unknown telemetry; admission
	// must retain its existing behavior rather than invent a calendar date.
	if !validCalendarDate(day.(string)) {
		day = nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)", id, day)
	return hotWriteError(err)
}
func (s *Store) backfillUsageCalendar(ctx context.Context, tx *sql.Tx) error {
	day := calendarDate(s.nowMS())
	if _, err := tx.ExecContext(ctx, "INSERT INTO usage_calendar_meta VALUES(1,?,?)", day, day); err != nil {
		return err
	}
	after := ""
	for {
		rows, err := tx.QueryContext(ctx, "SELECT request_id,started_at_ms FROM request_records WHERE request_id>? ORDER BY request_id LIMIT 1000", after)
		if err != nil {
			return err
		}
		type entry struct {
			id string
			at int64
		}
		var batch []entry
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.id, &e.at); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, e := range batch {
			if err := insertCalendarRequestDate(ctx, tx, e.id, e.at); err != nil {
				return err
			}
			after = e.id
		}
	}
}
func validateCalendarRows(ctx context.Context, q schemaQueryer, table string) error {
	// CASE bounds allocations even when CHECK constraints were bypassed.
	var fields []string
	for _, c := range calendarColumns[table] {
		kind := "integer"
		bound := ""
		switch c.declType {
		case "TEXT":
			kind = "text"
			limit := "64"
			if c.name == "unit_signature" {
				// One pair per recorded attempt; 1041 pairs of 64-byte ids
				// serialize to 141577 bytes (migration 015).
				limit = "141577"
			}
			bound = " AND length(CAST(" + c.name + " AS BLOB))<=" + limit
		case "BLOB":
			kind = "blob"
			bound = " AND length(" + c.name + ")=32"
		}
		fields = append(fields, "CASE WHEN typeof("+c.name+")='"+kind+"'"+bound+" THEN "+c.name+" WHEN "+c.name+" IS NULL THEN NULL ELSE x'00' END")
	}
	rows, err := q.QueryContext(ctx, "SELECT "+strings.Join(fields, ",")+" FROM "+table)
	if err != nil {
		return storeErr(CodeSchemaMalformed, "calendar rows unreadable")
	}
	defer rows.Close()
	for rows.Next() {
		values := make([]any, len(fields))
		dest := make([]any, len(fields))
		for i := range values {
			dest[i] = &values[i]
		}
		if rows.Scan(dest...) != nil {
			return storeErr(CodeSchemaMalformed, "calendar row unreadable")
		}
		for i, c := range calendarColumns[table] {
			v := values[i]
			if v == nil {
				if !c.notNull {
					continue
				}
				return storeErr(CodeSchemaMalformed, "calendar field missing")
			}
			valid := true
			switch c.declType {
			case "INTEGER":
				n, ok := v.(int64)
				valid = ok && n >= 0
				if c.name == "singleton" {
					valid = valid && n == 1
				}
				if c.name == "ordinal" {
					// Ordinal indexes one calendar unit per dispatch attempt,
					// so its bound follows the attempt limit rather than the
					// boolean 0/1 flags below.
					valid = valid && n <= MaxAttempts-1
				}
				if c.name == "filtered_pruned" || strings.HasSuffix(c.name, "overflow") {
					valid = valid && n <= 1
				}
			case "BLOB":
				b, ok := v.([]byte)
				valid = ok && len(b) == 32
			case "TEXT":
				text, ok := v.(string)
				valid = ok
				switch c.name {
				case "date", "enabled_date", "high_water_date":
					valid = valid && validCalendarDate(text)
				case "request_id":
					valid = valid && validHex(text, 32)
				case "session_hash":
					valid = valid && validHex(text, 64)
				case "status":
					valid = valid && validHotField("status", text) && text != "inflight"
				case "error_code":
					valid = valid && validErrorCode(text)
				case "unit_signature":
					var pairs [][]*string
					dec := json.NewDecoder(bytes.NewBufferString(text))
					// One pair per dispatch attempt; pair arity stays exactly
					// two (provider, model), independent of the count bound.
					valid = valid && json.Valid([]byte(text)) && dec.Decode(&pairs) == nil && len(pairs) <= MaxAttempts
					for _, pair := range pairs {
						if len(pair) != 2 {
							valid = false
						}
						for _, id := range pair {
							if id != nil && !configuredIDRE.MatchString(*id) {
								valid = false
							}
						}
					}
				default:
					valid = valid && configuredIDRE.MatchString(text)
				}
			}
			if !valid {
				return storeErr(CodeSchemaMalformed, "calendar field invalid")
			}
		}
	}
	if rows.Err() != nil {
		return storeErr(CodeSchemaMalformed, "calendar rows unreadable")
	}
	return nil
}

func validateCalendarRelations(ctx context.Context, q schemaQueryer) error {
	checks := []string{
		`SELECT 1 FROM usage_calendar_groups g WHERE json_type(g.unit_signature)<>'array' OR json_array_length(g.unit_signature)<>(SELECT COUNT(*) FROM usage_calendar_units u WHERE u.date=g.date AND u.fingerprint=g.fingerprint) LIMIT 1`,
		`SELECT 1 FROM usage_calendar_units u JOIN usage_calendar_groups g ON g.date=u.date AND g.fingerprint=u.fingerprint WHERE u.ordinal>=json_array_length(g.unit_signature) OR u.provider_id IS NOT json_extract(g.unit_signature,'$['||u.ordinal||'][0]') OR u.model_id IS NOT json_extract(g.unit_signature,'$['||u.ordinal||'][1]') LIMIT 1`,

		`SELECT 1 WHERE (SELECT COUNT(*) FROM usage_calendar_meta)<>1`,
		`SELECT 1 FROM usage_calendar_meta WHERE singleton<>1 OR high_water_date<enabled_date LIMIT 1`,
		`SELECT 1 FROM request_records r LEFT JOIN usage_calendar_request_days d ON d.request_id=r.request_id WHERE d.request_id IS NULL LIMIT 1`,
		`SELECT 1 FROM usage_calendar_request_days d LEFT JOIN request_records r ON r.request_id=d.request_id WHERE r.request_id IS NULL LIMIT 1`,
		`SELECT 1 WHERE (SELECT COUNT(*) FROM usage_calendar_days)>400 OR (SELECT COUNT(*) FROM usage_calendar_groups)>50000`,
		`SELECT 1 FROM usage_calendar_units u LEFT JOIN usage_calendar_groups g ON g.date=u.date AND g.fingerprint=u.fingerprint WHERE g.date IS NULL LIMIT 1`,
	}
	for _, table := range []string{"usage_calendar_days", "usage_calendar_units"} {
		checks = append(checks, `SELECT 1 FROM `+table+` WHERE input_known>input_candidate OR input_unknown<>input_candidate-input_known OR output_known>output_candidate OR output_unknown<>output_candidate-output_known OR input_candidate<>output_candidate OR both_known>input_candidate OR tokens_unknown<>input_candidate-both_known LIMIT 1`)
	}
	for _, query := range checks {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "calendar relation unreadable")
		}
		bad := rows.Next()
		err = rows.Err()
		rows.Close()
		if bad || err != nil {
			return storeErr(CodeSchemaMalformed, "calendar relation invalid")
		}
	}
	return nil
}
