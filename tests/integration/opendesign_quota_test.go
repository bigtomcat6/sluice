package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/opendesign"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	integrationOpenDesignBase    = "https://amr-link.open-design.ai/v1"
	integrationOpenDesignControl = "CONTROL-KEY-INTEGRATION"
	integrationOpenDesignSecret  = "DEVICE-SECRET-INTEGRATION"
	integrationOpenDesignKey     = "INFERENCE-KEY-INTEGRATION"
)

// openDesignWire is a synthetic OpenDesign control plane. It is installed in
// front of the fixture transport so the running Core's own client reaches it;
// every other destination is delegated unchanged.
type openDesignWire struct {
	delegate http.RoundTripper
	mu       sync.Mutex
	requests []string
	approved bool
	// Immutable offline validation failures, configured before Core startup.
	tokenFailure     string
	workspaceFailure string
}

func (w *openDesignWire) setApproved(approved bool) {
	w.mu.Lock()
	w.approved = approved
	w.mu.Unlock()
}

func (w *openDesignWire) paths() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.requests...)
}

func (w *openDesignWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "amr-api.open-design.ai" {
		return w.delegate.RoundTrip(r)
	}
	if r.URL.Scheme != "https" || r.URL.RawQuery != "" || r.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("invalid OpenDesign control request")
	}
	w.mu.Lock()
	w.requests = append(w.requests, r.Method+" "+r.URL.Path)
	approved := w.approved
	w.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations":
		return openDesignResponse(201, `{"deviceId":"device-integration","deviceSecret":"`+integrationOpenDesignSecret+`","userCode":"INTG-CODE","activationUrl":"https://open-design.ai/cloud/cli/activate?deviceId=device-integration&userCode=INTG-CODE","pollIntervalSeconds":2,"expiresAt":"`+time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339)+`"}`, r), nil
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations/device-integration/token":
		if w.tokenFailure != "" {
			return openDesignResponse(200, w.tokenFailure, r), nil
		}
		if !approved {
			return openDesignResponse(200, `{"status":"pending"}`, r), nil
		}
		return openDesignResponse(200, `{"status":"approved","controlKey":"`+integrationOpenDesignControl+`"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/current":
		if w.workspaceFailure != "" {
			return openDesignResponse(200, w.workspaceFailure, r), nil
		}
		if r.Header.Get("Authorization") != "Bearer "+integrationOpenDesignControl {
			return openDesignResponse(401, `{"error":"unauthorized"}`, r), nil
		}
		return openDesignResponse(200, `{"activeWorkspaceId":"ws-int","workspaceId":"ws-int","workspaceMemberId":"member-int","workspaceName":"Integration team","userId":"user-int","appUserId":"app-user-int","user":{"id":"nested-user-int","appUserId":"nested-app-user-int"},"name":"Grace Hopper"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/ws-int/billing/preflight":
		if r.Header.Get("x-vela-workspace-id") != "ws-int" {
			return openDesignResponse(400, `{}`, r), nil
		}
		return openDesignResponse(200, `{"schemaVersion":1,"workspaceId":"ws-int","workspaceMemberId":"member-int","generatedAt":"2026-10-27T10:00:00Z","balanceUsd":"2.50","funding":"coding_plan","codingPlan":{"workspaceId":"ws-int","generatedAt":"2026-10-27T10:00:00Z","eligible":true,"tier":"pro","windows":[{"policyId":"five-hour","durationSeconds":18000,"resetMode":"rolling","usedCredits":"9007199254740993","limitCredits":"10000000000000000","remainingCredits":"9990999999999999","resetsAt":"2026-10-27T15:00:00Z"},{"policyId":"weekly","durationSeconds":604800,"resetMode":"weekly","usedCredits":"10","limitCredits":"100","remainingCredits":"90","resetsAt":"2026-11-03T00:00:00Z"}]}}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/ws-int/wallet/balance":
		return openDesignResponse(200, `{"workspaceId":"ws-int","workspaceMemberId":"member-int","balanceUsd":"0.00000001","billingScopeVersion":2,"updatedAt":"2026-10-27T10:00:00Z"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/billing/summary":
		return openDesignResponse(200, `{"membershipTier":"pro","subscriptionStatus":"active","availableActions":[]}`, r), nil
	}
	return nil, fmt.Errorf("undeclared OpenDesign request")
}

func openDesignResponse(status int, body string, r *http.Request) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// installOpenDesignWire routes the running Core's fixed OpenDesign origin to the
// synthetic control plane before the Core composes its client.
func installOpenDesignWire(t *testing.T, f *configuredCoreFixture) *openDesignWire {
	t.Helper()
	wire := &openDesignWire{delegate: http.DefaultTransport}
	http.DefaultTransport = wire
	t.Cleanup(func() { http.DefaultTransport = wire.delegate })
	return wire
}

// quotaAuthHTTP performs one control request with the fixture token.
func quotaAuthHTTP(t *testing.T, f *configuredCoreFixture, method, path, body string) (int, []byte) {
	t.Helper()
	status, raw, err := c2HTTP(f, method, path, []byte(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, raw
}

func decodeQuotaAuth(t *testing.T, status int, raw []byte) opendesign.AuthState {
	t.Helper()
	if status != 200 {
		t.Fatalf("quota-auth status=%d body=%s", status, raw)
	}
	var state opendesign.AuthState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("quota-auth body=%s err=%v", raw, err)
	}
	// The public contract declares warnings as an array; a successful removal
	// without warnings must not be delivered as null.
	if state.Warnings == nil || !strings.Contains(string(raw), `"warnings":[]`) {
		t.Fatalf("quota-auth warnings missing array: %s", raw)
	}
	for _, secret := range []string{integrationOpenDesignControl, integrationOpenDesignSecret, integrationOpenDesignKey, "user-int", "app-user-int", "nested-user-int", "nested-app-user-int", "ws-int", "member-int", "Grace"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("quota-auth leaked %q: %s", secret, raw)
		}
	}
	return state
}

// TestOpenDesignQuotaIntegration drives the real Core through device
// authorization, confirmation, scoped quota/wallet, restart and local removal.
// The inference document and its credential are never modified.
func TestOpenDesignQuotaIntegration(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	wire := installOpenDesignWire(t, f)
	t.Setenv("OPEN_DESIGN_TEST_KEY", integrationOpenDesignKey)
	_, stop := startConfiguredCore(t, f)

	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers = append(doc.Providers, credentials.RouterProvider{
		ID:       "od",
		Name:     "OpenDesign",
		BaseURL:  integrationOpenDesignBase,
		Protocol: protocol.OpenAIChat,
		Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "OPEN_DESIGN_TEST_KEY"},
		Models:   []credentials.RouterProviderModel{{Model: doc.Models[0].ID, Upstream: "design/model"}},
	})
	doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: "od"})
	c2Put(t, f, doc)
	inferenceBefore, err := os.ReadFile(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}

	status, raw := quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota-auth", "")
	state := decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusNone || state.BindingRevision != "" || state.Attempt != nil {
		t.Fatalf("initial state=%+v", state)
	}
	// Unbound quota is an explicit reauthorization state, not an empty success.
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", "")
	if status != 200 {
		t.Fatalf("unbound quota status=%d body=%s", status, raw)
	}
	var unbound struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &unbound)
	if unbound.Status != "auth_required" || strings.Contains(string(raw), integrationOpenDesignControl) {
		t.Fatalf("unbound quota=%s", raw)
	}

	revision := c2Get(t, f).Revision
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/start", `{"config_revision":"`+revision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusPending || state.Attempt == nil || state.Attempt.ID == "" || state.Attempt.ActivationURL == "" || state.Attempt.UserCode != "INTG-CODE" {
		t.Fatalf("start=%+v", state)
	}
	attempt := state.Attempt.ID
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", `{"attempt_id":"`+attempt+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusPending {
		t.Fatalf("pending poll=%+v", state)
	}
	wire.setApproved(true)
	time.Sleep(2100 * time.Millisecond) // the reviewed minimum two-second poll interval
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", `{"attempt_id":"`+attempt+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusAwaitingBinding || state.Attempt == nil || state.Attempt.AccountLabel == "" {
		t.Fatalf("awaiting poll=%+v", state)
	}
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/confirm", `{"attempt_id":"`+attempt+`","config_revision":"`+revision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusBound || state.BindingRevision == "" || state.Attempt != nil {
		t.Fatalf("confirm=%+v", state)
	}
	bindingRevision := state.BindingRevision

	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", "")
	if status != 200 {
		t.Fatalf("bound quota status=%d body=%s", status, raw)
	}
	var report struct {
		Vendor          string `json:"vendor"`
		Status          string `json:"status"`
		BindingRevision string `json:"binding_revision"`
		Windows         []struct {
			ID        string   `json:"id"`
			Used      *float64 `json:"used"`
			UsedExact string   `json:"used_exact"`
		} `json:"windows"`
		Balances []struct {
			ID           string   `json:"id"`
			Unit         string   `json:"unit"`
			Remaining    *float64 `json:"remaining"`
			ExactDecimal string   `json:"exact_decimal"`
		} `json:"balances"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("quota body=%s err=%v", raw, err)
	}
	if report.Vendor != "opendesign" || report.Status != "ready" || report.BindingRevision != bindingRevision {
		t.Fatalf("quota=%s", raw)
	}
	if len(report.Windows) != 2 || report.Windows[0].ID != "rolling" || report.Windows[1].ID != "weekly" || report.Windows[0].UsedExact != "9007199254740993" || report.Windows[0].Used != nil {
		t.Fatalf("scoped windows=%s", raw)
	}
	if len(report.Balances) != 1 || report.Balances[0].ID != "wallet" || report.Balances[0].Unit != "USD" || report.Balances[0].Remaining != nil || report.Balances[0].ExactDecimal != "0.00000001" {
		t.Fatalf("scoped wallet=%s", raw)
	}
	for _, secret := range []string{integrationOpenDesignControl, integrationOpenDesignKey, "ws-int", "member-int"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("quota leaked %q: %s", secret, raw)
		}
	}
	if diff := compareRouterBytes(t, f, inferenceBefore); diff != "" {
		t.Fatalf("quota binding changed the inference document: %s", diff)
	}
	for _, path := range wire.paths() {
		if !strings.HasPrefix(path, "GET /api/v1/") && !strings.HasPrefix(path, "POST /api/v1/cli/device-authorizations") {
			t.Fatalf("unexpected control-plane request %q", path)
		}
	}

	// Restart: the committed binding is read from the private document.
	stop()
	_, stop = startConfiguredCore(t, f)
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota-auth", "")
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusBound || state.BindingRevision != bindingRevision {
		t.Fatalf("restart state=%+v", state)
	}
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", "")
	if status != 200 || !strings.Contains(string(raw), `"binding_revision":"`+bindingRevision+`"`) {
		t.Fatalf("restart quota=%d %s", status, raw)
	}

	// Local removal drops only the binding; the inference document is unchanged.
	status, raw = quotaAuthHTTP(t, f, "DELETE", "/api/v3/providers/od/quota-auth", `{"binding_revision":"`+bindingRevision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusNone || state.BindingRevision != "" {
		t.Fatalf("remove=%+v", state)
	}
	if diff := compareRouterBytes(t, f, inferenceBefore); diff != "" {
		t.Fatalf("removal changed the inference document: %s", diff)
	}
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", "")
	if status != 200 || !strings.Contains(string(raw), `"status":"auth_required"`) {
		t.Fatalf("removed quota=%d %s", status, raw)
	}
	// A stale revision cannot remove anything a second time.
	status, raw = quotaAuthHTTP(t, f, "DELETE", "/api/v3/providers/od/quota-auth", `{"binding_revision":"`+bindingRevision+`"}`)
	if status != 409 {
		t.Fatalf("stale remove=%d %s", status, raw)
	}
}

// TestOpenDesignQuotaLocalTeardownWithRotatedReference proves the real Core
// wiring keeps local cancellation and removal available after the inference
// reference content rotates and after an unrelated configuration publication.
// Neither operation may depend on a usable inference credential, and a stale
// selector may not delete a newer record.
func TestOpenDesignQuotaLocalTeardownWithRotatedReference(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	wire := installOpenDesignWire(t, f)
	t.Setenv("OPEN_DESIGN_TEST_KEY", integrationOpenDesignKey)
	_, stop := startConfiguredCore(t, f)

	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers = append(doc.Providers, credentials.RouterProvider{
		ID:       "od",
		Name:     "OpenDesign",
		BaseURL:  integrationOpenDesignBase,
		Protocol: protocol.OpenAIChat,
		Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "OPEN_DESIGN_TEST_KEY"},
		Models:   []credentials.RouterProviderModel{{Model: doc.Models[0].ID, Upstream: "design/model"}},
	})
	doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: "od"})
	c2Put(t, f, doc)

	revision := c2Get(t, f).Revision
	status, raw := quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/start", `{"config_revision":"`+revision+`"}`)
	state := decodeQuotaAuth(t, status, raw)
	attempt := state.Attempt.ID

	// An unrelated publication changes the revision; the exact attempt is still
	// cancelable.
	doc, err = credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Models[0].Name = "Unrelated rename"
	c2Put(t, f, doc)
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/cancel", `{"attempt_id":"`+attempt+`"}`)
	if status != 200 {
		t.Fatalf("cancel after unrelated revision: %d %s", status, raw)
	}
	if strings.Contains(string(raw), integrationOpenDesignControl) || strings.Contains(string(raw), integrationOpenDesignSecret) {
		t.Fatal("cancel leaked a control-plane secret")
	}

	// Bind again, then rotate the content behind the same env reference.
	wire.setApproved(true)
	revision = c2Get(t, f).Revision
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/start", `{"config_revision":"`+revision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	attempt = state.Attempt.ID
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", `{"attempt_id":"`+attempt+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusPending {
		t.Fatalf("first poll=%+v", state)
	}
	time.Sleep(2100 * time.Millisecond)
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", `{"attempt_id":"`+attempt+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusAwaitingBinding {
		t.Fatalf("awaiting poll=%+v", state)
	}
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/confirm", `{"attempt_id":"`+attempt+`","config_revision":"`+revision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	bindingRevision := state.BindingRevision
	if state.Status != opendesign.AuthStatusBound || bindingRevision == "" {
		t.Fatalf("confirm=%+v", state)
	}

	t.Setenv("OPEN_DESIGN_TEST_KEY", integrationOpenDesignKey+"-rotated")
	beforeRemoval, err := os.ReadFile(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota-auth", "")
	state = decodeQuotaAuth(t, status, raw)
	if state.BindingRevision != "" || state.Status == opendesign.AuthStatusBound {
		t.Fatalf("rotated reference still reported a usable binding: %+v", state)
	}
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", "")
	if status != 200 || !strings.Contains(string(raw), `"status":"auth_required"`) {
		t.Fatalf("rotated quota=%d %s", status, raw)
	}

	// Local removal still applies to exactly the named binding revision.
	status, raw = quotaAuthHTTP(t, f, "DELETE", "/api/v3/providers/od/quota-auth", `{"binding_revision":"`+bindingRevision+`"}`)
	state = decodeQuotaAuth(t, status, raw)
	if state.Status != opendesign.AuthStatusNone || state.BindingRevision != "" {
		t.Fatalf("remove with a rotated reference=%+v", state)
	}
	if diff := compareRouterBytes(t, f, beforeRemoval); diff != "" {
		t.Fatalf("local teardown changed the inference document: %s", diff)
	}
	status, raw = quotaAuthHTTP(t, f, "DELETE", "/api/v3/providers/od/quota-auth", `{"binding_revision":"`+bindingRevision+`"}`)
	if status != 409 {
		t.Fatalf("stale remove after teardown=%d %s", status, raw)
	}
	for _, path := range wire.paths() {
		if !strings.HasPrefix(path, "GET /api/v1/") && !strings.HasPrefix(path, "POST /api/v1/cli/device-authorizations") {
			t.Fatalf("unexpected control-plane request %q", path)
		}
	}
	stop()
}

// TestOpenDesignQuotaUnavailableStoreStartsCore proves an unreadable private
// binding document disables only the quota feature and never lets an
// identity-changing configuration write run uncoordinated. A real binding is on
// disk, so deleting or re-pointing the provider while the file cannot be read
// would otherwise leave the record behind for a later repair or restart to
// re-attribute. Those writes are refused, unrelated edits and inference keep
// working, and restoring the file restores exactly the original binding.
func TestOpenDesignQuotaUnavailableStoreStartsCore(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	wire := installOpenDesignWire(t, f)
	base, stop := startConfiguredCore(t, f)

	t.Setenv("OPEN_DESIGN_TEST_KEY", integrationOpenDesignKey)
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers = append(doc.Providers, credentials.RouterProvider{
		ID:       "od",
		Name:     "OpenDesign",
		BaseURL:  integrationOpenDesignBase,
		Protocol: protocol.OpenAIChat,
		Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "OPEN_DESIGN_TEST_KEY"},
		Models:   []credentials.RouterProviderModel{{Model: doc.Models[0].ID, Upstream: "design/model"}},
	})
	doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: "od"})
	c2Put(t, f, doc)

	// Bind a real account so the desktop record exists when the file breaks.
	revision := c2Get(t, f).Revision
	status, raw := quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/start", `{"config_revision":"`+revision+`"}`)
	attempt := decodeQuotaAuth(t, status, raw).Attempt.ID
	wire.setApproved(true)
	time.Sleep(2100 * time.Millisecond)
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", `{"attempt_id":"`+attempt+`"}`)
	if state := decodeQuotaAuth(t, status, raw); state.Status != opendesign.AuthStatusAwaitingBinding {
		t.Fatalf("awaiting=%+v", state)
	}
	status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/confirm", `{"attempt_id":"`+attempt+`","config_revision":"`+revision+`"}`)
	bound := decodeQuotaAuth(t, status, raw)
	if bound.Status != opendesign.AuthStatusBound || bound.BindingRevision == "" {
		t.Fatalf("binding=%+v", bound)
	}
	stop()

	// Corrupt the private document, keeping the real bytes for the repair step.
	quotaPath := filepath.Join(f.StateDir, "quota-accounts.json")
	intact, err := os.ReadFile(quotaPath)
	if err != nil || !bytes.Contains(intact, []byte(`"provider":"od"`)) {
		t.Fatalf("binding document missing: %v %s", err, intact)
	}
	if err := os.WriteFile(quotaPath, []byte(`{"version":1,"bindings":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	unsafe, err := os.ReadFile(quotaPath)
	if err != nil {
		t.Fatal(err)
	}
	base, stop = startConfiguredCore(t, f)
	defer stop()
	if !strings.Contains(f.stderr.String(), "quota_accounts_unavailable") {
		t.Fatalf("missing fixed disabled-feature diagnostic: %s", f.stderr.String())
	}
	// Inference still answers with the deterministic synthetic fixture.
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, `{"model":"deepseek","messages":[{"role":"user","content":"alive"}]}`); code != 200 {
		t.Fatalf("inference unavailable without the quota store: %d", code)
	}
	// The login path reports unavailable; it never reaches a provider.
	if status, raw := quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota-auth", ""); status != 503 || !strings.Contains(string(raw), "quota_auth_unavailable") {
		t.Fatalf("disabled quota-auth=%d %s", status, raw)
	}
	// The unsafe document is never repaired or replaced by startup or a write.
	if raw, err := os.ReadFile(quotaPath); err != nil || !bytes.Equal(raw, unsafe) {
		t.Fatalf("unsafe document was modified: %v %s", err, raw)
	}

	// An unrelated edit still commits while degraded.
	before, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	renamed := before
	renamed.Providers = append([]credentials.RouterProvider(nil), before.Providers...)
	renamed.Models = append([]credentials.RouterModel(nil), before.Models...)
	renamed.Models[0].Name = "Renamed while degraded"
	c2Put(t, f, renamed)

	// Deleting the provider would need to retire a stored binding that cannot be
	// read, so it is refused and the document is untouched.
	for name, mutate := range map[string]func(*credentials.RouterDocument){
		"delete": func(doc *credentials.RouterDocument) {
			doc.Providers = doc.Providers[:0]
		},
		"base change": func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				if doc.Providers[i].ID == "od" {
					doc.Providers[i].BaseURL = integrationOpenDesignBase + "/"
				}
			}
		},
	} {
		current, readErr := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		candidate := current
		candidate.Providers = append([]credentials.RouterProvider(nil), current.Providers...)
		candidate.Links = append([]credentials.RouterLink(nil), current.Links...)
		candidate.Links[0].Route = append([]routepolicy.Card(nil), current.Links[0].Route...)
		mutate(&candidate)
		putStatus, putRaw, putErr := c2HTTP(f, "PUT", "/api/v3/config", c2PutBody(t, c2Get(t, f).Revision, candidate))
		if putErr != nil || putStatus != 503 || !bytes.Contains(putRaw, []byte("quota_invalidation_failed")) {
			t.Fatalf("%s accepted while degraded: %d %v %s", name, putStatus, putErr, putRaw)
		}
		afterPut, readErr := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
		if readErr != nil || len(afterPut.Providers) != len(current.Providers) || len(afterPut.Retired.Providers) != 0 {
			t.Fatalf("%s changed the inference document: %v %+v", name, readErr, afterPut.Providers)
		}
	}
	// The disabled quota read stays an explicit unavailable observation.
	if status, raw := quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota", ""); status != 200 || !strings.Contains(string(raw), `"error_code":"quota_auth_unavailable"`) {
		t.Fatalf("disabled quota=%d %s", status, raw)
	}
	stop()

	// Restoring the real document and restarting must show exactly the original
	// binding: no identity-changing write landed, so nothing was re-attributed.
	if err := os.WriteFile(quotaPath, intact, 0o600); err != nil {
		t.Fatal(err)
	}
	_, stop = startConfiguredCore(t, f)
	status, raw = quotaAuthHTTP(t, f, "GET", "/api/v3/providers/od/quota-auth", "")
	restored := decodeQuotaAuth(t, status, raw)
	if restored.Status != opendesign.AuthStatusBound || restored.BindingRevision != bound.BindingRevision {
		t.Fatalf("repair and restart re-attributed the binding: %+v", restored)
	}
	if !platformCredentialUnchanged(t, f) {
		t.Fatal("credential sentinel missing")
	}
}

// compareRouterBytes reports a human-readable difference for the private
// inference document; an empty string means byte-identical.
func compareRouterBytes(t *testing.T, f *configuredCoreFixture, before []byte) string {
	t.Helper()
	after, err := os.ReadFile(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatalf("read router.json: %v", err)
	}
	if bytes.Equal(before, after) {
		return ""
	}
	return fmt.Sprintf("before=%d bytes after=%d bytes", len(before), len(after))
}

// platformCredentialUnchanged confirms the fixture's private control token and
// the saved inference account still exist as independent values.
func platformCredentialUnchanged(t *testing.T, f *configuredCoreFixture) bool {
	t.Helper()
	raw, err := platform.ReadPrivateFile(filepath.Join(f.StateDir, platform.SecretControlToken), 4096)
	if err != nil || string(raw) != t16ControlToken {
		return false
	}
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil || len(doc.Providers) == 0 {
		return false
	}
	return true
}
