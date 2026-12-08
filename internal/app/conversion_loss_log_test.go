package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/strictselection"
)

const privateHint = "SYNTHETIC_PRIVATE_CACHE_KEY"

func assertConversionLog(t *testing.T, logs *bytes.Buffer, wantLosses []string, wantField, wantCode string) {
	t.Helper()
	var event struct {
		ConversionLosses []string `json:"conversion_losses"`
		ErrorField       string   `json:"error_field"`
		ErrorCode        string   `json:"error_code"`
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("request log is not JSON: %v\n%s", err, logs.String())
	}
	if !slices.Equal(event.ConversionLosses, wantLosses) {
		t.Errorf("conversion_losses = %v, want %v", event.ConversionLosses, wantLosses)
	}
	if event.ErrorField != wantField || wantCode != "" && event.ErrorCode != wantCode {
		t.Errorf("error_field/error_code = %q/%q, want field %q and code %q (if set)", event.ErrorField, event.ErrorCode, wantField, wantCode)
	}
	if strings.Contains(logs.String(), privateHint) {
		t.Error("request log contains client input")
	}
}

func TestRequestLogConversionLossesOnSentFallbacks(t *testing.T) {
	const body = `{"model":"build","input":"hi","prompt_cache_key":"` + privateHint + `"}`
	for _, tc := range []struct {
		name       string
		messages   []string
		cooling    bool
		wantSends  []string
		wantLosses []string
	}{
		{"failed fallbacks deduplicate", []string{"b", "c"}, false, []string{"a.invalid", "b.invalid", "c.invalid"}, []string{"hint_field"}},
		{"cooled start is not sent", []string{"a"}, true, []string{"b.invalid", "c.invalid"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}, {Provider: "b"}, {Provider: "c"}}, nil, 3)
			for _, provider := range tc.messages {
				allocationMainProviderProtocol(&doc, provider, protocol.AnthropicMessages)
			}
			f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
			var sends []string
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				sends = append(sends, r.URL.Host)
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			})
			if tc.cooling {
				f.cooling("a", "60")
			}
			var logs bytes.Buffer
			f.d.logger = newRequestLogger(&logs)
			w := httptest.NewRecorder()
			rc := configured.RequestContext{Resource: "openai-responses", Protocol: protocol.OpenAIResponses}
			err := f.d.DispatchRequest(t.Context(), w, rc, sessionHeader("conversion-loss"), json.RawMessage(body))
			if err == nil || w.Code != http.StatusBadGateway || !slices.Equal(sends, tc.wantSends) {
				t.Fatalf("status=%d err=%v sends=%v, want %v", w.Code, err, sends, tc.wantSends)
			}
			assertConversionLog(t, &logs, tc.wantLosses, "", "")
		})
	}
}

func TestStrictRequestLogConversionDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, extra, wantField string
		status, sends          int
		wantLosses             []string
		sentStripped           bool
	}{
		{"failed send", `"prompt_cache_key":"` + privateHint + `"`, "", http.StatusBadGateway, 1, []string{"hint_field"}, false},
		{"known field refusal", `"previous_response_id":"` + privateHint + `"`, "previous_response_id", http.StatusBadRequest, 0, nil, false},
		// C4b strips an unknown sibling instead of refusing it. This strict
		// fixture crosses wires through the FFI v2 bridge, which does not carry
		// the new Rust loss enum, so only the stripped send and the absence of
		// the client key in the log are asserted here.
		{"unknown field stripped", `"` + privateHint + `":true`, "", http.StatusBadGateway, 1, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1)
			allocationMainProviderProtocol(&doc, "a", protocol.AnthropicMessages)
			f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
			var sentBody []byte
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				sentBody, _ = io.ReadAll(r.Body)
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			})
			a := strictselection.NewAuthority()
			pair, err := a.Register("synthetic-opencode", "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "a", "build", f.runtime.Load()); err != nil {
				t.Fatal(err)
			}
			claim, err := a.Claim(t.Context(), pair.Capability, strictselection.ClaimInput{
				Session: "strict-session", HumanRoot: "prompt-1", Endpoint: "build", Model: "build",
			}, f.d)
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			f.d.logger = newRequestLogger(&logs)
			h := &dataHandler{runtime: f.runtime, dispatcher: f.d, strict: a, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8)}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"build","input":"hi",`+tc.extra+`}`))
			req.Host = h.hostPort
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer synthetic-token")
			req.Header.Set("X-ModelRouter-Strict-Handle", claim.Handle)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if sends := f.transport.count("a.invalid"); w.Code != tc.status || sends != tc.sends {
				t.Fatalf("status=%d sends=%d, want %d/%d: %s", w.Code, sends, tc.status, tc.sends, w.Body.String())
			}
			if tc.sentStripped && bytes.Contains(sentBody, []byte(privateHint)) {
				t.Errorf("sent body retained the unknown field: %s", sentBody)
			}
			wantCode := ""
			if tc.wantField != "" {
				wantCode = "unsupported_feature"
				if !strings.Contains(w.Body.String(), tc.wantField) || strings.Contains(w.Body.String(), privateHint) {
					t.Errorf("response did not name only the safe field: %s", w.Body.String())
				}
			}
			assertConversionLog(t, &logs, tc.wantLosses, tc.wantField, wantCode)
		})
	}
}
