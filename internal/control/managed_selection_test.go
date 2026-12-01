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
	"sluice/internal/managedselection"
)

const managedTestToken = "control-token"

type managedTestFreezer struct {
	frozen managedselection.Frozen
	err    error
}

func (f managedTestFreezer) Freeze(_ context.Context, target managedselection.Target) (managedselection.Frozen, error) {
	if f.err != nil {
		return managedselection.Frozen{}, f.err
	}
	frozen := f.frozen
	frozen.Target = target
	if frozen.ConfigRevision == "" {
		frozen.ConfigRevision = target.ConfigRevision
	}
	frozen.DataPath = "/v1/responses"
	return frozen, nil
}

func managedHandler(t *testing.T, authority *managedselection.Authority) http.Handler {
	t.Helper()
	api := &ManagedSelectionAPI{
		Authority: authority, View: func() *configured.View { return nil },
		Freezer: managedTestFreezer{}, HostPort: "127.0.0.1:8788", ControlToken: managedTestToken,
		DataEndpoint: "http://127.0.0.1:8787",
	}
	return WithManagedSelection(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), api)
}

func managedRequest(method, path string, body any, control bool, capability string) *http.Request {
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = "127.0.0.1:8788"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if control {
		req.Header.Set("Authorization", "Bearer "+managedTestToken)
	} else if capability != "" {
		req.Header.Set("Authorization", "Bearer "+capability)
	}
	return req
}

func serveManaged(t *testing.T, handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func decodeManaged[T any](t *testing.T, recorder *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %T: %v body=%s", value, err, recorder.Body.String())
	}
	return value
}

func TestManagedSelectionMountDelegatesOutsideNamespace(t *testing.T) {
	handler := managedHandler(t, managedselection.NewAuthority())
	recorder := serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode/scopes", nil, false, ""))
	if recorder.Code != http.StatusTeapot {
		t.Fatalf("delegated status = %d", recorder.Code)
	}
	recorder = serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes", nil, false, ""))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("missing control token = %d", recorder.Code)
	}
	recorder = serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes", nil, true, ""))
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d %s", recorder.Code, recorder.Body.String())
	}
	list := decodeManaged[managedselection.ScopeList](t, recorder)
	if list.Scopes == nil || len(list.Scopes) != 0 {
		t.Fatalf("empty list must be an array: %s", recorder.Body.String())
	}
}

func TestManagedSelectionPairCatalogClaimPermitRelease(t *testing.T) {
	authority := managedselection.NewAuthority()
	handler := managedHandler(t, authority)

	pair := decodeManaged[managedselection.PairResult](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes", map[string]string{
			"instance_id": "opencode-1", "location": "/workspace/project", "epoch": "1",
		}, true, "")))
	if pair.Capability == "" || pair.Scope.ScopeID == "" {
		t.Fatalf("pair = %+v", pair)
	}
	if pair.Scope.Catalog == nil || len(pair.Scope.Catalog) != 0 {
		t.Fatalf("pair catalog must be an empty array: %+v", pair.Scope.Catalog)
	}

	// The plugin capability never authenticates a control read.
	recorder := serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes", nil, false, pair.Capability))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("capability on control route = %d", recorder.Code)
	}
	// The control token never authenticates a plugin route.
	recorder = serveManaged(t, handler, managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/catalog", map[string]any{
		"epoch": "1", "catalog_revision": "0", "catalog": []any{},
	}, false, managedTestToken))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("control token on plugin route = %d", recorder.Code)
	}

	catalog := []managedselection.Catalog{{
		ConnectionRef: "conn_opaque", Label: "ChatGPT", Method: managedselection.MethodBrowser,
		Status: managedselection.CatalogStatusAvailable,
		Models: []managedselection.Model{{ID: "gpt-5.6-luna", Capabilities: []string{"chat"}}},
	}}
	published := decodeManaged[managedselection.CatalogPublishResult](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/catalog", map[string]any{
			"epoch": "1", "catalog_revision": "0", "catalog": catalog,
		}, false, pair.Capability)))
	if published.CatalogRevision != "1" {
		t.Fatalf("catalog revision = %q", published.CatalogRevision)
	}

	selection := decodeManaged[managedselection.ScopeProjection](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes/"+pair.Scope.ScopeID+"/selection", map[string]any{
			"selection_revision": "0",
			"target":             map[string]any{"kind": "subscription", "connection_ref": "conn_opaque", "model": "gpt-5.6-luna"},
		}, true, "")))
	if selection.Pending == nil || selection.Pending.Target.Kind != managedselection.TargetSubscription {
		t.Fatalf("selection = %+v", selection)
	}
	if len(selection.Catalog) != 1 || selection.Catalog[0].ConnectionRef != "conn_opaque" {
		t.Fatalf("selection catalog = %+v", selection.Catalog)
	}

	claim := decodeManaged[managedselection.ClaimResponse](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/claims", map[string]any{
			"selection_revision": "1", "session": "session", "affinity": "affinity", "human_root": "root",
		}, false, pair.Capability)))
	if claim.Kind != managedselection.KindSubscriptionLease || claim.Target.Kind != managedselection.TargetSubscription {
		t.Fatalf("claim = %+v", claim)
	}

	state := decodeManaged[managedselection.ScopeProjection](t, serveManaged(t, handler,
		managedRequest(http.MethodGet, "/api/v3/opencode-managed/plugin/state", nil, false, pair.Capability)))
	if state.ScopeID != pair.Scope.ScopeID || len(state.Catalog) != 1 || state.Pending == nil || state.Current == nil || state.Current.BindingID != claim.BindingID {
		t.Fatalf("plugin state = %+v", state)
	}
	rawState := serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode-managed/plugin/state", nil, false, pair.Capability)).Body.String()
	if strings.Contains(rawState, pair.Capability) || strings.Contains(rawState, "receipt") || strings.Contains(rawState, "capability") {
		t.Fatalf("plugin state leaked a secret: %s", rawState)
	}
	// A scope_id is never a plugin selector.
	recorder = serveManaged(t, handler, managedRequest(http.MethodGet, "/api/v3/opencode-managed/plugin/state/"+pair.Scope.ScopeID, nil, false, pair.Capability))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("plugin state with scope path = %d", recorder.Code)
	}

	permit := decodeManaged[managedselection.SendPermitResponse](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/send-permits", map[string]string{
			"binding_id": claim.BindingID, "request_id": "request-1",
		}, false, pair.Capability)))
	if permit.Kind != managedselection.KindSubscriptionLease || permit.PermissionValidUntil == "" || permit.Receipt != "" {
		t.Fatalf("permit = %+v", permit)
	}

	released := decodeManaged[managedselection.ReleaseResult](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/release", map[string]string{
			"binding_id": claim.BindingID, "reason": "completed",
		}, false, pair.Capability)))
	if !released.Released {
		t.Fatalf("release = %+v", released)
	}
	recorder = serveManaged(t, handler, managedRequest(http.MethodPost, "/api/v3/opencode-managed/plugin/release", map[string]string{
		"binding_id": claim.BindingID, "reason": "completed",
	}, false, pair.Capability))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("second release = %d %s", recorder.Code, recorder.Body.String())
	}

	scope := decodeManaged[managedselection.ScopeProjection](t, serveManaged(t, handler,
		managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes/"+pair.Scope.ScopeID, nil, true, "")))
	if scope.Current != nil {
		t.Fatalf("released binding is still current: %+v", scope.Current)
	}
}

func TestManagedSelectionStrictBodyAndPathRejection(t *testing.T) {
	authority := managedselection.NewAuthority()
	handler := managedHandler(t, authority)
	pair := decodeManaged[managedselection.PairResult](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes", map[string]string{
			"instance_id": "opencode-1", "location": "/workspace/project", "epoch": "1",
		}, true, "")))

	for name, req := range map[string]*http.Request{
		"unknown field": managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes", map[string]string{
			"instance_id": "i", "location": "/l", "epoch": "2", "token": "secret",
		}, true, ""),
		"query":             managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes?x=1", nil, true, ""),
		"encoded":           managedRequest(http.MethodGet, "/api/v3/opencode-managed/scopes%2F"+pair.Scope.ScopeID, nil, true, ""),
		"non-canonical rev": managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes/"+pair.Scope.ScopeID+"/selection", map[string]any{"selection_revision": "01", "target": map[string]any{"kind": "subscription", "connection_ref": "conn", "model": "chat"}}, true, ""),
	} {
		recorder := serveManaged(t, handler, req)
		if recorder.Code != http.StatusBadRequest && recorder.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d body=%s", name, recorder.Code, recorder.Body.String())
		}
		var body ManagedErrorResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Errorf("%s: error body: %v", name, err)
			continue
		}
		if body.Error.Code == "" || body.Error.Message == "" {
			t.Errorf("%s: empty error body: %s", name, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "secret") {
			t.Errorf("%s: error body echoed input", name)
		}
	}

	// Duplicate keys are rejected before decoding.
	req := httptest.NewRequest(http.MethodPost, "/api/v3/opencode-managed/scopes", strings.NewReader(`{"instance_id":"i","instance_id":"j","location":"/l","epoch":"2"}`))
	req.Host = "127.0.0.1:8788"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+managedTestToken)
	recorder := serveManaged(t, handler, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("duplicate key = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestManagedSelectionAPITargetRequiresPublishedView(t *testing.T) {
	authority := managedselection.NewAuthority()
	handler := managedHandler(t, authority)
	pair := decodeManaged[managedselection.PairResult](t, serveManaged(t, handler,
		managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes", map[string]string{
			"instance_id": "opencode-1", "location": "/workspace/project", "epoch": "1",
		}, true, "")))
	recorder := serveManaged(t, handler, managedRequest(http.MethodPost, "/api/v3/opencode-managed/scopes/"+pair.Scope.ScopeID+"/selection", map[string]any{
		"selection_revision": "0",
		"target": map[string]any{
			"kind": "api", "endpoint": "chat", "provider": "sluice", "model": "chat",
			"config_revision": strings.Repeat("a", 64),
		},
	}, true, ""))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("api target without view = %d %s", recorder.Code, recorder.Body.String())
	}
}
