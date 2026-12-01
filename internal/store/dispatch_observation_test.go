package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func boolPtr(v bool) *bool { return &v }

// legacyAttemptColumns is the request_attempts surface authored by 005, before
// 006 appends the dispatch observation.
const legacyAttemptColumns = "request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,recovered_at_ms,ttft_ms,upstream_status,status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state"

// dispatchObservationV5Store builds a genuine version-5 database through the
// authored migrations, with a legacy request row and one attempt that predate
// the dispatch observation column.
func dispatchObservationV5Store(t *testing.T) *Store {
	t.Helper()
	s := historyV3(t, filepath.Join(t.TempDir(), "router.db"))
	for _, m := range []migration{migrations[3], migrations[4]} {
		if err := s.applyMigration(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		hotInput(1).RequestID, 1, "a", "deepseek-v4.1-flash", "deepseek/a", strings.Repeat("b", 64), "initial", 1000, "inflight", "no"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDispatchObservationMigrationV5(t *testing.T) {
	if latestVersion() < 6 {
		t.Fatal("new migration not registered")
	}
	for _, stage := range []string{"request_observation", "attempt_observation", "ledger", "final_validation", "before_commit"} {
		t.Run("rollback/"+stage, func(t *testing.T) {
			s := dispatchObservationV5Store(t)
			defer s.Close()
			before := migrationState(t, s, 5)
			reached := false
			err := s.applyMigrationWithHooks(context.Background(), migrations[5], func(at string) error {
				if at == stage {
					reached = true
					return errors.New("PRIVATE_SENTINEL")
				}
				return nil
			}, nil)
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if !reflect.DeepEqual(before, migrationState(t, s, 5)) {
				t.Fatal("partial migration")
			}
			if latestVersionApplied(t, s) != 5 {
				t.Fatal("failed migration changed the ledger")
			}
		})
	}

	t.Run("upgrade", func(t *testing.T) {
		s := dispatchObservationV5Store(t)
		defer s.Close()
		ctx := context.Background()
		// The version-5 surface and its rows remain valid before the upgrade.
		if err := validateSchemaSurface(ctx, s.db, 5); err != nil {
			t.Fatal(err)
		}
		beforeRequests := dumpRows(t, s.db, "SELECT "+legacyRequestColumns(5)+" FROM request_records ORDER BY request_id")
		beforeAttempts := dumpRows(t, s.db, "SELECT "+legacyAttemptColumns+" FROM request_attempts ORDER BY request_id,attempt_no")
		if err := s.applyMigration(ctx, migrations[5]); err != nil {
			t.Fatal(err)
		}
		if latestVersion() < 6 {
			t.Fatal("new migration not registered")
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`); got != 6 {
			t.Fatalf("ledger rows = %d, want 6", got)
		}
		if got := countRows(t, s, `SELECT MAX(version) FROM schema_migrations`); got != 6 {
			t.Fatalf("ledger version = %d, want 6", got)
		}
		if err := validateSchemaSurface(ctx, s.db, 6); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"request_records", "request_attempts"} {
			if got, want := tableDDL(t, s.db, table), authoredDDLByVersion[6][table]; got != want {
				t.Errorf("%s authored DDL differs\ngot  %q\nwant %q", table, got, want)
			}
			cols, err := tableColumnSpecs(ctx, s.db, table)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cols, expectedColumnsV6[table]) {
				t.Errorf("%s columns differ: got %+v", table, cols)
			}
		}
		// Legacy rows keep every old value and stay unknown, not false.
		if got := dumpRows(t, s.db, "SELECT "+legacyRequestColumns(5)+" FROM request_records ORDER BY request_id"); !reflect.DeepEqual(got, beforeRequests) {
			t.Fatal("legacy request rows changed")
		}
		if got := dumpRows(t, s.db, "SELECT "+legacyAttemptColumns+" FROM request_attempts ORDER BY request_id,attempt_no"); !reflect.DeepEqual(got, beforeAttempts) {
			t.Fatal("legacy attempt rows changed")
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE dispatch_started IS NOT NULL`); got != 0 {
			t.Fatalf("%d legacy requests were not left unknown", got)
		}
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE dispatch_started IS NOT NULL`); got != 0 {
			t.Fatalf("%d legacy attempts were not left unknown", got)
		}

		id := hotInput(1).RequestID
		for _, stmt := range []string{
			`UPDATE request_records SET dispatch_started=2 WHERE request_id=?`,
			`UPDATE request_records SET dispatch_started=-1 WHERE request_id=?`,
			`UPDATE request_records SET dispatch_started='true' WHERE request_id=?`,
			`UPDATE request_attempts SET dispatch_started=2 WHERE request_id=?`,
			`UPDATE request_attempts SET dispatch_started=1.5 WHERE request_id=?`,
		} {
			if _, err := s.db.Exec(stmt, id); err == nil {
				t.Fatalf("illegal observation accepted: %s", stmt)
			}
		}
		for _, value := range []int{0, 1} {
			if _, err := s.db.Exec(`UPDATE request_attempts SET dispatch_started=? WHERE request_id=?`, value, id); err != nil {
				t.Fatalf("legal observation %d rejected: %v", value, err)
			}
		}
		// The hot projection validates the same domain, so a row that bypassed
		// the CHECK constraint is still refused when the surface is validated.
		if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE request_records SET dispatch_started=2 WHERE request_id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=OFF`); err != nil {
			t.Fatal(err)
		}
		if err := validateSchemaSurface(ctx, s.db, 6); err == nil {
			t.Fatal("hot projection accepted an out-of-domain observation")
		} else if !strings.Contains(err.Error(), "invalid") {
			t.Fatal("unexpected surface failure:", err)
		}
	})
}

func latestVersionApplied(t *testing.T, s *Store) int64 {
	t.Helper()
	var version int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func TestDispatchObservationRecoveryUnknown(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].DispatchStarted != nil {
		t.Fatal("new/recovered attempt must remain unknown")
	}
	if latestVersion() < 6 {
		t.Fatal("new migration not registered")
	}
	if r, err := s.LoadTurnRequest(ctx, in.RequestID); err != nil || r.DispatchStarted != nil {
		t.Fatal("new request must remain unknown", r, err)
	}
	// Existing evidence must survive recovery; it is never rewritten to false.
	if _, err := s.db.Exec(`UPDATE request_records SET dispatch_started=0 WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_attempts SET dispatch_started=1 WHERE request_id=? AND attempt_no=1`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if rows[0].Status != "interrupted" || rows[0].FinishedAtMS != nil || rows[0].DispatchStarted == nil || !*rows[0].DispatchStarted {
		t.Fatal("recovery changed attempt evidence", rows[0])
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || r.Status != "interrupted" || r.FinishedAtMS != nil || r.DispatchStarted == nil || *r.DispatchStarted {
		t.Fatal("recovery changed request evidence", r, err)
	}
}

func waitDispatchTerminal(t *testing.T, s *Store, id string) TurnRequestRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := s.LoadTurnRequest(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != "inflight" {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatal("queued completion was not written")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestDispatchObservationQueueAndFinalize(t *testing.T) {
	values := []struct {
		name  string
		value *bool
	}{{"unknown", nil}, {"false", boolPtr(false)}, {"true", boolPtr(true)}}
	sameObservation := func(t *testing.T, want, got *bool) {
		t.Helper()
		if (want == nil) != (got == nil) || want != nil && *want != *got {
			t.Fatalf("observation = %v, want %v", got, want)
		}
	}

	t.Run("complete", func(t *testing.T) {
		for _, tc := range values {
			t.Run(tc.name, func(t *testing.T) {
				s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
				mustStart(t, s, "r", "s", fixtureTargetGo)
				c := fixtureCompletion("r", 1)
				c.DispatchStarted = tc.value
				if err := s.Complete(context.Background(), c); err != nil {
					t.Fatal(err)
				}
				r, err := loadTestRequest(s, "r")
				if err != nil {
					t.Fatal(err)
				}
				sameObservation(t, tc.value, r.DispatchStarted)
			})
		}
	})

	t.Run("finish attempt", func(t *testing.T) {
		for _, tc := range values {
			t.Run(tc.name, func(t *testing.T) {
				s, in := attemptFixture(t)
				ctx := context.Background()
				if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
					t.Fatal(e)
				}
				out := attemptOutcome(in, 1, "completed")
				out.DispatchStarted = tc.value
				if e := s.FinishAttempt(ctx, out); e != nil {
					t.Fatal(e)
				}
				rows, err := s.ReadAttempts(ctx, in.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				sameObservation(t, tc.value, rows[0].DispatchStarted)
			})
		}
	})

	t.Run("finalize", func(t *testing.T) {
		for _, tc := range values {
			t.Run(tc.name, func(t *testing.T) {
				s, in := attemptFixture(t)
				ctx := context.Background()
				if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
					t.Fatal(e)
				}
				out := attemptOutcome(in, 1, "completed")
				out.DispatchStarted = tc.value
				f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: tc.value}, FinalAttempt: &out, State: "used"}
				if _, e := s.FinalizeFailover(ctx, f); e != nil {
					t.Fatal(e)
				}
				r, err := s.LoadTurnRequest(ctx, in.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				sameObservation(t, tc.value, r.DispatchStarted)
				rows, err := s.ReadAttempts(ctx, in.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				sameObservation(t, tc.value, rows[0].DispatchStarted)
			})
		}
	})

	t.Run("finalize parent and attempt stay separate", func(t *testing.T) {
		s, in := attemptFixture(t)
		ctx := context.Background()
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, 1, "completed")
		out.DispatchStarted = boolPtr(true)
		f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(false)}, FinalAttempt: &out, State: "used"}
		if _, e := s.FinalizeFailover(ctx, f); e != nil {
			t.Fatal(e)
		}
		r, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || r.DispatchStarted == nil || *r.DispatchStarted {
			t.Fatal("parent observation lost", r, err)
		}
		rows, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || rows[0].DispatchStarted == nil || !*rows[0].DispatchStarted {
			t.Fatal("attempt observation lost", rows, err)
		}
	})

	t.Run("finalization hash covers observation", func(t *testing.T) {
		// Unknown stays absent from the digest payload so a pre-006 finalization
		// digest still matches an equal retry after the upgrade.
		legacy, err := json.Marshal(Completion{RequestID: strings.Repeat("a", 32), FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(legacy), "DispatchStarted") {
			t.Fatalf("unknown observation entered the digest payload: %s", legacy)
		}
		for _, tc := range []struct {
			value *bool
			want  string
		}{{boolPtr(false), `"DispatchStarted":false`}, {boolPtr(true), `"DispatchStarted":true`}} {
			raw, err := json.Marshal(Completion{RequestID: strings.Repeat("a", 32), FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: tc.value})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), tc.want) {
				t.Fatalf("digest payload missing %s: %s", tc.want, raw)
			}
		}

		s, in := attemptFixture(t)
		ctx := context.Background()
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, 1, "completed")
		out.DispatchStarted = boolPtr(true)
		f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)}, FinalAttempt: &out, State: "used"}
		if _, e := s.FinalizeFailover(ctx, f); e != nil {
			t.Fatal(e)
		}
		if _, e := s.FinalizeFailover(ctx, f); e != nil {
			t.Fatal("same observation retry must be idempotent", e)
		}
		other := *f.FinalAttempt
		other.DispatchStarted = boolPtr(false)
		conflict := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)}, FinalAttempt: &other, State: "used"}
		if _, e := s.FinalizeFailover(ctx, conflict); e == nil {
			t.Fatal("different observation accepted as the same finalization")
		}
		// The parent observation alone must also participate in the digest.
		parentOnly := f
		parentOnly.Completion.DispatchStarted = boolPtr(false)
		if _, e := s.FinalizeFailover(ctx, parentOnly); e == nil {
			t.Fatal("different parent observation accepted as the same finalization")
		}
		rows, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || rows[0].DispatchStarted == nil || !*rows[0].DispatchStarted {
			t.Fatal("conflicting retry rewrote evidence", rows, err)
		}
	})

	t.Run("queue", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		mustStart(t, s, "r", "s", fixtureTargetGo)
		q := NewCompletionQueue(s)
		cleanupQueue(t, q)
		c := fixtureCompletion("r", 1)
		c.DispatchStarted = boolPtr(true)
		if err := q.Enqueue(c); err != nil {
			t.Fatal(err)
		}
		r := waitDispatchTerminal(t, s, testID("r"))
		if r.DispatchStarted == nil || !*r.DispatchStarted {
			t.Fatal("queued completion lost the observation", r)
		}
		shutdownQueue(t, q, "")
	})

	t.Run("queue finalization retry keeps observation", func(t *testing.T) {
		s, in := attemptFixture(t)
		ctx := context.Background()
		if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, 1, "completed")
		out.DispatchStarted = boolPtr(true)
		f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)}, FinalAttempt: &out, State: "used"}
		q := NewCompletionQueue(s)
		cleanupQueue(t, q)
		var calls atomic.Int32
		if e := q.EnqueueFinalization(in.RequestID, func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				return errors.New("synthetic unavailable")
			}
			_, err := s.FinalizeFailover(ctx, f)
			return err
		}); e != nil {
			t.Fatal(e)
		}
		r := waitDispatchTerminal(t, s, in.RequestID)
		if r.DispatchStarted == nil || !*r.DispatchStarted {
			t.Fatal("retried finalization changed the observation", r)
		}
		rows, err := s.ReadAttempts(ctx, in.RequestID)
		if err != nil || rows[0].DispatchStarted == nil || !*rows[0].DispatchStarted {
			t.Fatal("retried finalization changed the attempt observation", rows, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("finalization calls = %d, want 2", calls.Load())
		}
		shutdownQueue(t, q, CodeTelemetryDegraded)
	})
}

func TestDispatchObservationFinalizeRollback(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.db.Exec("CREATE TRIGGER fail_observation BEFORE UPDATE ON request_records BEGIN SELECT RAISE(ABORT,'synthetic failure'); END"); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	out.DispatchStarted = boolPtr(true)
	f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)}, FinalAttempt: &out, State: "used"}
	if _, e := s.FinalizeFailover(ctx, f); e == nil {
		t.Fatal("fault ignored")
	}
	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || rows[0].Status != "inflight" || rows[0].DispatchStarted != nil {
		t.Fatal("partial observation committed", rows, err)
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || r.Status != "inflight" || r.DispatchStarted != nil {
		t.Fatal("partial request observation committed", r, err)
	}
}
