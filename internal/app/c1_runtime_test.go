package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

func c1Runtime(t *testing.T, document string) (*Dispatcher, *store.Store, *store.CompletionQueue, *session.Runtime, config.Loaded, string) {
	t.Helper()
	path, state := c1Files(t, document)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	templates, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, state, templates)
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(state, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	d, err := NewRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime)
	if err != nil {
		t.Fatal(err)
	}
	return d, st, q, runtime, cfg, path
}

func TestC1RuntimeSnapshot(t *testing.T) {
	empty, _ := json.Marshal(credentials.EmptyRouter())
	for name, doc := range map[string]string{"empty": string(empty), "populated": c1Document, "unassigned": strings.Replace(c1Document, `"route":[{"provider":"fake"}]`, `"route":[]`, 1)} {
		t.Run(name, func(t *testing.T) {
			d, st, q, runtime, cfg, path := c1Runtime(t, doc)
			p, err := newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
			if err != nil {
				t.Fatalf("snapshot construction: %v", err)
			}
			s := p.routingStaticSnapshot(p.now())
			raw, _ := json.Marshal(s)
			got, err := control.DecodeSnapshot(raw, s.CoreBuild)
			if err != nil {
				t.Fatalf("snapshot decoder: %v", err)
			}
			if strings.Contains(string(raw), "C1_FAKE_SECRET") {
				t.Fatal("key leaked")
			}
			if name == "populated" {
				if got.Endpoints[0].Model != "large" || got.Endpoints[0].Models[1] != "small" || got.Endpoints[0].ContextLimit != 500 || got.Providers[0].Preset != nil || got.Providers[0].CacheTTLSeconds != 300 || got.Providers[0].Models[0].Upstream != "vendor/large" {
					t.Fatal("wrong configuration projection", string(raw))
				}
			}
		})
	}
}

func TestC1SnapshotCloneNewFields(t *testing.T) {
	preset := "deepseek"
	s := control.Snapshot{Providers: []control.ProviderConfig{{Preset: &preset}}, Endpoints: []control.EndpointConfig{{Models: []string{"large", "small"}, Capabilities: &control.EndpointCapabilities{Tools: true}}}}
	clone := cloneSnapshot(s)
	*clone.Providers[0].Preset = "changed"
	clone.Endpoints[0].Models[0] = "changed"
	clone.Endpoints[0].Capabilities.Tools = false
	if *s.Providers[0].Preset != "deepseek" || s.Endpoints[0].Models[0] != "large" || !s.Endpoints[0].Capabilities.Tools {
		t.Fatal("new v3 fields alias source")
	}
}

func TestC1ProviderModelConfigurationOrder(t *testing.T) {
	doc := strings.Replace(c1Document, `{"model":"large","upstream":"vendor/large"},{"model":"small"}`, `{"model":"small"},{"model":"large","upstream":"vendor/large"}`, 1)
	if doc == c1Document {
		t.Fatal("fixture replacement missed")
	}
	d, st, q, runtime, cfg, path := c1Runtime(t, doc)
	p, err := newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	s := p.routingStaticSnapshot(p.now())
	if s.Providers[0].Models[0].ID != "small" || s.Providers[0].Models[1].ID != "large" {
		t.Fatal("provider model order sorted away")
	}
	provider := runtime.Load().Graph().Providers()[0]
	provider.ModelOrder[0] = "changed"
	ids := runtime.Load().Graph().Providers()[0].ModelIDs()
	ids[0] = "changed"
	if p.routingStaticSnapshot(p.now()).Providers[0].Models[0].ID != "small" {
		t.Fatal("model order accessor aliases immutable view")
	}
}

func TestC1RuntimeIgnoresLegacyStoreAndNeverFallsBack(t *testing.T) {
	path, state := c1Files(t, c1Document)
	legacy := filepath.Join(state, "accounts.json")
	if err := os.WriteFile(legacy, []byte("PRIVATE_LEGACY_SENTINEL invalid JSON"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range [][]string{{"config", "check"}, {"doctor", "--json"}, {"integrate", "opencode", "--print"}} {
		code, out, stderr := c1CLI(path, state, cmd...)
		if code != 0 || strings.Contains(out+stderr, "PRIVATE_LEGACY_SENTINEL") || strings.Contains(out+stderr, "C1_FAKE_SECRET") {
			t.Fatal("runtime observed legacy store or leaked credentials", cmd, code, stderr)
		}
	}
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	key, err := credentials.Resolve(context.Background(), view.Accounts()[0].Credential)
	if err != nil || key != "C1_FAKE_SECRET" {
		t.Fatal("managed credential did not use router.json", err)
	}
	if err := os.WriteFile(legacy, []byte(c1LegacyAccounts), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "router.json"), []byte("PRIVATE_ROUTER_SENTINEL invalid JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range [][]string{{"config", "check"}, {"doctor", "--json"}, {"integrate", "opencode", "--print"}} {
		code, out, stderr := c1CLI(path, state, cmd...)
		if code == 0 || out != "" || strings.Contains(stderr, "PRIVATE_") || strings.Contains(stderr, "C1_MIGRATION_FAKE") {
			t.Fatal("invalid router fell back to legacy store", cmd, code, out, stderr)
		}
	}
}

func TestC1SnapshotLongCustomURL(t *testing.T) {
	doc := strings.Replace(c1Document, "http://127.0.0.1:12345/v1", "https://fake.example.invalid/"+strings.Repeat("a", 400), 1)
	d, st, q, runtime, cfg, path := c1Runtime(t, doc)
	p, err := newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	s := p.routingStaticSnapshot(p.now())
	raw, _ := json.Marshal(s)
	if _, err := control.DecodeSnapshot(raw, s.CoreBuild); err != nil {
		t.Fatalf("valid long URL rejected: %v", err)
	}
}

func TestC1ControlClientsV3(t *testing.T) {
	var gets, posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/snapshot":
			gets.Add(1)
			_, _ = io.WriteString(w, `{}`)
		case "/api/v3/endpoints/build/selection":
			posts.Add(1)
			_, _ = io.WriteString(w, `{"endpoint":"build","previous":"a","current":"fake","changed":true,"generation":2,"selected_at":"2026-10-19T00:00:00Z","finishing_sessions":{},"pin":null}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	if _, err := fetchSnapshot(context.Background(), u.Host, "C1_CONTROL_FAKE"); err != nil {
		t.Errorf("snapshot: %v", err)
	}
	if _, err := postSelection(context.Background(), u.Host, "C1_CONTROL_FAKE", "build", "fake"); err != nil {
		t.Errorf("selection: %v", err)
	}
	if gets.Load() != 1 || posts.Load() != 1 {
		t.Fatalf("v3 calls: GET=%d POST=%d", gets.Load(), posts.Load())
	}
}

func TestC1EmptyCoreStartup(t *testing.T) {
	doc, _ := json.Marshal(credentials.EmptyRouter())
	path, state := c1Files(t, string(doc))
	routerPath := filepath.Join(state, "router.json")
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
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
	cfg, err := config.ParseLoaded([]byte(fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", data.Addr().String(), ctrl.Addr().String())))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: &stdout, stderr: &stderr, grace: time.Second, listen: func(_ string, addr string) (net.Listener, error) {
		if addr == cfg.Server.DataAddr {
			return data, nil
		}
		return ctrl, nil
	}}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serve=%d %s", code, stderr.String())
			}
		case <-time.After(5 * time.Second):
			t.Error("Core shutdown did not finish")
		}
	})
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: coreWaitBudget(3 * time.Second)}
	resp, err := client.Get("http://" + cfg.Server.DataAddr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health=%d", resp.StatusCode)
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://"+cfg.Server.ControlAddr+"/api/v3/snapshot", nil)
	req.Header.Set("Authorization", "Bearer "+string(token))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	s, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit})
	if resp.StatusCode != 200 || err != nil || len(s.Providers) != 0 || len(s.Endpoints) != 0 || s.APIVersion != 3 {
		t.Fatalf("empty startup snapshot: %d %v", resp.StatusCode, err)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	var beforeDoc, afterDoc map[string]json.RawMessage
	if json.Unmarshal(before, &beforeDoc) != nil || json.Unmarshal(after, &afterDoc) != nil {
		t.Fatal("router document is not JSON")
	}
	// Startup may add the key-protection envelope; routing content must not
	// change for an accepted unchanged document.
	delete(afterDoc, "key_protection")
	normalizedBefore, _ := json.Marshal(beforeDoc)
	normalizedAfter, _ := json.Marshal(afterDoc)
	if !bytes.Equal(normalizedBefore, normalizedAfter) {
		t.Fatalf("startup rewrote the unchanged legacy route document: %s", after)
	}
}

func c1DataRequest(h http.Handler, method, path, model string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:18787"+path, strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"synthetic"}]}`))
	r.RequestURI = path
	r.Header.Set("Authorization", "Bearer C1_DATA_FAKE")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Session-Id", "C1_FAKE_SESSION")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func c1DataHandler(runtime *session.Runtime, d *Dispatcher) *dataHandler {
	return &dataHandler{runtime: runtime, dispatcher: d, token: "C1_DATA_FAKE", hostPort: "127.0.0.1:18787", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
}

func TestC1MissingLink(t *testing.T) {
	d, _, _, runtime, _, _ := c1Runtime(t, c1Document)
	h := c1DataHandler(runtime, d)
	w := c1DataRequest(h, http.MethodPost, "/v1/chat/completions", "gone")
	if w.Code != 404 || !strings.Contains(w.Body.String(), `"code":"link_not_found"`) || !strings.Contains(w.Body.String(), "gone") || !strings.Contains(w.Body.String(), "同名路由") {
		t.Fatalf("missing link: %d %s", w.Code, w.Body.String())
	}
}

func TestC1FakeHTTPPipeline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
	}{
		{"success", 200, hotOK, 200, ""},
		{"413", 413, `{"error":{"message":"C1_FAKE_SECRET too big"}}`, 413, "upstream_rejected"},
		{"code", 422, `{"error":{"code":"context_length_exceeded","message":"C1_FAKE_SECRET too big"}}`, 400, "context_length_exceeded"},
		{"text", 400, `{"error":{"message":"C1_FAKE_SECRET maximum context length is 500"}}`, 400, "context_length_exceeded"},
		{"unrelated", 422, `{"error":{"message":"C1_FAKE_SECRET wrong input"}}`, 422, "upstream_rejected"},
		{"rate-limit", 429, `{"error":{"message":"Too many tokens, please wait"}}`, 429, "upstream_rate_limited"},
		{"unavailable", 500, `{"error":{"message":"maximum context length"}}`, 502, "upstream_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				if r.URL.Path != "/custom/v1/chat/completions" || body["model"] != "vendor/large" || r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
					t.Error("wrong upstream request")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status >= 400 {
					w.Header().Set("Retry-After", "120")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer up.Close()
			doc := strings.Replace(c1Document, "http://127.0.0.1:12345/v1", up.URL+"/custom/v1", 1)
			d, _, _, runtime, _, _ := c1Runtime(t, doc)
			h := c1DataHandler(runtime, d)
			w := c1DataRequest(h, http.MethodPost, "/v1/chat/completions", "build")
			if w.Code != tc.wantStatus || tc.wantCode != "" && !strings.Contains(w.Body.String(), tc.wantCode) || strings.Contains(w.Body.String(), "C1_FAKE_SECRET") || calls.Load() != 1 {
				t.Errorf("pipeline: %d %s calls=%d", w.Code, w.Body.String(), calls.Load())
			}
			wantRetryAfter := ""
			if tc.status == 429 {
				wantRetryAfter = "120"
			}
			if got := w.Header().Get("Retry-After"); got != wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", got, wantRetryAfter)
			}
		})
	}
}
