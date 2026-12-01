package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Frozen bytes and checksums for the two migrations. 001 predates Task 8 and
// must never change; 002 is the single additional migration Task 8 freezes
// before the View work. These literals are the anchor that later edits cannot
// silently drift.
const (
	frozenV1Checksum = "7aa5f824966b58385cd6a5e049ad73194bd93160b09db64a60177dc800f01745"
	frozenV2Checksum = "1903c57d02efed4db6dc7602a51fc5de94d829ea5e5a640eb00eb3be2ad4d13e"
)

func int64Ptr(v int64) *int64 { return &v }

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func mustMigrationVersion(t *testing.T, version int64) migration {
	t.Helper()
	m, ok := migrationByVersion(version)
	if !ok {
		t.Fatalf("migration version %d is not registered", version)
	}
	return m
}

// createVersion1Store builds a genuine version-1 database from the authored
// 001 bytes without running 002. Tests can then exercise the 001 -> 002
// upgrade through Open.
func createVersion1Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	if err := s.applyMigrationWithHook(context.Background(), mustMigrationVersion(t, 1), nil); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return s
}

// Seed old schemas with their actual SQL surface, not the current admission API.
func startLegacyTurn(s *Store, in TurnStartInput) error {
	_, err := s.db.Exec(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms) VALUES(?,?,?,?,?) ON CONFLICT(session_hash,endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,last_activity_at_ms=MAX(session_bindings.last_activity_at_ms,excluded.last_activity_at_ms)`, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,status,downstream_commit_state) VALUES(?,?,?,?,?,?,?,?,?,?,'inflight','no')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS)
	return err
}

// legacyFinishRequestSQL is the terminal projection authored by 002–005. Schema
// versions before 006 have no dispatch observation column, so the migration
// fixtures must write through this shape rather than the current statement.
const legacyFinishRequestSQL = `UPDATE request_records SET
	dispatch_at_ms = ?, first_byte_at_ms = ?, finished_at_ms = ?, duration_ms = ?, ttft_ms = ?,
	status = ?, upstream_status = ?, error_code = ?, downstream_commit_state = ?,
	prompt_tokens = ?, cached_tokens = ?, output_tokens = ?, usage_state = ?
 WHERE request_id = ? AND status = 'inflight'`

// completeLegacyTurn writes terminal metadata through the legacy projection: it
// runs against schemas older than 006.
func completeLegacyTurn(s *Store, c Completion) error {
	_, err := s.db.Exec(legacyFinishRequestSQL, c.DispatchAtMS, c.FirstByteAtMS, c.FinishedAtMS, c.DurationMS, c.TTFTMS, c.Status, c.UpstreamStatus, c.ErrorCode, c.CommitState, c.Usage.PromptTokens, c.Usage.CachedTokens, c.Usage.OutputTokens, c.Usage.State, c.RequestID)
	return err
}

// dumpRows renders every column's Go type and value so NULL, empty text and
// numeric zero are distinguishable when comparing before/after a migration.
func dumpRows(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range values {
			parts[i] = fmt.Sprintf("%s=%T(%v)", cols[i], v, v)
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func tableDDL(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	return ddl
}

// indexDefinitions captures the full physical definition of every explicit
// index (table, uniqueness, partiality, ordered columns) independent of name.
func indexDefinitions(t *testing.T, db *sql.DB) []string {
	t.Helper()
	names, err := schemaIndexNames(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	var out []string
	for _, name := range names {
		var table string
		if err := db.QueryRow(`SELECT tbl_name FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&table); err != nil {
			t.Fatal(err)
		}
		spec, err := indexDetails(context.Background(), db, name, table)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s on %s unique=%t partial=%t cols=%v", name, table, spec.unique, spec.partial, spec.columns))
	}
	return out
}

type filePerm struct {
	suffix string
	exists bool
	mode   os.FileMode
}

func dbPermissions(t *testing.T, path string) []filePerm {
	t.Helper()
	var out []filePerm
	for _, suffix := range preflightSuffixes {
		info, err := os.Stat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			out = append(out, filePerm{suffix: suffix})
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, filePerm{suffix: suffix, exists: true, mode: info.Mode()})
	}
	return out
}

func requireSamePermissions(t *testing.T, before, after []filePerm) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("sidecar presence or permissions changed: before=%v after=%v", before, after)
	}
}

// seedMigrationFixture writes one selection, six legacy-decision requests and a
// rich mix of rows: two terminal rows with distinct positive usage, two
// historical interrupted rows with a non-null recovered_at_ms, and two fresh
// inflight rows with NULL metadata.
func seedMigrationFixture(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if err := s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: "deepseek", ProviderID: "a", Generation: 3, SelectedAtMS: 1000}); err != nil {
		t.Fatal(err)
	}
	decisions := []string{"new_session", "same_provider", "follow_selection", "turn_continuation", "forced_switch", "same_provider"}
	for i, d := range decisions {
		in := hotInput(i + 1)
		in.Decision = d
		if i%2 == 1 {
			in.TurnKind = "continuation"
		}
		in.Binding.ProviderID = fmt.Sprintf("p%d", i)
		in.Binding.EndpointID = "ep" + fmt.Sprint(i)
		in.SelectionGeneration = int64(i + 1)
		in.StartedAtMS = int64(1000 + i)
		in.Binding.CreatedAtMS = int64(1000 + i)
		in.Binding.LastActivityAtMS = int64(1000 + i)
		if err := startLegacyTurn(s, in); err != nil {
			t.Fatal(err)
		}
	}
	// Terminal row 1: distinct positive prompt/cached/output counts.
	if err := completeLegacyTurn(s, Completion{RequestID: hotInput(1).RequestID, FinishedAtMS: int64Ptr(5000), Status: "completed", CommitState: "yes", DispatchAtMS: int64Ptr(10), FirstByteAtMS: int64Ptr(20), DurationMS: int64Ptr(4990), TTFTMS: int64Ptr(20), UpstreamStatus: int64Ptr(200), Usage: CompletionUsage{PromptTokens: int64Ptr(1234), CachedTokens: int64Ptr(234), OutputTokens: int64Ptr(345), State: ptrStoreString("complete")}}); err != nil {
		t.Fatal(err)
	}
	// Terminal row 2: distinct positive counts with a partial usage state.
	code := "upstream_timeout"
	if err := completeLegacyTurn(s, Completion{RequestID: hotInput(2).RequestID, FinishedAtMS: int64Ptr(6000), Status: "failed", CommitState: "no", ErrorCode: &code, UpstreamStatus: int64Ptr(504), Usage: CompletionUsage{OutputTokens: int64Ptr(42), State: ptrStoreString("partial")}}); err != nil {
		t.Fatal(err)
	}
	// Historical interrupted rows with a non-null recovered_at_ms (as a prior
	// startup's recovery would have left them). Crafted directly so the fixture
	// stays a version-1 database.
	if _, err := s.db.Exec(`UPDATE request_records SET status='interrupted', downstream_commit_state='unknown', recovered_at_ms=7000 WHERE request_id IN (?,?)`, hotInput(3).RequestID, hotInput(4).RequestID); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationBytesFrozen(t *testing.T) {
	raw1, err := migrationFS.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(raw1); got != frozenV1Checksum {
		t.Fatalf("001 bytes changed: %s", got)
	}
	raw2, err := migrationFS.ReadFile("migrations/002_endpoint_settings.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(raw2); got != frozenV2Checksum {
		t.Fatalf("002 bytes changed: %s", got)
	}
	if len(migrations) != int(latestVersion()) || migrations[0].version != 1 || migrations[1].version != 2 || migrations[2].version != 3 {
		t.Fatalf("exactly version 1 then 2 then 3 required, got %+v", migrations)
	}
	if migrations[0].checksum != frozenV1Checksum || migrations[1].checksum != frozenV2Checksum {
		t.Fatal("registered checksums do not match the frozen bytes")
	}
	if latestVersion() != 17 {
		t.Fatalf("latestVersion = %d, want 17", latestVersion())
	}
}

func TestDecisionMigrationPreserves001Rows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v1 := createVersion1Store(t, path)
	seedMigrationFixture(t, v1)

	beforeRequests := dumpRows(t, v1.db, `SELECT * FROM request_records ORDER BY request_id`)
	beforeBindings := dumpRows(t, v1.db, `SELECT * FROM session_bindings ORDER BY session_hash, endpoint_id`)
	beforeSelection := dumpRows(t, v1.db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`)
	beforeColumns := tableColumns(t, v1, "request_records")
	beforeDDL := map[string]string{
		"schema_migrations":  tableDDL(t, v1.db, "schema_migrations"),
		"endpoint_selection": tableDDL(t, v1.db, "endpoint_selection"),
	}
	beforeIndexes := indexDefinitions(t, v1.db)
	if err := v1.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("001 -> 002 upgrade failed: %v", err)
	}

	// The full latest surface: 009 appends route_pins and re-appends the two
	// widened request_records columns; 011 appends the allocation journal tables,
	// 012 appends the answer-TPS columns, 013 the client-session pair and 014 the
	// UTC fact/cache tables. 015 appends the per-request attempt overflow table and 016 appends the quota-sampling tables.
	wantTables := []string{"allocation_bindings", "allocation_continuations", "allocation_publication", "allocation_rule_epochs", "endpoint_selection", "endpoint_settings", "quota_attempt_attributions", "quota_read_windows", "quota_reads", "quota_sampling_meta", "quota_sequences", "quota_usage_deltas", "quota_window_changes", "quota_window_state", "request_allocations", "request_attempt_overflow", "request_attempts", "request_decisions", "request_records", "route_pins", "schema_migrations", "session_bindings", "usage_calendar_days", "usage_calendar_groups", "usage_calendar_meta", "usage_calendar_request_days", "usage_calendar_units", "usage_day_cache", "usage_source_versions", "usage_utc_groups", "usage_utc_meta", "usage_utc_units"}
	if got := userTableNames(t, s); !reflect.DeepEqual(got, wantTables) {
		t.Fatalf("latest tables = %v, want %v", got, wantTables)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`) != int(latestVersion()) || countRows(t, s, `SELECT MAX(version) FROM schema_migrations`) != int(latestVersion()) {
		t.Fatal("migration ledger is not exactly [1..latest]")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM endpoint_settings`) != 0 {
		t.Fatal("new settings table is not empty")
	}
	if got := tableColumns(t, s, "request_records"); !reflect.DeepEqual(got, append(beforeColumns, "model_id", "effective_provider", "effective_upstream", "failover_state", "finalization_hash", "active_provider", "dispatch_started", "response_model", "failover_skips", "reasoning_tokens", "first_text_at_ms", "answer_generation_ms", "client_session_client", "client_session_id", "attempt_count", "patience_wait_ms", "image_fallback", "images_described", "images_described_cached", "describer_provider_id", "describer_model_id", "describer_prompt_tokens", "describer_output_tokens", "describer_ms", "ctx_system_tokens", "ctx_tools_tokens", "ctx_read_tokens", "ctx_tool_result_tokens", "ctx_conversation_tokens", "ctx_image_tokens")) {
		t.Fatalf("request_records columns changed: %v", got)
	}
	for table, want := range beforeDDL {
		if got := tableDDL(t, s.db, table); got != want {
			t.Fatalf("%s DDL changed across the compatible rebuild", table)
		}
	}
	// The four request indexes plus the session index keep their exact definition.
	if got := indexDefinitions(t, s.db); !legacyIndexesPreserved(beforeIndexes, got) {
		t.Fatalf("index definitions changed: before=%v after=%v", beforeIndexes, got)
	}
	if got := dumpRows(t, s.db, `SELECT `+legacyColumnList("request_records")+` FROM request_records ORDER BY request_id`); !reflect.DeepEqual(got, beforeRequests) {
		t.Fatal("request rows were not preserved column-for-column")
	}
	if got := dumpRows(t, s.db, `SELECT `+legacyColumnList("session_bindings")+` FROM session_bindings ORDER BY session_hash, endpoint_id`); !reflect.DeepEqual(got, beforeBindings) {
		t.Fatal("session binding rows changed")
	}
	if got := dumpRows(t, s.db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`); !reflect.DeepEqual(got, beforeSelection) {
		t.Fatal("selection rows changed")
	}

	// A new follow_after_failure decision is writable, readable and durable.
	ctx := context.Background()
	fresh := hotInput(100)
	fresh.Decision = "follow_after_failure"
	fresh.TurnKind = "continuation"
	fresh.Binding.ProviderID = "z"
	fresh.Binding.EndpointID = "epz"
	if err := s.StartTurn(ctx, fresh); err != nil {
		t.Fatalf("new decision rejected: %v", err)
	}
	got, err := s.LoadTurnRequest(ctx, fresh.RequestID)
	if err != nil || got.Decision != "follow_after_failure" {
		t.Fatalf("new decision lost: %+v %v", got, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	again, err := reopened.LoadTurnRequest(ctx, fresh.RequestID)
	if err != nil || again.Decision != "follow_after_failure" {
		t.Fatalf("new decision not durable: %+v %v", again, err)
	}
	// The legacy terminal and inflight rows survive the second open too.
	if got := dumpRows(t, reopened.db, `SELECT `+legacyColumnList("request_records")+` FROM request_records WHERE request_id<>? ORDER BY request_id`, fresh.RequestID); !reflect.DeepEqual(got, beforeRequests) {
		t.Fatal("legacy rows changed on restart")
	}
}

func TestMigrationLedgerBoundedReadKnownPlusOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := createVersion1Store(t, path)
	// Supply each known checksum before genuinely unknown tail versions.
	for _, m := range migrations[1:] {
		if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,?)`, m.version, m.checksum); err != nil {
			t.Fatal(err)
		}
	}
	for v := latestVersion() + 1; v <= latestVersion()+3; v++ {
		if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,?)`, v, strings.Repeat("0", 64)); err != nil {
			t.Fatal(err)
		}
	}
	applied, err := appliedMigrations(context.Background(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != int(latestVersion()) {
		t.Fatalf("expected exactly %d known migrations, got %d", latestVersion(), len(migrations))
	}
	if len(applied) != len(migrations)+1 {
		t.Fatalf("bounded ledger read = %d rows, want known+1 = %d", len(applied), len(migrations)+1)
	}
	// The version-3 tail row after 1,2 must be refused rather than missed.
	_, err = s.inspectSchema(context.Background())
	requireCode(t, err, CodeSchemaTooNew)
	before := snapshotDB(t, path)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	opened, err := Open(path)
	if opened != nil {
		opened.Close()
	}
	requireCode(t, err, CodeSchemaTooNew)
	requireSameSnapshot(t, before, snapshotDB(t, path))
}

// TestMigrationVersion1RejectsNewDecision proves the version-1 authored
// validation refuses the widened decision domain, so a database that still
// advertises version 1 cannot smuggle a follow_after_failure row past the
// preflight snapshot.
func TestMigrationVersion1RejectsNewDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v1 := createVersion1Store(t, path)
	if err := startLegacyTurn(v1, hotInput(1)); err != nil {
		t.Fatal(err)
	}
	corruptHotRow(t, path, struct{ table, set string }{"request_records", "decision='follow_after_failure'"})
	if err := v1.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshotDB(t, path)
	opened, err := Open(path)
	if opened != nil {
		opened.Close()
	}
	requireCode(t, err, CodeSchemaMalformed)
	requireSameSnapshot(t, before, snapshotDB(t, path))
	// The version-1 row really is rejected by the version-1 row validator.
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var decision string
	if err := db.QueryRow(`SELECT decision FROM request_records`).Scan(&decision); err != nil || decision != "follow_after_failure" {
		t.Fatalf("fixture decision = %q, %v", decision, err)
	}
}

func TestMigrationUnknownAndChecksumPreserveBytes(t *testing.T) {
	validSettings := `INSERT INTO endpoint_settings(endpoint_id,hundred_k,last_written_hash) VALUES('deepseek',5,printf('%064d',0))`
	cases := []struct {
		name   string
		code   string
		tamper func(t *testing.T, path string, s *Store)
	}{
		{"unknown_tail", CodeSchemaTooNew, func(t *testing.T, _ string, s *Store) {
			if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,printf('%064d',0))`, latestVersion()+1); err != nil {
				t.Fatal(err)
			}
		}},
		{"checksum_mismatch", CodeSchemaChecksumMismatch, func(t *testing.T, _ string, s *Store) {
			mustExec(t, s, `UPDATE schema_migrations SET checksum=printf('%064d',0) WHERE version=1`)
		}},
		{"ddl_damage", CodeSchemaMalformed, func(t *testing.T, _ string, s *Store) {
			mustExec(t, s, `DROP TABLE endpoint_settings`)
		}},
		{"index_damage", CodeSchemaMalformed, func(t *testing.T, _ string, s *Store) {
			mustExec(t, s, `DROP INDEX idx_request_records_started_at`)
		}},
		{"row_damage", CodeSchemaMalformed, func(t *testing.T, path string, _ *Store) {
			corruptHotRow(t, path, struct{ table, set string }{"endpoint_settings", "hundred_k=0"})
		}},
		{"surface_damage", CodeSchemaMalformed, func(t *testing.T, _ string, s *Store) {
			mustExec(t, s, `CREATE VIEW extra AS SELECT 1`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			mustExec(t, s, validSettings)
			tc.tamper(t, path, s)
			requireLiveWAL(t, path)
			before := snapshotDB(t, path)
			beforePerm := dbPermissions(t, path)
			opened, err := Open(path)
			if opened != nil {
				opened.Close()
			}
			requireCode(t, err, tc.code)
			requireSameSnapshot(t, before, snapshotDB(t, path))
			requireSamePermissions(t, beforePerm, dbPermissions(t, path))
		})
	}
}

func TestDecisionMigrationRollbackAtEachStage(t *testing.T) {
	stages := []string{"settings", "rebuild", "copy", "index", "ledger", "final_validation", "before_commit"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			v1 := createVersion1Store(t, path)
			seedMigrationFixture(t, v1)
			wantRequests := dumpRows(t, v1.db, `SELECT * FROM request_records ORDER BY request_id`)
			wantBindings := dumpRows(t, v1.db, `SELECT * FROM session_bindings ORDER BY session_hash, endpoint_id`)
			wantSelection := dumpRows(t, v1.db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`)
			wantRequestDDL := tableDDL(t, v1.db, "request_records")
			wantIndexes := indexDefinitions(t, v1.db)
			if err := v1.Close(); err != nil {
				t.Fatal(err)
			}

			db, err := sql.Open("sqlite", migrationDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			s := &Store{db: db}
			reached := false
			err = s.applyMigrationWithHook(context.Background(), mustMigrationVersion(t, 2), func(at string) error {
				if at == stage {
					reached = true
					return errors.New("SENTINEL")
				}
				return nil
			})
			requireCode(t, err, CodeMigrationFailed)
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("unsafe rollback error")
			}
			if !reached {
				t.Fatal("fault hook not reached")
			}
			// Logical rollback: still exactly the version-1 schema and ledger.
			tables, err := userTables(context.Background(), db)
			if err != nil {
				t.Fatal(err)
			}
			wantTables := []string{"endpoint_selection", "request_records", "schema_migrations", "session_bindings"}
			if !slices.Equal(tables, wantTables) {
				t.Fatalf("failed migration left tables %v", tables)
			}
			if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`) != 1 || countRows(t, s, `SELECT MAX(version) FROM schema_migrations`) != 1 {
				t.Fatal("failed migration changed the ledger")
			}
			if got := tableDDL(t, db, "request_records"); got != wantRequestDDL {
				t.Fatal("failed migration changed request_records DDL")
			}
			if got := indexDefinitions(t, db); !reflect.DeepEqual(got, wantIndexes) {
				t.Fatal("failed migration changed index definitions")
			}
			if got := dumpRows(t, db, `SELECT * FROM request_records ORDER BY request_id`); !reflect.DeepEqual(got, wantRequests) {
				t.Fatal("failed migration changed request rows")
			}
			if got := dumpRows(t, db, `SELECT * FROM session_bindings ORDER BY session_hash, endpoint_id`); !reflect.DeepEqual(got, wantBindings) {
				t.Fatal("failed migration changed binding rows")
			}
			if got := dumpRows(t, db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`); !reflect.DeepEqual(got, wantSelection) {
				t.Fatal("failed migration changed selection rows")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			// The rolled-back file is still a valid version-1 database, so a
			// later startup can complete a clean 001 -> 002 upgrade.
			recovered, err := Open(path)
			if err != nil {
				t.Fatalf("post-rollback open failed: %v", err)
			}
			if err := recovered.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMigrationRecoveryAndOldBinaryBoundary(t *testing.T) {
	t.Run("inflight_survives_and_recovery_is_separate", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		v1 := createVersion1Store(t, path)
		seedMigrationFixture(t, v1)
		before := dumpRows(t, v1.db, `SELECT * FROM request_records ORDER BY request_id`)
		if err := v1.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := dumpRows(t, s.db, `SELECT `+legacyColumnList("request_records")+` FROM request_records ORDER BY request_id`); !reflect.DeepEqual(got, before) {
			t.Fatal("copy dropped or altered an inflight/terminal/NULL row")
		}
		// Recovery is a separate post-upgrade step: it marks only inflight rows
		// and never deletes or rewrites a terminal or already-interrupted row.
		total := countRows(t, s, `SELECT COUNT(*) FROM request_records`)
		inflight := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE status='inflight'`)
		if inflight == 0 {
			t.Fatal("fixture has no fresh inflight row")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE status='interrupted' AND recovered_at_ms=7000`) != 2 {
			t.Fatal("historical interrupted rows with non-null recovered_at_ms lost across the copy")
		}
		// Compare the exact terminal/historical rows (requests 1..4) by full
		// column value before and after recovery; the fresh inflight requests
		// 5,6 are separately asserted to be the only rows recovery touches.
		terminalQuery := `SELECT * FROM request_records WHERE request_id IN (?,?,?,?) ORDER BY request_id`
		terminalIDs := []any{hotInput(1).RequestID, hotInput(2).RequestID, hotInput(3).RequestID, hotInput(4).RequestID}
		terminalBefore := dumpRows(t, s.db, terminalQuery, terminalIDs...)
		s.now = func() int64 { return 9000 }
		if err := s.RecoverInterrupted(context.Background()); err != nil {
			t.Fatal(err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != total {
			t.Fatal("recovery deleted records")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE status='inflight'`) != 0 {
			t.Fatal("recovery left an inflight row")
		}
		freshlyRecovered := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE status='interrupted' AND downstream_commit_state='unknown' AND recovered_at_ms=9000`)
		if freshlyRecovered != inflight {
			t.Fatalf("recovery touched %d rows, want exactly the %d fresh inflight", freshlyRecovered, inflight)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE status='interrupted' AND recovered_at_ms=7000`) != 2 {
			t.Fatal("recovery rewrote a historical interrupted row")
		}
		terminalAfter := dumpRows(t, s.db, terminalQuery, terminalIDs...)
		if !reflect.DeepEqual(terminalBefore, terminalAfter) {
			t.Fatal("recovery altered a terminal/historical row value")
		}
	})

	t.Run("version1_binary_refuses_version2_without_downgrade", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openTestStore(t, path)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", readOnlyDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		requireCode(t, legacyVersion1Validate(context.Background(), db), CodeSchemaTooNew)
		// No automatic downmigration: the file stays at version 2.
		reopened, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if got := countRows(t, reopened, `SELECT MAX(version) FROM schema_migrations`); got != int(latestVersion()) {
			t.Fatalf("legacy validator downgraded the database to %d", got)
		}
		if countRows(t, reopened, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='endpoint_settings'`) != 1 {
			t.Fatal("legacy validator dropped the settings table")
		}
	})
}

// TestDecisionMigrationFinalValidatorRejectsInTransaction drives the real 002
// transaction and corrupts a main-schema object on that transaction after the
// staged statements and ledger row but before the actual final surface
// validator. The failure must originate from the real validator (not a
// post-validation hook), and the whole transaction must roll back.
func TestDecisionMigrationFinalValidatorRejectsInTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v1 := createVersion1Store(t, path)
	seedMigrationFixture(t, v1)
	wantRequests := dumpRows(t, v1.db, `SELECT * FROM request_records ORDER BY request_id`)
	wantIndexes := indexDefinitions(t, v1.db)
	wantRequestDDL := tableDDL(t, v1.db, "request_records")
	if err := v1.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	seamRan := false
	err = s.applyMigrationWithHooks(context.Background(), mustMigrationVersion(t, 2), nil, func(ctx context.Context, tx *sql.Tx) error {
		seamRan = true
		// Columns remain present but the surface no longer matches, so the real
		// validator itself must reject the transaction.
		_, err := tx.ExecContext(ctx, `ALTER TABLE endpoint_settings RENAME COLUMN last_written_hash TO last_written_hash_x`)
		return err
	})
	requireCode(t, err, CodeMigrationFailed)
	if !seamRan {
		t.Fatal("in-transaction seam did not run")
	}
	if !strings.Contains(err.Error(), "migration surface rejected") {
		t.Fatalf("failure was not the real surface validator: %v", err)
	}
	tables, err := userTables(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	wantTables := []string{"endpoint_selection", "request_records", "schema_migrations", "session_bindings"}
	if !slices.Equal(tables, wantTables) {
		t.Fatalf("tables after validator rejection = %v", tables)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`) != 1 {
		t.Fatal("ledger not rolled back after validator rejection")
	}
	if got := tableDDL(t, db, "request_records"); got != wantRequestDDL {
		t.Fatal("request DDL changed after validator rejection")
	}
	if got := indexDefinitions(t, db); !reflect.DeepEqual(got, wantIndexes) {
		t.Fatal("indexes changed after validator rejection")
	}
	if got := dumpRows(t, db, `SELECT * FROM request_records ORDER BY request_id`); !reflect.DeepEqual(got, wantRequests) {
		t.Fatal("rows changed after validator rejection")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := Open(path)
	if err != nil {
		t.Fatalf("post-rollback open failed: %v", err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestDecisionMigrationCommitFailureRollsBack makes the real sql.Tx.Commit fail
// with a genuine SQLite deferred foreign-key violation staged on the 002
// transaction. The violating rows live in TEMP tables, which the main-schema
// surface validator does not see, so the migration passes final validation and
// only COMMIT fails. foreign_keys stays ON and neither 001 nor 002 is altered.
func TestDecisionMigrationCommitFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v1 := createVersion1Store(t, path)
	seedMigrationFixture(t, v1)
	wantRequests := dumpRows(t, v1.db, `SELECT * FROM request_records ORDER BY request_id`)
	wantBindings := dumpRows(t, v1.db, `SELECT * FROM session_bindings ORDER BY session_hash, endpoint_id`)
	wantSelection := dumpRows(t, v1.db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`)
	wantIndexes := indexDefinitions(t, v1.db)
	wantRequestDDL := tableDDL(t, v1.db, "request_records")
	if err := v1.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	seamRan := false
	err = s.applyMigrationWithHooks(context.Background(), mustMigrationVersion(t, 2), nil, func(ctx context.Context, tx *sql.Tx) error {
		seamRan = true
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE commit_parent(id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE commit_child(id INTEGER PRIMARY KEY, ref INTEGER REFERENCES commit_parent(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO commit_child(id, ref) VALUES(1, 999)`)
		return err
	})
	requireCode(t, err, CodeMigrationFailed)
	if !seamRan {
		t.Fatal("in-transaction seam did not run")
	}
	if !strings.Contains(err.Error(), "migration commit failed") {
		t.Fatalf("failure was not the real COMMIT: %v", err)
	}
	// Complete logical rollback: schema, ledger, indexes and every row.
	tables, err := userTables(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	wantTables := []string{"endpoint_selection", "request_records", "schema_migrations", "session_bindings"}
	if !slices.Equal(tables, wantTables) {
		t.Fatalf("tables after commit failure = %v", tables)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`) != 1 || countRows(t, s, `SELECT MAX(version) FROM schema_migrations`) != 1 {
		t.Fatal("ledger not rolled back after commit failure")
	}
	if got := tableDDL(t, db, "request_records"); got != wantRequestDDL {
		t.Fatal("request DDL changed after commit failure")
	}
	if got := indexDefinitions(t, db); !reflect.DeepEqual(got, wantIndexes) {
		t.Fatal("indexes changed after commit failure")
	}
	if got := dumpRows(t, db, `SELECT * FROM request_records ORDER BY request_id`); !reflect.DeepEqual(got, wantRequests) {
		t.Fatal("request rows changed after commit failure")
	}
	if got := dumpRows(t, db, `SELECT * FROM session_bindings ORDER BY session_hash, endpoint_id`); !reflect.DeepEqual(got, wantBindings) {
		t.Fatal("binding rows changed after commit failure")
	}
	if got := dumpRows(t, db, `SELECT * FROM endpoint_selection ORDER BY endpoint_id`); !reflect.DeepEqual(got, wantSelection) {
		t.Fatal("selection rows changed after commit failure")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Resources are released and a subsequent healthy Open upgrades cleanly.
	recovered, err := Open(path)
	if err != nil {
		t.Fatalf("post-commit-failure open failed: %v", err)
	}
	if got := countRows(t, recovered, `SELECT COUNT(*) FROM schema_migrations`); got != int(latestVersion()) {
		t.Fatalf("subsequent upgrade reached %d migrations, want %d", got, latestVersion())
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestEndpointSettingsConstraintsAndBoundaries proves the authored SQL CHECK
// surface, the valid NULL boundaries and a reopen round trip.
func TestEndpointSettingsConstraintsAndBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	validHash := strings.Repeat("a", 64)
	valid := []struct {
		id       string
		hundredK any
		hash     any
	}{
		{"epnull", nil, nil},
		{"epone", int64(1), validHash},
		{"epten", int64(10), nil},
	}
	for _, row := range valid {
		if _, err := s.db.Exec(`INSERT INTO endpoint_settings(endpoint_id,hundred_k,last_written_hash) VALUES(?,?,?)`, row.id, row.hundredK, row.hash); err != nil {
			t.Fatalf("valid settings row %q rejected: %v", row.id, err)
		}
	}
	rejected := []struct {
		name     string
		hundredK any
		hash     any
	}{
		{"zero", int64(0), nil},
		{"eleven", int64(11), nil},
		{"negative", int64(-1), nil},
		// A non-numeric text value keeps TEXT storage class despite the INTEGER
		// affinity and must be rejected by the CHECK (a numeric string like "5"
		// is coerced to the integer 5 by SQLite affinity, not a type violation).
		{"text_value", "not_a_number", nil},
		{"real_number", 1.5, nil},
		{"uppercase_hash", nil, strings.Repeat("A", 64)},
		{"short_hash", nil, strings.Repeat("a", 63)},
		{"long_hash", nil, strings.Repeat("a", 65)},
		{"non_hex_hash", nil, strings.Repeat("g", 64)},
		{"int_hash", nil, int64(12345)},
	}
	for _, row := range rejected {
		if _, err := s.db.Exec(`INSERT INTO endpoint_settings(endpoint_id,hundred_k,last_written_hash) VALUES(?,?,?)`, "bad_"+row.name, row.hundredK, row.hash); err == nil {
			t.Fatalf("CHECK accepted %s settings", row.name)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO endpoint_settings(endpoint_id) VALUES('Bad')`); err == nil {
		t.Fatal("CHECK accepted a non-conforming endpoint id")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM endpoint_settings`) != len(valid) {
		t.Fatal("rejected settings rows were persisted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Valid NULL/boundary rows survive a reopen.
	reopened := openRawTestStore(t, path)
	if got := countRows(t, reopened, `SELECT COUNT(*) FROM endpoint_settings WHERE hundred_k IS NULL AND last_written_hash IS NULL`); got != 1 {
		t.Fatal("valid NULL settings row lost on reopen")
	}
	if countRows(t, reopened, `SELECT COUNT(*) FROM endpoint_settings WHERE hundred_k=1`) != 1 || countRows(t, reopened, `SELECT COUNT(*) FROM endpoint_settings WHERE hundred_k=10`) != 1 {
		t.Fatal("valid boundary settings rows lost on reopen")
	}
	if countRows(t, reopened, `SELECT COUNT(*) FROM endpoint_settings`) != len(valid) {
		t.Fatal("reopen changed the settings rows")
	}
}

// TestEndpointSettingsPreflightCounterexamples proves private-copy preflight
// rejects settings storage/type/hash corruption and an altered CHECK with an
// otherwise identical column surface, preserving DB+WAL bytes and permissions.
func TestEndpointSettingsPreflightCounterexamples(t *testing.T) {
	validHash := strings.Repeat("a", 64)
	rowCorruptions := []struct {
		name string
		set  string
	}{
		{"hundred_k_zero", "hundred_k=0"},
		{"hundred_k_eleven", "hundred_k=11"},
		{"hundred_k_text", "hundred_k='not_a_number'"},
		{"hundred_k_real", "hundred_k=1.5"},
		{"hash_uppercase", "last_written_hash='" + strings.Repeat("A", 64) + "'"},
		{"hash_short", "last_written_hash='" + strings.Repeat("a", 63) + "'"},
		{"hash_non_hex", "last_written_hash='" + strings.Repeat("g", 64) + "'"},
		{"hash_int", "last_written_hash=12345"},
	}
	for _, tc := range rowCorruptions {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			mustExec(t, s, `INSERT INTO endpoint_settings(endpoint_id,hundred_k,last_written_hash) VALUES('deepseek',5,'`+validHash+`')`)
			corruptHotRow(t, path, struct{ table, set string }{"endpoint_settings", tc.set})
			requireLiveWAL(t, path)
			before := snapshotDB(t, path)
			beforePerm := dbPermissions(t, path)
			opened, err := Open(path)
			if opened != nil {
				opened.Close()
			}
			requireCode(t, err, CodeSchemaMalformed)
			requireSameSnapshot(t, before, snapshotDB(t, path))
			requireSamePermissions(t, beforePerm, dbPermissions(t, path))
		})
	}

	t.Run("altered_check_same_columns", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openRawTestStore(t, path)
		ddl := tableDDL(t, s.db, "endpoint_settings")
		altered := strings.Replace(ddl, "hundred_k BETWEEN 1 AND 10", "hundred_k BETWEEN 0 AND 10", 1)
		if altered == ddl {
			t.Fatal("tamper did not change the CHECK")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", migrationDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DROP TABLE endpoint_settings;` + altered); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before := snapshotDB(t, path)
		beforePerm := dbPermissions(t, path)
		opened, err := Open(path)
		if opened != nil {
			opened.Close()
		}
		requireCode(t, err, CodeSchemaMalformed)
		requireSameSnapshot(t, before, snapshotDB(t, path))
		requireSamePermissions(t, beforePerm, dbPermissions(t, path))
		// The columns are unchanged, so the rejection is the authored-DDL check.
		db2, err := sql.Open("sqlite", readOnlyDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()
		got, err := tableColumnSpecs(context.Background(), db2, "endpoint_settings")
		if err != nil {
			t.Fatal(err)
		}
		want := expectedColumnsV2["endpoint_settings"]
		if !slices.Equal(got, want) {
			t.Fatalf("tamper changed columns unexpectedly: %v", got)
		}
	})
}

// legacyVersion1Validate reconstructs the pre-002 program's validation logic:
// only version 1 is known and the settings table must not exist. It is a
// test-local simulation, not a claim that a real old binary was executed.
func legacyVersion1Validate(ctx context.Context, q schemaQueryer) error {
	applied, err := appliedMigrations(ctx, q)
	if err != nil {
		return err
	}
	var current int64
	for _, a := range applied {
		if a.version != 1 {
			if a.version > 1 {
				return storeErr(CodeSchemaTooNew, "legacy version 1 program refuses schema %d", a.version)
			}
			return storeErr(CodeSchemaMalformed, "legacy version 1 program: unknown schema %d", a.version)
		}
		if a.checksum != migrations[0].checksum {
			return storeErr(CodeSchemaChecksumMismatch, "legacy version 1 program: checksum mismatch")
		}
		if a.version != current+1 {
			return storeErr(CodeSchemaMalformed, "legacy version 1 program: non-contiguous ledger")
		}
		current = a.version
	}
	tables, err := userTables(ctx, q)
	if err != nil {
		return err
	}
	if slices.Contains(tables, "endpoint_settings") {
		return storeErr(CodeSchemaTooNew, "legacy version 1 program: unexpected settings table")
	}
	return nil
}
