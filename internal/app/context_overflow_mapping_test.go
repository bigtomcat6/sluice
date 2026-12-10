package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

const failoverContextPrivate = "SYNTHETIC_FAILOVER_CONTEXT_PRIVATE"

// A final non-2xx context failure keeps its audit status and the legacy 400
// client status except for a real 413, which keeps 413 for clients that match
// the structured context code. Structured context on a fallback-eligible 400 or
// 422 uses the whole attempt budget; ambiguous and explicit body-size 413s stay
// generic and never fall back or cool the candidate.
func TestFailoverContextOverflowClientMapping(t *testing.T) {
	for _, tc := range []struct {
		name        string
		protocol    protocol.ID
		status      int
		body        string
		wantStatus  int
		wantCode    string
		wantClass   upstream.FailureClass
		wantMessage string
		wantSends   int
	}{
		{
			name: "chat ambiguous 413", protocol: protocol.OpenAIChat, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"message":"unrelated ` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeUpstreamRejected,
			wantClass: upstream.FailureNone, wantMessage: "上游拒绝了该请求，请检查请求内容",
			wantSends: 1,
		},
		{
			name: "chat explicit body size 413", protocol: protocol.OpenAIChat, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"code":"request_too_large","message":"` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeUpstreamRejected,
			wantClass: upstream.FailureNone, wantMessage: "上游拒绝了该请求，请检查请求内容",
			wantSends: 1,
		},
		{
			name: "chat explicit body size with context prose", protocol: protocol.OpenAIChat, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"code":"request_too_large","message":"Request body too large: maximum context length ` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeUpstreamRejected,
			wantClass: upstream.FailureNone, wantMessage: "上游拒绝了该请求，请检查请求内容",
			wantSends: 1,
		},
		{
			name: "chat structured context 413", protocol: protocol.OpenAIChat, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"code":"context_length_exceeded","message":"` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeContextLengthExceeded,
			wantClass: upstream.FailureContext, wantMessage: "上游上下文长度超过限制，请缩短输入后重试",
			wantSends: 1,
		},
		{
			name: "responses structured context 400", protocol: protocol.OpenAIResponses, status: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusBadRequest, wantCode: gateway.CodeContextLengthExceeded,
			wantClass: upstream.FailureContext, wantMessage: "上游上下文长度超过限制，请缩短输入后重试",
			wantSends: 2,
		},
		{
			name: "responses structured context 422", protocol: protocol.OpenAIResponses, status: http.StatusUnprocessableEntity,
			body:       `{"error":{"code":"context_length_exceeded","message":"` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusBadRequest, wantCode: gateway.CodeContextLengthExceeded,
			wantClass: upstream.FailureContext, wantMessage: "上游上下文长度超过限制，请缩短输入后重试",
			wantSends: 2,
		},
		{
			name: "responses structured context 413", protocol: protocol.OpenAIResponses, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeContextLengthExceeded,
			wantClass: upstream.FailureContext, wantMessage: "上游上下文长度超过限制，请缩短输入后重试",
			wantSends: 1,
		},
		{
			name: "responses unrelated 413", protocol: protocol.OpenAIResponses, status: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"message":"unrelated ` + failoverContextPrivate + `"}}`,
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: gateway.CodeUpstreamRejected,
			wantClass: upstream.FailureNone, wantMessage: "上游拒绝了该请求，请检查请求内容",
			wantSends: 1,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return hotResponse(tc.status, tc.body), nil
			}))
			protocolProvider(t, d, map[string]protocol.ID{"fake": tc.protocol})
			w, err := failoverDispatch(d, context.Background(), false)
			if calls != tc.wantSends {
				t.Fatalf("real sends = %d, want %d", calls, tc.wantSends)
			}
			var appErr *Error
			if !errors.As(err, &appErr) || appErr.Code != tc.wantCode || appErr.Status != tc.wantStatus {
				t.Fatalf("dispatcher error = %#v", err)
			}
			var local struct {
				Error struct{ Code, Message string }
			}
			prefix := "[fake] "
			if tc.wantSends > 1 {
				prefix = "[b] "
			}
			if json.Unmarshal(w.Body.Bytes(), &local) != nil || w.Code != tc.wantStatus ||
				local.Error.Code != tc.wantCode || local.Error.Message != prefix+tc.wantMessage {
				t.Fatalf("client response = %d %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), failoverContextPrivate) {
				t.Fatal("private upstream text reached the client")
			}
			rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
			if readErr != nil || len(rows) != tc.wantSends {
				t.Fatalf("attempt audit rows = %+v err=%v", rows, readErr)
			}
			last := rows[len(rows)-1]
			if last.UpstreamStatus == nil || *last.UpstreamStatus != int64(tc.status) ||
				last.ErrorCode == nil || *last.ErrorCode != tc.wantCode || last.Status != "failed" {
				t.Fatalf("attempt audit = %+v err=%v", last, readErr)
			}
		})
	}
}
