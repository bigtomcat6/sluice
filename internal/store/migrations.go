package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"time"
)

// migrationFS holds the authored schema. 001 and 002 are frozen; 003 adds route
// model identity and the cache_expired decision. Each version's exact
// bytes' checksum is recorded in schema_migrations, so a later program can
// detect a changed or foreign schema.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationStage is one ordered, named statement group inside a migration.
// Staged migrations let the atomic migration carry deterministic
// per-stage rollback fault seams; the single-blob initial schema has none.
type migrationStage struct {
	name string
	sql  string
}

type migration struct {
	version  int64
	sql      string
	stages   []migrationStage
	checksum string
}

// There is no downmigration. Existing foreign bytes are refused during
// non-mutating preflight, never rewritten in place.
var migrations = []migration{
	mustMigration(1, "migrations/001_initial.sql"),
	mustMigration(2, "migrations/002_endpoint_settings.sql"),
	mustMigration(3, "migrations/003_route_models.sql"),
	mustMigration(4, "migrations/004_request_decisions.sql"),
	mustMigration(5, "migrations/005_request_attempts.sql"),
	mustMigration(6, "migrations/006_dispatch_observation.sql"),
	mustMigration(7, "migrations/007_usage_calendar.sql"),
	mustMigration(8, "migrations/008_response_model.sql"),
	mustMigration(9, "migrations/009_route_policy.sql"),
	mustMigration(10, "migrations/010_usage_calendar_attempts.sql"),
	mustMigration(11, "migrations/011_allocation_groups.sql"),
	mustMigration(12, "migrations/012_answer_tps.sql"),
	mustMigration(13, "migrations/013_client_session.sql"),
	mustMigration(14, "migrations/014_usage_utc_cache.sql"),
	mustMigration(15, "migrations/015_unlimited_attempts.sql"),
	mustMigration(16, "migrations/016_quota_sampling.sql"),
	mustMigration(17, "migrations/017_routing_extensions.sql"),
}

func mustMigration(version int64, name string) migration {
	raw, err := migrationFS.ReadFile(name)
	if err != nil {
		panic("store: embedded migration " + name + ": " + err.Error())
	}
	sum := sha256.Sum256(raw)
	return migration{version: version, sql: string(raw), stages: parseMigrationStages(string(raw)), checksum: hex.EncodeToString(sum[:])}
}

// parseMigrationStages splits an authored migration on "-- stage: <name>"
// markers. The SQL text (including the markers) remains the checksum source; a
// migration without markers runs as one legacy blob.
func parseMigrationStages(sql string) []migrationStage {
	const marker = "-- stage:"
	if !strings.Contains(sql, marker) {
		return nil
	}
	var stages []migrationStage
	for _, block := range strings.Split(sql, marker)[1:] {
		newline := strings.IndexByte(block, '\n')
		if newline < 0 {
			continue
		}
		name := strings.TrimSpace(block[:newline])
		body := strings.TrimSpace(block[newline+1:])
		if name == "" || body == "" {
			continue
		}
		stages = append(stages, migrationStage{name: name, sql: body})
	}
	return stages
}

func migrationByVersion(version int64) (migration, bool) {
	for _, m := range migrations {
		if m.version == version {
			return m, true
		}
	}
	return migration{}, false
}

func latestVersion() int64 {
	return migrations[len(migrations)-1].version
}

type appliedMigration struct {
	version  int64
	checksum string
}

// inspectSchema reads the migration ledger and validates the version chain
// without writing anything. It returns the highest applied version (0 for a
// fresh or empty database) and rejects a newer schema, a checksum mismatch, an
// unknown version, or tables that exist without schema_migrations.
func (s *Store) inspectSchema(ctx context.Context) (int64, error) {
	return inspectSchema(ctx, s.db)
}

type schemaQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func inspectSchema(ctx context.Context, q schemaQueryer) (int64, error) {
	tables, err := userTables(ctx, q)
	if err != nil {
		return 0, classify(err)
	}
	hasMigrations := slices.Contains(tables, "schema_migrations")
	if !hasMigrations {
		if len(tables) > 0 {
			return 0, storeErr(CodeSchemaMalformed, "database has tables but no schema_migrations")
		}
		extra, err := extraUserObjects(ctx, q)
		if err != nil || len(extra) != 0 {
			return 0, storeErr(CodeSchemaMalformed, "unversioned database has unexpected objects")
		}
		return 0, nil
	}

	applied, err := appliedMigrations(ctx, q)
	if err != nil {
		return 0, err
	}
	var current int64
	for _, a := range applied {
		known, ok := migrationByVersion(a.version)
		if !ok {
			if a.version > latestVersion() {
				return 0, storeErr(CodeSchemaTooNew, "database schema version %d is newer than this program (%d)", a.version, latestVersion())
			}
			return 0, storeErr(CodeSchemaMalformed, "unknown schema version %d", a.version)
		}
		if a.checksum != known.checksum {
			return 0, storeErr(CodeSchemaChecksumMismatch, "schema version %d checksum mismatch", a.version)
		}
		if a.version != current+1 {
			return 0, storeErr(CodeSchemaMalformed, "migration ledger is not contiguous")
		}
		if a.version > current {
			current = a.version
		}
	}
	if current > latestVersion() {
		return 0, storeErr(CodeSchemaTooNew, "database schema version %d is newer than this program (%d)", current, latestVersion())
	}
	if current == 0 {
		return 0, storeErr(CodeSchemaMalformed, "migration ledger is empty in nonempty schema")
	}
	return current, nil
}

// expectedColumnsV1 is the exact column surface of every table after the
// frozen 001 initial schema, in declared order. Validation compares names,
// declared types, NOT NULL and primary-key position so a dropped, renamed,
// retyped or extra column is rejected rather than trusted from the ledger
// alone.
var expectedColumnsV1 = map[string][]columnSpec{
	"schema_migrations": {
		{name: "version", declType: "INTEGER", notNull: true, pk: 1},
		{name: "applied_at_ms", declType: "INTEGER", notNull: true},
		{name: "checksum", declType: "TEXT", notNull: true},
	},
	"session_bindings": {
		{name: "session_hash", declType: "TEXT", notNull: true, pk: 1},
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "created_at_ms", declType: "INTEGER", notNull: true},
		{name: "last_activity_at_ms", declType: "INTEGER", notNull: true},
	},
	"endpoint_selection": {
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "generation", declType: "INTEGER", notNull: true},
		{name: "selected_at_ms", declType: "INTEGER", notNull: true},
	},
	"request_records": {
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "session_hash", declType: "TEXT", notNull: true},
		{name: "endpoint_id", declType: "TEXT", notNull: true},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "upstream_model", declType: "TEXT", notNull: true},
		{name: "config_revision", declType: "TEXT", notNull: true},
		{name: "turn_kind", declType: "TEXT", notNull: true},
		{name: "decision", declType: "TEXT", notNull: true},
		{name: "selection_generation", declType: "INTEGER", notNull: true},
		{name: "started_at_ms", declType: "INTEGER", notNull: true},
		{name: "dispatch_at_ms", declType: "INTEGER"},
		{name: "first_byte_at_ms", declType: "INTEGER"},
		{name: "finished_at_ms", declType: "INTEGER"},
		{name: "recovered_at_ms", declType: "INTEGER"},
		{name: "duration_ms", declType: "INTEGER"},
		{name: "ttft_ms", declType: "INTEGER"},
		{name: "status", declType: "TEXT", notNull: true},
		{name: "upstream_status", declType: "INTEGER"},
		{name: "error_code", declType: "TEXT"},
		{name: "downstream_commit_state", declType: "TEXT", notNull: true},
		{name: "prompt_tokens", declType: "INTEGER"},
		{name: "cached_tokens", declType: "INTEGER"},
		{name: "output_tokens", declType: "INTEGER"},
		{name: "usage_state", declType: "TEXT"},
	},
}

// expectedColumnsV2 is the version-2 surface: the unchanged 001 tables plus the
// new endpoint_settings table. request_records keeps the identical column
// surface; only its decision CHECK domain widens.
var expectedColumnsV2 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV1)+1)
	for table, cols := range expectedColumnsV1 {
		out[table] = cols
	}
	out["endpoint_settings"] = []columnSpec{
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "hundred_k", declType: "INTEGER"},
		{name: "last_written_hash", declType: "TEXT"},
	}
	return out
}()

var expectedColumnsV3 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV2))
	for table, cols := range expectedColumnsV2 {
		out[table] = slices.Clone(cols)
	}
	for _, table := range []string{"session_bindings", "request_records"} {
		out[table] = append(out[table], columnSpec{name: "model_id", declType: "TEXT", notNull: true})
	}
	return out
}()

// expectedColumns is the latest surface used by the operational
// read/write paths. Version-specific validation selects the matching map.
var expectedColumnsV4 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV3)+1)
	for name, columns := range expectedColumnsV3 {
		out[name] = slices.Clone(columns)
	}
	out["request_decisions"] = []columnSpec{
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "trace_version", declType: "INTEGER", notNull: true, pk: 0},
		{name: "trace_state", declType: "TEXT", notNull: true, pk: 0},
		{name: "admitted_provider", declType: "TEXT", notNull: true, pk: 0},
		{name: "selected_provider", declType: "TEXT", notNull: true, pk: 0},
		{name: "config_revision", declType: "TEXT", notNull: true, pk: 0},
		{name: "selected_generation", declType: "INTEGER", notNull: true, pk: 0},
		{name: "source", declType: "TEXT", notNull: true, pk: 0},
		{name: "group_id", declType: "TEXT", notNull: false, pk: 0},
		{name: "rule_id", declType: "TEXT", notNull: false, pk: 0},
		{name: "evaluated_at_ms", declType: "INTEGER", notNull: false, pk: 0},
		{name: "desired_provider", declType: "TEXT", notNull: false, pk: 0},
		{name: "group_state", declType: "TEXT", notNull: false, pk: 0},
		{name: "binding_provider", declType: "TEXT", notNull: false, pk: 0},
		{name: "binding_model", declType: "TEXT", notNull: false, pk: 0},
		{name: "cache_ttl_seconds", declType: "INTEGER", notNull: false, pk: 0},
		{name: "binding_last_activity_ms", declType: "INTEGER", notNull: false, pk: 0},
		{name: "trace_json", declType: "TEXT", notNull: true, pk: 0},
	}
	return out
}()

var expectedColumnsV5 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV4)+1)
	for name, cols := range expectedColumnsV4 {
		out[name] = slices.Clone(cols)
	}
	out["session_bindings"] = append(out["session_bindings"], columnSpec{name: "head_request_id", declType: "TEXT"})
	out["request_records"] = append(out["request_records"], columnSpec{name: "effective_provider", declType: "TEXT"}, columnSpec{name: "effective_upstream", declType: "TEXT"}, columnSpec{name: "attempt_count", declType: "INTEGER", notNull: true}, columnSpec{name: "failover_state", declType: "TEXT", notNull: true}, columnSpec{name: "finalization_hash", declType: "TEXT"}, columnSpec{name: "failover_skips", declType: "TEXT", notNull: true}, columnSpec{name: "active_provider", declType: "TEXT"})
	out["request_attempts"] = []columnSpec{{name: "request_id", declType: "TEXT", notNull: true, pk: 1}, {name: "attempt_no", declType: "INTEGER", notNull: true, pk: 2}, {name: "provider_id", declType: "TEXT", notNull: true, pk: 0}, {name: "model_id", declType: "TEXT", notNull: true, pk: 0}, {name: "upstream_model", declType: "TEXT", notNull: true, pk: 0}, {name: "config_revision", declType: "TEXT", notNull: true, pk: 0}, {name: "reason", declType: "TEXT", notNull: true, pk: 0}, {name: "started_at_ms", declType: "INTEGER", notNull: true, pk: 0}, {name: "finished_at_ms", declType: "INTEGER", notNull: false, pk: 0}, {name: "recovered_at_ms", declType: "INTEGER", notNull: false, pk: 0}, {name: "ttft_ms", declType: "INTEGER", notNull: false, pk: 0}, {name: "upstream_status", declType: "INTEGER", notNull: false, pk: 0}, {name: "status", declType: "TEXT", notNull: true, pk: 0}, {name: "error_code", declType: "TEXT", notNull: false, pk: 0}, {name: "downstream_commit_state", declType: "TEXT", notNull: true, pk: 0}, {name: "prompt_tokens", declType: "INTEGER", notNull: false, pk: 0}, {name: "cached_tokens", declType: "INTEGER", notNull: false, pk: 0}, {name: "output_tokens", declType: "INTEGER", notNull: false, pk: 0}, {name: "usage_state", declType: "TEXT", notNull: false, pk: 0}}
	return out
}()
var expectedColumnsV6 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV5))
	for name, cols := range expectedColumnsV5 {
		out[name] = slices.Clone(cols)
	}
	observation := columnSpec{name: "dispatch_started", declType: "INTEGER"}
	out["request_records"] = append(out["request_records"], observation)
	out["request_attempts"] = append(out["request_attempts"], observation)
	return out
}()
var expectedColumnsV8 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV7))
	for name, cols := range expectedColumnsV7 {
		out[name] = slices.Clone(cols)
	}
	for _, table := range []string{"request_records", "request_attempts"} {
		out[table] = append(out[table], columnSpec{name: "response_model", declType: "TEXT"})
	}
	return out
}()

// expectedColumnsV9 is the version-9 surface: migration 009 adds route_pins,
// widens request_records.attempt_count and failover_skips in place and rebuilds
// request_attempts with attempt_no 1..4. The replaced request_records columns
// keep their names and types but SQLite appends them at the end after the
// drop-and-re-add cycle, which this surface records.
var expectedColumnsV9 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV8)+1)
	for name, cols := range expectedColumnsV8 {
		out[name] = slices.Clone(cols)
	}
	records := out["request_records"]
	widened := make([]columnSpec, 0, len(records))
	for _, col := range records {
		if col.name == "attempt_count" || col.name == "failover_skips" {
			continue
		}
		widened = append(widened, col)
	}
	widened = append(widened,
		columnSpec{name: "attempt_count", declType: "INTEGER", notNull: true},
		columnSpec{name: "failover_skips", declType: "TEXT", notNull: true},
	)
	out["request_records"] = widened
	out["route_pins"] = []columnSpec{
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "pinned_at_ms", declType: "INTEGER", notNull: true},
		{name: "expires_at_ms", declType: "INTEGER"},
	}
	return out
}()

// expectedColumnsV10 is the version-10 surface. Migration 010 rebuilds the
// leaf usage_calendar_units table so ordinal accepts 0..3; every column keeps
// its name, type and primary-key position, so only that table is restated.
var expectedColumnsV10 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV9))
	for name, cols := range expectedColumnsV9 {
		out[name] = slices.Clone(cols)
	}
	out["usage_calendar_units"] = slices.Clone(calendarColumns["usage_calendar_units"])
	return out
}()

// expectedColumnsV11 is the version-11 surface. Migration 011 only appends the
// allocation journal, rule-epoch, direct-member binding, continuation and
// per-request observation tables; existing tables keep their exact shape.
var expectedColumnsV11 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV10)+5)
	for name, cols := range expectedColumnsV10 {
		out[name] = slices.Clone(cols)
	}
	out["allocation_publication"] = []columnSpec{
		{name: "singleton", declType: "INTEGER", notNull: true, pk: 1},
		{name: "next_epoch", declType: "INTEGER", notNull: true},
		{name: "active_disk_revision", declType: "TEXT"},
		{name: "pending_base_disk_revision", declType: "TEXT"},
		{name: "pending_candidate_disk_revision", declType: "TEXT"},
		{name: "pending_rules_json", declType: "TEXT"},
	}
	out["allocation_rule_epochs"] = []columnSpec{
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "group_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "fingerprint", declType: "TEXT", notNull: true},
		{name: "epoch", declType: "INTEGER", notNull: true},
	}
	out["allocation_bindings"] = []columnSpec{
		{name: "session_hash", declType: "TEXT", notNull: true, pk: 1},
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "group_id", declType: "TEXT", notNull: true, pk: 3},
		{name: "member_kind", declType: "TEXT", notNull: true},
		{name: "member_id", declType: "TEXT", notNull: true},
		{name: "rule_epoch", declType: "INTEGER", notNull: true},
		{name: "revision", declType: "INTEGER", notNull: true},
	}
	out["allocation_continuations"] = []columnSpec{
		{name: "session_hash", declType: "TEXT", notNull: true, pk: 1},
		{name: "endpoint_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "model_id", declType: "TEXT", notNull: true},
		{name: "head_request_id", declType: "TEXT", notNull: true},
		{name: "path_json", declType: "TEXT", notNull: true},
	}
	out["request_allocations"] = []columnSpec{
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "record_json", declType: "TEXT", notNull: true},
	}
	return out
}()

// expectedColumnsV12 is the version-12 surface. Migration 012 only appends
// nullable answer-TPS columns in place, so every other table keeps its shape.
var expectedColumnsV12 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV11))
	for name, cols := range expectedColumnsV11 {
		out[name] = slices.Clone(cols)
	}
	for _, table := range []string{"request_records", "request_attempts"} {
		out[table] = append(out[table],
			columnSpec{name: "reasoning_tokens", declType: "INTEGER"},
			columnSpec{name: "first_text_at_ms", declType: "INTEGER"},
			columnSpec{name: "answer_generation_ms", declType: "INTEGER"},
		)
	}
	return out
}()

// expectedColumnsV13 is the version-13 surface. Migration 013 appends the paired
// nullable client-session columns to request_records only.
var expectedColumnsV13 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV12))
	for name, cols := range expectedColumnsV12 {
		out[name] = slices.Clone(cols)
	}
	out["request_records"] = append(out["request_records"],
		columnSpec{name: "client_session_client", declType: "TEXT"},
		columnSpec{name: "client_session_id", declType: "TEXT"},
	)
	return out
}()

// expectedColumnsV14 is the version-14 surface: migration 014 adds the UTC
// facts, the monotonic source revisions, the daily derivation cache and the
// singleton meta row. Every earlier table keeps its exact shape.
var expectedColumnsV14 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV13)+len(utcColumns))
	for name, cols := range expectedColumnsV13 {
		out[name] = slices.Clone(cols)
	}
	for name, cols := range utcColumns {
		out[name] = slices.Clone(cols)
	}
	return out
}()

// expectedColumnsV15 is the version-15 surface: migration 015 widens
// request_records.attempt_count in place (SQLite appends the replaced column at
// the end) and adds one overflow row per recorded attempt above the legacy
// fourth send. The rebuilt attempt, calendar and UTC tables keep their column
// order; only their CHECK bounds moved.
var expectedColumnsV15 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV14)+1)
	for name, cols := range expectedColumnsV14 {
		out[name] = slices.Clone(cols)
	}
	records := out["request_records"]
	widened := make([]columnSpec, 0, len(records))
	for _, col := range records {
		if col.name == "attempt_count" {
			continue
		}
		widened = append(widened, col)
	}
	widened = append(widened, columnSpec{name: "attempt_count", declType: "INTEGER", notNull: true})
	out["request_records"] = widened
	out["request_attempt_overflow"] = []columnSpec{
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "attempt_no", declType: "INTEGER", notNull: true, pk: 2},
		{name: "scope", declType: "TEXT"},
		{name: "path_json", declType: "TEXT"},
		{name: "capacity_wait_ms", declType: "INTEGER"},
		{name: "upstream_429_wait_ms", declType: "INTEGER"},
	}
	return out
}()

// quotaColumns is the version-16 quota-sampling surface. These tables carry
// BLOB fingerprints, nullable observation values and a random key, so the
// generic scalar row projection cannot validate them; validateQuotaRelations
// owns their row-level checks.
var quotaColumns = map[string][]columnSpec{
	"quota_sampling_meta": {
		{name: "singleton", declType: "INTEGER", notNull: true, pk: 1},
		{name: "hmac_key", declType: "BLOB", notNull: true},
	},
	"quota_sequences": {
		{name: "sequence_id", declType: "INTEGER", pk: 1},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "fingerprint", declType: "BLOB", notNull: true},
		{name: "incarnation", declType: "INTEGER", notNull: true},
		{name: "current", declType: "INTEGER", notNull: true},
		{name: "opened_at_ms", declType: "INTEGER", notNull: true},
		{name: "last_read_ms", declType: "INTEGER"},
	},
	"quota_reads": {
		{name: "read_id", declType: "INTEGER", pk: 1},
		{name: "sequence_id", declType: "INTEGER", notNull: true},
		{name: "provider_id", declType: "TEXT", notNull: true},
		{name: "checked_at_ms", declType: "INTEGER", notNull: true},
		{name: "status", declType: "TEXT", notNull: true},
		{name: "vendor", declType: "TEXT", notNull: true},
		{name: "config_revision", declType: "TEXT", notNull: true},
		{name: "binding_revision", declType: "TEXT", notNull: true},
		{name: "interval_from_ms", declType: "INTEGER"},
		{name: "interval_incomplete", declType: "INTEGER", notNull: true},
	},
	"quota_read_windows": {
		{name: "read_id", declType: "INTEGER", notNull: true, pk: 1},
		{name: "window_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "changed", declType: "INTEGER", notNull: true},
	},
	"quota_window_state": {
		{name: "sequence_id", declType: "INTEGER", notNull: true, pk: 1},
		{name: "window_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "unit", declType: "TEXT", notNull: true},
		{name: "used", declType: "REAL"},
		{name: "window_limit", declType: "REAL"},
		{name: "remaining", declType: "REAL"},
		{name: "used_percent", declType: "REAL"},
		{name: "limited", declType: "INTEGER"},
		{name: "resets_at_ms", declType: "INTEGER"},
		{name: "currency", declType: "TEXT"},
		{name: "last_checked_at_ms", declType: "INTEGER", notNull: true},
	},
	"quota_window_changes": {
		{name: "read_id", declType: "INTEGER", notNull: true, pk: 1},
		{name: "sequence_id", declType: "INTEGER", notNull: true},
		{name: "window_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "unit", declType: "TEXT", notNull: true},
		{name: "used", declType: "REAL"},
		{name: "window_limit", declType: "REAL"},
		{name: "remaining", declType: "REAL"},
		{name: "used_percent", declType: "REAL"},
		{name: "limited", declType: "INTEGER"},
		{name: "resets_at_ms", declType: "INTEGER"},
		{name: "currency", declType: "TEXT"},
	},
	"quota_usage_deltas": {
		{name: "read_id", declType: "INTEGER", notNull: true, pk: 1},
		{name: "sequence_id", declType: "INTEGER", notNull: true},
		{name: "model_id", declType: "TEXT", notNull: true, pk: 2},
		{name: "upstream_model", declType: "TEXT", notNull: true, pk: 3},
		{name: "bucket_start_ms", declType: "INTEGER", notNull: true, pk: 4},
		{name: "requests", declType: "INTEGER", notNull: true},
		{name: "prompt_tokens", declType: "INTEGER"},
		{name: "cached_tokens", declType: "INTEGER"},
		{name: "output_tokens", declType: "INTEGER"},
		{name: "cached_unknown_requests", declType: "INTEGER", notNull: true},
		{name: "incomplete_usage_requests", declType: "INTEGER", notNull: true},
		{name: "failed_requests", declType: "INTEGER", notNull: true},
	},
	"quota_attempt_attributions": {
		{name: "request_id", declType: "TEXT", notNull: true, pk: 1},
		{name: "attempt_no", declType: "INTEGER", notNull: true, pk: 2},
		{name: "sequence_id", declType: "INTEGER", notNull: true},
		{name: "read_id", declType: "INTEGER", notNull: true},
		{name: "terminal_ms", declType: "INTEGER", notNull: true},
	},
}

// expectedColumnsV16 is the version-16 surface: migration 016 appends eight
// quota-sampling tables and one nullable sequence stamp to request_attempts.
var expectedColumnsV16 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV15)+len(quotaColumns))
	for name, cols := range expectedColumnsV15 {
		out[name] = slices.Clone(cols)
	}
	for name, cols := range quotaColumns {
		out[name] = slices.Clone(cols)
	}
	out["request_attempts"] = append(out["request_attempts"], columnSpec{name: "quota_sequence_id", declType: "INTEGER"})
	return out
}()
var expectedColumnsV17 = func() map[string][]columnSpec {
	out := make(map[string][]columnSpec, len(expectedColumnsV16))
	for name, cols := range expectedColumnsV16 {
		out[name] = slices.Clone(cols)
	}
	out["request_records"] = append(out["request_records"],
		columnSpec{name: "patience_wait_ms", declType: "INTEGER"},
		columnSpec{name: "image_fallback", declType: "TEXT"},
		columnSpec{name: "images_described", declType: "INTEGER"},
		columnSpec{name: "images_described_cached", declType: "INTEGER"},
		columnSpec{name: "describer_provider_id", declType: "TEXT"},
		columnSpec{name: "describer_model_id", declType: "TEXT"},
		columnSpec{name: "describer_prompt_tokens", declType: "INTEGER"},
		columnSpec{name: "describer_output_tokens", declType: "INTEGER"},
		columnSpec{name: "describer_ms", declType: "INTEGER"},
		columnSpec{name: "ctx_system_tokens", declType: "INTEGER"},
		columnSpec{name: "ctx_tools_tokens", declType: "INTEGER"},
		columnSpec{name: "ctx_read_tokens", declType: "INTEGER"},
		columnSpec{name: "ctx_tool_result_tokens", declType: "INTEGER"},
		columnSpec{name: "ctx_conversation_tokens", declType: "INTEGER"},
		columnSpec{name: "ctx_image_tokens", declType: "INTEGER"},
	)
	out["request_attempts"] = append(out["request_attempts"],
		columnSpec{name: "first_token_deadline_ms", declType: "INTEGER"},
		columnSpec{name: "upstream_whole", declType: "INTEGER"},
	)
	return out
}()
var expectedColumns = expectedColumnsV17

// expectedIndexesV1 is the exact explicit-index surface. Every index must exist
// on the expected table, be non-unique and non-partial, and carry exactly the
// expected key columns with the expected sort order and collation. The shape
// comes from PRAGMA index_list/index_xinfo rather than the stored SQL text, so
// it catches a same-column UNIQUE or partial replacement.
var expectedIndexesV1 = map[string]indexSpec{
	"idx_request_records_finished_at": {
		table:   "request_records",
		columns: []indexColumnSpec{{name: "finished_at_ms", coll: "BINARY"}},
	},
	"idx_request_records_started_at": {
		table:   "request_records",
		columns: []indexColumnSpec{{name: "started_at_ms", coll: "BINARY"}},
	},
	"idx_request_records_session_endpoint": {
		table: "request_records",
		columns: []indexColumnSpec{
			{name: "session_hash", coll: "BINARY"},
			{name: "endpoint_id", coll: "BINARY"},
		},
	},
	"idx_request_records_provider_started": {
		table:   "request_records",
		columns: []indexColumnSpec{{name: "provider_id", coll: "BINARY"}, {name: "started_at_ms", coll: "BINARY"}},
	},
	"idx_session_bindings_last_activity": {
		table:   "session_bindings",
		columns: []indexColumnSpec{{name: "last_activity_at_ms", coll: "BINARY"}},
	},
}

// The version-2 upgrade re-creates exactly the same four request indexes and
// keeps the session index, so the index surface is identical across versions.
var expectedIndexesV2 = expectedIndexesV1

// 003 preserves the existing index surface too.
var expectedIndexesV3 = expectedIndexesV2

// expectedIndexes is the latest index surface.
var expectedIndexesV4 = func() map[string]indexSpec {
	out := make(map[string]indexSpec, len(expectedIndexesV3)+4)
	for name, index := range expectedIndexesV3 {
		out[name] = index
	}
	out["idx_request_history_order"] = indexSpec{table: "request_records", columns: []indexColumnSpec{{name: "started_at_ms", coll: "BINARY", desc: true}, {name: "request_id", coll: "BINARY"}}}
	out["idx_request_history_endpoint"] = indexSpec{table: "request_records", columns: []indexColumnSpec{{name: "endpoint_id", coll: "BINARY"}, {name: "started_at_ms", coll: "BINARY", desc: true}, {name: "request_id", coll: "BINARY"}}}
	out["idx_request_history_model"] = indexSpec{table: "request_records", columns: []indexColumnSpec{{name: "model_id", coll: "BINARY"}, {name: "started_at_ms", coll: "BINARY", desc: true}, {name: "request_id", coll: "BINARY"}}}
	out["idx_request_history_provider"] = indexSpec{table: "request_records", columns: []indexColumnSpec{{name: "provider_id", coll: "BINARY"}, {name: "started_at_ms", coll: "BINARY", desc: true}, {name: "request_id", coll: "BINARY"}}}
	return out
}()

var expectedIndexesV5 = func() map[string]indexSpec {
	out := make(map[string]indexSpec, len(expectedIndexesV4)+1)
	for name, def := range expectedIndexesV4 {
		out[name] = def
	}
	out["idx_request_attempts_started_at"] = indexSpec{table: "request_attempts", columns: []indexColumnSpec{{name: "started_at_ms", desc: true, coll: "BINARY"}, {name: "request_id", coll: "BINARY"}, {name: "attempt_no", coll: "BINARY"}}}
	out["idx_request_attempts_provider_started"] = indexSpec{table: "request_attempts", columns: []indexColumnSpec{{name: "provider_id", coll: "BINARY"}, {name: "started_at_ms", desc: true, coll: "BINARY"}, {name: "request_id", coll: "BINARY"}, {name: "attempt_no", coll: "BINARY"}}}
	return out
}()

// 006 adds only nullable observation columns, so the index surface is unchanged.
var expectedIndexesV6 = expectedIndexesV5
var expectedIndexesV8 = expectedIndexesV7

// 009 rebuilds the two request_attempts indexes under their original names, so
// the index surface is unchanged.
var expectedIndexesV9 = expectedIndexesV8

// Migration 010 rebuilds usage_calendar_units, which authored no explicit
// index (its primary key index is implicit), so the explicit index surface is
// unchanged.
var expectedIndexesV10 = expectedIndexesV9

// Migration 011 only appends key tables; every primary key is implicit and no
// explicit index was authored, so the explicit index surface is unchanged.
var expectedIndexesV11 = expectedIndexesV10

// 012 adds only nullable columns, so the explicit index surface is unchanged.
var expectedIndexesV12 = expectedIndexesV11

// 013 adds only nullable columns to request_records, so the explicit index
// surface is unchanged.
var expectedIndexesV13 = expectedIndexesV12

// 014 adds the fact/filter indexes and the cache eviction order index. The
// primary keys of the fact tables are their own implicit indexes.
var expectedIndexesV14 = func() map[string]indexSpec {
	out := make(map[string]indexSpec, len(expectedIndexesV13)+4)
	for name, index := range expectedIndexesV13 {
		out[name] = index
	}
	out["idx_usage_utc_groups_endpoint"] = indexSpec{table: "usage_utc_groups", columns: []indexColumnSpec{{name: "endpoint_id", coll: "BINARY"}, {name: "bucket_start_ms", coll: "BINARY"}}}
	out["idx_usage_utc_units_provider"] = indexSpec{table: "usage_utc_units", columns: []indexColumnSpec{{name: "provider_id", coll: "BINARY"}, {name: "bucket_start_ms", coll: "BINARY"}}}
	out["idx_usage_utc_units_model"] = indexSpec{table: "usage_utc_units", columns: []indexColumnSpec{{name: "model_id", coll: "BINARY"}, {name: "bucket_start_ms", coll: "BINARY"}}}
	out["idx_usage_day_cache_generated"] = indexSpec{table: "usage_day_cache", columns: []indexColumnSpec{{name: "generated_at_ms", coll: "BINARY"}}}
	return out
}()

// Migration 015 recreates the two request_attempts indexes and the three UTC
// fact indexes under their existing names after the rename-aside rebuilds.
var expectedIndexesV15 = expectedIndexesV14

// expectedIndexesV16 adds the current-sequence uniqueness guard, the interval
// lookup/purge indexes and the attribution cascade index.
var expectedIndexesV16 = func() map[string]indexSpec {
	out := make(map[string]indexSpec, len(expectedIndexesV15)+5)
	for name, index := range expectedIndexesV15 {
		out[name] = index
	}
	out["idx_quota_sequences_current"] = indexSpec{table: "quota_sequences", columns: []indexColumnSpec{{name: "provider_id", coll: "BINARY"}}, unique: true, partial: true}
	out["idx_quota_reads_checked"] = indexSpec{table: "quota_reads", columns: []indexColumnSpec{{name: "checked_at_ms", coll: "BINARY"}, {name: "read_id", coll: "BINARY"}}}
	out["idx_quota_reads_sequence_checked"] = indexSpec{table: "quota_reads", columns: []indexColumnSpec{{name: "sequence_id", coll: "BINARY"}, {name: "checked_at_ms", coll: "BINARY"}, {name: "read_id", coll: "BINARY"}}}
	out["idx_quota_attempt_attributions_read"] = indexSpec{table: "quota_attempt_attributions", columns: []indexColumnSpec{{name: "read_id", coll: "BINARY"}}}
	out["idx_quota_window_changes_window"] = indexSpec{table: "quota_window_changes", columns: []indexColumnSpec{{name: "sequence_id", coll: "BINARY"}, {name: "window_id", coll: "BINARY"}, {name: "read_id", coll: "BINARY"}}}
	return out
}()
var expectedIndexesV17 = expectedIndexesV16
var expectedIndexes = expectedIndexesV17

type columnSpec struct {
	name     string
	declType string
	notNull  bool
	pk       int
}

type indexSpec struct {
	table   string
	columns []indexColumnSpec
	unique  bool
	partial bool
}

type indexColumnSpec struct {
	name string
	desc bool
	coll string
}

// validateSchemaSurface checks the complete durable schema against the expected
// tables, columns and indexes and rejects any missing, altered or extra user
// object. It runs on read-only connections as well as the writable pool.
func (s *Store) validateSchemaSurface(ctx context.Context) error {
	return validateSchemaSurface(ctx, s.db, latestVersion())
}

func validateSchemaSurface(ctx context.Context, q schemaQueryer, version int64) error {
	columns, ok := expectedColumnsByVersion[version]
	if !ok {
		return storeErr(CodeSchemaMalformed, "unrecognized schema surface")
	}
	indexesWant := expectedIndexesByVersion[version]
	tables, err := userTables(ctx, q)
	if err != nil {
		return classify(err)
	}
	if !sameStringSet(tables, mapKeys(columns)) {
		return storeErr(CodeSchemaMalformed, "database does not have exactly the expected tables")
	}
	for name, want := range columns {
		got, err := tableColumnSpecs(ctx, q, name)
		if err != nil {
			return classify(err)
		}
		if !slices.Equal(got, want) {
			return storeErr(CodeSchemaMalformed, "table %s does not match the expected columns", name)
		}
	}

	indexes, err := schemaIndexNames(ctx, q)
	if err != nil {
		return classify(err)
	}
	if !sameStringSet(indexes, mapKeys(indexesWant)) {
		return storeErr(CodeSchemaMalformed, "database does not have exactly the expected indexes")
	}
	for name, want := range indexesWant {
		got, err := indexDetails(ctx, q, name, want.table)
		if err != nil {
			return classify(err)
		}
		if got.unique != want.unique || got.partial != want.partial || !slices.Equal(got.columns, want.columns) {
			return storeErr(CodeSchemaMalformed, "index %s does not match the expected definition", name)
		}
	}

	if err := validateUserObjects(ctx, q, version); err != nil {
		return err
	}
	current, err := inspectSchema(ctx, q)
	if err != nil {
		return err
	}
	if current != version {
		return storeErr(CodeSchemaMalformed, "surface and ledger version disagree")
	}
	if err := validateHotSchema(ctx, q, version); err != nil {
		return err
	}
	if version >= 14 {
		if err := validateUTCRelations(ctx, q); err != nil {
			return err
		}
		if err := validateUTCCachePayloads(ctx, q); err != nil {
			return err
		}
	}
	if version >= 15 {
		if err := validateAllocationOverflowRows(ctx, q); err != nil {
			return err
		}
	}
	if version >= 16 {
		if err := validateQuotaRelations(ctx, q); err != nil {
			return err
		}
	}
	return validateHotRows(ctx, q, version)
}

var expectedColumnsByVersion = map[int64]map[string][]columnSpec{1: expectedColumnsV1, 2: expectedColumnsV2, 3: expectedColumnsV3, 4: expectedColumnsV4, 5: expectedColumnsV5, 6: expectedColumnsV6, 7: expectedColumnsV7, 8: expectedColumnsV8, 9: expectedColumnsV9, 10: expectedColumnsV10, 11: expectedColumnsV11, 12: expectedColumnsV12, 13: expectedColumnsV13, 14: expectedColumnsV14, 15: expectedColumnsV15, 16: expectedColumnsV16, 17: expectedColumnsV17}
var expectedIndexesByVersion = map[int64]map[string]indexSpec{1: expectedIndexesV1, 2: expectedIndexesV2, 3: expectedIndexesV3, 4: expectedIndexesV4, 5: expectedIndexesV5, 6: expectedIndexesV6, 7: expectedIndexesV7, 8: expectedIndexesV8, 9: expectedIndexesV9, 10: expectedIndexesV10, 11: expectedIndexesV11, 12: expectedIndexesV12, 13: expectedIndexesV13, 14: expectedIndexesV14, 15: expectedIndexesV15, 16: expectedIndexesV16, 17: expectedIndexesV17}

// expectedTriggersByVersion is empty before 014: the Router schema has no
// views or triggers until source revisions need exact invalidation. Migration
// 015 drops and recreates the request_attempts triggers with identical text.
var expectedTriggersByVersion = map[int64]map[string]string{14: expectedUTCTriggers, 15: expectedUTCTriggers, 16: expectedUTCTriggers, 17: expectedUTCTriggers}

// authoredDDLByVersion maps each version to the exact authored CREATE TABLE
// text of every expected table. Version 2 inherits the unchanged 001 tables and
// overrides the rebuilt request_records plus the new endpoint_settings from 002.
// The rebuilt table is authored under its final name, so after the rename-aside
// rebuild the stored sqlite_master text equals the authored statement exactly.
var authoredDDLByVersion = func() map[int64]map[string]string {
	v1 := authoredTableDDL(migrations[0].sql)
	v2 := make(map[string]string, len(v1)+1)
	for table, ddl := range v1 {
		v2[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[1].sql) {
		v2[table] = ddl
	}
	v3 := make(map[string]string, len(v2))
	for table, ddl := range v2 {
		v3[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[2].sql) {
		v3[table] = ddl
	}
	v4 := make(map[string]string, len(v3)+1)
	for table, ddl := range v3 {
		v4[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[3].sql) {
		v4[table] = ddl
	}
	v5 := make(map[string]string, len(v4)+1)
	for table, ddl := range v4 {
		v5[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[4].sql) {
		v5[table] = ddl
	}
	applyAuthoredAddColumns(v5, migrations[4].sql)
	v6 := make(map[string]string, len(v5))
	for table, ddl := range v5 {
		v6[table] = ddl
	}
	applyAuthoredAddColumns(v6, migrations[5].sql)
	v7 := map[string]string{}
	for table, ddl := range v6 {
		v7[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[6].sql) {
		v7[table] = ddl
	}
	v8 := make(map[string]string, len(v7))
	for table, ddl := range v7 {
		v8[table] = ddl
	}
	applyAuthoredAddColumns(v8, migrations[7].sql)
	v9 := make(map[string]string, len(v8)+1)
	for table, ddl := range v8 {
		v9[table] = ddl
	}
	// 009 replaces the request_records columns with a drop-and-re-add cycle:
	// SQLite deletes the old definitions from their positions and appends the
	// widened ones at the end of the column list.
	v9["request_records"] = widenedRequestRecordsDDL(v8["request_records"], migrations[4].sql, migrations[8].sql)
	for table, ddl := range authoredTableDDL(migrations[8].sql) {
		if table == "request_attempts_v9" {
			// The rename-aside rebuild leaves SQLite's quoted rewritten name in
			// the stored text.
			v9["request_attempts"] = strings.Replace(ddl, "CREATE TABLE request_attempts_v9", `CREATE TABLE "request_attempts"`, 1)
			continue
		}
		v9[table] = ddl
	}
	v10 := make(map[string]string, len(v9))
	for table, ddl := range v9 {
		v10[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[9].sql) {
		if table == "usage_calendar_units_v10" {
			// The rename leaves SQLite's quoted rewritten name in the stored
			// text, exactly as for the 009 request_attempts rebuild.
			v10["usage_calendar_units"] = strings.Replace(ddl, "CREATE TABLE usage_calendar_units_v10", `CREATE TABLE "usage_calendar_units"`, 1)
			continue
		}
		v10[table] = ddl
	}
	v11 := make(map[string]string, len(v10)+5)
	for table, ddl := range v10 {
		v11[table] = ddl
	}
	// 011 only appends whole tables; no prior table is altered or rebuilt.
	for table, ddl := range authoredTableDDL(migrations[10].sql) {
		v11[table] = ddl
	}
	v12 := make(map[string]string, len(v11))
	for table, ddl := range v11 {
		v12[table] = ddl
	}
	applyAuthoredAddColumns(v12, migrations[11].sql)
	v13 := make(map[string]string, len(v12))
	for table, ddl := range v12 {
		v13[table] = ddl
	}
	applyAuthoredAddColumns(v13, migrations[12].sql)
	// 014 appends the UTC fact, revision, daily-cache and meta tables. No
	// earlier table is altered or rebuilt.
	v14 := make(map[string]string, len(v13)+len(utcColumns))
	for table, ddl := range v13 {
		v14[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[13].sql) {
		v14[table] = ddl
	}
	// 015 replaces request_records.attempt_count in place (appended at the end),
	// rebuilds request_attempts and the calendar/UTC parent-child pairs under
	// rename-aside names, and appends the per-request overflow table.
	v15 := make(map[string]string, len(v14)+1)
	for table, ddl := range v14 {
		v15[table] = ddl
	}
	v15["request_records"] = reappendedRequestRecordsDDL(v14["request_records"], migrations[8].sql, migrations[14].sql)
	rebuilds := authoredTableDDL(migrations[14].sql)
	for _, table := range []string{"usage_calendar_groups", "usage_calendar_units", "usage_utc_groups", "usage_utc_units", "request_attempts"} {
		v15[table] = strings.Replace(rebuilds[table+"_v15"], "CREATE TABLE "+table+"_v15", `CREATE TABLE "`+table+`"`, 1)
	}
	v15["request_attempt_overflow"] = rebuilds["request_attempt_overflow"]
	// 016 appends the quota tables and one nullable attempt stamp in place.
	v16 := make(map[string]string, len(v15)+len(quotaColumns))
	for table, ddl := range v15 {
		v16[table] = ddl
	}
	for table, ddl := range authoredTableDDL(migrations[15].sql) {
		v16[table] = ddl
	}
	applyAuthoredAddColumns(v16, migrations[15].sql)
	v17 := make(map[string]string, len(v16))
	for table, ddl := range v16 {
		v17[table] = ddl
	}
	applyAuthoredAddColumns(v17, migrations[16].sql)
	return map[int64]map[string]string{17: v17, 16: v16, 15: v15, 14: v14, 13: v13, 12: v12, 11: v11, 10: v10, 9: v9, 8: v8, 7: v7, 1: v1, 2: v2, 3: v3, 4: v4, 5: v5, 6: v6}
}()

// reappendedRequestRecordsDDL reproduces the exact stored CREATE TABLE text
// after migration 015 replaces attempt_count in place: the old definition is
// deleted from its position and the widened one is appended at the end.
func reappendedRequestRecordsDDL(v14, migration005, migration015 string) string {
	withoutOld := v14
	for _, def := range addedColumnDefs(migration005, "request_records") {
		if !strings.Contains(def, "attempt_count") {
			continue
		}
		withoutOld = strings.Replace(withoutOld, ", "+def, "", 1)
	}
	result := withoutOld
	for _, def := range addedColumnDefs(migration015, "request_records") {
		// The migration's temporary _v15_old column is dropped before the
		// migration ends and never appears in the final stored text.
		if strings.Contains(def, "_v15_old") {
			continue
		}
		result = spliceColumnDef(result, def)
	}
	return result
}

// widenedRequestRecordsDDL reproduces the exact stored CREATE TABLE text after
// migration 009 replaces the attempt_count and failover_skips columns in place.
func widenedRequestRecordsDDL(v8, migration005, migration009 string) string {
	withoutOld := v8
	for _, def := range addedColumnDefs(migration005, "request_records") {
		if !strings.Contains(def, "attempt_count") && !strings.Contains(def, "failover_skips") {
			continue
		}
		withoutOld = strings.Replace(withoutOld, ", "+def, "", 1)
	}
	result := withoutOld
	for _, def := range addedColumnDefs(migration009, "request_records") {
		// The migration's temporary _v9_old columns are dropped before the
		// migration ends and never appear in the final stored text.
		if strings.Contains(def, "_v9_old") {
			continue
		}
		result = spliceColumnDef(result, def)
	}
	return result
}

// addedColumnDefs extracts each authored "ALTER TABLE <table> ADD COLUMN"
// definition body.
func addedColumnDefs(sql, table string) []string {
	var defs []string
	prefix := "ALTER TABLE " + table + " ADD COLUMN "
	for _, stmt := range strings.Split(stripSQLComments(sql), ";") {
		stmt = strings.TrimSpace(stmt)
		if strings.HasPrefix(stmt, prefix) {
			defs = append(defs, strings.TrimPrefix(stmt, prefix))
		}
	}
	return defs
}

// spliceColumnDef inserts one column definition at the end of the authored
// column list, before the first table-level constraint. It mirrors the splice
// behavior of applyAuthoredAddColumns.
func spliceColumnDef(text, def string) string {
	at := strings.LastIndex(text, ")")
	for _, marker := range []string{",\n    PRIMARY KEY", ",\n    CHECK(", ",\n    FOREIGN KEY"} {
		if i := strings.Index(text, marker); i >= 0 && i < at {
			at = i
		}
	}
	if at < 0 {
		panic("store: missing authored table")
	}
	return text[:at] + ", " + def + text[at:]
}

// applyAuthoredAddColumns splices each authored "ALTER TABLE ... ADD COLUMN"
// clause into the base CREATE TABLE text. SQLite inserts a new column before
// the table-level constraints, preserving the authored constraint bytes and
// comma/newline spelling, so the stored sqlite_master text stays exact.
func applyAuthoredAddColumns(tables map[string]string, sql string) {
	for _, stmt := range strings.Split(stripSQLComments(sql), ";") {
		stmt = strings.TrimSpace(stmt)
		if !strings.HasPrefix(stmt, "ALTER TABLE ") {
			continue
		}
		parts := strings.SplitN(strings.TrimPrefix(stmt, "ALTER TABLE "), " ADD COLUMN ", 2)
		if len(parts) != 2 {
			panic("store: invalid authored add-column migration")
		}
		old := tables[parts[0]]
		at := strings.LastIndex(old, ")")
		for _, marker := range []string{",\n    PRIMARY KEY", ",\n    CHECK(", ",\n    FOREIGN KEY"} {
			if i := strings.Index(old, marker); i >= 0 && i < at {
				at = i
			}
		}
		if at < 0 {
			panic("store: missing authored table")
		}
		tables[parts[0]] = old[:at] + ", " + parts[1] + old[at:]
	}
}

// authoredTableDDL extracts each "CREATE TABLE <name> (...)" statement keyed by
// table name. SQL line comments are stripped first so a comment mentioning a
// table never shadows the real authored definition.
func authoredTableDDL(sql string) map[string]string {
	out := map[string]string{}
	for _, statement := range strings.Split(stripSQLComments(sql), ";") {
		statement = strings.TrimSpace(statement)
		const prefix = "CREATE TABLE "
		if !strings.HasPrefix(statement, prefix) {
			continue
		}
		rest := strings.TrimPrefix(statement, prefix)
		open := strings.IndexByte(rest, '(')
		if open < 0 {
			continue
		}
		name := strings.TrimSpace(rest[:open])
		out[name] = statement
	}
	return out
}

func stripSQLComments(sql string) string {
	var b strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if cut := strings.Index(line, "--"); cut >= 0 {
			line = line[:cut]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// validateUserObjects accepts exactly the authored trigger set for version and
// rejects every view or unnamed trigger. The stored SQL text is compared, so a
// familiar name with a weakened body is still an altered surface.
func validateUserObjects(ctx context.Context, q schemaQueryer, version int64) error {
	want := expectedTriggersByVersion[version]
	type object struct {
		kind, name, sql string
	}
	rows, err := q.QueryContext(ctx, `SELECT type,name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_master WHERE type IN ('view','trigger') ORDER BY type,name`)
	if err != nil {
		return storeErr(CodeSchemaMalformed, "user objects unreadable")
	}
	var got []object
	for rows.Next() {
		var o object
		var sql sql.NullString
		if err := rows.Scan(&o.kind, &o.name, &sql); err != nil {
			rows.Close()
			return storeErr(CodeSchemaMalformed, "user objects unreadable")
		}
		o.sql = sql.String
		got = append(got, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return storeErr(CodeSchemaMalformed, "user objects unreadable")
	}
	if len(got) != len(want) {
		return storeErr(CodeSchemaMalformed, "database has unexpected user objects")
	}
	for _, o := range got {
		if o.kind != "trigger" || o.sql == "" || strings.TrimSpace(o.sql) != strings.TrimSpace(want[o.name]) {
			return storeErr(CodeSchemaMalformed, "database has unexpected user objects")
		}
	}
	return nil
}

// extraUserObjects reports any view or trigger. It is used only before the
// ledger proves a version, where no user object is legal.
func extraUserObjects(ctx context.Context, q schemaQueryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT type || ':' || name FROM sqlite_master WHERE type IN ('view', 'trigger') ORDER BY type, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *Store) userTables(ctx context.Context) ([]string, error) {
	return userTables(ctx, s.db)
}

func userTables(ctx context.Context, q schemaQueryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT GLOB 'sqlite_*' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func schemaIndexNames(ctx context.Context, q schemaQueryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name NOT GLOB 'sqlite_*' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// tableColumnSpecs reads the complete column surface, including generated and
// hidden columns, which are not allowed. Only fixed expected table
// names reach the PRAGMA, so no database-supplied identifier is interpolated.
func tableColumnSpecs(ctx context.Context, q schemaQueryer, table string) ([]columnSpec, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_xinfo(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []columnSpec
	for rows.Next() {
		var (
			cid      int
			name     string
			declType string
			notNull  int
			dflt     sql.NullString
			pk       int
			hidden   int
		)
		if err := rows.Scan(&cid, &name, &declType, &notNull, &dflt, &pk, &hidden); err != nil {
			return nil, err
		}
		if hidden != 0 {
			return nil, storeErr(CodeSchemaMalformed, "database has generated or hidden columns")
		}
		columns = append(columns, columnSpec{name: name, declType: declType, notNull: notNull != 0, pk: pk})
	}
	return columns, rows.Err()
}

// indexDetails reads the full semantics of one expected index: uniqueness and
// partiality from PRAGMA index_list, and the ordered key columns (with sort
// direction and collation) from PRAGMA index_xinfo. Only fixed expected table
// and index names reach the PRAGMAs.
func indexDetails(ctx context.Context, q schemaQueryer, name, table string) (indexSpec, error) {
	spec := indexSpec{table: table}

	listRows, err := q.QueryContext(ctx, `PRAGMA index_list(`+table+`)`)
	if err != nil {
		return spec, err
	}
	found := false
	for listRows.Next() {
		var (
			seq     int
			idxName string
			unique  int
			origin  string
			partial int
		)
		if err := listRows.Scan(&seq, &idxName, &unique, &origin, &partial); err != nil {
			listRows.Close()
			return spec, err
		}
		if idxName == name {
			spec.unique = unique != 0
			spec.partial = partial != 0
			found = true
		}
	}
	if err := listRows.Err(); err != nil {
		listRows.Close()
		return spec, err
	}
	listRows.Close()
	if !found {
		return spec, storeErr(CodeSchemaMalformed, "index %s is not defined on table %s", name, table)
	}

	rows, err := q.QueryContext(ctx, `PRAGMA index_xinfo(`+name+`)`)
	if err != nil {
		return spec, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			seqno int
			cid   int
			col   sql.NullString
			desc  int
			coll  sql.NullString
			key   int
		)
		if err := rows.Scan(&seqno, &cid, &col, &desc, &coll, &key); err != nil {
			return spec, err
		}
		if key == 0 {
			continue
		}
		spec.columns = append(spec.columns, indexColumnSpec{name: col.String, desc: desc != 0, coll: coll.String})
	}
	return spec, rows.Err()
}

func appliedMigrations(ctx context.Context, q schemaQueryer) ([]appliedMigration, error) {
	// Read exactly one row past the known migration count so a valid chain plus
	// an unknown tail row is detected instead of silently truncated. CASE bounds
	// a damaged ledger before allocation.
	limit := len(migrations) + 1
	rows, err := q.QueryContext(ctx, `SELECT
		CASE WHEN typeof(version)='integer' THEN version ELSE NULL END,
		CASE WHEN typeof(checksum)='text' AND length(CAST(checksum AS BLOB))=64 THEN checksum ELSE NULL END
		FROM schema_migrations ORDER BY version LIMIT `+strconv.Itoa(limit))
	if err != nil {
		return nil, storeErr(CodeSchemaMalformed, "schema_migrations is unreadable")
	}
	defer rows.Close()
	var applied []appliedMigration
	for rows.Next() {
		var a appliedMigration
		if err := rows.Scan(&a.version, &a.checksum); err != nil {
			return nil, storeErr(CodeSchemaMalformed, "schema_migrations is malformed")
		}
		applied = append(applied, a)
	}
	if err := rows.Err(); err != nil {
		return nil, storeErr(CodeSchemaMalformed, "schema_migrations is malformed")
	}
	return applied, nil
}

// applyPending applies every migration after from, requiring a contiguous
// ascending version sequence. Each migration and its bookkeeping row commit in
// one transaction.
func (s *Store) applyPending(ctx context.Context, from int64) error {
	expected := from + 1
	for _, m := range migrations {
		if m.version < expected {
			continue
		}
		if m.version != expected {
			return storeErr(CodeSchemaMalformed, "migration gap: expected version %d, found %d", expected, m.version)
		}
		if err := s.applyMigration(ctx, m); err != nil {
			return err
		}
		expected++
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, m migration) error {
	return s.applyMigrationWithHook(ctx, m, nil)
}

// hook is a per-call internal rollback-test seam, not a transaction framework.
func (s *Store) applyMigrationWithHook(ctx context.Context, m migration, hook func(string) error) error {
	return s.applyMigrationWithHooks(ctx, m, hook, nil)
}

// applyMigrationWithHooks is applyMigrationWithHook plus a second, narrower
// per-call test seam: txHook runs on the live migration transaction after the
// staged statements and the ledger row and before the real surface validator.
// It is nil in production. Tests use it to make the actual validator observe
// in-transaction corruption, and to stage a real deferred-constraint commit
// failure. It is not a production fault-injection framework.
func (s *Store) applyMigrationWithHooks(ctx context.Context, m migration, hook func(string) error, txHook func(context.Context, *sql.Tx) error) error {
	var fk int
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		return storeErr(CodeMigrationFailed, "migration foreign keys unavailable")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storeErr(CodeMigrationFailed, "migration transaction unavailable")
	}
	defer tx.Rollback()

	legacyLedgerStage := "ledger"
	if len(m.stages) == 0 {
		legacyLedgerStage = "after_ledger"
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return storeErr(CodeMigrationFailed, "migration SQL failed")
		}
		if hook != nil {
			if err := hook("after_sql"); err != nil {
				return storeErr(CodeMigrationFailed, "migration SQL stage failed")
			}
		}
	} else {
		for _, stage := range m.stages {
			if _, err := tx.ExecContext(ctx, stage.sql); err != nil {
				return storeErr(CodeMigrationFailed, "migration stage %s failed", stage.name)
			}
			if hook != nil {
				if err := hook(stage.name); err != nil {
					return storeErr(CodeMigrationFailed, "migration stage %s failed", stage.name)
				}
			}
		}
	}
	if m.version == 7 {
		if err := s.backfillUsageCalendar(ctx, tx); err != nil {
			return storeErr(CodeMigrationFailed, "calendar backfill failed")
		}
		if hook != nil {
			if err := hook("calendar_backfill"); err != nil {
				return storeErr(CodeMigrationFailed, "calendar backfill stage failed")
			}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at_ms, checksum) VALUES (?, ?, ?)`,
		m.version, time.Now().UTC().UnixMilli(), m.checksum,
	); err != nil {
		return storeErr(CodeMigrationFailed, "migration ledger failed")
	}
	if hook != nil {
		if err := hook(legacyLedgerStage); err != nil {
			return storeErr(CodeMigrationFailed, "migration ledger stage failed")
		}
	}
	if txHook != nil {
		if err := txHook(ctx, tx); err != nil {
			return storeErr(CodeMigrationFailed, "migration transaction seam failed")
		}
	}
	if err := validateSchemaSurface(ctx, tx, m.version); err != nil {
		return storeErr(CodeMigrationFailed, "migration surface rejected")
	}
	if hook != nil {
		if err := hook("final_validation"); err != nil {
			return storeErr(CodeMigrationFailed, "migration final validation stage failed")
		}
	}
	if hook != nil {
		if err := hook("before_commit"); err != nil {
			return storeErr(CodeMigrationFailed, "migration commit stage failed")
		}
	}
	if err := tx.Commit(); err != nil {
		return storeErr(CodeMigrationFailed, "migration commit failed")
	}
	return nil
}

func sameStringSet(a, b []string) bool {
	left := slices.Clone(a)
	right := slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}
