package app

// A delivered same-target success has no pending binding change. If its
// metadata write fails, the retry is background history work: the next turn
// must be admitted without waiting for it, and the retry must still settle the
// old request without moving the newer turn's head.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// sameTargetDeterministicIDs makes the two admissions of a test predictable.
// The blocker finalization uses a fixed non-request ID.
func sameTargetDeterministicIDs() func(*seams) {
	var sequence atomic.Int64
	return func(s *seams) {
		s.newRequestID = func() (string, error) { return fmt.Sprintf("%032x", sequence.Add(1)), nil }
	}
}

// blockSameTargetCompletionWorker keeps finalizations queued until the test
// installs the transient failure for the one already queued. The reply has
// already been delivered while this worker is held.
func blockSameTargetCompletionWorker(t *testing.T, d *Dispatcher, id string) func() {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	if err := d.queue.EnqueueFinalizationOnce(id, func(context.Context) error {
		close(entered)
		<-resume
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	t.Cleanup(release)
	return release
}

// waitSameTargetFirstAttempt queues one ordinary sentinel after the delivered
// turn. Reaching it proves the worker already observed that turn's first
// terminal attempt, without assuming whether a future retry latches degraded.
func waitSameTargetFirstAttempt(t *testing.T, d *Dispatcher) {
	t.Helper()
	done := make(chan struct{})
	var once sync.Once
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("e", 32), func(context.Context) error {
		once.Do(func() { close(done) })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitCommittedWork(t, d, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}

func sameTargetFixtureDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// lockSameTargetSQLiteWriter holds the one writer slot across a finalization
// attempt. The caller's bounded write must observe its own deadline instead of
// waiting for the store's inner busy timeout.
func lockSameTargetSQLiteWriter(t *testing.T) func() {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		_ = db.Close()
	})
	t.Cleanup(release)
	return release
}

// failSameTargetFinalization installs a transient store rejection for exactly
// one request. A real SQLite failure rolls the whole terminal transaction back,
// so the request and its final attempt stay recoverable.
func failSameTargetFinalization(t *testing.T, db *sql.DB, requestID string) func() {
	t.Helper()
	trigger := "same_target_finalize_fail_" + requestID
	statement := fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE OF finalization_hash ON request_records WHEN NEW.request_id = '%s' BEGIN SELECT RAISE(ABORT,'synthetic finalization failure'); END`, trigger, requestID)
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	drop := func() {
		once.Do(func() {
			if _, err := db.Exec(`DROP TRIGGER ` + trigger); err != nil {
				t.Errorf("drop synthetic finalization trigger: %v", err)
			}
		})
	}
	t.Cleanup(drop)
	return drop
}

func sameTargetSessionHash(t *testing.T, d *Dispatcher, sessionID string) string {
	t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, "build", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func sameTargetSessionHead(t *testing.T, db *sql.DB, hash string) string {
	t.Helper()
	var head sql.NullString
	if err := db.QueryRow(`SELECT head_request_id FROM session_bindings WHERE session_hash=? AND endpoint_id='build'`, hash).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if !head.Valid {
		t.Fatal("session binding lost its head")
	}
	return head.String
}

func waitSameTargetCompleted(t *testing.T, d *Dispatcher, st *store.Store, ids ...string) {
	t.Helper()
	waitCommittedWork(t, d, func() bool {
		for _, id := range ids {
			detail, err := st.ReadHistoryDetail(context.Background(), id)
			if err != nil || detail.Request.Status != "completed" {
				return false
			}
		}
		return true
	})
}

func assertSameTargetCompletedOnce(t *testing.T, st *store.Store, requestID string) {
	t.Helper()
	detail, err := st.ReadHistoryDetail(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.Status != "completed" || detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Request.FinalizationHash == nil {
		t.Fatalf("delivered same-target terminal was not settled exactly once: status=%s attempts=%d rows=%d",
			detail.Request.Status, detail.Request.AttemptCount, len(detail.Attempts))
	}
	if detail.Attempts[0].Status != "completed" || detail.Request.PromptTokens == nil || *detail.Request.PromptTokens != 10 ||
		detail.Request.OutputTokens == nil || *detail.Request.OutputTokens != 2 || detail.Request.UsageState == nil || *detail.Request.UsageState != "complete" {
		t.Fatalf("same-target usage was not retained exactly once: request=%+v attempt=%+v", detail.Request, detail.Attempts[0])
	}
	if detail.Attempts[0].PromptTokens == nil || *detail.Attempts[0].PromptTokens != *detail.Request.PromptTokens ||
		detail.Attempts[0].OutputTokens == nil || *detail.Attempts[0].OutputTokens != *detail.Request.OutputTokens {
		t.Fatalf("attempt usage differs from the once-written terminal: request=%+v attempt=%+v", detail.Request, detail.Attempts[0])
	}
}

func assertFinalizeOutcomes(t *testing.T, d *Dispatcher, timeout, retrySuccess, abandoned int64) {
	t.Helper()
	gotTimeout, gotRetrySuccess, gotAbandoned := d.TakeFinalizeOutcomes()
	if gotTimeout != timeout || gotRetrySuccess != retrySuccess || gotAbandoned != abandoned {
		t.Fatalf("finalize outcomes = timeout:%d retry_success:%d abandoned:%d; want %d/%d/%d",
			gotTimeout, gotRetrySuccess, gotAbandoned, timeout, retrySuccess, abandoned)
	}
}

func TestFinalizeCommittedObservesOuterFinalizeTiming(t *testing.T) {
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("fixture delivered reply: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, d.queue)

	var finalize *store.OperationTiming
	for _, timing := range st.TakeOperationTimings() {
		if timing.Name == store.OperationFinalizeFailover {
			value := timing
			finalize = &value
		}
	}
	if finalize == nil || finalize.Count != 1 || finalize.Max <= 0 {
		t.Fatalf("outer committed finalize timing = %+v", finalize)
	}
	assertFinalizeOutcomes(t, d, 0, 0, 0)
}

func TestSameTargetRetryAbandonedCountedOnceOnShutdown(t *testing.T) {
	d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}), sameTargetDeterministicIDs())
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, d, strings.Repeat("f", 32))
	w, err := failoverDispatchSession(d, context.Background(), false, "same-target-abandon")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("fixture delivered reply: status=%d err=%v", w.Code, err)
	}
	dropFailure := failSameTargetFinalization(t, db, fmt.Sprintf("%032x", 1))
	release()
	waitSameTargetFirstAttempt(t, d)

	// The retry is accepted. Shutdown cancels it; the discard callback must
	// count one abandonment without also counting the initial handoff.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = d.queue.Shutdown(shutdownCtx)
	cancel()
	_ = d.queue.Shutdown(context.Background())
	dropFailure()
	assertFinalizeOutcomes(t, d, 0, 0, 1)
	assertFinalizeOutcomes(t, d, 0, 0, 0)
}

func TestUsedFallbackFinalizationDoesNotCountSameTargetOutcomes(t *testing.T) {
	calls := 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(http.StatusUnauthorized, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("used fallback reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	waitCompletionIdle(t, d.queue)
	timed := false
	for _, timing := range st.TakeOperationTimings() {
		if timing.Name == store.OperationFinalizeFailover && timing.Count > 0 {
			timed = true
		}
	}
	if !timed {
		t.Fatal("used fallback finalization lost its outer timing")
	}
	assertFinalizeOutcomes(t, d, 0, 0, 0)
}

func TestSameTargetTrueTerminalConflictDoesNotGateOrRetry(t *testing.T) {
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(http.StatusOK, hotOK), nil
	}), sameTargetDeterministicIDs())
	t.Cleanup(func() {
		// A conflict that is not recognized yet can remain in the bounded
		// background retry loop; cancel this queue before the fixture's
		// unlimited shutdown wait.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = d.queue.Shutdown(ctx)
		_ = d.queue.Shutdown(context.Background())
	})
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, d, strings.Repeat("f", 32))
	w, err := failoverDispatchSession(d, context.Background(), false, "same-target-conflict")
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("fixture delivered reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	aID, bID := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	dropFailure := failSameTargetFinalization(t, db, aID)
	release()
	waitSameTargetFirstAttempt(t, d)

	releaseWorker := blockSameTargetCompletionWorker(t, d, strings.Repeat("d", 32))
	// Simulate startup recovery of the request row before the metadata retry:
	// the request is already terminal with no digest, so the frozen job can
	// only be a true terminal conflict, never a losing CAS.
	if _, err := db.Exec(`UPDATE request_records SET status='interrupted' WHERE request_id=?`, aID); err != nil {
		t.Fatal(err)
	}
	dropFailure()

	w, err = failoverDispatchSession(d, context.Background(), false, "same-target-conflict")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("true terminal conflict gated the next turn: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	if calls != 2 {
		t.Fatalf("next turn reused an upstream send: sends=%d", calls)
	}
	releaseWorker()
	waitSameTargetCompleted(t, d, st, bID)

	deadline := time.Now().Add(5 * time.Second)
	for d.queue.Counts().Pending != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("true terminal conflict kept retrying: counts=%+v", d.queue.Counts())
		}
		time.Sleep(time.Millisecond)
	}
	counts := d.queue.Counts()
	// Three successful worker-blocker finalizations plus A's first handoff and
	// B's finalization are written. A's first background attempt may see the
	// still-installed transient trigger before this test changes the row; the
	// next attempt sees the true conflict and stops. Only that bounded
	// retryable attempt plus the terminal conflict may fail.
	if counts.Discarded != 1 || counts.Written != 5 || counts.Pending != 0 || counts.Failed < 1 || counts.Failed > 2 {
		t.Fatalf("true terminal conflict disposition = %+v", counts)
	}
	assertFinalizeOutcomes(t, d, 0, 0, 1)
	request, err := st.LoadTurnRequest(context.Background(), aID)
	if err != nil || request.Status != "interrupted" || request.FinalizationHash != nil {
		t.Fatalf("terminal conflict fabricated a durable outcome: %+v %v", request, err)
	}
	detail, err := st.ReadHistoryDetail(context.Background(), bID)
	if err != nil || detail.Request.Status != "completed" {
		t.Fatalf("new head was lost after the terminal conflict: %+v %v", detail.Request, err)
	}
	hash := sameTargetSessionHash(t, d, "same-target-conflict")
	if head := sameTargetSessionHead(t, db, hash); head != bID {
		t.Fatalf("terminal conflict moved the newer head: got %s want %s", head, bID)
	}
	if calls != 2 {
		t.Fatalf("terminal conflict replayed the network: sends=%d", calls)
	}
}

// A request that became terminal between delivery and the queued handoff can
// never match the frozen digest. That is a proven terminal outcome: the first
// write must discard it and count one abandonment instead of enqueueing a
// background retry that can only fail again, and it must never gate.
func TestSameTargetInitialTerminalWriteDoesNotRetry(t *testing.T) {
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(http.StatusOK, hotOK), nil
	}), sameTargetDeterministicIDs())
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, d, strings.Repeat("f", 32))
	w, err := failoverDispatchSession(d, context.Background(), false, "same-target-initial-terminal")
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("fixture delivered reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	aID, bID := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	// Simulate startup recovery before the queued first handoff: the request is
	// already terminal with no digest, so the frozen job can only conflict.
	if _, err := db.Exec(`UPDATE request_records SET status='interrupted' WHERE request_id=?`, aID); err != nil {
		t.Fatal(err)
	}
	release()
	waitSameTargetFirstAttempt(t, d)
	waitCommittedWork(t, d, func() bool { return d.queue.Counts().Pending == 0 })

	// Only the two worker blockers were written. The rejected first handoff is
	// failed/discarded once and did not enter the retry class.
	counts := d.queue.Counts()
	if counts.Written != 2 || counts.Failed != 1 || counts.Discarded != 1 || counts.Pending != 0 {
		t.Fatalf("initial terminal disposition = %+v", counts)
	}
	assertFinalizeOutcomes(t, d, 0, 0, 1)

	// The terminal conflict did not gate the next turn.
	w, err = failoverDispatchSession(d, context.Background(), false, "same-target-initial-terminal")
	if err != nil || w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("initial terminal conflict gated the next turn: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	waitSameTargetCompleted(t, d, st, bID)
	request, err := st.LoadTurnRequest(context.Background(), aID)
	if err != nil || request.Status != "interrupted" || request.FinalizationHash != nil {
		t.Fatalf("terminal conflict fabricated a durable outcome: %+v %v", request, err)
	}
}

func TestSameTargetFinalizeFailureDoesNotGateNextTurnLegacy(t *testing.T) {
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(http.StatusOK, hotOK), nil
	}), sameTargetDeterministicIDs())
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, d, strings.Repeat("f", 32))
	w, err := failoverDispatchSession(d, context.Background(), false, "same-target-finalize-legacy")
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("fixture delivered reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	aID, bID := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	dropFailure := failSameTargetFinalization(t, db, aID)
	release()
	waitSameTargetFirstAttempt(t, d)

	// Hold the worker again so the failed retry cannot compete with B's own
	// admission writes. The session barrier, when wrongly present, remains
	// visible while B is dispatched.
	releaseWorker := blockSameTargetCompletionWorker(t, d, strings.Repeat("d", 32))

	// The failed same-target write must not open a session barrier.
	w, err = failoverDispatchSession(d, context.Background(), false, "same-target-finalize-legacy")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("same-target finalization failure gated the next turn: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	if calls != 2 {
		t.Fatalf("next turn reused an upstream send: sends=%d", calls)
	}

	dropFailure()
	releaseWorker()
	waitSameTargetCompleted(t, d, st, aID, bID)

	assertSameTargetCompletedOnce(t, st, aID)
	assertSameTargetCompletedOnce(t, st, bID)
	hash := sameTargetSessionHash(t, d, "same-target-finalize-legacy")
	if head := sameTargetSessionHead(t, db, hash); head != bID {
		t.Fatalf("late same-target retry moved the newer head: got %s want %s", head, bID)
	}
	if calls != 2 {
		t.Fatalf("terminal retry replayed the network: sends=%d", calls)
	}
	assertFinalizeOutcomes(t, d, 0, 1, 0)
	assertFinalizeOutcomes(t, d, 0, 0, 0)
}

func TestSameTargetFinalizeTimeoutRetriesWithoutGatingLegacy(t *testing.T) {
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(http.StatusOK, hotOK), nil
	}), sameTargetDeterministicIDs())
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, d, strings.Repeat("f", 32))
	w, err := failoverDispatchSession(d, context.Background(), false, "same-target-timeout-legacy")
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("fixture delivered reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	aID, bID := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	unlock := lockSameTargetSQLiteWriter(t)
	release()
	waitSameTargetFirstAttempt(t, d)
	if !d.queue.TelemetryDegraded() {
		t.Fatal("failed same-target handoff did not latch degraded telemetry")
	}

	// Keep the worker stopped so the next turn starts before the retry can
	// acquire the released store writer.
	releaseWorker := blockSameTargetCompletionWorker(t, d, strings.Repeat("d", 32))
	unlock()

	w, err = failoverDispatchSession(d, context.Background(), false, "same-target-timeout-legacy")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("same-target timed-out finalization gated the next turn: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	if calls != 2 {
		t.Fatalf("next turn reused an upstream send: sends=%d", calls)
	}

	releaseWorker()
	waitSameTargetCompleted(t, d, st, aID, bID)

	assertSameTargetCompletedOnce(t, st, aID)
	assertSameTargetCompletedOnce(t, st, bID)
	hash := sameTargetSessionHash(t, d, "same-target-timeout-legacy")
	if head := sameTargetSessionHead(t, db, hash); head != bID {
		t.Fatalf("late same-target retry moved the newer head: got %s want %s", head, bID)
	}
	if calls != 2 {
		t.Fatalf("terminal retry replayed the network: sends=%d", calls)
	}
	timeouts, retrySuccess, abandoned := d.TakeFinalizeOutcomes()
	if timeouts < 1 || retrySuccess != 1 || abandoned != 0 {
		t.Fatalf("timeout finalize outcomes = timeout:%d retry_success:%d abandoned:%d", timeouts, retrySuccess, abandoned)
	}
	// The latch is lifetime evidence from the failed first write; a later
	// successful metadata-only retry must not turn a degraded shutdown clean.
	if !d.queue.TelemetryDegraded() {
		t.Fatal("successful retry cleared the failed-handoff degradation")
	}
}

func TestSameTargetFinalizeFailureDoesNotGateNextTurnAllocation(t *testing.T) {
	const sessionID = "same-target-finalize-allocation"
	f := newAllocationAppFixture(t, allocationAppDocument(
		[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2,
	), 50*time.Millisecond, sameTargetDeterministicIDs())
	db := sameTargetFixtureDB(t)

	release := blockSameTargetCompletionWorker(t, f.d, strings.Repeat("f", 32))
	w, err := f.dispatch(sessionID)
	if err != nil || w.Code != http.StatusOK || f.transport.count("a.invalid") != 1 {
		t.Fatalf("fixture delivered allocation reply: status=%d sends=%v err=%v", w.Code, f.transport.hosts, err)
	}
	aID, bID := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	dropFailure := failSameTargetFinalization(t, db, aID)
	release()
	waitSameTargetFirstAttempt(t, f.d)
	releaseWorker := blockSameTargetCompletionWorker(t, f.d, strings.Repeat("d", 32))

	// The allocation fixture uses a virtual clock. Keep the next dispatch on
	// that clock so the entrance wait expires deterministically; a correct
	// non-gating implementation returns before the first timer fires.
	done := f.dispatchAsync(context.Background(), sessionID)
	var result allocationDispatchResult
	deadline := time.After(10 * time.Second)
	for result.w == nil {
		select {
		case result = <-done:
		case <-f.clock.armed:
			f.clock.advance(6 * time.Second)
		case <-deadline:
			t.Fatal("allocation next turn did not finish its virtual entrance budget")
		}
	}
	w, err = result.w, result.err
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("same-target allocation finalization failure gated the next turn: status=%d sends=%v err=%v", w.Code, f.transport.hosts, err)
	}
	if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("next allocation turn reused an upstream send: sends=%v", f.transport.hosts)
	}

	dropFailure()
	releaseWorker()
	waitSameTargetCompleted(t, f.d, f.st, aID, bID)

	assertSameTargetCompletedOnce(t, f.st, aID)
	assertSameTargetCompletedOnce(t, f.st, bID)
	hash := sameTargetSessionHash(t, f.d, sessionID)
	if head := sameTargetSessionHead(t, db, hash); head != bID {
		t.Fatalf("late allocation retry moved the newer head: got %s want %s", head, bID)
	}
	state, err := f.st.LoadAllocationState(context.Background(), hash, "build")
	if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != bID {
		t.Fatalf("allocation head changed after the late retry: %+v %v", state.HeadRequestID, err)
	}
	for _, binding := range state.Bindings {
		if binding.GroupID == "pool" && binding.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("late retry moved the newer allocation binding: %+v", binding)
		}
	}
	if count := f.transport.count("a.invalid"); count != 2 {
		t.Fatalf("allocation terminal retry replayed the network: sends=%d", count)
	}
	assertFinalizeOutcomes(t, f.d, 0, 1, 0)
}
