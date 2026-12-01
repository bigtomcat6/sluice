package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	"sluice/internal/session"
	"sluice/internal/store"
)

type task6Transport struct {
	calls     atomic.Int64
	onRequest func(*http.Request) (*http.Response, error)
}

func (r *task6Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	if r.onRequest != nil {
		return r.onRequest(req)
	}
	return nil, fmt.Errorf("unexpected dispatch")
}

func TestSchema3TemplateWireModelDispatch(t *testing.T) {
	for _, template := range catalog.Builtins() {
		t.Run(template.ID, func(t *testing.T) {
			_, runtime, st, d, q, p, transport := task6Harness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "selected", Provider: template.ID, Auth: credentials.AccountAuth{Type: "api", Key: "TASK6_PRIVATE_SENTINEL"}}}, Retired: []string{}})
			transport.onRequest = func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() != "127.0.0.1" || req.Header.Get("Authorization") != "Bearer TASK6_PRIVATE_SENTINEL" {
					t.Fatal("wrong destination or credential scope")
				}
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(raw, &body); err != nil || string(body["model"]) != fmt.Sprintf("%q", template.WireModel) {
					t.Fatal("wrong template wire model", string(body["model"]), err)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`))}, nil
			}
			w := httptest.NewRecorder()
			if err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "main", Resource: "chat"}, http.Header{"X-Session-Id": {"TASK6_SESSION"}}, json.RawMessage(`{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`)); err != nil || w.Code != 200 || transport.calls.Load() != 1 {
				t.Fatal(w.Code, err, transport.calls.Load())
			}
			if err := q.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
			if err != nil || len(data.RecentRequests) != 1 || data.RecentRequests[0].UpstreamModel != template.WireModel {
				t.Fatal("history did not retain actual wire model", err)
			}
			static := p.routingStaticSnapshot(time.Now().UTC())
			if static.Providers[0].Models[0].ID != catalog.PublicModel || static.Endpoints[0].Upstreams[0].Model != catalog.PublicModel || runtime.Load().Graph().Endpoints()[0].Model != catalog.PublicModel {
				t.Fatal("wire mapping changed the sole public model")
			}
		})
	}
}

func task6Config(t *testing.T) config.Loaded {
	t.Helper()
	cfg, err := config.ParseSchema3([]byte("schema_version=3\n[server]\ndata_addr='127.0.0.1:8787'\ncontrol_addr='127.0.0.1:8788'\n[endpoints.main]\nmodel='deepseek-v4.1-flash'\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SchemaVersion = 4
	return cfg
}

func task6PrivateHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	isolateTestHome(t, root)
	return root
}

func isolateTestHome(t *testing.T, root string) {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
}

func task6Harness(t *testing.T, doc credentials.AccountFile) (config.Loaded, *session.Runtime, *store.Store, *Dispatcher, *store.CompletionQueue, *SnapshotProducer, *task6Transport) {
	t.Helper()
	root := task6PrivateHome(t)
	cfg := task6Config(t)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	templates := catalog.Builtins()
	for i := range templates {
		templates[i].BaseURL = fmt.Sprintf("http://127.0.0.1:%d/v1", 19001+i)
	}
	writeTestRouter(t, root, cfg, templates, doc)
	v, err := routerView(cfg, root, templates)
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(v)
	transport := &task6Transport{}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{roundTrip: transport})
	if err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(cfg, filepath.Join(root, "config.toml"), st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, runtime, st, d, q, p, transport
}

func TestSchema3StaticBudgetWithoutAPI2Gate(t *testing.T) {
	// The zero-account and managed_local (api) projections are the two API2
	// incompatibilities; each is named so the decoder rejection is not conflated
	// with the compatible env-account REST/SSE contract in snapshot_test.go.
	for _, tc := range []struct {
		name    string
		managed bool
	}{{"zero_account", false}, {"managed_account", true}} {
		t.Run(tc.name, func(t *testing.T) {
			managed := tc.managed
			doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}}
			if managed {
				doc.Accounts = append(doc.Accounts, credentials.Account{ID: "or-first", Provider: "openrouter", Auth: credentials.AccountAuth{Type: "api", Key: "TASK6_PRIVATE_SENTINEL"}})
			}
			cfg, runtime, _, d, q, p, _ := task6Harness(t, doc)
			if p.runtime != runtime || reflect.ValueOf(d.router).Elem().FieldByName("runtime").Pointer() != reflect.ValueOf(runtime).Pointer() {
				t.Fatal("second runtime")
			}
			if _, ok := reflect.TypeOf(p).Elem().FieldByName("view"); ok {
				t.Error("snapshot retains a second graph authority")
			}
			now := time.Now().UTC()
			static := p.routingStaticSnapshot(now)
			if err := validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), p.configPath, static); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name string
				edit func(*control.Snapshot)
			}{
				{"endpoint ID", func(s *control.Snapshot) { s.Endpoints[0].ID = "other" }},
				{"id", func(s *control.Snapshot) { s.Endpoints[0].ID = "other" }},
				{"limits", func(s *control.Snapshot) { s.Endpoints[0].ContextLimit-- }},
				{"default", func(s *control.Snapshot) { s.Endpoints[0].Default = "invented" }},
				{"current", func(s *control.Snapshot) { s.Selections[0].Current = "invented" }},
				{"generation", func(s *control.Snapshot) { s.Selections[0].Generation = "0" }},
				{"upstream", func(s *control.Snapshot) {
					s.Endpoints[0].Upstreams = append(s.Endpoints[0].Upstreams, control.UpstreamConfig{Provider: "invented", Model: catalog.PublicModel})
				}},
				{"API version", func(s *control.Snapshot) { s.APIVersion++ }},
				{"epoch", func(s *control.Snapshot) { s.ServerEpoch = "bad" }},
				{"time", func(s *control.Snapshot) { s.GeneratedAt = "bad" }},
				{"negative inflight", func(s *control.Snapshot) { s.Status.InflightRequests = -1 }},
				{"nonfinite history", func(s *control.Snapshot) {
					// A strict control.Snapshot valid domain cannot produce a
					// json.Marshal error; the only non-marshalable value is a
					// non-finite float, which validRoutingHistory rejects before
					// the serialization branch. This case proves that rejection,
					// not a fabricated marshal-error probe.
					rate := float64(0)
					rate = rate / rate
					s.UsageTodayUTC = &control.UsageToday{Providers: []control.ProviderStats{{CacheHitRate: &rate}}}
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					candidate := cloneSnapshot(static)
					tc.edit(&candidate)
					if err := validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), p.configPath, candidate); err == nil {
						t.Fatal("invalid internal facts accepted")
					}
				})
			}
			// A candidate that passes every internal metadata/history check but
			// serializes beyond 512 KiB proves the actual serialized-size branch,
			// rather than an early path/history rejection. The old case mutating
			// Settings.ConfigPath was rejected by the authority check, not the
			// budget.
			t.Run("oversize", func(t *testing.T) {
				candidate := cloneSnapshot(static)
				// A ready projection may retain usage; the zero-account static
				// projection is otherwise unavailable with empty history.
				candidate.DataState = control.DataStateReady
				const groups = 8000
				providers := make([]control.ProviderStats, 0, groups)
				for i := 0; i < groups; i++ {
					providers = append(providers, control.ProviderStats{Provider: fmt.Sprintf("oversize-%04d-%s", i, strings.Repeat("p", 50)), Requests: 1, CompleteUsageRequests: 1})
				}
				candidate.UsageTodayUTC = &control.UsageToday{Day: now.Format("2006-01-02"), Coverage: coverageRetained, Providers: providers}
				if metaErr := validateRoutingSnapshotMetadata(cfg, runtime.Load(), p.configPath, candidate); metaErr != nil || !validRoutingHistory(candidate) {
					t.Fatalf("oversize candidate was rejected before the serialized-size branch: meta=%v history=%t", metaErr, validRoutingHistory(candidate))
				}
				raw, err := json.Marshal(candidate)
				if err != nil || len(raw) <= control.MaxSnapshotBytes {
					t.Fatalf("candidate did not exceed the real serialized budget: bytes=%d err=%v", len(raw), err)
				}
				if err := validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), p.configPath, candidate); !errors.Is(err, control.ErrSnapshotStaticBudget) {
					t.Fatal("actual serialized size was not enforced", err)
				}
			})
			if err := p.generateRoutingSnapshot(context.Background(), now); err != nil {
				t.Fatal(err)
			}
			s, err := p.Latest(context.Background())
			if err != nil || s.DataState != control.DataStateReady || !s.Status.Ready || q.TelemetryDegraded() {
				t.Fatal("successful SQL read became unavailable through API2", s.DataState, err)
			}
			raw, err := json.Marshal(s)
			if err != nil || len(raw) > control.MaxSnapshotBytes || bytes.Contains(raw, []byte("TASK6_PRIVATE_SENTINEL")) {
				t.Fatal("unsafe snapshot", err)
			}
			if _, err := control.DecodeSnapshot(raw, s.CoreBuild); err != nil {
				t.Fatal("v3 decoder must accept absence/managed/fixed limits", err)
			}
		})
	}
}

func TestSchema3ServeWithoutAccounts(t *testing.T) {
	cfg, runtime, st, d, q, p, transport := task6Harness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}})
	h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: "TASK6_DATA_TOKEN", dispatcher: d, limiter: gateway.NewLimiter(8), processCtx: context.Background(), telemetryDegraded: q.TelemetryDegraded}
	for _, tc := range []struct {
		path, method, body string
		status             int
	}{
		{"/healthz", "GET", "", 200}, {"/v1/models", "GET", "", 200}, {"/v1/chat/completions", "POST", `{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`, 503},
	} {
		r := httptest.NewRequest(tc.method, "http://"+cfg.Server.DataAddr+tc.path, strings.NewReader(tc.body))
		r.RequestURI = tc.path
		r.Host = cfg.Server.DataAddr
		r.Header.Set("Authorization", "Bearer TASK6_DATA_TOKEN")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Session-Id", "TASK6_SESSION")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(tc.path, w.Code, w.Body.String())
		}
		if tc.status == 503 && !strings.Contains(w.Body.String(), `"no_account"`) {
			t.Fatal("wrong absence error", w.Body.String())
		}
		if tc.path == "/v1/models" && (!strings.Contains(w.Body.String(), "1000000") || !strings.Contains(w.Body.String(), "384000")) {
			t.Fatal("declaration limits missing", w.Body.String())
		}
	}
	if transport.calls.Load() != 0 {
		t.Fatal("no-account request dispatched")
	}
	if _, ok := d.router.CurrentSelection("main"); ok {
		t.Fatal("invented current")
	}
	if err := p.generateRoutingSnapshot(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	s, err := p.Latest(context.Background())
	if err != nil || s.DataState != control.DataStateReady || len(s.Providers) != 0 || len(s.RecentRequests) != 0 || len(s.Sessions) != 0 {
		t.Fatal(s, err)
	}
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil || data.RequestsRetainedTotal != 0 || data.SessionsTotal != 0 {
		t.Fatal(data, err)
	}
	if _, err := st.LoadEndpointSelection(context.Background(), "main"); err == nil {
		t.Fatal("persisted a no-account selection")
	}
	// A real retired account's durable history survives zero live accounts.
	now := time.Now().UTC()
	stamp := now.UnixMilli()
	requestID := strings.Repeat("f", 32)
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "main", ProviderID: "retired-account", Generation: 4, SelectedAtMS: stamp}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartTurn(context.Background(), store.TurnStartInput{RequestID: requestID, Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "main", ProviderID: "retired-account", CreatedAtMS: stamp, LastActivityAtMS: stamp}, UpstreamModel: "deepseek-flash", ConfigRevision: runtime.Load().Revision(), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 4, StartedAtMS: stamp}); err != nil {
		t.Fatal(err)
	}
	prompt, cached, output, usageState := int64(100), int64(25), int64(3), "complete"
	if err := st.Complete(context.Background(), store.Completion{RequestID: requestID, FinishedAtMS: &stamp, Status: "completed", CommitState: "yes", Usage: store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &usageState}}); err != nil {
		t.Fatal(err)
	}
	before, err := st.LoadTurnRequest(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime); err != nil {
		t.Fatal(err)
	}
	after, err := st.LoadTurnRequest(context.Background(), requestID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("zero-account alignment rewrote history", err)
	}
	if err := p.generateRoutingSnapshot(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	s, err = p.Latest(context.Background())
	if err != nil || s.DataState != control.DataStateReady || len(s.RecentRequests) != 1 || len(s.Sessions) != 1 || s.UsageTodayUTC == nil || len(s.UsageTodayUTC.Providers) != 1 || s.UsageTodayUTC.Providers[0].Provider != "retired-account" || s.UsageTodayUTC.Providers[0].PromptTokens == nil || *s.UsageTodayUTC.Providers[0].PromptTokens != prompt {
		t.Fatal("retained usage/history became unavailable", s.DataState, err)
	}
}

func TestSchema3ReadyWithOwnedListeners(t *testing.T) {
	root := task6PrivateHome(t)
	cfg := task6Config(t)
	state := filepath.Join(root, "private-state")
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	data, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctrl, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	cfg, err = parseDeclarationFixture([]byte(fmt.Sprintf("schema_version=3\n[server]\ndata_addr=%q\ncontrol_addr=%q\n[endpoints.main]\nmodel='deepseek-v4.1-flash'", data.Addr().String(), ctrl.Addr().String())))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	var out, errout bytes.Buffer
	runtime := &serveRuntime{loaded: cfg, configPath: filepath.Join(root, "config.toml"), stateDir: state, stdout: &out, stderr: &errout, grace: 2 * time.Second, loadCatalog: func() ([]catalog.Template, error) { return nil, nil }, listen: func(_ string, addr string) (net.Listener, error) {
		if addr == data.Addr().String() {
			return data, nil
		}
		return ctrl, nil
	}}
	writeTestRouter(t, state, cfg, nil, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}})
	go func() { done <- runtime.run(ctx) }()
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: coreWaitBudget(3 * time.Second)}
	resp, err := client.Get("http://" + data.Addr().String() + "/healthz")
	if err != nil {
		cancel()
		code := <-done
		t.Fatal(err, code, errout.String())
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(body, []byte(`"ready":true`)) {
		cancel()
		<-done
		t.Fatal(resp.StatusCode, string(body), err)
	}
	token, err := platform.ReadSecret(state, platform.SecretDataToken)
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "http://"+data.Addr().String()+"/v1/chat/completions", strings.NewReader(`{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`))
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", "TASK6_CORE_SESSION")
	resp, err = client.Do(req)
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	body, err = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	cancel()
	if code := <-done; code != ExitSuccess {
		t.Fatal(code, errout.String())
	}
	if err != nil || resp.StatusCode != 503 || !bytes.Contains(body, []byte(`"no_account"`)) {
		t.Fatal(resp.StatusCode, string(body), err)
	}
	db, err := sql.Open("sqlite", filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"endpoint_selection", "session_bindings", "request_records"} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatal(table, count, err)
		}
	}
	if _, err := os.Stat(filepath.Join(state, accountsFileName)); !os.IsNotExist(err) {
		t.Fatal("startup wrote an accounts template")
	}
}

func TestInitSchema4EmptyRouterWithoutAccounts(t *testing.T) {
	root := task6PrivateHome(t)
	path, state := filepath.Join(root, "router", "config.toml"), filepath.Join(root, "private-state")
	var out, errout bytes.Buffer
	e := cliEnv{configFlag: path, stateFlag: state, stdout: &out, stderr: &errout, ctx: context.Background()}
	container, pinErr := os.OpenRoot(root)
	if pinErr != nil {
		t.Fatal("fixture container pin")
	}
	defer container.Close()
	e.deps.privacyAncestor = func(state string) (*os.Root, error) { return provisionPrivacyInContainer(container, state) }
	if code := e.runInit(nil); code != ExitSuccess {
		t.Fatal(code, errout.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded(raw)
	if err != nil {
		t.Fatal("init is not schema4", err)
	}
	if cfg.SchemaVersion != 4 || len(cfg.Graph.Endpoints()) != 0 || len(cfg.Graph.Providers()) != 0 || cfg.Server.DataAddr != "127.0.0.1:8787" || cfg.Server.ControlAddr != "127.0.0.1:8788" {
		t.Fatal(cfg)
	}
	if doc, err := credentials.ReadRouter(filepath.Join(state, "router.json")); err != nil || len(doc.Models) != 0 || len(doc.Providers) != 0 || len(doc.Links) != 0 {
		t.Fatal("init router not empty", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if _, err := os.Stat(filepath.Join(state, accountsFileName)); !os.IsNotExist(err) {
		t.Fatal("init wrote fake accounts")
	}
	if err := os.WriteFile(path, []byte("preserve existing bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := e.runInit(nil); code != ExitSuccess {
		t.Fatal(code)
	}
	raw, err = os.ReadFile(path)
	if err != nil || string(raw) != "preserve existing bytes" {
		t.Fatal("overwrote existing config", err)
	}
}

func TestProviderListOfflineCatalogAndEndpointList(t *testing.T) {
	root := task6PrivateHome(t)
	path, state := filepath.Join(root, "config.toml"), filepath.Join(root, "must-not-create")
	var out, errout bytes.Buffer
	e := cliEnv{configFlag: path, stateFlag: state, stdout: &out, stderr: &errout, ctx: context.Background()}
	// The provider catalog does not require even a config file, let alone auth/DB.
	if code := e.runRoutingList("provider", []string{"list"}); code != ExitSuccess {
		t.Fatal(code, errout.String())
	}
	for _, id := range []string{"opencode-go", "commandcode", "deepseek", "openrouter"} {
		if !strings.Contains(out.String(), "provider: "+id+" ") {
			t.Fatal("static template missing", id, out.String())
		}
	}
	if !strings.Contains(out.String(), "unverified") {
		t.Fatal("OpenRouter verification status missing", out.String())
	}
	out.Reset()
	errout.Reset()
	if code := e.runRoutingList("endpoint", []string{"list", "--json"}); code != ExitInput || out.Len() != 0 {
		t.Fatal("retired endpoint list performed work", code, out.String())
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("offline inspection touched state")
	}
}

func TestSchema3OpencodeAuthPathComposition(t *testing.T) {
	root := task6PrivateHome(t)
	t.Setenv("XDG_DATA_HOME", "")
	if got := opencodeAuthPath(); got != filepath.Join(root, ".local", "share", "opencode", "auth.json") {
		t.Fatal(got)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	if got := opencodeAuthPath(); got != filepath.Join(root, "xdg", "opencode", "auth.json") {
		t.Fatal(got)
	}
	for _, invalid := range []string{"relative", "https://example.invalid", "/dev", string([]byte{'/', 0xff}), "/tmp/bad\x01"} {
		t.Setenv("XDG_DATA_HOME", invalid)
		if got := opencodeAuthPath(); got != "" {
			t.Fatal("invalid lexical credential path accepted", got)
		}
	}
}

func TestSchema3StartupAccountOrderAndReset(t *testing.T) {
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "z-first", Provider: "deepseek", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_MISSING_ENV"}}, {ID: "a-second", Provider: "commandcode", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_MISSING_ENV"}}}, Retired: []string{}}
	_, runtime, st, _, _, _, _ := task6Harness(t, doc)
	ctx := context.Background()
	old := store.EndpointSelection{EndpointID: "main", ProviderID: "removed", Generation: 7, SelectedAtMS: 123}
	if err := st.PutEndpointSelection(ctx, old); err != nil {
		t.Fatal(err)
	}
	var resolves int
	r, err := session.NewRouter(session.RouterDeps{Runtime: runtime, Store: st, ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
		resolves++
		return "", fmt.Errorf("must not resolve at startup")
	}})
	if err != nil {
		t.Fatal(err)
	}
	current, ok := r.CurrentSelection("main")
	initial := r.StartupSelections()
	if !ok || current.ProviderID != "z-first" || current.Generation != 8 || resolves != 0 || len(initial) != 1 || initial[0].PreviousInvalid == nil || *initial[0].PreviousInvalid != "removed" {
		t.Fatal(current, initial, resolves)
	}
	ep, _ := runtime.Load().Graph().Endpoint("main")
	if ep.Default != "z-first" || ep.Upstreams[0].Provider != "z-first" || ep.Upstreams[1].Provider != "a-second" {
		t.Fatal("sorted providers changed creation-order default", ep)
	}
}

func TestSchema3BadAccountsRejectBeforeListen(t *testing.T) {
	root := task6PrivateHome(t)
	state := filepath.Join(root, "private-state")
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, "router.json")
	bad := []byte(`{"version":1,"models":[],"providers":[{"id":"a","preset":"deepseek","auth":{"type":"env","env":"TASK6_ENV","key":"TASK6_PRIVATE_SENTINEL"},"models":[]}],"links":[],"retired":{"providers":[]}}`)
	if err := os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	opened, listened := false, false
	r := &serveRuntime{loaded: task6Config(t), configPath: filepath.Join(root, "config.toml"), stateDir: state, stdout: &out, stderr: &errout, openStore: func(string) (*store.Store, error) { opened = true; return nil, fmt.Errorf("unreachable") }, listen: func(string, string) (net.Listener, error) { listened = true; return nil, fmt.Errorf("unreachable") }}
	if code := r.run(context.Background()); code != ExitInput || opened || listened || out.Len() != 0 || strings.Contains(errout.String(), "TASK6_PRIVATE_SENTINEL") {
		t.Fatal("bad accounts were not rejected safely before store/listen", code, opened, listened)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(bad, after) {
		t.Fatal("startup rewrote invalid accounts", err)
	}
}

func TestSchema3MissingEnvDoesNotBlockStartup(t *testing.T) {
	t.Setenv("TASK6_MISSING_ENV", "")
	_, _, _, d, _, p, transport := task6Harness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "missing-key", Provider: "deepseek", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_MISSING_ENV"}}}, Retired: []string{}})
	if selection, ok := d.router.CurrentSelection("main"); !ok || selection.ProviderID != "missing-key" {
		t.Fatal(selection, ok)
	}
	if err := p.generateRoutingSnapshot(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	s, err := p.Latest(context.Background())
	if err != nil || s.DataState != control.DataStateReady || !s.Status.Ready || transport.calls.Load() != 0 {
		t.Fatal(s.DataState, err)
	}
}

// P1 regression: a relative --state-dir must not degrade a managed_local (api)
// account into an uncompilable relative credential path. The state directory is
// passed relative while HOME/XDG are fake private temp dirs; the accounts path
// is resolved to an absolute path once and reused by the reader, the View and
// the Router. No external CLI binary, file auth or new I/O scope is involved.
func TestSchema3RelativeStateDirManagedAccountServes(t *testing.T) {
	root := task6PrivateHome(t)
	t.Chdir(root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	cfgRaw := fmt.Sprintf("schema_version=3\n[server]\ndata_addr=%q\ncontrol_addr=%q\n[endpoints.main]\nmodel='deepseek-v4.1-flash'\n", dataAddr, controlAddr)
	writeConfig(t, "config.toml", cfgRaw)
	if err := os.MkdirAll("state", 0o700); err != nil {
		t.Fatal(err)
	}
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "deepseek", Auth: credentials.AccountAuth{Type: credentials.AuthTypeAPI, Key: "TASK6_RELATIVE_SENTINEL"}}}, Retired: []string{}}
	cfg, err := parseDeclarationFixture([]byte(cfgRaw))
	if err != nil {
		t.Fatal(err)
	}
	writeTestRouter(t, "state", cfg, catalog.Builtins(), doc)
	// Cancel at the serving line instead of racing startup work against a fixed
	// budget; the deadline remains only as a hang guard.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out, errout bytes.Buffer
	if code := Run(ctx, []string{"--config", "config.toml", "--state-dir", "state", "serve"}, cancelOnServeReady{&out, cancel}, &errout); code != ExitSuccess || !strings.Contains(out.String(), "sluice serving") {
		t.Fatal("relative state dir rejected a managed account", code, out.String(), errout.String())
	}
	if strings.Contains(errout.String(), "TASK6_RELATIVE_SENTINEL") || strings.Contains(out.String(), "TASK6_RELATIVE_SENTINEL") {
		t.Fatal("managed key leaked")
	}
}

// F7 regression: accounts are present but the startup selection alignment write
// failed, leaving the Router unaligned. An authenticated data request must
// return 503 store_unavailable with zero upstream attempts, and a later Switch
// must recover. The zero-account proof does not cover this branch.
func TestSchema3UnalignedAlignmentFailureDataEdge(t *testing.T) {
	t.Setenv("TASK6_UNALIGNED_ENV", "TASK6_UNALIGNED_KEY")
	root := task6PrivateHome(t)
	cfg := task6Config(t)
	accountsPath := filepath.Join(root, "router.json")
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "deepseek", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_UNALIGNED_ENV"}},
		{ID: "b", Provider: "commandcode", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_UNALIGNED_ENV"}},
	}, Retired: []string{}}
	writeTestRouter(t, root, cfg, catalog.Builtins(), doc)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	view, err := buildView(cfg, catalog.Builtins(), doc, accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	transport := &task6Transport{}
	fail := true
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{roundTrip: transport, saveSelection: func(ctx context.Context, row store.EndpointSelection) error {
		if fail {
			return fmt.Errorf("alignment write failure")
		}
		return st.PutEndpointSelection(ctx, row)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.router.CurrentSelection("main"); ok {
		t.Fatal("uncommitted selection published")
	}
	h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: "TASK6_DATA_TOKEN", dispatcher: d, limiter: gateway.NewLimiter(8), processCtx: context.Background(), telemetryDegraded: q.TelemetryDegraded}
	req := httptest.NewRequest("POST", "http://"+cfg.Server.DataAddr+"/v1/chat/completions", strings.NewReader(`{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`))
	req.RequestURI = "/v1/chat/completions"
	req.Host = cfg.Server.DataAddr
	req.Header.Set("Authorization", "Bearer TASK6_DATA_TOKEN")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", "TASK6_SESSION")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"store_unavailable"`) {
		t.Fatal("unaligned edge did not refuse", w.Code, w.Body.String())
	}
	if transport.calls.Load() != 0 {
		t.Fatal("unaligned state attempted an upstream dispatch")
	}
	fail = false
	result, err := d.router.Pin(context.Background(), "main", "b", "")
	if err != nil || result.Previous != "" || result.Current != "b" || result.Generation != 1 {
		t.Fatal("switch recovery failed", result, err)
	}
}

// F1 (fix round 2): the schema-2 fixture mutated the selected provider's
// metadata (wire model, display name, limits) and then failed the request on a
// missing selected credential. Schema 3 freezes template facts, so each mutation
// is injected through the catalog seam, the SAME real temporary database is
// restarted, and the failure must be a genuine bound-turn continuation of the
// actual session identity created by a prior successful fake/local request. The
// current selection is deliberately moved to the OTHER account. Task11 now
// checks old A then current B when A is unavailable; both are unavailable in
// this negative transaction fixture. No product catalog
// constant, public model or schema field changes: only the injected test catalog
// copy is mutated.
func TestSchema3TemplateMutationCredentialFailureTransaction(t *testing.T) {
	root := task6PrivateHome(t)
	cfg := task6Config(t)
	accountsPath := filepath.Join(root, "router.json")
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "opencode-go", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_F1_A"}},
		{ID: "b", Provider: "commandcode", Auth: credentials.AccountAuth{Type: "env", Env: "TASK6_F1_B"}},
	}, Retired: []string{}}
	writeTestRouter(t, root, cfg, catalog.Builtins(), doc)
	dbPath := filepath.Join(root, "router.db")
	t.Setenv("TASK6_F1_A", "TASK6_F1_A_KEY")
	t.Setenv("TASK6_F1_B", "TASK6_F1_B_KEY")
	const sessionHeader = "TASK6_F1_SESSION"
	secret := bytes.Repeat([]byte("s"), 32)

	serve := func(runtime *session.Runtime, d *Dispatcher, q *store.CompletionQueue, body string) *httptest.ResponseRecorder {
		h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: "TASK6_DATA_TOKEN", dispatcher: d, limiter: gateway.NewLimiter(8), processCtx: context.Background(), telemetryDegraded: q.TelemetryDegraded}
		req := httptest.NewRequest("POST", "http://"+cfg.Server.DataAddr+"/v1/chat/completions", strings.NewReader(body))
		req.RequestURI = "/v1/chat/completions"
		req.Host = cfg.Server.DataAddr
		req.Header.Set("Authorization", "Bearer TASK6_DATA_TOKEN")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Id", sessionHeader)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1) A real successful fake/local request seeds the durable binding under the
	//    actual request HMAC for account "a".
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	templates := catalog.Builtins()
	transport := &task6Transport{onRequest: func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil }}
	view, err := buildView(cfg, templates, doc, accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	d, err := newRoutingDispatcher(cfg, st, q, secret, runtime, seams{roundTrip: transport})
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(runtime, d, q, `{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`); w.Code != 200 || transport.calls.Load() != 1 {
		t.Fatalf("initial successful request failed: code=%d calls=%d body=%s", w.Code, transport.calls.Load(), w.Body.String())
	}
	// 2) Move the current selection to the other account. The continuation must
	//    first check the durable binding before an unavailable-old follow check.
	if result, err := d.router.Pin(context.Background(), "main", "b", ""); err != nil || !result.Changed || result.Current != "b" {
		t.Fatal("selection move failed", result, err)
	}
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	nowMS := time.Now().UTC().UnixMilli()
	baseline, err := st.ReadRoutingSnapshot(context.Background(), nowMS)
	if err != nil {
		t.Fatal(err)
	}
	wantHMAC, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": {sessionHeader}}, "main", secret)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.Bindings) != 1 || baseline.Bindings[0].SessionHash != wantHMAC || baseline.Bindings[0].ProviderID != "a" {
		t.Fatalf("real request did not seed the session binding: %+v", baseline.Bindings)
	}
	if len(baseline.RecentRequests) != 1 || baseline.RecentRequests[0].Decision != "new_session" || baseline.RequestsRetainedTotal != 1 {
		t.Fatalf("real request did not seed exactly one initial turn: %+v", baseline.RecentRequests)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// The bound account's credential disappears before the restart.
	boundEnv, providerID := doc.Accounts[0].Auth.Env, doc.Accounts[0].Provider
	t.Setenv(boundEnv, "")
	// Preserve the original zero-dispatch/byte-exact transaction failure oracle:
	// the authorized Task11 follow target is unavailable too.
	t.Setenv(doc.Accounts[1].Auth.Env, "")

	continuation := `{"model":"main","messages":[{"role":"user","content":"synthetic"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"synthetic result"}]}`
	if validated, err := gateway.ValidateRequest([]byte(continuation)); err != nil || validated.TurnKind != "continuation" {
		t.Fatalf("fixture is not an actual continuation: err=%v turn=%q", err, validated.TurnKind)
	}

	mutations := []struct {
		name   string
		mutate func([]catalog.Template, int)
		check  func(*testing.T, *session.Runtime)
	}{
		{"model", func(ts []catalog.Template, i int) { ts[i].WireModel = "mutated-wire" }, func(t *testing.T, rt *session.Runtime) {
			route, err := rt.Load().Graph().Route("main", "a")
			if err != nil || route.UpstreamModel != "mutated-wire" {
				t.Fatalf("compiled route did not take the mutated wire model: %+v err=%v", route, err)
			}
		}},
		{"caps", func(ts []catalog.Template, i int) { ts[i].Name = "Mutated Caps" }, func(t *testing.T, rt *session.Runtime) {
			p, ok := rt.Load().Graph().Provider("a")
			if !ok || p.Name != "Mutated Caps" {
				t.Fatalf("compiled provider did not take the mutated display name: %+v ok=%t", p, ok)
			}
		}},
		{"limits", func(ts []catalog.Template, i int) { ts[i].Limit = configured.Limit{Context: 512000, Output: 131072} }, func(t *testing.T, rt *session.Runtime) {
			route, err := rt.Load().Graph().Route("main", "a")
			if err != nil || route.Limit != (configured.Limit{Context: 512000, Output: 131072}) {
				t.Fatalf("compiled route did not take the mutated limit: %+v err=%v", route.Limit, err)
			}
		}},
	}
	frozen := catalog.Builtins()
	for _, mut := range mutations {
		t.Run(mut.name, func(t *testing.T) {
			templates := catalog.Builtins()
			idx := -1
			for i := range templates {
				if templates[i].ID == providerID {
					idx = i
				}
			}
			if idx < 0 {
				t.Fatalf("bound account template %q missing", providerID)
			}
			mut.mutate(templates, idx)
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			q := store.NewCompletionQueue(st)
			view, err := buildView(cfg, templates, doc, accountsPath)
			if err != nil {
				t.Fatal(err)
			}
			runtime := session.NewRuntime(view)
			mut.check(t, runtime)
			var refs []credentials.Ref
			transport := &task6Transport{}
			d, err := newRoutingDispatcher(cfg, st, q, secret, runtime, seams{roundTrip: transport, resolveCredential: func(ctx context.Context, ref credentials.Ref) (string, error) {
				refs = append(refs, ref)
				return credentials.Resolve(ctx, ref)
			}})
			if err != nil {
				t.Fatal(err)
			}
			w := serve(runtime, d, q, continuation)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "credential_unavailable") {
				t.Fatal("bound continuation credential failure not refused", w.Code, w.Body.String())
			}
			if transport.calls.Load() != 0 {
				t.Fatal("credential failure dispatched upstream")
			}
			if !reflect.DeepEqual(refs, []credentials.Ref{{Kind: credentials.KindEnv, Env: boundEnv}, {Kind: credentials.KindEnv, Env: doc.Accounts[1].Auth.Env}}) {
				t.Fatalf("continuation did not check bound then current account credentials: %+v", refs)
			}
			_ = q.Shutdown(context.Background())
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			got, err := reopened.ReadRoutingSnapshot(context.Background(), nowMS)
			_ = reopened.Close()
			if err != nil || !reflect.DeepEqual(baseline, got) {
				t.Fatalf("template mutation + credential failure changed durable state: err=%v", err)
			}
		})
	}
	if !reflect.DeepEqual(frozen, catalog.Builtins()) {
		t.Fatal("injected mutation changed the frozen product catalog")
	}
}
