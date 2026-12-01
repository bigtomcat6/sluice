package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
)

func newIntegrationHarness(t *testing.T, path string, cfg config.Loaded, at time.Time, resolve func(context.Context, credentials.Ref) (string, error), ids *seqIDs) *harness {
	t.Helper()
	if resolve == nil {
		resolve = defaultResolver
	}
	if ids == nil {
		ids = &seqIDs{}
	}
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	clk, rt, recorder := &fakeClock{at: at}, &recordingTransport{}, &relayRecorder{}
	runtime, _ := testRuntimeFor(t, t.TempDir(), cfg, hotCatalog(), hotAccounts())
	d, err := newRoutingDispatcher(cfg, st, q, testSecret(), runtime, seams{now: clk.now, resolveCredential: resolve, newRequestID: ids.next, roundTrip: rt, relay: recorder.relay})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, d: d, st: st, q: q, rt: rt, relay: recorder, clk: clk, ids: ids}
}

// Keep the actual independent SQLite write-lock fixture shared by Hot faults.
func acquireAppWriteLock(t *testing.T, path string) func() {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := raw.Conn(context.Background())
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		raw.Close()
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK"); _ = conn.Close(); _ = raw.Close() })
	}
}
func assertStoreCode(t *testing.T, err error, want string) {
	t.Helper()
	var se *store.Error
	if err == nil || !errors.As(err, &se) || se.Code != want {
		t.Fatalf("want store code %s, got %v", want, err)
	}
}
func readDurableBytes(t *testing.T, path string) []byte {
	t.Helper()
	combined, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if wal, err := os.ReadFile(path + "-wal"); err == nil {
		combined = append(combined, wal...)
	}
	if shm, err := os.ReadFile(path + "-shm"); err == nil {
		combined = append(combined, shm...)
	}
	return combined
}

// A late A completion MAX-updates activity but never restores A over the
// actual newer B binding. Both retained request rows preserve frozen owners.
func TestCompletionIntegrationHistoricalProviderIsolation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var rtMu sync.Mutex
	attempts := 0
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		rtMu.Lock()
		attempts++
		n := attempts
		rtMu.Unlock()
		if n == 1 {
			close(started)
			<-release
		}
		return hotResponse(200, hotOK), nil
	})})
	done := make(chan error, 1)
	go func() { done <- hotDispatch(d, httptest.NewRecorder(), hotBody) }()
	joined := false
	t.Cleanup(func() {
		unblock()
		if !joined {
			<-done
		}
	})
	select {
	case <-started:
	case err := <-done:
		joined = true
		t.Fatal("request did not reach network", err)
	case <-time.After(5 * time.Second):
		t.Fatal("request never started")
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	joined = true
	hotShutdown(t, q, false)
	a, b := hotRecord(t, st, 1), hotRecord(t, st, 2)
	if a.ProviderID != "a" || b.ProviderID != "b" || a.Status != "completed" || b.Status != "completed" {
		t.Fatal("completion replaced frozen request owner")
	}
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
	if err != nil || binding.ProviderID != "b" || binding.LastActivityAtMS != max(a.StartedAtMS, b.StartedAtMS) {
		t.Fatal("late completion changed provider/lowered MAX activity", err)
	}
	rtMu.Lock()
	defer rtMu.Unlock()
	if attempts != 2 {
		t.Fatal("completion replayed request")
	}
}

func TestCompletionIntegrationRecoveryUncertaintyAndBindingReuse(t *testing.T) {
	d, st, q, path := hotHarness(t, seams{})
	hash := strings.Repeat("a", 64)
	request, err := gateway.ValidateRequest(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(context.Background(), "deepseek", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Simulated crash has a real admitted row and no network/completion.
	d.router.End(sel, time.Now(), nil, false)
	hotShutdown(t, q, false)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := reopened.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil || r.Status != "interrupted" || r.CommitState != "unknown" || r.RecoveredAtMS == nil || r.FinishedAtMS != nil || r.DurationMS != nil || r.TTFTMS != nil || r.PromptTokens != nil || r.CachedTokens != nil || r.OutputTokens != nil || r.DispatchAtMS != nil || r.UpstreamStatus != nil {
		t.Fatal("recovery fabricated result", err)
	}
	q2 := store.NewCompletionQueue(reopened)
	defer q2.Shutdown(context.Background())
	var ids seqIDs
	ids.n = 100
	restartRuntime, _ := hotRuntime(t)
	d2, err := newRoutingDispatcher(hotConfig(t), reopened, q2, testSecret(), restartRuntime, seams{resolveCredential: defaultResolver, newRequestID: ids.next})
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"assistant","content":"continue"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	next, _, err := d2.router.Begin(context.Background(), "deepseek", hash, continuation, time.Now())
	if err != nil || next.Route.ProviderID != "a" || next.Decision != "turn_continuation" {
		t.Fatal("restart lost durable continuation", err)
	}
	d2.router.End(next, time.Now(), nil, false)
}
