package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/strictselection"
)

func httpFailureSeamResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"7"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// TestHTTPFailureProjectionStrictRead exercises the strict non-stream
// conversation rejection read. The frozen non-stream mode uses the Rust
// projection; a stream refusal keeps the Go reader.
func TestHTTPFailureProjectionStrictRead(t *testing.T) {
	const sentinel = "TEST_ONLY_STRICT_HTTP_FAILURE_SENTINEL"
	body := `{"error":{"code":"insufficient_quota","message":"` + sentinel + `"},"usage":{"prompt_tokens":7}}`
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{name: "nonstream"},
		{name: "stream refusal untouched", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _, _, runtime := hotHarnessRT(t, seams{
				resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
				roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
					return httpFailureSeamResponse(http.StatusTooManyRequests, body), nil
				}),
			})
			a := strictselection.NewAuthority()
			pair, err := a.Register("opencode-1", "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
				t.Fatal(err)
			}
			claimed := strictClaim(t, a, pair, "prompt-1", d)
			requestBody := strictTestBody()
			if tc.stream {
				requestBody = json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic strict prompt"}],"stream":true}`)
			}
			recorder := httptest.NewRecorder()
			_ = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), requestBody, a, claimed.Handle)
			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("client status = %d, want 429: %s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), sentinel) {
				t.Fatalf("strict read leaked upstream text: %s", recorder.Body.String())
			}
		})
	}
}

// TestHTTPFailureProjectionFailoverRead runs the early failover read in the
// frozen non-stream mode and in streaming mode.
func TestHTTPFailureProjectionFailoverRead(t *testing.T) {
	const sentinel = "TEST_ONLY_FAILOVER_HTTP_FAILURE_SENTINEL"
	body := `{"error":{"code":"insufficient_quota","message":"` + sentinel + `"},"usage":{"prompt_tokens":7}}`
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{name: "nonstream"},
		{name: "stream refusal untouched", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := attemptDispatcher(t, 1, hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return httpFailureSeamResponse(http.StatusTooManyRequests, body), nil
			}))
			recorder := httptest.NewRecorder()
			raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"}],"stream":false}`)
			if tc.stream {
				raw = json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"}],"stream":true}`)
			}
			_ = d.DispatchRequest(context.Background(), recorder, configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, http.Header{"X-Session-Id": {"synthetic-failover-session"}}, raw)
			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("client status = %d, want 429: %s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), sentinel) {
				t.Fatalf("failover read leaked upstream text: %s", recorder.Body.String())
			}
		})
	}
}
