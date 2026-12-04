package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func configuredRequest(h http.Handler, method, raw, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:8787/", strings.NewReader(body))
	r.RequestURI = raw
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Session-ID", "synthetic-shared-session")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestConfiguredRawURIIsNotCleaned(t *testing.T) {
	cfg := schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788",
		configured.EndpointSpec{ID: "plan", Model: catalog.PublicModel},
		configured.EndpointSpec{ID: "code", Model: catalog.PublicModel},
	)
	root := t.TempDir()
	runtime, _ := testRuntimeFor(t, root, cfg, hotCatalog(), hotAccounts())
	st, err := store.Open(filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	d, err := newRoutingDispatcher(cfg, st, q, testSecret(), runtime, seams{resolveCredential: defaultResolver})
	if err != nil {
		t.Fatal(err)
	}
	h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	for _, tc := range []struct {
		raw    string
		status int
	}{
		{"/plan/v1/models", 404}, {"/code/v1/models", 404}, {"/v1/models", 200}, {"/unknown/v1/models", 404},
		{"/off/v1/models", 404}, {"/plan/v1", 404}, {"/plan/v1/models/", 400}, {"/plan//v1/models", 400},
		{"/plan/./v1/models", 400}, {"/x/../plan/v1/models", 400}, {"/%70lan/v1/models", 400},
		{"/plan/v1/models?", 400}, {"/plan/v1/models?q=PRIVATE_PATH", 400}, {"http://127.0.0.1:8787/plan/v1/models", 400},
		{"/plan\\v1/models", 400}, {"/plan/é/models", 400},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			w := configuredRequest(h, "GET", tc.raw, testDataTokenSentinel, "")
			if w.Code != tc.status || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "PRIVATE_PATH") {
				t.Fatalf("raw status=%d want=%d", w.Code, tc.status)
			}
			if tc.status == 200 && !strings.Contains(w.Body.String(), `"id":"plan"`) {
				t.Fatal("missing configured model")
			}
			if configuredRequest(h, "GET", tc.raw, "", "").Code != 401 {
				t.Fatal("auth must precede raw route")
			}
		})
	}
	for _, tc := range []struct {
		method, path, token string
		status              int
		allow               string
	}{
		{"GET", "/healthz", "", 200, ""}, {"POST", "/healthz", "", 405, "GET"},
		{"GET", "/healthz?", "", 401, ""}, {"GET", "/healthz?", testDataTokenSentinel, 400, ""},
		{"HEAD", "/v1/models", testDataTokenSentinel, 405, "GET"}, {"GET", "/v1/chat/completions", testDataTokenSentinel, 405, "POST"},
	} {
		w := configuredRequest(h, tc.method, tc.path, tc.token, "")
		if w.Code != tc.status || w.Header().Get("Allow") != tc.allow {
			t.Fatal("health/method boundary", w.Code)
		}
	}
	for _, key := range []string{"Host", "Origin"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8787/healthz", nil)
		r.RequestURI = "/healthz"
		if key == "Host" {
			r.Host = "evil.invalid"
		} else {
			r.Header.Set(key, "http://evil.invalid")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal("host/origin bypass")
		}
	}
}

func TestSnapshotStaticBudgetFailureBeforeListen(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	var stderr bytes.Buffer
	listens, checks := 0, 0
	r := &serveRuntime{loaded: hotConfig(t), configPath: path, stateDir: state, stdout: io.Discard, stderr: &stderr, listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected-listen") }}
	r.newRoutingProducer = func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
		return newRoutingSnapshotProducerWithBudget(cfg, path, st, d, q, runtime, func(s control.Snapshot) error {
			checks++
			s.CoreBuild.Version = strings.Repeat("<", 512*1024)
			return validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), path, s)
		})
	}
	if r.run(context.Background()) != ExitUnavailable || listens != 0 || checks != 1 || stripProviderKeyBackupNotices(stderr.String()) != "sluice: control_snapshot_static_budget\n" {
		t.Fatal("budget crossed listeners", stderr.String(), listens, checks)
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("lock leaked", err)
	}
	release()
	r.newRoutingProducer = nil
	stderr.Reset()
	if r.run(context.Background()) != ExitUnavailable || listens != 1 || !strings.Contains(stderr.String(), "data listener") {
		t.Fatal("healthy retry leaked resources", stderr.String())
	}
}
func TestHotStaticDTOFailureBeforeListenCleansUp(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	var stderr bytes.Buffer
	listens := 0
	r := &serveRuntime{loaded: hotConfig(t), configPath: path, stateDir: state, stdout: io.Discard, stderr: &stderr, listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected-listen") }}
	r.newRoutingProducer = func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
		return newRoutingSnapshotProducerWithBudget(cfg, path, st, d, q, runtime, func(s control.Snapshot) error {
			s.Providers[0].Models[0].ContextLimit = jsMaxSafeInteger + 1
			return validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), path, s)
		})
	}
	if r.run(context.Background()) != ExitUnavailable || listens != 0 || stripProviderKeyBackupNotices(stderr.String()) != "sluice: control_snapshot_static_budget\n" {
		t.Fatal("invalid static crossed listeners", stderr.String(), listens)
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("lock leaked", err)
	}
	release()
	r.newRoutingProducer = nil
	stderr.Reset()
	if r.run(context.Background()) != ExitUnavailable || listens != 1 || !strings.Contains(stderr.String(), "data listener") {
		t.Fatal("healthy retry leaked resources", stderr.String())
	}
}

const hotServeTOML = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
path_prefix = "/deepseek"
model = "deepseek-v4.1-flash"
`

func TestHotServeParsingBeforeState(t *testing.T) {
	root := t.TempDir()
	path, state := filepath.Join(root, "config.toml"), filepath.Join(root, "absent-state")
	if err := os.WriteFile(path, []byte(`schema_version = 1`), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	e := cliEnv{ctx: context.Background(), stdout: io.Discard, stderr: &stderr, configFlag: path, stateFlag: state}
	if e.runServe(nil) != ExitInput {
		t.Fatal("new serve accepted legacy config")
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("invalid config touched state")
	}
	if err := os.WriteFile(path, []byte(c1Server), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadRoutingConfig(path)
	if err != nil || cfg.Graph == nil || cfg.SchemaVersion != 4 {
		t.Fatal("new parser not loaded", err)
	}
}
func TestHotServeConstructorFailureUnwindsBeforeListen(t *testing.T) {
	for _, failure := range []string{"router", "producer", "budget"} {
		t.Run(failure, func(t *testing.T) {
			task6PrivateHome(t)
			var stderr bytes.Buffer
			listens, routers := 0, 0
			var ownedStore *store.Store
			var ownedQueue *store.CompletionQueue
			r := &serveRuntime{loaded: hotConfig(t), configPath: "synthetic.toml", stateDir: filepath.Join(t.TempDir(), "state"), stdout: io.Discard, stderr: &stderr,
				listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected") },
				newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
					routers++
					ownedStore, ownedQueue = st, q
					if failure == "router" {
						return nil, errors.New("SYNTHETIC_PRIVATE_ERROR")
					}
					return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) {
						t.Error("startup resolved key")
						return "", errors.New("unexpected")
					}})
				},
				newRoutingProducer: func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
					if failure == "budget" {
						return newRoutingSnapshotProducerWithBudget(cfg, path, st, d, q, runtime, func(s control.Snapshot) error {
							s.CoreBuild.Version = strings.Repeat("<", 512*1024)
							return validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), path, s)
						})
					}
					return nil, errors.New("SYNTHETIC_PRIVATE_ERROR")
				}}
			if err := platform.EnsurePrivateDir(r.stateDir); err != nil {
				t.Fatal(err)
			}
			writeTestRouter(t, r.stateDir, r.loaded, catalog.Builtins(), credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}})
			if r.run(context.Background()) != ExitUnavailable || listens != 0 || routers != 1 || strings.Contains(stderr.String(), "SYNTHETIC_PRIVATE_ERROR") {
				t.Fatal("constructor crossed listen or leaked error", stderr.String())
			}
			if failure == "budget" && stripProviderKeyBackupNotices(stderr.String()) != "sluice: control_snapshot_static_budget\n" {
				t.Fatal("budget misclassified")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := ownedQueue.Shutdown(ctx); err != nil {
				t.Fatal("queue not joined", err)
			}
			if _, err := ownedStore.LoadEndpointSelection(ctx, "deepseek"); err == nil {
				t.Fatal("store leaked open")
			}
			release, err := platform.AcquireLock(r.stateDir)
			if err != nil {
				t.Fatal("instance lock leaked", err)
			}
			_ = release()
		})
	}
}
func TestHotDataEdgeRawURIAuthModelsAndLimits(t *testing.T) {
	var calls atomic.Int32
	d, _, q, _, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil })})
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests), telemetryDegraded: q.TelemetryDegraded}
	for _, tc := range []struct {
		uri    string
		status int
	}{{"/deepseek/v1/models", 404}, {"/v1/models", 200}, {"/deepseek//v1/models", 400}, {"/%64eepseek/v1/models", 400}, {"/deepseek/v1/models?", 400}} {
		w := configuredRequest(h, "GET", tc.uri, testDataTokenSentinel, "")
		if w.Code != tc.status || w.Header().Get("Location") != "" {
			t.Fatal("raw path cleaned", tc.uri, w.Code)
		}
		if tc.status == 200 && (!strings.Contains(w.Body.String(), `"context":1000000`) || !strings.Contains(w.Body.String(), `"output":384000`)) {
			t.Fatal("advertised fixed declaration limit missing")
		}
		if configuredRequest(h, "GET", tc.uri, testControlTokenSentinel, "").Code != 401 {
			t.Fatal("control token authorized data")
		}
	}
	body := strings.Replace(string(hotBody), `"model":"deepseek"`, `"model":"deepseek","max_tokens":3000`, 1)
	if w := configuredRequest(h, "POST", "/v1/chat/completions", testDataTokenSentinel, body); w.Code != 200 || calls.Load() != 1 {
		t.Fatal("selected limit confused with advertised minimum", w.Code)
	}
	h.beginDrain()
	if configuredRequest(h, "GET", "/healthz", "", "").Code != 503 {
		t.Fatal("draining stayed ready")
	}
}

// preparePrimaryServe builds a version 5 route whose plan starts at a while
// the durable selection is the old b. The coordinator must move to a without a
// request, and a failed write must leave b authoritative.
func preparePrimaryServe(t *testing.T) (configPath, stateDir string) {
	t.Helper()
	configPath, stateDir = prepareTestRouterConfig(t, t.TempDir())
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, strings.NewReplacer("127.0.0.1:18787", dataAddr, "127.0.0.1:18788", controlAddr).Replace(c1Server))
	routerPath := filepath.Join(stateDir, "router.json")
	doc, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionCurrent
	for i := range doc.Links {
		route := append([]routepolicy.Card(nil), doc.Links[i].Route...)
		if len(route) == 0 {
			for _, id := range doc.Links[i].Providers {
				route = append(route, routepolicy.Card{Provider: id})
			}
		}
		doc.Links[i].Route = route
		doc.Links[i].Attempts = 2
		doc.Links[i].Providers = nil
		doc.Links[i].Failover = nil
	}
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
		EndpointID: "chat", ProviderID: "b", Generation: 1,
		SelectedAtMS: time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC).UnixMilli(),
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return configPath, stateDir
}

func TestTestClockIsScopedToIsolatedState(t *testing.T) {
	state := t.TempDir()
	outside := filepath.Join(t.TempDir(), "clock")
	inside := filepath.Join(state, "clock")
	if err := os.WriteFile(inside, []byte("2026-10-26T08:00:00Z"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("2026-10-26T08:00:00Z"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_CLOCK_FILE", inside)
	if testClock(state) != nil {
		t.Fatal("clock seam active outside ROUTER_TEST_INSTANCE")
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("ROUTER_TEST_CLOCK_FILE", outside)
	if testClock(state) != nil {
		t.Fatal("clock seam accepted a file outside the isolated state")
	}
	t.Setenv("ROUTER_TEST_CLOCK_FILE", inside)
	clock := testClock(state)
	if clock == nil || !clock().Equal(time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC)) {
		t.Fatal("clock seam did not read the isolated file")
	}
	if err := os.WriteFile(inside, []byte("2026-10-26T09:30:00Z"), 0600); err != nil {
		t.Fatal(err)
	}
	if !clock().Equal(time.Date(2026, 10, 26, 9, 30, 0, 0, time.UTC)) {
		t.Fatal("clock seam did not advance")
	}
}

func TestPrimaryWorkerConfiguredServeStartsAndStops(t *testing.T) {
	configPath, stateDir := preparePrimaryServe(t)
	saved := make(chan store.EndpointSelection, 8)
	r := &serveRuntime{loaded: config.Loaded{}, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: io.Discard, grace: time.Second}
	r.loaded, _ = loadRoutingConfig(configPath)
	r.newRoutingDispatcher = func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
		return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{
			now:       func() time.Time { return time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC) },
			afterFunc: func(time.Duration, func()) func() { return func() {} },
			resolveCredential: func(context.Context, credentials.Ref) (string, error) {
				return "synthetic-key", nil
			},
			saveSelection: func(ctx context.Context, row store.EndpointSelection) error {
				if err := st.PutEndpointSelection(ctx, row); err != nil {
					return err
				}
				if row.EndpointID == "chat" {
					select {
					case saved <- row:
					default:
					}
				}
				return nil
			},
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	t.Cleanup(func() { cancel() })
	select {
	case row := <-saved:
		for row.ProviderID != "a" {
			select {
			case row = <-saved:
			case <-time.After(coreWaitBudget(2 * time.Second)):
				t.Fatal("worker did not reconcile without a request")
			}
		}
	case <-time.After(coreWaitBudget(2 * time.Second)):
		t.Fatal("worker did not reconcile without a request")
	}
	cancel()
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("serve after worker shutdown = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after worker cancellation")
	}
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	row, err := st.LoadEndpointSelection(context.Background(), "chat")
	if err != nil || row.ProviderID != "a" {
		t.Fatalf("worker selection did not survive store reopen: %+v, %v", row, err)
	}
}

func TestPrimaryWorkerStoreFailureKeepsConfirmedSelection(t *testing.T) {
	configPath, stateDir := preparePrimaryServe(t)
	var saves, upstream atomic.Int32
	saveEntered := make(chan struct{}, 1)
	r := &serveRuntime{loaded: config.Loaded{}, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: io.Discard, grace: time.Second}
	r.loaded, _ = loadRoutingConfig(configPath)
	r.newRoutingDispatcher = func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
		return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{
			now:       func() time.Time { return time.Date(2026, 10, 7, 9, 0, 0, 0, time.UTC) },
			afterFunc: func(time.Duration, func()) func() { return func() {} },
			resolveCredential: func(context.Context, credentials.Ref) (string, error) {
				return "synthetic-key", nil
			},
			saveSelection: func(ctx context.Context, row store.EndpointSelection) error {
				if row.EndpointID != "chat" {
					return st.PutEndpointSelection(ctx, row)
				}
				saves.Add(1)
				select {
				case saveEntered <- struct{}{}:
				default:
				}
				return errors.New("synthetic selection store failure")
			},
			roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				upstream.Add(1)
				return hotResponse(200, hotOK), nil
			}),
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	select {
	case <-saveEntered:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("worker never attempted the primary selection write")
	}
	cancel()
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("serve exit after store failure = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after store failure")
	}
	if saves.Load() != 1 || upstream.Load() != 0 {
		t.Fatalf("store failure retried or reached upstream: saves=%d upstream=%d", saves.Load(), upstream.Load())
	}
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	row, err := st.LoadEndpointSelection(context.Background(), "chat")
	if err != nil || row.ProviderID != "b" || row.Generation != 1 {
		t.Fatalf("store failure changed confirmed authority: %+v, %v", row, err)
	}
}

func TestPrimaryWorkerConfiguredServeStartupFailureJoins(t *testing.T) {
	configPath, stateDir := preparePrimaryServe(t)
	saveEntered := make(chan struct{})
	saveRelease := make(chan struct{})
	var ownedStore *store.Store
	var stderr bytes.Buffer
	r := &serveRuntime{loaded: config.Loaded{}, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: &stderr, grace: time.Second}
	r.loaded, _ = loadRoutingConfig(configPath)
	r.newRoutingDispatcher = func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
		ownedStore = st
		return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{
			now:       func() time.Time { return time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC) },
			afterFunc: func(time.Duration, func()) func() { return func() {} },
			resolveCredential: func(context.Context, credentials.Ref) (string, error) {
				return "synthetic-key", nil
			},
			saveSelection: func(ctx context.Context, row store.EndpointSelection) error {
				if row.EndpointID == "chat" && row.ProviderID == "a" {
					close(saveEntered)
					<-saveRelease
				}
				return st.PutEndpointSelection(context.Background(), row)
			},
		})
	}
	r.newRoutingProducer = func(config.Loaded, string, *store.Store, *Dispatcher, *store.CompletionQueue, *session.Runtime) (snapshotProducer, error) {
		// Fail only after the already-started worker is observably inside its
		// first selection write; the deferred startup unwind must still join it.
		select {
		case <-saveEntered:
		case <-time.After(coreWaitBudget(2 * time.Second)):
			t.Error("worker never started before producer failure")
		}
		return nil, errors.New("synthetic producer failure")
	}
	done := make(chan int, 1)
	go func() { done <- r.run(context.Background()) }()
	select {
	case <-saveEntered:
	case <-time.After(coreWaitBudget(2 * time.Second)):
		t.Fatal("worker never reached its in-flight selection write")
	}
	select {
	case <-done:
		t.Fatal("startup failure closed the store while coordination was still in flight")
	default:
	}
	close(saveRelease)
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("startup failure exit = %d %s", code, stderr.String())
		}
	case <-time.After(coreWaitBudget(5 * time.Second)):
		t.Fatal("startup failure did not join the worker")
	}
	closed, closedCancel := context.WithTimeout(context.Background(), coreWaitBudget(time.Second))
	if _, err := ownedStore.LoadEndpointSelection(closed, "chat"); err == nil {
		t.Fatal("startup failure left the store open")
	}
	closedCancel()
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Budget the post-open read after store.Open: migration/open itself can
	// take several seconds under -race on a loaded host, so the read must not
	// share the 1 s window with it.
	ctx, cancel := context.WithTimeout(context.Background(), coreWaitBudget(time.Second))
	defer cancel()
	row, err := st.LoadEndpointSelection(ctx, "chat")
	if err != nil || row.ProviderID != "a" {
		t.Fatalf("joined worker write was lost: %+v, %v", row, err)
	}
}

func TestHotServeRealListenersSingleRouterAndDrain(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	dataAddr, controlAddr := freeLoopbackPair(t)
	raw := strings.NewReplacer("127.0.0.1:8787", dataAddr, "127.0.0.1:8788", controlAddr).Replace(hotServeTOML)
	writeConfig(t, path, raw)
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls, resolves, constructors atomic.Int32
	var core *Dispatcher
	var producer *SnapshotProducer
	var ownedStore *store.Store
	bound := make(chan struct{})
	listens := 0
	var stderr bytes.Buffer
	runtime := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: &stderr, grace: 2 * time.Second,
		listen: func(network, addr string) (net.Listener, error) {
			ln, err := net.Listen(network, addr)
			listens++
			if listens == 2 {
				close(bound)
			}
			return ln, err
		},
		newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
			constructors.Add(1)
			ownedStore = st
			var err error
			core, err = newRoutingDispatcher(cfg, st, q, secret, runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { resolves.Add(1); return "synthetic-key", nil }, roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil }), newRequestID: func() (string, error) { return fmt.Sprintf("%032x", 1), nil }})
			return core, err
		},
		newRoutingProducer: func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
			var err error
			producer, err = newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
			return producer, err
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runtime.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("serve goroutine not joined")
			}
		}
	})
	select {
	case <-bound:
	case code := <-done:
		joined = true
		t.Fatalf("serve failed before listeners: %d %s", code, stderr.String())
	case <-time.After(coreWaitBudget(5 * time.Second)):
		t.Fatal("startup barrier not reached")
	}
	if constructors.Load() != 1 || producer.dispatcher.router != core.router || resolves.Load() != 0 {
		t.Fatal("startup built another router or resolved credential")
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	request := func(addr, uri, token, body string) (int, []byte) {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequest(method, "http://"+addr+uri, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Id", "synthetic-session")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		blob, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, blob
	}
	if code, _ := request(cfg.Server.DataAddr, "/v1/models", testDataTokenSentinel, ""); code != 200 || calls.Load() != 0 {
		t.Fatal("startup/models dispatched")
	}
	if code, _ := request(cfg.Server.DataAddr, "/v1/chat/completions", testDataTokenSentinel, string(hotBody)); code != 200 || calls.Load() != 1 {
		t.Fatal("actual data handler did not use routing dispatcher")
	}
	code, blob := request(cfg.Server.ControlAddr, "/api/v3/snapshot", testControlTokenSentinel, "")
	var snapshot control.Snapshot
	if code != 200 || json.Unmarshal(blob, &snapshot) != nil || len(snapshot.Endpoints) != 1 || snapshot.Endpoints[0].ID != "deepseek" || snapshot.DataState != "ready" || snapshot.Counts.RequestsRetainedTotal == nil {
		t.Fatal("actual control handler did not serve loaded cache")
	}
	cancel()
	select {
	case code := <-done:
		joined = true
		if code != ExitSuccess || strings.Contains(stderr.String(), "sluice:") {
			t.Fatal("unclean shutdown", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not join")
	}
	if _, err := ownedStore.LoadEndpointSelection(context.Background(), "deepseek"); err == nil {
		t.Fatal("shutdown left store open")
	}
	st, err := store.Open(filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if hotRecord(t, st, 1).Status != "completed" {
		t.Fatal("drain did not persist request completion")
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("shutdown left lock held")
	}
	_ = release()
}
