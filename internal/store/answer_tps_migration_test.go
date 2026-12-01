package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// answerTPSV11Store builds a genuine version-11 database through the authored
// migrations (including the 011 allocation tables), so migration 012 runs
// against real pre-existing metadata.
func answerTPSV11Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:11] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

// answerTPSOrder gives every seeded table its stable row order.
func answerTPSOrder(table string) string {
	switch table {
	case "usage_calendar_units":
		return "1,2,3"
	case "usage_calendar_groups":
		return "1,2"
	default:
		return "1,2"
	}
}

// answerTPSSeedLegacy writes version-11 rows through the frozen version-11 SQL
// surface, never through the current write API: the serving projection follows
// the latest schema, so after 012 appends columns it cannot read an older table.
func answerTPSSeedLegacy(t *testing.T, s *Store) (completedID, inflightID string) {
	t.Helper()
	completed, inflight := hotInput(700), hotInput(701)
	inflight.Binding.EndpointID = "opendesign"
	completedID, inflightID = completed.RequestID, inflight.RequestID
	for _, in := range []TurnStartInput{completed, inflight} {
		if _, err := s.db.Exec(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id) VALUES(?,?,?,?,?,?)`, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.Binding.ModelID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,'inflight','no',0,'none','[]')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, in.RequestID, "2026-11-01"); err != nil {
			t.Fatal(err)
		}
	}
	// Terminal legacy request: complete three-count usage, legacy speed window,
	// and a logical finalization digest that must survive the upgrade.
	if _, err := s.db.Exec(`UPDATE request_records SET finished_at_ms=2000,duration_ms=1000,ttft_ms=200,status='completed',upstream_status=200,downstream_commit_state='yes',prompt_tokens=10,cached_tokens=2,output_tokens=5,usage_state='complete',dispatch_started=1,attempt_count=1,failover_state='used',active_provider='a',effective_provider='a',effective_upstream='upstream',finalization_hash=? WHERE request_id=?`, strings.Repeat("d", 64), completedID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,ttft_ms,upstream_status,status,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started) VALUES(?,1,'a',?,'upstream',?,'initial',1000,2000,200,200,'completed','yes',10,2,5,'complete',1)`, completedID, hotInput(700).Binding.ModelID, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	// One archived calendar group/unit/day trio from the pre-012 era.
	fingerprint := []byte(strings.Repeat("f", 32))
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES('2026-11-01',?,'deepseek','completed',NULL,?,?,1)`, fingerprint, completed.Binding.SessionHash, fmt.Sprintf(`[[%q,%q]]`, "a", hotInput(700).Binding.ModelID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_units(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',?,0,'a',?,10,1,1,0,0,5,1,1,0,0,1,0)`, fingerprint, hotInput(700).Binding.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',1,0,10,1,1,0,0,5,1,1,0,0,1,0)`); err != nil {
		t.Fatal(err)
	}
	return completedID, inflightID
}

// answerTPSLegacyDump captures every pre-existing table through its frozen
// column list, so appended columns cannot hide a changed legacy value.
func answerTPSLegacyDump(t *testing.T, s *Store, version int64) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, cols := range expectedColumnsByVersion[version] {
		if table == "schema_migrations" {
			continue
		}
		var names []string
		for _, c := range cols {
			names = append(names, c.name)
		}
		out[table] = dumpRows(t, s.db, "SELECT "+strings.Join(names, ",")+" FROM "+table+" ORDER BY "+answerTPSOrder(table))
	}
	return out
}

func TestAnswerTPSMigration(t *testing.T) {
	ctx := context.Background()

	t.Run("upgrade_preserves_legacy_and_leaves_new_columns_null", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		v11 := answerTPSV11Store(t, path)
		completedID, inflightID := answerTPSSeedLegacy(t, v11)
		if err := validateSchemaSurface(ctx, v11.db, 11); err != nil {
			t.Fatalf("v11 fixture rejected: %v", err)
		}
		before := answerTPSLegacyDump(t, v11, 11)
		beforeLedger := dumpRows(t, v11.db, `SELECT version,applied_at_ms,checksum FROM schema_migrations WHERE version<=11 ORDER BY version`)
		if err := v11.Close(); err != nil {
			t.Fatal(err)
		}

		s := openTestStore(t, path)
		if got := countRows(t, s, `SELECT MAX(version) FROM schema_migrations`); got != int(latestVersion()) {
			t.Fatalf("upgraded version = %d, want %d", got, latestVersion())
		}
		if !reflect.DeepEqual(before, answerTPSLegacyDump(t, s, 11)) {
			t.Fatal("migration 012 changed pre-existing legacy rows")
		}
		if got := dumpRows(t, s.db, `SELECT version,applied_at_ms,checksum FROM schema_migrations WHERE version<=11 ORDER BY version`); !reflect.DeepEqual(got, beforeLedger) {
			t.Fatal("migration 012 rewrote the pre-existing ledger")
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE finalization_hash=?`, strings.Repeat("d", 64)); got != 1 {
			t.Fatal("legacy finalization digest was not preserved")
		}
		for _, table := range []string{"request_records", "request_attempts"} {
			if got := countRows(t, s, `SELECT COUNT(*) FROM `+table+` WHERE reasoning_tokens IS NOT NULL OR first_text_at_ms IS NOT NULL OR answer_generation_ms IS NOT NULL`); got != 0 {
				t.Fatalf("%s: %d legacy rows were backfilled with answer-TPS facts", table, got)
			}
			if got := tableDDL(t, s.db, table); got != authoredDDLByVersion[latestVersion()][table] {
				t.Fatalf("%s authored DDL differs after %d: %s", table, latestVersion(), got)
			}
			if got, err := tableColumnSpecs(ctx, s.db, table); err != nil || !reflect.DeepEqual(got, expectedColumnsByVersion[latestVersion()][table]) {
				t.Fatalf("%s column surface differs: %+v %v", table, got, err)
			}
		}
		m, ok := migrationByVersion(12)
		if !ok || countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version=12 AND checksum=?`, m.checksum) != 1 {
			t.Fatal("migration 012 ledger checksum missing")
		}

		// Constraints: explicit zero is a real observation, NULL is unknown,
		// negative or non-integer values are refused at the SQL boundary.
		if _, err := s.db.Exec(`UPDATE request_records SET reasoning_tokens=0,first_text_at_ms=0,answer_generation_ms=0 WHERE request_id=?`, completedID); err != nil {
			t.Fatalf("explicit zero rejected: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE request_attempts SET reasoning_tokens=0,first_text_at_ms=0,answer_generation_ms=0 WHERE request_id=?`, completedID); err != nil {
			t.Fatalf("explicit zero rejected on attempt: %v", err)
		}
		for _, tc := range []struct {
			table, column string
			value         any
		}{
			{"request_records", "reasoning_tokens", int64(-1)},
			{"request_records", "first_text_at_ms", int64(-1)},
			{"request_records", "answer_generation_ms", int64(-1)},
			{"request_records", "reasoning_tokens", "text"},
			{"request_records", "first_text_at_ms", "text"},
			{"request_attempts", "reasoning_tokens", int64(-1)},
			{"request_attempts", "first_text_at_ms", int64(-1)},
			{"request_attempts", "answer_generation_ms", int64(-1)},
			{"request_attempts", "answer_generation_ms", "text"},
		} {
			if _, err := s.db.Exec(`UPDATE `+tc.table+` SET `+tc.column+`=? WHERE request_id=?`, tc.value, completedID); err == nil {
				t.Fatalf("%s accepted illegal %s=%v", tc.table, tc.column, tc.value)
			}
		}
		// A foreign writer that bypasses CHECK is still refused by the row
		// validator: the schema surface is fail-closed, not just constraint-bound.
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE request_records SET reasoning_tokens=-1 WHERE request_id=?`, completedID); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=OFF`); err != nil {
			t.Fatal(err)
		}
		if err := validateSchemaSurface(ctx, s.db, latestVersion()); err == nil {
			t.Fatal("row validator accepted an out-of-domain reasoning count")
		}
		if _, err := s.db.Exec(`UPDATE request_records SET reasoning_tokens=NULL,first_text_at_ms=NULL,answer_generation_ms=NULL WHERE request_id=?`, completedID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE request_attempts SET reasoning_tokens=NULL,first_text_at_ms=NULL,answer_generation_ms=NULL WHERE request_id=?`, completedID); err != nil {
			t.Fatal(err)
		}
		if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
			t.Fatalf("restored NULLs rejected: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE request_records SET first_text_at_ms=900,answer_generation_ms=800 WHERE request_id=?`, inflightID); err != nil {
			t.Fatalf("first-text timing must be independent of a certified window: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE request_records SET first_text_at_ms=NULL,answer_generation_ms=NULL WHERE request_id=?`, inflightID); err != nil {
			t.Fatal(err)
		}

		// Reopen is idempotent: the second Open applies nothing and preserves
		// the full migrated surface, ledger and rows.
		state := migrationState(t, s, latestVersion())
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened := openTestStore(t, path)
		if got := latestVersionApplied(t, reopened); got != latestVersion() {
			t.Fatalf("reopen ledger = %d, want %d", got, latestVersion())
		}
		if !reflect.DeepEqual(state, migrationState(t, reopened, latestVersion())) {
			t.Fatal("reopen was not idempotent")
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("stage_faults_roll_back_atomically", func(t *testing.T) {
		for _, stage := range []string{"records_answer_tps", "attempts_answer_tps", "ledger", "final_validation", "before_commit"} {
			t.Run(stage, func(t *testing.T) {
				s := answerTPSV11Store(t, filepath.Join(t.TempDir(), "router.db"))
				defer s.Close()
				answerTPSSeedLegacy(t, s)
				before := migrationState(t, s, 11)
				reached := false
				err := s.applyMigrationWithHook(ctx, mustMigrationVersion(t, 12), func(at string) error {
					if at == stage {
						reached = true
						return fmt.Errorf("PRIVATE_SENTINEL")
					}
					return nil
				})
				if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
					t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
				}
				if !reflect.DeepEqual(before, migrationState(t, s, 11)) {
					t.Fatal("partial 012 changed the database")
				}
				if latestVersionApplied(t, s) != 11 {
					t.Fatal("failed 012 changed the ledger")
				}
			})
		}
	})

	t.Run("newer_foreign_and_checksum_refused_without_mutation", func(t *testing.T) {
		cases := []struct {
			name   string
			code   string
			tamper func(t *testing.T, s *Store)
		}{
			{"newer_ledger", CodeSchemaTooNew, func(t *testing.T, s *Store) {
				if _, err := s.db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES((SELECT MAX(version)+1 FROM schema_migrations),0,printf('%064d',0))`); err != nil {
					t.Fatal(err)
				}
			}},
			{"foreign_012_checksum", CodeSchemaChecksumMismatch, func(t *testing.T, s *Store) {
				mustExec(t, s, `UPDATE schema_migrations SET checksum=printf('%064d',0) WHERE version=12`)
			}},
			{"foreign_object", CodeSchemaMalformed, func(t *testing.T, s *Store) {
				mustExec(t, s, `CREATE TABLE foreign_object(x INTEGER)`)
			}},
			{"foreign_column", CodeSchemaMalformed, func(t *testing.T, s *Store) {
				mustExec(t, s, `ALTER TABLE session_bindings ADD COLUMN foreign_column TEXT`)
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "router.db")
				s := openRawTestStore(t, path)
				tc.tamper(t, s)
				requireLiveWAL(t, path)
				before := snapshotDB(t, path)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				opened, err := Open(path)
				if opened != nil {
					opened.Close()
				}
				requireCode(t, err, tc.code)
				requireSameSnapshot(t, before, snapshotDB(t, path))
			})
		}
	})
}

// The captured literal below is the exact JSON a pre-011 finalization payload
// produced. Nil answer-TPS fields must stay absent from the digest payload.
const legacyAnswerTPSFinalizationJSON = `{"Completion":{"RequestID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","FinishedAtMS":2000,"DispatchAtMS":1000,"FirstByteAtMS":1100,"RecoveredAtMS":null,"DurationMS":1000,"TTFTMS":100,"CommitState":"yes","Status":"completed","UpstreamStatus":200,"ErrorCode":null,"Usage":{"PromptTokens":10,"CachedTokens":2,"OutputTokens":5,"State":"complete"},"DispatchStarted":true},"FinalAttempt":{"RequestID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Number":1,"FinishedAtMS":2000,"Status":"completed","CommitState":"yes","UpstreamStatus":200,"TTFTMS":100,"ErrorCode":null,"Usage":{"PromptTokens":10,"CachedTokens":2,"OutputTokens":5,"State":"complete"},"DispatchStarted":true},"EffectiveProvider":"a","EffectiveUpstream":"upstream","State":"used"}`

const legacyAnswerTPSFinalizationDigest = "ab1fe018971e75a18845c98a2da8439137d7882e9750ca41048a20a96058fe9f"

const legacyAnswerTPSCompletionJSON = `{"RequestID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","FinishedAtMS":2000,"DispatchAtMS":1000,"FirstByteAtMS":1100,"RecoveredAtMS":null,"DurationMS":1000,"TTFTMS":100,"CommitState":"yes","Status":"completed","UpstreamStatus":200,"ErrorCode":null,"Usage":{"PromptTokens":10,"CachedTokens":2,"OutputTokens":5,"State":"complete"},"DispatchStarted":true}`

func TestAnswerTPSAttemptFinalization(t *testing.T) {
	ctx := context.Background()
	legacyFinalization := func() FailoverFinalization {
		request := strings.Repeat("a", 32)
		finished := int64(2000)
		provider, upstream := "a", "upstream"
		out := AttemptOutcome{
			RequestID: request, Number: 1, FinishedAtMS: finished, Status: "completed", CommitState: "yes",
			TTFTMS: ptrI(100), UpstreamStatus: ptrI(200), DispatchStarted: boolPtr(true),
			Usage: CompletionUsage{PromptTokens: ptrI(10), CachedTokens: ptrI(2), OutputTokens: ptrI(5), State: ptrStoreString("complete")},
		}
		return FailoverFinalization{
			Completion: Completion{
				RequestID: request, FinishedAtMS: &finished, DispatchAtMS: ptrI(1000), FirstByteAtMS: ptrI(1100),
				DurationMS: ptrI(1000), TTFTMS: ptrI(100), UpstreamStatus: ptrI(200), Status: "completed",
				CommitState: "yes", DispatchStarted: boolPtr(true),
				Usage: CompletionUsage{PromptTokens: ptrI(10), CachedTokens: ptrI(2), OutputTokens: ptrI(5), State: ptrStoreString("complete")},
			},
			FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
		}
	}

	t.Run("pre_011_digest_bytes_exact", func(t *testing.T) {
		raw, err := json.Marshal(legacyFinalization())
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != legacyAnswerTPSFinalizationJSON {
			t.Fatalf("legacy finalization bytes drifted:\n got %s\nwant %s", raw, legacyAnswerTPSFinalizationJSON)
		}
		if got := sha256Hex(raw); got != legacyAnswerTPSFinalizationDigest {
			t.Fatalf("legacy finalization digest = %s, want %s", got, legacyAnswerTPSFinalizationDigest)
		}
		c := Completion{
			RequestID: strings.Repeat("a", 32), FinishedAtMS: ptrI(2000), DispatchAtMS: ptrI(1000),
			FirstByteAtMS: ptrI(1100), DurationMS: ptrI(1000), TTFTMS: ptrI(100), UpstreamStatus: ptrI(200),
			Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true),
			Usage: CompletionUsage{PromptTokens: ptrI(10), CachedTokens: ptrI(2), OutputTokens: ptrI(5), State: ptrStoreString("complete")},
		}
		raw, err = json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != legacyAnswerTPSCompletionJSON {
			t.Fatalf("legacy completion bytes drifted:\n got %s\nwant %s", raw, legacyAnswerTPSCompletionJSON)
		}
	})

	t.Run("attempt_retry_idempotent_and_conflicts", func(t *testing.T) {
		s, in := attemptFixture(t)
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, 1, "completed")
		out.Usage.ReasoningTokens = ptrI(4)
		out.FirstTextAtMS = ptrI(1200)
		out.AnswerGenerationMS = ptrI(800)
		if e := s.FinishAttempt(ctx, out); e != nil {
			t.Fatal(e)
		}
		if e := s.FinishAttempt(ctx, out); e != nil {
			t.Fatalf("equal retry rejected: %v", e)
		}
		rows, e := s.ReadAttempts(ctx, in.RequestID)
		if e != nil || len(rows) != 1 || rows[0].ReasoningTokens == nil || *rows[0].ReasoningTokens != 4 ||
			rows[0].FirstTextAtMS == nil || *rows[0].FirstTextAtMS != 1200 ||
			rows[0].AnswerGenerationMS == nil || *rows[0].AnswerGenerationMS != 800 {
			t.Fatalf("attempt facts lost: %+v %v", rows, e)
		}
		for _, mutate := range []func(*AttemptOutcome){
			func(o *AttemptOutcome) { o.Usage.ReasoningTokens = ptrI(5) },
			func(o *AttemptOutcome) { o.FirstTextAtMS = ptrI(1300) },
			func(o *AttemptOutcome) { o.AnswerGenerationMS = ptrI(700) },
			func(o *AttemptOutcome) { o.AnswerGenerationMS = nil },
		} {
			changed := out
			mutate(&changed)
			if e := s.FinishAttempt(ctx, changed); e == nil {
				t.Fatalf("conflicting answer-TPS fact accepted: %+v", changed)
			} else {
				requireCode(t, e, CodeCompletionConflict)
			}
		}
	})

	t.Run("two_attempts_never_cross_contaminate", func(t *testing.T) {
		s, in := attemptFixture(t)
		for n := int64(1); n <= 2; n++ {
			if e := s.StartAttempt(ctx, startedAttempt(in, n, "a")); e != nil {
				t.Fatal(e)
			}
		}
		first := attemptOutcome(in, 1, "completed")
		first.Usage.ReasoningTokens = ptrI(7)
		first.FirstTextAtMS = ptrI(1500)
		first.AnswerGenerationMS = ptrI(900)
		second := attemptOutcome(in, 2, "failed")
		if e := s.FinishAttempt(ctx, first); e != nil {
			t.Fatal(e)
		}
		if e := s.FinishAttempt(ctx, second); e != nil {
			t.Fatal(e)
		}
		rows, e := s.ReadAttempts(ctx, in.RequestID)
		if e != nil || len(rows) != 2 {
			t.Fatal(rows, e)
		}
		if rows[0].ReasoningTokens == nil || *rows[0].ReasoningTokens != 7 || rows[0].AnswerGenerationMS == nil || *rows[0].AnswerGenerationMS != 900 {
			t.Fatalf("first attempt facts lost: %+v", rows[0])
		}
		if rows[1].ReasoningTokens != nil || rows[1].FirstTextAtMS != nil || rows[1].AnswerGenerationMS != nil {
			t.Fatalf("second attempt inherited first attempt facts: %+v", rows[1])
		}
	})

	t.Run("parent_and_last_attempt_share_one_frozen_fact", func(t *testing.T) {
		s, in := attemptFixture(t)
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, 1, "completed")
		out.Usage.ReasoningTokens = ptrI(4)
		out.FirstTextAtMS = ptrI(1200)
		out.AnswerGenerationMS = ptrI(800)
		c := Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes",
			Usage:         CompletionUsage{PromptTokens: ptrI(10), CachedTokens: ptrI(2), OutputTokens: ptrI(5), ReasoningTokens: ptrI(4), State: ptrStoreString("complete")},
			FirstTextAtMS: ptrI(1200), AnswerGenerationMS: ptrI(800),
		}
		provider, upstream := "a", "upstream"
		f := FailoverFinalization{Completion: c, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
		r, e := s.FinalizeFailover(ctx, f)
		if e != nil || !r.Owner {
			t.Fatal(r, e)
		}
		parent, e := s.LoadTurnRequest(ctx, in.RequestID)
		if e != nil || parent.ReasoningTokens == nil || *parent.ReasoningTokens != 4 || parent.FirstTextAtMS == nil || *parent.FirstTextAtMS != 1200 || parent.AnswerGenerationMS == nil || *parent.AnswerGenerationMS != 800 {
			t.Fatalf("parent answer-TPS facts lost: %+v %v", parent, e)
		}
		rows, e := s.ReadAttempts(ctx, in.RequestID)
		if e != nil || len(rows) != 1 || rows[0].AnswerGenerationMS == nil || *rows[0].AnswerGenerationMS != 800 {
			t.Fatalf("last attempt answer-TPS facts lost: %+v %v", rows, e)
		}
		// An equal retry is idempotent; any changed new fact conflicts, because
		// the new fields participate in the new payload digest.
		if _, e := s.FinalizeFailover(ctx, f); e != nil {
			t.Fatalf("equal finalization retry rejected: %v", e)
		}
		conflict := f
		conflict.Completion.AnswerGenerationMS = ptrI(700)
		if _, e := s.FinalizeFailover(ctx, conflict); e == nil {
			t.Fatal("conflicting parent answer-TPS fact accepted")
		} else {
			requireCode(t, e, CodeCompletionConflict)
		}
	})

	t.Run("conflicting_attempt_rolls_back_parent_write", func(t *testing.T) {
		s, in := attemptFixture(t)
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		first := attemptOutcome(in, 1, "completed")
		first.AnswerGenerationMS = ptrI(800)
		if e := s.FinishAttempt(ctx, first); e != nil {
			t.Fatal(e)
		}
		changed := attemptOutcome(in, 1, "completed")
		changed.AnswerGenerationMS = ptrI(700)
		c := Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
		if _, e := s.FinalizeFailover(ctx, FailoverFinalization{Completion: c, FinalAttempt: &changed, State: "not_needed"}); e == nil {
			t.Fatal("conflicting attempt finalization accepted")
		} else {
			requireCode(t, e, CodeCompletionConflict)
		}
		parent, e := s.LoadTurnRequest(ctx, in.RequestID)
		if e != nil || parent.Status != "inflight" || parent.AnswerGenerationMS != nil || parent.FirstTextAtMS != nil || parent.ReasoningTokens != nil {
			t.Fatalf("parent was partially finalized: %+v %v", parent, e)
		}
		rows, e := s.ReadAttempts(ctx, in.RequestID)
		if e != nil || len(rows) != 1 || rows[0].AnswerGenerationMS == nil || *rows[0].AnswerGenerationMS != 800 {
			t.Fatalf("attempt row changed on a failed parent write: %+v %v", rows, e)
		}
	})

}
