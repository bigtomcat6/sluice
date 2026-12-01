package store

import (
	"context"
	"encoding/json"
	"strings"
)

var utcColumns = map[string][]columnSpec{
	"usage_utc_meta": {
		{name: "singleton", declType: "INTEGER", notNull: true, pk: 1},
		{name: "high_water_ms", declType: "INTEGER", notNull: true},
		{name: "evidence_from_ms", declType: "INTEGER", notNull: true},
	},
	"usage_utc_groups": {
		{name: "bucket_start_ms", declType: "INTEGER", notNull: true, pk: 1},
		{name: "fingerprint", declType: "BLOB", notNull: true, pk: 2},
		{name: "endpoint_id", declType: "TEXT", notNull: true},
		{name: "status", declType: "TEXT", notNull: true},
		{name: "error_code", declType: "TEXT"},
		{name: "session_hash", declType: "TEXT", notNull: true},
		{name: "unit_signature", declType: "TEXT", notNull: true},
		{name: "parent_stats", declType: "TEXT", notNull: true},
	},
	"usage_utc_units": {
		{name: "bucket_start_ms", declType: "INTEGER", notNull: true, pk: 1},
		{name: "fingerprint", declType: "BLOB", notNull: true, pk: 2},
		{name: "ordinal", declType: "INTEGER", notNull: true, pk: 3},
		{name: "provider_id", declType: "TEXT"},
		{name: "model_id", declType: "TEXT"},
		{name: "unit_stats", declType: "TEXT", notNull: true},
	},
	"usage_source_versions": {
		{name: "bucket_start_ms", declType: "INTEGER", notNull: true, pk: 1},
		{name: "revision", declType: "INTEGER", notNull: true},
	},
	"usage_day_cache": {
		{name: "cache_key", declType: "TEXT", notNull: true, pk: 1},
		{name: "date", declType: "TEXT", notNull: true, pk: 2},
		{name: "timezone", declType: "TEXT", notNull: true},
		{name: "stats_version", declType: "INTEGER", notNull: true},
		{name: "source_versions", declType: "TEXT", notNull: true},
		{name: "utc_from_ms", declType: "INTEGER", notNull: true},
		{name: "utc_to_ms", declType: "INTEGER", notNull: true},
		{name: "payload", declType: "TEXT", notNull: true},
		{name: "generated_at_ms", declType: "INTEGER", notNull: true},
		{name: "approximated", declType: "INTEGER", notNull: true},
	},
}

// usageUTCTables is the table set installed by migration 014.
func usageUTCTables() []string {
	return []string{"usage_utc_meta", "usage_utc_groups", "usage_utc_units", "usage_source_versions", "usage_day_cache"}
}

// expectedUTCTriggers is the exact authored trigger surface. The validator
// compares stored SQL text, so an extra trigger (even one with a familiar name)
// or a weakened body is rejected rather than trusted from the ledger.
var expectedUTCTriggers = authoredTriggerDDL(migrations[13].sql)

func authoredTriggerDDL(sql string) map[string]string {
	out := map[string]string{}
	var current strings.Builder
	name := ""
	for _, line := range strings.Split(stripSQLComments(sql), "\n") {
		trimmed := strings.TrimSpace(line)
		if name == "" {
			const prefix = "CREATE TRIGGER "
			if !strings.HasPrefix(trimmed, prefix) {
				continue
			}
			rest := strings.TrimPrefix(trimmed, prefix)
			end := strings.IndexAny(rest, " \n\t")
			if end < 0 {
				continue
			}
			name = strings.TrimSpace(rest[:end])
			current.WriteString(trimmed)
			continue
		}
		if trimmed == "END" || trimmed == "END;" {
			current.WriteString("\nEND")
			out[name] = current.String()
			current.Reset()
			name = ""
			continue
		}
		current.WriteString("\n")
		current.WriteString(line)
	}
	return out
}

func validateUTCRelations(ctx context.Context, q schemaQueryer) error {
	checks := []string{
		`SELECT 1 FROM usage_utc_meta WHERE singleton<>1 OR high_water_ms<evidence_from_ms LIMIT 1`,
		`SELECT 1 WHERE (SELECT COUNT(*) FROM usage_utc_meta)<>1`,
		`SELECT 1 FROM usage_utc_groups g WHERE json_type(g.unit_signature)<>'array' OR json_array_length(g.unit_signature)<>(SELECT COUNT(*) FROM usage_utc_units u WHERE u.bucket_start_ms=g.bucket_start_ms AND u.fingerprint=g.fingerprint) LIMIT 1`,
		`SELECT 1 FROM usage_utc_units u JOIN usage_utc_groups g ON g.bucket_start_ms=u.bucket_start_ms AND g.fingerprint=u.fingerprint WHERE u.ordinal>=json_array_length(g.unit_signature) OR u.provider_id IS NOT json_extract(g.unit_signature,'$['||u.ordinal||'][0]') OR u.model_id IS NOT json_extract(g.unit_signature,'$['||u.ordinal||'][1]') LIMIT 1`,
		`SELECT 1 FROM usage_utc_units u LEFT JOIN usage_utc_groups g ON g.bucket_start_ms=u.bucket_start_ms AND g.fingerprint=u.fingerprint WHERE g.bucket_start_ms IS NULL LIMIT 1`,
	}
	for _, query := range checks {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return storeErr(CodeSchemaMalformed, "usage UTC relation unreadable")
		}
		bad := rows.Next()
		err = rows.Err()
		rows.Close()
		if bad || err != nil {
			return storeErr(CodeSchemaMalformed, "usage UTC relation invalid")
		}
	}
	return nil
}

// validateUTCCachePayloads checks the JSON object shapes cheaply without
// imposing a second, divergent schema on the derived payload.
func validateUTCCachePayloads(ctx context.Context, q schemaQueryer) error {
	rows, err := q.QueryContext(ctx, `SELECT payload,source_versions FROM usage_day_cache LIMIT 1000`)
	if err != nil {
		return storeErr(CodeSchemaMalformed, "usage cache unreadable")
	}
	defer rows.Close()
	for rows.Next() {
		var payload, versions string
		if rows.Scan(&payload, &versions) != nil {
			return storeErr(CodeSchemaMalformed, "usage cache unreadable")
		}
		var p usageDayPayload
		if json.Unmarshal([]byte(payload), &p) != nil || p.StatsVersion != usageStatsVersion || p.Date == "" {
			return storeErr(CodeSchemaMalformed, "usage cache payload invalid")
		}
		if p.FromMS < 0 || p.ToMS <= p.FromMS || len(p.SourceRevisions) > 64 {
			return storeErr(CodeSchemaMalformed, "usage cache bounds invalid")
		}
	}
	return rows.Err()
}
