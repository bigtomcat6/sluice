package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"sluice/internal/configured"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

func nativeStreamEvents(t *testing.T, id protocol.ID, events []protocol.Event, end bool) []byte {
	t.Helper()
	encoder, err := protocol.NewEncoder(id)
	if err != nil {
		t.Fatalf("new %s encoder: %v", id, err)
	}
	var out bytes.Buffer
	for _, event := range events {
		encoded, err := encoder.Encode(event)
		if err != nil {
			t.Fatalf("encode %s event: %v", id, err)
		}
		out.Write(encoded)
	}
	if end {
		encoded, err := encoder.End()
		if err != nil {
			t.Fatalf("end %s stream: %v", id, err)
		}
		out.Write(encoded)
	}
	return out.Bytes()
}

func nativeStreamTestEvents() []protocol.Event {
	return []protocol.Event{
		{Kind: protocol.EventStart, ID: "native-stream", Model: "vendor/stream"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello stream"},
		{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens: nativeInt64(4), OutputTokens: nativeInt64(2),
		}},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}
}

func nativeStreamResponse(t *testing.T, id protocol.ID, body []byte, oneByte bool) *http.Response {
	t.Helper()
	descriptor, ok := protocol.Lookup(id)
	if !ok {
		t.Fatalf("unknown upstream protocol %s", id)
	}
	var reader io.Reader = bytes.NewReader(body)
	if oneByte {
		reader = iotest.OneByteReader(reader)
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       io.NopCloser(reader),
	}
}

func nativeStreamResponseWithBody(t *testing.T, id protocol.ID, body io.ReadCloser) *http.Response {
	t.Helper()
	descriptor, ok := protocol.Lookup(id)
	if !ok {
		t.Fatalf("unknown upstream protocol %s", id)
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       body,
	}
}

// decodeNativeClientStream validates the relay's client bytes with the real
// client decoder and returns the delivered text and whether a terminal frame
// was observed.
func decodeNativeClientStream(t *testing.T, id protocol.ID, data []byte) (string, bool) {
	t.Helper()
	decoder, err := protocol.NewDecoder(id)
	if err != nil {
		t.Fatalf("new %s decoder: %v", id, err)
	}
	var text strings.Builder
	terminal := false
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			if frame.Terminal {
				terminal = true
			}
			for _, event := range frame.Events {
				if event.Kind == protocol.EventText {
					text.WriteString(event.Text)
				}
			}
		}
	}
	frames, err := decoder.Feed(data)
	if err != nil {
		t.Fatalf("client %s stream is not valid: %v\n%s", id, err, data)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		t.Fatalf("client %s stream is truncated: %v\n%s", id, err, data)
	}
	consume(frames)
	return text.String(), terminal
}

func nativeClientTerminalMarker(id protocol.ID) string {
	switch id {
	case protocol.OpenAIChat:
		return "[DONE]"
	case protocol.OpenAIResponses:
		return "response.completed"
	case protocol.AnthropicMessages:
		return "message_stop"
	case protocol.Gemini:
		return "finishReason"
	case protocol.Ollama:
		return `"done":true`
	}
	return ""
}

func TestNativeStreamCommitAndCancel(t *testing.T) {
	pairs := []struct {
		upstream protocol.ID
		client   protocol.ID
	}{
		{protocol.OpenAIChat, protocol.AnthropicMessages},
		{protocol.OpenAIResponses, protocol.Ollama},
		{protocol.AnthropicMessages, protocol.Gemini},
		{protocol.Gemini, protocol.OpenAIResponses},
		{protocol.Ollama, protocol.OpenAIChat},
	}
	for _, pair := range pairs {
		pair := pair
		t.Run(string(pair.upstream)+" to "+string(pair.client), func(t *testing.T) {
			body := nativeStreamEvents(t, pair.upstream, nativeStreamTestEvents(), true)
			gate := NewCommitGate()
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, pair.upstream, body, true), RelayOptions{
				CommitGate:       gate,
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   pair.client,
				UpstreamProtocol: pair.upstream,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess ||
				result.FirstSemanticAt == nil || result.CommitState != CommitYes || result.UpstreamStatus != 200 ||
				result.DownstreamStatus != 200 || gate.State() != CommitYes || result.Recovery.Candidate == 0 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			descriptor, _ := protocol.Lookup(pair.client)
			if got := recorder.Header().Get("Content-Type"); got != descriptor.StreamContentType {
				t.Fatalf("downstream content type=%q, want %q", got, descriptor.StreamContentType)
			}
			text, terminal := decodeNativeClientStream(t, pair.client, recorder.Body.Bytes())
			if !terminal || !strings.Contains(text, "hello stream") {
				t.Fatalf("terminal=%v text=%q body=%s", terminal, text, recorder.Body.String())
			}
		})
	}

	t.Run("restoration across one-byte frames", func(t *testing.T) {
		const value = "NATIVE_STREAM_RESTORE_VALUE_f81c"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		events := []protocol.Event{
			{Kind: protocol.EventStart, ID: "native-stream", Model: "vendor/stream"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "before " + replacement + " after"},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}
		body := nativeStreamEvents(t, protocol.OpenAIChat, events, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		text, terminal := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes())
		if !terminal || text != "before "+value+" after" {
			t.Fatalf("terminal=%v text=%q", terminal, text)
		}
	})

	t.Run("tool arguments are restored in the stream", func(t *testing.T) {
		const value = "NATIVE_STREAM_TOOL_VALUE_77bd"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		events := []protocol.Event{
			{Kind: protocol.EventStart, ID: "native-stream", Model: "vendor/stream"},
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_native", Name: "weather"},
			{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"` + replacement + `"}`},
			{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
		}
		body := nativeStreamEvents(t, protocol.AnthropicMessages, events, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.AnthropicMessages, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess || result.FirstSemanticAt == nil {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		decoder, _ := protocol.NewDecoder(protocol.OpenAIChat)
		var arguments strings.Builder
		consume := func(frames []protocol.Frame) {
			for _, frame := range frames {
				for _, event := range frame.Events {
					if event.Kind == protocol.EventToolArgs {
						arguments.WriteString(event.Text)
					}
				}
			}
		}
		frames, err := decoder.Feed(recorder.Body.Bytes())
		if err != nil {
			t.Fatalf("client stream: %v", err)
		}
		consume(frames)
		frames, err = decoder.Close()
		if err != nil {
			t.Fatalf("client terminal: %v", err)
		}
		consume(frames)
		if got := arguments.String(); got != `{"city":"`+value+`"}` {
			t.Fatalf("restored arguments=%q body=%s", got, recorder.Body.String())
		}
	})

	t.Run("created frame alone is not semantic success", func(t *testing.T) {
		encoder, _ := protocol.NewEncoder(protocol.OpenAIResponses)
		start, err := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "resp", Model: "vendor/stream"})
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		result, relayErr := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, start, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.OpenAIResponses,
		})
		if relayErr == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess || result.FirstSemanticAt != nil {
			t.Fatalf("result=%+v err=%v", result, relayErr)
		}
		if strings.Contains(recorder.Body.String(), "[DONE]") {
			t.Fatalf("fabricated a successful Chat terminal: %s", recorder.Body.String())
		}
	})

	t.Run("comments alone are not semantic success", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		result, relayErr := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, []byte(": keep-alive\n\n"), false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if relayErr == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess || result.FirstSemanticAt != nil {
			t.Fatalf("result=%+v err=%v", result, relayErr)
		}
	})

	t.Run("cancellation blocks read and closes the body once", func(t *testing.T) {
		body := newNativeBlockingBody()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-body.started
			cancel()
		}()
		recorder := httptest.NewRecorder()
		result, err := Relay(ctx, recorder, nativeStreamResponseWithBody(t, protocol.AnthropicMessages, body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
		})
		if err == nil || result.TerminalState != TerminalCancelled ||
			result.ErrorCode != CodeCancelled || result.CommitState != CommitNo || recorder.Body.Len() != 0 {
			t.Fatalf("result=%+v err=%v body=%q", result, err, recorder.Body.String())
		}
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("body closed %d times, want exactly once", got)
		}
	})
}

type nativeBlockingBody struct {
	startedOnce sync.Once
	started     chan struct{}
	closed      chan struct{}
	closedOnce  sync.Once
	closes      atomic.Int32
}

func newNativeBlockingBody() *nativeBlockingBody {
	return &nativeBlockingBody{started: make(chan struct{}), closed: make(chan struct{})}
}

func (b *nativeBlockingBody) Read([]byte) (int, error) {
	b.startedOnce.Do(func() { close(b.started) })
	<-b.closed
	return 0, io.EOF
}

func (b *nativeBlockingBody) Close() error {
	b.closes.Add(1)
	b.closedOnce.Do(func() { close(b.closed) })
	return nil
}

func TestNativeStreamTerminals(t *testing.T) {
	t.Run("valid native terminals", func(t *testing.T) {
		pairs := []struct {
			upstream protocol.ID
			client   protocol.ID
		}{
			{protocol.OpenAIChat, protocol.AnthropicMessages},
			{protocol.OpenAIResponses, protocol.Ollama},
			{protocol.AnthropicMessages, protocol.Gemini},
			{protocol.Gemini, protocol.OpenAIResponses},
			{protocol.Ollama, protocol.OpenAIChat},
		}
		for _, pair := range pairs {
			body := nativeStreamEvents(t, pair.upstream, nativeStreamTestEvents(), true)
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, pair.upstream, body, false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   pair.client,
				UpstreamProtocol: pair.upstream,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("%s -> %s result=%+v err=%v", pair.upstream, pair.client, result, err)
			}
			if _, terminal := decodeNativeClientStream(t, pair.client, recorder.Body.Bytes()); !terminal {
				t.Fatalf("%s -> %s did not produce a client terminal: %s", pair.upstream, pair.client, recorder.Body.String())
			}
		}
	})

	messagesStart := nativeStreamEvents(t, protocol.AnthropicMessages, []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg", Model: "vendor/messages"},
	}, false)
	messagesData := nativeStreamEvents(t, protocol.AnthropicMessages, []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg", Model: "vendor/messages"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "partial"},
	}, false)
	responsesStart := nativeStreamEvents(t, protocol.OpenAIResponses, []protocol.Event{
		{Kind: protocol.EventStart, ID: "resp", Model: "vendor/responses"},
	}, false)
	chatPartial := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
		{Kind: protocol.EventStart, ID: "chatcmpl", Model: "vendor/chat"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "partial"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, false)
	ollamaPartial := nativeStreamEvents(t, protocol.Ollama, []protocol.Event{
		{Kind: protocol.EventStart, ID: "ollama", Model: "vendor/ollama"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "partial"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, false)
	geminiPartial := nativeStreamEvents(t, protocol.Gemini, []protocol.Event{
		{Kind: protocol.EventStart, ID: "gemini", Model: "vendor/gemini"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "partial"},
	}, false)
	geminiValid := nativeStreamEvents(t, protocol.Gemini, nativeStreamTestEvents(), true)
	geminiTrailing := append(append([]byte(nil), geminiValid...), []byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"late\"}]},\"index\":0}],\"modelVersion\":\"vendor/gemini\"}\n\n")...)
	geminiTruncated := append([]byte(nil), geminiValid...)
	geminiTruncated = geminiTruncated[:len(geminiTruncated)-2]
	unknownResponses := append(append([]byte(nil), responsesStart...), []byte("data: {\"type\":\"response.mystery\",\"sequence_number\":2}\n\n")...)
	invalidUTF8 := []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"\xff\":1}}\n\n")
	const errorSentinel = "TEST_ONLY_STREAM_ERROR_SENTINEL"
	messagesError := []byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"" + errorSentinel + "\"}}\n\n")
	messagesDataThenError := append(append([]byte(nil), messagesData...), messagesError...)
	chatDuplicateTerminal := append(append([]byte(nil), chatPartial...), []byte("data: [DONE]\n\n")...)
	chatDuplicateTerminal = append(chatDuplicateTerminal, []byte("data: [DONE]\n\n")...)

	cases := []struct {
		name     string
		upstream protocol.ID
		client   protocol.ID
		body     []byte
	}{
		{name: "empty stream", upstream: protocol.OpenAIChat, client: protocol.AnthropicMessages},
		{name: "chat ends before DONE", upstream: protocol.OpenAIChat, client: protocol.AnthropicMessages, body: chatPartial},
		{name: "messages ends before message_stop", upstream: protocol.AnthropicMessages, client: protocol.OpenAIChat, body: messagesData},
		{name: "responses has only created", upstream: protocol.OpenAIResponses, client: protocol.OpenAIChat, body: responsesStart},
		{name: "ollama ends before done", upstream: protocol.Ollama, client: protocol.OpenAIChat, body: ollamaPartial},
		{name: "gemini ends before finish", upstream: protocol.Gemini, client: protocol.OpenAIChat, body: geminiPartial},
		{name: "gemini content after finish", upstream: protocol.Gemini, client: protocol.OpenAIChat, body: geminiTrailing},
		{name: "gemini truncated final frame", upstream: protocol.Gemini, client: protocol.OpenAIChat, body: geminiTruncated},
		{name: "duplicate terminal", upstream: protocol.OpenAIChat, client: protocol.AnthropicMessages, body: chatDuplicateTerminal},
		{name: "invalid utf8", upstream: protocol.OpenAIResponses, client: protocol.OpenAIChat, body: invalidUTF8},
		{name: "unknown typed event", upstream: protocol.OpenAIResponses, client: protocol.OpenAIChat, body: unknownResponses},
		{name: "error before data", upstream: protocol.AnthropicMessages, client: protocol.OpenAIChat, body: messagesError},
		{name: "error after data", upstream: protocol.AnthropicMessages, client: protocol.OpenAIChat, body: messagesDataThenError},
		{name: "messages start only", upstream: protocol.AnthropicMessages, client: protocol.OpenAIChat, body: messagesStart},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, tc.upstream, tc.body, false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   tc.client,
				UpstreamProtocol: tc.upstream,
			})
			if err == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess ||
				result.UpstreamStatus != 200 || result.DownstreamStatus == 0 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if marker := nativeClientTerminalMarker(tc.client); marker != "" && strings.Contains(recorder.Body.String(), marker) {
				t.Fatalf("failure fabricated a client success terminal %q: %s", marker, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), errorSentinel) {
				t.Fatalf("failure reflected upstream error text: %s", recorder.Body.String())
			}
		})
	}

	t.Run("committed stream error keeps the real HTTP status", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.AnthropicMessages, messagesDataThenError, true), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.AnthropicMessages,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.CommitState != CommitYes ||
			result.UpstreamStatus != 200 || result.DownstreamStatus != 200 || recorder.Code != 200 {
			t.Fatalf("result=%+v err=%v status=%d", result, err, recorder.Code)
		}
		if strings.Contains(recorder.Body.String(), "[DONE]") || strings.Contains(recorder.Body.String(), errorSentinel) {
			t.Fatalf("committed failure body=%s", recorder.Body.String())
		}
	})
}

// nativeClientTool decodes a client stream and returns the delivered tool name,
// concatenated argument text and terminal marker.
func nativeClientTool(t *testing.T, id protocol.ID, data []byte) (name, arguments string, terminal bool) {
	t.Helper()
	decoder, err := protocol.NewDecoder(id)
	if err != nil {
		t.Fatalf("new %s decoder: %v", id, err)
	}
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			if frame.Terminal {
				terminal = true
			}
			for _, event := range frame.Events {
				switch event.Kind {
				case protocol.EventToolStart:
					name = event.Name
				case protocol.EventToolArgs:
					arguments += event.Text
				}
			}
		}
	}
	frames, err := decoder.Feed(data)
	if err != nil {
		t.Fatalf("client %s stream is not valid: %v", id, err)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		t.Fatalf("client %s stream is truncated: %v", id, err)
	}
	consume(frames)
	return name, arguments, terminal
}

// nativeFlushFailWriter accepts writes and fails the configured flush.
type nativeFlushFailWriter struct {
	header  http.Header
	writes  int
	failAt  int
	flushes int
}

func (w *nativeFlushFailWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *nativeFlushFailWriter) WriteHeader(int) {}
func (w *nativeFlushFailWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}
func (w *nativeFlushFailWriter) FlushError() error {
	w.flushes++
	if w.flushes >= w.failAt {
		return errors.New("downstream flush failed")
	}
	return nil
}

// nativeCancelFlushWriter cancels the request after a successful flush.
type nativeCancelFlushWriter struct {
	*httptest.ResponseRecorder
	cancel func()
}

func (w *nativeCancelFlushWriter) FlushError() error {
	w.ResponseRecorder.Flush()
	w.cancel()
	return nil
}

// TestNativeStreamBufferedToolDelivery pins that a Chat tool-only stream
// converted to Gemini or Ollama is successful only when the encoder's buffered
// tool frame is actually written and flushed at End.
func TestNativeStreamBufferedToolDelivery(t *testing.T) {
	body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
		{Kind: protocol.EventStart, ID: "chatcmpl-tool", Model: "vendor/chat"},
		{Kind: protocol.EventToolStart, Index: 0, ID: "call_native", Name: "weather"},
		{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"Paris"}`},
		{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
	}, true)
	for _, client := range []protocol.ID{protocol.Gemini, protocol.Ollama} {
		client := client
		t.Run(string(client), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   client,
				UpstreamProtocol: protocol.OpenAIChat,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess ||
				result.FirstSemanticAt == nil || result.Recovery.Candidate == 0 {
				t.Fatalf("result=%+v err=%v body=%s", result, err, recorder.Body.String())
			}
			name, arguments, terminal := nativeClientTool(t, client, recorder.Body.Bytes())
			if name != "weather" || !strings.Contains(arguments, "Paris") || !terminal {
				t.Fatalf("client tool name=%q arguments=%q terminal=%v body=%s", name, arguments, terminal, recorder.Body.String())
			}
		})
	}

	t.Run("failed End write is not delivery", func(t *testing.T) {
		result, err := Relay(context.Background(), &failingWriter{}, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed ||
			result.BusinessSuccess || result.FirstSemanticAt != nil || result.Recovery.Candidate != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})

	t.Run("failed End flush is not delivery", func(t *testing.T) {
		result, err := Relay(context.Background(), &nativeFlushFailWriter{failAt: 1}, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed ||
			result.BusinessSuccess || result.FirstSemanticAt != nil || result.Recovery.Candidate != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// TestNativeStreamHTTP200ErrorEvidence pins the legacy Chat stream evidence for
// a bounded, validated error frame even when the client protocol is not Chat.
func TestNativeStreamHTTP200ErrorEvidence(t *testing.T) {
	const sentinel = "TEST_ONLY_NATIVE_STREAM_ERROR_SENTINEL"
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-compatible"})
	body := []byte(`data: {"error":{"code":429,"message":"` + sentinel + `"}}` + "\n\n")

	legacyRecorder := httptest.NewRecorder()
	legacy, legacyErr := Relay(context.Background(), legacyRecorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
		RequestID:         testRequestID,
		ProviderID:        "a",
		ExpectedStream:    true,
		FailureClassifier: classifier,
	})
	if legacyErr == nil || legacy.Failure.Class != upstream.FailureRateLimit || !legacy.UpstreamFailure() {
		t.Fatalf("legacy result=%+v err=%v", legacy, legacyErr)
	}

	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
		RequestID:         testRequestID,
		ProviderID:        "a",
		ExpectedStream:    true,
		ClientProtocol:    protocol.AnthropicMessages,
		UpstreamProtocol:  protocol.OpenAIChat,
		FailureClassifier: classifier,
	})
	if err == nil || result.TerminalState != TerminalFailed || result.BusinessSuccess {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if result.UpstreamStatus != 200 || result.Failure.Class != upstream.FailureRateLimit ||
		result.Failure.Evidence != upstream.EvidenceChatProtocol || result.Failure.CanFallback || !result.UpstreamFailure() {
		t.Fatalf("upstream=%d failure=%+v upstreamFailure=%v", result.UpstreamStatus, result.Failure, result.UpstreamFailure())
	}
	if strings.Contains(recorder.Body.String(), sentinel) {
		t.Fatalf("evidence path reflected upstream error text: %s", recorder.Body.String())
	}

	t.Run("split error frame", func(t *testing.T) {
		splitRecorder := httptest.NewRecorder()
		splitResult, splitErr := Relay(context.Background(), splitRecorder, nativeStreamResponse(t, protocol.OpenAIChat, append(body, []byte(`data: {"partial"`)...), true), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ExpectedStream:    true,
			ClientProtocol:    protocol.AnthropicMessages,
			UpstreamProtocol:  protocol.OpenAIChat,
			FailureClassifier: classifier,
		})
		if splitErr == nil || splitResult.Failure.Class != upstream.FailureRateLimit ||
			splitResult.Failure.Evidence != upstream.EvidenceChatProtocol || !splitResult.UpstreamFailure() {
			t.Fatalf("result=%+v err=%v", splitResult, splitErr)
		}
	})

	t.Run("error after committed data", func(t *testing.T) {
		data := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-error", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "delivered"},
		}, false)
		committedRecorder := httptest.NewRecorder()
		committedResult, committedErr := Relay(context.Background(), committedRecorder, nativeStreamResponse(t, protocol.OpenAIChat, append(data, body...), true), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ExpectedStream:    true,
			ClientProtocol:    protocol.AnthropicMessages,
			UpstreamProtocol:  protocol.OpenAIChat,
			FailureClassifier: classifier,
		})
		if committedErr == nil || committedResult.CommitState != CommitYes ||
			committedResult.UpstreamStatus != 200 || committedResult.DownstreamStatus != 200 ||
			committedResult.Failure.Class != upstream.FailureRateLimit || !committedResult.UpstreamFailure() {
			t.Fatalf("result=%+v err=%v", committedResult, committedErr)
		}
		if strings.Contains(committedRecorder.Body.String(), sentinel) {
			t.Fatalf("committed evidence path reflected upstream error text: %s", committedRecorder.Body.String())
		}
	})

	invalid := []struct {
		name string
		body []byte
	}{
		{name: "truncated", body: []byte(`data: {"error":{"code":429}` + "\n\n")},
		{name: "duplicate keys", body: []byte(`data: {"error":{"code":429},"error":{"code":429}}` + "\n\n")},
		{name: "over classification bound", body: []byte(`data: {"error":{"code":429,"message":"` + strings.Repeat("x", 64<<10) + `"}}` + "\n\n")},
		{name: "oversized", body: []byte(`data: {"error":{"code":429,"message":"` + strings.Repeat("x", MaxSSEEventBytes) + `"}}` + "\n\n")},
	}
	for _, tc := range invalid {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			invalidRecorder := httptest.NewRecorder()
			invalidResult, invalidErr := Relay(context.Background(), invalidRecorder, nativeStreamResponse(t, protocol.OpenAIChat, tc.body, false), RelayOptions{
				RequestID:         testRequestID,
				ProviderID:        "a",
				ExpectedStream:    true,
				ClientProtocol:    protocol.AnthropicMessages,
				UpstreamProtocol:  protocol.OpenAIChat,
				FailureClassifier: classifier,
			})
			if invalidErr == nil || invalidResult.Failure.Class != upstream.FailureNone || invalidResult.UpstreamFailure() {
				t.Fatalf("result=%+v err=%v", invalidResult, invalidErr)
			}
		})
	}
}

// TestNativeStreamUsageEvidencePreserved pins that the Chat DONE marker never
// erases an earlier valid usage observation, and that other protocols' terminal
// usage frames remain observational.
func TestNativeStreamUsageEvidencePreserved(t *testing.T) {
	for _, upstreamID := range []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	} {
		upstreamID := upstreamID
		t.Run(string(upstreamID), func(t *testing.T) {
			body := nativeStreamEvents(t, upstreamID, nativeStreamTestEvents(), true)
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, upstreamID, body, false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   nativeOtherClient(upstreamID),
				UpstreamProtocol: upstreamID,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if result.Usage == nil || result.Usage.State == usage.UsageInvalid {
				t.Fatalf("usage=%+v", result.Usage)
			}
			if upstreamID == protocol.OpenAIChat {
				if result.Usage.Usage.PromptTokens == nil || *result.Usage.Usage.PromptTokens != 4 ||
					result.Usage.Usage.OutputTokens == nil || *result.Usage.Usage.OutputTokens != 2 {
					t.Fatalf("usage=%+v", result.Usage)
				}
				return
			}
			if result.Usage.Usage.PromptTokens == nil && result.Usage.Usage.OutputTokens == nil {
				t.Fatalf("terminal usage frame was not observed: %+v", result.Usage)
			}
		})
	}

	t.Run("invalid usage stays invalid", func(t *testing.T) {
		body := []byte("data: {\"id\":\"chatcmpl-usage\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-usage\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"id\":\"chatcmpl-usage\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[],\"usage\":{\"prompt_tokens\":\"bad\",\"completion_tokens\":2}}\n\n" +
			"data: [DONE]\n\n")
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.Usage == nil || result.Usage.State != usage.UsageInvalid {
			t.Fatalf("usage=%+v, want invalid", result.Usage)
		}
	})
}

// TestNativeStreamRestoredCounts pins that each restored count is merged only
// after the output that carries it was written and flushed. Buffered Gemini
// tool output waits for End; a failed write/flush never claims its counts.
func TestNativeStreamRestoredCounts(t *testing.T) {
	const value = "NATIVE_STREAM_RESTORED_COUNT_5c2d"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	cut := len(replacement) / 2

	t.Run("complete text", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "before " + replacement + " after"},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("restored counts=%v, want exactly 1", result.PrivacyRestored)
		}
		text, terminal := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes())
		if !terminal || text != "before "+value+" after" {
			t.Fatalf("terminal=%v text=%q", terminal, text)
		}
	})

	t.Run("tail across events", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "before " + replacement[:cut]},
			{Kind: protocol.EventText, ItemIndex: 0, Text: replacement[cut:] + " after"},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("restored counts=%v, want exactly 1", result.PrivacyRestored)
		}
	})

	for _, client := range []protocol.ID{protocol.Gemini, protocol.Ollama} {
		client := client
		t.Run("tool-only End buffered "+string(client), func(t *testing.T) {
			body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
				{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
				{Kind: protocol.EventToolStart, Index: 0, ID: "call_count", Name: "weather"},
				{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"` + replacement + `"}`},
				{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
			}, true)
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "a",
				ExpectedStream:   true,
				ClientProtocol:   client,
				UpstreamProtocol: protocol.OpenAIChat,
				PrivacyRestorer:  fixture.restorer,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
				t.Fatalf("restored counts=%v, want exactly 1", result.PrivacyRestored)
			}
		})
	}

	t.Run("End write failure claims nothing", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_count", Name: "weather"},
			{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"` + replacement + `"}`},
			{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
		}, true)
		result, err := Relay(context.Background(), &failingWriter{}, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("failed End write reported restored counts=%v", result.PrivacyRestored)
		}
	})

	t.Run("End flush failure claims nothing", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_count", Name: "weather"},
			{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"` + replacement + `"}`},
			{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
		}, true)
		result, err := Relay(context.Background(), &nativeFlushFailWriter{failAt: 1}, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("failed End flush reported restored counts=%v", result.PrivacyRestored)
		}
	})

	t.Run("partial delivery keeps only written counts", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "first " + replacement},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "second " + replacement},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		result, err := Relay(context.Background(), &nativeFlushFailWriter{failAt: 3}, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("partial delivery restored counts=%v, want exactly the first write", result.PrivacyRestored)
		}
	})

	t.Run("cancellation keeps only written counts", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "first " + replacement},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "second " + replacement},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		ctx, cancel := context.WithCancel(context.Background())
		recorder := httptest.NewRecorder()
		writer := &nativeCancelFlushWriter{ResponseRecorder: recorder, cancel: cancel}
		result, err := Relay(ctx, writer, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Ollama,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err == nil || result.TerminalState != TerminalCancelled || result.ErrorCode != CodeCancelled {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("cancelled stream restored counts=%v, want exactly the first write", result.PrivacyRestored)
		}
	})

	t.Run("Gemini part group counts each output", func(t *testing.T) {
		frame := func(parts string) []byte {
			return []byte("data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":" + parts + "}}]}\n\n")
		}
		body := append(frame(`[{"text":"A `+replacement+`"},{"text":"B `+replacement+`"}]`),
			[]byte("data: {\"candidates\":[{\"index\":0,\"finishReason\":\"STOP\"}]}\n\n")...)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.Gemini, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.Gemini,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 2 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("restored counts=%v, want 2", result.PrivacyRestored)
		}
		text, terminal := decodeNativeClientStream(t, protocol.Gemini, recorder.Body.Bytes())
		if !terminal || strings.Count(text, value) != 2 {
			t.Fatalf("terminal=%v text=%q", terminal, text)
		}
	})

	t.Run("nil restorer does not invent counts", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-count", Model: "vendor/chat"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "plain " + replacement},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("nil restorer reported restored counts=%v", result.PrivacyRestored)
		}
		text, _ := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes())
		if !strings.Contains(text, replacement) {
			t.Fatalf("nil restorer changed text=%q", text)
		}
	})

	t.Run("legacy Chat counts stay", func(t *testing.T) {
		body := append(privacyStreamFrame(t, map[string]any{"content": "before " + replacement + " after"}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop")...)
		body = append(body, []byte("data: [DONE]\n\n")...)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, sseResponse(body), RelayOptions{
			RequestID:       testRequestID,
			ProviderID:      "a",
			ExpectedStream:  true,
			PrivacyRestorer: fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("legacy Chat restored counts=%v", result.PrivacyRestored)
		}
	})
}

// TestNativeRestoreEmptyOutputCounts pins the contract edge where a restored
// TextResult carries a completed count but no visible text. The count must stay
// attached to an emitted output so it is not lost; the relay still confirms it
// only after that output is written.
func TestNativeRestoreEmptyOutputCounts(t *testing.T) {
	restore := newNativeRestore(nil)
	var out []nativeRestoredEvent
	err := restore.appendRestored(
		protocol.Event{Kind: protocol.EventText, ItemIndex: 0},
		privacy.ChannelKey{Choice: 0, Field: privacy.FieldContent},
		privacy.TextResult{Restored: map[string]uint64{"{{COUNT_ONLY}}": 1}},
		&out,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Event.Kind != protocol.EventText || out[0].Event.Text != "" ||
		out[0].Restored["{{COUNT_ONLY}}"] != 1 {
		t.Fatalf("outputs=%+v, want one empty text output carrying the count", out)
	}
}
