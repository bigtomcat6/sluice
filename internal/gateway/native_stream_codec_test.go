package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// This file exercises the native stream codec seam. The default factory
// resolves to the Go oracle adapter; tests select the production Rust adapter
// through the same seam, and the raw Responses bypass never consults it. The
// Rust adapter maps only typed facts; it never parses upstream JSON in Go.

const (
	seamUpstream   protocol.ID = protocol.OpenAIChat
	seamClient     protocol.ID = protocol.AnthropicMessages
	seamModel                  = "seam-model"
	seamResponseID             = "msg_0123456789abcdef01234567"
)

func seamWithCodecFactory(t *testing.T, factory func(*relayRun) nativeStreamCodec) {
	t.Helper()
	previous := nativeStreamCodecFactory
	nativeStreamCodecFactory = factory
	t.Cleanup(func() { nativeStreamCodecFactory = previous })
}

// Without the explicit F2b build tag the untouched factory is the frozen Go
// oracle adapter.
func TestNativeStreamCodecDefaultIsGo(t *testing.T) {
	if _, ok := nativeStreamCodecFactory(&relayRun{}).(goNativeStreamCodec); !ok {
		t.Fatalf("default codec factory = %T, want the frozen Go adapter", nativeStreamCodecFactory(&relayRun{}))
	}
}

func seamChatBody(t *testing.T) []byte {
	t.Helper()
	stop := "stop"
	frames := []any{
		map[string]any{
			"id": "chatcmpl-seam", "object": "chat.completion.chunk",
			"created": 1700000000, "model": seamModel,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}},
		},
		map[string]any{
			"id": "chatcmpl-seam", "object": "chat.completion.chunk",
			"created": 1700000000, "model": seamModel,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "hello"}, "finish_reason": nil}},
		},
		map[string]any{
			"id": "chatcmpl-seam", "object": "chat.completion.chunk",
			"created": 1700000000, "model": seamModel,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": " seam"}, "finish_reason": nil}},
		},
		map[string]any{
			"id": "chatcmpl-seam", "object": "chat.completion.chunk",
			"created": 1700000000, "model": seamModel,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": stop}},
		},
		map[string]any{
			"id": "chatcmpl-seam", "object": "chat.completion.chunk",
			"created": 1700000000, "model": seamModel,
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens": 4, "completion_tokens": 10,
				"prompt_tokens_details":     map[string]any{"cached_tokens": 2},
				"completion_tokens_details": map[string]any{"reasoning_tokens": 2},
			},
		},
	}
	var body bytes.Buffer
	for _, frame := range frames {
		data, err := json.Marshal(frame)
		if err != nil {
			t.Fatalf("marshal chat frame: %v", err)
		}
		body.WriteString("data: ")
		body.Write(data)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")
	return body.Bytes()
}

func seamRunRelay(t *testing.T, upstreamID, clientID protocol.ID, body []byte, oneByte bool) (RelayResult, []byte) {
	t.Helper()
	descriptor, ok := protocol.Lookup(upstreamID)
	if !ok {
		t.Fatalf("unknown upstream %s", upstreamID)
	}
	var reader io.Reader = bytes.NewReader(body)
	if oneByte {
		reader = iotest.OneByteReader(reader)
	}
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       io.NopCloser(reader),
	}
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, response, RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   clientID,
		UpstreamProtocol: upstreamID,
	})
	if err != nil {
		t.Fatalf("relay %s -> %s: %v", upstreamID, clientID, err)
	}
	return result, recorder.Body.Bytes()
}

type seamRecordingCodec struct {
	inner        nativeStreamCodec
	decoderCalls int
	encoderCalls int
	closeCalls   int
}

func (c *seamRecordingCodec) NewDecoder() (nativeStreamDecoder, error) {
	c.decoderCalls++
	return c.inner.NewDecoder()
}

func (c *seamRecordingCodec) NewEncoder() (nativeStreamEncoder, error) {
	c.encoderCalls++
	return c.inner.NewEncoder()
}

func (c *seamRecordingCodec) Release() {
	c.closeCalls++
	c.inner.Release()
}

// The actual relay must resolve its decoder and encoder through the seam. The
// frozen Go backend wrapped this way must produce the same client wire as the
// default factory.
func TestNativeStreamCodecSeamIsUsedByRelay(t *testing.T) {
	body := seamChatBody(t)
	_, baselineWire := seamRunRelay(t, seamUpstream, seamClient, body, true)

	recording := &seamRecordingCodec{inner: goNativeStreamCodec{
		upstream: seamUpstream,
		client:   seamClient,
	}}
	seamWithCodecFactory(t, func(*relayRun) nativeStreamCodec { return recording })
	_, seamWire := seamRunRelay(t, seamUpstream, seamClient, body, true)

	if recording.decoderCalls != 1 || recording.encoderCalls != 1 || recording.closeCalls != 1 {
		t.Fatalf("seam calls decoder=%d encoder=%d close=%d, want 1/1/1",
			recording.decoderCalls, recording.encoderCalls, recording.closeCalls)
	}
	// The client encoder generates a random message ID, so compare everything
	// else byte-for-byte after normalizing that one representation fact.
	normalizedBaseline := seamNormalizeGeneratedID(baselineWire)
	normalizedSeam := seamNormalizeGeneratedID(seamWire)
	if !bytes.Equal(normalizedBaseline, normalizedSeam) {
		t.Fatalf("Go backend through the seam changed the client wire (baseline %d bytes, seam %d bytes)",
			len(baselineWire), len(seamWire))
	}
}

var seamGeneratedIDPattern = regexp.MustCompile(`msg_[0-9a-f]{24}`)

func seamNormalizeGeneratedID(wire []byte) []byte {
	return seamGeneratedIDPattern.ReplaceAll(wire, []byte("<generated-msg>"))
}

// seamTextFacts is the representation-neutral client result both backends must
// match for the supported text workload.
type seamTextFacts struct {
	model  string
	text   string
	usage  protocol.Usage
	finish protocol.Finish
	events int
}

func seamDecodeClient(t *testing.T, wire []byte) seamTextFacts {
	t.Helper()
	decoder, err := protocol.NewDecoder(seamClient)
	if err != nil {
		t.Fatalf("new client decoder: %v", err)
	}
	var facts seamTextFacts
	var text strings.Builder
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			for _, event := range frame.Events {
				facts.events++
				switch event.Kind {
				case protocol.EventStart:
					facts.model = event.Model
				case protocol.EventText:
					text.WriteString(event.Text)
				case protocol.EventUsage:
					facts.usage = seamMergeUsage(facts.usage, event.Usage)
				case protocol.EventFinish:
					facts.finish = event.Finish
				}
			}
		}
	}
	frames, err := decoder.Feed(wire)
	if err != nil {
		t.Fatalf("decode client feed: %v", err)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		t.Fatalf("decode client close: %v", err)
	}
	consume(frames)
	facts.text = text.String()
	return facts
}

func seamMergeUsage(previous, next protocol.Usage) protocol.Usage {
	pick := func(old, new *int64) *int64 {
		if new != nil {
			return new
		}
		return old
	}
	return protocol.Usage{
		InputTokens:      pick(previous.InputTokens, next.InputTokens),
		CachedTokens:     pick(previous.CachedTokens, next.CachedTokens),
		CacheWriteTokens: pick(previous.CacheWriteTokens, next.CacheWriteTokens),
		OutputTokens:     pick(previous.OutputTokens, next.OutputTokens),
		ReasoningTokens:  pick(previous.ReasoningTokens, next.ReasoningTokens),
	}
}

func seamCompareInt64(t *testing.T, label string, left, right *int64) {
	t.Helper()
	if left == nil || right == nil {
		if left != nil || right != nil {
			t.Fatalf("%s: %v vs %v", label, left, right)
		}
		return
	}
	if *left != *right {
		t.Fatalf("%s: %d vs %d", label, *left, *right)
	}
}

func seamCompareUsage(t *testing.T, left, right protocol.Usage) {
	t.Helper()
	seamCompareInt64(t, "usage input", left.InputTokens, right.InputTokens)
	seamCompareInt64(t, "usage cached", left.CachedTokens, right.CachedTokens)
	seamCompareInt64(t, "usage cache write", left.CacheWriteTokens, right.CacheWriteTokens)
	seamCompareInt64(t, "usage output", left.OutputTokens, right.OutputTokens)
	seamCompareInt64(t, "usage reasoning", left.ReasoningTokens, right.ReasoningTokens)
}

func seamGoFactory(calls *int) func(*relayRun) nativeStreamCodec {
	return func(r *relayRun) nativeStreamCodec {
		*calls++
		return goNativeStreamCodec{upstream: r.upstreamID, client: r.clientID, classifier: r.classifier}
	}
}

// The same nativeStream policy and writer run through the Go default and the
// production Rust event backend. The supported Chat -> Messages text shape has
// parity in ordered client content, usage, finish, model, first-text timing and
// the certified answer window. The Rust facts carry the source answer branch
// and dropped-tool marker, so the answer window is no longer left unknown.
func TestNativeStreamCodecRustBackendPartialParity(t *testing.T) {
	body := seamChatBody(t)
	goResult, goWire := seamRunRelay(t, seamUpstream, seamClient, body, true)
	rustUse := 0
	seamWithCodecFactory(t, func(r *relayRun) nativeStreamCodec {
		rustUse++
		return &rustNativeStreamCodec{
			upstream:   r.upstreamID,
			client:     r.clientID,
			model:      seamModel,
			responseID: seamResponseID,
			classifier: r.classifier,
		}
	})
	rustResult, rustWire := seamRunRelay(t, seamUpstream, seamClient, body, true)

	if rustUse != 1 {
		t.Fatalf("Rust factory resolved %d times, want 1", rustUse)
	}
	if goResult.TerminalState != TerminalCompleted || !goResult.BusinessSuccess {
		t.Fatalf("Go baseline result=%+v", goResult)
	}
	if rustResult.TerminalState != TerminalCompleted || !rustResult.BusinessSuccess {
		t.Fatalf("Rust backend result=%+v", rustResult)
	}

	goFacts := seamDecodeClient(t, goWire)
	rustFacts := seamDecodeClient(t, rustWire)
	if goFacts.model != seamModel || rustFacts.model != seamModel {
		t.Fatalf("client model Go=%q Rust=%q, want %q", goFacts.model, rustFacts.model, seamModel)
	}
	if goFacts.text != "hello seam" || rustFacts.text != "hello seam" {
		t.Fatalf("client text Go=%q Rust=%q", goFacts.text, rustFacts.text)
	}
	if goFacts.finish != protocol.FinishStop || rustFacts.finish != protocol.FinishStop {
		t.Fatalf("finish Go=%q Rust=%q", goFacts.finish, rustFacts.finish)
	}
	if goFacts.events != rustFacts.events {
		t.Fatalf("client events Go=%d Rust=%d", goFacts.events, rustFacts.events)
	}
	seamCompareUsage(t, goFacts.usage, rustFacts.usage)

	if rustResult.Usage == nil || rustResult.Usage.State != usage.UsageComplete {
		t.Fatalf("Rust usage observation=%+v", rustResult.Usage)
	}
	if goResult.Usage == nil || !reflect.DeepEqual(*goResult.Usage, *rustResult.Usage) {
		t.Fatalf("usage observation Go=%+v Rust=%+v", goResult.Usage, rustResult.Usage)
	}
	if rustResult.ResponseModel == nil || rustResult.ResponseModel.ReturnedModel != seamModel {
		t.Fatalf("Rust model observation=%+v", rustResult.ResponseModel)
	}
	if goResult.ResponseModel == nil || !reflect.DeepEqual(*goResult.ResponseModel, *rustResult.ResponseModel) {
		t.Fatalf("model observation Go=%+v Rust=%+v", goResult.ResponseModel, rustResult.ResponseModel)
	}
	if goResult.FirstTextAt == nil || rustResult.FirstTextAt == nil {
		t.Fatalf("first text instant Go=%v Rust=%v", goResult.FirstTextAt, rustResult.FirstTextAt)
	}
	if goResult.AnswerGenerationMS == nil || rustResult.AnswerGenerationMS == nil {
		t.Fatalf("answer window Go=%v Rust=%v", goResult.AnswerGenerationMS, rustResult.AnswerGenerationMS)
	}
	if goResult.Recovery != rustResult.Recovery || rustResult.Recovery.Candidate == 0 {
		t.Fatalf("recovery Go=%+v Rust=%+v", goResult.Recovery, rustResult.Recovery)
	}
}

// The pilot Rust backend refuses a pair whose typed facts would silently lose
// policy facts (Responses phases/transformations, Gemini part identity).
func TestNativeStreamCodecRustBackendRejectsUnsupportedPair(t *testing.T) {
	seamWithCodecFactory(t, func(r *relayRun) nativeStreamCodec {
		return &rustNativeStreamCodec{
			upstream:   r.upstreamID,
			client:     r.clientID,
			model:      seamModel,
			responseID: seamResponseID,
			classifier: r.classifier,
		}
	})
	descriptor, ok := protocol.Lookup(protocol.AnthropicMessages)
	if !ok {
		t.Fatal("anthropic-messages descriptor missing")
	}
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       io.NopCloser(strings.NewReader("")),
	}
	_, err := Relay(context.Background(), httptest.NewRecorder(), response, RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.AnthropicMessages,
	})
	var relayErr *RelayError
	if !errors.As(err, &relayErr) || relayErr.Code != CodeUpstreamProtocolMismatch {
		t.Fatalf("unsupported pair error=%v, want %s", err, CodeUpstreamProtocolMismatch)
	}
}

// rawResponsesRelay must never invoke another backend: it forwards exact
// validated upstream bytes, including private Responses diagnostics stripping.
func TestNativeStreamCodecRawResponsesBypass(t *testing.T) {
	body := nativeStreamEvents(t, protocol.OpenAIResponses, []protocol.Event{
		{Kind: protocol.EventStart, ID: "resp_seam", Model: "responses-seam"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "exact bytes"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	goResult, goWire := seamRunRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, false)
	use := 0
	seamWithCodecFactory(t, seamGoFactory(&use))
	seamResult, seamWire := seamRunRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, false)

	if use != 0 {
		t.Fatalf("raw Responses bypass selected a codec %d times", use)
	}
	if !bytes.Equal(goWire, seamWire) || !bytes.Equal(goWire, body) {
		t.Fatalf("raw Responses bytes changed: baseline=%d seam=%d input=%d", len(goWire), len(seamWire), len(body))
	}
	if goResult.TerminalState != TerminalCompleted || seamResult.TerminalState != TerminalCompleted {
		t.Fatalf("terminal state Go=%v Seam=%v", goResult.TerminalState, seamResult.TerminalState)
	}
}

// The Go oracle adapter really establishes the typed facts shared policy
// consumes; these are the fields the Rust EventRecord extension must supply
// before a production switch.
func TestNativeStreamGoFacts(t *testing.T) {
	decoder := &goNativeStreamDecoder{
		decoder:    mustNativeDecoder(t, protocol.OpenAIChat),
		upstream:   protocol.OpenAIChat,
		classifier: upstream.FailureClassifier{},
	}
	textFrame := []byte(`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"seam-model","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n")
	frames, err := decoder.Feed(textFrame)
	if err != nil {
		t.Fatalf("feed text frame: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("text frame produced %d frames", len(frames))
	}
	facts := frames[0].Facts
	if !facts.ModelObserved || facts.Model.ReturnedModel != seamModel {
		t.Fatalf("model facts=%+v", facts.Model)
	}
	if !facts.UsageObserved || facts.Usage.State != usage.UsageMissing {
		t.Fatalf("usage facts=%+v", facts.Usage)
	}
	if !facts.Recovered {
		t.Fatal("Go raw frame lost recovery evidence")
	}
	textIndex := -1
	for i, event := range frames[0].Events {
		if event.Kind == protocol.EventText && event.Text != "" {
			textIndex = i
		}
	}
	if textIndex < 0 || nativeFactAnswerBranch(facts.AnswerBranches, textIndex) != 0 {
		t.Fatalf("answer branches=%v events=%d, want branch 0 for the text event", facts.AnswerBranches, len(frames[0].Events))
	}

	toolDecoder := &goNativeStreamDecoder{
		decoder:    mustNativeDecoder(t, protocol.OpenAIChat),
		upstream:   protocol.OpenAIChat,
		classifier: upstream.FailureClassifier{},
	}
	toolFrame := []byte(`data: {"model":"seam-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]}}]}` + "\n\n")
	toolFrames, err := toolDecoder.Feed(toolFrame)
	if err != nil {
		t.Fatalf("feed dropped tool frame: %v", err)
	}
	if len(toolFrames) != 1 || !toolFrames[0].Facts.DroppedTool {
		t.Fatalf("dropped tool fact=%+v", toolFrames)
	}

	terminal := []byte(`{"response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed"}]}}`)
	items := parseNativeTerminalReasoning(terminal)
	if len(items) != 1 || items[0].ID != "rs_1" || items[0].EncryptedContent != "sealed" {
		t.Fatalf("terminal reasoning=%+v", items)
	}
	reasoningSeen := map[string]bool{"rs_1": true}
	sealedSeen := map[string]bool{}
	events := terminalSealedReasoningEvents(items, reasoningSeen, sealedSeen)
	if len(events) != 1 || events[0].Kind != protocol.EventOpaque || events[0].Text != "sealed" || events[0].ItemIndex != 0 {
		t.Fatalf("sealed events=%+v", events)
	}
	sealedSeen["rs_1"] = true
	if repeat := terminalSealedReasoningEvents(items, reasoningSeen, sealedSeen); len(repeat) != 0 {
		t.Fatalf("sealed value repeated: %+v", repeat)
	}
}

func mustNativeDecoder(t *testing.T, id protocol.ID) *protocol.Decoder {
	t.Helper()
	decoder, err := protocol.NewDecoder(id)
	if err != nil {
		t.Fatalf("new %s decoder: %v", id, err)
	}
	return decoder
}
