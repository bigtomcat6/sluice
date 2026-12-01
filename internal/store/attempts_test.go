package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func attemptFixture(t *testing.T) (*Store, TurnStartInput) {
	t.Helper()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(400)
	if e := s.StartTurn(context.Background(), in); e != nil {
		t.Fatal(e)
	}
	return s, in
}
func startedAttempt(in TurnStartInput, n int64, provider string) AttemptStart {
	return AttemptStart{RequestID: in.RequestID, Number: n, ProviderID: provider, ModelID: in.Binding.ModelID, UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS, Reason: "initial"}
}
func attemptOutcome(in TurnStartInput, n int64, status string) AttemptOutcome {
	return AttemptOutcome{RequestID: in.RequestID, Number: n, FinishedAtMS: 2000, Status: status, CommitState: "yes", Usage: CompletionUsage{}}
}

func TestImageAdmissionRefusalIsAtomicAndDoesNotMoveHead(t *testing.T) {
	s, head := attemptFixture(t)
	ctx := context.Background()
	in := head
	in.RequestID = strings.Repeat("f", 32)
	in.Binding.LastActivityAtMS += 1000
	in.StartedAtMS += 1000
	skips := []FailoverSkip{{Provider: in.Binding.ProviderID, Model: in.Binding.ModelID, Reason: SkipReasonImageUnsupported}}
	mustExec(t, s, `CREATE TRIGGER block_image_calendar BEFORE INSERT ON usage_calendar_request_days BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	if err := s.RecordImageAdmissionRefusal(ctx, in, skips, in.StartedAtMS); err == nil {
		t.Fatal("terminal insert succeeded without its calendar index")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, in.RequestID) != 0 {
		t.Fatal("failed write left a partial request row")
	}
	mustExec(t, s, `DROP TRIGGER block_image_calendar`)
	if err := s.RecordImageAdmissionRefusal(ctx, in, skips, in.StartedAtMS); err != nil {
		t.Fatal(err)
	}
	binding, err := s.LoadTurnBinding(ctx, head.Binding.SessionHash, head.Binding.EndpointID)
	if err != nil || binding != head.Binding || t10EntryHead(t, s, head.Binding.SessionHash, head.Binding.EndpointID) != head.RequestID {
		t.Fatalf("terminal trace changed binding or head: %+v err=%v", binding, err)
	}
	in.RequestID = strings.Repeat("e", 32)
	in.Binding.SessionHash = strings.Repeat("f", 64)
	if err := s.RecordImageAdmissionRefusal(ctx, in, skips, in.StartedAtMS); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings WHERE session_hash=?`, in.Binding.SessionHash) != 0 {
		t.Fatal("zero-send trace created a session binding")
	}
}
func TestAttemptStartBeforeNetworkPersistence(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	a := startedAttempt(in, 1, "a")
	if e := s.StartAttempt(ctx, a); e != nil {
		t.Fatal(e)
	}
	if e := s.StartAttempt(ctx, a); e == nil {
		t.Fatal("duplicate attempt could resend")
	}
	rows, e := s.ReadAttempts(ctx, in.RequestID)
	if e != nil || len(rows) != 1 || rows[0].Status != "inflight" {
		t.Fatal(rows, e)
	}
}
func TestAttemptFinalizationIdempotentAndOlderRequestCannotMoveHead(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "b")); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	c := Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
	provider, upstream := "b", "upstream"
	f := FailoverFinalization{Completion: c, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
	r, e := s.FinalizeFailover(ctx, f)
	if e != nil || !r.Owner {
		t.Fatal(r, e)
	}
	binding, e := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if e != nil || binding.ProviderID != "b" || binding.LastActivityAtMS != in.StartedAtMS {
		t.Fatal(binding, e)
	}
	if _, e = s.FinalizeFailover(ctx, f); e != nil {
		t.Fatal("exact retry", e)
	}
	f.Completion.Status = "failed"
	if _, e = s.FinalizeFailover(ctx, f); e == nil {
		t.Fatal("conflicting finalization accepted")
	}
	in2 := hotInput(401)
	if e = s.StartTurn(ctx, in2); e != nil {
		t.Fatal(e)
	}
	if e = s.StartAttempt(ctx, startedAttempt(in2, 1, "b")); e != nil {
		t.Fatal(e)
	}
	in3 := hotInput(402)
	if e = s.StartTurn(ctx, in3); e != nil {
		t.Fatal(e)
	}
	out = attemptOutcome(in2, 1, "completed")
	f = FailoverFinalization{Completion: Completion{RequestID: in2.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
	r, e = s.FinalizeFailover(ctx, f)
	if e != nil || r.Owner {
		t.Fatal("old request owned newer head", r, e)
	}
}
func TestAttemptRecoveryNeverReplaysAndRetention(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	s.now = func() int64 { return 2000 }
	if e := s.RecoverInterrupted(ctx); e != nil {
		t.Fatal(e)
	}
	rows, e := s.ReadAttempts(ctx, in.RequestID)
	if e != nil || rows[0].Status != "interrupted" || rows[0].FinishedAtMS != nil {
		t.Fatal(rows, e)
	}
	if e = s.StartAttempt(ctx, startedAttempt(in, 2, "b")); e == nil {
		t.Fatal("recovered request resent")
	}
	if _, e = s.RunRetention(ctx, retentionWindowMS+2*usageFactBucketMS+2000); e != nil {
		t.Fatal(e)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_attempts") != 0 {
		t.Fatal("orphan attempt")
	}
}

// A recovered row keeps its unknown observation: interruption is not evidence
// that the transport call never happened.
func TestAttemptRecoveryLeavesDispatchUnknown(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	if e := s.RecoverInterrupted(ctx); e != nil {
		t.Fatal(e)
	}
	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 1 || rows[0].DispatchStarted != nil {
		t.Fatal("recovery fabricated a dispatch observation", rows, err)
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || r.DispatchStarted != nil {
		t.Fatal("recovery fabricated a parent dispatch observation", r, err)
	}
}

func ptrI(n int64) *int64 { return &n }

// The skip list admits both skip reasons, is still capped at 16 across reasons,
// and keeps only the first record of a provider whichever reason came first.
func TestRecordFailoverSkipReasons(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		provider, reason string
		retryAt          *int64
	}{
		{"a", SkipReasonCapacity, nil},
		{"b", SkipReasonCapacity, ptrI(41234)},
		{"c", SkipReasonCooling, ptrI(5000)},
	} {
		if err := s.RecordFailoverSkip(ctx, in.RequestID, tc.provider, tc.reason, tc.retryAt); err != nil {
			t.Fatalf("%s skip: %v", tc.reason, err)
		}
	}
	row, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	var skips []FailoverSkip
	if json.Unmarshal([]byte(row.FailoverSkips), &skips) != nil || len(skips) != 3 {
		t.Fatalf("skips after three reasons: %+v err=%v", skips, err)
	}
	if skips[0].Provider != "a" || skips[0].Reason != SkipReasonCapacity || skips[0].RetryAtMS != nil {
		t.Fatalf("capacity concurrency skip %+v", skips[0])
	}
	if skips[1].Provider != "b" || skips[1].Reason != SkipReasonCapacity || skips[1].RetryAtMS == nil || *skips[1].RetryAtMS != 41234 {
		t.Fatalf("capacity rate skip %+v", skips[1])
	}
	if skips[2].Provider != "c" || skips[2].Reason != SkipReasonCooling {
		t.Fatalf("cooling skip %+v", skips[2])
	}
	if !validFailoverSkips(row.FailoverSkips) {
		t.Fatal("readable skip list must pass validFailoverSkips")
	}

	if err := s.RecordFailoverSkip(ctx, in.RequestID, "d", "full", nil); err == nil || !storeCode(err, CodeInvalidInput) {
		t.Fatalf("unknown reason accepted: %v", err)
	}

	// A provider recorded first as cooling keeps that cooling record even if the
	// dispatcher later observes it at capacity; the reverse also holds.
	if err := s.RecordFailoverSkip(ctx, in.RequestID, "c", SkipReasonCapacity, nil); err != nil {
		t.Fatalf("repeat cooling provider: %v", err)
	}
	if err := s.RecordFailoverSkip(ctx, in.RequestID, "a", SkipReasonCooling, ptrI(9000)); err != nil {
		t.Fatalf("repeat capacity provider: %v", err)
	}
	row, err = s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	skips = nil
	if json.Unmarshal([]byte(row.FailoverSkips), &skips) != nil || len(skips) != 3 {
		t.Fatalf("duplicate provider rows: %+v err=%v", skips, err)
	}
	if skips[0].Reason != SkipReasonCapacity || skips[2].Reason != SkipReasonCooling || skips[2].RetryAtMS == nil {
		t.Fatalf("first record was replaced: %+v", skips)
	}
	if !validFailoverSkips(row.FailoverSkips) {
		t.Fatal("deduplicated skip list must pass validFailoverSkips")
	}

	// Both reasons share the one 16-row budget. This request already holds three
	// rows, so the remaining thirteen are mixed reasons and the fourteenth
	// addition is the seventeenth row overall.
	for i := 3; i < MaxFailoverSkips; i++ {
		reason := SkipReasonCooling
		if i%2 == 0 {
			reason = SkipReasonCapacity
		}
		if err := s.RecordFailoverSkip(ctx, in.RequestID, fmt.Sprintf("p%02d", i), reason, nil); err != nil {
			t.Fatalf("skip %d: %v", i+1, err)
		}
	}
	if err := s.RecordFailoverSkip(ctx, in.RequestID, "overflow", SkipReasonCapacity, nil); !errors.Is(err, ErrSkipLimit) {
		t.Fatalf("17th mixed skip: %v", err)
	}
	row, err = s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	skips = nil
	if json.Unmarshal([]byte(row.FailoverSkips), &skips) != nil || len(skips) != MaxFailoverSkips {
		t.Fatalf("mixed cap: %d rows, err=%v", len(skips), err)
	}
	cooling, capacity := 0, 0
	for _, skip := range skips {
		switch skip.Reason {
		case SkipReasonCooling:
			cooling++
		case SkipReasonCapacity:
			capacity++
		default:
			t.Fatalf("unexpected reason %q", skip.Reason)
		}
	}
	if cooling == 0 || capacity == 0 {
		t.Fatalf("mixed rows must keep both reasons: %+v", skips)
	}
	if !validFailoverSkips(row.FailoverSkips) {
		t.Fatal("capped mixed skip list must pass validFailoverSkips")
	}
}

func TestRecordTargetFailoverSkipKeepsModelIdentity(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if err := s.RecordTargetFailoverSkip(ctx, in.RequestID, "a", "m1", SkipReasonImageUnsupported, nil); err != nil {
		t.Fatalf("first target skip: %v", err)
	}
	if err := s.RecordTargetFailoverSkip(ctx, in.RequestID, "a", "m2", SkipReasonImageRefused, nil); err != nil {
		t.Fatalf("second target skip: %v", err)
	}
	// Repeating the exact provider+model is deduplicated even when the reason
	// differs; sibling models are distinct rows.
	if err := s.RecordTargetFailoverSkip(ctx, in.RequestID, "a", "m1", SkipReasonImageRefused, nil); err != nil {
		t.Fatalf("duplicate target skip: %v", err)
	}
	row, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	var skips []FailoverSkip
	if json.Unmarshal([]byte(row.FailoverSkips), &skips) != nil || len(skips) != 2 {
		t.Fatalf("target skips: %+v err=%v", skips, err)
	}
	if skips[0].Provider != "a" || skips[0].Model != "m1" || skips[0].Reason != SkipReasonImageUnsupported ||
		skips[1].Model != "m2" || skips[1].Reason != SkipReasonImageRefused {
		t.Fatalf("target identity changed: %+v", skips)
	}
	if !validFailoverSkips(row.FailoverSkips) {
		t.Fatal("target skip list must validate")
	}
	if err := s.RecordTargetFailoverSkip(ctx, in.RequestID, "a", "", SkipReasonImageUnsupported, nil); err == nil || !storeCode(err, CodeInvalidInput) {
		t.Fatalf("image skip without a model accepted: %v", err)
	}
	if err := s.RecordTargetFailoverSkip(ctx, in.RequestID, "a", "m1", SkipReasonCooling, nil); err == nil || !storeCode(err, CodeInvalidInput) {
		t.Fatalf("provider skip with a model accepted: %v", err)
	}
}

func TestAttemptMigrationPreserves004HistoryAndAuthoredDDL(t *testing.T) {
	s := historyV3(t, filepath.Join(t.TempDir(), "router.db"))
	defer s.Close()
	if e := s.applyMigration(context.Background(), migrations[3]); e != nil {
		t.Fatal(e)
	}
	e := s.applyMigrationWithHooks(context.Background(), migrations[4], nil, func(ctx context.Context, tx *sql.Tx) error {
		for table, want := range authoredDDLByVersion[5] {
			var got string
			if e := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE name=? AND type='table'", table).Scan(&got); e != nil {
				t.Log(table, e)
				continue
			}
			if got != want {
				at := 0
				for at < len(got) && at < len(want) && got[at] == want[at] {
					at++
				}
				t.Errorf("DDL %s at%d got=%q want=%q", table, at, got[max(0, at-50):min(len(got), at+180)], want[max(0, at-50):min(len(want), at+180)])
			}
			cols, _ := tableColumnSpecs(ctx, tx, table)
			if !reflect.DeepEqual(cols, expectedColumnsV5[table]) {
				t.Errorf("columns %s: got%+v want%+v", table, cols, expectedColumnsV5[table])
			}
		}
		if e := validateSchemaSurface(ctx, tx, 5); e != nil {
			t.Error(e)
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
}
func TestAttemptFinalizeFailureRollback(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "b")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.db.Exec("CREATE TRIGGER fail_final BEFORE UPDATE ON request_records BEGIN SELECT RAISE(ABORT,'synthetic failure'); END"); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	provider, upstream := "b", "upstream"
	f := FailoverFinalization{Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
	if _, e := s.FinalizeFailover(ctx, f); e == nil {
		t.Fatal("fault ignored")
	}
	attempts, e := s.ReadAttempts(ctx, in.RequestID)
	if e != nil || attempts[0].Status != "inflight" {
		t.Fatal("partial attempt terminal committed", attempts, e)
	}
	binding, e := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if e != nil || binding.ProviderID != "a" {
		t.Fatal("partial binding moved", binding, e)
	}
	s.db.Exec("DROP TRIGGER fail_final")
	if _, e = s.FinalizeFailover(ctx, f); e != nil {
		t.Fatal(e)
	}
}
func TestAttemptMigrationRollback(t *testing.T) {
	for _, stage := range []string{"binding_head", "logical_outcome", "attempts_table", "attempts_indexes", "ledger", "final_validation", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			s := historyV3(t, filepath.Join(t.TempDir(), "router.db"))
			defer s.Close()
			if e := s.applyMigration(context.Background(), migrations[3]); e != nil {
				t.Fatal(e)
			}
			before := migrationState(t, s, 4)
			reached := false
			e := s.applyMigrationWithHooks(context.Background(), migrations[4], func(at string) error {
				if at == stage {
					reached = true
					return fmt.Errorf("PRIVATE_SENTINEL")
				}
				return nil
			}, nil)
			if e == nil || !reached || !reflect.DeepEqual(before, migrationState(t, s, 4)) {
				t.Fatal("partial migration", e)
			}
		})
	}
}
func TestAttemptUnknownUsageNotZero(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	s.StartAttempt(ctx, startedAttempt(in, 1, "a"))
	out := attemptOutcome(in, 1, "failed")
	if e := s.FinishAttempt(ctx, out); e != nil {
		t.Fatal(e)
	}
	rows, e := s.ReadAttempts(ctx, in.RequestID)
	if e != nil || rows[0].PromptTokens != nil || rows[0].CachedTokens != nil || rows[0].OutputTokens != nil {
		t.Fatal("unknown usage became zero", rows, e)
	}
}

func legacyRequestColumns(version int64) string {
	names := []string{}
	for _, c := range expectedColumnsByVersion[version]["request_records"] {
		names = append(names, c.name)
	}
	return strings.Join(names, ",")
}
func TestAttemptFinalizationRetriesUseExistingWorker(t *testing.T) {
	s, _ := attemptFixture(t)
	q := NewCompletionQueue(s)
	var calls atomic.Int32
	confirmed := make(chan struct{})
	if e := q.EnqueueFinalization(strings.Repeat("e", 32), func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return errors.New("synthetic unavailable")
		}
		close(confirmed)
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	select {
	case <-confirmed:
	case <-time.After(2 * time.Second):
		t.Fatal("metadata retry missing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if e := q.Shutdown(ctx); e == nil || !q.TelemetryDegraded() {
		t.Fatal("uncertainty was not latched", e)
	}
	if calls.Load() != 2 {
		t.Fatal("unexpected retries", calls.Load())
	}
}

func TestAttemptStatsNoDoubleCount(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	for n, p := range []string{"a", "b"} {
		a := startedAttempt(in, int64(n+1), p)
		if e := s.StartAttempt(ctx, a); e != nil {
			t.Fatal(e)
		}
		out := attemptOutcome(in, int64(n+1), "failed")
		out.Usage = CompletionUsage{PromptTokens: ptrI(int64(10 + n)), CachedTokens: ptrI(1), OutputTokens: ptrI(2), State: ptrStoreString("complete")}
		if e := s.FinishAttempt(ctx, out); e != nil {
			t.Fatal(e)
		}
	}
	out := attemptOutcome(in, 2, "failed")
	out.Usage = CompletionUsage{PromptTokens: ptrI(11), CachedTokens: ptrI(1), OutputTokens: ptrI(2), State: ptrStoreString("complete")}
	if _, e := s.FinalizeFailover(ctx, FailoverFinalization{Completion: Completion{RequestID: in.RequestID, Status: "failed", CommitState: "yes", FinishedAtMS: ptrI(2000), Usage: out.Usage}, FinalAttempt: &out, State: "failed"}); e != nil {
		t.Fatal(e)
	}
	d, e := s.ReadRoutingSnapshot(ctx, in.StartedAtMS+10000)
	if e != nil {
		t.Fatal(e)
	}
	if d.RequestsRetainedTotal != 1 || len(d.Providers) != 2 {
		t.Fatal("logical vs dispatch", d)
	}
	var tokens int64
	for _, p := range d.Providers {
		if p.Requests != 1 {
			t.Fatal(p)
		}
		tokens += p.PromptTokens
	}
	if tokens != 21 {
		t.Fatal("double/lost usage", tokens)
	}
	detail, e := s.ReadHistoryDetail(ctx, in.RequestID)
	if e != nil || len(detail.Attempts) != 2 {
		t.Fatal("detail attempts", detail, e)
	}
}
