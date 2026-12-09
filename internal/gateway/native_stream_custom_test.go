package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// scriptedChunk is one upstream read. expectFlush says that processing this
// chunk must have written and flushed at least one downstream SSE frame before
// the next read starts. Text and reasoning deltas carry that expectation so the
// test detects whole-response buffering.
type scriptedChunk struct {
	body        string
	label       string
	expectFlush bool
}

type scriptedFlushReader struct {
	t           *testing.T
	chunks      []scriptedChunk
	index       int
	prevExpect  bool
	prevLabel   string
	lastFlushes int
	writer      *frameFlushRecorder
}

func (r *scriptedFlushReader) Close() error { return nil }

func (r *scriptedFlushReader) Read(p []byte) (int, error) {
	if r.prevExpect && r.writer.flushes == r.lastFlushes {
		r.t.Errorf("chunk %q produced no downstream flush before the next read", r.prevLabel)
	}
	if r.index == len(r.chunks) {
		return 0, io.EOF
	}
	chunk := r.chunks[r.index]
	r.index++
	r.prevExpect = chunk.expectFlush
	r.prevLabel = chunk.label
	r.lastFlushes = r.writer.flushes
	n := copy(p, chunk.body)
	if n != len(chunk.body) {
		r.t.Fatalf("scripted chunk %q exceeded the relay read buffer", chunk.label)
	}
	return n, nil
}

type frameFlushRecorder struct {
	headers http.Header
	body    bytes.Buffer
	flushes int
	writes  int
}

func (w *frameFlushRecorder) Header() http.Header { return w.headers }
func (w *frameFlushRecorder) WriteHeader(int)     {}
func (w *frameFlushRecorder) Write(p []byte) (int, error) {
	w.writes++
	return w.body.Write(p)
}
func (w *frameFlushRecorder) Flush() { w.flushes++ }

func chatChunk(delta string, finish string) string {
	return `data: {"id":"chatcmpl-custom","object":"chat.completion.chunk","created":1,"model":"wire","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}` + "\n\n"
}

// TestNativeStreamCustomToolFlushesEachIncrement pins the CX1 stream lane: a
// Chat custom-tool function call becomes a Responses custom_tool_call with
// custom input delta/done events, while text and reasoning increments still
// flush on their own upstream frames.
func TestNativeStreamCustomToolFlushesEachIncrement(t *testing.T) {
	chunks := []scriptedChunk{
		{label: "start", body: chatChunk(`{"role":"assistant"}`, "null")},
		{label: "text", body: chatChunk(`{"content":"alpha"}`, "null"), expectFlush: true},
		{label: "reasoning", body: chatChunk(`{"reasoning_content":"thinking"}`, "null"), expectFlush: true},
		{label: "tool", body: chatChunk(`{"tool_calls":[{"index":0,"id":"call_custom","type":"function","function":{"name":"synthetic_custom","arguments":"{\"input\":\"free form\"}"}}]}`, "null"), expectFlush: true},
		{label: "finish", body: chatChunk(`{}`, `"tool_calls"`)},
		{label: "done", body: "data: [DONE]\n\n"},
	}
	writer := &frameFlushRecorder{headers: http.Header{}}
	reader := &scriptedFlushReader{t: t, chunks: chunks, writer: writer}
	names := protocol.NewToolNameMap([]protocol.ToolName{{
		Alias:  "synthetic_custom",
		Name:   "synthetic_custom",
		Custom: true,
	}})
	result, err := Relay(context.Background(), writer, nativeStreamResponseWithBody(t, protocol.OpenAIChat, reader), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "a",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIChat,
		ToolNames:        names,
	})
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("result=%+v err=%v body=%s", result, err, writer.body.String())
	}
	if reader.index != len(chunks) {
		t.Fatalf("relay stopped after %d/%d upstream chunks", reader.index, len(chunks))
	}
	if writer.writes == 0 || writer.flushes == 0 {
		t.Fatalf("writes=%d flushes=%d", writer.writes, writer.flushes)
	}
	body := writer.body.String()
	for _, want := range []string{
		"response.output_text.delta",
		"alpha",
		"response.reasoning_summary_text.delta",
		"thinking",
		`"type":"custom_tool_call"`,
		`"name":"synthetic_custom"`,
		"response.custom_tool_call_input.delta",
		"response.custom_tool_call_input.done",
		`"input":"free form"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("client stream is missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "function_call_arguments") {
		t.Fatalf("custom tool used function_call_arguments: %s", body)
	}
}

// TestNativeStreamCustomToolMalformedTerminalEmitsErrorAfterCommit covers a
// committed Chat stream whose custom wrapper is malformed at the source
// terminal. The Responses client must receive the in-stream error event, not a
// silent EOF, and no partial custom completion frame.
func TestNativeStreamCustomToolMalformedTerminalEmitsErrorAfterCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		arguments string
	}{
		{name: "invalid json", arguments: `{"input":`},
		{name: "missing input", arguments: `{}`},
		{name: "nonstring input", arguments: `{"input":1}`},
		{name: "null input", arguments: `{"input":null}`},
		{name: "uppercase only", arguments: `{"INPUT":"wrong"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := chatChunk(`{"role":"assistant"}`, "null") +
				chatChunk(`{"content":"answer"}`, "null") +
				chatChunk(`{"tool_calls":[{"index":0,"id":"call_custom","type":"function","function":{"name":"synthetic_custom","arguments":`+strconv.Quote(tc.arguments)+`}}]}`, "null") +
				chatChunk(`{}`, `"tool_calls"`) +
				"data: [DONE]\n\n"
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, []byte(body), false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   protocol.OpenAIResponses,
				UpstreamProtocol: protocol.OpenAIChat,
				ToolNames: protocol.NewToolNameMap([]protocol.ToolName{{
					Alias:  "synthetic_custom",
					Name:   "synthetic_custom",
					Custom: true,
				}}),
			})
			if err == nil || result.TerminalState != TerminalFailed ||
				result.BusinessSuccess || result.ErrorCode != CodeUpstreamProtocolMismatch {
				t.Fatalf("malformed custom terminal result=%+v err=%v", result, err)
			}
			wire := recorder.Body.String()
			if !strings.Contains(wire, "event: error") ||
				!strings.Contains(wire, `"type":"error"`) ||
				!strings.Contains(wire, CodeUpstreamProtocolMismatch) {
				t.Fatalf("committed failure did not emit a Responses error event: %s", wire)
			}
			if strings.Contains(wire, "response.completed") ||
				strings.Contains(wire, "response.custom_tool_call_input.done") {
				t.Fatalf("malformed custom terminal emitted completion frames: %s", wire)
			}
		})
	}
}

func TestNativeStreamCustomToolCountsOnlyDeliveredRestorations(t *testing.T) {
	const value = "SYNTHETIC_CUSTOM_RESTORED"
	for _, tc := range []struct {
		name, closeArgs string
		wantCount       uint64
		wantTerminal    TerminalState
	}{
		{"completed", `}`, 2, TerminalCompleted},
		{"malformed", "", 1, TerminalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPrivacyWordFixture(t, value)
			replacement := fixture.replacement[value]
			args := `{"input":"` + replacement + `"` + tc.closeArgs
			chunks := []scriptedChunk{
				{label: "tool", body: chatChunk(`{"tool_calls":[{"index":0,"id":"call_custom","type":"function","function":{"name":"synthetic_custom","arguments":`+strconv.Quote(args)+`}}]}`, "null"), expectFlush: true},
				{label: "text", body: chatChunk(`{"content":`+strconv.Quote(replacement+" delivered")+`}`, "null"), expectFlush: true},
				{label: "reasoning", body: chatChunk(`{"reasoning_content":"reasoning"}`, "null"), expectFlush: true},
				{label: "finish", body: chatChunk(`{}`, `"tool_calls"`)},
				{label: "done", body: "data: [DONE]\n\n"},
			}
			writer := &frameFlushRecorder{headers: http.Header{}}
			reader := &scriptedFlushReader{t: t, chunks: chunks, writer: writer}
			result, err := Relay(context.Background(), writer, nativeStreamResponseWithBody(t, protocol.OpenAIChat, reader), RelayOptions{
				RequestID: testRequestID, ExpectedStream: true,
				ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIChat,
				ToolNames:       protocol.NewToolNameMap([]protocol.ToolName{{Alias: "synthetic_custom", Name: "synthetic_custom", Custom: true}}),
				PrivacyRestorer: fixture.restorer,
			})
			if result.TerminalState != tc.wantTerminal || (err == nil) != (tc.wantTerminal == TerminalCompleted) {
				t.Fatalf("terminal=%v err=%v body=%s", result.TerminalState, err, writer.body.String())
			}
			wire := writer.body.String()
			if !strings.Contains(wire, value+" delivered") || strings.Contains(wire, `"input":"`+value+`"`) != (tc.wantTerminal == TerminalCompleted) {
				t.Fatalf("unexpected delivered output: %s", wire)
			}
			if tc.wantTerminal == TerminalFailed && strings.Contains(wire, "response.reasoning_summary_text.done") {
				t.Fatalf("failed terminal leaked a buffered completion frame: %s", wire)
			}
			if got := result.PrivacyRestored[replacement]; got != tc.wantCount || len(result.PrivacyRestored) != 1 {
				t.Fatalf("restored count=%d, want %d", got, tc.wantCount)
			}
		})
	}
}
