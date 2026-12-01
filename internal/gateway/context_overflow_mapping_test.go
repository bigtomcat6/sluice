package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

const contextOverflowPrivate = "SYNTHETIC_CONTEXT_PRIVATE"

const (
	genericRejectionMessage = "上游拒绝了该请求，请检查请求内容"
	contextOverflowMessage  = "上游上下文长度超过限制，请缩短输入后重试"
)

// contextOverflowRelayOptions keeps the Chat client so the local error body is
// the stable Chat envelope, while the frozen upstream protocol selects the
// classifier that must recognize context evidence.
func contextOverflowRelayOptions(stream bool, upstreamProtocol protocol.ID, api string) RelayOptions {
	options := RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "a",
		ExpectedStream:   stream,
		ClientProtocol:   protocol.OpenAIChat,
		UpstreamProtocol: upstreamProtocol,
	}
	if api != "" {
		options.FailureClassifier = upstream.NewFailureClassifier(configured.ProviderSpec{API: api})
	}
	return options
}

type contextOverflowEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

func contextOverflowRelay(t *testing.T, status int, body string, options RelayOptions) (RelayResult, contextOverflowEnvelope, *httptest.ResponseRecorder) {
	t.Helper()
	recorder := httptest.NewRecorder()
	response := &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	result, _ := Relay(context.Background(), recorder, response, options)
	var envelope contextOverflowEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("local error envelope: %s", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), contextOverflowPrivate) {
		t.Fatal("private upstream text reached the client")
	}
	return result, envelope, recorder
}

func TestContextOverflowClientStatusAndCode(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name         string
			status       int
			body         string
			upstream     protocol.ID
			api          string
			wantStatus   int
			wantCode     string
			wantClass    upstream.FailureClass
			wantEvidence upstream.FailureEvidence
			wantMessage  string
		}{
			{
				name:     "ambiguous 413 stays a generic rejection",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"message":"unrelated ` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIChat, wantStatus: http.StatusRequestEntityTooLarge,
				wantCode: CodeUpstreamRejected, wantMessage: genericRejectionMessage,
			},
			{
				name:     "explicit body-size 413 stays a generic rejection",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"code":"request_too_large","message":"` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIChat, wantStatus: http.StatusRequestEntityTooLarge,
				wantCode: CodeUpstreamRejected, wantMessage: genericRejectionMessage,
			},
			{
				name:     "explicit body-size 413 wins over context prose",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"code":"request_too_large","message":"Request body too large: maximum context length ` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIChat, wantStatus: http.StatusRequestEntityTooLarge,
				wantCode: CodeUpstreamRejected, wantMessage: genericRejectionMessage,
			},
			{
				name:     "chat 413 clear context phrase keeps 413",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"message":"maximum context length ` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIChat, wantStatus: http.StatusRequestEntityTooLarge,
				wantCode: CodeContextLengthExceeded, wantMessage: contextOverflowMessage,
			},
			{
				name:     "chat 413 structured context keeps 413",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"code":"context_length_exceeded","message":"` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIChat, wantStatus: http.StatusRequestEntityTooLarge,
				wantCode: CodeContextLengthExceeded, wantClass: upstream.FailureContext,
				wantEvidence: upstream.EvidenceChatProtocol, wantMessage: contextOverflowMessage,
			},
			{
				name:     "responses 400 structured context still maps to 400",
				status:   http.StatusBadRequest,
				body:     `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIResponses, api: "openai-responses",
				wantStatus: http.StatusBadRequest, wantCode: CodeContextLengthExceeded,
				wantClass: upstream.FailureContext, wantEvidence: upstream.EvidenceNativeProtocol,
				wantMessage: contextOverflowMessage,
			},
			{
				name:     "responses 422 structured context keeps the legacy 400",
				status:   http.StatusUnprocessableEntity,
				body:     `{"error":{"code":"context_length_exceeded","message":"` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIResponses, api: "openai-responses",
				wantStatus: http.StatusBadRequest, wantCode: CodeContextLengthExceeded,
				wantClass: upstream.FailureContext, wantEvidence: upstream.EvidenceNativeProtocol,
				wantMessage: contextOverflowMessage,
			},
			{
				name:     "responses 413 structured context keeps 413",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIResponses, api: "openai-responses",
				wantStatus: http.StatusRequestEntityTooLarge, wantCode: CodeContextLengthExceeded,
				wantClass: upstream.FailureContext, wantEvidence: upstream.EvidenceNativeProtocol,
				wantMessage: contextOverflowMessage,
			},
			{
				name:     "responses 413 unrelated stays a generic rejection",
				status:   http.StatusRequestEntityTooLarge,
				body:     `{"error":{"message":"unrelated ` + contextOverflowPrivate + `"}}`,
				upstream: protocol.OpenAIResponses, api: "openai-responses",
				wantStatus: http.StatusRequestEntityTooLarge, wantCode: CodeUpstreamRejected,
				wantMessage: genericRejectionMessage,
			},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				result, envelope, recorder := contextOverflowRelay(t, tc.status, tc.body, contextOverflowRelayOptions(stream, tc.upstream, tc.api))
				if recorder.Code != tc.wantStatus || result.UpstreamStatus != tc.status || result.DownstreamStatus != tc.wantStatus {
					t.Fatalf("status: recorder=%d upstream=%d downstream=%d, want %d/%d/%d",
						recorder.Code, result.UpstreamStatus, result.DownstreamStatus, tc.wantStatus, tc.status, tc.wantStatus)
				}
				if result.ErrorCode != tc.wantCode || envelope.Error.Code != tc.wantCode {
					t.Fatalf("code: result=%q envelope=%q, want %q", result.ErrorCode, envelope.Error.Code, tc.wantCode)
				}
				if result.Failure.Class != tc.wantClass || result.Failure.Evidence != tc.wantEvidence {
					t.Fatalf("failure = %+v, want class=%d evidence=%d", result.Failure, tc.wantClass, tc.wantEvidence)
				}
				if envelope.Error.Message != "[a] "+tc.wantMessage {
					t.Fatalf("message = %q, want %q", envelope.Error.Message, "[a] "+tc.wantMessage)
				}
				if wantRequestID := tc.upstream == protocol.OpenAIChat; wantRequestID && envelope.RequestID != testRequestID {
					t.Fatalf("request id = %q, want %q", envelope.RequestID, testRequestID)
				}
			})
		}
	}
}
