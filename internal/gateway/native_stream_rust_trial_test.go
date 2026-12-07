//go:build sluice_f2b_rust_response

package gateway

import (
	"testing"

	"sluice/internal/protocol"
)

func TestRustStreamTrialTagSelectsRustBackend(t *testing.T) {
	codec := nativeStreamCodecFactory(&relayRun{
		upstreamID: protocol.OpenAIChat,
		clientID:   protocol.AnthropicMessages,
		requestID:  testRequestID,
	})
	rust, ok := codec.(*rustNativeStreamCodec)
	if !ok {
		t.Fatalf("trial tag selected %T, want the Rust stream event backend", codec)
	}
	if rust.upstream != protocol.OpenAIChat || rust.client != protocol.AnthropicMessages {
		t.Fatalf("Rust stream pair = %s -> %s", rust.upstream, rust.client)
	}
}

func TestRustStreamTrialKeepsGoForUnsupportedPaths(t *testing.T) {
	cases := []struct {
		name string
		run  relayRun
	}{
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
