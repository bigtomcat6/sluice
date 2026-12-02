package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func c2APIRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer fake-control")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestC2GETKeyHintDoesNotRetainPrivateKeyBackingMemory(t *testing.T) {
	key := strings.Repeat("C2_PRIVATE_KEY_", 100) + "LAST"
	auth := publicConfigAuth(credentials.RouterAuth{Type: "api", Key: key})
	if auth.KeyHint != "LAST" || !auth.HasKey {
		t.Fatal("wrong key hint")
	}
	// No unsafe mutation: only compare the string storage addresses. A suffix
	// view would keep the entire saved-key allocation alive in the public DTO.
	if unsafe.StringData(auth.KeyHint) == unsafe.StringData(key[len(key)-4:]) {
		t.Fatal("public hint retains the saved key's backing allocation")
	}
}

func TestC2GETKeyHintPrivacyBoundaries(t *testing.T) {
	for _, tc := range []struct{ key, hint string }{
		{"Q", ""}, {"QXYZ", ""}, {"Q123456WXYZ", ""},
		{"Q1234567WXYZ", "WXYZ"}, {strings.Repeat("Q_PRIVATE_", 80) + "WXYZ", "WXYZ"},
	} {
		t.Run(fmt.Sprint(len(tc.key)), func(t *testing.T) {
			d, runtime, _, path, p := c2MutationCompositionFull(t)
			doc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			doc.Providers[0].Auth.Key = tc.key
			if _, err := credentials.WriteRouter(path, doc); err != nil {
				t.Fatal(err)
			}
			api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
			public, err := api.Get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			auth := public.Providers[0].Auth
			if !auth.HasKey || auth.KeyHint != tc.hint {
				t.Errorf("hint policy violated for length %d", len(tc.key))
			}
			// Exercise the helper with the actual source allocation as well as GET.
			hint := publicConfigAuth(doc.Providers[0].Auth).KeyHint
			if hint != "" && unsafe.StringData(hint) == unsafe.StringData(tc.key[len(tc.key)-len(hint):]) {
				t.Error("public hint retains private backing memory")
			}
			h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, api)
			w := c2APIRequest(h, "GET", "/api/v3/config", "")
			if w.Code != 200 || strings.Contains(w.Body.String(), tc.key) || strings.Contains(w.Body.String(), `"key":`) {
				t.Error("GET leaked a saved key or failed")
			}
		})
	}
}

func TestC2HTTPModelContinuationExpiryInjectedClock(t *testing.T) {
	for _, tc := range []struct {
		name            string
		ttl             int
		delta           time.Duration
		decision, model string
	}{
		{"equal", 1, time.Second, "turn_continuation", "large"},
		{"one_ms_over", 1, time.Second + time.Millisecond, "cache_expired", "small"},
		{"zero", 0, 0, "cache_expired", "small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
			d, runtime, _, path, p := c2MutationCompositionFull(t, func(h *seams) {
				h.now = func() time.Time { return now }
				h.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(hotOK))}, nil
				})
			})
			h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate))
			doc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			doc.Providers[0].CacheTTLSeconds = &tc.ttl
			raw, _ := json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			if w := c2APIRequest(h, "PUT", "/api/v3/config", string(raw)); w.Code != 200 {
				t.Fatal("TTL update", w.Code, w.Body.String())
			}
			dispatch := func(body string) {
				t.Helper()
				if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{EndpointID: "build"}, http.Header{"X-Session-Id": {"C2_FAKE_SESSION"}}, json.RawMessage(body)); err != nil {
					t.Fatal(err)
				}
			}
			dispatch(`{"model":"build","messages":[{"role":"user","content":"x"}]}`)
			if w := c2APIRequest(h, "POST", "/api/v3/endpoints/build/model", `{"model":"small"}`); w.Code != 200 {
				t.Fatal(w.Code)
			}
			now = now.Add(tc.delta)
			dispatch(`{"model":"build","messages":[{"role":"assistant","content":"x"}]}`)
			p.generate(context.Background())
			s, err := p.Latest(context.Background())
			if err != nil || s.DataState != "ready" || len(s.RecentRequests) != 2 {
				t.Fatal("snapshot", err)
			}
			found := false
			for _, r := range s.RecentRequests {
				if r.Turn == "continuation" {
					found = true
					if r.Decision != tc.decision || r.Model != tc.model {
						t.Fatal("wrong expiry decision", r.Decision, r.Model)
					}
				}
			}
			if !found {
				t.Fatal("missing continuation")
			}
		})
	}
}

func TestConfigGetExposesOpenKodoPresetDefaults(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate)
	doc, err := api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, preset := range doc.Presets {
		if preset.ID != "openkodo" {
			continue
		}
		if preset.Name != "OpenKodo" || preset.BaseURL != "https://api.openkodo.dev/v1" || preset.Verified {
			t.Fatalf("openkodo preset = %+v, want the docs-only OpenAI Chat identity", preset)
		}
		if len(preset.Models) != 1 || preset.Models[0].ID != catalog.PublicModel ||
			preset.Models[0].Upstream != "deepseek-v4.1-flash-1017" ||
			preset.Models[0].ContextLimit != 1_000_000 || preset.Models[0].OutputLimit != 65_536 {
			t.Fatalf("openkodo models = %+v, want the documented model and limits", preset.Models)
		}
		return
	}
	t.Fatal("openkodo preset missing from configuration GET")
}

func TestC2HTTPConfigRedactionConflictModelAndKeep(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", switchForControl(d.router), api)
	get := c2APIRequest(h, "GET", "/api/v3/config", "")
	if get.Code != 200 {
		t.Fatal("GET", get.Code, get.Body.String())
	}
	var doc control.ConfigDocument
	if json.Unmarshal(get.Body.Bytes(), &doc) != nil || doc.Revision != runtime.Load().Revision() || len(doc.Presets) != len(catalog.Builtins()) || doc.Providers[0].Auth.Type != "api" || !doc.Providers[0].Auth.HasKey || doc.Providers[0].Auth.KeyHint != "CRET" {
		t.Fatal("redacted document shape", get.Body.String())
	}
	if strings.Contains(get.Body.String(), "C1_FAKE_SECRET") || strings.Contains(get.Body.String(), `"key":`) || strings.Contains(get.Body.String(), "retired") {
		t.Fatal("private field leaked")
	}
	for i := range doc.Providers {
		doc.Providers[i].Auth = control.ConfigAuth{}
	}
	private, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	private.Providers[0].Auth = credentials.RouterAuth{Type: "keep"}
	putBody := func(base string) string {
		b, _ := json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: base, Models: private.Models, Providers: private.Providers, Links: private.Links})
		return string(b)
	}
	old := doc.Revision
	model := c2APIRequest(h, "POST", "/api/v3/endpoints/build/model", `{"model":"small"}`)
	if model.Code != 200 {
		t.Fatal("model", model.Code, model.Body.String())
	}
	var switched control.ModelResult
	_ = json.Unmarshal(model.Body.Bytes(), &switched)
	if switched.PreviousModel != "large" || switched.Model != "small" || switched.Provider == nil || *switched.Provider != "fake" || switched.Revision == nil || *switched.Revision == old {
		t.Fatal("model result", model.Body.String())
	}
	s, err := p.Latest(context.Background())
	if err != nil || s.Endpoints[0].Model != "small" || s.ConfigRevision != *switched.Revision {
		t.Fatal("success preceded snapshot refresh", err)
	}
	before, _ := os.ReadFile(path)
	selection, _ := d.router.CurrentSelection("build")
	conflict := c2APIRequest(h, "PUT", "/api/v3/config", putBody(old))
	after, _ := os.ReadFile(path)
	nextSelection, _ := d.router.CurrentSelection("build")
	if conflict.Code != 409 || string(before) != string(after) || selection != nextSelection || strings.Contains(conflict.Body.String(), "SECRET") {
		t.Fatal("conflict mutated or leaked", conflict.Code, conflict.Body.String())
	}
	put := c2APIRequest(h, "PUT", "/api/v3/config", putBody(runtime.Load().Revision()))
	if put.Code != 200 {
		t.Fatal("keep", put.Code, put.Body.String())
	}
	saved, _ := credentials.ReadRouter(path)
	if saved.Providers[0].Auth.Key != "C1_FAKE_SECRET" {
		t.Fatal("keep changed key")
	}
	private.Providers[0].ID = "new"
	private.Links[0].Route = []routepolicy.Card{{Provider: "new"}}
	bad := c2APIRequest(h, "PUT", "/api/v3/config", putBody(runtime.Load().Revision()))
	if bad.Code != 400 || !strings.Contains(bad.Body.String(), "providers[0].auth") || strings.Contains(bad.Body.String(), "C1_FAKE_SECRET") {
		t.Fatal("new keep not safely rejected", bad.Code, bad.Body.String())
	}
}
