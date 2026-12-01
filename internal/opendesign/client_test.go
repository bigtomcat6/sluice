package opendesign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/outbound/outboundtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testClient(fn roundTripFunc) *Client {
	c := NewClient()
	c.transport = fn
	return c
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func responseBytes(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
}

type blockingBody struct {
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (b *blockingBody) Read([]byte) (int, error) {
	b.once.Do(func() {
		if b.started != nil {
			close(b.started)
		}
	})
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *blockingBody) Close() error { return nil }

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("synthetic body read failure") }
func (failingBody) Close() error             { return nil }

func requireErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q, got nil", want)
	}
	var typed *Error
	if !errors.As(err, &typed) {
		t.Fatalf("expected *Error, got %T (%v)", err, err)
	}
	if typed.Code != want {
		t.Fatalf("error code = %q, want %q", typed.Code, want)
	}
	if err.Error() != want {
		t.Fatalf("error prose = %q, want only code %q", err.Error(), want)
	}
}

func requireNoCookie(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("Cookie"); got != "" {
		t.Fatalf("request carried Cookie header %q", got)
	}
}

func requireNoRouterIdentity(t *testing.T, r *http.Request) {
	t.Helper()
	outboundtest.AssertBlankUserAgent(t, r.Header)
	outboundtest.AssertNoRouterIdentity(t, r.Header)
}

func validStartBody() string {
	return `{"deviceId":"dev-1","deviceSecret":"device-secret-synthetic","userCode":"ABCD-1234","activationUrl":"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234","pollIntervalSeconds":3,"expiresAt":"2026-10-27T12:34:56Z"}`
}

func validGrant() DeviceGrant {
	return DeviceGrant{
		DeviceID:         "dev-1",
		DeviceSecret:     "device-secret-synthetic",
		UserCode:         "ABCD-1234",
		ActivationURL:    "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		ExpiresAt:        time.Date(2026, 10, 27, 12, 34, 56, 0, time.UTC),
		PollAfterSeconds: 3,
	}
}

func TestCanonicalBase(t *testing.T) {
	accepted := []string{
		"https://amr-link.open-design.ai/v1",
		"https://amr-link.open-design.ai/v1/",
		"https://amr-link.open-design.ai:443/v1",
		"https://AMR-LINK.open-design.ai:443/v1/",
	}
	for _, raw := range accepted {
		got, ok := CanonicalBase(raw)
		if !ok {
			t.Fatalf("CanonicalBase(%q) rejected", raw)
		}
		if got != "https://amr-link.open-design.ai/v1" {
			t.Fatalf("CanonicalBase(%q) = %q", raw, got)
		}
	}
	rejected := []string{
		"http://amr-link.open-design.ai/v1",
		"https://amr-link.open-design.ai.evil/v1",
		"https://amr-link.open-design.ai/v1/?query=1",
		"https://amr-link.open-design.ai/v1?",
		"https://user@amr-link.open-design.ai/v1",
		"https://amr-link.open-design.ai/v%31",
		"https://amr-link.open-design.ai/v1%2F",
		"https://amr-link.open-design.ai:444/v1",
		"https://amr-link.open-design.ai/v1//",
		"https://amr-link.open-design.ai/v2",
		"https://amr-link.open-design.ai/v1#fragment",
		"https://amr-link.open-design.ai/v1#",
		"not a url",
	}
	for _, raw := range rejected {
		if got, ok := CanonicalBase(raw); ok {
			t.Fatalf("CanonicalBase(%q) = %q, want rejection", raw, got)
		}
	}
}

func TestClientStart(t *testing.T) {
	original := hostname
	hostname = func() (string, error) { return "synthetic-host.local", nil }
	t.Cleanup(func() { hostname = original })
	var got *http.Request
	c := testClient(func(r *http.Request) (*http.Response, error) {
		got = r
		requireNoCookie(t, r)
		requireNoRouterIdentity(t, r)
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("start request carried Authorization")
		}
		if r.Method != http.MethodPost || r.URL.String() != "https://amr-api.open-design.ai/api/v1/cli/device-authorizations" {
			t.Fatalf("start request = %s %s", r.Method, r.URL.String())
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read start body: %v", err)
		}
		var body map[string]string
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode start body: %v", err)
		}
		if len(body) != 3 || body["cliVersion"] != "0.1.4" || body["host"] != "synthetic-host.local" || body["profile"] != "prod" {
			t.Fatalf("start body = %#v", body)
		}
		return response(http.StatusCreated, validStartBody()), nil
	})
	grant, err := c.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got == nil {
		t.Fatal("Start did not make a request")
	}
	wantExpiry := time.Date(2026, 10, 27, 12, 34, 56, 0, time.UTC)
	if grant.DeviceID != "dev-1" || grant.DeviceSecret != "device-secret-synthetic" || grant.UserCode != "ABCD-1234" {
		t.Fatalf("grant = %#v", grant)
	}
	if !grant.ExpiresAt.Equal(wantExpiry) || grant.PollAfterSeconds != 3 {
		t.Fatalf("grant expiry/interval = %v/%d", grant.ExpiresAt, grant.PollAfterSeconds)
	}
	if grant.ActivationURL != "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" {
		t.Fatalf("activation URL = %q", grant.ActivationURL)
	}
}

func TestDeviceHost(t *testing.T) {
	original := hostname
	t.Cleanup(func() { hostname = original })
	cases := []struct {
		name string
		host string
		err  error
		want string
	}{
		{"trimmed", " mac.local ", nil, "mac.local"},
		{"max length", strings.Repeat("a", 64), nil, strings.Repeat("a", 64)},
		{"too long", strings.Repeat("a", 65), nil, "localhost"},
		{"non-ascii", "mäc", nil, "localhost"},
		{"empty", "", nil, "localhost"},
		{"error", "x", errors.New("x"), "localhost"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostname = func() (string, error) { return tc.host, tc.err }
			if got := deviceHost(); got != tc.want {
				t.Errorf("deviceHost() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientPoll(t *testing.T) {
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		calls++
		requireNoCookie(t, r)
		requireNoRouterIdentity(t, r)
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("poll request carried Authorization")
		}
		if r.Method != http.MethodPost {
			t.Fatalf("poll method = %s", r.Method)
		}
		wantPath := "/api/v1/cli/device-authorizations/dev%2Fice%201/token"
		if got := r.URL.EscapedPath(); got != wantPath {
			t.Fatalf("poll path = %q, want %q", got, wantPath)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read poll body: %v", err)
		}
		var body map[string]string
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode poll body: %v", err)
		}
		if len(body) != 1 || body["deviceSecret"] != "device-secret-synthetic" {
			t.Fatalf("poll body = %#v", body)
		}
		if calls == 1 {
			return response(http.StatusOK, `{"status":"pending"}`), nil
		}
		return response(http.StatusOK, `{"status":"approved","controlKey":"ctl-synthetic","runtimeKey":"runtime-synthetic","user":{"id":"user-synthetic","email":"person@example.invalid","controlKey":"ctl-synthetic","runtimeKey":"nested-runtime-synthetic"}}`), nil
	})
	grant := validGrant()
	grant.DeviceID = "dev/ice 1"
	pending, err := c.Poll(context.Background(), grant)
	if err != nil {
		t.Fatalf("first Poll: %v", err)
	}
	if pending.Status != "pending" || pending.ControlKey != "" {
		t.Fatalf("pending result = %#v", pending)
	}
	approved, err := c.Poll(context.Background(), grant)
	if err != nil {
		t.Fatalf("second Poll: %v", err)
	}
	if approved.Status != "approved" || approved.ControlKey != "ctl-synthetic" {
		t.Fatalf("approved result = %#v", approved)
	}
	public := AuthState{
		Provider:        "opendesign",
		ConfigRevision:  "cfg-1",
		Status:          "awaiting_binding",
		BindingRevision: "bind-1",
		AccountLabel:    "P***",
		WorkspaceLabel:  "Design",
		Attempt:         &AuthAttempt{ID: "attempt-1", UserCode: "ABCD-1234", ActivationURL: "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234", ExpiresAt: time.Now().UTC(), PollAfterSeconds: 3},
		Warnings:        []string{},
	}
	raw, err := json.Marshal(public)
	if err != nil {
		t.Fatalf("marshal AuthState: %v", err)
	}
	for _, secret := range []string{"ctl-synthetic", "runtime-synthetic", "user-synthetic", "person@example.invalid", "nested-runtime-synthetic", "device-secret-synthetic"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("AuthState JSON leaked %q: %s", secret, raw)
		}
	}
	tokenJSON, err := json.Marshal(approved)
	if err != nil {
		t.Fatalf("marshal TokenResult: %v", err)
	}
	for _, secret := range []string{"runtime-synthetic", "user-synthetic", "person@example.invalid", "nested-runtime-synthetic"} {
		if bytes.Contains(tokenJSON, []byte(secret)) {
			t.Fatalf("TokenResult JSON leaked %q: %s", secret, tokenJSON)
		}
	}
}

func TestClientPollStates(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantStatus string
		wantKey    string
		wantCode   string
	}{
		{name: "pending", statusCode: 200, body: `{"status":"pending"}`, wantStatus: "pending"},
		{name: "denied", statusCode: 200, body: `{"status":"denied"}`, wantStatus: "denied"},
		{name: "rejected", statusCode: 200, body: `{"status":"rejected"}`, wantStatus: "rejected"},
		{name: "canceled", statusCode: 200, body: `{"status":"canceled"}`, wantStatus: "canceled"},
		{name: "expired", statusCode: 200, body: `{"status":"expired"}`, wantStatus: "expired"},
		{name: "approved missing key", statusCode: 200, body: `{"status":"approved"}`, wantCode: "invalid_response"},
		{name: "unknown status", statusCode: 200, body: `{"status":"mystery","controlKey":"must-not-approve"}`, wantCode: "invalid_response"},
		{name: "bad json", statusCode: 200, body: `{"status":`, wantCode: "invalid_response"},
		{name: "null status", statusCode: 200, body: `{"status":null,"controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "empty status", statusCode: 200, body: `{"status":"","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "blank status", statusCode: 200, body: `{"status":"   ","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "case folded status only", statusCode: 200, body: `{"STATUS":"approved","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "case folded status conflict", statusCode: 200, body: `{"status":"denied","STATUS":"approved","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "unicode folded status only", statusCode: 200, body: `{"\u017ftatus":"approved","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "unicode folded status conflict", statusCode: 200, body: `{"status":"denied","\u017ftatus":"approved","controlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "case folded control key", statusCode: 200, body: `{"status":"approved","ControlKey":"ctl-synthetic"}`, wantCode: "invalid_response"},
		{name: "case folded runtime key", statusCode: 200, body: `{"status":"approved","controlKey":"ctl-synthetic","RuntimeKey":"runtime-synthetic"}`, wantCode: "invalid_response"},
		{name: "case folded nested control key", statusCode: 200, body: `{"status":"approved","user":{"ControlKey":"ctl-synthetic"}}`, wantCode: "invalid_response"},
		{name: "blank control key", statusCode: 200, body: `{"status":"approved","controlKey":"   "}`, wantCode: "invalid_response"},
		{name: "status-less approved", statusCode: 200, body: `{"controlKey":"ctl-synthetic"}`, wantStatus: "approved", wantKey: "ctl-synthetic"},
		{name: "status-less nested approved", statusCode: 200, body: `{"user":{"controlKey":"ctl-synthetic"}}`, wantStatus: "approved", wantKey: "ctl-synthetic"},
		{name: "status-less missing key", statusCode: 200, body: `{}`, wantCode: "invalid_response"},
		{name: "pending null key", statusCode: 200, body: `{"status":"pending","controlKey":null}`, wantStatus: "pending"},
		{name: "unauthorized", statusCode: 401, body: `{"error":"secret body"}`, wantCode: "auth_required"},
		{name: "forbidden", statusCode: 403, body: `{"error":"secret body"}`, wantCode: "forbidden"},
		{name: "not found", statusCode: 404, body: `{"error":"secret body"}`, wantCode: "not_found"},
		{name: "rate limited", statusCode: 429, body: `{"error":"secret body"}`, wantCode: "rate_limited"},
		{name: "redirect", statusCode: 302, body: ``, wantCode: "redirect_rejected"},
		{name: "upstream", statusCode: 500, body: `{"error":"secret body"}`, wantCode: "upstream_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := testClient(func(r *http.Request) (*http.Response, error) {
				calls++
				requireNoCookie(t, r)
				resp := response(tc.statusCode, tc.body)
				if tc.statusCode == 302 {
					resp.Header.Set("Location", "https://evil.invalid/steal")
				}
				return resp, nil
			})
			result, err := c.Poll(context.Background(), validGrant())
			if tc.wantCode != "" {
				requireErrorCode(t, err, tc.wantCode)
				if result.ControlKey != "" || result.Status == "approved" {
					t.Fatalf("failed poll approved: %#v", result)
				}
				if err != nil && strings.Contains(err.Error(), "secret body") {
					t.Fatalf("error leaked upstream body: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("Poll: %v", err)
				}
				if result.Status != tc.wantStatus {
					t.Fatalf("status = %q, want %q", result.Status, tc.wantStatus)
				}
				if result.ControlKey != tc.wantKey {
					t.Fatalf("control key = %q, want %q", result.ControlKey, tc.wantKey)
				}
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})
	}
}

const validWindow = `{
	"policyId": "five-hour",
	"durationSeconds": 18000,
	"resetMode": "anchored_recurring",
	"usedCredits": "00020",
	"limitCredits": "000100",
	"remainingCredits": "00080",
	"windowStart": null,
	"resetsAt": "2026-10-27T15:00:00Z"
}`

func preflightBodyWithWindows(workspaceID, memberID, codingPlanWorkspaceID, windowsField string) string {
	return fmt.Sprintf(`{
		"schemaVersion": 1,
		"workspaceId": %q,
		"workspaceMemberId": %q,
		"modelId": null,
		"generatedAt": "2026-10-27T10:00:00Z",
		"balanceUsd": "12.340000",
		"funding": "coding_plan",
		"fundingCheck": "available",
		"modelCovered": null,
		"codingPlan": {
			"workspaceId": %q,
			"generatedAt": "2026-10-27T09:59:59Z",
			"eligible": true,
			"tier": "go"%s
		}
	}`, workspaceID, memberID, codingPlanWorkspaceID, windowsField)
}

func preflightBody(workspaceID, memberID, codingPlanWorkspaceID string) string {
	return preflightBodyWithWindows(workspaceID, memberID, codingPlanWorkspaceID, `,
			"windows": [`+validWindow+`]`)
}

func preflightWithWindow(workspaceID, memberID, window string) string {
	return preflightBodyWithWindows(workspaceID, memberID, workspaceID, `,
			"windows": [`+window+`]`)
}

func walletBody(workspaceID, memberID string) string {
	return fmt.Sprintf(`{"workspaceId":%q,"workspaceMemberId":%q,"balanceUsd":"0.000001","billingScopeVersion":2,"expiresAt":null,"updatedAt":"2026-10-27T10:00:01Z"}`, workspaceID, memberID)
}

func summaryBody() string {
	return `{"workspaceId":null,"membershipTier":"go","totalAvailableCredits":"123","subscriptionCredits":100,"rechargeCredits":"23","balanceUsd":"1.25","creditsPerUsd":10000,"subscriptionStatus":"active","subscriptionCurrentPeriodEnd":"2026-11-27T00:00:00Z","subscriptionCancelAtPeriodEnd":false,"availableActions":["billing_portal"]}`
}

func billingBinding() Binding {
	return Binding{
		Identity:   Identity{Provider: "opendesign", BaseURL: "https://amr-link.open-design.ai/v1", ConfigRevision: "cfg-1", InferenceDigest: [32]byte{1, 2, 3}},
		ControlKey: "ctl-synthetic",
		Workspace:  Workspace{UserID: "user-1", WorkspaceID: "ws-1", MemberID: "member-1", AccountLabel: "P***", WorkspaceLabel: "Design"},
		Revision:   "bind-1",
	}
}

func TestClientBillingScope(t *testing.T) {
	t.Run("success and scope", func(t *testing.T) {
		var calls atomic.Int32
		c := testClient(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			requireNoCookie(t, r)
			requireNoRouterIdentity(t, r)
			if r.Header.Get("Authorization") != "Bearer ctl-synthetic" {
				t.Fatalf("Authorization = %q", r.Header.Get("Authorization"))
			}
			switch r.URL.EscapedPath() {
			case "/api/v1/workspaces/ws-1/billing/preflight":
				if r.URL.Query().Encode() != "" || r.Header.Get("x-vela-workspace-id") != "ws-1" {
					t.Fatalf("preflight scope url=%q header=%q", r.URL.String(), r.Header.Get("x-vela-workspace-id"))
				}
				return response(200, preflightBody("ws-1", "member-1", "ws-1")), nil
			case "/api/v1/workspaces/ws-1/wallet/balance":
				if r.Header.Get("x-vela-workspace-id") != "ws-1" {
					t.Fatalf("wallet header = %q", r.Header.Get("x-vela-workspace-id"))
				}
				return response(200, walletBody("ws-1", "member-1")), nil
			case "/api/v1/billing/summary":
				if r.Header.Get("x-vela-workspace-id") != "" {
					t.Fatalf("summary carried workspace header")
				}
				return response(200, summaryBody()), nil
			default:
				t.Fatalf("unexpected billing path %q", r.URL.String())
				return nil, nil
			}
		})
		result := c.ReadBilling(context.Background(), billingBinding())
		if result.PreflightErrorCode != "" || result.WalletErrorCode != "" || result.SummaryErrorCode != "" {
			t.Fatalf("billing errors = %#v", result)
		}
		if result.Preflight == nil || result.Wallet == nil || result.Summary == nil {
			t.Fatalf("billing result missing sections: %#v", result)
		}
		if result.PreflightAt.IsZero() || result.WalletAt.IsZero() || result.SummaryAt.IsZero() {
			t.Fatalf("billing success times missing: %#v", result)
		}
		p := result.Preflight
		if p.SchemaVersion != 1 || p.WorkspaceID != "ws-1" || p.MemberID != "member-1" || p.ModelID != nil {
			t.Fatalf("preflight identity = %#v", p)
		}
		if p.GeneratedAt == nil || p.BalanceUSD != "12.340000" || p.Funding != "coding_plan" || p.FundingCheck != "available" || p.ModelCovered != nil {
			t.Fatalf("preflight values = %#v", p)
		}
		if p.CodingPlan == nil || p.CodingPlan.WorkspaceID != "ws-1" || p.CodingPlan.Tier == nil || *p.CodingPlan.Tier != "go" || !p.CodingPlan.Eligible {
			t.Fatalf("coding plan = %#v", p.CodingPlan)
		}
		if len(p.CodingPlan.Windows) != 1 {
			t.Fatalf("window count = %d", len(p.CodingPlan.Windows))
		}
		w := p.CodingPlan.Windows[0]
		if w.PolicyID != "five-hour" || w.DurationSeconds != 18000 || w.ResetMode != "anchored_recurring" {
			t.Fatalf("window = %#v", w)
		}
		if w.UsedCredits == nil || *w.UsedCredits != "00020" || w.LimitCredits == nil || *w.LimitCredits != "000100" || w.RemainingCredits == nil || *w.RemainingCredits != "00080" {
			t.Fatalf("window exact credits = %#v", w)
		}
		if w.WindowStart != nil || w.ResetsAt == nil || !w.ResetsAt.Equal(time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC)) {
			t.Fatalf("window times = %#v", w)
		}
		if result.Wallet.BillingScopeVersion != 2 || result.Wallet.WorkspaceID != "ws-1" || result.Wallet.MemberID != "member-1" || result.Wallet.BalanceUSD != "0.000001" {
			t.Fatalf("wallet = %#v", result.Wallet)
		}
		if result.Wallet.ExpiresAt != nil || result.Wallet.UpdatedAt == nil {
			t.Fatalf("wallet times = %#v", result.Wallet)
		}
		s := result.Summary
		if s.MembershipTier != "go" || s.SubscriptionStatus != "active" || s.CreditsPerUSD == nil || *s.CreditsPerUSD != "10000" {
			t.Fatalf("summary = %#v", s)
		}
		if s.SubscriptionCurrentPeriodEnd == nil || s.SubscriptionCancelAtPeriodEnd == nil || *s.SubscriptionCancelAtPeriodEnd {
			t.Fatalf("summary subscription fields = %#v", s)
		}
		if s.TotalAvailableCredits == nil || *s.TotalAvailableCredits != "123" || s.SubscriptionCredits == nil || *s.SubscriptionCredits != "100" || s.RechargeCredits == nil || *s.RechargeCredits != "23" {
			t.Fatalf("summary credits = %#v", s)
		}
		if calls.Load() != 3 {
			t.Fatalf("billing calls = %d, want 3", calls.Load())
		}
	})

	readWithPreflight := func(t *testing.T, preflight string) BillingResult {
		t.Helper()
		c := testClient(func(r *http.Request) (*http.Response, error) {
			switch r.URL.EscapedPath() {
			case "/api/v1/workspaces/ws-1/billing/preflight":
				return response(200, preflight), nil
			case "/api/v1/workspaces/ws-1/wallet/balance":
				return response(200, walletBody("ws-1", "member-1")), nil
			case "/api/v1/billing/summary":
				return response(200, summaryBody()), nil
			default:
				t.Fatalf("unexpected path %q", r.URL.String())
				return nil, nil
			}
		})
		return c.ReadBilling(context.Background(), billingBinding())
	}

	t.Run("windows must be present and an array", func(t *testing.T) {
		for name, windowsField := range map[string]string{
			"missing": "",
			"null":    `,"windows":null`,
			"object":  `,"windows":{}`,
		} {
			t.Run(name, func(t *testing.T) {
				result := readWithPreflight(t, preflightBodyWithWindows("ws-1", "member-1", "ws-1", windowsField))
				if result.PreflightErrorCode != "invalid_response" || result.Preflight != nil {
					t.Fatalf("preflight = %#v error=%q, want invalid_response", result.Preflight, result.PreflightErrorCode)
				}
				if result.Wallet == nil || result.WalletErrorCode != "" {
					t.Fatalf("wallet must remain independent: %#v error=%q", result.Wallet, result.WalletErrorCode)
				}
			})
		}
	})

	t.Run("empty windows are valid", func(t *testing.T) {
		result := readWithPreflight(t, preflightBodyWithWindows("ws-1", "member-1", "ws-1", `,"windows":[]`))
		if result.PreflightErrorCode != "" || result.Preflight == nil || result.Preflight.CodingPlan == nil {
			t.Fatalf("preflight = %#v error=%q", result.Preflight, result.PreflightErrorCode)
		}
		if len(result.Preflight.CodingPlan.Windows) != 0 {
			t.Fatalf("windows = %#v", result.Preflight.CodingPlan.Windows)
		}
	})

	t.Run("limit credits may be unknown", func(t *testing.T) {
		cases := []struct {
			name       string
			window     string
			wantCode   string
			wantLimit  string
			wantRemain string
		}{
			{name: "missing", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","usedCredits":"1","remainingCredits":"5"}`, wantRemain: "5"},
			{name: "null", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","usedCredits":"1","limitCredits":null,"remainingCredits":"5"}`, wantRemain: "5"},
			{name: "zero", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"0"}`, wantCode: "invalid_response"},
			{name: "negative", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"-1"}`, wantCode: "invalid_response"},
			{name: "nondecimal", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"1.5"}`, wantCode: "invalid_response"},
			{name: "remaining exceeds known limit", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"5","remainingCredits":"6"}`, wantCode: "invalid_response"},
			{name: "known limit", window: `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"10","remainingCredits":"5"}`, wantLimit: "10", wantRemain: "5"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				result := readWithPreflight(t, preflightWithWindow("ws-1", "member-1", tc.window))
				if tc.wantCode != "" {
					if result.PreflightErrorCode != tc.wantCode || result.Preflight != nil {
						t.Fatalf("preflight = %#v error=%q, want %q", result.Preflight, result.PreflightErrorCode, tc.wantCode)
					}
					return
				}
				if result.PreflightErrorCode != "" || result.Preflight == nil || result.Preflight.CodingPlan == nil || len(result.Preflight.CodingPlan.Windows) != 1 {
					t.Fatalf("preflight = %#v error=%q", result.Preflight, result.PreflightErrorCode)
				}
				window := result.Preflight.CodingPlan.Windows[0]
				if tc.wantLimit == "" {
					if window.LimitCredits != nil {
						t.Fatalf("limit = %q, want unknown", *window.LimitCredits)
					}
				} else if window.LimitCredits == nil || *window.LimitCredits != tc.wantLimit {
					t.Fatalf("limit = %#v, want %q", window.LimitCredits, tc.wantLimit)
				}
				if window.RemainingCredits == nil || *window.RemainingCredits != tc.wantRemain {
					t.Fatalf("remaining = %#v, want %q", window.RemainingCredits, tc.wantRemain)
				}
			})
		}
	})

	t.Run("unknown reset mode is retained", func(t *testing.T) {
		for name, window := range map[string]string{
			"future string": `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"future_mode","limitCredits":"10"}`,
			"empty":         `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"","limitCredits":"10"}`,
			"blank":         `{"policyId":"five-hour","durationSeconds":18000,"resetMode":"   ","limitCredits":"10"}`,
			"padded":        `{"policyId":"five-hour","durationSeconds":18000,"resetMode":" anchored_recurring ","limitCredits":"10"}`,
			"null":          `{"policyId":"five-hour","durationSeconds":18000,"resetMode":null,"limitCredits":"10"}`,
			"number":        `{"policyId":"five-hour","durationSeconds":18000,"resetMode":1,"limitCredits":"10"}`,
			"case alias":    `{"policyId":"five-hour","durationSeconds":18000,"ResetMode":"anchored_recurring","limitCredits":"10"}`,
		} {
			t.Run(name, func(t *testing.T) {
				result := readWithPreflight(t, preflightWithWindow("ws-1", "member-1", window))
				if name == "future string" {
					if result.PreflightErrorCode != "" || result.Preflight == nil || result.Preflight.CodingPlan == nil || len(result.Preflight.CodingPlan.Windows) != 1 {
						t.Fatalf("preflight = %#v error=%q", result.Preflight, result.PreflightErrorCode)
					}
					if got := result.Preflight.CodingPlan.Windows[0].ResetMode; got != "future_mode" {
						t.Fatalf("reset mode = %q, want retained unknown value", got)
					}
					return
				}
				if result.PreflightErrorCode != "invalid_response" || result.Preflight != nil {
					t.Fatalf("preflight = %#v error=%q, want invalid_response", result.Preflight, result.PreflightErrorCode)
				}
			})
		}
	})

	cases := []struct {
		name       string
		preflight  string
		wallet     string
		wantPre    bool
		wantWallet bool
	}{
		{name: "preflight workspace conflict", preflight: preflightBody("ws-other", "member-1", "ws-other"), wallet: walletBody("ws-1", "member-1"), wantWallet: true},
		{name: "preflight member conflict", preflight: preflightBody("ws-1", "member-other", "ws-1"), wallet: walletBody("ws-1", "member-1"), wantWallet: true},
		{name: "coding plan workspace conflict", preflight: preflightBody("ws-1", "member-1", "ws-other"), wallet: walletBody("ws-1", "member-1"), wantWallet: true},
		{name: "coding plan member conflict", preflight: strings.Replace(preflightBody("ws-1", "member-1", "ws-1"), `"codingPlan": {`, `"codingPlan": {"workspaceMemberId":"member-other",`, 1), wallet: walletBody("ws-1", "member-1"), wantWallet: true},
		{name: "wallet workspace conflict", preflight: preflightBody("ws-1", "member-1", "ws-1"), wallet: walletBody("ws-other", "member-1"), wantPre: true},
		{name: "wallet member conflict", preflight: preflightBody("ws-1", "member-1", "ws-1"), wallet: walletBody("ws-1", "member-other"), wantPre: true},
		{name: "wallet missing member", preflight: preflightBody("ws-1", "member-1", "ws-1"), wallet: walletBody("ws-1", ""), wantPre: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(func(r *http.Request) (*http.Response, error) {
				switch r.URL.EscapedPath() {
				case "/api/v1/workspaces/ws-1/billing/preflight":
					if r.Header.Get("x-vela-workspace-id") != "ws-1" {
						t.Fatalf("preflight header = %q", r.Header.Get("x-vela-workspace-id"))
					}
					return response(200, tc.preflight), nil
				case "/api/v1/workspaces/ws-1/wallet/balance":
					return response(200, tc.wallet), nil
				case "/api/v1/billing/summary":
					return response(200, summaryBody()), nil
				default:
					t.Fatalf("unexpected path %q", r.URL.String())
					return nil, nil
				}
			})
			result := c.ReadBilling(context.Background(), billingBinding())
			if tc.wantPre {
				if result.PreflightErrorCode != "" || result.Preflight == nil {
					t.Fatalf("preflight = %#v error=%q", result.Preflight, result.PreflightErrorCode)
				}
			} else if result.PreflightErrorCode != "identity_mismatch" || result.Preflight != nil {
				t.Fatalf("preflight conflict not rejected: %#v error=%q", result.Preflight, result.PreflightErrorCode)
			}
			if tc.wantWallet {
				if result.WalletErrorCode != "" || result.Wallet == nil {
					t.Fatalf("wallet = %#v error=%q", result.Wallet, result.WalletErrorCode)
				}
			} else if result.WalletErrorCode != "identity_mismatch" || result.Wallet != nil {
				t.Fatalf("wallet conflict not rejected: %#v error=%q", result.Wallet, result.WalletErrorCode)
			}
			if result.SummaryErrorCode != "" || result.Summary == nil {
				t.Fatalf("summary must remain independent: %#v error=%q", result.Summary, result.SummaryErrorCode)
			}
		})
	}

	t.Run("summary does not fill wallet", func(t *testing.T) {
		c := testClient(func(r *http.Request) (*http.Response, error) {
			switch r.URL.EscapedPath() {
			case "/api/v1/workspaces/ws-1/billing/preflight":
				return response(500, `{"error":"private"}`), nil
			case "/api/v1/workspaces/ws-1/wallet/balance":
				return response(500, `{"error":"private"}`), nil
			case "/api/v1/billing/summary":
				return response(200, summaryBody()), nil
			default:
				t.Fatalf("unexpected path %q", r.URL.String())
				return nil, nil
			}
		})
		result := c.ReadBilling(context.Background(), billingBinding())
		if result.PreflightErrorCode != "upstream_error" || result.Preflight != nil {
			t.Fatalf("preflight = %#v error=%q", result.Preflight, result.PreflightErrorCode)
		}
		if result.WalletErrorCode != "upstream_error" || result.Wallet != nil {
			t.Fatalf("summary filled wallet: %#v error=%q", result.Wallet, result.WalletErrorCode)
		}
		if result.Summary == nil || result.SummaryErrorCode != "" {
			t.Fatalf("summary = %#v error=%q", result.Summary, result.SummaryErrorCode)
		}
	})
}

func TestClientBounds(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		calls := 0
		followed := false
		c := testClient(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "amr-api.open-design.ai" {
				followed = true
			}
			resp := response(302, "")
			resp.Header.Set("Location", "https://evil.invalid/redirect")
			return resp, nil
		})
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "redirect_rejected")
		if calls != 1 || followed {
			t.Fatalf("redirect followed: calls=%d followed=%v", calls, followed)
		}
	})

	t.Run("invalid utf8", func(t *testing.T) {
		body := []byte(validStartBody())
		marker := []byte(`"deviceSecret":"device-secret-synthetic"`)
		start := bytes.Index(body, marker)
		if start < 0 {
			t.Fatal("valid start body missing deviceSecret marker")
		}
		body[start+len(`"deviceSecret":"`)] = 0xff
		c := testClient(func(*http.Request) (*http.Response, error) { return responseBytes(201, body), nil })
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "invalid_response")
	})

	t.Run("duplicate keys", func(t *testing.T) {
		body := strings.Replace(validStartBody(), `"pollIntervalSeconds":3`, `"pollIntervalSeconds":3,"pollIntervalSeconds":4`, 1)
		c := testClient(func(*http.Request) (*http.Response, error) { return response(201, body), nil })
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "invalid_response")
	})

	t.Run("case folded field", func(t *testing.T) {
		body := strings.Replace(validStartBody(), `"deviceId"`, `"DeviceId"`, 1)
		c := testClient(func(*http.Request) (*http.Response, error) { return response(201, body), nil })
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "invalid_response")
	})

	t.Run("body over limit", func(t *testing.T) {
		body := bytes.Repeat([]byte(" "), maxResponseBytes+1)
		c := testClient(func(*http.Request) (*http.Response, error) { return responseBytes(201, body), nil })
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "response_too_large")
	})
}

func TestClientActivationURL(t *testing.T) {
	accepted := []string{
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate?userCode=ABCD-1234&deviceId=dev-1",
		"https://OPEN-DESIGN.ai:443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
	}
	const want = "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234"
	for _, raw := range accepted {
		got, err := ValidateActivationURL(raw, "dev-1", "ABCD-1234")
		if err != nil {
			t.Fatalf("ValidateActivationURL(%q): %v", raw, err)
		}
		if got != want {
			t.Fatalf("ValidateActivationURL(%q) = %q", raw, got)
		}
	}

	rejected := []string{
		"http://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai.evil/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234&extra=1",
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234#fragment",
		"https://user@open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai:444/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/%61ctivate?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate/?deviceId=dev-1&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-2&userCode=ABCD-1234",
		"https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=WRONG",
		"",
	}
	for _, raw := range rejected {
		got, err := ValidateActivationURL(raw, "dev-1", "ABCD-1234")
		if err == nil {
			t.Fatalf("ValidateActivationURL(%q) = %q, want rejection", raw, got)
		}
		requireErrorCode(t, err, "invalid_activation_url")
		if got != "" {
			t.Fatalf("rejected URL returned %q", got)
		}
	}
}

func TestClientTimeout(t *testing.T) {
	t.Run("deadline and headers", func(t *testing.T) {
		c := testClient(func(r *http.Request) (*http.Response, error) {
			requireNoCookie(t, r)
			requireNoRouterIdentity(t, r)
			deadline, ok := r.Context().Deadline()
			if !ok {
				t.Fatal("request has no deadline")
			}
			remaining := time.Until(deadline)
			if remaining <= 0 || remaining > 8*time.Second {
				t.Fatalf("remaining deadline = %v", remaining)
			}
			return response(201, validStartBody()), nil
		})
		if _, err := c.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
	})

	t.Run("caller deadline wins", func(t *testing.T) {
		c := testClient(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok {
				t.Fatal("request has no deadline")
			}
			if remaining := time.Until(deadline); remaining > 250*time.Millisecond || remaining <= 0 {
				t.Fatalf("caller deadline not preserved: %v", remaining)
			}
			return response(201, validStartBody()), nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		if _, err := c.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
	})

	t.Run("transport honors caller deadline", func(t *testing.T) {
		c := testClient(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := c.Start(ctx)
		requireErrorCode(t, err, "timeout")
	})

	t.Run("transport honors cancellation", func(t *testing.T) {
		started := make(chan struct{})
		c := testClient(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		_, err := c.Poll(ctx, validGrant())
		requireErrorCode(t, err, "canceled")
	})

	t.Run("body honors caller deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		c := testClient(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 201, Header: make(http.Header), Body: &blockingBody{ctx: r.Context()}}, nil
		})
		_, err := c.Start(ctx)
		requireErrorCode(t, err, "timeout")
	})

	t.Run("body honors cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{})
		c := testClient(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 201, Header: make(http.Header), Body: &blockingBody{ctx: r.Context(), started: started}}, nil
		})
		go func() {
			<-started
			cancel()
		}()
		_, err := c.Start(ctx)
		requireErrorCode(t, err, "canceled")
	})

	t.Run("body read error", func(t *testing.T) {
		c := testClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 201, Header: make(http.Header), Body: failingBody{}}, nil
		})
		_, err := c.Start(context.Background())
		requireErrorCode(t, err, "network_error")
	})

	t.Run("billing honors caller deadline", func(t *testing.T) {
		c := testClient(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		result := c.ReadBilling(ctx, billingBinding())
		for name, code := range map[string]string{
			"preflight": result.PreflightErrorCode,
			"wallet":    result.WalletErrorCode,
			"summary":   result.SummaryErrorCode,
		} {
			if code != "timeout" {
				t.Fatalf("%s error = %q, want timeout", name, code)
			}
		}
	})

	t.Run("billing requests share one deadline", func(t *testing.T) {
		var mu sync.Mutex
		deadlines := make(map[string]time.Time)
		c := testClient(func(r *http.Request) (*http.Response, error) {
			requireNoCookie(t, r)
			requireNoRouterIdentity(t, r)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				t.Fatalf("billing request missing bearer")
			}
			deadline, ok := r.Context().Deadline()
			if !ok {
				t.Fatal("billing request has no deadline")
			}
			if remaining := time.Until(deadline); remaining > 8*time.Second || remaining <= 0 {
				t.Fatalf("billing deadline = %v", remaining)
			}
			mu.Lock()
			deadlines[r.URL.EscapedPath()] = deadline
			mu.Unlock()
			switch r.URL.EscapedPath() {
			case "/api/v1/workspaces/ws-1/billing/preflight":
				return response(200, preflightBody("ws-1", "member-1", "ws-1")), nil
			case "/api/v1/workspaces/ws-1/wallet/balance":
				return response(200, walletBody("ws-1", "member-1")), nil
			case "/api/v1/billing/summary":
				return response(200, summaryBody()), nil
			default:
				t.Fatalf("unexpected path %q", r.URL.String())
				return nil, nil
			}
		})
		c.ReadBilling(context.Background(), billingBinding())
		mu.Lock()
		defer mu.Unlock()
		if len(deadlines) != 3 {
			t.Fatalf("billing deadlines = %d, want 3", len(deadlines))
		}
		var first time.Time
		for path, deadline := range deadlines {
			if first.IsZero() {
				first = deadline
				continue
			}
			if !deadline.Equal(first) {
				t.Fatalf("billing deadlines differ: %s=%v first=%v", path, deadline, first)
			}
		}
	})

	t.Run("canceled before request", func(t *testing.T) {
		called := false
		c := testClient(func(*http.Request) (*http.Response, error) {
			called = true
			return response(201, validStartBody()), nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := c.Start(ctx)
		requireErrorCode(t, err, "canceled")
		if called {
			t.Fatal("canceled start made a request")
		}
	})
}

func TestClientAuthStateProjection(t *testing.T) {
	state := AuthState{
		Provider:        "opendesign",
		ConfigRevision:  "cfg-1",
		Status:          "pending",
		BindingRevision: "",
		AccountLabel:    "P***",
		WorkspaceLabel:  "Design",
		Attempt:         &AuthAttempt{ID: "attempt-1", UserCode: "ABCD-1234", ActivationURL: "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234", ExpiresAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC), PollAfterSeconds: 2, AccountLabel: "P***", WorkspaceLabel: "Design"},
		ErrorCode:       "",
		Warnings:        []string{"w1"},
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertKeys(t, top, []string{"provider", "config_revision", "status", "binding_revision", "account_label", "workspace_label", "attempt", "error_code", "warnings"})
	var attempt map[string]json.RawMessage
	if err := json.Unmarshal(top["attempt"], &attempt); err != nil {
		t.Fatalf("decode attempt: %v", err)
	}
	assertKeys(t, attempt, []string{"id", "user_code", "activation_url", "expires_at", "poll_after_seconds", "account_label", "workspace_label"})
	if string(top["attempt"]) == "null" {
		t.Fatal("attempt encoded as null")
	}
	state.Attempt = nil
	raw, err = json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal nil attempt: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"attempt":null`)) {
		t.Fatalf("nil attempt = %s", raw)
	}
}

func assertKeys(t *testing.T, got map[string]json.RawMessage, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("keys = %v, want %v", mapKeys(got), want)
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			t.Fatalf("missing key %q in %v", key, mapKeys(got))
		}
	}
}

func mapKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	return out
}

func TestClientRequests(t *testing.T) {
	var mu sync.Mutex
	var requests []*http.Request
	c := testClient(func(r *http.Request) (*http.Response, error) {
		requireNoCookie(t, r)
		requireNoRouterIdentity(t, r)
		mu.Lock()
		requests = append(requests, r.Clone(r.Context()))
		mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/cli/device-authorizations":
			return response(201, validStartBody()), nil
		case strings.HasSuffix(r.URL.Path, "/token"):
			return response(200, `{"status":"approved","controlKey":"ctl-synthetic","runtimeKey":"runtime-synthetic"}`), nil
		case r.URL.Path == "/api/v1/workspaces/current":
			return response(200, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design","personalMembershipTier":"go"}`), nil
		case r.URL.Path == "/api/v1/workspaces/ws-1/billing/preflight":
			return response(200, preflightBody("ws-1", "member-1", "ws-1")), nil
		case r.URL.Path == "/api/v1/workspaces/ws-1/wallet/balance":
			return response(200, walletBody("ws-1", "member-1")), nil
		case r.URL.Path == "/api/v1/billing/summary":
			return response(200, summaryBody()), nil
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	})
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Poll(context.Background(), validGrant()); err != nil {
		t.Fatal(err)
	}
	workspace, err := c.CurrentWorkspace(context.Background(), "ctl-synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if workspace.WorkspaceID != "ws-1" || workspace.MemberID != "member-1" || workspace.UserID != "" {
		t.Fatalf("workspace = %#v", workspace)
	}
	if workspace.WorkspaceLabel != "Design" {
		t.Fatalf("workspace label = %q", workspace.WorkspaceLabel)
	}
	c.ReadBilling(context.Background(), billingBinding())

	mu.Lock()
	defer mu.Unlock()
	allowed := map[string]bool{
		"POST /api/v1/cli/device-authorizations":             true,
		"POST /api/v1/cli/device-authorizations/dev-1/token": true,
		"GET /api/v1/workspaces/current":                     true,
		"GET /api/v1/workspaces/ws-1/billing/preflight":      true,
		"GET /api/v1/workspaces/ws-1/wallet/balance":         true,
		"GET /api/v1/billing/summary":                        true,
	}
	for _, r := range requests {
		if r.URL.Scheme != "https" || r.URL.Host != "amr-api.open-design.ai" {
			t.Fatalf("unexpected origin %s", r.URL.String())
		}
		key := r.Method + " " + r.URL.EscapedPath()
		if !allowed[key] {
			t.Fatalf("undeclared endpoint %s", key)
		}
		if strings.Contains(r.URL.Path, "chat") || strings.Contains(r.URL.Path, "completions") || strings.Contains(r.URL.Path, "responses") {
			t.Fatalf("model endpoint requested: %s", r.URL.String())
		}
		auth := r.Header.Get("Authorization")
		switch {
		case strings.HasSuffix(r.URL.Path, "/device-authorizations") || strings.HasSuffix(r.URL.Path, "/token"):
			if auth != "" {
				t.Fatalf("device request carried Authorization")
			}
		default:
			if auth != "Bearer ctl-synthetic" {
				t.Fatalf("control request Authorization = %q", auth)
			}
		}
	}
	if len(requests) != 6 {
		t.Fatalf("request count = %d, want 6", len(requests))
	}
}

func TestClientWorkspaceCurrent(t *testing.T) {
	read := func(t *testing.T, body string) (Workspace, error) {
		t.Helper()
		c := testClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/v1/workspaces/current" {
				t.Fatalf("unexpected path %q", r.URL.String())
			}
			return response(200, body), nil
		})
		return c.CurrentWorkspace(context.Background(), "ctl-synthetic")
	}

	t.Run("evidenced shape without user identity", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design","personalMembershipTier":"go"}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		if workspace.WorkspaceID != "ws-1" || workspace.MemberID != "member-1" || workspace.UserID != "" {
			t.Fatalf("workspace = %#v", workspace)
		}
		if workspace.WorkspaceLabel != "Design" || workspace.AccountLabel != "OpenDesign account" {
			t.Fatalf("labels = %q / %q", workspace.AccountLabel, workspace.WorkspaceLabel)
		}
	})

	t.Run("email-bearing workspace name is masked", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"person@example.invalid","personalMembershipTier":"go"}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.AccountLabel, "person@example.invalid", "ws-1", "member-1")
		requireSafeLabel(t, workspace.WorkspaceLabel, "person@example.invalid", "ws-1", "member-1")
		if !strings.Contains(workspace.WorkspaceLabel, "***@example.invalid") {
			t.Fatalf("workspace label did not retain a masked email shape: %q", workspace.WorkspaceLabel)
		}
	})

	t.Run("optional user metadata is masked when present", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design","user":{"id":"user-1","email":"person@example.invalid","name":"Person"}}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.AccountLabel, "person@example.invalid", "user-1", "ws-1", "member-1")
		if workspace.AccountLabel == "OpenDesign account" {
			t.Fatalf("optional user metadata was not used for the label")
		}
	})

	t.Run("account email is masked", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design","user":{"id":"user-1","email":"person@example.invalid"}}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.AccountLabel, "person@example.invalid", "user-1", "ws-1", "member-1")
		if !strings.Contains(workspace.AccountLabel, "***@example.invalid") {
			t.Fatalf("account label did not retain a masked email shape: %q", workspace.AccountLabel)
		}
	})

	t.Run("multiple email labels are fully masked", func(t *testing.T) {
		const (
			alice = "alice@example.invalid"
			bob   = "bob@example.invalid"
			carol = "carol@example.invalid"
			dave  = "dave@example.invalid"
			erin  = "erin@example.invalid"
		)
		workspaceName := alice + "|" + bob + "; " + carol + ", " + dave + "/" + erin
		accountEmail := alice + "|" + bob
		workspace, err := read(t, fmt.Sprintf(
			`{"activeWorkspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":%q,"user":{"id":"user-1","email":%q}}`,
			workspaceName, accountEmail,
		))
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.WorkspaceLabel, alice, bob, carol, dave, erin, "ws-1", "member-1", "user-1")
		requireSafeLabel(t, workspace.AccountLabel, alice, bob, "ws-1", "member-1", "user-1")
		if got := strings.Count(workspace.WorkspaceLabel, "***@"); got != 5 {
			t.Fatalf("workspace label masked %d emails, want 5: %q", got, workspace.WorkspaceLabel)
		}
		if got := strings.Count(workspace.AccountLabel, "***@"); got != 2 {
			t.Fatalf("account label masked %d emails, want 2: %q", got, workspace.AccountLabel)
		}
	})

	t.Run("ambiguous adjacent email labels use the generic fallback", func(t *testing.T) {
		const (
			alice = "alice@example.invalid"
			bob   = "bob@example.invalid"
		)
		adjacent := alice + bob
		workspace, err := read(t, fmt.Sprintf(
			`{"activeWorkspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":%q,"user":{"id":"user-1","email":%q}}`,
			adjacent, adjacent,
		))
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.WorkspaceLabel, alice, bob, "ws-1", "member-1", "user-1")
		requireSafeLabel(t, workspace.AccountLabel, alice, bob, "ws-1", "member-1", "user-1")
		if workspace.WorkspaceLabel != "OpenDesign workspace" || workspace.AccountLabel != "OpenDesign account" {
			t.Fatalf("labels = %q / %q, want generic fallbacks", workspace.AccountLabel, workspace.WorkspaceLabel)
		}
	})

	t.Run("id-bearing workspace name is excluded", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"ws-1 / member-1","workspaceType":"personal"}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		requireSafeLabel(t, workspace.WorkspaceLabel, "ws-1", "member-1")
		if workspace.WorkspaceLabel != "Personal workspace" {
			t.Fatalf("workspace label = %q", workspace.WorkspaceLabel)
		}
	})

	t.Run("conflicting member ids", func(t *testing.T) {
		_, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceMemberId":"member-1","membership":{"workspaceMemberId":"member-2"}}`)
		requireErrorCode(t, err, "invalid_response")
	})

	t.Run("distinct optional user ids do not prevent workspace resolution", func(t *testing.T) {
		workspace, err := read(t, `{"activeWorkspaceId":"ws-1","workspaceMemberId":"member-1","userId":"user-1","appUserId":"app-1","user":{"id":"user-2","appUserId":"app-2"}}`)
		if err != nil {
			t.Fatalf("CurrentWorkspace: %v", err)
		}
		if workspace.WorkspaceID != "ws-1" || workspace.MemberID != "member-1" || workspace.UserID != "" {
			t.Fatalf("workspace = %#v", workspace)
		}
	})

	t.Run("case folded field", func(t *testing.T) {
		_, err := read(t, `{"activeWorkspaceId":"ws-1","WorkspaceMemberId":"member-1"}`)
		requireErrorCode(t, err, "invalid_response")
	})

	t.Run("unicode folded nested known field", func(t *testing.T) {
		_, err := read(t, `{"activeWorkspaceId":"ws-1","membership":{"work\u017fpaceMemberId":"member-1"}}`)
		requireErrorCode(t, err, "invalid_response")
	})
}

func requireSafeLabel(t *testing.T, label string, banned ...string) {
	t.Helper()
	if label == "" {
		t.Fatal("label is empty")
	}
	for _, value := range banned {
		if strings.Contains(label, value) {
			t.Fatalf("label %q contains %q", label, value)
		}
	}
}

func TestValidateActivationURLEncodedValues(t *testing.T) {
	deviceID := "dev 1/+"
	userCode := "AB CD"
	raw := "https://open-design.ai/cloud/cli/activate?deviceId=" + url.QueryEscape(deviceID) + "&userCode=" + url.QueryEscape(userCode)
	got, err := ValidateActivationURL(raw, deviceID, userCode)
	if err != nil {
		t.Fatalf("ValidateActivationURL: %v", err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse canonical: %v", err)
	}
	if parsed.Query().Get("deviceId") != deviceID || parsed.Query().Get("userCode") != userCode {
		t.Fatalf("canonical query = %q", parsed.RawQuery)
	}
}
