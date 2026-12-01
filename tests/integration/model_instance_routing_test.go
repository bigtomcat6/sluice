// T17 offline end-to-end coverage for v7 model-instance routing. The fixture
// uses a private temporary config/state tree, synthetic credentials and a local
// fake upstream only. No real router.json, database, account or provider is
// read or written.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

const instanceTestKey = "T17_INSTANCE_KEY"

// instanceUpstream is the local fake provider. It records the real wire model
// and the frozen output budget each attempt received.
type instanceUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []instanceAttempt
	fail   map[string]int
}

type instanceAttempt struct {
	Model     string
	MaxTokens int64
	Auth      string
	Body      json.RawMessage
}

func newInstanceUpstream(t *testing.T) *instanceUpstream {
	t.Helper()
	u := &instanceUpstream{fail: map[string]int{}}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		raw, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(raw, &body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var model string
		var maxTokens int64
		_ = json.Unmarshal(body["model"], &model)
		_ = json.Unmarshal(body["max_tokens"], &maxTokens)
		u.mu.Lock()
		u.calls = append(u.calls, instanceAttempt{Model: model, MaxTokens: maxTokens, Auth: r.Header.Get("Authorization"), Body: raw})
		status := u.fail[model]
		u.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			io.WriteString(w, `{"error":{"message":"synthetic upstream failure"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":"synthetic-%s","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"from %s"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, model, model, model)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *instanceUpstream) snapshot() []instanceAttempt {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]instanceAttempt(nil), u.calls...)
}

func (u *instanceUpstream) setFailure(model string, status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail[model] = status
}

func (u *instanceUpstream) resetCalls() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = nil
}

type instanceCoreFixture struct {
	root, configPath, stateDir, routerPath string
	dataAddr, controlAddr                  string
	upstream                               *instanceUpstream
	stdout, stderr                         *syncBuffer
	client                                 *http.Client
}

func newInstanceCoreFixture(t *testing.T) *instanceCoreFixture {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	t.Setenv(instanceTestKey, "synthetic-instance-key")

	dataAddr, controlAddr := freeLoopbackPair(t)
	f := &instanceCoreFixture{root: root, configPath: filepath.Join(root, "config.toml"), stateDir: filepath.Join(root, "state"), dataAddr: dataAddr, controlAddr: controlAddr}
	if err := platform.EnsurePrivateDir(f.stateDir); err != nil {
		t.Fatal(err)
	}
	f.routerPath = filepath.Join(f.stateDir, "router.json")
	for name, value := range map[string]string{platform.SecretDataToken: t16DataToken, platform.SecretControlToken: t16ControlToken, platform.SecretSessionHMACKey: t16HMACKey} {
		if err := platform.WritePrivateFile(filepath.Join(f.stateDir, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	toml := fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", f.dataAddr, f.controlAddr)
	if err := os.WriteFile(f.configPath, []byte(toml), 0600); err != nil {
		t.Fatal(err)
	}
	f.upstream = newInstanceUpstream(t)
	if _, err := credentials.WriteRouter(f.routerPath, instanceRouterDocument(f.upstream.server.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	// A parsed v7 document is authoritative on disk. The fixture also proves a
	// private upstream URL stays on loopback.
	f.client = &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: waitBudget(20 * time.Second)}
	t.Cleanup(f.client.CloseIdleConnections)
	return f
}

func instanceLargeSpec() credentials.RouterInstanceSpec {
	return credentials.RouterInstanceSpec{ContextLimit: 8000, OutputLimit: 400, Tools: false}
}
func instanceSmallSpec() credentials.RouterInstanceSpec {
	return credentials.RouterInstanceSpec{ContextLimit: 12000, OutputLimit: 1200, Tools: true}
}

func instanceRouterDocument(baseURL string) credentials.RouterDocument {
	large, small := instanceLargeSpec(), instanceSmallSpec()
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionInstances,
		Models: []credentials.RouterModel{
			{ID: "large", ContextLimit: large.ContextLimit, OutputLimit: large.OutputLimit},
			{ID: "small", ContextLimit: small.ContextLimit, OutputLimit: small.OutputLimit},
		},
		Providers: []credentials.RouterProvider{{
			ID: "p", Name: "Instance Provider", Preset: nil, BaseURL: baseURL,
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: instanceTestKey},
			Models: []credentials.RouterProviderModel{
				{Model: "large", Upstream: "t17-large", Spec: &large},
				{Model: "small", Upstream: "t17-small", Spec: &small},
			},
		}},
		Links: []credentials.RouterLink{
			{ID: "build", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMin, Attempts: 4, Route: []routepolicy.Card{{Provider: "p", Model: "large"}, {Provider: "p", Model: "small"}}},
			{ID: "alias", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMin, Attempts: 4, Route: []routepolicy.Card{{Group: "again"}, {Provider: "p", Model: "large"}, {Provider: "p", Model: "small"}}},
			{ID: "max", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMax, Attempts: 4, Route: []routepolicy.Card{{Provider: "p", Model: "large"}, {Provider: "p", Model: "small"}}},
			{ID: "wide", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMin, Attempts: 4, Route: []routepolicy.Card{{Group: "mix"}}},
		},
		Groups: []routepolicy.Group{
			{ID: "mix", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMax, Members: []routepolicy.Card{{Provider: "p", Model: "large"}, {Provider: "p", Model: "small"}}},
			{ID: "again", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Provider: "p", Model: "large"}}},
		},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	return doc
}

func (f *instanceCoreFixture) start(t *testing.T) {
	t.Helper()
	// Seed an old legacy pin and selection row. Instance routing must ignore
	// both for order, and the pin must survive the rejected new-mode pin.
	st, err := store.Open(filepath.Join(f.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutRoutePin(context.Background(), store.RoutePin{EndpointID: "build", ProviderID: "p", PinnedAtMS: time.Now().UnixMilli()}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "build", ProviderID: "p", Generation: 7, SelectedAtMS: time.Now().UnixMilli()}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	f.stdout, f.stderr = stdout, stderr
	done := make(chan int, 1)
	go func() {
		done <- runInPrivacyContainer(ctx, []string{"--config", f.configPath, "--state-dir", f.stateDir, "serve"}, stdout, stderr, f.root)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case code := <-done:
				if code != app.ExitSuccess {
					t.Errorf("instance Core exit=%d stderr=%s", code, stderr.String())
				}
			case <-time.After(waitBudget(10 * time.Second)):
				t.Error("instance Core join timeout")
			}
		})
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(waitBudget(8 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(stdout.String(), "sluice serving") {
			return
		}
		select {
		case code := <-done:
			done <- code
			t.Fatalf("instance Core exited before readiness: exit=%d stderr=%s", code, stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	t.Fatalf("instance Core start timeout: stdout=%q stderr=%q", stdout.String(), stderr.String())
}

func (f *instanceCoreFixture) request(t *testing.T, method, url, token, session, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.Header.Set("X-Session-ID", session)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func (f *instanceCoreFixture) controlRequest(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	return f.request(t, method, "http://"+f.controlAddr+path, t16ControlToken, "", body)
}

func (f *instanceCoreFixture) chat(t *testing.T, session, model, content string, tools bool) (int, []byte) {
	t.Helper()
	messages := []map[string]string{{"role": "user", "content": content}}
	payload := map[string]any{"model": model, "messages": messages}
	if tools {
		payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "look", "parameters": map[string]any{"type": "object"}}}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return f.request(t, "POST", "http://"+f.dataAddr+"/v1/chat/completions", t16DataToken, session, string(body))
}

func (f *instanceCoreFixture) durable(t *testing.T) store.RoutingSnapshotData {
	t.Helper()
	st, err := store.Open(filepath.Join(f.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func instancePtr(value string) *string { return &value }

func (f *instanceCoreFixture) waitLatest(t *testing.T, endpoint string, afterMS int64) (store.RoutingSnapshotData, store.TurnRequestRecord) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(6 * time.Second))
	for time.Now().Before(deadline) {
		data := f.durable(t)
		var latest store.TurnRequestRecord
		for _, r := range data.RecentRequests {
			if r.EndpointID == endpoint && r.FinishedAtMS != nil && r.StartedAtMS >= afterMS && (latest.RequestID == "" || r.StartedAtMS > latest.StartedAtMS) {
				latest = r
			}
		}
		if latest.RequestID != "" {
			return data, latest
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("latest %s request did not finish", endpoint)
	return store.RoutingSnapshotData{}, store.TurnRequestRecord{}
}

func (f *instanceCoreFixture) binding(t *testing.T, hash, endpoint string) store.TurnBinding {
	t.Helper()
	st, err := store.Open(filepath.Join(f.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b, err := st.LoadTurnBinding(context.Background(), hash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *instanceCoreFixture) attempts(t *testing.T, requestID string) []store.AttemptRecord {
	t.Helper()
	st, err := store.Open(filepath.Join(f.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	attempts, err := st.ReadAttempts(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	return attempts
}

func TestModelInstanceRoutingControlSnapshot(t *testing.T) {
	f := newInstanceCoreFixture(t)
	f.start(t)

	// The same-provider, two-model v7 document is accepted and preserves its
	// independent specs, mode and instance cards through GET.
	status, raw := f.controlRequest(t, "GET", "/api/v3/config", "")
	if status != 200 {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	var config control.ConfigDocument
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if config.RouterVersion != credentials.RouterVersionInstances || len(config.Providers) != 1 || len(config.Providers[0].Models) != 2 {
		t.Fatalf("config shape = %+v", config)
	}
	if config.Providers[0].Models[0].Spec == nil || *config.Providers[0].Models[0].Spec != instanceLargeSpec() || config.Providers[0].Models[1].Spec == nil || *config.Providers[0].Models[1].Spec != instanceSmallSpec() {
		t.Fatalf("instance specs = %+v", config.Providers[0].Models)
	}
	if len(config.Links) != 4 || config.Links[0].SpecMode != routepolicy.SpecModeMin || config.Links[2].SpecMode != routepolicy.SpecModeMax || len(config.Links[0].Route) != 2 || config.Links[0].Route[1].Model != "small" {
		t.Fatalf("link modes/cards = %+v", config.Links)
	}

	// Same-provider two-model PUT must pass the candidate snapshot gate; a
	// provider-name-only edit preserves specs, modes and cards.
	current, err := credentials.ReadRouter(f.routerPath)
	if err != nil {
		t.Fatal(err)
	}
	current.Providers[0].Name = "Instance Provider Renamed"
	schedules := append([]routepolicy.Schedule{}, current.Schedules...)
	groups := append([]routepolicy.Group{}, current.Groups...)
	update := control.ConfigUpdate{RouterVersion: current.Version, BaseRevision: config.Revision, Models: current.Models, Providers: current.Providers, Links: current.Links, Schedules: &schedules, Groups: &groups}
	body, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	if status, raw := f.controlRequest(t, "PUT", "/api/v3/config", string(body)); status != 200 {
		t.Fatalf("same-provider config PUT status=%d body=%s", status, raw)
	}
	saved, err := credentials.ReadRouter(f.routerPath)
	if err != nil || saved.Providers[0].Name != "Instance Provider Renamed" || saved.Version != credentials.RouterVersionInstances {
		t.Fatalf("saved config = %+v err=%v", saved, err)
	}
	if saved.Providers[0].Models[0].Spec == nil || *saved.Providers[0].Models[0].Spec != instanceLargeSpec() || saved.Links[0].SpecMode != routepolicy.SpecModeMin || len(saved.Links[0].Route) != 2 || saved.Links[0].Route[1].Model != "small" {
		t.Fatalf("PUT lost instance fields: %+v", saved)
	}

	// /v1/models publishes the static min and max limits from real leaves.
	status, raw = f.request(t, "GET", "http://"+f.dataAddr+"/v1/models", t16DataToken, "", "")
	if status != 200 {
		t.Fatalf("models status=%d body=%s", status, raw)
	}
	var models struct {
		Data []struct {
			ID    string `json:"id"`
			Limit struct {
				Context int64 `json:"context"`
				Output  int64 `json:"output"`
			} `json:"limit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &models); err != nil {
		t.Fatal(err)
	}
	limits := map[string][2]int64{}
	for _, m := range models.Data {
		limits[m.ID] = [2]int64{m.Limit.Context, m.Limit.Output}
	}
	if limits["build"] != [2]int64{8000, 400} || limits["max"] != [2]int64{12000, 1200} || limits["wide"] != [2]int64{8000, 400} {
		t.Fatalf("published limits = %+v", limits)
	}

	// The control snapshot plan is the saved static order, not a provider-only
	// dedupe and not an old durable selection. The seeded selection only remains
	// an observation on the instance endpoint.
	status, raw = f.controlRequest(t, "GET", "/api/v3/snapshot", "")
	if status != 200 {
		t.Fatalf("snapshot status=%d body=%s", status, raw)
	}
	snapshot, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: app.Version, Commit: app.Commit})
	if err != nil {
		t.Fatal(err)
	}
	var buildPlan []routepolicy.PlanItem
	for _, selection := range snapshot.Selections {
		if selection.Endpoint == "build" && selection.Routing != nil {
			buildPlan = selection.Routing.Plan
		}
	}
	if len(buildPlan) != 2 || buildPlan[0].Provider != "p" || buildPlan[0].Model != "large" || buildPlan[1].Provider != "p" || buildPlan[1].Model != "small" {
		t.Fatalf("snapshot plan = %+v", buildPlan)
	}

	// Preview exposes the same real instance order and the group's own mode.
	previewBody, _ := json.Marshal(control.RoutingPreviewRequest{At: "2026-11-15T12:00:00Z", Subject: control.PreviewSubject{Route: instancePtr("build")}})
	if status, raw := f.controlRequest(t, "POST", "/api/v3/routing/preview", string(previewBody)); status != 200 || !strings.Contains(string(raw), `"model":"large"`) || !strings.Contains(string(raw), `"model":"small"`) {
		t.Fatalf("route preview status=%d body=%s", status, raw)
	}
	previewBody, _ = json.Marshal(control.RoutingPreviewRequest{At: "2026-11-15T12:00:00Z", Subject: control.PreviewSubject{Group: instancePtr("mix")}})
	if status, raw := f.controlRequest(t, "POST", "/api/v3/routing/preview", string(previewBody)); status != 200 || !strings.Contains(string(raw), `"spec_mode":"max"`) {
		t.Fatalf("group preview status=%d body=%s", status, raw)
	}

	// A new-mode pin is rejected as 400 invalid_request with order guidance; it
	// does not delete the seeded legacy pin.
	status, raw = f.controlRequest(t, "POST", "/api/v3/endpoints/build/selection", `{"provider":"p"}`)
	if status != 400 || !bytes.Contains(raw, []byte(`"code":"invalid_request"`)) || !bytes.Contains(raw, []byte("adjust the member order")) {
		t.Fatalf("instance pin status=%d body=%s", status, raw)
	}
	st, err := store.Open(filepath.Join(f.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	pins, err := st.LoadRoutePins(context.Background())
	_ = st.Close()
	if err != nil || len(pins) != 1 || pins[0].EndpointID != "build" || pins[0].ProviderID != "p" {
		t.Fatalf("legacy pin was removed: %+v err=%v", pins, err)
	}
}

// instanceGraphInput projects the saved v7 document through the same public
// graph types as the real app compiler. The dispatcher entry below uses it
// directly, without the foreground privacy runtime that is unavailable in this
// environment.
func instanceGraphInput(t *testing.T, cfg config.Loaded, doc credentials.RouterDocument) configured.GraphInput {
	t.Helper()
	in := configured.GraphInput{DataAddr: cfg.Server.DataAddr, ControlAddr: cfg.Server.ControlAddr, Schema4: true}
	global := map[string]credentials.RouterModel{}
	for _, m := range doc.Models {
		global[m.ID] = m
	}
	for _, p := range doc.Providers {
		api, ok := configured.APIForProtocol(p.Protocol)
		if !ok {
			t.Fatal("unsupported fixture protocol")
		}
		spec := configured.ProviderSpec{ID: p.ID, Name: p.Name, API: api, BaseURL: p.BaseURL, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: p.Auth.Env}, Models: map[string]configured.ModelSpec{}}
		for _, m := range p.Models {
			instance, ok := doc.EffectiveInstanceSpec(p.ID, m.Model)
			if !ok {
				t.Fatalf("missing instance spec for %s/%s", p.ID, m.Model)
			}
			wire := m.Upstream
			if wire == "" {
				wire = m.Model
			}
			spec.Models[m.Model] = configured.ModelSpec{WireModel: wire, Limit: configured.Limit{Context: instance.ContextLimit, Output: instance.OutputLimit}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: instance.ContextLimit, Output: instance.OutputLimit}, Tools: instance.Tools, Images: instance.Images}}
			spec.ModelOrder = append(spec.ModelOrder, m.Model)
		}
		in.Providers = append(in.Providers, spec)
	}
	for _, l := range doc.Links {
		ep := configured.EndpointSpec{ID: l.ID, Models: l.Models, Model: l.Model, Route: l.Route, Attempts: l.Attempts, SpecMode: l.SpecMode, Body: l.Body, Thinking: l.Thinking}
		for i, id := range l.Models {
			m, ok := global[id]
			if !ok {
				t.Fatalf("missing global model %q", id)
			}
			if i == 0 {
				ep.Limit = configured.Limit{Context: m.ContextLimit, Output: m.OutputLimit}
			} else {
				ep.Limit.Context = min(ep.Limit.Context, m.ContextLimit)
				ep.Limit.Output = min(ep.Limit.Output, m.OutputLimit)
			}
		}
		in.Endpoints = append(in.Endpoints, ep)
	}
	in.Policy = routepolicy.Policy{Schedules: doc.Schedules, Groups: doc.Groups}
	return in
}

type instanceDispatchFixture struct {
	d        *app.Dispatcher
	st       *store.Store
	upstream *instanceUpstream
}

func newInstanceDispatchFixture(t *testing.T, edits ...func(*credentials.RouterDocument)) *instanceDispatchFixture {
	t.Helper()
	t.Setenv(instanceTestKey, "synthetic-instance-key")
	root := t.TempDir()
	upstream := newInstanceUpstream(t)
	doc := instanceRouterDocument(upstream.server.URL + "/v1")
	for _, edit := range edits {
		edit(&doc)
	}
	path := filepath.Join(root, "router.json")
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:18787\"\ncontrol_addr = \"127.0.0.1:18788\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := configured.CompileGraph(instanceGraphInput(t, cfg, saved))
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Graph = view.Graph()
	st, err := store.Open(filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	d, err := app.NewRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), session.NewRuntime(view))
	if err != nil {
		t.Fatal(err)
	}
	return &instanceDispatchFixture{d: d, st: st, upstream: upstream}
}

func (f *instanceDispatchFixture) post(t *testing.T, session, model, content string, tools bool) (int, []byte) {
	t.Helper()
	messages := []map[string]string{{"role": "user", "content": content}}
	payload := map[string]any{"model": model, "messages": messages}
	if tools {
		payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "look", "parameters": map[string]any{"type": "object"}}}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	err = f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, http.Header{"X-Session-Id": []string{session}}, body)
	if w.Code == 0 {
		t.Fatalf("dispatch did not write a response: %v", err)
	}
	return w.Code, w.Body.Bytes()
}

func (f *instanceDispatchFixture) waitLatest(t *testing.T, endpoint string, afterMS int64) store.TurnRequestRecord {
	t.Helper()
	deadline := time.Now().Add(waitBudget(6 * time.Second))
	for time.Now().Before(deadline) {
		data, err := f.st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		var latest store.TurnRequestRecord
		for _, r := range data.RecentRequests {
			if r.EndpointID == endpoint && r.FinishedAtMS != nil && r.StartedAtMS >= afterMS && (latest.RequestID == "" || r.StartedAtMS > latest.StartedAtMS) {
				latest = r
			}
		}
		if latest.RequestID != "" {
			return latest
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("latest %s request did not finish", endpoint)
	return store.TurnRequestRecord{}
}

func (f *instanceDispatchFixture) binding(t *testing.T, hash, endpoint string) store.TurnBinding {
	t.Helper()
	b, err := f.st.LoadTurnBinding(context.Background(), hash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *instanceDispatchFixture) attempts(t *testing.T, requestID string) []store.AttemptRecord {
	t.Helper()
	attempts, err := f.st.ReadAttempts(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	return attempts
}

func TestModelInstanceRoutingDispatchChain(t *testing.T) {
	f := newInstanceDispatchFixture(t)

	// Small request: A is first and succeeds. The published min output budget is
	// frozen for the send.
	before := time.Now().UnixMilli()
	status, raw := f.post(t, "t17-build-a", "build", "small", false)
	if status != 200 {
		t.Fatalf("first request status=%d body=%s", status, raw)
	}
	first := f.waitLatest(t, "build", before)
	if b := f.binding(t, first.SessionHash, "build"); b.ProviderID != "p" || b.ModelID != "large" {
		t.Fatalf("first binding = %+v", b)
	}
	if a := f.attempts(t, first.RequestID); len(a) != 1 || a[0].Model != "large" || a[0].UpstreamModel != "t17-large" {
		t.Fatalf("first attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-large" || calls[0].MaxTokens != 400 || calls[0].Auth != "Bearer synthetic-instance-key" {
		t.Fatalf("first upstream calls = %+v", calls)
	}

	// A large input cannot fit A's context. The decoded estimate counts four
	// content bytes per token, so 32000 characters exceed A's 8000 window
	// together with the 400 output, while still fitting B's 12000. Admission
	// passes over A without a row or send and the frozen default B is still the
	// same published output.
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-build-capacity", "build", strings.Repeat("c", 32000), false)
	if status != 200 {
		t.Fatalf("capacity request status=%d body=%s", status, raw)
	}
	second := f.waitLatest(t, "build", before)
	if b := f.binding(t, second.SessionHash, "build"); b.ModelID != "small" {
		t.Fatalf("capacity binding = %+v", b)
	}
	if a := f.attempts(t, second.RequestID); len(a) != 1 || a[0].Model != "small" || a[0].UpstreamModel != "t17-small" {
		t.Fatalf("capacity attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-small" || calls[0].MaxTokens != 400 {
		t.Fatalf("capacity upstream calls = %+v", calls)
	}

	// Tools are unsupported on A, so the first real send is B. Attempt, binding
	// and final upstream all belong to the same-provider second model.
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-build-tools", "build", "use tools", true)
	if status != 200 {
		t.Fatalf("tools request status=%d body=%s", status, raw)
	}
	third := f.waitLatest(t, "build", before)
	if b := f.binding(t, third.SessionHash, "build"); b.ModelID != "small" {
		t.Fatalf("tools binding = %+v", b)
	}
	if a := f.attempts(t, third.RequestID); len(a) != 1 || a[0].Model != "small" || a[0].UpstreamModel != "t17-small" {
		t.Fatalf("tools attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-small" {
		t.Fatalf("tools upstream calls = %+v", calls)
	}

	// A repeated local alias of the same real target is attempted once.
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-alias", "alias", "alias", false)
	if status != 200 {
		t.Fatalf("alias request status=%d body=%s", status, raw)
	}
	aliasRequest := f.waitLatest(t, "alias", before)
	if a := f.attempts(t, aliasRequest.RequestID); len(a) != 1 || a[0].Model != "large" {
		t.Fatalf("alias attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-large" {
		t.Fatalf("alias upstream calls = %+v", calls)
	}

	// A max declaration publishes its optional range, but A cannot accept the
	// max output budget; the first real send is B with the same frozen 1200.
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-max-first", "max", "small", false)
	if status != 200 {
		t.Fatalf("max first request status=%d body=%s", status, raw)
	}
	maxFirst := f.waitLatest(t, "max", before)
	if b := f.binding(t, maxFirst.SessionHash, "max"); b.ModelID != "small" {
		t.Fatalf("max binding = %+v", b)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-small" || calls[0].MaxTokens != 1200 {
		t.Fatalf("max first calls = %+v", calls)
	}

	// No max member can carry tools and this large input together: A lacks
	// tools and B's decoded estimate (50000 bytes / 4 plus the frozen 1200
	// output) exceeds its own 12000 context. The estimate is advisory, so the
	// remaining eligible member B is still sent once rather than rejected
	// before any send; only a real upstream refusal is terminal.
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-max-none", "max", strings.Repeat("x", 50000), true)
	if status != 200 {
		t.Fatalf("max tools request status=%d body=%s", status, raw)
	}
	maxTools := f.waitLatest(t, "max", before)
	if b := f.binding(t, maxTools.SessionHash, "max"); b.ModelID != "small" {
		t.Fatalf("max tools binding = %+v", b)
	}
	if a := f.attempts(t, maxTools.RequestID); len(a) != 1 || a[0].Model != "small" || a[0].UpstreamModel != "t17-small" {
		t.Fatalf("max tools attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 1 || calls[0].Model != "t17-small" || calls[0].MaxTokens != 1200 {
		t.Fatalf("max tools calls = %+v", calls)
	}

	// A rejects with 503 and B succeeds. The final attempt/binding is B, while
	// the parent request keeps the original model.
	f.upstream.setFailure("t17-large", http.StatusServiceUnavailable)
	f.upstream.resetCalls()
	before = time.Now().UnixMilli()
	status, raw = f.post(t, "t17-build-failover", "build", "fail over", false)
	if status != 200 {
		t.Fatalf("failover request status=%d body=%s", status, raw)
	}
	failedOver := f.waitLatest(t, "build", before)
	if b := f.binding(t, failedOver.SessionHash, "build"); b.ProviderID != "p" || b.ModelID != "small" {
		t.Fatalf("failover binding = %+v", b)
	}
	if a := f.attempts(t, failedOver.RequestID); len(a) != 2 || a[0].Model != "large" || a[1].Model != "small" || a[1].UpstreamModel != "t17-small" {
		t.Fatalf("failover attempts = %+v", a)
	}
	if calls := f.upstream.snapshot(); len(calls) != 2 || calls[0].Model != "t17-large" || calls[1].Model != "t17-small" {
		t.Fatalf("failover calls = %+v", calls)
	}
	if failedOver.ModelID != "large" || failedOver.UpstreamModel != "t17-large" {
		t.Fatalf("parent fields were rewritten: %+v", failedOver)
	}
}
