//go:build sluice_f2b_rust_response

package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"sluice/internal/protocol"
)

// The temporary F2b tag must keep the Go stream oracle. The coupled Rust stream
// adapter stays a standalone candidate behind the ordinary codec seam, but the
// tagged Core must not select it for any stream request yet.
func TestRustStreamTrialTagKeepsGoBackend(t *testing.T) {
	cases := []struct {
		name string
		run  relayRun
	}{
		{name: "chat-to-messages", run: relayRun{upstreamID: protocol.OpenAIChat, clientID: protocol.AnthropicMessages, requestID: testRequestID}},
		{name: "messages-to-chat", run: relayRun{upstreamID: protocol.AnthropicMessages, clientID: protocol.OpenAIChat, requestID: testRequestID}},
		{name: "carry", run: relayRun{upstreamID: protocol.OpenAIChat, clientID: protocol.AnthropicMessages, carry: &ReasoningCarryResponse{}}},
		{name: "responses", run: relayRun{upstreamID: protocol.OpenAIResponses, clientID: protocol.OpenAIChat}},
		{name: "gemini", run: relayRun{upstreamID: protocol.OpenAIChat, clientID: protocol.Gemini}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codec := nativeStreamCodecFactory(&tc.run)
			if _, ok := codec.(goNativeStreamCodec); !ok {
				t.Fatalf("%s selected %T, want the Go stream oracle", tc.name, codec)
			}
		})
	}
}

// The first real tagged stream must run through that Go selection and record
// no Rust stream operation, even though the request-scoped evidence hook is
// installed.
func TestRustStreamTrialTaggedRelayUsesGoWithoutRustOperation(t *testing.T) {
	var operations []string
	ctx := WithNativeResponseRustTrialObserver(context.Background(), func(operation, source, target string) {
		operations = append(operations, operation+" "+source+"->"+target)
	})
	descriptor, ok := protocol.Lookup(protocol.OpenAIChat)
	if !ok {
		t.Fatal("missing OpenAI Chat protocol descriptor")
	}
	body := seamChatBody(t)
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	recorder := httptest.NewRecorder()
	result, err := Relay(ctx, recorder, response, RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   protocol.AnthropicMessages,
		UpstreamProtocol: protocol.OpenAIChat,
	})
	if err != nil {
		t.Fatalf("tagged stream relay: %v", err)
	}
	if result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("tagged stream terminal=%s success=%v", result.TerminalState, result.BusinessSuccess)
	}
	if len(operations) != 0 {
		t.Fatalf("tagged stream entered Rust operations: %v", operations)
	}
	text, terminal := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes())
	if !terminal || text != "hello seam" {
		t.Fatalf("tagged stream client text=%q terminal=%v", text, terminal)
	}
}
