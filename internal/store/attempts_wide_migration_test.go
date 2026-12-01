package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The unlimited-attempt mode records one attempt per distinct provider in the
// frozen 1 start + 16 root + 64 groups x 16 children plan. This test is the
// RED guard for the durable bound: migration 015 widens the schema, and the
// store constant must describe the same number rather than the old fourth-send
// limit.
func TestAttemptsRecordBeyondTheLegacyFourthSend(t *testing.T) {
	if MaxAttempts != 1041 {
		t.Fatalf("MaxAttempts = %d, want 1041", MaxAttempts)
	}
	s, in := attemptFixture(t)
	defer s.Close()
	ctx := context.Background()
	for n := int64(1); n <= 5; n++ {
		if err := s.StartAttempt(ctx, startedAttempt(in, n, "a")); err != nil {
			t.Fatalf("attempt %d: %v", n, err)
		}
	}
	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 5 {
		t.Fatalf("attempts = %d, err=%v", len(rows), err)
	}
}

// TestUnlimitedAttemptsRecreatesUTCRevisionTriggers proves the rename-aside
// rebuild restores all three attempt revision triggers, not just their names:
// each insert, update and delete still bumps the parent's half-hour revision.
func TestUnlimitedAttemptsRecreatesUTCRevisionTriggers(t *testing.T) {
	s, in := attemptFixture(t)
	defer s.Close()
	ctx := context.Background()
	revision := func() int64 {
		t.Helper()
		var value int64
		if err := s.db.QueryRow(`SELECT revision FROM usage_source_versions WHERE bucket_start_ms=0`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if err := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); err != nil {
		t.Fatal(err)
	}
	before := revision()
	if _, err := s.db.Exec(`UPDATE request_attempts SET ttft_ms=7 WHERE request_id=? AND attempt_no=1`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	afterUpdate := revision()
	if afterUpdate <= before {
		t.Fatalf("attempt update did not bump the UTC revision: %d -> %d", before, afterUpdate)
	}
	if _, err := s.db.Exec(`DELETE FROM request_attempts WHERE request_id=? AND attempt_no=1`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	afterDelete := revision()
	if afterDelete <= afterUpdate {
		t.Fatalf("attempt delete did not bump the UTC revision: %d -> %d", afterUpdate, afterDelete)
	}
	if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,1,'a',?,?,?,'initial',1000,'inflight','no')`,
		in.RequestID, in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision); err != nil {
		t.Fatal(err)
	}
	afterInsert := revision()
	if afterInsert <= afterDelete {
		t.Fatalf("attempt insert did not bump the UTC revision: %d -> %d", afterDelete, afterInsert)
	}
}

// attemptsV14Store builds a genuine version-14 database so migration 015 runs
// against the previous real surface, including the narrow fourth-send attempt
// table and the 1024-byte calendar/UTC signature bound.
func attemptsV14Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS, path: path}
	for _, m := range migrations[:14] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

// seedAttemptsV14History writes a populated version-14 database. The legacy
// terminal request carries complete usage, the inflight request sits at the old
// fourth-send limit, and the calendar/UTC tables hold one real group so 015's
// parent-child rebuilds have rows to preserve.
func seedAttemptsV14History(t *testing.T, s *Store) TurnStartInput {
	t.Helper()
	ctx := context.Background()
	seedAllocationLegacyRows(t, s)

	in := hotInput(720)
	in.Binding.SessionHash = strings.Repeat("e", 64)
	in.Binding.EndpointID = "wide-route"
	seedAllocationLegacyRequest(t, s, in, "p1")
	for n := int64(2); n <= 4; n++ {
		if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,ttft_ms,upstream_status,status,downstream_commit_state) VALUES(?,?,?,?,?,?,'retryable_http',?,1500,100,503,'failed','no')`,
			in.RequestID, n, fmt.Sprintf("p%d", n), in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision, in.StartedAtMS); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE request_records SET attempt_count=4,active_provider='p4' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}

	signature := `[["a","m"],["b","m"]]`
	fingerprint := []byte(strings.Repeat("f", 32))
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES('2026-11-01',?,'wide','completed',NULL,?,?,1)`,
		fingerprint, strings.Repeat("c", 64), signature); err != nil {
		t.Fatal(err)
	}
	for i, provider := range []string{"a", "b"} {
		if _, err := s.db.Exec(`INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',?,?,?, 'm',0,0,0,0,0,0,0,0,0,0,0,0)`,
			fingerprint, i, provider); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO usage_utc_groups(bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats) VALUES(0,?,'wide','completed',NULL,?,?,'{}')`,
		fingerprint, strings.Repeat("c", 64), signature); err != nil {
		t.Fatal(err)
	}
	for i, provider := range []string{"a", "b"} {
		if _, err := s.db.Exec(`INSERT INTO usage_utc_units(bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats) VALUES(0,?,?,?, 'm','{}')`, fingerprint, i, provider); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO usage_source_versions(bucket_start_ms,revision) VALUES(0,3) ON CONFLICT(bucket_start_ms) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	_ = ctx
	return in
}

// attemptsV14Projection dumps every version-14 table through its authored
// column names. SELECT * cannot be compared across 015 because the rebuilt
// request_records appends attempt_count at the end of the row.
func attemptsV14Projection(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	out := make(map[string][]string, len(expectedColumnsV14))
	for table, cols := range expectedColumnsV14 {
		names := make([]string, 0, len(cols))
		for _, c := range cols {
			names = append(names, c.name)
		}
		query := `SELECT ` + strings.Join(names, ",") + ` FROM ` + table + ` ORDER BY 1,2`
		if table == "schema_migrations" {
			query = `SELECT version,applied_at_ms,checksum FROM schema_migrations WHERE version<=14 ORDER BY 1`
		}
		out[table] = dumpRows(t, db, query)
	}
	return out
}

func TestUnlimitedAttemptsMigration015Interrupted(t *testing.T) {
	ctx := context.Background()
	m := mustMigrationVersion(t, 15)
	wantStages := []string{
		"records_triggers_drop", "records_attempt_count", "records_triggers_restore",
		"attempts_table", "attempts_copy", "attempts_replace",
		"attempts_indexes", "attempts_triggers", "allocation_overflow",
		"calendar_groups_rebuild", "calendar_units_stage", "calendar_replace",
		"calendar_units", "utc_groups_rebuild", "utc_units_stage", "utc_replace",
		"utc_units", "utc_indexes",
	}
	gotStages := make([]string, 0, len(m.stages))
	for _, stage := range m.stages {
		gotStages = append(gotStages, stage.name)
	}
	if !slices.Equal(gotStages, wantStages) {
		t.Fatalf("015 stages = %v, want %v", gotStages, wantStages)
	}
	stages := append(slices.Clone(wantStages), "ledger", "final_validation", "before_commit")
	const sentinel = "TEST_ONLY_MIGRATION_SENTINEL_015"

	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := attemptsV14Store(t, path)
			seedAttemptsV14History(t, s)
			beforeState := migrationState(t, s, 14)
			beforeRows := attemptsV14Projection(t, s.db)

			reached := false
			err := s.applyMigrationWithHook(ctx, m, func(at string) error {
				if at == stage {
					reached = true
					return errors.New(sentinel)
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if got := latestVersionApplied(t, s); got != 14 {
				t.Fatalf("failed 015 advanced ledger to %d", got)
			}
			if stage != "before_commit" {
				if after := migrationState(t, s, 14); !reflect.DeepEqual(beforeState, after) {
					t.Fatal("interrupted 015 changed the version-14 database")
				}
			}
			if err := validateSchemaSurface(ctx, s.db, 14); err != nil {
				t.Fatalf("interrupted database no longer validates as v14: %v", err)
			}
			if got := countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='request_attempt_overflow'`); got != 0 {
				t.Fatal("interrupted migration left the overflow table")
			}

			// A restart must complete the same migration from the rolled-back
			// state without changing the rows the v14 database already held.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := openTestStore(t, path)
			if got := latestVersionApplied(t, restarted); got != latestVersion() {
				t.Fatalf("restarted ledger version = %d, want %d", got, latestVersion())
			}
			if after := attemptsV14Projection(t, restarted.db); !reflect.DeepEqual(beforeRows, after) {
				t.Fatal("015 changed the preserved version-14 rows")
			}
		})
	}
}

func TestUnlimitedAttemptsV14UpgradePreservesHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := attemptsV14Store(t, path)
	in := seedAttemptsV14History(t, s)
	if got := latestVersionApplied(t, s); got != 14 {
		t.Fatalf("fixture version = %d, want 14", got)
	}
	if err := validateSchemaSurface(ctx, s.db, 14); err != nil {
		t.Fatalf("fixture is not a complete version-14 schema: %v", err)
	}
	beforeRows := attemptsV14Projection(t, s.db)
	beforeUserVersion := pragmaInt(t, s.db, "user_version")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded := openTestStore(t, path)
	if got := latestVersionApplied(t, upgraded); got != 17 {
		t.Fatalf("upgrade version = %d, want 17", got)
	}
	if got := pragmaInt(t, upgraded.db, "user_version"); got != beforeUserVersion {
		t.Fatalf("user_version = %d, want unchanged %d", got, beforeUserVersion)
	}
	var integrity string
	if err := upgraded.db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatal(err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity_check = %q", integrity)
	}
	if rows := dumpRows(t, upgraded.db, `PRAGMA foreign_key_check`); len(rows) != 0 {
		t.Fatalf("foreign_key_check reported %v", rows)
	}
	if err := validateSchemaSurface(ctx, upgraded.db, 17); err != nil {
		t.Fatalf("upgraded schema surface: %v", err)
	}
	if after := attemptsV14Projection(t, upgraded.db); !reflect.DeepEqual(beforeRows, after) {
		t.Fatal("015 changed the preserved version-14 rows")
	}

	// The widened attempt table accepts the fifth and later sends on the
	// preserved inflight request, and the recreated UTC revision triggers still
	// fire on the rebuilt table.
	var revisionBefore int64
	if err := upgraded.db.QueryRow(`SELECT revision FROM usage_source_versions WHERE bucket_start_ms=0`).Scan(&revisionBefore); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.StartAttempt(ctx, startedAttempt(in, 5, "p5")); err != nil {
		t.Fatalf("fifth attempt after upgrade: %v", err)
	}
	var revisionAfter int64
	if err := upgraded.db.QueryRow(`SELECT revision FROM usage_source_versions WHERE bucket_start_ms=0`).Scan(&revisionAfter); err != nil {
		t.Fatal(err)
	}
	if revisionAfter <= revisionBefore {
		t.Fatalf("attempt insert did not bump the UTC revision: %d -> %d", revisionBefore, revisionAfter)
	}
	last := AttemptOutcome{
		RequestID: in.RequestID, Number: 5, FinishedAtMS: 2000, Status: "completed",
		CommitState: "yes", UpstreamStatus: ptrI(200), TTFTMS: ptrI(100), DispatchStarted: boolPtr(true),
		Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"),
	}
	if err := upgraded.FinishAttempt(ctx, last); err != nil {
		t.Fatal(err)
	}
	// startedAttempt records the real send's upstream model, so the effective
	// target must restate that same durable value.
	provider, upstream := "p5", "upstream"
	if _, err := upgraded.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed",
			CommitState: "yes", DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
			Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"),
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatalf("finalize upgraded fifth attempt: %v", err)
	}
	attempts, err := upgraded.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(attempts) != 5 {
		t.Fatalf("upgraded attempts = %d, err=%v", len(attempts), err)
	}
	for i, a := range attempts {
		if a.Number != int64(i+1) {
			t.Fatalf("attempt order = %+v", attempts)
		}
	}

	// Retention must still account for the upgraded request with its five
	// attempts, and must archive all five units into the widened signature.
	now := in.StartedAtMS + usageDetailRetentionMS + 2*usageFactBucketMS
	for {
		n, err := upgraded.RunRetention(ctx, now)
		if err != nil {
			t.Fatalf("retention after upgrade: %v", err)
		}
		if n == 0 {
			break
		}
	}
	// The preserved version-14 fixture also holds one inflight legacy request
	// that retention must never delete; only terminal requests go.
	if got := countRows(t, upgraded, `SELECT COUNT(*) FROM request_records`); got != 1 {
		t.Fatalf("retained inflight legacy requests = %d, want 1", got)
	}
	if got := countRows(t, upgraded, `SELECT COUNT(*) FROM request_records WHERE status='inflight' AND session_hash=?`, strings.Repeat("d", 64)); got != 1 {
		t.Fatalf("inflight legacy request lost: %d", got)
	}
	bucket := (in.StartedAtMS / usageFactBucketMS) * usageFactBucketMS
	// The bucket already held the pre-upgrade 'wide' fixture group; retention
	// must add the two archived requests and leave that row untouched.
	if got := countRows(t, upgraded, `SELECT COUNT(*) FROM usage_utc_groups WHERE bucket_start_ms=?`, bucket); got != 3 {
		t.Fatalf("UTC archive groups = %d, want 3", got)
	}
	if got := countRows(t, upgraded, `SELECT COUNT(*) FROM usage_utc_groups WHERE bucket_start_ms=? AND session_hash=? AND unit_signature=?`, bucket, strings.Repeat("c", 64), `[["a","m"],["b","m"]]`); got != 1 {
		t.Fatalf("pre-upgrade UTC group changed: %d", got)
	}
	var signature string
	if err := upgraded.db.QueryRow(`SELECT unit_signature FROM usage_utc_groups WHERE bucket_start_ms=? AND session_hash=?`, bucket, in.Binding.SessionHash).Scan(&signature); err != nil {
		t.Fatal(err)
	}
	var pairs [][]*string
	if err := json.Unmarshal([]byte(signature), &pairs); err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 5 {
		t.Fatalf("archived signature pairs = %d, want 5", len(pairs))
	}
	if got := countRows(t, upgraded, `SELECT COUNT(*) FROM usage_utc_units u JOIN usage_utc_groups g ON g.bucket_start_ms=u.bucket_start_ms AND g.fingerprint=u.fingerprint WHERE g.bucket_start_ms=? AND g.session_hash=?`, bucket, in.Binding.SessionHash); got != 5 {
		t.Fatalf("archived units = %d, want 5", got)
	}
	if err := validateSchemaSurface(ctx, upgraded.db, 17); err != nil {
		t.Fatalf("archived schema surface: %v", err)
	}
}

func pragmaInt(t *testing.T, db *sql.DB, name string) int64 {
	t.Helper()
	var value int64
	if err := db.QueryRow(`PRAGMA ` + name).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
