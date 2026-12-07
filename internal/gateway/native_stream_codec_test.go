package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// This file exercises the native stream codec seam. It is test-only: the
// production factory always resolves to the Go oracle adapter, and the raw
// Responses bypass never consults it. The Rust event adapter below maps only
// facts the current EventRecord format really carries; it never parses upstream
// JSON in Go or invents a missing fact.

const (
	seamUpstream   protocol.ID = protocol.OpenAIChat
	seamClient     protocol.ID = protocol.AnthropicMessages
	seamModel                  = "seam-model"
	seamResponseID             = "msg_0123456789abcdef01234567"
	seamMaxSteps               = 1 << 20
)

func seamWithCodecFactory(t *testing.T, factory func(*relayRun) nativeStreamCodec) {
	t.Helper()
	previous := nativeStreamCodecFactory
	nativeStreamCodecFactory = factory
	t.Cleanup(func() { nativeStreamCodecFactory = previous })
}

// No production switch exists in this slice: the untouched factory is the
// frozen Go oracle adapter.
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
// Rust event backend. The supported Chat -> Messages text shape has parity in
// ordered client content, usage, finish and observations. The Rust record
// format carries no source answer branch or raw tool-shape fact, so its answer
// window stays unknown instead of being fabricated.
func TestNativeStreamCodecRustBackendPartialParity(t *testing.T) {
	body := seamChatBody(t)
	goResult, goWire := seamRunRelay(t, seamUpstream, seamClient, body, true)
	rustUse := 0
	seamWithCodecFactory(t, func(r *relayRun) nativeStreamCodec {
		rustUse++
		return &seamRustEventCodec{
			upstream:   r.upstreamID,
			client:     r.clientID,
			model:      seamModel,
			responseID: seamResponseID,
			events:     make(map[uint64]protocol.Event),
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

	// The current Rust record format has no source choice/item branch. The
	// shared policy therefore keeps the answer window unknown instead of
	// inventing branch zero.
	if goResult.AnswerGenerationMS == nil {
		t.Fatalf("Go answer window=%v, want a certified single-branch text answer", goResult.AnswerGenerationMS)
	}
	if rustResult.AnswerGenerationMS != nil {
		t.Fatalf("Rust backend fabricated an answer window %v without a typed branch fact", *rustResult.AnswerGenerationMS)
	}
}

// The partial Rust backend refuses a pair whose EventRecord form would silently
// lose policy facts (Responses phases/transformations, Gemini part identity).
func TestNativeStreamCodecRustBackendRejectsUnsupportedPair(t *testing.T) {
	seamWithCodecFactory(t, func(r *relayRun) nativeStreamCodec {
		return &seamRustEventCodec{
			upstream:   r.upstreamID,
			client:     r.clientID,
			model:      seamModel,
			responseID: seamResponseID,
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

// seamRustEventCodec binds the seam to decisions.EventStream. It owns one
// single-owner Rust handle shared by its decoder and encoder halves.
type seamRustEventCodec struct {
	upstream   protocol.ID
	client     protocol.ID
	model      string
	responseID string
	stream     *decisions.EventStream
	pending    []seamRustPending
	events     map[uint64]protocol.Event
	out        []byte
}

type seamRustPending struct {
	index uint64
	kind  protocol.EventKind
}

func (c *seamRustEventCodec) NewDecoder() (nativeStreamDecoder, error) {
	if c.stream != nil {
		return nil, errors.New("seam Rust codec: decoder created twice")
	}
	if !seamRustPairSupported(c.upstream, c.client) {
		return nil, fmt.Errorf("seam Rust codec: %s -> %s is outside the supported event-record pairs", c.upstream, c.client)
	}
	if c.events == nil {
		c.events = make(map[uint64]protocol.Event)
	}
	stream, err := decisions.NewEventStream(c.upstream, c.client, c.model, c.responseID)
	if err != nil {
		return nil, fmt.Errorf("new Rust event stream: %w", err)
	}
	c.stream = stream
	return c, nil
}

func (c *seamRustEventCodec) NewEncoder() (nativeStreamEncoder, error) {
	if c.stream == nil {
		return nil, errors.New("seam Rust codec: encoder created before decoder")
	}
	if !seamRustPairSupported(c.upstream, c.client) {
		return nil, fmt.Errorf("seam Rust codec: %s -> %s is outside the supported event-record pairs", c.upstream, c.client)
	}
	return c, nil
}

// seamRustPairSupported keeps the partial test backend honest about the
// current EventRecord contract. Source answer branches, Responses
// phases/transformations, Gemini part identity/signatures, and terminal-only
// reasoning are not representable yet. Protocols outside the pilot
// Chat/Messages cross fail closed instead of silently dropping typed facts; the
// missing answer branch inside the supported cross is left unknown by policy.
func seamRustPairSupported(upstreamID, clientID protocol.ID) bool {
	return (upstreamID == protocol.OpenAIChat && clientID == protocol.AnthropicMessages) ||
		(upstreamID == protocol.AnthropicMessages && clientID == protocol.OpenAIChat)
}

func (c *seamRustEventCodec) Close() ([]nativeStreamFrame, error) {
	return c.closeDecoder()
}

func (c *seamRustEventCodec) Release() {
	if c.stream != nil {
		c.stream.Close()
		c.stream = nil
	}
}

func (c *seamRustEventCodec) UpstreamErrorFrame() json.RawMessage { return nil }

func (c *seamRustEventCodec) Feed(chunk []byte) ([]nativeStreamFrame, error) {
	frames := make([]nativeStreamFrame, 0, 1)
	first := true
	for step := 0; step < seamMaxSteps; step++ {
		var input []byte
		if first {
			input = chunk
		}
		result, err := c.stream.DecodeNext(input, false)
		if err != nil {
			return frames, seamEventCodecError(err)
		}
		if first {
			if result.Consumed != len(chunk) {
				return frames, fmt.Errorf("seam Rust codec: consumed %d of %d chunk bytes", result.Consumed, len(chunk))
			}
			first = false
		} else if result.Consumed != 0 {
			return frames, fmt.Errorf("seam Rust codec: consumed %d queued bytes", result.Consumed)
		}
		switch result.Status {
		case decisions.EventDecodeFrame:
			frame, err := c.takeFrame(result)
			if err != nil {
				return frames, err
			}
			frames = append(frames, frame)
		case decisions.EventDecodeNeedInput:
			return frames, nil
		case decisions.EventDecodeEnd:
			return frames, nil
		default:
			return frames, fmt.Errorf("seam Rust codec: unknown decode status %d", result.Status)
		}
	}
	return frames, errors.New("seam Rust codec: decode drain exceeded its bound")
}

func (c *seamRustEventCodec) closeDecoder() ([]nativeStreamFrame, error) {
	frames := make([]nativeStreamFrame, 0, 1)
	for step := 0; step < seamMaxSteps; step++ {
		result, err := c.stream.DecodeNext(nil, true)
		if err != nil {
			return frames, seamEventCodecError(err)
		}
		if result.Consumed != 0 {
			return frames, fmt.Errorf("seam Rust codec: consumed %d bytes after EOF", result.Consumed)
		}
		switch result.Status {
		case decisions.EventDecodeFrame:
			frame, err := c.takeFrame(result)
			if err != nil {
				return frames, err
			}
			frames = append(frames, frame)
		case decisions.EventDecodeEnd:
			return frames, nil
		case decisions.EventDecodeNeedInput:
			return frames, errors.New("seam Rust codec: requested input after EOF")
		default:
			return frames, fmt.Errorf("seam Rust codec: unknown decode status %d", result.Status)
		}
	}
	return frames, errors.New("seam Rust codec: close drain exceeded its bound")
}

func (c *seamRustEventCodec) takeFrame(result decisions.EventDecodeResult) (nativeStreamFrame, error) {
	frame := nativeStreamFrame{
		Terminal: result.SourceTerminal,
		Facts: nativeStreamFrameFacts{
			// The Rust decoder inspected the frame envelope. An absent
			// observed_model or usage record is that channel's real fact, not
			// an unobserved channel. Chat's [DONE] frame is the same exception
			// as the Go raw path: it is not a usage report.
			ModelObserved: true,
		},
	}
	if !(c.upstream == protocol.OpenAIChat && result.SourceTerminal) {
		frame.Facts.UsageObserved = true
		frame.Facts.Usage.State = usage.UsageMissing
	}
	if result.ObservedModel != "" {
		frame.Facts.Model.ReturnedModel = result.ObservedModel
	}
	for _, record := range result.Records {
		event, hasEvent, err := seamRustEvent(record, result.ObservedModel)
		if err != nil {
			return nativeStreamFrame{}, err
		}
		pending := seamRustPending{index: record.Index}
		if hasEvent {
			pending.kind = event.Kind
			frame.Events = append(frame.Events, event)
			frame.Facts.AnswerBranches = append(frame.Facts.AnswerBranches, -1)
			c.events[record.Index] = event
		}
		if record.Kind == decisions.EventUsageEvent {
			report := seamRustUsage(record.Usage)
			frame.Facts.Usage = usage.MergeNative(frame.Facts.Usage, report)
		}
		c.pending = append(c.pending, pending)
	}
	return frame, nil
}

func seamRustUsage(typed decisions.EventUsage) usage.Observation {
	next := usage.Usage{
		PromptTokens:    typed.Input,
		CachedTokens:    typed.CachedRead,
		OutputTokens:    typed.Output,
		ReasoningTokens: typed.Reasoning,
	}
	if next.PromptTokens == nil && next.CachedTokens == nil && next.OutputTokens == nil {
		return usage.Observation{Usage: next, State: usage.UsageMissing}
	}
	if next.PromptTokens != nil && next.CachedTokens != nil && *next.CachedTokens > *next.PromptTokens {
		return usage.Observation{State: usage.UsageInvalid}
	}
	if next.PromptTokens != nil && next.CachedTokens != nil && next.OutputTokens != nil {
		return usage.Observation{Usage: next, State: usage.UsageComplete}
	}
	return usage.Observation{Usage: next, State: usage.UsagePartial}
}

func (c *seamRustEventCodec) Encode(event protocol.Event) ([]byte, error) {
	c.out = c.out[:0]
	for {
		if len(c.pending) == 0 {
			return nil, fmt.Errorf("seam Rust codec: no decoded record for event %d", event.Kind)
		}
		step := c.pending[0]
		c.pending = c.pending[1:]
		var materialized *decisions.EventRecord
		if step.kind != 0 {
			if step.kind != event.Kind {
				return nil, fmt.Errorf("seam Rust codec: event %d reached record for %d", event.Kind, step.kind)
			}
			original, ok := c.events[step.index]
			if !ok {
				return nil, fmt.Errorf("seam Rust codec: no retained event for record %d", step.index)
			}
			if !reflect.DeepEqual(original, event) {
				rewrite, err := seamRustRewrite(original, event)
				if err != nil {
					return nil, err
				}
				materialized = &rewrite
			}
		}
		result, err := c.stream.EncodeOne(step.index, materialized)
		if err != nil {
			return nil, seamEventCodecError(err)
		}
		if result.Terminal {
			return nil, errors.New("seam Rust codec: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
		if step.kind == 0 {
			continue
		}
		return c.out, nil
	}
}

func (c *seamRustEventCodec) End() ([]byte, error) {
	if c.stream == nil {
		return nil, errors.New("seam Rust codec: end without a stream")
	}
	defer c.Close()
	c.out = c.out[:0]
	for len(c.pending) > 0 {
		step := c.pending[0]
		c.pending = c.pending[1:]
		if step.kind != 0 {
			return nil, fmt.Errorf("seam Rust codec: unencoded event %d remains at end", step.kind)
		}
		result, err := c.stream.EncodeOne(step.index, nil)
		if err != nil {
			return nil, seamEventCodecError(err)
		}
		if result.Terminal {
			return nil, errors.New("seam Rust codec: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
	}
	result, err := c.stream.EndOutput()
	if err != nil {
		return nil, seamEventCodecError(err)
	}
	if !result.Terminal {
		return nil, errors.New("seam Rust codec: EndOutput did not report a terminal")
	}
	for _, frame := range result.Frames {
		c.out = append(c.out, frame...)
	}
	return c.out, nil
}

func (c *seamRustEventCodec) Fail(info protocol.ErrorInfo) []byte {
	// The Rust pilot has no target fail-frame operation yet. The shared relay
	// policy still owns this local error frame, so encode it with the Go target
	// codec rather than omitting it; no upstream bytes are parsed here.
	encoder, err := protocol.NewEncoder(c.client)
	if err != nil {
		return nil
	}
	return encoder.Fail(info)
}

// seamRustRewrite materializes only a same-shape content rewrite. Typed
// records that the event path may not rewrite are refused rather than guessed.
func seamRustRewrite(original, event protocol.Event) (decisions.EventRecord, error) {
	switch event.Kind {
	case protocol.EventText:
		return decisions.EventRecord{Kind: decisions.EventText, Block: uint64(original.ItemIndex), Text: event.Text}, nil
	case protocol.EventThinking:
		return decisions.EventRecord{Kind: decisions.EventThinking, Block: uint64(original.ItemIndex), Text: event.Text}, nil
	case protocol.EventToolArgs:
		return decisions.EventRecord{Kind: decisions.EventToolArgs, Block: uint64(original.ItemIndex), ToolIndex: uint64(original.Index), Text: event.Text}, nil
	default:
		return decisions.EventRecord{}, fmt.Errorf("seam Rust codec: no rewrite for event kind %d", event.Kind)
	}
}

func seamRustEvent(record decisions.EventRecord, model string) (protocol.Event, bool, error) {
	switch record.Kind {
	case decisions.EventStart:
		return protocol.Event{Kind: protocol.EventStart, Model: model}, true, nil
	case decisions.EventBlockStart, decisions.EventBlockEnd:
		return protocol.Event{}, false, nil
	case decisions.EventText:
		return protocol.Event{Kind: protocol.EventText, ItemIndex: int(record.Block), Text: record.Text, Signature: record.Signature}, true, nil
	case decisions.EventThinking:
		return protocol.Event{Kind: protocol.EventThinking, ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventSignature:
		return protocol.Event{Kind: protocol.EventSignature, ItemIndex: int(record.Block), Signature: record.Signature}, true, nil
	case decisions.EventOpaque:
		return protocol.Event{Kind: protocol.EventOpaque, ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventToolStart:
		return protocol.Event{Kind: protocol.EventToolStart, Index: int(record.ToolIndex), ID: record.ID, Name: record.Name, Signature: record.Signature}, true, nil
	case decisions.EventToolArgs:
		return protocol.Event{Kind: protocol.EventToolArgs, Index: int(record.ToolIndex), ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventUsageEvent:
		return protocol.Event{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens:      record.Usage.Input,
			CachedTokens:     record.Usage.CachedRead,
			CacheWriteTokens: record.Usage.CacheWrite,
			OutputTokens:     record.Usage.Output,
			ReasoningTokens:  record.Usage.Reasoning,
		}}, true, nil
	case decisions.EventFinish:
		finish, err := seamRustFinish(record.Finish)
		if err != nil {
			return protocol.Event{}, false, err
		}
		return protocol.Event{Kind: protocol.EventFinish, Finish: finish, StopSequence: record.StopSequence}, true, nil
	default:
		return protocol.Event{}, false, fmt.Errorf("seam Rust codec: unknown record kind %d", record.Kind)
	}
}

func seamRustFinish(finish decisions.EventFinishReason) (protocol.Finish, error) {
	switch finish {
	case decisions.EventFinishStop:
		return protocol.FinishStop, nil
	case decisions.EventFinishLength:
		return protocol.FinishLength, nil
	case decisions.EventFinishToolCalls:
		return protocol.FinishToolCalls, nil
	case decisions.EventFinishContentFilter:
		return protocol.FinishContentFilter, nil
	case decisions.EventFinishRefusal:
		return protocol.FinishRefusal, nil
	default:
		return "", fmt.Errorf("seam Rust codec: unknown finish %d", finish)
	}
}

func seamEventCodecError(err error) error {
	var codecErr *decisions.EventCodecError
	if errors.As(err, &codecErr) && codecErr.Issue == decisions.EventCodecUpstreamFailed {
		return &protocol.Error{Code: protocol.CodeUpstreamFailed, Detail: fmt.Sprintf("event codec upstream failure %d", codecErr.Detail)}
	}
	return err
}
