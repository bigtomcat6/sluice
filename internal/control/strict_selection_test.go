package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/strictselection"
)

const strictTestHost = "127.0.0.1:8788"
const strictTestToken = "control-token"

type strictTestFreezer struct{}

func (strictTestFreezer) Freeze(_ context.Context, endpoint, provider string) (strictselection.Frozen, error) {
	return strictselection.Frozen{
		EndpointID: endpoint, ProviderID: provider, PublicModel: endpoint, ConfigRevision: strings.Repeat("c", 64),
		Route:      configured.Route{EndpointID: endpoint, ProviderID: provider, ModelID: endpoint, UpstreamModel: provider + "-wire", API: "openai-compatible", BaseURL: "https://" + provider + ".invalid/v1"},
		Credential: "synthetic-credential",
	}, nil
}

func TestStrictBindingTargetMismatchMapsConflict(t *testing.T) {
	h := &strictSelectionHandler{}
	rec := httptest.NewRecorder()
	h.writeStrictAuthorityError(rec, &strictselection.Error{Code: strictselection.CodeBindingTargetMismatch})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), strictselection.CodeBindingTargetMismatch) {
		t.Fatalf("target mismatch = %d %s", rec.Code, rec.Body.String())
	}
}

func strictView(t *testing.T) *configured.View {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: strictTestHost, DefaultLimit: configured.Limit{Context: 1000, Output: 100},
		Providers: []configured.ProviderSpec{
			{ID: "account-a", Name: "A", API: "openai-compatible", BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "A"}, Models: map[string]configured.ModelSpec{"chat": {WireModel: "a", Limit: configured.Limit{Context: 1000, Output: 100}}}},
			{ID: "account-b", Name: "B", API: "openai-compatible", BaseURL: "https://b.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "B"}, Models: map[string]configured.ModelSpec{"chat": {WireModel: "b", Limit: configured.Limit{Context: 1000, Output: 100}}}},
		},
		Endpoints: []configured.EndpointSpec{{ID: "chat", Model: "chat", Models: []string{"chat"}, Providers: []string{"account-a", "account-b"}, Upstreams: []configured.Upstream{{Provider: "account-a", Model: "chat"}, {Provider: "account-b", Model: "chat"}}, Default: "account-a"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func strictHandler(t *testing.T) (http.Handler, *strictselection.Authority) {
	t.Helper()
	view := strictView(t)
	authority := strictselection.NewAuthority()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	return WithStrictSelection(next, &StrictSelectionAPI{Authority: authority, View: func() *configured.View { return view }, HostPort: strictTestHost, ControlToken: strictTestToken, Freezer: strictTestFreezer{}}), authority
}

func strictRequest(method, path, token, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = strictTestHost
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func strictPair(t *testing.T, h http.Handler) strictselection.ScopeRevision {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes", strictTestToken, `{"instance_id":"opencode-1","location":"/workspace"}`))
	if w.Code != 200 {
		t.Fatalf("pair status=%d body=%s", w.Code, w.Body.String())
	}
	var pair strictselection.ScopeRevision
	if err := json.Unmarshal(w.Body.Bytes(), &pair); err != nil {
		t.Fatal(err)
	}
	if len(pair.Capability) != 43 || len(pair.Scope.ID) != 32 {
		t.Fatalf("unexpected pair: %+v", pair)
	}
	return pair
}

func strictPlugin(h http.Handler, capability, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Host = strictTestHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(scopeCapabilityHeader, capability)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestStrictControlScopeSelectionAndPluginClaim(t *testing.T) {
	h, _ := strictHandler(t)
	pair := strictPair(t, h)
	// The trusted list must not expose the capability.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("GET", "/api/v3/opencode/scopes", strictTestToken, ""))
	if w.Code != 200 || strings.Contains(w.Body.String(), pair.Capability) {
		t.Fatalf("scope list leaked or failed: %d %s", w.Code, w.Body.String())
	}
	// A stale selection revision is rejected.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes/"+pair.Scope.ID+"/selection", strictTestToken, `{"selection_revision":1,"endpoint":"chat","provider":"account-a","model":"chat"}`))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "selection_conflict") {
		t.Fatalf("stale selection status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes/"+pair.Scope.ID+"/selection", strictTestToken, `{"selection_revision":0,"endpoint":"chat","provider":"account-a","model":"chat"}`))
	if w.Code != 200 {
		t.Fatalf("selection status=%d body=%s", w.Code, w.Body.String())
	}
	claim := strictPlugin(h, pair.Capability, "/api/v3/opencode/plugin/claims", `{"session":"session-1","human_root":"prompt-1","endpoint":"chat","model":"chat"}`)
	if claim.Code != 200 {
		t.Fatalf("claim status=%d body=%s", claim.Code, claim.Body.String())
	}
	var result strictselection.ClaimResult
	if err := json.Unmarshal(claim.Body.Bytes(), &result); err != nil || result.Provider != "account-a" || result.Handle == "" {
		t.Fatalf("claim = %+v %v", result, err)
	}
	if strings.Contains(claim.Body.String(), "synthetic-credential") {
		t.Fatal("claim leaked a credential")
	}
	repeat := strictPlugin(h, pair.Capability, "/api/v3/opencode/plugin/claims", `{"session":"session-1","human_root":"prompt-1","endpoint":"chat","model":"chat"}`)
	if repeat.Code != 200 || !strings.Contains(repeat.Body.String(), result.Handle) {
		t.Fatalf("repeat claim = %d %s", repeat.Code, repeat.Body.String())
	}
	// Capability tampering and scope isolation fail closed.
	bad := strictPlugin(h, "tampered-capability", "/api/v3/opencode/plugin/claims", `{"session":"s","human_root":"p","endpoint":"chat","model":"chat"}`)
	if bad.Code != 401 {
		t.Fatalf("tampered capability status=%d", bad.Code)
	}
	other := strictPair(t, h)
	if w := strictPlugin(h, other.Capability, "/api/v3/opencode/plugin/release", `{"handle":"`+result.Handle+`"}`); w.Code != 409 {
		t.Fatalf("cross-scope release status=%d body=%s", w.Code, w.Body.String())
	}
	// Revocation invalidates both capability and handle.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("DELETE", "/api/v3/opencode/scopes/"+pair.Scope.ID, strictTestToken, ""))
	if w.Code != 200 {
		t.Fatalf("revoke status=%d body=%s", w.Code, w.Body.String())
	}
	if w := strictPlugin(h, pair.Capability, "/api/v3/opencode/plugin/claims", `{"session":"s","human_root":"p","endpoint":"chat","model":"chat"}`); w.Code != 401 {
		t.Fatalf("revoked capability status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestStrictControlRejectsUntrustedAndMalformed(t *testing.T) {
	h, _ := strictHandler(t)
	// No control token.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("GET", "/api/v3/opencode/scopes", "", ""))
	if w.Code != 401 {
		t.Fatalf("unauthenticated status=%d", w.Code)
	}
	// Foreign Host.
	req := strictRequest("GET", "/api/v3/opencode/scopes", strictTestToken, "")
	req.Host = "example.invalid"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("foreign host status=%d", w.Code)
	}
	// Unknown field and duplicate key.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes", strictTestToken, `{"instance_id":"i","location":"l","secret":"x"}`))
	if w.Code != 400 {
		t.Fatalf("unknown field status=%d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes", strictTestToken, `{"instance_id":"i","instance_id":"j","location":"l"}`))
	if w.Code != 400 {
		t.Fatalf("duplicate field status=%d", w.Code)
	}
	// Ordinary control paths are delegated unchanged.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("GET", "/api/v3/snapshot", strictTestToken, ""))
	if w.Code != http.StatusTeapot {
		t.Fatalf("delegation status=%d", w.Code)
	}
	// A trusted unknown scope is a 404, not a capability failure.
	for _, request := range []*http.Request{
		strictRequest("GET", "/api/v3/opencode/scopes/"+strings.Repeat("f", 32), strictTestToken, ""),
		strictRequest("POST", "/api/v3/opencode/scopes/"+strings.Repeat("f", 32)+"/selection", strictTestToken, `{"selection_revision":0,"endpoint":"chat","provider":"account-a","model":"chat"}`),
		strictRequest("DELETE", "/api/v3/opencode/scopes/"+strings.Repeat("f", 32), strictTestToken, ""),
	} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, request)
		if w.Code != http.StatusNotFound {
			t.Fatalf("unknown scope %s status=%d body=%s", request.Method, w.Code, w.Body.String())
		}
	}
}

func TestStrictCatalogAndSelectionReads(t *testing.T) {
	h, _ := strictHandler(t)
	pair := strictPair(t, h)
	catalog := `{"entries":[{"id":"api:sluice/chat","label":"Router chat","kind":"api","capabilities":["chat","tools"],"status":"available"},{"id":"subscription:unsupported","label":"订阅账号","kind":"subscription","capabilities":[],"status":"unsupported","reason":"runtime connection binding is not per-turn"}]}`
	if w := strictPlugin(h, pair.Capability, "/api/v3/opencode/plugin/catalog", catalog); w.Code != 200 {
		t.Fatalf("catalog status=%d body=%s", w.Code, w.Body.String())
	}
	req := httptest.NewRequest("GET", "/api/v3/opencode/plugin/selection", nil)
	req.Host = strictTestHost
	req.Header.Set(scopeCapabilityHeader, pair.Capability)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 409 { // no selection yet is explicit, not a fabricated empty choice
		t.Fatalf("selection read status=%d body=%s", w.Code, w.Body.String())
	}
	// Publish catalog does not authorize a selection write.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, strictRequest("POST", "/api/v3/opencode/scopes/"+pair.Scope.ID+"/selection", strictTestToken, `{"selection_revision":0,"endpoint":"chat","provider":"account-a","model":"chat"}`))
	if w.Code != 200 {
		t.Fatalf("selection status=%d", w.Code)
	}
	req = httptest.NewRequest("GET", "/api/v3/opencode/plugin/selection", nil)
	req.Host = strictTestHost
	req.Header.Set(scopeCapabilityHeader, pair.Capability)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("account-a")) || bytes.Contains(w.Body.Bytes(), []byte("synthetic-credential")) {
		t.Fatalf("selection read = %d %s", w.Code, w.Body.String())
	}
}
