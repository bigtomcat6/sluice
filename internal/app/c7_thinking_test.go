package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func TestC7GETThinkingCatalogAndPUTOmission(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, api)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"deepseek-v4.1-flash", "deepseek-v4.1-pro", "glm-4.6", "gpt-oss-120b", "deepseek-v4.1-flash-extra", "glm-4.6-extra", "gpt-oss-120b-extra"} {
		doc.Models = append(doc.Models, credentials.RouterModel{ID: id, ContextLimit: 100, OutputLimit: 10})
	}
	doc.Models[0].Thinking = "high"
	doc.Links[0].Thinking = map[string]string{doc.Models[0].ID: "follow"}
	put, _ := json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if w := c2APIRequest(h, "PUT", "/api/v3/config", string(put)); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	w := c2APIRequest(h, "GET", "/api/v3/config", "")
	var got struct {
		Models []struct {
			ID, Thinking string
			Levels       []string `json:"thinking_levels"`
			Known        bool     `json:"thinking_known"`
		}
		Links []credentials.RouterLink
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, m := range got.Models {
		want, known := []string{"follow", "off", "low", "high", "max"}, m.ID == "deepseek-v4.1-flash" || m.ID == "deepseek-v4.1-pro"
		if m.ID == "glm-4.6" {
			want, known = []string{"follow", "off", "on"}, true
		}
		if m.ID == "gpt-oss-120b" {
			want, known = []string{"follow", "low", "medium", "high"}, true
		}
		if !reflect.DeepEqual(m.Levels, want) || m.Known != known {
			t.Errorf("%s: levels %v known %v", m.ID, m.Levels, m.Known)
		}
	}
	if got.Models[0].Thinking != "high" || got.Links[0].Thinking[doc.Models[0].ID] != "follow" {
		t.Fatal("GET lost thinking")
	}
	doc.Models[0].Thinking, doc.Links[0].Thinking = "", nil
	put, _ = json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if w := c2APIRequest(h, "PUT", "/api/v3/config", string(put)); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil || saved.Models[0].Thinking != "" || len(saved.Links[0].Thinking) != 0 {
		t.Fatal("omitted thinking preserved", err)
	}
}

// TestC7ThinkingOfficialAliasMediumRoundTrip pins the projection side of the
// configured wire mapping: a public alias mapped to exact official gpt-5.4
// reports medium, and the control document carrying that level saves back.
func TestC7ThinkingOfficialAliasMediumRoundTrip(t *testing.T) {
	for _, tc := range []struct{ name, baseURL string }{
		{"canonical", "https://api.openai.com/v1"},
		{"canonical_equivalent", "https://API.OPENAI.COM:443/v1/"},
	} {
		t.Run(tc.name, func(t *testing.T) { testC7ThinkingOfficialAliasMediumRoundTrip(t, tc.baseURL) })
	}
}

func testC7ThinkingOfficialAliasMediumRoundTrip(t *testing.T, baseURL string) {
	t.Helper()
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, api)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200, Thinking: "medium"}}
	doc.Providers[0].BaseURL = baseURL
	doc.Providers[0].Protocol = protocol.OpenAIResponses
	doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "gpt-5.4"}}
	doc.Links = []credentials.RouterLink{{
		ID: "build", Models: []string{"large"}, Model: "large",
		Route: []routepolicy.Card{{Provider: doc.Providers[0].ID}}, Attempts: 1,
	}}
	putUpdate := func() *httptest.ResponseRecorder {
		t.Helper()
		put, err := json.Marshal(control.ConfigUpdate{
			RouterVersion: 6, BaseRevision: runtime.Load().Revision(),
			Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c2APIRequest(h, "PUT", "/api/v3/config", string(put))
	}
	if w := putUpdate(); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}

	w := c2APIRequest(h, "GET", "/api/v3/config", "")
	var got struct {
		Models []struct {
			ID       string
			Thinking string
			Levels   []string `json:"thinking_levels"`
			Known    bool     `json:"thinking_known"`
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(got.Models) != 1 || got.Models[0].Thinking != "medium" || got.Models[0].Known {
		t.Fatalf("models = %+v, want one unknown alias carrying medium", got.Models)
	}
	if !reflect.DeepEqual(got.Models[0].Levels, []string{"follow", "off", "on", "low", "medium", "high"}) {
		t.Fatalf("levels = %v, want exact official levels without unsupported max", got.Models[0].Levels)
	}

	// The projected document is accepted unchanged on the next save.
	if w := putUpdate(); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Models) != 1 || saved.Models[0].Thinking != "medium" {
		t.Fatalf("saved models = %+v, want medium", saved.Models)
	}
}

func TestC7ThinkingHTTPMatrix(t *testing.T) {
	for _, tc := range []struct{ id, level, normal, or string }{
		{"unknown", "follow", `{"thinking":{"overlay":true},"reasoning":{"overlay":true},"reasoning_effort":"overlay"}`, `{"thinking":{"overlay":true},"reasoning":{"overlay":true},"reasoning_effort":"overlay"}`},
		{"unknown", "off", `{"thinking":{"type":"disabled"}}`, `{"reasoning":{"effort":"none"}}`},
		{"deepseek-v4.1-flash", "low", `{"thinking":{"type":"enabled"},"reasoning_effort":"low"}`, `{"reasoning":{"effort":"low"}}`},
		{"deepseek-v4.1-pro", "high", `{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`, `{"reasoning":{"effort":"high"}}`},
		{"unknown", "max", `{"thinking":{"type":"enabled"},"reasoning_effort":"max"}`, `{"reasoning":{"effort":"max"}}`},
		{"glm-4.6", "off", `{"thinking":{"type":"disabled"}}`, `{"reasoning":{"effort":"none"}}`},
		{"glm-4.6", "on", `{"thinking":{"type":"enabled"}}`, `{"reasoning":{"enabled":true}}`},
		{"gpt-oss-120b", "low", `{"reasoning_effort":"low"}`, `{"reasoning":{"effort":"low"}}`},
		{"gpt-oss-120b", "medium", `{"reasoning_effort":"medium"}`, `{"reasoning":{"effort":"medium"}}`},
		{"gpt-oss-120b", "high", `{"reasoning_effort":"high"}`, `{"reasoning":{"effort":"high"}}`},
	} {
		for _, preset := range []string{"custom", "openrouter"} {
			t.Run(tc.id+"/"+tc.level+"/"+preset, func(t *testing.T) {
				var received []byte
				templates := catalog.Builtins()
				for i := range templates {
					templates[i].BaseURL = "http://127.0.0.1:12345/v1"
				}
				cfg, err := config.ParseLoaded([]byte(c1Server))
				if err != nil {
					t.Fatal(err)
				}
				d, runtime, _, path, _ := c2MutationCompositionFull(t, func(h *seams) {
					h.compileCandidate = func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
						return compileRouterDocument(cfg, h.routerPath, templates, doc, revision)
					}
					h.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host != "127.0.0.1:12345" {
							t.Fatal("non-fake upstream URL reached intercepted transport")
						}
						received, _ = io.ReadAll(r.Body)
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(hotOK))}, nil
					})
				})
				doc, err := credentials.ReadRouter(path)
				if err != nil {
					t.Fatal(err)
				}
				doc.Models = []credentials.RouterModel{{ID: tc.id, ContextLimit: 1000, OutputLimit: 100, Thinking: tc.level}}
				doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: tc.id, Upstream: "fake-wire"}}
				if preset == "openrouter" {
					doc.Providers[0].Preset, doc.Providers[0].BaseURL = &preset, ""
				}
				doc.Links[0].Models, doc.Links[0].Model = []string{tc.id}, tc.id
				if tc.level == "follow" {
					doc.Models[0].Thinking = "high"
					doc.Links[0].Thinking = map[string]string{tc.id: "follow"}
				}
				doc.Links[0].Body = map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"overlay"`), "thinking": json.RawMessage(`{"overlay":true}`), "reasoning": json.RawMessage(`{"overlay":true}`)}
				api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
				if _, err := api.Put(context.Background(), control.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				if err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build"}, http.Header{"X-Session-Id": {"C7_FAKE"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"inbound"}`)); err != nil || w.Code != 200 {
					t.Fatal(err, w.Code)
				}
				var got, want map[string]json.RawMessage
				_ = json.Unmarshal(received, &got)
				expected := tc.normal
				if preset == "openrouter" {
					expected = tc.or
				}
				_ = json.Unmarshal([]byte(expected), &want)
				for _, key := range []string{"thinking", "reasoning", "reasoning_effort"} {
					if !reflect.DeepEqual(got[key], want[key]) {
						t.Errorf("upstream %s=%s want %s", key, got[key], want[key])
					}
				}
				if tc.level == "follow" && string(received) != `{"messages":[{"role":"user","content":"x"}],"model":"fake-wire","reasoning":{"overlay":true},"reasoning_effort":"overlay","thinking":{"overlay":true}}` {
					t.Fatal("follow changed outbound bytes", string(received))
				}
			})
		}
	}
}
