package gateway

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// TestHTTPFailureProjectionGatewayReads exercises the ordinary non-stream
// conversation rejection reader through Relay. The result must match the Go
// reader's finite evidence, and a stream rejection must keep the Go reader's
// first-frame semantics.
func TestHTTPFailureProjectionGatewayReads(t *testing.T) {
	const sentinel = "TEST_ONLY_HTTP_FAILURE_PROJECTION_SENTINEL"
	for _, tc := range []struct {
		name       string
		upstream   protocol.ID
		stream     bool
		status     int
		body       string
		wantStatus int
		wantCode   string
		wantClass  upstream.FailureClass
		wantQuota  bool
	}{
		{
			name: "chat nonstream", upstream: protocol.OpenAIChat,
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":"insufficient_quota","message":"` + sentinel + `"},"usage":{"prompt_tokens":7}}`,
			wantStatus: http.StatusTooManyRequests, wantCode: CodeUpstreamRateLimited,
			wantClass: upstream.FailureRateLimit, wantQuota: true,
		},
		{
			name: "messages nonstream", upstream: protocol.AnthropicMessages,
			status:     http.StatusServiceUnavailable,
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"` + sentinel + `"}}`,
			wantStatus: http.StatusBadGateway, wantCode: CodeUpstreamUnavailable,
			wantClass: upstream.FailureTemporary,
		},
		{
			name: "chat stream stays Go", upstream: protocol.OpenAIChat, stream: true,
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":"insufficient_quota","message":"` + sentinel + `"},"usage":{"prompt_tokens":7}}`,
			wantStatus: http.StatusTooManyRequests, wantCode: CodeUpstreamRateLimited,
			wantClass: upstream.FailureRateLimit, wantQuota: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := nativeFailureProjectionClassifier(t, tc.upstream)
			var messages []string
			recorder := httptest.NewRecorder()
			result, err := Relay(t.Context(), recorder, &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Retry-After": {"7"}, "Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}, RelayOptions{
				RequestID:         testRequestID,
				ProviderID:        "relay-a",
				ExpectedStream:    tc.stream,
				ClientProtocol:    protocol.OpenAIChat,
				UpstreamProtocol:  tc.upstream,
				FailureClassifier: classifier,
				OnUpstreamFailure: func(message string) { messages = append(messages, message) },
			})
			var relayErr *RelayError
			if !errors.As(err, &relayErr) || relayErr.Code != tc.wantCode {
				t.Fatalf("relay error = %v, want code %s", err, tc.wantCode)
			}
			if recorder.Code != tc.wantStatus || result.DownstreamStatus != tc.wantStatus || result.UpstreamStatus != tc.status {
				t.Fatalf("status recorder=%d result=%d upstream=%d, want %d/%d/%d", recorder.Code, result.DownstreamStatus, result.UpstreamStatus, tc.wantStatus, tc.wantStatus, tc.status)
			}
			if tc.status == http.StatusTooManyRequests && recorder.Header().Get("Retry-After") != "7" {
				t.Fatalf("Retry-After = %q, want 7", recorder.Header().Get("Retry-After"))
			}
			if result.Failure.Class != tc.wantClass || result.QuotaSignal() != tc.wantQuota {
				t.Fatalf("failure = %+v quota=%t, want class %v quota=%t", result.Failure, result.QuotaSignal(), tc.wantClass, tc.wantQuota)
			}
			if len(messages) != 1 || messages[0] != sentinel {
				t.Fatalf("transient messages = %v", messages)
			}
			if bytes.Contains(recorder.Body.Bytes(), []byte(sentinel)) || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("seam leaked upstream text: body=%s err=%v", recorder.Body.Bytes(), err)
			}
		})
	}
}
