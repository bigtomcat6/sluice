package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// calendarV9Store builds a genuine version-9 database through the authored
// migrations. Archive rows are seeded with fixed version-9 SQL below because
// today's admission and finalization paths write version-11 allocation metadata.
func calendarV9Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:9] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

const (
	calendarFixtureDay            = "2026-11-01"
	calendarFixtureFingerprintSQL = "X'000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f'"
	calendarFixtureSession        = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	calendarFixtureUnitColumns    = "date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown"
)

// seedCalendarTwoAttemptUnits writes the post-retention calendar rows for one
// logical request with two archived dispatch units. The rows mirror the
// production archive output, but are written directly through the frozen
// version-9 SQL surface: a later append-only migration changes the current
// read projection, which is only valid against the latest table shape. The
// upgrade comparison still proves migration 010 preserves the calendar content.
func seedCalendarTwoAttemptUnits(t *testing.T, s *Store) {
	t.Helper()
	for _, stmt := range []string{
		`UPDATE usage_calendar_meta SET enabled_date='` + calendarFixtureDay + `',high_water_date='` + calendarFixtureDay + `' WHERE singleton=1`,
		`INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('` + calendarFixtureDay + `',1,0,10,1,2,1,0,5,1,2,1,0,1,1)`,
		`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES('` + calendarFixtureDay + `',` + calendarFixtureFingerprintSQL + `,'calendar010','completed',NULL,'` + calendarFixtureSession + `','[["chain-1","calendar-model"],["chain-2","calendar-model"]]',1)`,
		`INSERT INTO usage_calendar_units(` + calendarFixtureUnitColumns + `) VALUES('` + calendarFixtureDay + `',` + calendarFixtureFingerprintSQL + `,0,'chain-1','calendar-model',0,0,1,1,0,0,0,1,1,0,0,1)`,
		`INSERT INTO usage_calendar_units(` + calendarFixtureUnitColumns + `) VALUES('` + calendarFixtureDay + `',` + calendarFixtureFingerprintSQL + `,1,'chain-2','calendar-model',10,1,1,0,0,5,1,1,0,0,1,0)`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed version-9 calendar fixture: %v", err)
		}
	}

	if got := latestVersionApplied(t, s); got != 9 {
		t.Fatalf("fixture ledger version = %d, want 9", got)
	}
	if err := validateSchemaSurface(context.Background(), s.db, 9); err != nil {
		t.Fatalf("fixture is not a complete version-9 schema: %v", err)
	}
	if got := countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_units"); got != 2 {
		t.Fatalf("calendar units = %d, want 2", got)
	}
	if got := countRows(t, s, "SELECT MIN(ordinal) FROM usage_calendar_units"); got != 0 {
		t.Fatalf("minimum ordinal = %d, want 0", got)
	}
	if got := countRows(t, s, "SELECT MAX(ordinal) FROM usage_calendar_units"); got != 1 {
		t.Fatalf("maximum ordinal = %d, want 1", got)
	}
	var dayInput, dayInputUnknown, dayOutput, dayBothKnown, dayTokensUnknown int
	if err := s.db.QueryRow(`SELECT input_sum,input_unknown,output_sum,both_known,tokens_unknown FROM usage_calendar_days WHERE date=?`, calendarFixtureDay).Scan(&dayInput, &dayInputUnknown, &dayOutput, &dayBothKnown, &dayTokensUnknown); err != nil {
		t.Fatal(err)
	}
	if dayInput != 10 || dayInputUnknown != 1 || dayOutput != 5 || dayBothKnown != 1 || dayTokensUnknown != 1 {
		t.Fatalf("archive day totals = %d/%d/%d/%d/%d, want input/unknown/output/both/unknown 10/1/5/1/1", dayInput, dayInputUnknown, dayOutput, dayBothKnown, dayTokensUnknown)
	}
	var unknownInput, unknownTokens int
	if err := s.db.QueryRow(`SELECT input_unknown,tokens_unknown FROM usage_calendar_units WHERE date=? AND ordinal=0`, calendarFixtureDay).Scan(&unknownInput, &unknownTokens); err != nil {
		t.Fatal(err)
	}
	if unknownInput != 1 || unknownTokens != 1 {
		t.Fatalf("failed-attempt unit unknown counters = %d/%d, want 1/1", unknownInput, unknownTokens)
	}
	var inputSum, outputSum, bothKnown int
	if err := s.db.QueryRow(`SELECT input_sum,output_sum,both_known FROM usage_calendar_units WHERE date=? AND ordinal=1`, calendarFixtureDay).Scan(&inputSum, &outputSum, &bothKnown); err != nil {
		t.Fatal(err)
	}
	if inputSum != 10 || outputSum != 5 || bothKnown != 1 {
		t.Fatalf("completed-attempt unit totals = %d/%d/%d, want 10/5/1", inputSum, outputSum, bothKnown)
	}
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_units(`+calendarFixtureUnitColumns+`) VALUES(?,`+calendarFixtureFingerprintSQL+`,2,'chain-3','calendar-model',0,0,0,0,0,0,0,0,0,0,0,0)`, calendarFixtureDay); err == nil {
		t.Fatal("version-9 calendar accepted ordinal 2")
	}
}

func calendarTableOrder(table string) string {
	switch table {
	case "usage_calendar_units":
		return "1,2,3"
	case "usage_calendar_groups":
		return "1,2"
	default:
		return "1"
	}
}

func dumpCalendarTables(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, table := range []string{"usage_calendar_meta", "usage_calendar_request_days", "usage_calendar_days", "usage_calendar_groups", "usage_calendar_units"} {
		out[table] = dumpRows(t, s.db, "SELECT * FROM "+table+" ORDER BY "+calendarTableOrder(table))
	}
	return out
}

func requireCalendarUnitsShape(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	var sqlText string
	if err := s.db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='usage_calendar_units'`).Scan(&sqlText); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sqlText, "REFERENCES usage_calendar_groups") {
		t.Fatalf("usage_calendar_units lost its parent foreign key: %s", sqlText)
	}
	rows, err := s.db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported violations")
	}
	cols, err := tableColumnSpecs(ctx, s.db, "usage_calendar_units")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cols, calendarColumns["usage_calendar_units"]) {
		t.Fatalf("usage_calendar_units columns differ: got %+v", cols)
	}
}

func TestMigration010FreshAndUpgrade(t *testing.T) {
	wantVersion := int(latestVersion())

	t.Run("fresh", func(t *testing.T) {
		s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		if got := countRows(t, s, "SELECT COUNT(*) FROM schema_migrations"); got != wantVersion {
			t.Fatalf("migration ledger rows = %d, want %d", got, wantVersion)
		}
		if got := countRows(t, s, "SELECT COALESCE(MAX(version),0) FROM schema_migrations"); got != wantVersion {
			t.Fatalf("migration ledger version = %d, want %d", got, wantVersion)
		}
		if got := countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_units"); got != 0 {
			t.Fatalf("fresh units = %d", got)
		}
		requireCalendarUnitsShape(t, s)

		// A fresh migrated database accepts the last recorded attempt ordinal
		// and still refuses one beyond the frozen plan at the SQL boundary.
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		signature := `[["a","m"]]`
		if _, err := tx.Exec(`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES('2026-11-01',zeroblob(32),'ep','completed',NULL,?,?,1)`, strings.Repeat("c", 64), signature); err != nil {
			t.Fatal(err)
		}
		unitInsert := `INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',zeroblob(32),?,'d','m',0,0,0,0,0,0,0,0,0,0,0,0)`
		if _, err := tx.Exec(unitInsert, MaxAttempts-1); err != nil {
			t.Fatalf("ordinal %d rejected: %v", MaxAttempts-1, err)
		}
		if _, err := tx.Exec(unitInsert, MaxAttempts); err == nil {
			t.Fatalf("ordinal %d accepted", MaxAttempts)
		}
	})

	t.Run("upgrade", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		v9 := calendarV9Store(t, path)
		seedCalendarTwoAttemptUnits(t, v9)
		before := dumpCalendarTables(t, v9)
		requireCalendarUnitsShape(t, v9)
		if err := v9.Close(); err != nil {
			t.Fatal(err)
		}

		s := openTestStore(t, path)
		if got := countRows(t, s, "SELECT COALESCE(MAX(version),0) FROM schema_migrations"); got != wantVersion {
			t.Fatalf("upgraded version = %d, want %d", got, wantVersion)
		}
		after := dumpCalendarTables(t, s)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("migration 010 changed calendar row content")
		}
		requireCalendarUnitsShape(t, s)

		// The same upgraded group now accepts the last two recorded ordinals and
		// still refuses one past the bound. The inserts roll back so the compared
		// archive stays intact.
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		unitInsert := `INSERT INTO usage_calendar_units(` + calendarFixtureUnitColumns + `) VALUES(?,` + calendarFixtureFingerprintSQL + `,?,'d','m',0,0,0,0,0,0,0,0,0,0,0,0)`
		for _, ordinal := range []int64{MaxAttempts - 2, MaxAttempts - 1} {
			if _, err := tx.Exec(unitInsert, calendarFixtureDay, ordinal); err != nil {
				t.Fatalf("upgraded calendar rejected ordinal %d: %v", ordinal, err)
			}
		}
		if _, err := tx.Exec(unitInsert, calendarFixtureDay, MaxAttempts); err == nil {
			t.Fatalf("upgraded calendar accepted ordinal %d", MaxAttempts)
		}
	})
}

func TestMigration010StageFaultsRollBack(t *testing.T) {
	ctx := context.Background()
	m, ok := migrationByVersion(10)
	if !ok {
		t.Fatal("migration 010 is not registered")
	}
	var stages []string
	for _, stage := range m.stages {
		stages = append(stages, stage.name)
	}
	if len(stages) == 0 {
		t.Fatal("migration 010 has no stages")
	}
	stages = append(stages, "ledger", "final_validation", "before_commit")
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			s := calendarV9Store(t, filepath.Join(t.TempDir(), "router.db"))
			defer s.Close()
			seedCalendarTwoAttemptUnits(t, s)
			before := migrationState(t, s, 9)
			reached := false
			err := s.applyMigrationWithHook(ctx, m, func(at string) error {
				if at == stage {
					reached = true
					return fmt.Errorf("PRIVATE_SENTINEL")
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if !reflect.DeepEqual(before, migrationState(t, s, 9)) {
				t.Fatal("partial migration changed the database")
			}
			if latestVersionApplied(t, s) != 9 {
				t.Fatal("failed migration changed the ledger")
			}
		})
	}
}

// TestMigration010NewerSchemaRejected is a preexisting refusal guard: the
// unknown-tail rule already refuses a newer ledger without mutation. It is
// rechecked here because the new known tail version moved from 9 to 10.
func TestMigration010NewerSchemaRejected(t *testing.T) {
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

// TestCalendarSQLOrdinalMatchesMaxAttempts keeps the authored SQL literal and
// the Go attempt bound in sync. Migration 010 is frozen at the old fourth-send
// bound; 015 is the authored widening that must track the Go constant.
func TestCalendarSQLOrdinalMatchesMaxAttempts(t *testing.T) {
	bound := regexp.MustCompile(`ordinal BETWEEN 0 AND ([0-9]+)`)
	frozen, err := migrationFS.ReadFile("migrations/010_usage_calendar_attempts.sql")
	if err != nil {
		t.Fatalf("migration 010 SQL: %v", err)
	}
	if got := bound.FindAllStringSubmatch(string(frozen), -1); len(got) != 1 || got[0][1] != "3" {
		t.Fatalf("frozen 010 ordinal bounds = %v, want exactly one legacy bound of 3", got)
	}
	raw, err := migrationFS.ReadFile("migrations/015_unlimited_attempts.sql")
	if err != nil {
		t.Fatalf("migration 015 SQL: %v", err)
	}
	matches := bound.FindAllStringSubmatch(string(raw), -1)
	if len(matches) != 4 {
		t.Fatalf("widened ordinal bounds = %v, want one per rebuilt calendar/UTC unit table", matches)
	}
	for _, match := range matches {
		if got, err := strconv.Atoi(match[1]); err != nil || got != MaxAttempts-1 {
			t.Fatalf("SQL ordinal upper bound = %q, Go MaxAttempts-1 = %d", match[1], MaxAttempts-1)
		}
	}
}

// TestCalendarSignatureMaximumWideBound proves the compact JSON bound: 1041
// pairs of 64 ASCII-character IDs encode to 141577 bytes, exactly the widened
// column bound, and the widened schema accepts that whole row set.
func TestCalendarSignatureMaximumWideBound(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	const day = "2026-11-01"
	pairs := make([][2]string, MaxAttempts)
	for i := range pairs {
		pairs[i] = [2]string{fmt.Sprintf("%064d", i), fmt.Sprintf("%064d", i)}
	}
	signature, err := json.Marshal(pairs)
	if err != nil {
		t.Fatal(err)
	}
	// Hand-derived compact encoding: 1041*(2+64+1+64+1) + 1040 separators + two
	// outer brackets = 140535+1040+2 = 141577.
	if got := len(signature); got != 141577 {
		t.Fatalf("signature bytes = %d, want 141577", got)
	}
	if got := len(signature); got > MaxAttempts*135+MaxAttempts-1+2 {
		t.Fatalf("signature bytes = %d exceeds the column bound", got)
	}
	fingerprint := []byte(strings.Repeat("f", 32))
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES(?,?, 'ep','completed',NULL,?,?,1)`, day, fingerprint, strings.Repeat("c", 64), string(signature)); err != nil {
		t.Fatalf("widest signature rejected: %v", err)
	}
	for i, pair := range pairs {
		if _, err := tx.Exec(`INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES(?,?,?,?,?,0,0,0,0,0,0,0,0,0,0,0,0)`, day, fingerprint, i, pair[0], pair[1]); err != nil {
			t.Fatalf("unit ordinal %d rejected: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatalf("maximum-width calendar signature rejected: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE usage_calendar_groups SET unit_signature=? WHERE date=?`, string(signature)+" ", day); err == nil {
		t.Fatal("over-bound signature accepted at the SQL boundary")
	}
}

// TestCalendarValidatorRejectsOverBoundPairsAndOrdinal is a post-migration
// guard: CHECK constraints can be bypassed by a foreign writer, so the Go row
// validator must still reject a pair count and an ordinal past the widened
// bound.
func TestCalendarValidatorRejectsOverBoundPairsAndOrdinal(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	const day = "2026-11-01"
	tooMany := make([][2]string, MaxAttempts+1)
	for i := range tooMany {
		tooMany[i] = [2]string{"a", "m"}
	}
	raw, err := json.Marshal(tooMany)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := []byte(strings.Repeat("e", 32))
	if _, err := conn.ExecContext(ctx, `INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES(?,?, 'ep','completed',NULL,?,?,1)`, day, fingerprint, strings.Repeat("c", 64), string(raw)); err != nil {
		t.Fatalf("seed over-bound signature: %v", err)
	}
	if err := validateCalendarRows(ctx, conn, "usage_calendar_groups"); err == nil {
		t.Fatalf("%d unit-signature pairs accepted", len(tooMany))
	} else {
		requireCode(t, err, CodeSchemaMalformed)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES(?,?,?,'e','m',0,0,0,0,0,0,0,0,0,0,0,0)`, day, fingerprint, MaxAttempts); err != nil {
		t.Fatal(err)
	}
	if err := validateCalendarRows(ctx, conn, "usage_calendar_units"); err == nil {
		t.Fatalf("ordinal %d accepted by the Go validator", MaxAttempts)
	} else {
		requireCode(t, err, CodeSchemaMalformed)
	}
}

// TestCalendarValidatorBooleanBoundsStayStrict is a preexisting guard: widening
// the ordinal bound must not also widen fields that still mean 0 or 1.
func TestCalendarValidatorBooleanBoundsStayStrict(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, set string }{
		{"filtered_pruned", "filtered_pruned=2"},
		{"input_overflow", "input_overflow=2"},
		{"output_overflow", "output_overflow=-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			conn, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',1,0,0,0,0,0,0,0,0,0,0,0,0,0)`); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `UPDATE usage_calendar_days SET `+tc.set+` WHERE date='2026-11-01'`); err != nil {
				t.Fatal(err)
			}
			if err := validateCalendarRows(ctx, conn, "usage_calendar_days"); err == nil {
				t.Fatalf("%s accepted", tc.name)
			} else {
				requireCode(t, err, CodeSchemaMalformed)
			}
		})
	}
}

// calendarRetentionChain writes one n-attempt parent through the production
// admission, attempt and finalization paths. Providers are prefixed so a
// calendar provider filter can select one specific attempt number.
func calendarRetentionChain(t *testing.T, s *Store, n int, prefix string, started int64) TurnRequestRecord {
	t.Helper()
	ctx := context.Background()
	in := usageStartInput(40000+n, "calendar-ret", prefix+"-1", "calendar-model", started)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	var last AttemptOutcome
	for i := 1; i <= n; i++ {
		provider := fmt.Sprintf("%s-%d", prefix, i)
		usageAddAttempt(t, s, in, int64(i), provider, started+int64(i*100))
		status, commit, upstream, usage := "failed", "no", int64(503), CompletionUsage{}
		if i == n {
			status, commit, upstream, usage = "completed", "yes", 200, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete")
		}
		last = AttemptOutcome{
			RequestID: in.RequestID, Number: int64(i), FinishedAtMS: started + int64(i*100+50),
			Status: status, CommitState: commit, UpstreamStatus: &upstream, TTFTMS: ptrI(20),
			Usage: usage, DispatchStarted: boolPtr(true),
		}
		if err := s.FinishAttempt(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	provider := fmt.Sprintf("%s-%d", prefix, n)
	if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(started + int64(n*100+100)), Status: "completed",
			CommitState: "yes", DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
			Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"),
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &in.UpstreamModel, State: "used",
	}); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestUTCSignatureMaximumWideBound mirrors the calendar bound on the UTC cache:
// the widened 141577-byte signature and ordinal 1040 are accepted, while one
// extra pair (141713 bytes) is rejected at the SQL boundary.
func TestUTCSignatureMaximumWideBound(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	bucket := usageFactBucketStart(usageFixtureBaseMS)
	pairs := make([][2]string, MaxAttempts)
	for i := range pairs {
		pairs[i] = [2]string{fmt.Sprintf("%064d", i), fmt.Sprintf("%064d", i)}
	}
	signature, err := json.Marshal(pairs)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(signature); got != 141577 {
		t.Fatalf("UTC signature bytes = %d, want 141577", got)
	}
	fingerprint := []byte(strings.Repeat("d", 32))
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO usage_utc_groups(bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats) VALUES(?,?,'ep','completed',NULL,?,?,'{}')`,
		bucket, fingerprint, strings.Repeat("c", 64), string(signature)); err != nil {
		t.Fatalf("widest UTC signature rejected: %v", err)
	}
	for i, pair := range pairs {
		if _, err := tx.Exec(`INSERT INTO usage_utc_units(bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats) VALUES(?,?,?,?,?,'{}')`,
			bucket, fingerprint, i, pair[0], pair[1]); err != nil {
			t.Fatalf("UTC unit ordinal %d rejected: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatalf("maximum-width UTC signature rejected: %v", err)
	}
	over := make([][2]string, MaxAttempts+1)
	copy(over, pairs)
	over[len(pairs)] = [2]string{fmt.Sprintf("%064d", 0), fmt.Sprintf("%064d", 0)}
	raw, err := json.Marshal(over)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(raw); got != 141713 {
		t.Fatalf("over-bound UTC signature bytes = %d, want 141713", got)
	}
	if _, err := s.db.Exec(`UPDATE usage_utc_groups SET unit_signature=? WHERE bucket_start_ms=?`, string(raw), bucket); err == nil {
		t.Fatal("over-bound UTC signature accepted at the SQL boundary")
	}
}

func TestRetentionArchivesOneToFiveAttempts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	prefixes := map[int]string{1: "one", 2: "two", 3: "three", 4: "four", 5: "five"}
	for n := 1; n <= 5; n++ {
		calendarRetentionChain(t, s, n, prefixes[n], usageFixtureBaseMS)
	}
	now := int64(usageFixtureBaseMS + 15*testDayMS)
	for {
		n, err := s.RunRetention(ctx, now)
		if err != nil {
			t.Fatalf("retention with one-to-five attempt requests: %v", err)
		}
		if n == 0 {
			break
		}
	}
	if got := countRows(t, s, "SELECT COUNT(*) FROM request_records"); got != 0 {
		t.Fatalf("retained requests = %d, want 0", got)
	}
	bucket := usageFactBucketStart(usageFixtureBaseMS)
	if got := countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups WHERE bucket_start_ms=?", bucket); got != 5 {
		t.Fatalf("UTC archive groups = %d, want 5", got)
	}

	rows, err := s.db.Query(`SELECT fingerprint,unit_signature,parent_stats FROM usage_utc_groups WHERE bucket_start_ms=? ORDER BY fingerprint`, bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	lengths := map[int]bool{}
	var signatures [][][]*string
	for rows.Next() {
		var fingerprint []byte
		var signature, parentRaw string
		if err := rows.Scan(&fingerprint, &signature, &parentRaw); err != nil {
			t.Fatal(err)
		}
		parent, err := decodeUsageParentFact(parentRaw)
		if err != nil {
			t.Fatal(err)
		}
		if parent.Logical != 1 || parent.Completed != 1 {
			t.Fatalf("group parent stats = %+v, want one completed parent", parent)
		}
		var pairs [][]*string
		if err := json.Unmarshal([]byte(signature), &pairs); err != nil {
			t.Fatal(err)
		}
		length := len(pairs)
		if length < 1 || length > 5 || lengths[length] {
			t.Fatalf("unexpected or duplicate signature length %d", length)
		}
		lengths[length] = true
		prefix := prefixes[length]
		for i, pair := range pairs {
			if len(pair) != 2 || pair[0] == nil || pair[1] == nil {
				t.Fatalf("signature pair %d = %v", i, pair)
			}
			if *pair[0] != fmt.Sprintf("%s-%d", prefix, i+1) || *pair[1] != "calendar-model" {
				t.Fatalf("signature pair %d = %v", i, pair)
			}
		}
		unitRows, err := s.db.Query(`SELECT ordinal,provider_id FROM usage_utc_units WHERE bucket_start_ms=? AND fingerprint=? ORDER BY ordinal`, bucket, fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		var unitOrdinals []int
		var unitProviders []string
		for unitRows.Next() {
			var ordinal int
			var provider sql.NullString
			if err := unitRows.Scan(&ordinal, &provider); err != nil {
				unitRows.Close()
				t.Fatal(err)
			}
			unitOrdinals = append(unitOrdinals, ordinal)
			unitProviders = append(unitProviders, provider.String)
		}
		unitRows.Close()
		if len(unitOrdinals) != length {
			t.Fatalf("signature length %d has %d units", length, len(unitOrdinals))
		}
		for i := 0; i < length; i++ {
			if unitOrdinals[i] != i || unitProviders[i] != fmt.Sprintf("%s-%d", prefix, i+1) {
				t.Fatalf("unit %d = ordinal %d provider %q", i, unitOrdinals[i], unitProviders[i])
			}
		}
		signatures = append(signatures, pairs)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(signatures) != 5 {
		t.Fatalf("archive groups = %d, want 5", len(signatures))
	}
	for n := 1; n <= 5; n++ {
		if !lengths[n] {
			t.Fatalf("missing %d-pair signature", n)
		}
	}

	all := UsageSelector{Mode: "all"}
	day := time.UnixMilli(usageFixtureBaseMS).UTC().Format(time.DateOnly)
	for _, tc := range []struct {
		provider string
		prefix   string
	}{{"three-3", "three"}, {"four-4", "four"}, {"five-5", "five"}} {
		t.Run(tc.provider, func(t *testing.T) {
			q := UsageCalendarQuery{Timezone: "UTC", Endpoint: all, Provider: UsageSelector{Mode: "key", Key: tc.provider}, Model: all}
			data, err := s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range data.Days {
				if item.Date != day {
					continue
				}
				if item.LogicalRequests == nil || *item.LogicalRequests != 1 {
					t.Fatalf("provider %s logical requests = %+v, want 1", tc.provider, item.LogicalRequests)
				}
				if item.KnownTokens.Value == nil || *item.KnownTokens.Value != 15 {
					t.Fatalf("provider %s known tokens = %+v, want the selected attempt's 15", tc.provider, item.KnownTokens)
				}
				return
			}
			t.Fatalf("date %s missing from the provider-filtered calendar", day)
		})
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after five-attempt archive: %v", err)
	}
	defer reopened.Close()
	q := UsageCalendarQuery{Timezone: "UTC", Endpoint: all, Provider: all, Model: all}
	data, err := reopened.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range data.Days {
		if item.Date == day {
			if item.LogicalRequests == nil || *item.LogicalRequests != 5 {
				t.Fatalf("reopened calendar logical requests = %+v, want 5", item.LogicalRequests)
			}
			return
		}
	}
	t.Fatalf("date %s missing after reopen", day)
}
