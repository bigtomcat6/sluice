package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

type task6ControlSource struct{}

func (task6ControlSource) Latest(context.Context) (control.Snapshot, error) {
	return control.Snapshot{}, control.ErrSnapshotUnavailable
}

type task6ControlFixture struct {
	api           control.ConfigurationAPI
	handler       http.Handler
	router        *session.Router
	runtime       *session.Runtime
	producer      *SnapshotProducer
	store         *store.Store
	path          string
	dbPath        string
	doc           credentials.RouterDocument
	now           time.Time
	failP2        atomic.Bool
	resolverCalls atomic.Int32
	transportCall atomic.Int32
}

func task6RouterDocument() credentials.RouterDocument {
	return credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200}},
		Providers: []credentials.RouterProvider{
			{ID: "p1", Name: "P1", BaseURL: "http://127.0.0.1:19001/v1", Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK6_GROUP_A"}, Models: []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large"}}},
			{ID: "p2", Name: "P2", BaseURL: "http://127.0.0.1:19002/v1", Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK6_GROUP_B"}, Models: []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large"}}},
		},
		Links:   []credentials.RouterLink{{ID: "build", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}, Attempts: 2}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
}

func newTask6ControlFixture(t *testing.T) *task6ControlFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	f := &task6ControlFixture{path: filepath.Join(home, "router.json"), doc: task6RouterDocument(), now: time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC)}
	if _, err := credentials.WriteRouter(f.path, f.doc); err != nil {
		t.Fatal(err)
	}
	view, err := compileRouterDocument(cfg, f.path, catalog.Builtins(), f.doc, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	f.runtime = session.NewRuntime(view)
	f.dbPath = filepath.Join(home, "test.db")
	f.store, err = openFixtureStore(t, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(f.store)
	t.Cleanup(func() {
		_ = q.Shutdown(context.Background())
		_ = f.store.Close()
	})
	var producer *SnapshotProducer
	hooks := routerMutationHooks(cfg, f.path, filepath.Join(home, "config.toml"), catalog.Builtins(), nil, func() *SnapshotProducer { return producer })
	hooks.now = func() time.Time { return f.now }
	hooks.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
		f.resolverCalls.Add(1)
		if ref.Env == "TASK6_GROUP_B" && f.failP2.Load() {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "synthetic-key", nil
	}
	hooks.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
		f.transportCall.Add(1)
		return nil, context.Canceled
	})
	d, err := newRoutingDispatcher(cfg, f.store, q, []byte(strings.Repeat("s", 32)), f.runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	f.router = d.router
	producer, err = newRoutingSnapshotProducer(cfg, filepath.Join(home, "config.toml"), f.store, d, q, f.runtime)
	if err != nil {
		t.Fatal(err)
	}
	producer.now = func() time.Time { return f.now }
	f.producer = producer
	f.api = configurationForControl(f.router, f.runtime, f.path, catalog.Builtins(), nil)
	f.handler = control.NewConfigurationHandler(task6ControlSource{}, "control-token", "127.0.0.1:8788", switchForControl(f.router), f.api)
	return f
}

func task6ControlRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer control-token")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func task6ErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var wire struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &wire); err != nil || wire.Error.Code == "" {
		t.Fatalf("safe error body: %s %v", body, err)
	}
	return wire.Error.Code
}
