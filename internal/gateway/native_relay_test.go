package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

func nativeInt64(v int64) *int64 { return &v }

func nativeOtherClient(up protocol.ID) protocol.ID {
	switch up {
	case protocol.OpenAIChat:
		return protocol.AnthropicMessages
	case protocol.OpenAIResponses:
		return protocol.OpenAIChat
	case protocol.AnthropicMessages:
		return protocol.Gemini
	case protocol.Gemini:
		return protocol.OpenAIResponses
	case protocol.Ollama:
		return protocol.OpenAIChat
	}
	return protocol.OpenAIChat
}

func nativeTextResponse(model string) *protocol.Response {
	return &protocol.Response{
		Model:  model,
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "hello from native"}},
		Finish: protocol.FinishStop,
		Usage: protocol.Usage{
			InputTokens:  nativeInt64(5),
			CachedTokens: nativeInt64(2),
			OutputTokens: nativeInt64(3),
		},
	}
}

func nativeResponseText(resp *protocol.Response) string {
	var out strings.Builder
	for _, part := range resp.Parts {
		if part.Kind == protocol.PartText {
			out.WriteString(part.Text)
		}
	}
	return out.String()
}

func nativeResponseBody(t *testing.T, id protocol.ID, resp *protocol.Response) []byte {
	t.Helper()
	body, _, err := protocol.EncodeResponse(id, resp, protocol.ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("encode native %s response: %v", id, err)
	}
	return body
}

func TestNativeRelayJSON(t *testing.T) {
	t.Run("cross protocol conversion with native observations", func(t *testing.T) {
		for _, upstreamID := range []protocol.ID{
			protocol.OpenAIChat,
			protocol.OpenAIResponses,
			protocol.AnthropicMessages,
			protocol.Gemini,
			protocol.Ollama,
		} {
			upstreamID := upstreamID
			clientID := nativeOtherClient(upstreamID)
			t.Run(string(upstreamID), func(t *testing.T) {
				model := "vendor/" + string(upstreamID)
				body := nativeResponseBody(t, upstreamID, nativeTextResponse(model))
				w := httptest.NewRecorder()
				result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   false,
					ClientProtocol:   clientID,
					UpstreamProtocol: upstreamID,
				})
				if err != nil {
					t.Fatalf("native relay failed: %v", err)
				}
				if result.TerminalState != TerminalCompleted || !result.BusinessSuccess || result.CommitState != CommitYes ||
					result.UpstreamStatus != 200 || result.DownstreamStatus != 200 || result.RawUsage != nil {
					t.Fatalf("result=%+v", result)
				}
				if result.ResponseModel == nil || result.ResponseModel.ReturnedModel != model || result.ResponseModel.Invalid {
					t.Fatalf("model observation=%+v, want %q", result.ResponseModel, model)
				}
				if result.Recovery.Candidate == 0 {
					t.Fatalf("verified native success did not carry candidate recovery evidence: %+v", result.Recovery)
				}
				if result.Usage == nil || result.Usage.State == usage.UsageMissing || result.Usage.State == usage.UsageInvalid {
					t.Fatalf("usage observation=%+v", result.Usage)
				}
				decoded, _, err := protocol.DecodeResponse(clientID, w.Body.Bytes(), protocol.ResponseOptions{Strict: true})
				if err != nil {
					t.Fatalf("client %s body is not a valid native response: %v\n%s", clientID, err, w.Body.String())
				}
				if got := nativeResponseText(decoded); got != "hello from native" {
					t.Fatalf("client text=%q body=%s", got, w.Body.String())
				}
				if got := w.Header().Get("Content-Type"); got != "application/json" {
					t.Fatalf("downstream content type=%q", got)
				}
			})
		}
	})

	t.Run("invalid and missing usage stay observational", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want usage.UsageState
		}{
			{
				name: "valid",
				body: `{"id":"chatcmpl-x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
				want: usage.UsagePartial,
			},
			{
				name: "invalid",
				body: `{"id":"chatcmpl-x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":"bad","completion_tokens":2}}`,
				want: usage.UsageInvalid,
			},
			{
				name: "missing",
				body: `{"id":"chatcmpl-x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
				want: usage.UsageMissing,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				result, err := Relay(context.Background(), w, jsonResponse([]byte(tc.body)), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   false,
					ClientProtocol:   protocol.AnthropicMessages,
					UpstreamProtocol: protocol.OpenAIChat,
				})
				if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
					t.Fatalf("valid body failed: result=%+v err=%v", result, err)
				}
				if result.Usage == nil || result.Usage.State != tc.want {
					t.Fatalf("usage=%+v, want state %s", result.Usage, tc.want)
				}
			})
		}
	})

	t.Run("tool arguments are converted and restored", func(t *testing.T) {
		const value = "NATIVE_TOOL_ARGUMENT_VALUE_2a71"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		args, err := json.Marshal(map[string]string{"city": replacement})
		if err != nil {
			t.Fatal(err)
		}
		ir := &protocol.Response{
			Model: "vendor/messages",
			Parts: []protocol.Part{{
				Kind: protocol.PartToolCall, ID: "call_native", Name: "weather", Args: args,
			}},
			Finish: protocol.FinishToolCalls,
		}
		body := nativeResponseBody(t, protocol.AnthropicMessages, ir)
		recorder := httptest.NewRecorder()
		result, relayErr := Relay(context.Background(), recorder, jsonResponse(body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
			PrivacyRestorer:  fixture.restorer,
		})
		if relayErr != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, relayErr)
		}
		decoded, _, err := protocol.DecodeResponse(protocol.OpenAIChat, recorder.Body.Bytes(), protocol.ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode client tool response: %v", err)
		}
		if len(decoded.Parts) != 1 || decoded.Parts[0].Kind != protocol.PartToolCall ||
			decoded.Parts[0].Name != "weather" || !strings.Contains(decoded.Parts[0].ArgsText, value) ||
			strings.Contains(decoded.Parts[0].ArgsText, replacement) {
			t.Fatalf("client tool part=%+v body=%s", decoded.Parts, recorder.Body.String())
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("tool restored counts=%v, want exactly 1", result.PrivacyRestored)
		}
	})

	t.Run("http 200 error envelope is a native failure not success", func(t *testing.T) {
		const sentinel = "TEST_ONLY_NATIVE_ERROR_SENTINEL"
		body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`)
		w := httptest.NewRecorder()
		result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
			FailureClassifier: upstream.NewFailureClassifier(configured.ProviderSpec{
				API: "anthropic-messages",
			}),
		})
		if err == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess ||
			result.UpstreamStatus != 200 || result.DownstreamStatus != 502 || result.CommitState != CommitYes {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.Failure.Class != upstream.FailureRateLimit {
			t.Fatalf("failure=%+v", result.Failure)
		}
		if w.Code != 502 || strings.Contains(w.Body.String(), sentinel) || strings.Contains(w.Body.String(), "rate_limit_error") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var envelope map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || len(envelope["error"]) == 0 {
			t.Fatalf("native client error envelope: %s", w.Body.String())
		}
	})

	t.Run("successful content with the wrong mode fails before success encoding", func(t *testing.T) {
		body := nativeResponseBody(t, protocol.AnthropicMessages, nativeTextResponse("vendor/messages"))
		w := httptest.NewRecorder()
		result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
		})
		if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed ||
			result.UpstreamStatus != 200 || w.Code != 502 || result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v status=%d body=%s", result, err, w.Code, w.Body.String())
		}
	})

	t.Run("unrepresentable native response fails before success encoding", func(t *testing.T) {
		const thought = "TEST_ONLY_SIGNED_THOUGHT"
		ir := &protocol.Response{
			Model: "vendor/gemini",
			Parts: []protocol.Part{{
				Kind: protocol.PartThinking, Text: thought,
				Signature: "TEST_ONLY_SIGNATURE", Origin: protocol.Gemini,
			}},
			Finish: protocol.FinishStop,
		}
		body, _, err := protocol.EncodeResponse(protocol.Gemini, ir, protocol.ResponseOptions{})
		if err != nil {
			t.Fatalf("encode signed thinking fixture: %v", err)
		}
		w := httptest.NewRecorder()
		result, relayErr := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.Gemini,
		})
		if relayErr == nil || result.ErrorCode != CodeTransformFailed || result.TerminalState != TerminalFailed || result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, relayErr)
		}
		if w.Code != 502 || strings.Contains(w.Body.String(), thought) || strings.Contains(w.Body.String(), "TEST_ONLY_SIGNATURE") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
}

// TestNativeRelayRestoredCounts pins that ordinary native relay merges
// TextResult.Restored counts only after the complete downstream write succeeds.
func TestNativeRelayRestoredCounts(t *testing.T) {
	const value = "NATIVE_ORDINARY_RESTORED_COUNT_2f71"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	body := nativeResponseBody(t, protocol.OpenAIChat, &protocol.Response{
		Model:  "vendor/chat",
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "before " + replacement + " after"}},
		Finish: protocol.FinishStop,
	})
	options := func(w http.ResponseWriter) RelayOptions {
		return RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		}
	}

	t.Run("complete write", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, jsonResponse(body), options(recorder))
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("restored counts=%v, want exactly 1 for the replacement", result.PrivacyRestored)
		}
		decoded, _, err := protocol.DecodeResponse(protocol.AnthropicMessages, recorder.Body.Bytes(), protocol.ResponseOptions{Strict: true})
		if err != nil || nativeResponseText(decoded) != "before "+value+" after" {
			t.Fatalf("restored body=%s err=%v", recorder.Body.String(), err)
		}
	})

	t.Run("failed write", func(t *testing.T) {
		w := &failingWriter{}
		result, err := Relay(context.Background(), w, jsonResponse(body), options(w))
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("failed write reported restored counts=%v", result.PrivacyRestored)
		}
	})

	t.Run("partial write", func(t *testing.T) {
		w := &nonStreamPartialWriter{header: make(http.Header), accept: 1}
		result, err := Relay(context.Background(), w, jsonResponse(body), options(w))
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("partial write reported restored counts=%v", result.PrivacyRestored)
		}
	})

	t.Run("nil restorer does not invent counts", func(t *testing.T) {
		nilFixture := nativeResponseBody(t, protocol.OpenAIChat, &protocol.Response{
			Model:  "vendor/chat",
			Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "plain " + replacement}},
			Finish: protocol.FinishStop,
		})
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, jsonResponse(nilFixture), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   false,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("nil restorer reported restored counts=%v", result.PrivacyRestored)
		}
	})
}
