package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// routePolicyV8Store builds a genuine version-8 database with requests,
// attempts, decisions and usage-calendar rows, so migration 009 runs against
// real data.
func routePolicyV8Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:8] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func seedRoutePolicyData(t *testing.T, s *Store) {
	t.Helper()
	first, second := hotInput(500), hotInput(501)
	second.Binding.SessionHash = strings.Repeat("c", 64)
	second.Binding.EndpointID = "opendesign"
	// The fixture writes through the frozen version-8 SQL surface. The gate
	// projection follows the latest schema, so a later migration that appends
	// columns makes the current write API unusable against this older table
	// shape; the rows themselves are the same metadata.
	for _, in := range []TurnStartInput{first, second} {
		if _, err := s.db.Exec(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id) VALUES(?,?,?,?,?,?) ON CONFLICT(session_hash,endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,model_id=excluded.model_id,last_activity_at_ms=MAX(session_bindings.last_activity_at_ms,excluded.last_activity_at_ms)`, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.Binding.ModelID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state) VALUES(?,?,?,?,?,?,?,?,?,?,?,'inflight','no')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, in.RequestID, calendarDate(in.StartedAtMS)); err != nil {
			t.Fatal(err)
		}
	}
	for i, in := range []TurnStartInput{first, second} {
		provider := []string{"a", "b"}[i]
		if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,?,?,?,?,?,?,?,'inflight','no')`, in.RequestID, 1, provider, in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision, "initial", in.StartedAtMS); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE request_records SET attempt_count=1,failover_state='attempting',active_provider=? WHERE request_id=?", provider, in.RequestID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE request_records SET failover_skips=? WHERE request_id=?`, `[{"provider":"c","reason":"cooling_skip","retry_at_ms":null}]`, second.RequestID); err != nil {
		t.Fatal(err)
	}
	revision := strings.Repeat("b", 64)
	if _, err := s.db.Exec(`INSERT INTO request_decisions(request_id,trace_version,trace_state,admitted_provider,selected_provider,config_revision,selected_generation,source,trace_json) VALUES(?,?,?,?,?,?,?,?,?)`,
		first.RequestID, 1, "complete", "a", "a", revision, 1, "manual", `[{"path":"rules[0].when","kind":"weekday","matched":true}]`); err != nil {
		t.Fatal(err)
	}
	// StartTurn already wrote the request_days row; the day aggregate is seeded
	// only when absent so the counts below cover every calendar subtable.
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known) VALUES('2026-11-05',1,0,10,10,10,0,0,5,5,5,0,0,1)`); err != nil {
		t.Fatal(err)
	}
}

func TestMigration009FreshAndUpgrade(t *testing.T) {
	if latestVersion() < 9 {
		t.Fatal("migration 009 is not registered")
	}

	t.Run("fresh", func(t *testing.T) {
		s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		defer s.Close()
		if got := countRows(t, s, "SELECT COUNT(*) FROM route_pins"); got != 0 {
			t.Fatalf("route_pins rows: %d", got)
		}
		assertChildForeignKeys(t, s)
		assertNoForeignKeyViolations(t, s)
	})

	t.Run("upgrade", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		v8 := routePolicyV8Store(t, path)
		seedRoutePolicyData(t, v8)
		before := map[string]int{}
		for _, table := range []string{"request_records", "request_attempts", "request_decisions", "usage_calendar_request_days", "usage_calendar_days"} {
			before[table] = countRows(t, v8, "SELECT COUNT(*) FROM "+table)
		}
		assertChildForeignKeys(t, v8)
		v8.Close()

		s := openTestStore(t, path)
		defer s.Close()
		if got := countRows(t, s, "SELECT MAX(version) FROM schema_migrations"); got != int(latestVersion()) {
			t.Fatalf("version=%d want %d", got, latestVersion())
		}
		for table, want := range before {
			if got := countRows(t, s, "SELECT COUNT(*) FROM "+table); got != want {
				t.Fatalf("%s rows: got %d want %d", table, got, want)
			}
		}
		assertChildForeignKeys(t, s)
		assertNoForeignKeyViolations(t, s)
	})
}

// assertChildForeignKeys verifies the three child tables still carry a
// REFERENCES request_records foreign key in their authored definition text.
func assertChildForeignKeys(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{"request_decisions", "request_attempts", "usage_calendar_request_days"} {
		var sqlText string
		if err := s.db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name=?`, table).Scan(&sqlText); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sqlText, "REFERENCES request_records") {
			t.Fatalf("%s lost its parent foreign key: %s", table, sqlText)
		}
	}
}

func assertNoForeignKeyViolations(t *testing.T, s *Store) {
	t.Helper()
	rows, err := s.db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported violations")
	}
}

func TestMigration009StageFaultsRollBack(t *testing.T) {
	for _, stage := range []string{"pins_table", "records_attempt_count", "records_failover_skips", "attempts_rebuild", "attempts_indexes", "ledger", "final_validation", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			s := routePolicyV8Store(t, filepath.Join(t.TempDir(), "router.db"))
			defer s.Close()
			seedRoutePolicyData(t, s)
			before := migrationState(t, s, 8)
			reached := false
			err := s.applyMigrationWithHook(context.Background(), migrations[8], func(at string) error {
				if at == stage {
					reached = true
					return errors.New("PRIVATE_SENTINEL")
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if !reflect.DeepEqual(before, migrationState(t, s, 8)) {
				t.Fatal("partial migration changed the database")
			}
		})
	}
}

func TestMigration009NewerSchemaRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,?)`, latestVersion()+1, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	_, err := s.inspectSchema(context.Background())
	requireCode(t, err, CodeSchemaTooNew)
	s.Close()
	opened, err := Open(path)
	if opened != nil {
		opened.Close()
	}
	requireCode(t, err, CodeSchemaTooNew)
}

func TestRoutePinsLifecycle(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	defer s.Close()
	ctx := context.Background()

	expires := int64(2000)
	if err := s.PutRoutePin(ctx, RoutePin{EndpointID: "deepseek", ProviderID: "a", PinnedAtMS: 1000, ExpiresAtMS: &expires}); err != nil {
		t.Fatalf("put: %v", err)
	}
	pins, err := s.LoadRoutePins(ctx)
	if err != nil || len(pins) != 1 || pins[0].EndpointID != "deepseek" || pins[0].ProviderID != "a" || pins[0].ExpiresAtMS == nil || *pins[0].ExpiresAtMS != 2000 {
		t.Fatalf("load: %+v err=%v", pins, err)
	}

	// Same endpoint overwrites.
	if err := s.PutRoutePin(ctx, RoutePin{EndpointID: "deepseek", ProviderID: "b", PinnedAtMS: 1500}); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	pins, err = s.LoadRoutePins(ctx)
	if err != nil || len(pins) != 1 || pins[0].ProviderID != "b" || pins[0].ExpiresAtMS != nil {
		t.Fatalf("overwrite load: %+v err=%v", pins, err)
	}

	if err := s.PutRoutePin(ctx, RoutePin{EndpointID: "Bad/id", ProviderID: "a", PinnedAtMS: 1000}); err == nil {
		t.Fatal("invalid endpoint id accepted")
	}
	if err := s.PutRoutePin(ctx, RoutePin{EndpointID: "deepseek", ProviderID: "a", PinnedAtMS: 2000, ExpiresAtMS: &expires}); err == nil {
		t.Fatal("expiry before pin accepted")
	}

	if err := s.DeleteRoutePin(ctx, "deepseek"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := s.DeleteRoutePin(ctx, "deepseek"); err != nil {
		t.Fatal("delete of a missing row must succeed")
	}
	pins, err = s.LoadRoutePins(ctx)
	if err != nil || len(pins) != 0 {
		t.Fatalf("post-delete: %+v err=%v", pins, err)
	}

	if err := s.PutRoutePin(ctx, RoutePin{EndpointID: "deepseek", ProviderID: "a", PinnedAtMS: 1000, ExpiresAtMS: &expires}); err != nil {
		t.Fatal(err)
	}
	removed, err := s.DeleteExpiredRoutePins(ctx, 2500)
	if err != nil || removed != 1 {
		t.Fatalf("expired: removed=%d err=%v", removed, err)
	}
	removed, err = s.DeleteExpiredRoutePins(ctx, 1000)
	if err != nil || removed != 0 {
		t.Fatalf("not expired: removed=%d err=%v", removed, err)
	}
}

func TestAttemptsAcceptWideBoundAndSixteenSkips(t *testing.T) {
	s, in := attemptFixture(t)
	defer s.Close()
	ctx := context.Background()
	// The fifth send used to be refused; the unlimited plan records up to
	// MaxAttempts attempts, one per distinct provider.
	for n := int64(1); n <= 5; n++ {
		if err := s.StartAttempt(ctx, startedAttempt(in, n, "a")); err != nil {
			t.Fatalf("attempt %d: %v", n, err)
		}
	}
	if err := s.StartAttempt(ctx, startedAttempt(in, MaxAttempts+1, "a")); err == nil {
		t.Fatalf("attempt %d must be rejected", MaxAttempts+1)
	}
	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 5 {
		t.Fatalf("attempts: %d err=%v", len(rows), err)
	}

	for i := 0; i < MaxFailoverSkips; i++ {
		provider := string(rune('p')) + string(rune('a'+i))
		if err := s.RecordFailoverSkip(ctx, in.RequestID, provider, SkipReasonCooling, nil); err != nil {
			t.Fatalf("skip %d: %v", i+1, err)
		}
	}
	if err := s.RecordFailoverSkip(ctx, in.RequestID, "zz", SkipReasonCooling, nil); err == nil {
		t.Fatal("skip 17 must be rejected")
	}
}

func TestRetentionCascadeStillWorks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v8 := routePolicyV8Store(t, path)
	seedRoutePolicyData(t, v8)
	v8.Close()

	s := openTestStore(t, path)
	defer s.Close()
	in := hotInput(500)
	if _, err := s.db.Exec(`DELETE FROM request_records WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatalf("delete parent: %v", err)
	}
	for _, table := range []string{"request_attempts", "request_decisions", "usage_calendar_request_days"} {
		if got := countRows(t, s, "SELECT COUNT(*) FROM "+table+" WHERE request_id=?", in.RequestID); got != 0 {
			t.Fatalf("%s kept %d rows after parent delete", table, got)
		}
	}
	assertNoForeignKeyViolations(t, s)
}
