package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func TestNativeStreamCancellationAfterPrefixBeatsLaterFeedError(t *testing.T) {
	const text = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"delivered text\"}}]}\n\n"
	const failure = "data: {\"error\":{\"code\":429,\"message\":\"synthetic upstream failure\"}}\n\n"
	for _, tc := range []struct {
		name string
		body io.Reader
	}{
		{"same read", strings.NewReader(text + failure)},
		{"separate reads", io.MultiReader(strings.NewReader(text), strings.NewReader(failure))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			result, err := Relay(ctx, w, nativeStreamResponseWithBody(t, protocol.OpenAIChat, io.NopCloser(tc.body)), RelayOptions{
				RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIChat,
				FailureClassifier: upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-compatible"}),
				OnFirstSemantic:   cancel,
			})
			wire := w.Body.String()
			if w.Code != http.StatusOK || !strings.Contains(wire, "delivered text") ||
				strings.Contains(wire, "event: error\n") || strings.Contains(wire, "response.completed") {
				t.Errorf("want only the committed prefix after cancellation, got status=%d body=%s", w.Code, wire)
			}
			if err == nil || result.ErrorCode != CodeCancelled || result.TerminalState != TerminalCancelled ||
				result.Diagnostic != DiagnosticCancel || result.Failure != (upstream.Failure{}) {
				t.Errorf("cancellation must win without later failure evidence: result=%+v err=%v", result, err)
			}
		})
	}
}

// A Read boundary must not let a later, unprocessed error supply evidence for
// the frame which actually stopped the decoder.
func TestNativeStreamFailureFrameCausality(t *testing.T) {
	for _, source := range []struct {
		id      protocol.ID
		api     string
		start   string
		known   string
		unknown string
	}{
		{protocol.OpenAIChat, "openai-compatible", "data: {\"choices\":[]}\n\n", `{"error":{"code":429}}`, `{"error":{"code":"mystery"}}`},
		{protocol.OpenAIResponses, "openai-responses", "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\"}}\n\n", `{"type":"error","code":"rate_limit_exceeded"}`, `{"type":"error","code":"mystery"}`},
		{protocol.AnthropicMessages, "anthropic-messages", "data: {\"type\":\"ping\"}\n\n", `{"type":"error","error":{"type":"rate_limit_error"}}`, `{"type":"error","error":{"type":"mystery_error"}}`},
		{protocol.Gemini, "gemini", "data: {}\n\n", `{"error":{"status":"RESOURCE_EXHAUSTED"}}`, `{"error":{"status":"MYSTERY"}}`},
	} {
		known := "data: " + source.known + "\n\n"
		unknown := "data: " + source.unknown + "\n\n"
		large := "data: " + strings.TrimSuffix(source.known, "}") + `,"padding":"` + strings.Repeat("x", 70<<10) + `"}` + "\n\n"
		// Only the image-capable Chat source (to Messages here) gets the 16 MiB
		// cross-stream bound; every other source keeps the legacy 1 MiB bound.
		// Compose the over-bound frame from short lines so bytewise and
		// boundary-split reads stay linear.
		frameBound := MaxSSEEventBytes
		if source.id == protocol.OpenAIChat {
			frameBound = 16 << 20
		}
		oversize := strings.Repeat(": padding\n", frameBound/10+1) + known
		for _, tc := range []struct {
			name  string
			first string
			later string
			want  upstream.FailureClass
		}{
			{"unknown then known", unknown, known, upstream.FailureNone},
			{"invalid id then known", "id: \xff\n" + known, known, upstream.FailureNone},
			{"invalid comment then known", ": \xff\n" + known, known, upstream.FailureNone},
			{"invalid extension then known", "x-extension: \xff\n" + known, known, upstream.FailureNone},
			{"event mismatch then known", "event: mismatch\n" + known, known, upstream.FailureNone},
			{"malformed then known", "data: not-json\n\n", known, upstream.FailureNone},
			{"duplicate then known", "data: {\"error\":{},\"error\":{}}\n\n", known, upstream.FailureNone},
			{"truncated json then known", "data: {\"error\":\n\n", known, upstream.FailureNone},
			{"unterminated event then known", strings.TrimSuffix(known, "\n"), known, upstream.FailureNone},
			{"unterminated at EOF", strings.TrimSuffix(known, "\n"), "", upstream.FailureNone},
			{"over evidence bound then known", large, known, upstream.FailureNone},
			{"over frame bound then known", oversize, known, upstream.FailureNone},
			{"normal then known", source.start, known, upstream.FailureRateLimit},
			{"many normal frames then known", strings.Repeat(source.start, 3000), known, upstream.FailureRateLimit},
			{"known then unknown", known, unknown, upstream.FailureRateLimit},
			{"known then different known", known, strings.NewReplacer("429", "408", "rate_limit_exceeded", "authentication_error", "rate_limit_error", "authentication_error", "RESOURCE_EXHAUSTED", "UNAUTHENTICATED").Replace(known), upstream.FailureRateLimit},
			{"known then invalid id", known, "id: \xff\n" + known, upstream.FailureRateLimit},
			{"known then oversize", known, oversize, upstream.FailureRateLimit},
		} {
			for _, mode := range []string{"whole", "bytewise", "boundary split"} {
				t.Run(string(source.id)+"/"+tc.name+"/"+mode, func(t *testing.T) {
					// Responses requires its created event before either error.
					prefix := ""
					if source.id == protocol.OpenAIResponses {
						prefix = source.start
					}
					wire := prefix + tc.first + tc.later
					body := &causalStreamBody{wire: wire, mode: mode, split: len(prefix+tc.first) - 1}
					client := protocol.OpenAIChat
					if source.id == protocol.OpenAIChat {
						client = protocol.AnthropicMessages
					}
					w := httptest.NewRecorder()
					result, err := Relay(context.Background(), w, nativeStreamResponseWithBody(t, source.id, body), RelayOptions{
						RequestID: testRequestID, ExpectedStream: true, ClientProtocol: client, UpstreamProtocol: source.id,
						FailureClassifier: upstream.NewFailureClassifier(configured.ProviderSpec{API: source.api}),
					})
					if err == nil || result.TerminalState != TerminalFailed || result.UpstreamStatus != 200 || body.closes != 1 {
						t.Fatalf("stream did not fail exactly once: result=%+v closes=%d err=%v", result, body.closes, err)
					}
					if result.Failure.Class != tc.want || result.UpstreamFailure() != (tc.want != upstream.FailureNone) {
						t.Fatalf("later/unrelated frame supplied evidence: class=%v upstreamFailure=%v want=%v", result.Failure.Class, result.UpstreamFailure(), tc.want)
					}
					if result.Failure.CanFallback || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil {
						t.Fatalf("HTTP 200 failure supplied fallback/recovery/success: %+v", result)
					}
					if strings.Contains(w.Body.String(), nativeClientTerminalMarker(client)) {
						t.Fatalf("failure emitted a success terminal: %s", w.Body.String())
					}
					firstFails := tc.name != "normal then known" && tc.name != "many normal frames then known" && tc.name != "unterminated event then known"
					if firstFails && mode != "whole" && body.read > len(prefix+tc.first) {
						t.Fatalf("read past the first failure: read=%d first end=%d", body.read, len(prefix+tc.first))
					}
				})
			}
		}
	}
}

// This is only the network read boundary; framing and decoding remain real.
type causalStreamBody struct {
	wire   string
	mode   string
	split  int
	read   int
	closes int
}

func (b *causalStreamBody) Read(p []byte) (int, error) {
	if b.read == len(b.wire) {
		return 0, io.EOF
	}
	n := len(p)
	if b.mode == "bytewise" {
		n = 1
	} else if b.mode == "boundary split" {
		if b.read < b.split {
			n = min(n, b.split-b.read)
		} else {
			n = 1
		}
	}
	n = copy(p[:n], b.wire[b.read:])
	b.read += n
	return n, nil
}

func (b *causalStreamBody) Close() error { b.closes++; return nil }
