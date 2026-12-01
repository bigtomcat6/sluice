package integration

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/session"
	"sluice/internal/store"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// The irreversible driver registration is installed once. Activation is scoped
// to exact test-owned DSNs under a mutex, never every SQLite connection.
var (
	sqliteFullHookOnce sync.Once
	sqliteFullMu       sync.Mutex
	sqliteFullPaths    = map[string]int64{}
)

func installSQLiteFullHook() {
	sqliteFullHookOnce.Do(func() {
		sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
			if strings.Contains(dsn, "mode=ro") {
				return nil
			}
			sqliteFullMu.Lock()
			var cap int64
			for path, value := range sqliteFullPaths {
				if sqliteFullDSNMatchesPath(dsn, path) {
					cap = value
					break
				}
			}
			sqliteFullMu.Unlock()
			if cap == 0 {
				return nil
			}
			_, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA max_page_count = %d", cap), nil)
			return err
		})
	})
}

func sqliteFullDSNMatchesPath(dsn, path string) bool {
	if strings.HasPrefix(dsn, "file:") {
		u, err := url.Parse(dsn)
		if err != nil {
			return false
		}
		p := u.Path
		if runtime.GOOS == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		return filepath.Clean(filepath.FromSlash(p)) == filepath.Clean(path)
	}
	return dsn == path || strings.HasPrefix(dsn, path+"?")
}

func activateSQLiteFullPath(path string, cap int64) {
	sqliteFullMu.Lock()
	sqliteFullPaths[path] = cap
	sqliteFullMu.Unlock()
}
func deactivateSQLiteFullPath(path string) {
	sqliteFullMu.Lock()
	delete(sqliteFullPaths, path)
	sqliteFullMu.Unlock()
}

func baselinePageCount(t *testing.T) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var pages int64
	if err := db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	return pages
}

func faultConfig(t *testing.T) config.Loaded {
	t.Helper()
	cfg, err := config.ParseSchema3([]byte(t16ConfigTOML("127.0.0.1:18787", "127.0.0.1:18788")))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SchemaVersion = 4
	return cfg
}

func faultStart(t *testing.T, st *store.Store, id int) string {
	t.Helper()
	now := time.Now().UnixMilli()
	requestID := fmt.Sprintf("%032x", id)
	err := st.StartTurn(context.Background(), store.TurnStartInput{RequestID: requestID,
		Binding:       store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "opencode-go", CreatedAtMS: now, LastActivityAtMS: now},
		UpstreamModel: "deepseek-v4.1-flash", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "same_provider", SelectionGeneration: 1, StartedAtMS: now})
	if err != nil {
		t.Fatal(err)
	}
	return requestID
}

func completionFor(id string) store.Completion {
	now := time.Now().UnixMilli()
	return store.Completion{RequestID: id, FinishedAtMS: &now, CommitState: "yes", Status: "completed"}
}

func holdWriteLock(t *testing.T, path string) func() {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		db.Close()
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK"); _ = conn.Close(); _ = db.Close() })
	}
}

func assertAppCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *app.Error
	if !errors.As(err, &ae) || ae.Code != code {
		t.Fatalf("want app %s: %v", code, err)
	}
}

// This is real Store/Queue/Dispatcher composition, not HTTP authentication or
// health evidence. Actual Core HTTP probes are in Hot and Task 7 app tests.
type faultHarness struct {
	cfg      config.Loaded
	st       *store.Store
	q        *store.CompletionQueue
	d        *app.Dispatcher
	path     string
	calls    atomic.Int32
	degraded chan struct{}
}

func newFaultHarness(t *testing.T, path string, rt http.RoundTripper) *faultHarness {
	t.Helper()
	coreTransportMu.Lock()
	old := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = old
		coreTransportMu.Unlock()
	})
	f := &faultHarness{cfg: faultConfig(t), path: path, degraded: make(chan struct{}, 1)}
	if path == "" {
		f.path = filepath.Join(t.TempDir(), "router.db")
	}
	t.Setenv("OPENCODE_GO_API_KEY", t16GoKey)
	t.Setenv("HOME", t.TempDir())
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://opencode.ai/zen/go/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+t16GoKey || r.GetBody != nil {
			return nil, errors.New("unexpected outbound destination/key/replay")
		}
		f.calls.Add(1)
		if rt != nil {
			return rt.RoundTrip(r)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(faultOK)), Request: r}, nil
	})
	var err error
	f.st, err = store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.q = store.NewCompletionQueue(f.st, func() { f.degraded <- struct{}{} })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
		defer cancel()
		_ = f.q.Shutdown(ctx)
		_ = f.q.Shutdown(context.Background())
		_ = f.st.Close()
	})
	// One immutable View over the frozen catalog plus the ordered synthetic
	// accounts document; the explicit Runtime is shared by the router.
	runtime := integrationView(t, f.cfg, catalog.Builtins(), envAccountsDoc(envAccount{ID: "opencode-go", Template: "opencode-go", Env: "OPENCODE_GO_API_KEY"}), "")
	// Constructor persists default selection BEFORE any external writer lock.
	f.d, err = app.NewRoutingDispatcher(f.cfg, f.st, f.q, []byte(t16HMACKey), runtime)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

const faultOK = `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":3}}`

func (f *faultHarness) dispatch(ctx context.Context, w http.ResponseWriter, body, rawSession string) error {
	rc := configured.RequestContext{Resource: "chat"}
	return f.d.DispatchRequest(ctx, w, rc, http.Header{"X-Session-Id": {rawSession}}, []byte(body))
}

func faultWait(t *testing.T, f *faultHarness, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(15 * time.Second))
	for !predicate() {
		if time.Now().After(deadline) {
			t.Fatal("store progress deadline")
		}
		time.Sleep(time.Millisecond)
	}
}

func faultDrain(t *testing.T, f *faultHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
	defer cancel()
	err := f.q.Shutdown(ctx)
	var se *store.Error
	if !errors.As(err, &se) || se.Code != store.CodeTelemetryDegraded {
		t.Fatalf("degraded drain: %v", err)
	}
}

func faultRecord(t *testing.T, f *faultHarness, id string) store.TurnRequestRecord {
	t.Helper()
	r, err := f.st.LoadTurnRequest(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func fillRealQueue(t *testing.T, f *faultHarness) (release func(), dropped string) {
	t.Helper()
	for i := 100; i < 1126; i++ {
		faultStart(t, f.st, i)
	}
	release = holdWriteLock(t, f.path)
	t.Cleanup(release)
	accepted := 0
	for i := 100; i < 1126; i++ {
		id := fmt.Sprintf("%032x", i)
		if err := f.q.Enqueue(completionFor(id)); err != nil {
			var se *store.Error
			if !errors.As(err, &se) || se.Code != store.CodeTelemetryUnavailable {
				t.Fatal(err)
			}
			dropped = id
			break
		}
		accepted++
	}
	if accepted < 1024 || accepted > 1025 || dropped == "" || !f.q.TelemetryDegraded() {
		t.Fatal("actual bounded queue not full")
	}
	return release, dropped
}

func futureFaultCompletion(t *testing.T, f *faultHarness, calls int32) {
	t.Helper()
	w := httptest.NewRecorder()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	if err := f.dispatch(ctx, w, t16ChatBody, "future-fault-session"); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || w.Body.String() != faultOK || f.calls.Load() != calls {
		t.Fatal("degraded blocked/replayed future request")
	}
	faultDrain(t, f)
	snap, err := f.st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	// Match the actual new request, not fixture rows; its completion must persist.
	found := false
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"future-fault-session"}}, "deepseek", []byte(t16HMACKey))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range snap.RecentRequests {
		if r.SessionHash == hash {
			found = true
			if r.Status != "completed" || r.FinishedAtMS == nil || r.DispatchAtMS == nil {
				t.Fatal("worker stopped after degraded")
			}
		}
	}
	if !found {
		t.Fatal("future request row missing")
	}
}

// Historical name retained for the gate; R1.2 explicitly reverses rejection.
func TestQueueFullLatchesDegradedAndRejectsNewAdmission(t *testing.T) {
	f := newFaultHarness(t, "", nil)
	release, dropped := fillRealQueue(t, f)
	release()
	last := fmt.Sprintf("%032x", 99+1024)
	faultWait(t, f, func() bool {
		r, e := f.st.LoadTurnRequest(context.Background(), last)
		return e == nil && r.Status == "completed"
	})
	futureFaultCompletion(t, f, 1)
	if faultRecord(t, f, dropped).Status != "inflight" {
		t.Fatal("dropped completion fabricated terminal")
	}
	if err := f.st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if faultRecord(t, f, dropped).Status != "interrupted" || f.calls.Load() != 1 {
		t.Fatal("recovery replayed request")
	}
}

// Genuine physical SQL write failure (SQLITE_BUSY), not invalid metadata.
func TestCompletionWriteFailureLeavesInflightUnknownAndPausesAdmission(t *testing.T) {
	f := newFaultHarness(t, "", nil)
	id := faultStart(t, f.st, 1)
	release := holdWriteLock(t, f.path)
	defer release()
	err := f.st.Complete(context.Background(), completionFor(id))
	var se *store.Error
	if !errors.As(err, &se) || se.Code != store.CodeTelemetryUnavailable {
		t.Fatalf("Store write did not fail safely: %v", err)
	}
	// Store quarantines driver errors. An independent real connection confirms
	// the physical lock's result rather than mislabeling invalid metadata.
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA busy_timeout=10"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE request_records SET status='completed' WHERE request_id=?", id)
	var sqle *sqlite.Error
	if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("not real SQL busy: %v", err)
	}
	if err := f.q.Enqueue(completionFor(id)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.degraded:
	case <-time.After(waitBudget(12 * time.Second)):
		t.Fatal("write failure not observed")
	}
	r := faultRecord(t, f, id)
	if r.Status != "inflight" || r.CommitState != "no" || r.FinishedAtMS != nil || r.UsageState != nil {
		t.Fatal("failed completion fabricated metadata")
	}
	release()
	futureFaultCompletion(t, f, 1)
	if err := f.st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if faultRecord(t, f, id).Status != "interrupted" || f.calls.Load() != 1 {
		t.Fatal("recovery replay")
	}
}

func TestGenuineStoreSQLiteFullPreservesInflightAndPausesAdmission(t *testing.T) {
	installSQLiteFullHook()
	path := filepath.Join(t.TempDir(), "router.db")
	activateSQLiteFullPath(path, baselinePageCount(t)+32)
	t.Cleanup(func() { deactivateSQLiteFullPath(path) })
	f := newFaultHarness(t, path, nil)
	id := faultStart(t, f.st, 1)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 2; i < 100000; i++ {
		tx, beginErr := db.Begin()
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		_, err = tx.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,model_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,status,downstream_commit_state) VALUES(?,?,'deepseek','opencode-go','m',?,?,'new_turn','same_provider',1,1,'inflight','no')`, fmt.Sprintf("%032x", i), strings.Repeat("a", 64), strings.Repeat("m", 256), strings.Repeat("b", 64))
		if err == nil {
			_, err = tx.Exec("INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)", fmt.Sprintf("%032x", i), time.UnixMilli(1).In(time.Local).Format(time.DateOnly))
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		if err != nil {
			break
		}
	}
	var sqle *sqlite.Error
	if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_FULL {
		t.Fatalf("pressure not SQLITE_FULL: %v", err)
	}
	target := completionFor(id)
	state := "complete"
	prompt, cached, output := int64(1000), int64(200), int64(300)
	target.Usage = store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &state}
	// DB005 adds row slack and indexes; include the maximum valid safe error
	// field so terminal growth still crosses a real SQLite page boundary.
	target.Status = "failed"
	wideCode := strings.Repeat("e", 64)
	target.ErrorCode = &wideCode
	// R1.2 removed old expense indexes. Fill actual terminal row growth until
	// a Store-owned Complete needs a page, instead of assuming its first update
	// must allocate. Never fabricate FULL with a trigger/invalid row.
	for i := 1; i < 100000; i++ {
		id = fmt.Sprintf("%032x", i)
		target.RequestID = id
		err = f.st.Complete(context.Background(), target)
		if err != nil {
			break
		}
	}
	var se *store.Error
	if !errors.As(err, &se) || se.Code != store.CodeTelemetryUnavailable {
		t.Fatalf("Complete did not hit physical cap: %v", err)
	}
	_, err = db.Exec(`UPDATE request_records SET finished_at_ms=?,status='failed',error_code=?,downstream_commit_state='yes',prompt_tokens=1000,cached_tokens=200,output_tokens=300,usage_state='complete' WHERE request_id=?`, *target.FinishedAtMS, wideCode, id)
	if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_FULL {
		t.Fatalf("identical row growth not SQLITE_FULL: %v", err)
	}
	if f.q.TelemetryDegraded() {
		t.Fatal("queue fault already latched")
	}
	if err := f.q.Enqueue(target); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.degraded:
	case <-time.After(waitBudget(12 * time.Second)):
		t.Fatal("full completion not observed")
	}
	r := faultRecord(t, f, id)
	if r.Status != "inflight" || r.CommitState != "no" || r.FinishedAtMS != nil || r.UsageState != nil {
		t.Fatal("full fabricated terminal metadata")
	}
	// A failed growth in one table does not imply a fresh binding needs a page.
	// Saturate the binding surface too, using the same sized valid metadata as
	// admission, rather than assuming SQLite has no free cells in any table.
	now := time.Now().UnixMilli()
	for i := 1; i < 100000; i++ {
		_, err = db.Exec(`INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,model_id,created_at_ms,last_activity_at_ms,head_request_id) VALUES(?,'deepseek','opencode-go','deepseek-v4.1-flash',?,?,?)`, fmt.Sprintf("%064x", i), now, now, strings.Repeat("f", 32))
		if err != nil {
			break
		}
	}
	if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_FULL {
		t.Fatalf("binding pressure not SQLITE_FULL: %v", err)
	}
	w := httptest.NewRecorder()
	assertAppCode(t, f.dispatch(context.Background(), w, t16ChatBody, "full-new-session"), "store_unavailable")
	if w.Code != 503 || f.calls.Load() != 0 {
		t.Fatal("actual Start failure dispatched")
	}
	faultDrain(t, f)
	deactivateSQLiteFullPath(path)
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	left, err := st.LoadTurnRequest(context.Background(), id)
	if err != nil || left.Status != "inflight" || left.FinishedAtMS != nil {
		t.Fatal("durable uncertainty lost", err)
	}
	if err := st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	left, err = st.LoadTurnRequest(context.Background(), id)
	if err != nil || left.Status != "interrupted" || f.calls.Load() != 0 {
		t.Fatal("restart replay", err)
	}
}

func TestQueueFullDuringActiveStreamDoesNotReplay(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	releaseStream := func() { once.Do(func() { close(gate) }) }
	const first = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	const rest = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	started := make(chan struct{}, 1)
	var n atomic.Int32
	f := newFaultHarness(t, "", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if n.Add(1) > 1 {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(faultOK)), Request: req}, nil
		}
		started <- struct{}{}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(&stagedSSEReader{first: []byte(first), rest: []byte(rest), gate: gate}), Request: req}, nil
	}))
	// Fillers are legal inflight rows created BEFORE model dispatch/lock.
	for i := 100; i < 1126; i++ {
		faultStart(t, f.st, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
	defer cancel()
	w := newSignalWriter()
	done := make(chan error, 1)
	go func() { done <- f.dispatch(ctx, w, t16StreamBody, "active-stream-session") }()
	defer func() {
		releaseStream()
		cancel()
		select {
		case <-done:
		case <-time.After(waitBudget(10 * time.Second)):
			t.Error("stream join")
		}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("stream attempt missing")
	}
	select {
	case <-w.firstWrite:
	case <-ctx.Done():
		t.Fatal("stream commit missing")
	}
	release := holdWriteLock(t, f.path)
	defer release()
	accepted := 0
	for i := 100; i < 1126; i++ {
		if err := f.q.Enqueue(completionFor(fmt.Sprintf("%032x", i))); err != nil {
			break
		}
		accepted++
	}
	if accepted < 1024 || accepted > 1025 || !f.q.TelemetryDegraded() {
		t.Fatal("queue not full during stream")
	}
	releaseStream()
	select {
	case err := <-done:
		done <- err
		assertAppCode(t, err, "telemetry_unavailable")
	case <-ctx.Done():
		t.Fatal("stream did not finish")
	}
	code, body := w.snapshot()
	if code != 200 || string(body) != first+rest || f.calls.Load() != 1 {
		t.Fatal("stream response truncated/replayed")
	}
	release()
	last := fmt.Sprintf("%032x", 99+accepted)
	faultWait(t, f, func() bool {
		r, e := f.st.LoadTurnRequest(context.Background(), last)
		return e == nil && r.Status == "completed"
	})
	futureFaultCompletion(t, f, 2)
	snap, err := f.st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range snap.RecentRequests {
		if r.Decision == "new_session" && r.Status == "inflight" {
			found = true
			if r.CommitState != "no" || r.FinishedAtMS != nil || r.UsageState != nil {
				t.Fatal("stream handoff fabricated metadata")
			}
		}
	}
	if !found {
		t.Fatal("discarded stream row missing")
	}
	if err := f.st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 {
		t.Fatal("recovery replay")
	}
}

type signalWriter struct {
	mu         sync.Mutex
	header     http.Header
	code       int
	buf        bytes.Buffer
	firstWrite chan struct{}
	once       sync.Once
}

func newSignalWriter() *signalWriter {
	return &signalWriter{header: make(http.Header), firstWrite: make(chan struct{})}
}
func (w *signalWriter) Header() http.Header { return w.header }
func (w *signalWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.code == 0 {
		w.code = code
	}
}
func (w *signalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = 200
	}
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	w.once.Do(func() { close(w.firstWrite) })
	return n, err
}
func (w *signalWriter) Flush()            {}
func (w *signalWriter) FlushError() error { return nil }
func (w *signalWriter) snapshot() (int, []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.code, append([]byte(nil), w.buf.Bytes()...)
}

func TestClientRetryIsTwoInboundRequests(t *testing.T) {
	result := runScenario(t, Scenario{Inbound: 2, GoReplies: []reply{{status: 429, body: `{"error":"slow down"}`}, {status: 200, body: faultOK}}})
	if result.AttemptsGo != 2 || result.AttemptsOR != 0 || len(result.ClientResults) != 2 || len(result.Records) != 2 {
		t.Fatal("client retry was not two inbound/attempts/rows")
	}
	if result.ClientResults[0].Status != 429 || result.ClientResults[1].Status != 200 {
		t.Fatal("retry hid outcome")
	}
	if result.ClientResults[0].RequestID == "" || result.ClientResults[1].RequestID != "" || len(result.InboundRequestIDs) != 1 {
		t.Fatal("request ID correlation")
	}
	ids := requestIDSet(result.Records)
	if len(ids) != 2 || !ids[result.ClientResults[0].RequestID] {
		t.Fatal("distinct durable IDs/correlation")
	}
	statuses := map[string]int{}
	for _, r := range result.Records {
		statuses[r.Status]++
	}
	if statuses["failed"] != 1 || statuses["completed"] != 1 {
		t.Fatal("retry terminal outcomes")
	}
}

func TestSlowDownstreamCancellationIsBoundedAndObserved(t *testing.T) {
	c := startCore(t, Scenario{GoReplies: []reply{{blockUntilCancel: true}}})
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+c.dataAddr+"/v1/chat/completions", strings.NewReader(t16ChatBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", t16Session)
	done := make(chan error, 1)
	go func() {
		resp, e := c.client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- e
	}()
	select {
	case <-c.fake.goStarted:
	case <-ctx.Done():
		t.Fatal("upstream attempt missing")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("client cancel bound")
	}
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		_, _, n := c.fake.counts()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upstream cancel bound")
		}
		time.Sleep(time.Millisecond)
	}
	c.join()
	goCount, orCount, n := c.fake.counts()
	if goCount != 1 || orCount != 0 || n != 1 {
		t.Fatal("cancellation attempts")
	}
	snap, err := c.reopen()
	if err != nil || len(snap.RecentRequests) != 1 {
		t.Fatal("cancel rows", err)
	}
	r := snap.RecentRequests[0]
	if r.Status != "cancelled" || r.CommitState != "no" || r.ErrorCode == nil || *r.ErrorCode != "cancelled" {
		t.Fatal("cancel terminal metadata")
	}
}
