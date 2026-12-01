package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/opendesign"
)

const (
	quotaAuthBaseRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	quotaAuthAttemptID    = "cccccccccccccccccccccccccccccccc"
	quotaAuthBindingID    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// quotaAuthStateFixture is a maximal public projection: attempt and top-level
// binding labels must stay in separate fields, and no Core-only value exists.
func quotaAuthStateFixture() opendesign.AuthState {
	return opendesign.AuthState{
		Provider:        "account-1",
		ConfigRevision:  quotaAuthBaseRevision,
		Status:          opendesign.AuthStatusAwaitingBinding,
		BindingRevision: quotaAuthBindingID,
		AccountLabel:    "A***z",
		WorkspaceLabel:  "Design team",
		Attempt: &opendesign.AuthAttempt{
			ID:               quotaAuthAttemptID,
			UserCode:         "ABCD-EFGH",
			ActivationURL:    "https://open-design.ai/cloud/cli/activate?deviceId=device-1&userCode=ABCD-EFGH",
			ExpiresAt:        time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC),
			PollAfterSeconds: 2,
			AccountLabel:     "A***z",
			WorkspaceLabel:   "Design team",
		},
		ErrorCode: "",
		Warnings:  []string{},
	}
}

// quotaAuthSpy records only how many operations reached the Core callbacks.
type quotaAuthSpy struct {
	calls int
	state opendesign.AuthState
	err   error
}

func (s *quotaAuthSpy) api() QuotaAuthAPI {
	track := func() (opendesign.AuthState, error) {
		s.calls++
		return s.state, s.err
	}
	return QuotaAuthAPI{
		Status: func(context.Context, string) (opendesign.AuthState, error) { return track() },
		Start: func(context.Context, string, string) (opendesign.AuthState, error) {
			return track()
		},
		Poll: func(context.Context, string, string) (opendesign.AuthState, error) { return track() },
		Confirm: func(context.Context, string, string, string) (opendesign.AuthState, error) {
			return track()
		},
		Cancel: func(context.Context, string, string) (opendesign.AuthState, error) {
			return track()
		},
		Remove: func(context.Context, string, string) (opendesign.AuthState, error) {
			return track()
		},
	}
}

func quotaAuthRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func paddedQuotaAuthBody(t *testing.T, size int) string {
	t.Helper()
	body := `{"config_revision":"` + quotaAuthBaseRevision + `"}`
	if len(body) > size {
		t.Fatalf("base body already %d bytes", len(body))
	}
	return body + strings.Repeat(" ", size-len(body))
}

// TestQuotaAuthBoundary proves every refusal happens before the Core callback,
// so an unauthenticated, malformed or oversized request cannot touch the
// authorization state machine.
func TestQuotaAuthBoundary(t *testing.T) {
	base := "/api/v3/providers/account-1/quota-auth"
	for _, tc := range []struct {
		name     string
		method   string
		path     string
		body     string
		host     string
		origin   string
		noToken  bool
		noType   bool
		want     int
		wantCall bool
		allow    string
	}{
		{name: "status", method: "GET", path: base, want: 200, wantCall: true},
		{name: "remove", method: "DELETE", path: base, body: `{"binding_revision":"` + quotaAuthBindingID + `"}`, want: 200, wantCall: true},
		{name: "start", method: "POST", path: base + "/start", body: `{"config_revision":"` + quotaAuthBaseRevision + `"}`, want: 200, wantCall: true},
		{name: "poll", method: "POST", path: base + "/poll", body: `{"attempt_id":"` + quotaAuthAttemptID + `"}`, want: 200, wantCall: true},
		{name: "confirm", method: "POST", path: base + "/confirm", body: `{"attempt_id":"` + quotaAuthAttemptID + `","config_revision":"` + quotaAuthBaseRevision + `"}`, want: 200, wantCall: true},
		{name: "cancel", method: "POST", path: base + "/cancel", body: `{"attempt_id":"` + quotaAuthAttemptID + `"}`, want: 200, wantCall: true},
		{name: "unauthorized", method: "GET", path: base, noToken: true, want: 401},
		{name: "bad host", method: "GET", path: base, host: "localhost:8788", want: 403},
		{name: "foreign origin", method: "GET", path: base, origin: "https://evil.example", want: 403},
		{name: "encoded provider", method: "GET", path: "/api/v3/providers/%61ccount-1/quota-auth", want: 404},
		{name: "query", method: "GET", path: base + "?attempt=1", want: 404},
		{name: "trailing slash", method: "GET", path: base + "/", want: 404},
		{name: "unknown action", method: "GET", path: base + "/revoke", want: 404},
		{name: "unknown provider", method: "GET", path: "/api/v3/providers/Account/quota-auth", want: 404},
		{name: "post status", method: "POST", path: base, body: `{}`, want: 405, allow: "GET, DELETE"},
		{name: "get start", method: "GET", path: base + "/start", want: 405, allow: "POST"},
		{name: "put start", method: "PUT", path: base + "/start", body: `{}`, want: 405, allow: "POST"},
		{name: "get body", method: "GET", path: base, body: `{}`, want: 400},
		{name: "no content type", method: "POST", path: base + "/start", body: `{"config_revision":"` + quotaAuthBaseRevision + `"}`, noType: true, want: 400},
		{name: "unknown field", method: "POST", path: base + "/start", body: `{"config_revision":"` + quotaAuthBaseRevision + `","extra":1}`, want: 400},
		{name: "duplicate key", method: "POST", path: base + "/start", body: `{"config_revision":"` + quotaAuthBaseRevision + `","config_revision":"` + quotaAuthBaseRevision + `"}`, want: 400},
		{name: "missing field", method: "POST", path: base + "/start", body: `{}`, want: 400},
		{name: "null field", method: "POST", path: base + "/start", body: `{"config_revision":null}`, want: 400},
		{name: "bad revision", method: "POST", path: base + "/start", body: `{"config_revision":"not-a-revision"}`, want: 400},
		{name: "bad attempt", method: "POST", path: base + "/poll", body: `{"attempt_id":"../x"}`, want: 400},
		{name: "remove missing revision", method: "DELETE", path: base, body: `{}`, want: 400},
		{name: "remove unknown field", method: "DELETE", path: base, body: `{"binding_revision":"` + quotaAuthBindingID + `","x":"y"}`, want: 400},
		{name: "oversized", method: "POST", path: base + "/confirm", body: strings.Repeat(" ", 4097), want: 413},
		{name: "exact limit", method: "POST", path: base + "/start", body: paddedQuotaAuthBody(t, 4096), want: 200, wantCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &quotaAuthSpy{state: quotaAuthStateFixture()}
			h := WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), spy.api())
			r := quotaAuthRequest(tc.method, tc.path, tc.body)
			if tc.host != "" {
				r.Host = tc.host
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.noToken {
				r.Header.Del("Authorization")
			}
			if tc.noType {
				r.Header.Del("Content-Type")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.allow != "" && w.Header().Get("Allow") != tc.allow {
				t.Fatalf("Allow=%q want=%q", w.Header().Get("Allow"), tc.allow)
			}
			if called := spy.calls == 1; called != tc.wantCall {
				t.Fatalf("callback called=%v want=%v", called, tc.wantCall)
			}
		})
	}
}

// TestQuotaAuthProjection keeps the public body to the nine safe fields and
// refuses an over-bound projection without echoing any of it.
func TestQuotaAuthProjection(t *testing.T) {
	spy := &quotaAuthSpy{state: quotaAuthStateFixture()}
	h := WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), spy.api())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, quotaAuthRequest("GET", "/api/v3/providers/account-1/quota-auth", ""))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("projection headers/status: %d %v", w.Code, w.Header())
	}
	if w.Body.Len() > 65536 {
		t.Fatalf("projection %d bytes", w.Body.Len())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	keys := []string{"provider", "config_revision", "status", "binding_revision", "account_label", "workspace_label", "attempt", "error_code", "warnings"}
	if len(body) != len(keys) {
		t.Fatalf("projection keys=%d body=%s", len(body), w.Body.String())
	}
	for _, key := range keys {
		if _, ok := body[key]; !ok {
			t.Fatalf("missing projected key %q", key)
		}
	}
	var attempt map[string]json.RawMessage
	if err := json.Unmarshal(body["attempt"], &attempt); err != nil || len(attempt) != 7 {
		t.Fatalf("attempt projection=%s err=%v", body["attempt"], err)
	}
	for _, secret := range []string{"controlKey", "control_key", "deviceSecret", "device_secret", "runtimeKey", "runtime_key", "email", "@"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("projection leaked %q: %s", secret, w.Body.String())
		}
	}

	// A write response uses the same projection, and an error body carries only
	// the fixed code.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, quotaAuthRequest("POST", "/api/v3/providers/account-1/quota-auth/start", `{"config_revision":"`+quotaAuthBaseRevision+`"}`))
	if w.Code != 200 || w.Body.Len() > 65536 {
		t.Fatalf("write projection=%d %d bytes", w.Code, w.Body.Len())
	}
	for _, secret := range []string{"controlKey", "deviceSecret", "runtimeKey", "email", "@"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("write projection leaked %q: %s", secret, w.Body.String())
		}
	}
	// Snapshots and configuration reads never gain the authorization state.
	for _, path := range []string{"/api/v3/snapshot"} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, quotaAuthRequest("GET", path, ""))
		if w.Code != 200 || strings.Contains(w.Body.String(), "quota-auth") || strings.Contains(w.Body.String(), quotaAuthAttemptID) {
			t.Fatalf("%s exposed authorization state: %d", path, w.Code)
		}
	}

	// An oversized projection is refused as unavailable, never truncated.
	huge := quotaAuthStateFixture()
	for i := 0; i < 70; i++ {
		huge.Warnings = append(huge.Warnings, strings.Repeat("w", 1024))
	}
	spy = &quotaAuthSpy{state: huge}
	h = WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), spy.api())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, quotaAuthRequest("GET", "/api/v3/providers/account-1/quota-auth", ""))
	if w.Code != 503 || strings.Contains(w.Body.String(), "wwww") {
		t.Fatalf("oversized projection=%d %s", w.Code, w.Body.String())
	}
}

// TestQuotaAuthProjectionKeepsWarningsArray proves every successful operation
// emits a JSON array for the public warnings field. A nil internal slice means
// "no warnings"; the wire must not turn it into null, because the GUI decoder
// rejects a non-array and would fail a successful removal.
func TestQuotaAuthProjectionKeepsWarningsArray(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body string }{
		{"status", "GET", "/api/v3/providers/account-1/quota-auth", ""},
		{"start", "POST", "/api/v3/providers/account-1/quota-auth/start", `{"config_revision":"` + quotaAuthBaseRevision + `"}`},
		{"poll", "POST", "/api/v3/providers/account-1/quota-auth/poll", `{"attempt_id":"` + quotaAuthAttemptID + `"}`},
		{"confirm", "POST", "/api/v3/providers/account-1/quota-auth/confirm", `{"attempt_id":"` + quotaAuthAttemptID + `","config_revision":"` + quotaAuthBaseRevision + `"}`},
		{"cancel", "POST", "/api/v3/providers/account-1/quota-auth/cancel", `{"attempt_id":"` + quotaAuthAttemptID + `"}`},
		{"remove", "DELETE", "/api/v3/providers/account-1/quota-auth", `{"binding_revision":"` + quotaAuthBindingID + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, warnings := range [][]string{nil, {}} {
				state := quotaAuthStateFixture()
				state.Warnings = warnings
				if tc.name == "remove" {
					// Remove returns the post-teardown projection with no attempt.
					state.Status, state.BindingRevision, state.Attempt = opendesign.AuthStatusNone, "", nil
					state.AccountLabel, state.WorkspaceLabel = "", ""
				}
				spy := &quotaAuthSpy{state: state}
				h := WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), spy.api())
				w := httptest.NewRecorder()
				h.ServeHTTP(w, quotaAuthRequest(tc.method, tc.path, tc.body))
				if w.Code != 200 {
					t.Fatalf("%s status=%d body=%s", tc.name, w.Code, w.Body.String())
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("%s body=%s err=%v", tc.name, w.Body.String(), err)
				}
				var projected []string
				if err := json.Unmarshal(body["warnings"], &projected); err != nil || projected == nil {
					t.Fatalf("%s warnings=%s err=%v", tc.name, body["warnings"], err)
				}
				if !strings.Contains(w.Body.String(), `"warnings":[`) {
					t.Fatalf("%s warnings shape=%s", tc.name, w.Body.String())
				}
			}
		})
	}
}

// TestQuotaAuthErrorMapping fixes the HTTP status of every Core failure and
// proves an upstream 401 is never replayed as a Core Bearer failure.
func TestQuotaAuthErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"provider missing", &ConfigError{Status: 404, Code: "provider_not_found"}, 404, "provider_not_found"},
		{"unsupported", &ConfigError{Status: 404, Code: "quota_auth_unsupported"}, 404, "quota_auth_unsupported"},
		{"revision", &ConfigError{Status: 409, Code: "config_changed"}, 409, "config_changed"},
		{"credential", &ConfigError{Status: 409, Code: "credential_unavailable"}, 409, "credential_unavailable"},
		{"unavailable", &ConfigError{Status: 503, Code: "quota_auth_unavailable"}, 503, "quota_auth_unavailable"},
		{"upstream 401", &opendesign.Error{Code: opendesign.CodeAuthRequired}, 503, "quota_auth_unavailable"},
		{"upstream 403", &opendesign.Error{Code: opendesign.CodeForbidden}, 503, "quota_auth_unavailable"},
		{"not found", &opendesign.Error{Code: opendesign.CodeNotFound}, 409, "binding_not_found"},
		{"expired", &opendesign.Error{Code: opendesign.CodeAuthorizationExpired}, 409, "authorization_expired"},
		{"busy", &opendesign.Error{Code: opendesign.CodeAuthorizationBusy}, 503, "authorization_busy"},
		{"vendor prose", errors.New("Bearer SECRET-VENDOR-PROSE"), 503, "quota_auth_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &quotaAuthSpy{state: quotaAuthStateFixture(), err: tc.err}
			h := WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), spy.api())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, quotaAuthRequest("GET", "/api/v3/providers/account-1/quota-auth", ""))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("mapping=%d %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "SECRET") {
				t.Fatal("error body echoed upstream prose")
			}
		})
	}
}

// TestQuotaAuthUnavailable proves the routes fail closed before the feature is
// wired, and that a disabled Core never calls a nil callback.
func TestQuotaAuthUnavailable(t *testing.T) {
	h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, quotaAuthRequest("GET", "/api/v3/providers/account-1/quota-auth", ""))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "quota_auth_unavailable") {
		t.Fatalf("disabled handler=%d %s", w.Code, w.Body.String())
	}

	var calls int
	partial := QuotaAuthAPI{Status: func(context.Context, string) (opendesign.AuthState, error) {
		calls++
		return quotaAuthStateFixture(), nil
	}}
	h = WithQuotaAuth(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), partial)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, quotaAuthRequest("POST", "/api/v3/providers/account-1/quota-auth/start", `{"config_revision":"`+quotaAuthBaseRevision+`"}`))
	if w.Code != 503 || calls != 0 {
		t.Fatalf("missing callback=%d calls=%d", w.Code, calls)
	}
	if fmt.Sprint(w.Body.String()) == "" {
		t.Fatal("missing fixed error body")
	}
}
