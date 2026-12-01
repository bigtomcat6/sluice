package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

const upstreamFailureSentinel = "TEST_ONLY_UPSTREAM_ERROR_MESSAGE"

// The decoded protocol message reaches the transient sink for every failure
// branch, and still never appears in the relay result or the client response.
func TestRelayReportsUpstreamFailureMessage(t *testing.T) {
	cases := []struct {
		name     string
		resp     func() *http.Response
		options  RelayOptions
		contains string
	}{
		{
			name: "http non-2xx",
			resp: func() *http.Response {
				resp := jsonResponse([]byte(`{"error":{"message":"` + upstreamFailureSentinel + `"}}`))
				resp.StatusCode = http.StatusTooManyRequests
				return resp
			},
			options: hotRelayOptions(false, ""),
		},
		{
			name: "chat error envelope",
			resp: func() *http.Response {
				return jsonResponse([]byte(`{"error":{"message":"` + upstreamFailureSentinel + `"}}`))
			},
			options: hotRelayOptions(false, ""),
		},
		{
			name: "chat stream error event",
			resp: func() *http.Response {
				return sseResponse([]byte(`data: {"error":{"message":"` + upstreamFailureSentinel + `"}}` + "\n\n"))
			},
			options: hotRelayOptions(true, ""),
		},
		{
			name: "native error envelope",
			resp: func() *http.Response {
				return jsonResponse([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"` + upstreamFailureSentinel + `"}}`))
			},
			options: RelayOptions{RequestID: testRequestID, ProviderID: "a", ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.AnthropicMessages},
		},
		{
			name: "native stream error frame",
			resp: func() *http.Response {
				return sseResponse([]byte(`data: {"type":"ping"}` + "\n\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"" + upstreamFailureSentinel + `"}}` + "\n\n"))
			},
			options: RelayOptions{RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.AnthropicMessages},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			options := tc.options
			options.OnUpstreamFailure = func(message string) { seen = append(seen, message) }
			w := httptest.NewRecorder()
			result, err := Relay(context.Background(), w, tc.resp(), options)
			if err == nil {
				t.Fatal("failure branch returned no error")
			}
			if len(seen) != 1 || seen[0] != upstreamFailureSentinel {
				t.Fatalf("sink = %q", seen)
			}
			if strings.Contains(fmt.Sprintf("%+v %v", result, err), upstreamFailureSentinel) {
				t.Fatal("relay result or error retained the upstream message")
			}
			if strings.Contains(w.Body.String(), upstreamFailureSentinel) {
				t.Fatal("client response retained the upstream message")
			}
		})
	}
}

func TestRelayWithoutSinkIsUnchanged(t *testing.T) {
	resp := jsonResponse([]byte(`{"error":{"message":"` + upstreamFailureSentinel + `"}}`))
	resp.StatusCode = http.StatusBadRequest
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, resp, hotRelayOptions(false, ""))
	if err == nil || result.ErrorCode == "" || strings.Contains(w.Body.String(), upstreamFailureSentinel) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestRelayReportsOllamaStreamFailureAtEOF(t *testing.T) {
	for _, suffix := range []string{"\n", ""} {
		t.Run(fmt.Sprintf("suffix=%q", suffix), func(t *testing.T) {
			var seen []string
			body := []byte(`{"error":"` + upstreamFailureSentinel + `"}` + suffix)
			w := httptest.NewRecorder()
			result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.Ollama, body, false), RelayOptions{
				RequestID: testRequestID, ProviderID: "a", ExpectedStream: true,
				ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.Ollama,
				OnUpstreamFailure: func(message string) { seen = append(seen, message) },
			})
			if err == nil || result.ErrorCode != CodeStreamFailed || len(seen) != 1 || seen[0] != upstreamFailureSentinel {
				t.Fatalf("code=%s err=%v observations=%q", result.ErrorCode, err, seen)
			}
			if strings.Contains(fmt.Sprintf("%+v %v %s", result, err, w.Body.String()), upstreamFailureSentinel) {
				t.Fatal("upstream message escaped the transient sink")
			}
		})
	}
}

func TestRelaySuccessfulStreamsNeverReportFailureText(t *testing.T) {
	for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		t.Run(string(id), func(t *testing.T) {
			events := nativeStreamTestEvents()
			events[1].Text = `{"error":{"message":"ordinary answer content"}}`
			body := nativeStreamEvents(t, id, events, true)
			seen := 0
			result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, id, body, true), RelayOptions{
				RequestID: testRequestID, ProviderID: "a", ExpectedStream: true,
				ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: id,
				OnUpstreamFailure: func(string) { seen++ },
			})
			if err != nil || result.TerminalState != TerminalCompleted || seen != 0 {
				t.Fatalf("code=%s err=%v observations=%d", result.ErrorCode, err, seen)
			}
		})
	}
}
