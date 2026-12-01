package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// allocation011Tables is the exact version-11 allocation table surface from
// plan C3. Keeping the expected names here lets the test fail on a missing,
// extra or reordered column without trusting the production expectation map.
var allocation011Tables = map[string][]string{
	"allocation_publication": {
		"singleton", "next_epoch", "active_disk_revision",
		"pending_base_disk_revision", "pending_candidate_disk_revision", "pending_rules_json",
	},
	"allocation_rule_epochs": {
		"endpoint_id", "group_id", "fingerprint", "epoch",
	},
	"allocation_bindings": {
		"session_hash", "endpoint_id", "group_id",
		"member_kind", "member_id", "rule_epoch", "revision",
	},
	"allocation_continuations": {
		"session_hash", "endpoint_id", "provider_id", "model_id", "head_request_id", "path_json",
	},
	"request_allocations": {
		"request_id", "record_json",
	},
}

// allocationV10Store builds a genuine version-10 database through the authored
// migrations so migration 011 runs against real rows written before it exists.
func allocationV10Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:10] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

// seedAllocationLegacyRows writes through the production version-10 paths so
// upgrade and interrupted-migration checks compare real request, binding,
// attempt, decision, pin and calendar bytes rather than synthetic strings.
func seedAllocationLegacyRows(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()

	// The version-10 fixture is seeded through the frozen version-10 SQL
	// surface: today's admission/finalization writers reference the version-12
	// answer-TPS columns, which do not exist on this pre-upgrade table shape.
	in := hotInput(700)
	in.Binding.SessionHash = strings.Repeat("c", 64)
	in.Binding.EndpointID = "legacy-route"
	seedAllocationLegacyRequest(t, s, in, "a")
	if _, err := s.db.Exec(`UPDATE request_records SET finished_at_ms=2000,duration_ms=1000,ttft_ms=100,status='completed',upstream_status=200,downstream_commit_state='yes',prompt_tokens=10,cached_tokens=2,output_tokens=5,usage_state='complete',dispatch_started=1,attempt_count=1,failover_state='used',active_provider='a',effective_provider='a',effective_upstream='upstream' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_attempts SET finished_at_ms=2000,ttft_ms=100,upstream_status=200,status='completed',downstream_commit_state='yes',prompt_tokens=10,cached_tokens=2,output_tokens=5,usage_state='complete',dispatch_started=1 WHERE request_id=? AND attempt_no=1`, in.RequestID); err != nil {
		t.Fatal(err)
	}

	other := hotInput(701)
	other.Binding.SessionHash = strings.Repeat("d", 64)
	other.Binding.EndpointID = "other-route"
	seedAllocationLegacyRequest(t, s, other, "b")

	if _, err := s.db.Exec(`INSERT INTO endpoint_selection(endpoint_id,provider_id,generation,selected_at_ms) VALUES('deepseek','a',1,1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO route_pins(endpoint_id,provider_id,pinned_at_ms) VALUES('deepseek','a',1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO request_decisions(request_id,trace_version,trace_state,admitted_provider,selected_provider,config_revision,selected_generation,source,trace_json) VALUES(?,?,?,?,?,?,?,?,?)`,
		in.RequestID, 1, "complete", "a", "a", strings.Repeat("b", 64), 1, "manual", `[{"path":"rules[0].when","kind":"weekday","matched":true}]`); err != nil {
		t.Fatal(err)
	}
	_ = ctx
}

// seedAllocationLegacyRequest writes one in-flight v10 request, its binding and
// the first attempt through frozen SQL so later writers cannot change the bytes
// an upgrade is compared against.
func seedAllocationLegacyRequest(t *testing.T, s *Store, in TurnStartInput, provider string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id,head_request_id) VALUES(?,?,?,?,?,?,?)`, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.Binding.ModelID, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,'inflight','no',0,'none','[]')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,1,?,?,?,?,'initial',?,'inflight','no')`, in.RequestID, provider, in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision, in.StartedAtMS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET attempt_count=1,failover_state='attempting',active_provider=? WHERE request_id=?`, provider, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, in.RequestID, calendarDate(in.StartedAtMS)); err != nil {
		t.Fatal(err)
	}
}

// allocationLegacyRows snapshots the version-10 tables only; the schema_migrations
// tail is compared through the ledger checksum checks instead.
func allocationLegacyRows(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	// SELECT * follows the live table shape, so the v10 comparison is made
	// through the frozen v10 column list that excludes the answer-TPS columns.
	for table, cols := range expectedColumnsV10 {
		query := `SELECT * FROM ` + table + ` ORDER BY 1,2`
		if table != "schema_migrations" {
			var names []string
			for _, c := range cols {
				names = append(names, c.name)
			}
			query = `SELECT ` + strings.Join(names, ",") + ` FROM ` + table + ` ORDER BY 1,2`
		} else {
			query = `SELECT * FROM schema_migrations WHERE version<=10 ORDER BY 1,2`
		}
		out[table] = dumpRows(t, s.db, query)
	}
	return out
}

func requireAllocation011Surface(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for table, want := range allocation011Tables {
		if got := countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table); got != 1 {
			t.Fatalf("missing allocation table %s: %d", table, got)
		}
		if got := tableColumns(t, s, table); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s columns = %v, want %v", table, got, want)
		}
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_publication`); got != 1 {
		t.Fatalf("publication singleton rows = %d", got)
	}
	var nextEpoch int64
	var active, base, candidate, rules any
	if err := s.db.QueryRow(`SELECT next_epoch,active_disk_revision,pending_base_disk_revision,pending_candidate_disk_revision,pending_rules_json FROM allocation_publication WHERE singleton=1`).Scan(&nextEpoch, &active, &base, &candidate, &rules); err != nil {
		t.Fatal(err)
	}
	if nextEpoch != 1 || active != nil || base != nil || candidate != nil || rules != nil {
		t.Fatalf("fresh publication = %d %v %v %v %v", nextEpoch, active, base, candidate, rules)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version=11 AND checksum=?`, migrations[10].checksum); got != 1 {
		t.Fatal("migration 011 ledger row missing")
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationMigration011Interrupted(t *testing.T) {
	ctx := context.Background()
	m, ok := migrationByVersion(11)
	if !ok {
		t.Fatal("migration 011 is not registered")
	}
	if len(m.stages) == 0 {
		t.Fatal("migration 011 is not staged")
	}
	stages := make([]string, 0, len(m.stages)+3)
	for _, stage := range m.stages {
		stages = append(stages, stage.name)
	}
	stages = append(stages, "ledger", "final_validation", "before_commit")

	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := allocationV10Store(t, path)
			seedAllocationLegacyRows(t, s)
			beforeRows := allocationLegacyRows(t, s)
			beforeState := migrationState(t, s, 10)

			reached := false
			err := s.applyMigrationWithHook(ctx, m, func(at string) error {
				if at == stage {
					reached = true
					return errors.New("PRIVATE_SENTINEL")
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if !reflect.DeepEqual(beforeState, migrationState(t, s, 10)) {
				t.Fatal("interrupted migration changed the version-10 database")
			}
			if got := latestVersionApplied(t, s); got != 10 {
				t.Fatalf("interrupted ledger version = %d, want 10", got)
			}
			if err := validateSchemaSurface(ctx, s.db, 10); err != nil {
				t.Fatalf("interrupted database no longer validates as v10: %v", err)
			}
			if _, err := s.db.Exec(`SELECT 1 FROM allocation_publication`); err == nil {
				t.Fatal("interrupted migration left a partial allocation table")
			}

			// A restart must complete the same migration from the rolled-back state.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := openTestStore(t, path)
			if got := latestVersionApplied(t, restarted); got != latestVersion() {
				t.Fatalf("restarted ledger version = %d, want %d", got, latestVersion())
			}
			requireAllocation011Surface(t, restarted)
			if got := allocationLegacyRows(t, restarted); !reflect.DeepEqual(beforeRows, got) {
				t.Fatal("upgrade changed legacy request/provider/model/attempt/usage rows")
			}
		})
	}
}

func TestAllocationSchemaRefusesForeignShape(t *testing.T) {
	ctx := context.Background()
	if _, ok := migrationByVersion(11); !ok {
		t.Fatal("migration 011 is not registered")
	}

	t.Run("fresh exact surface", func(t *testing.T) {
		s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		requireAllocation011Surface(t, s)
		for i, m := range migrations[:10] {
			if got := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version=? AND checksum=?`, int64(i+1), m.checksum); got != 1 {
				t.Fatalf("legacy ledger version %d changed", i+1)
			}
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`); got != int(latestVersion()) {
			t.Fatalf("ledger rows = %d, want %d", got, latestVersion())
		}
		// Migrations 012, 013 and 014 add only their own explicit indexes; the
		// latest surface is still exactly the expected set for allocation.
		if !sameStringSet(indexNames(t, s), mapKeys(expectedIndexes)) {
			t.Fatal("explicit index surface differs from the expected latest set")
		}
	})

	t.Run("sql constraints", func(t *testing.T) {
		s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		in := hotInput(710)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		mustExec(t, s, `INSERT INTO endpoint_selection(endpoint_id,provider_id,generation,selected_at_ms) VALUES('deepseek','a',1,1000)`)

		if _, err := s.db.Exec(`INSERT INTO allocation_publication(singleton,next_epoch) VALUES(2,1)`); err == nil {
			t.Fatal("second publication singleton accepted")
		}
		if _, err := s.db.Exec(`UPDATE allocation_publication SET next_epoch=0 WHERE singleton=1`); err == nil {
			t.Fatal("zero next_epoch accepted")
		}
		if _, err := s.db.Exec(`UPDATE allocation_publication SET pending_base_disk_revision=? WHERE singleton=1`, strings.Repeat("a", 64)); err == nil {
			t.Fatal("partial pending publication journal accepted")
		}
		if _, err := s.db.Exec(`UPDATE allocation_publication SET next_epoch=9223372036854775807 WHERE singleton=1`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE allocation_publication SET next_epoch=next_epoch+1 WHERE singleton=1`); err == nil {
			t.Fatal("next_epoch overflow accepted")
		}
		if _, err := s.db.Exec(`UPDATE allocation_publication SET next_epoch=1 WHERE singleton=1`); err != nil {
			t.Fatal(err)
		}

		if _, err := s.db.Exec(`INSERT INTO allocation_rule_epochs(endpoint_id,group_id,fingerprint,epoch) VALUES('deepseek','g',?,0)`, strings.Repeat("a", 64)); err == nil {
			t.Fatal("non-positive rule epoch accepted")
		}
		if _, err := s.db.Exec(`INSERT INTO allocation_rule_epochs(endpoint_id,group_id,fingerprint,epoch) VALUES('deepseek','g','not-a-digest',1)`); err == nil {
			t.Fatal("non-hex rule fingerprint accepted")
		}
		if _, err := s.db.Exec(`INSERT INTO allocation_rule_epochs(endpoint_id,group_id,fingerprint,epoch) VALUES('deepseek','g',?,1)`, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO allocation_rule_epochs(endpoint_id,group_id,fingerprint,epoch) VALUES('deepseek','g',?,2)`, strings.Repeat("b", 64)); err == nil {
			t.Fatal("duplicate rule epoch key accepted")
		}

		binding := `INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`
		hash, endpoint := in.Binding.SessionHash, in.Binding.EndpointID
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "other", "a", 1, 1); err == nil {
			t.Fatal("unknown member kind accepted")
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "provider", "a", 1, 0); err == nil {
			t.Fatal("zero binding revision accepted")
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "provider", "a", 0, 1); err == nil {
			t.Fatal("zero binding rule epoch accepted")
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "provider", "Bad ID", 1, 1); err == nil {
			t.Fatal("invalid member slug accepted")
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "provider", "a", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "other", "provider", "a", 1, 1); err != nil {
			t.Fatalf("same provider member must be allowed in another group: %v", err)
		}
		if _, err := s.db.Exec(binding, hash, endpoint, "g", "group", "h", 1, 2); err == nil {
			t.Fatal("duplicate binding key accepted")
		}

		continuation := `INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?)`
		head := in.RequestID
		if _, err := s.db.Exec(continuation, hash, endpoint, "a", in.Binding.ModelID, head, `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(continuation, hash, endpoint, "a", in.Binding.ModelID, head, `{`); err == nil {
			t.Fatal("invalid continuation JSON accepted")
		}

		allocation := `INSERT INTO request_allocations(request_id,record_json) VALUES(?,?)`
		if _, err := s.db.Exec(allocation, in.RequestID, `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(allocation, testID("missing-parent"), `{}`); err == nil {
			t.Fatal("allocation without a parent request accepted")
		}
		if _, err := s.db.Exec(allocation, in.RequestID, `not-json`); err == nil {
			t.Fatal("invalid allocation record JSON accepted")
		}
	})

	t.Run("bypassed checks", func(t *testing.T) {
		cases := []struct {
			name   string
			insert func(*testing.T, *sql.Conn, *Store)
		}{
			{
				name: "negative revision",
				insert: func(t *testing.T, conn *sql.Conn, s *Store) {
					if _, err := conn.ExecContext(ctx, `INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`, strings.Repeat("c", 64), "legacy-route", "g", "provider", "a", 1, 0); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "overlong path",
				insert: func(t *testing.T, conn *sql.Conn, s *Store) {
					path := `{"payload":"` + strings.Repeat("x", 65536) + `"}`
					if _, err := conn.ExecContext(ctx, `INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?)`, strings.Repeat("c", 64), "legacy-route", "a", "deepseek-v4.1-flash", testID("head"), path); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "invalid record json",
				insert: func(t *testing.T, conn *sql.Conn, s *Store) {
					if _, err := conn.ExecContext(ctx, `INSERT INTO request_allocations(request_id,record_json) VALUES(?,?)`, hotInput(700).RequestID, `{`); err != nil {
						t.Fatal(err)
					}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
				seedAllocationLegacyRows(t, s)
				conn, err := s.db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
					t.Fatal(err)
				}
				tc.insert(t, conn, s)
				if err := validateSchemaSurface(ctx, conn, 11); err == nil {
					t.Fatal("bypassed CHECK row was accepted by schema validation")
				}
			})
		}
	})

	altered := []struct {
		name string
		sql  string
	}{
		{
			name: "check",
			sql: `DROP TABLE allocation_bindings;
CREATE TABLE allocation_bindings (
    session_hash TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    group_id TEXT NOT NULL,
    member_kind TEXT NOT NULL CHECK(typeof(member_kind)='text' AND member_kind IN ('provider','group','foreign')),
    member_id TEXT NOT NULL,
    rule_epoch INTEGER NOT NULL,
    revision INTEGER NOT NULL,
    PRIMARY KEY(session_hash,endpoint_id,group_id)
);`,
		},
		{
			name: "pk",
			sql: `DROP TABLE allocation_rule_epochs;
CREATE TABLE allocation_rule_epochs (
    endpoint_id TEXT NOT NULL,
    group_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    PRIMARY KEY(endpoint_id)
);`,
		},
		{
			name: "column",
			sql:  `ALTER TABLE allocation_publication ADD COLUMN extra TEXT`,
		},
		{
			name: "null",
			sql: `DROP TABLE allocation_continuations;
CREATE TABLE allocation_continuations (
    session_hash TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    model_id TEXT NOT NULL,
    head_request_id TEXT,
    path_json TEXT NOT NULL,
    PRIMARY KEY(session_hash,endpoint_id)
);`,
		},
		{
			name: "type",
			sql: `DROP TABLE request_allocations;
CREATE TABLE request_allocations (
    request_id TEXT NOT NULL,
    record_json BLOB NOT NULL,
    PRIMARY KEY(request_id)
);`,
		},
	}
	for _, tc := range altered {
		t.Run("alter/"+tc.name, func(t *testing.T) {
			s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			mustExec(t, s, tc.sql)
			if err := validateSchemaSurface(ctx, s.db, 11); err == nil {
				t.Fatal("foreign table shape accepted")
			}
		})
	}

	t.Run("foreign object", func(t *testing.T) {
		s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		mustExec(t, s, `CREATE TABLE foreign_extra(value TEXT)`)
		if err := validateSchemaSurface(ctx, s.db, 11); err == nil {
			t.Fatal("foreign table accepted")
		}
	})
}

func TestAllocationUpgradeDoesNotBackfillBindings(t *testing.T) {
	ctx := context.Background()
	if _, ok := migrationByVersion(11); !ok {
		t.Fatal("migration 011 is not registered")
	}
	path := filepath.Join(t.TempDir(), "router.db")
	v10 := allocationV10Store(t, path)
	seedAllocationLegacyRows(t, v10)
	beforeRows := allocationLegacyRows(t, v10)
	beforeDDL := map[string]string{}
	for table := range expectedColumnsV10 {
		beforeDDL[table] = tableDDL(t, v10.db, table)
	}
	beforeIndexes := indexDefinitions(t, v10.db)
	if err := v10.Close(); err != nil {
		t.Fatal(err)
	}

	s := openTestStore(t, path)
	if got := latestVersionApplied(t, s); got != latestVersion() {
		t.Fatalf("upgraded version = %d, want %d", got, latestVersion())
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`); got != int(latestVersion()) {
		t.Fatalf("upgraded ledger rows = %d, want %d", got, latestVersion())
	}
	requireAllocation011Surface(t, s)
	if got := allocationLegacyRows(t, s); !reflect.DeepEqual(beforeRows, got) {
		t.Fatal("upgrade changed legacy request/provider/model/attempt/usage rows")
	}
	// 012 appends nullable answer-TPS columns; 015 re-appends
	// request_records.attempt_count and rebuilds the attempt and
	// calendar/UTC parent-child pairs under widened bounds. Those tables are
	// compared against their authored latest DDL instead; everything else must
	// keep its version-10 text.
	rebuilt := map[string]bool{
		"request_records": true, "request_attempts": true,
		"usage_calendar_groups": true, "usage_calendar_units": true,
		"usage_utc_groups": true, "usage_utc_units": true,
	}
	for table, want := range beforeDDL {
		if rebuilt[table] {
			continue
		}
		if got := tableDDL(t, s.db, table); got != want {
			t.Fatalf("legacy table %s DDL changed", table)
		}
	}
	for table := range rebuilt {
		if got := tableDDL(t, s.db, table); got != authoredDDLByVersion[latestVersion()][table] {
			t.Fatalf("%s authored DDL after %d = %s", table, latestVersion(), got)
		}
	}
	if got := indexDefinitions(t, s.db); !legacyIndexesPreserved(beforeIndexes, got) {
		t.Fatal("upgrade changed legacy index definitions")
	}

	for _, table := range []string{"allocation_rule_epochs", "allocation_bindings", "allocation_continuations", "request_allocations"} {
		if got := countRows(t, s, `SELECT COUNT(*) FROM `+table); got != 0 {
			t.Fatalf("%s was backfilled with %d rows", table, got)
		}
	}

	var provider, model string
	var head sql.NullString
	if err := s.db.QueryRow(`SELECT provider_id,model_id,head_request_id FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, strings.Repeat("c", 64), "legacy-route").Scan(&provider, &model, &head); err != nil {
		t.Fatal(err)
	}
	if provider != "a" || model != "deepseek-v4.1-flash" || !head.Valid {
		t.Fatalf("legacy provider/model binding changed: %s %s %v", provider, model, head)
	}
	record, readErr := s.LoadAllocationRecord(ctx, hotInput(700).RequestID)
	if readErr != nil || record != nil {
		t.Fatalf("legacy request allocation read = %+v, %v; want nil, nil", record, readErr)
	}

	if got, want := FormatIdentity(), "sqlite-schema-v"+strconv.FormatInt(latestVersion(), 10); got != want {
		t.Fatalf("format identity = %q, want %q", got, want)
	}
	if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,?)`, latestVersion()+1, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	_, err := s.inspectSchema(ctx)
	requireCode(t, err, CodeSchemaTooNew)
}

// TestAllocationMigration011RefusesMissingAllocationTable keeps corruption
// explicit: a version-11 ledger without request_allocations must not read as
// "no allocation", and the next Open must refuse it instead of accepting or
// migrating the damaged surface.
func TestAllocationMigration011RefusesMissingAllocationTable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	requestID := hotInput(720).RequestID
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE request_allocations`); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAllocationRecordRow(ctx, db, requestID); err == nil {
		t.Fatal("missing request_allocations read as no allocation")
	} else {
		requireCode(t, err, CodeTelemetryUnavailable)
	}
	opened, err := Open(path)
	if opened != nil {
		opened.Close()
	}
	if err == nil {
		t.Fatal("reopen accepted a version-11 database without request_allocations")
	}
	requireCode(t, err, CodeSchemaMalformed)
}
