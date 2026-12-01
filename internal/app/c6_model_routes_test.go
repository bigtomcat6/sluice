package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// These exercise the HTTP edge, not a path parser or an injected validator.
func TestC6ModelSelectsRouteAndRewritesUpstream(t *testing.T) {
	var calls int
	d, _, _, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["model"] != "model-a" {
			t.Fatal("wrong upstream model", body["model"])
		}
		return hotResponse(200, hotOK), nil
	})})
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	w := configuredRequest(h, "POST", "/v1/chat/completions", testDataTokenSentinel, `{"model":"deepseek","messages":[{"role":"user","content":"PRIVATE_BODY"}]}`)
	if w.Code != 200 || calls != 1 {
		t.Fatalf("model route: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
}

func TestC6InvalidModelsHaveSafeErrorsAndNoBindings(t *testing.T) {
	calls := 0
	d, st, _, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil })})
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	for _, tc := range []struct{ name, field string }{
		{"missing", ""},
		{"null", `"model":null,`},
		{"empty", `"model":"",`},
		{"number", `"model":1,`},
		{"boolean", `"model":true,`},
		{"object", `"model":{"PRIVATE_BODY":true},`},
		{"array", `"model":["PRIVATE_BODY"],`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			w := configuredRequest(h, "POST", "/v1/chat/completions", testDataTokenSentinel, `{`+tc.field+`"messages":[{"role":"user","content":"PRIVATE_BODY"}]}`)
			var response struct {
				Error struct{ Code string }
			}
			if json.Unmarshal(w.Body.Bytes(), &response) != nil || w.Code != http.StatusBadRequest || response.Error.Code != "invalid_request" {
				t.Errorf("want 400 invalid_request, got status=%d body=%s", w.Code, w.Body.String())
			}
			var event map[string]any
			if json.Unmarshal(logs.Bytes(), &event) != nil || event["endpoint"] != "" || event["error_code"] != "invalid_request" {
				t.Error("invalid model log must have empty endpoint and invalid_request code", logs.String())
			}
			if strings.Contains(logs.String(), "PRIVATE_BODY") || strings.Contains(w.Body.String(), "PRIVATE_BODY") {
				t.Error("invalid model leaked request body")
			}
			if calls != 0 {
				t.Error("invalid model reached upstream")
			}
			snapshot, err := st.ReadRoutingSnapshot(context.Background(), 0)
			if err != nil || snapshot.SessionsTotal != 0 || len(snapshot.Bindings) != 0 || len(snapshot.RecentRequests) != 0 {
				t.Error("invalid model created bindings or request rows", err)
			}
		})
	}
}

func TestC6UnknownModelsHaveSafeErrorsAndNoBindings(t *testing.T) {
	calls := 0
	d, st, _, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil })})
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	for _, model := range []string{"missing", "router", "Build", strings.Repeat("a", 33), "../private", "private\nvalue"} {
		t.Run(model, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{map[string]string{"role": "user", "content": "PRIVATE_BODY"}}})
			w := configuredRequest(h, "POST", "/v1/chat/completions", testDataTokenSentinel, string(body))
			var response struct {
				Error struct{ Code, Message string }
			}
			if json.Unmarshal(w.Body.Bytes(), &response) != nil || w.Code != 404 || response.Error.Code != "link_not_found" {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			want := "Sluice 里没有这个路由"
			if model == "missing" || model == "router" {
				want = "Sluice 里没有路由 " + model + "，可能已被删除；新建同名路由即可恢复"
			}
			if response.Error.Message != want {
				t.Fatalf("unsafe/missing diagnostic: %q", response.Error.Message)
			}
			var event map[string]any
			if json.Unmarshal(logs.Bytes(), &event) != nil || event["endpoint"] != "" || strings.Contains(logs.String(), "PRIVATE_BODY") {
				t.Fatal("unresolved route log guessed endpoint or stored body", logs.String())
			}
			logs.Reset()
		})
	}
	if calls != 0 {
		t.Fatal("missing route reached upstream")
	}
	snapshot, err := st.ReadRoutingSnapshot(context.Background(), 0)
	if err != nil || snapshot.SessionsTotal != 0 {
		t.Fatal("missing route created bindings", err)
	}
}

func TestC6FixedPathAllRoutesModelsAndHotPublication(t *testing.T) {
	var gotModel, gotHost string
	d, runtime, cfg, path, _ := c2MutationCompositionFull(t, func(h *seams) {
		h.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			gotModel, gotHost = body.Model, r.URL.Host
			return hotResponse(200, hotOK), nil
		})
	})
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	second := doc.Providers[0]
	second.ID = "second"
	second.BaseURL = "http://127.0.0.1:12346/v1"
	doc.Providers = append(doc.Providers, second)
	ids := []string{"tester", "build", "api", "v1", "healthz", "control", "router"}
	doc.Links = nil
	for _, id := range ids {
		link := credentials.RouterLink{ID: id, Models: []string{"large", "small"}, Model: "large", Route: []routepolicy.Card{{Provider: "fake"}}}
		if id == "tester" {
			// The legacy deprecated provider list never influenced routing; the
			// request went to the first supporting upstream (fake).
			link.Model = "small"
		}
		doc.Links = append(doc.Links, link)
	}
	put := func() {
		t.Helper()
		if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
			t.Fatal(err)
		}
	}
	put()
	h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(8)}
	request := func(id string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://"+cfg.Server.DataAddr+"/v1/chat/completions", strings.NewReader(`{"model":"`+id+`","messages":[{"role":"user","content":"PRIVATE_BODY"}]}`))
		r.RequestURI = r.URL.RequestURI()
		r.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Session-Id", "same-old-session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s", id, w.Code, w.Body.String())
		}
	}
	for _, id := range ids {
		request(id, 200)
		wantModel, wantHost := "vendor/large", "127.0.0.1:12345"
		if id == "tester" {
			wantModel, wantHost = "small", "127.0.0.1:12345"
		}
		if gotModel != wantModel || gotHost != wantHost {
			t.Fatal("model routed to wrong upstream", id, gotModel, gotHost)
		}
	}
	models := func(want []string) {
		t.Helper()
		r := httptest.NewRequest("GET", "http://"+cfg.Server.DataAddr+"/v1/models", nil)
		r.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
		r.RequestURI = r.URL.RequestURI()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var list struct {
			Data []struct {
				ID    string
				Limit openCodeLimit
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Data == nil {
			t.Fatal("models list", w.Code)
		}
		got := []string{}
		for _, m := range list.Data {
			got = append(got, m.ID)
			if m.Limit != (openCodeLimit{Context: 500, Output: 100}) {
				t.Fatal("current model changed fixed declaration")
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("model order", got, want)
		}
	}
	models(ids)
	cfg.Graph = runtime.Load().Graph()
	fragment, err := openCodeRoutingFragmentJSON(cfg, "/fake/data-token", "1")
	if err != nil {
		t.Fatal(err)
	}
	previous := -1
	for _, id := range ids {
		at := strings.Index(string(fragment), `"`+id+`":`)
		if at <= previous {
			t.Fatal("integrate reordered models", string(fragment))
		}
		previous = at
	}
	doc.Links = doc.Links[1:]
	put()
	request("tester", 404)
	doc.Links = append(doc.Links, credentials.RouterLink{ID: "tester", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Provider: "fake"}}})
	put()
	request("tester", 200)
	if gotModel != "vendor/large" {
		t.Fatal("recreated link retained old route")
	}
	doc.Links = []credentials.RouterLink{}
	put()
	models([]string{})
	cfg.Graph = runtime.Load().Graph()
	fragment, err = openCodeRoutingFragmentJSON(cfg, "/fake/data-token", "1")
	if err != nil || !strings.Contains(string(fragment), `"models": {}`) {
		t.Fatal("empty integration models is not an object", string(fragment), err)
	}
}

// The writer and schema here are byte-identical to C5 @ 9afa9e2 (internal/store
// and session identity are deliberately unchanged by C6). Seed the old database
// with an independently calculated C5 HMAC, close it, then reopen through C6.
func TestC6C5DatabaseBindingSurvivesUpgrade(t *testing.T) {
	ctx := context.Background()
	d, st, q, path, runtime := hotHarnessRT(t, seams{})
	const hash = "ff13107c06ba5d763af33b9a8ae5defc80377fb844edfffb318296fa11f0c150"
	now := time.Now().UTC()
	input := store.TurnStartInput{RequestID: strings.Repeat("e", 32), Binding: store.TurnBinding{SessionHash: hash, EndpointID: "deepseek", ProviderID: "a", ModelID: catalog.PublicModel, CreatedAtMS: now.UnixMilli(), LastActivityAtMS: now.UnixMilli()}, UpstreamModel: "model-a", ConfigRevision: strings.Repeat("c", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now.UnixMilli()}
	if err := st.StartTurn(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	oldRecord, err := st.LoadTurnRequest(ctx, input.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	oldSelection, err := st.LoadEndpointSelection(ctx, "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	queue := store.NewCompletionQueue(reopened)
	defer queue.Shutdown(ctx)
	var wire string
	upgraded, err := newRoutingDispatcher(hotConfig(t), reopened, queue, bytes.Repeat([]byte("s"), 32), runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }, roundTrip: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		wire = body.Model
		return hotResponse(200, hotOK), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	h := &dataHandler{runtime: runtime, dispatcher: upgraded, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, limiter: gateway.NewLimiter(8)}
	w := configuredRequest(h, "POST", "/v1/chat/completions", testDataTokenSentinel, `{"model":"deepseek","messages":[{"role":"assistant","content":"continue"}]}`)
	if w.Code != 200 || wire != "model-a" {
		t.Fatal("C5 binding no longer pins continuation", w.Code, wire)
	}
	binding, err := reopened.LoadTurnBinding(ctx, hash, "deepseek")
	if err != nil || binding.ProviderID != "a" || binding.ModelID != catalog.PublicModel || binding.CreatedAtMS != input.Binding.CreatedAtMS {
		t.Fatal("C5 identity/pair lost", binding, err)
	}
	selection, err := reopened.LoadEndpointSelection(ctx, "deepseek")
	if err != nil || selection != oldSelection {
		t.Fatal("upgrade changed selection", err)
	}
	record, err := reopened.LoadTurnRequest(ctx, input.RequestID)
	if err != nil || !reflect.DeepEqual(record, oldRecord) {
		t.Fatal("upgrade changed historical record", err)
	}
}

type c6UnreadBody struct{ t *testing.T }

func (b c6UnreadBody) Read([]byte) (int, error) {
	b.t.Error("unknown path read body")
	return 0, io.EOF
}
func (b c6UnreadBody) Close() error { return nil }

func TestC6OldPathsAreNotFoundBeforeBodyRead(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	for _, path := range []string{"/deepseek/v1/chat/completions", "/deepseek/v1/models", "/build/v1/chat/completions"} {
		for _, token := range []string{"", testDataTokenSentinel} {
			r := httptest.NewRequest("POST", "http://127.0.0.1:8787/", nil)
			r.RequestURI, r.Body = path, c6UnreadBody{t}
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			want := 401
			if token != "" {
				want = 404
			}
			if w.Code != want || token != "" && !strings.Contains(w.Body.String(), `"code":"not_found"`) {
				t.Fatalf("%s: status=%d body=%s", path, w.Code, w.Body.String())
			}
		}
	}
}

func TestC6IntegrateSingleProviderOrderedModelsNoIDs(t *testing.T) {
	path, state := c1Files(t, c1Document)
	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print")
	if code != 0 {
		t.Fatal(stderr)
	}
	var fragment struct {
		Provider map[string]struct {
			Name    string
			Options openCodeOptions
			Models  map[string]map[string]any
		}
	}
	if json.Unmarshal([]byte(out), &fragment) != nil || len(fragment.Provider) != 1 {
		t.Fatal(out)
	}
	p, ok := fragment.Provider["sluice"]
	if !ok || p.Name != "Sluice" || p.Options.BaseURL != "http://127.0.0.1:18787/v1" || !strings.HasPrefix(p.Options.APIKey, "{file:/") {
		t.Fatal(out)
	}
	m := p.Models["build"]
	if m["name"] != "build" || m["id"] != nil || strings.Contains(out, "C1_FAKE_SECRET") {
		t.Fatal(out)
	}
}
