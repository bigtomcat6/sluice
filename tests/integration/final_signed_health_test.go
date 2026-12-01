package integration

// Final whole-branch review F1/F5 real-Core coverage. Requests enter through the
// production listener and the frozen T23 harness; the fake upstream, not a codec
// substitute, produces the signed or HTTP 200 error bytes.

import (
	"bytes"
	"net/http"
	"testing"

	"sluice/internal/protocol"
)

func TestFinalSignedResponsesRejectedByRealCore(t *testing.T) {
	t.Run("gemini_signed_text_to_chat", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.Gemini)
		protocolLifecycleRoute(t, f, 1, "target")
		const signed = `{"candidates":[{"content":{"role":"model","parts":[{"text":"F1_SIGNED_TEXT","thoughtSignature":"F1_SIGNED_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(signed)))

		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "FINAL-F1-TEXT", protocolTextRequest(protocol.OpenAIChat, false))
		if status != http.StatusBadGateway || bytes.Contains(raw, []byte("F1_SIGNED_TEXT")) || bytes.Contains(raw, []byte("[DONE]")) {
			t.Fatalf("signed Gemini text crossed into Chat: status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("signed Gemini text sends=%d", got)
		}
	})

	t.Run("gemini_signed_text_to_messages", func(t *testing.T) {
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.Gemini)
		protocolLifecycleRoute(t, f, 1, "target")
		const signed = `{"candidates":[{"content":{"role":"model","parts":[{"text":"F1_SIGNED_TEXT","thoughtSignature":"F1_SIGNED_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(signed)))

		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, "FINAL-F1-MESSAGES", protocolTextRequest(protocol.AnthropicMessages, false))
		if status == http.StatusOK || bytes.Contains(raw, []byte("F1_SIGNED_TEXT")) || bytes.Contains(raw, []byte("F1_SIGNED_SIG")) {
			t.Fatalf("signed Gemini text crossed into Messages: status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("signed Gemini text to Messages sends=%d", got)
		}
	})

	t.Run("gemini_signed_tool_to_chat", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.Gemini)
		protocolLifecycleRoute(t, f, 1, "target")
		const signed = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_signed","name":"lookup","args":{"q":"F1_SIGNED_TOOL"}},"thoughtSignature":"F1_SIGNED_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(signed)))

		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "FINAL-F1-TOOL", protocolTextRequest(protocol.OpenAIChat, false))
		if status != http.StatusBadGateway || bytes.Contains(raw, []byte("F1_SIGNED_TOOL")) || bytes.Contains(raw, []byte("F1_SIGNED_SIG")) {
			t.Fatalf("signed Gemini tool crossed into Chat: status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("signed Gemini tool sends=%d", got)
		}
	})

	t.Run("anthropic_signed_thinking_stream_to_chat", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		protocolLifecycleRoute(t, f, 1, "target")
		const signedStream = "event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_signed\",\"model\":\"wire-large\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
			"event: content_block_start\n" +
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
			"event: content_block_delta\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"F1_SIGNED_THOUGHT\"}}\n\n" +
			"event: content_block_delta\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"F1_SIGNED_SIG\"}}\n\n" +
			"event: content_block_stop\n" +
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":1}}\n\n" +
			"event: message_stop\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(signedStream))
		})

		status, _, raw, readErr := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, true),
			protocolHeaders(protocol.OpenAIChat, "FINAL-F1-STREAM"), protocolTextRequest(protocol.OpenAIChat, true))
		if status != http.StatusOK {
			t.Fatalf("signed stream status=%d body=%s readErr=%v", status, raw, readErr)
		}
		if bytes.Contains(raw, []byte("data: [DONE]")) || bytes.Contains(raw, []byte(`"finish_reason":"stop"`)) {
			t.Fatalf("signed thinking stream fabricated a Chat success terminal: %s", raw)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("signed thinking stream sends=%d", got)
		}
	})

	t.Run("gemini_signed_tool_same_protocol_passes", func(t *testing.T) {
		f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
		protocolLifecycleRoute(t, f, 1, "target")
		const signed = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_unchanged","name":"lookup","args":{"q":"unchanged"}},"thoughtSignature":"F1_KEEP_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(signed)))

		status, _, raw := f.SendClient(t, protocol.Gemini, false, "FINAL-F1-SAME", protocolTextRequest(protocol.Gemini, false))
		if status != http.StatusOK || !bytes.Contains(raw, []byte("F1_KEEP_SIG")) || !bytes.Contains(raw, []byte(`"call_unchanged"`)) {
			t.Fatalf("unchanged same-protocol signed tool was not preserved: status=%d body=%s", status, raw)
		}
	})
}

func TestFinalNativeHTTP200ErrorHealthFacts(t *testing.T) {
	const verified = `{"type":"error","error":{"type":"rate_limit_error","message":"F5_SYNTHETIC_PRIVATE"}}`
	t.Run("non-stream", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		protocolLifecycleRoute(t, f, 2, "target", "backup")
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(verified)))

		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "FINAL-F5-200", protocolTextRequest(protocol.OpenAIChat, false))
		if status != http.StatusBadGateway || bytes.Contains(raw, []byte("F5_SYNTHETIC_PRIVATE")) {
			t.Fatalf("verified HTTP 200 error status=%d body=%s", status, raw)
		}
		if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
			t.Fatalf("verified HTTP 200 error fell back: %v", got)
		}
		item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
		if item.AttemptCount != 1 || item.Status != "failed" || item.UpstreamStatus == nil || *item.UpstreamStatus != http.StatusOK {
			t.Fatalf("verified HTTP 200 error projection=%+v", item)
		}
		if len(detail.Attempts) != 1 {
			t.Fatalf("verified HTTP 200 error attempts=%+v", detail.Attempts)
		}
		attempt := detail.Attempts[0]
		if attempt.Provider != "target" || attempt.Status != "failed" || attempt.UpstreamStatus == nil ||
			*attempt.UpstreamStatus != http.StatusOK || attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
			attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_protocol_mismatch" {
			t.Fatalf("verified HTTP 200 error attempt facts=%+v", attempt)
		}
		finalSignedRequireHealthState(t, f, "target", "cooling")
	})

	t.Run("stream", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		// One attempt keeps this first-frame health matrix on the
		// non-provisional path: with a remaining attempt and candidate the
		// pre-data error event is switchable by design.
		protocolLifecycleRoute(t, f, 1, "target", "backup")
		const event = "event: error\ndata: " + verified + "\n\n"
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(event))
		})

		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, "FINAL-F5-200-STREAM", protocolTextRequest(protocol.OpenAIChat, true))
		if status != http.StatusBadGateway || bytes.Contains(raw, []byte("F5_SYNTHETIC_PRIVATE")) || bytes.Contains(raw, []byte("[DONE]")) {
			t.Fatalf("verified HTTP 200 stream error status=%d body=%s", status, raw)
		}
		if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
			t.Fatalf("verified HTTP 200 stream error fell back: %v", got)
		}
		_, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
		if len(detail.Attempts) != 1 {
			t.Fatalf("verified HTTP 200 stream attempts=%+v", detail.Attempts)
		}
		attempt := detail.Attempts[0]
		if attempt.Provider != "target" || attempt.Status != "failed" || attempt.UpstreamStatus == nil ||
			*attempt.UpstreamStatus != http.StatusOK || attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
			attempt.ErrorCode == nil || *attempt.ErrorCode != "stream_failed" {
			t.Fatalf("verified HTTP 200 stream attempt facts=%+v", attempt)
		}
		finalSignedRequireHealthState(t, f, "target", "cooling")
	})

	t.Run("invalid-error-no-penalty", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		protocolLifecycleRoute(t, f, 2, "target", "backup")
		f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(`{"type":"error","error":{"type":"mystery_error"}}`)))

		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "FINAL-F5-INVALID", protocolTextRequest(protocol.OpenAIChat, false))
		if status != http.StatusBadGateway {
			t.Fatalf("unverified HTTP 200 error status=%d body=%s", status, raw)
		}
		if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
			t.Fatalf("unverified HTTP 200 error fell back: %v", got)
		}
		report := protocolLifecycleHealth(t, f, "target")
		if len(report.Observations) != 0 {
			for _, observation := range report.Observations {
				if observation.State == "cooling" || observation.RetryAt != nil || observation.Errors != 0 {
					t.Fatalf("unverified HTTP 200 body earned a penalty: %+v", report.Observations)
				}
			}
		}
	})
}

func finalSignedRequireHealthState(t *testing.T, f *protocolCoreFixture, provider, want string) {
	t.Helper()
	report := protocolLifecycleHealth(t, f, provider)
	if len(report.Observations) != 1 {
		t.Fatalf("provider %s health observations=%+v", provider, report.Observations)
	}
	if got, ok := protocolLifecycleHealthModel(report, protocolPublicModel); !ok || got != want {
		t.Fatalf("provider %s health state=%q found=%v report=%+v", provider, got, ok, report.Observations)
	}
}
