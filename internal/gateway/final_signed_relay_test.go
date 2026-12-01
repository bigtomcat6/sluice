package gateway

// Final whole-branch review F1/F5 regression coverage at the relay boundary.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func TestFinalSignedGeminiPartsToChatRejected(t *testing.T) {
	for name, response := range map[string]*protocol.Response{
		"text": {Parts: []protocol.Part{{Kind: protocol.PartText, Text: "synthetic-text", Signature: "synthetic-signature", Origin: protocol.Gemini}}, Finish: protocol.FinishStop},
		"tool": {Parts: []protocol.Part{{Kind: protocol.PartToolCall, ID: "call-one", Name: "f", Args: json.RawMessage(`{"x":"synthetic-value"}`), Signature: "synthetic-signature", Origin: protocol.Gemini}}, Finish: protocol.FinishToolCalls},
	} {
		t.Run(name, func(t *testing.T) {
			body := nativeResponseBody(t, protocol.Gemini, response)
			w := httptest.NewRecorder()
			result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
				RequestID:        testRequestID,
				ClientProtocol:   protocol.OpenAIChat,
				UpstreamProtocol: protocol.Gemini,
			})
			if err == nil {
				t.Fatalf("signed %s converted successfully: status=%d terminal=%s body=%s", name, w.Code, result.TerminalState, w.Body.String())
			}
		})
	}
}

func TestFinalSignedSameProtocolToolRestoreBoundary(t *testing.T) {
	const value = "SYNTHETIC_SIGNED_TOOL_VALUE"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	args, err := json.Marshal(map[string]string{"x": replacement})
	if err != nil {
		t.Fatal(err)
	}
	body := nativeResponseBody(t, protocol.Gemini, &protocol.Response{
		Parts:  []protocol.Part{{Kind: protocol.PartToolCall, ID: "call-one", Name: "f", Args: args, Signature: "synthetic-signature", Origin: protocol.Gemini}},
		Finish: protocol.FinishToolCalls,
	})
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
		RequestID:        testRequestID,
		ClientProtocol:   protocol.Gemini,
		UpstreamProtocol: protocol.Gemini,
		PrivacyRestorer:  fixture.restorer,
	})
	if err == nil {
		t.Fatalf("signed arguments were restored under the old signature: status=%d terminal=%s body=%s", w.Code, result.TerminalState, w.Body.String())
	}
}

func TestFinalSignedSameProtocolToolUnchangedPreserved(t *testing.T) {
	fixture := newPrivacyWordFixture(t, "UNRELATED_SYNTHETIC_WORD")
	body := nativeResponseBody(t, protocol.Gemini, &protocol.Response{
		Parts:  []protocol.Part{{Kind: protocol.PartToolCall, ID: "call-one", Name: "f", Args: json.RawMessage(`{"x":"unchanged"}`), Signature: "synthetic-signature", Origin: protocol.Gemini}},
		Finish: protocol.FinishToolCalls,
	})
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
		RequestID:        testRequestID,
		ClientProtocol:   protocol.Gemini,
		UpstreamProtocol: protocol.Gemini,
		PrivacyRestorer:  fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("unchanged signed tool was refused: status=%d terminal=%s err=%v body=%s", w.Code, result.TerminalState, err, w.Body.String())
	}
	if !json.Valid(w.Body.Bytes()) || !bytes.Contains(w.Body.Bytes(), []byte("synthetic-signature")) {
		t.Fatalf("unchanged same-protocol signature was stripped: %s", w.Body.String())
	}
}

func TestFinalSignedAnthropicStreamToChatRejected(t *testing.T) {
	body := nativeStreamEvents(t, protocol.AnthropicMessages, []protocol.Event{
		{Kind: protocol.EventStart, ID: "synthetic", Model: "synthetic-model"},
		{Kind: protocol.EventThinking, ItemIndex: 0, Text: "synthetic-signed-thought"},
		{Kind: protocol.EventSignature, ItemIndex: 0, Signature: "synthetic-signature", Origin: protocol.AnthropicMessages},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	w := httptest.NewRecorder()
	res, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.AnthropicMessages, body, false), RelayOptions{
		RequestID:        testRequestID,
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIChat,
		UpstreamProtocol: protocol.AnthropicMessages,
	})
	if err == nil {
		t.Fatalf("signed thinking converted successfully: terminal=%s body=%s", res.TerminalState, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte("data: [DONE]")) {
		t.Fatalf("signed thinking still wrote a Chat success terminal: %s", w.Body.String())
	}
}

func TestFinalNative200ErrorKeepsFiniteFailure(t *testing.T) {
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "anthropic-messages"})
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"synthetic"}}`)
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, jsonResponse(body), RelayOptions{
		RequestID:         testRequestID,
		ClientProtocol:    protocol.OpenAIChat,
		UpstreamProtocol:  protocol.AnthropicMessages,
		FailureClassifier: classifier,
	})
	if err == nil {
		t.Fatal("HTTP 200 native error became a success")
	}
	if result.Failure.Class != upstream.FailureRateLimit || !result.UpstreamFailure() {
		t.Fatalf("finite native failure lost: %+v upstreamFailure=%v", result.Failure, result.UpstreamFailure())
	}
}

func TestFinalNativeStream200ErrorKeepsFiniteFailure(t *testing.T) {
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "anthropic-messages"})
	const body = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"synthetic\"}}\n\n"
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.AnthropicMessages, []byte(body), false), RelayOptions{
		RequestID:         testRequestID,
		ExpectedStream:    true,
		ClientProtocol:    protocol.OpenAIChat,
		UpstreamProtocol:  protocol.AnthropicMessages,
		FailureClassifier: classifier,
	})
	if err == nil {
		t.Fatal("HTTP 200 native stream error became a success")
	}
	if result.Failure.Class != upstream.FailureRateLimit || !result.UpstreamFailure() {
		t.Fatalf("finite native stream failure lost: %+v upstreamFailure=%v", result.Failure, result.UpstreamFailure())
	}
	if bytes.Contains(w.Body.Bytes(), []byte("data: [DONE]")) {
		t.Fatalf("native stream failure wrote a success terminal: %s", w.Body.String())
	}
}
