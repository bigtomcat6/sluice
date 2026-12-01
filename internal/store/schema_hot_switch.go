package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sluice/internal/jsonstrict"
	"strings"
)

// Check the authored DDL as well as PRAGMA shapes: lost CHECK, collation,
// uniqueness or an added FK must not be trusted just because the ledger agrees.
// The authored text and expected tables are selected by schema version, so a
// version-1 database is validated against 001 (and rejects follow_after_failure)
// while a version-2 database is validated against 001 plus 002.
func validateHotSchema(ctx context.Context, q schemaQueryer, version int64) error {
	tables, ok := expectedColumnsByVersion[version]
	if !ok {
		return storeErr(CodeSchemaMalformed, "schema definition differs")
	}
	authored, ok := authoredDDLByVersion[version]
	if !ok {
		return storeErr(CodeSchemaMalformed, "schema definition differs")
	}
	for table := range tables {
		want := authored[table]
		if want == "" {
			return storeErr(CodeSchemaMalformed, "schema definition differs")
		}
		rows, err := q.QueryContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_master WHERE type='table' AND name=?`, table)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "schema definition unreadable")
		}
		var got string
		found := rows.Next()
		if found {
			err = rows.Scan(&got)
		}
		rowErr, closeErr := rows.Err(), rows.Close()
		if !found || err != nil || rowErr != nil || closeErr != nil || got != want {
			return storeErr(CodeSchemaMalformed, "schema definition differs")
		}
	}
	return nil
}

// CASE bounds driver allocations before Go sees a corrupt TEXT/BLOB. The
// invalid sentinel is a one-byte BLOB, never a coerced NULL or driver message.
func hotProjection(table string) string {
	return hotProjectionFor(expectedColumns[table])
}

func hotProjectionFor(columns []columnSpec) string {
	return hotProjectionForAlias(columns, "")
}

// hotProjectionForAlias builds the same bounded hot projection with a table
// alias so a parent/attempt join cannot make column references ambiguous.
func hotProjectionForAlias(columns []columnSpec, alias string) string {
	var fields []string
	for _, c := range columns {
		col := c.name
		if alias != "" {
			col = alias + "." + c.name
		}
		kind, bound := "integer", ""
		if c.declType == "TEXT" {
			kind = "text"
			max := 64
			if c.name == "trace_json" {
				max = MaxDecisionTraceBytes
			}
			if c.name == "failover_skips" {
				max = maxFailoverSkipsBytes
			}
			if c.name == "response_model" {
				max = 4096
			}
			if c.name == "upstream_model" || c.name == "effective_upstream" {
				max = 256
			}
			if c.name == "client_session_id" {
				max = 256
			}
			if c.name == "path_json" || c.name == "record_json" || c.name == "pending_rules_json" {
				// Allocation path/record/rules payloads share the existing
				// 64 KiB detail bound; structural limits stay in the owning
				// allocation writer and reader.
				max = 64 << 10
			}
			bound = fmt.Sprintf(" AND length(CAST(%s AS BLOB))<=%d", col, max)
		}
		fields = append(fields, "CASE WHEN typeof("+col+")='"+kind+"'"+bound+" THEN "+col+" WHEN "+col+" IS NULL THEN NULL ELSE x'00' END")
	}
	return strings.Join(fields, ",")
}

func scanHotRow(scanner rowScanner, table string) ([]any, error) {
	return scanHotRowFor(latestVersion(), scanner, table)
}

func scanHotRowFor(version int64, scanner rowScanner, table string) ([]any, error) {
	cols := expectedColumnsByVersion[version][table]
	values, dest := make([]any, len(cols)), make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := scanner.Scan(dest...); err != nil {
		if err == sql.ErrNoRows {
			return nil, err
		}
		return nil, hotWriteError(err)
	}
	for i, c := range cols {
		if values[i] == nil && !c.notNull {
			continue
		}
		if !validHotFieldFor(version, c.name, values[i]) {
			return nil, storeErr(CodeSchemaMalformed, "metadata row invalid")
		}
	}
	if table == "request_records" && values[20] != nil && values[21] != nil && values[21].(int64) > values[20].(int64) {
		return nil, storeErr(CodeSchemaMalformed, "usage row invalid")
	}
	if table == "request_attempts" && values[15] != nil && values[16] != nil && values[16].(int64) > values[15].(int64) {
		return nil, storeErr(CodeSchemaMalformed, "usage row invalid")
	}
	// The client-session pair is all-or-nothing. Version 15 reappends
	// attempt_count, so the v13 tail positions are no longer fixed.
	if table == "request_records" && version >= 13 {
		client, id := hotColumnIndex(version, table, "client_session_client"), hotColumnIndex(version, table, "client_session_id")
		if client < 0 || id < 0 {
			return nil, storeErr(CodeSchemaMalformed, "client session row invalid")
		}
		if (values[client] == nil) != (values[id] == nil) {
			return nil, storeErr(CodeSchemaMalformed, "client session row invalid")
		}
	}
	return values, nil
}

func hotColumnIndex(version int64, table, name string) int {
	cols, ok := expectedColumnsByVersion[version][table]
	if !ok {
		return -1
	}
	for i, c := range cols {
		if c.name == name {
			return i
		}
	}
	return -1
}

func validHotField(name string, v any) bool {
	return validHotFieldFor(latestVersion(), name, v)
}

func validHotFieldFor(version int64, name string, v any) bool {
	switch name {
	case "response_model":
		s, ok := v.(string)
		return ok && validResponseModelJSON(s)
	case "request_id", "head_request_id":
		s, ok := v.(string)
		return ok && validHex(s, 32)
	case "session_hash", "config_revision", "checksum", "last_written_hash", "finalization_hash", "fingerprint", "active_disk_revision", "pending_base_disk_revision", "pending_candidate_disk_revision":
		s, ok := v.(string)
		return ok && validHex(s, 64)
	case "active_provider", "effective_provider", "admitted_provider", "selected_provider", "group_id", "rule_id", "desired_provider", "binding_provider", "binding_model", "endpoint_id", "provider_id", "model_id", "member_id", "describer_provider_id", "describer_model_id":
		s, ok := v.(string)
		return ok && configuredIDRE.MatchString(s)
	case "member_kind":
		return v == "provider" || v == "group"
	case "singleton":
		return v == int64(1)
	case "path_json", "record_json":
		s, ok := v.(string)
		return ok && validStoredAllocationJSON(s, false)
	case "scope":
		// The version-15 attempt overflow carries the same closed attempt
		// scope vocabulary; it is text, not one of the integer fields below.
		return v == "legacy" || v == "allocation"
	case "pending_rules_json":
		s, ok := v.(string)
		return ok && validStoredAllocationJSON(s, true)
	case "upstream_model", "effective_upstream":
		s, ok := v.(string)
		return ok && validUpstreamModel(s)
	case "attempt_no":
		n, ok := v.(int64)
		return ok && n >= 1 && n <= MaxAttempts
	case "attempt_count":
		n, ok := v.(int64)
		return ok && n >= 0 && n <= MaxAttempts
	case "reason":
		return v == "initial" || v == "cooling_skip" || v == "retryable_http"
	case "failover_state":
		return validFailoverState(v)
	case "failover_skips":
		s, ok := v.(string)
		return ok && validFailoverSkips(s)
	case "trace_version":
		return v == int64(1)
	case "trace_state":
		return v == "complete" || v == "truncated" || v == "unavailable"
	case "source":
		return v == "manual" || v == "target_group" || v == "unknown"
	case "group_state":
		return v == "ready" || v == "pending" || v == "error" || v == "unknown"
	case "trace_json":
		s, ok := v.(string)
		return ok && validDecisionJSON(s)
	case "cache_ttl_seconds":
		n, ok := v.(int64)
		return ok && n >= 0 && n <= 86400
	case "dispatch_started":
		n, ok := v.(int64)
		return ok && (n == 0 || n == 1)
	case "quota_sequence_id":
		n, ok := v.(int64)
		return ok && n >= 1
	case "turn_kind":
		return v == "new_turn" || v == "continuation"
	case "client_session_client":
		return version >= 13 && v == "opencode"
	case "client_session_id":
		s, ok := v.(string)
		return version >= 13 && ok && validClientSessionID(s)
	case "decision":
		s, ok := v.(string)
		if !ok {
			return false
		}
		if s == "follow_after_failure" {
			// The widened decision domain only exists from schema version 2.
			return version >= 2
		}
		if s == "cache_expired" {
			return version >= 3
		}
		return s == "new_session" || s == "same_provider" || s == "follow_selection" || s == "turn_continuation" || s == "forced_switch"
	case "status":
		s, ok := v.(string)
		return ok && (s == "inflight" || s == "interrupted" || terminalStatuses[s])
	case "downstream_commit_state":
		s, ok := v.(string)
		return ok && commitStates[s]
	case "usage_state":
		s, ok := v.(string)
		return ok && usageStates[s]
	case "error_code":
		s, ok := v.(string)
		return ok && validErrorCode(s)
	case "image_fallback":
		return v == "note" || v == "describe"
	case "upstream_whole":
		n, ok := v.(int64)
		return ok && (n == 0 || n == 1)
	case "hundred_k":
		n, ok := v.(int64)
		return ok && n >= 1 && n <= 10
	default:
		n, ok := v.(int64)
		if name == "generation" || name == "selection_generation" || name == "selected_generation" || name == "version" || name == "next_epoch" || name == "epoch" || name == "rule_epoch" || name == "revision" {
			return ok && n >= 1
		}
		return ok && n >= 0
	}
}

// validStoredAllocationJSON bounds and parses one allocation JSON payload. The
// owning allocation writers impose the tighter path-depth, attempt and wait
// structure; the durable boundary still rejects oversized, malformed or
// duplicate-key text even when SQLite CHECK constraints were bypassed.
func validStoredAllocationJSON(raw string, wantArray bool) bool {
	if len(raw) > 64<<10 || jsonstrict.CheckNoDuplicateKeys([]byte(raw)) != nil {
		return false
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return false
	}
	if wantArray {
		_, ok := value.([]any)
		return ok
	}
	_, ok := value.(map[string]any)
	return ok
}

func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range s {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}

func validUpstreamModel(s string) bool {
	if len(s) < 1 || len(s) > 256 {
		return false
	}
	for i := range s {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Stream and discard one bounded row at a time; never build a private bulk
// projection while validating a disposable preflight snapshot.
func validateHotRows(ctx context.Context, q schemaQueryer, version int64) error {
	tables, ok := expectedColumnsByVersion[version]
	if !ok {
		return storeErr(CodeSchemaMalformed, "metadata rows unreadable")
	}
	for table := range tables {
		if _, ok := utcColumns[table]; ok {
			// UTC facts are validated by validateUTCRelations: the generic hot
			// projection would treat their JSON/BLOB columns as scalar fields.
			continue
		}
		if _, ok := quotaColumns[table]; ok {
			// Quota samples are validated by validateQuotaRelations: they carry
			// BLOB fingerprints, nullable observations and server-generated keys.
			continue
		}
		if _, ok := calendarColumns[table]; ok {
			if err := validateCalendarRows(ctx, q, table); err != nil {
				return err
			}
			continue
		}
		rows, err := q.QueryContext(ctx, "SELECT "+hotProjectionFor(tables[table])+" FROM "+table)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "metadata rows unreadable")
		}
		for rows.Next() {
			if _, err := scanHotRowFor(version, rows, table); err != nil {
				rows.Close()
				return err
			}
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil || closeErr != nil {
			return storeErr(CodeSchemaMalformed, "metadata rows unreadable")
		}
	}
	if version >= 7 {
		return validateCalendarRelations(ctx, q)
	}
	return nil
}
