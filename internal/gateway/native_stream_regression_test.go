package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// These are native wire fixtures, not synthetic decoder events: the unsigned
// Gemini thought must survive decoder -> restoration -> encoder or fail closed.
func TestNativeStreamUnrepresentableThinking(t *testing.T) {
	const value = "NATIVE_UNREPRESENTABLE_THOUGHT_a32e"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	frame := func(text string, thought bool) string {
		flag := ""
		if thought {
			flag = `,"thought":true`
		}
		return `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"` + text + `"` + flag + `}]}}]}` + "\n\n"
	}
	for _, restored := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			before string
			after  string
			count  uint64
		}{
			{name: "thinking only"},
			{name: "later text cannot confirm discarded thinking", after: frame("later "+replacement, false)},
			{name: "prior delivery keeps only its own counts", before: frame("prior "+replacement, false), count: 1},
		} {
			name := tc.name + "/plain"
			if restored {
				name = tc.name + "/restored"
			}
			t.Run(name, func(t *testing.T) {
				body := []byte(tc.before + frame(replacement, true) + tc.after + `data: {"candidates":[{"index":0,"finishReason":"STOP"}]}` + "\n\n")
				opts := RelayOptions{RequestID: testRequestID, ProviderID: "a", ExpectedStream: true,
					ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.Gemini}
				if restored {
					opts.PrivacyRestorer = fixture.restorer
				}
				recorder := httptest.NewRecorder()
				result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.Gemini, body, true), opts)
				if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch ||
					result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.UpstreamStatus != 200 {
					t.Errorf("unrepresentable thought reported success: result=%+v err=%v", result, err)
				}
				if (result.FirstSemanticAt != nil) != (tc.before != "") {
					t.Errorf("TTFT does not match prior delivery: result=%+v", result)
				}
				wantCount := uint64(0)
				if restored {
					wantCount = tc.count
				}
				if got := result.PrivacyRestored[replacement]; got != wantCount {
					t.Errorf("restored=%v, want delivered count %d", result.PrivacyRestored, wantCount)
				}
				if strings.Contains(recorder.Body.String(), "response.completed") || strings.Contains(recorder.Body.String(), "later ") {
					t.Errorf("failure emitted a success terminal or later data: %s", recorder.Body.String())
				}
				delivered := replacement
				if restored {
					delivered = value
				}
				if got := strings.Count(recorder.Body.String(), delivered); got != int(tc.count) {
					t.Errorf("wire delivered %d values, want %d: %s", got, tc.count, recorder.Body.String())
				}
			})
		}
	}
}

// Start/usage/finish can legitimately have no output. They must not be rejected
// as lost content or mistaken for delivered semantics when End writes a frame.
func TestNativeStreamZeroOutputMetadata(t *testing.T) {
	const chat = "data: {\"id\":\"chat\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"chat\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	const responses = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"output\":[]}}\n\n"
	for _, tc := range []struct {
		upstream protocol.ID
		body     string
	}{{protocol.OpenAIChat, chat}, {protocol.OpenAIResponses, responses}} {
		for _, client := range []protocol.ID{protocol.Gemini, protocol.Ollama} {
			t.Run(string(tc.upstream)+" to "+string(client), func(t *testing.T) {
				recorder := httptest.NewRecorder()
				callbacks := 0
				result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, tc.upstream, []byte(tc.body), true), RelayOptions{
					RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: client, UpstreamProtocol: tc.upstream,
					OnFirstSemantic: func() { callbacks++ },
				})
				if err != nil || result.TerminalState != TerminalCompleted || result.BusinessSuccess || result.FirstSemanticAt != nil ||
					result.Recovery != (upstream.RecoveryEvidence{}) || len(result.PrivacyRestored) != 0 || callbacks != 0 {
					t.Fatalf("metadata invented semantic delivery: result=%+v callbacks=%d err=%v", result, callbacks, err)
				}
				if text, terminal := decodeNativeClientStream(t, client, recorder.Body.Bytes()); text != "" || !terminal {
					t.Fatalf("metadata stream text=%q terminal=%v", text, terminal)
				}
			})
		}
	}
}

func TestNativeStreamBufferedOutputAccounting(t *testing.T) {
	const value = "NATIVE_BUFFERED_DELIVERY_f019"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	chatTool := fmt.Sprintf("data: {\"id\":\"chat\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call\",\"type\":\"function\",\"function\":{\"name\":\"weather\",\"arguments\":%q}}]}}]}\n\n", `{"city":"`+replacement+`"}`)
	chatText := fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", "after "+replacement)
	const chatEnd = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" + "data: [DONE]\n\n"
	geminiGroup := "data: " + geminiPartsChunk(`[{"functionCall":{"name":"weather","args":{"city":"`+replacement+`"}}},{"text":"after `+replacement+`"}]`) + "\n\n"
	const geminiEnd = "data: {\"candidates\":[{\"index\":0,\"finishReason\":\"STOP\"}]}\n\n"
	for _, source := range []struct {
		name     string
		upstream protocol.ID
		client   protocol.ID
		body     string
		count    uint64
	}{
		{"Chat tool End to Gemini", protocol.OpenAIChat, protocol.Gemini, chatTool + chatEnd, 1},
		{"Chat tool End to Ollama", protocol.OpenAIChat, protocol.Ollama, chatTool + chatEnd, 1},
		{"Chat tool next text to Gemini", protocol.OpenAIChat, protocol.Gemini, chatTool + chatText + chatEnd, 2},
		{"Chat tool next text to Ollama", protocol.OpenAIChat, protocol.Ollama, chatTool + chatText + chatEnd, 2},
		{"Gemini native part group", protocol.Gemini, protocol.Gemini, geminiGroup + geminiEnd, 2},
	} {
		outcomes := []string{"success", "write failure", "flush failure"}
		if source.count == 2 {
			outcomes = append(outcomes, "later flush failure")
		}
		for _, outcome := range outcomes {
			t.Run(source.name+"/"+outcome, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				var writer http.ResponseWriter = recorder
				wantCount := source.count
				switch outcome {
				case "write failure":
					writer, wantCount = &failingWriter{}, 0
				case "flush failure":
					writer, wantCount = &nativeFlushFailWriter{failAt: 1}, 0
				case "later flush failure":
					writer = &nativeFlushFailWriter{failAt: 2}
					if source.upstream == protocol.Gemini {
						// Each native part has a distinct delivery write.
						wantCount = 1
					}
				}
				callbacks := 0
				result, err := Relay(context.Background(), writer, nativeStreamResponse(t, source.upstream, []byte(source.body), true), RelayOptions{
					RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: source.client,
					UpstreamProtocol: source.upstream, PrivacyRestorer: fixture.restorer, OnFirstSemantic: func() { callbacks++ },
				})
				success := outcome == "success"
				if (err == nil) != success || result.BusinessSuccess != success || (result.Recovery.Candidate != 0) != success ||
					(result.FirstSemanticAt != nil) != (wantCount > 0) || callbacks != min(int(wantCount), 1) ||
					result.PrivacyRestored[replacement] != wantCount {
					t.Fatalf("delivery mismatch: result=%+v callbacks=%d err=%v wantCount=%d", result, callbacks, err, wantCount)
				}
				if !success && result.ErrorCode != CodeDownstreamWriteFailed {
					t.Fatalf("wrong failure: result=%+v err=%v", result, err)
				}
				if success {
					name, args, terminal := nativeClientTool(t, source.client, recorder.Body.Bytes())
					if name != "weather" || !strings.Contains(args, value) || !terminal {
						t.Fatalf("tool delivery name=%q args=%q terminal=%v", name, args, terminal)
					}
					text, _ := decodeNativeClientStream(t, source.client, recorder.Body.Bytes())
					if got := uint64(strings.Count(text, value) + strings.Count(args, value)); got != wantCount {
						t.Fatalf("wire delivered count=%d want=%d", got, wantCount)
					}
				}
			})
		}
	}

	// Both whole-object encoders must reject invalid buffered arguments at End,
	// with no semantic timestamp or restored count from their retained call.
	for _, client := range []protocol.ID{protocol.Gemini, protocol.Ollama} {
		t.Run(string(client)+" invalid buffered End", func(t *testing.T) {
			body := strings.Replace(chatTool, `\"}`, `\"`, 1) + chatEnd
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, []byte(body), true), RelayOptions{
				RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: client,
				UpstreamProtocol: protocol.OpenAIChat, PrivacyRestorer: fixture.restorer,
			})
			if err == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess || result.FirstSemanticAt != nil ||
				result.Recovery != (upstream.RecoveryEvidence{}) || len(result.PrivacyRestored) != 0 || result.ErrorCode != CodeUpstreamProtocolMismatch {
				t.Fatalf("failed buffered End claimed delivery: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestNativeStreamErrorFrameIntegrity(t *testing.T) {
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-compatible"})
	const valid = "data: {\"error\":{\"code\":429}}\n\n"
	for _, tc := range []struct {
		name           string
		body           string
		want           upstream.FailureClass
		legacyDeclared bool
	}{
		{name: "valid", body: valid, want: upstream.FailureRateLimit},
		{name: "legal ignored fields", body: ": 注释\r\nid: 合法\r\nretry: 1000\r\nx-extension: kept\r\n" + valid, want: upstream.FailureRateLimit},
		{name: "invalid id utf8", body: "id: \xff\n" + valid},
		{name: "invalid comment utf8", body: ": \xff\n" + valid},
		{name: "invalid extension utf8", body: "x-extension: \xff\n" + valid},
		{name: "invalid data utf8", body: "data: {\"error\":{\"code\":429,\"message\":\"\xff\"}}\n\n"},
		{name: "unterminated frame", body: strings.TrimSuffix(valid, "\n")},
		{name: "truncated json", body: "data: {\"error\":{\"code\":429}\n\n"},
		{name: "duplicate key", body: "data: {\"error\":{\"code\":429,\"code\":429}}\n\n"},
		// Legacy Chat keeps its pre-existing declared-error flag separately
		// from finite classification; the native path grants neither here.
		{name: "over 64KiB", body: `data: {"error":{"code":429,"message":"` + strings.Repeat("x", 64<<10) + `"}}` + "\n\n", legacyDeclared: true},
	} {
		for _, oneByte := range []bool{false, true} {
			name := tc.name + "/bulk"
			if oneByte {
				name = tc.name + "/one byte"
			}
			t.Run(name, func(t *testing.T) {
				for _, client := range []protocol.ID{protocol.OpenAIChat, protocol.AnthropicMessages} {
					recorder := httptest.NewRecorder()
					result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, []byte(tc.body), oneByte), RelayOptions{
						RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: client,
						UpstreamProtocol: protocol.OpenAIChat, FailureClassifier: classifier,
					})
					wantDeclared := tc.want != upstream.FailureNone || (client == protocol.OpenAIChat && tc.legacyDeclared)
					if err == nil || result.TerminalState != TerminalFailed || result.UpstreamStatus != 200 ||
						result.Failure.Class != tc.want || result.UpstreamFailure() != wantDeclared || result.Failure.CanFallback ||
						result.BusinessSuccess || result.FirstSemanticAt != nil || result.Recovery != (upstream.RecoveryEvidence{}) {
						t.Errorf("client=%s result=%+v err=%v, want class %d", client, result, err, tc.want)
					}
				}
			})
		}
	}
}
