package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// observedBool fails on an unknown observation: nil must never be read as
// false, and a tri-state that stays nil cannot pass this test.
func observedBool(t *testing.T, got *bool, want bool) {
	t.Helper()
	if got == nil {
		t.Fatalf("dispatch observation is unknown, want %t", want)
	}
	if *got != want {
		t.Fatalf("dispatch observation is %t, want %t", *got, want)
	}
}

// observationModel is a deterministic local detector double. It fails only on
// the selected Find call so a prior attempt's real call stays observable.
type observationModel struct {
	privacyFailModel
	calls  int
	failAt int
	onFind func()
}

func (m *observationModel) Find(_ context.Context, texts []string, _ privacy.Priority, identity privacy.ModelIdentity) (privacy.FindResult, error) {
	m.calls++
	if m.onFind != nil {
		m.onFind()
	}
	if m.calls == m.failAt {
		return privacy.FindResult{}, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	return privacy.FindResult{Matches: make([][]privacy.Found, len(texts)), ModelArtifact: identity}, nil
}

// TestUsageDispatchObservationBoundaries exercises every reachable transport
// boundary for the one-send and attempt paths. A branch that cannot be
// reached from a validated configuration is skipped and inventoried in the
// task report instead of being faked.
func TestUsageDispatchObservationBoundaries(t *testing.T) {
	cases := []struct {
		mode         string
		scenario     string
		wantCalls    int64
		parentKnown  bool
		wantParent   bool
		wantAttempts []bool
		wantStatus   string
	}{
		// Version 5 routes always use the attempt path, so the former single
		// parent-summary rows now carry one attempt observation instead.
		{"single", "prepare", 0, false, false, []bool{false}, "failed"},
		{"single", "privacy", 0, false, false, []bool{false}, "failed"},
		{"single", "new_request", 0, true, false, nil, "failed"},
		{"single", "precall_cancel", 0, true, false, nil, "cancelled"},
		{"single", "transport_error", 1, false, false, []bool{true}, "failed"},
		{"single", "nil_response", 1, false, false, []bool{true}, "failed"},
		{"single", "postcall_cancel", 1, false, false, []bool{true}, "cancelled"},
		{"single", "response", 1, false, false, []bool{true}, "completed"},
		{"attempts", "prepare", 0, true, false, nil, "failed"},
		{"attempts", "privacy", 0, false, false, []bool{false}, "failed"},
		{"attempts", "new_request", 0, false, false, []bool{false}, "failed"},
		{"attempts", "precall_cancel", 0, true, false, nil, "cancelled"},
		{"attempts", "attempt_stop", 0, false, false, []bool{false}, "failed"},
		{"attempts", "postprivacy_stop", 0, false, false, []bool{false}, "failed"},
		{"attempts", "transport_error", 1, false, false, []bool{true}, "failed"},
		{"attempts", "nil_response", 1, false, false, []bool{true}, "failed"},
		// A plain 400 now takes task C's one ordinary switch, so both real
		// sends are observed and both attempts are dispatched.
		{"attempts", "http_error", 2, false, false, []bool{true, true}, "failed"},
		{"attempts", "postcall_cancel", 1, false, false, []bool{true}, "cancelled"},
		{"attempts", "response", 1, false, false, []bool{true}, "completed"},
		// A previous real call must not be copied onto the next attempt that
		// never reached the transport; the parent result still fails with only
		// one real call.
		{"attempts", "retry_then_privacy", 1, false, false, []bool{true, false}, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.mode+"/"+tc.scenario, func(t *testing.T) {
			calls, parent, attempts, status := runDispatchObservation(t, tc.mode, tc.scenario)
			if calls != tc.wantCalls {
				t.Fatalf("observation changed network behavior: calls=%d want=%d", calls, tc.wantCalls)
			}
			if status != tc.wantStatus {
				t.Fatalf("terminal status=%q want=%q", status, tc.wantStatus)
			}
			if tc.parentKnown {
				observedBool(t, parent, tc.wantParent)
			} else if parent != nil {
				t.Fatalf("parent observation must stay unknown when attempts exist, got %t", *parent)
			}
			if len(attempts) != len(tc.wantAttempts) {
				t.Fatalf("attempt observations=%d want=%d", len(attempts), len(tc.wantAttempts))
			}
			for i := range tc.wantAttempts {
				observedBool(t, attempts[i], tc.wantAttempts[i])
			}
		})
	}
}

func runDispatchObservation(t *testing.T, mode, scenario string) (int64, *bool, []*bool, string) {
	t.Helper()
	switch {
	case scenario == "new_request":
		t.Skip("request construction cannot fail for a canonical configured URL; defensive branch is inventoried in the task report")
	case mode == "attempts" && scenario == "prepare":
		t.Skip("BeginAttempt already validates the assembled body, so this defensive branch has no product input")
	}
	attemptMode := mode == "attempts"
	var calls atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(200, hotOK), nil
	})
	switch scenario {
	case "transport_error":
		transport = func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("synthetic transport failure")
		}
	case "nil_response":
		transport = func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, nil
		}
	case "http_error":
		transport = func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return hotResponse(400, `{}`), nil
		}
	case "postcall_cancel":
		transport = func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			cancel()
			return nil, context.Canceled
		}
	case "retry_then_privacy":
		transport = func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return hotResponse(429, `{}`), nil
			}
			return hotResponse(200, hotOK), nil
		}
	}
	d, st := failoverDispatcher(t, attemptMode, transport)
	var stopped atomic.Bool
	if scenario == "attempt_stop" {
		var checks atomic.Int64
		// The first check admits the candidate; the post-lease check stops it.
		d.draining = func() bool { return checks.Add(1) > 1 }
	}
	if scenario == "postprivacy_stop" {
		// Flipping drain after local preparation stops right before the send.
		d.draining = func() bool { return stopped.Load() }
	}
	if scenario == "privacy" || scenario == "retry_then_privacy" || scenario == "postprivacy_stop" {
		model := &observationModel{failAt: 1}
		if scenario == "retry_then_privacy" {
			model.failAt = 2
		}
		if scenario == "postprivacy_stop" {
			model.failAt = 0
			model.onFind = func() { stopped.Store(true) }
		}
		privacyModelFixture(t, d, true, "", model)
	}
	var id string
	switch {
	case mode == "single" && scenario == "prepare":
		sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("b", 64), mustFailoverValidated(t), d.now())
		if err != nil {
			t.Fatal(err)
		}
		sel.Body = json.RawMessage(`{"stream":null}`) // Real post-admission PrepareRequest failure.
		if err := d.runFailover(context.Background(), httptest.NewRecorder(), sel); err == nil {
			t.Fatal("post-Start prepare failure was dispatched")
		}
		id = sel.RequestID
	case mode == "single" && scenario == "precall_cancel":
		sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("b", 64), mustFailoverValidated(t), d.now())
		if err != nil {
			t.Fatal(err)
		}
		canceled, stop := context.WithCancel(context.Background())
		stop()
		if err := d.runFailover(canceled, httptest.NewRecorder(), sel); err == nil {
			t.Fatal("pre-call cancellation was dispatched")
		}
		id = sel.RequestID
	case mode == "attempts" && scenario == "precall_cancel":
		sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("b", 64), mustFailoverValidated(t), d.now())
		if err != nil {
			t.Fatal(err)
		}
		canceled, stop := context.WithCancel(context.Background())
		stop()
		if err := d.runFailover(canceled, httptest.NewRecorder(), sel); err == nil {
			t.Fatal("expired attempt path dispatched")
		}
		id = sel.RequestID
	default:
		_, dispatchErr := failoverDispatch(d, ctx, false)
		if scenario == "response" {
			if dispatchErr != nil {
				t.Fatalf("response path failed: %v", dispatchErr)
			}
		} else if dispatchErr == nil {
			t.Fatalf("%s terminated without its expected error", scenario)
		}
		id = fmt.Sprintf("%032x", 1)
	}
	if !attemptMode {
		hotShutdown(t, d.queue, false)
	} else {
		waitCompletionIdle(t, d.queue)
	}
	parent, attempts, status := loadDispatchObservation(t, st, id)
	return calls.Load(), parent, attempts, status
}

func loadDispatchObservation(t *testing.T, st *store.Store, id string) (*bool, []*bool, string) {
	t.Helper()
	row, err := st.LoadTurnRequest(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.ReadAttempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	attempts := make([]*bool, len(rows))
	for i := range rows {
		attempts[i] = rows[i].DispatchStarted
	}
	return row.DispatchStarted, attempts, row.Status
}

// TestUsageDispatchCrashRemainsUnknown simulates a crash after the durable
// attempt exists but before any outcome is written. Recovery must not invent
// evidence and must never replay the request.
func TestUsageDispatchCrashRemainsUnknown(t *testing.T) {
	var calls atomic.Int64
	_, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(200, hotOK), nil
	}))
	ctx := context.Background()
	id := strings.Repeat("d", 32)
	revision := strings.Repeat("c", 64)
	if err := st.StartTurn(ctx, store.TurnStartInput{
		RequestID: id,
		Binding: store.TurnBinding{
			SessionHash: strings.Repeat("a", 64), EndpointID: "build", ProviderID: "fake", ModelID: "large",
			CreatedAtMS: 1, LastActivityAtMS: 1,
		},
		UpstreamModel: "vendor/large", ConfigRevision: revision, TurnKind: "new_turn",
		Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartAttempt(ctx, store.AttemptStart{
		RequestID: id, Number: 1, ProviderID: "fake", ModelID: "large",
		UpstreamModel: "vendor/large", ConfigRevision: revision, Reason: "initial", StartedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := st.LoadTurnRequest(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := st.ReadAttempts(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "interrupted" || row.FinishedAtMS != nil {
		t.Fatalf("recovery fabricated a terminal result: %+v", row)
	}
	if row.DispatchStarted != nil {
		t.Fatal("recovery invented a parent dispatch observation")
	}
	if len(attempts) != 1 || attempts[0].Status != "interrupted" || attempts[0].DispatchStarted != nil {
		t.Fatalf("recovery invented attempt evidence: %+v", attempts)
	}
	if calls.Load() != 0 {
		t.Fatal("recovery replayed the request")
	}
}

// TestUsageDispatchObservationFinalBarrier forces the terminal write to fail
// once, then lets the bounded metadata retry succeed. The retry must not send
// anything again and must persist the same final selection and evidence.
func TestUsageDispatchObservationFinalBarrier(t *testing.T) {
	var calls atomic.Int64
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return hotResponse(429, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	}))
	before, _ := d.router.CurrentSelection("build")
	db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP TRIGGER IF EXISTS usage_observe_barrier`)
		_, _ = db.Exec(`DROP TABLE IF EXISTS usage_observe_armed`)
		_ = db.Close()
	})
	// The trigger is disarmed by a separate row instead of DDL so the bounded
	// metadata retry never races a schema change on its own connection.
	if _, err := db.Exec(`CREATE TABLE usage_observe_armed(armed INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO usage_observe_armed VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER usage_observe_barrier BEFORE UPDATE OF finalization_hash ON request_records WHEN (SELECT armed FROM usage_observe_armed)=1 BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	w, dispatchErr := failoverDispatch(d, context.Background(), false)
	id := fmt.Sprintf("%032x", 1)
	// R4 restores main's non-blocking completion handoff. An accepted success
	// cannot return a worker error synchronously; observe degradation separately.
	if dispatchErr != nil || w.Code != 200 {
		t.Fatalf("barrier failure surfaced wrongly: status=%d err=%v", w.Code, dispatchErr)
	}
	waitCommittedWork(t, d, d.queue.TelemetryDegraded)
	hash, continuation := committedContinuation(t, d)
	if _, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); err == nil || !strings.Contains(err.Error(), session.CodeFinalizePending) {
		t.Fatal("failed backup rebind did not retain its session barrier")
	}
	if calls.Load() != 2 {
		t.Fatal("barrier changed network behavior", calls.Load())
	}
	armed := time.Now().Add(time.Second)
	for {
		if _, err := db.Exec(`UPDATE usage_observe_armed SET armed=0`); err == nil {
			break
		} else if time.Now().After(armed) {
			t.Fatalf("barrier could not be disarmed: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	deadline := time.Now().Add(5 * time.Second)
	var row store.TurnRequestRecord
	for {
		row, err = st.LoadTurnRequest(context.Background(), id)
		if err == nil && row.Status != "inflight" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("metadata retry never finalized: %+v %v", row, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 2 {
		t.Fatal("metadata retry sent a request", calls.Load())
	}
	if row.Status != "completed" || row.AttemptCount != 2 || row.EffectiveProvider == nil || *row.EffectiveProvider != "b" {
		t.Fatalf("retried final metadata changed: %+v", row)
	}
	if row.DispatchStarted != nil {
		t.Fatal("attempt parent aggregated attempt evidence")
	}
	attempts, err := st.ReadAttempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("retried attempt count=%d", len(attempts))
	}
	observedBool(t, attempts[0].DispatchStarted, true)
	observedBool(t, attempts[1].DispatchStarted, true)
	binding, err := st.LoadTurnBinding(context.Background(), row.SessionHash, "build")
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("final binding selection changed: %+v %v", binding, err)
	}
	after, _ := d.router.CurrentSelection("build")
	if before != after {
		t.Fatal("metadata retry changed the frozen selection")
	}
}
