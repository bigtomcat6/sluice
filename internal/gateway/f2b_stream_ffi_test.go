package gateway

// F2b Rust event-codec comparator.
//
// This file is test-only. It binds the replaceable f2bStreamCodec seam from
// f2b_stream_benchmark_test.go to the Rust event decoder/encoder exposed by
// internal/decisions, then runs every frozen workload (the two compact shapes
// plus the shared 64 KiB tool-transfer shape) through both backends before
// timing either one.
//
// The Go reference path includes the pre-cutover raw model/usage observation
// (one JSON parse per native frame). The Rust path sets rawObservation=false:
// its decoder parses each source frame once and returns typed records, the Go
// event observer still records model/usage/finish from those records, and the
// writer stays identical. The comparator asserts that both observation paths
// and the frozen client semantics agree before a single timed run.
//
// Allowed representation differences are limited to the generated message ID
// (checked by prefix and length, normalized for ordered comparison) and JSON
// member order (the comparison decodes both client wires into protocol events).
// Any other client-visible difference fails here; it is never normalized away.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/decisions"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

const (
	// f2bFFIResponseID is the runtime-owned public response identity passed to
	// the Rust encoder. Its shape matches Go's generated msg_ + 24 hex digits so
	// the semantic snapshot can compare the ID shape, not the random value.
	f2bFFIResponseID = "msg_0123456789abcdef01234567"

	// One source frame can queue many frames, and one decode call returns at
	// most one. This bound only guards a broken contract from hanging a test.
	f2bFFIMaxSteps = 1 << 20
)

// f2bFFIPending is one decoded record that still must reach EncodeOne, in
// stream order. kind is zero for a framing record with no protocol.Event
// equivalent; the shared loop encodes those before the next semantic event so
// Rust's retained-record order stays exact.
type f2bFFIPending struct {
	index uint64
	kind  protocol.EventKind
}

// f2bFFICodec is one single-owner Rust stream handle implementing both halves
// of f2bStreamCodec. f2bRunStream creates the decoder and then the encoder, so
// the handle is created in NewDecoder and shared without copying.
type f2bFFICodec struct {
	stream  *decisions.EventStream
	pending []f2bFFIPending
	out     []byte
}

func (c *f2bFFICodec) NewDecoder() (f2bStreamDecoder, error) {
	if c.stream != nil {
		return nil, errors.New("f2b FFI codec: decoder created twice")
	}
	stream, err := decisions.NewEventStream(f2bUpstream, f2bClient, f2bModel, f2bFFIResponseID)
	if err != nil {
		return nil, fmt.Errorf("new Rust event stream: %w", err)
	}
	c.stream = stream
	return c, nil
}

func (c *f2bFFICodec) NewEncoder() (f2bStreamEncoder, error) {
	if c.stream == nil {
		return nil, errors.New("f2b FFI codec: encoder created before decoder")
	}
	return c, nil
}

// close releases the handle. It is safe after a successful End, which already
// closes the stream, and is only needed for tests that stop before End.
func (c *f2bFFICodec) close() {
	if c.stream != nil {
		c.stream.Close()
	}
}

// Feed mirrors protocol.Decoder.Feed: it returns every complete frame produced
// by this chunk, including a valid prefix before a later decode error.
func (c *f2bFFICodec) Feed(chunk []byte) ([]protocol.Frame, error) {
	frames := make([]protocol.Frame, 0, 1)
	first := true
	for step := 0; step < f2bFFIMaxSteps; step++ {
		var input []byte
		if first {
			input = chunk
		}
		result, err := c.stream.DecodeNext(input, false)
		if err != nil {
			return frames, err
		}
		if first {
			if result.Consumed != len(chunk) {
				return frames, fmt.Errorf("f2b FFI codec: consumed %d of %d chunk bytes", result.Consumed, len(chunk))
			}
			first = false
		} else if result.Consumed != 0 {
			return frames, fmt.Errorf("f2b FFI codec: consumed %d queued bytes", result.Consumed)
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
			return frames, fmt.Errorf("f2b FFI codec: unknown decode status %d", result.Status)
		}
	}
	return frames, errors.New("f2b FFI codec: decode drain exceeded its bound")
}

// Close drains the transport EOF. A clean Chat stream already saw [DONE], so
// this normally returns no additional frames and the End status.
func (c *f2bFFICodec) Close() ([]protocol.Frame, error) {
	frames := make([]protocol.Frame, 0, 1)
	for step := 0; step < f2bFFIMaxSteps; step++ {
		result, err := c.stream.DecodeNext(nil, true)
		if err != nil {
			return frames, err
		}
		if result.Consumed != 0 {
			return frames, fmt.Errorf("f2b FFI codec: consumed %d bytes after EOF", result.Consumed)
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
			return frames, errors.New("f2b FFI codec: requested input after EOF")
		default:
			return frames, fmt.Errorf("f2b FFI codec: unknown decode status %d", result.Status)
		}
	}
	return frames, errors.New("f2b FFI codec: close drain exceeded its bound")
}

func (c *f2bFFICodec) takeFrame(result decisions.EventDecodeResult) (protocol.Frame, error) {
	frame := protocol.Frame{Terminal: result.SourceTerminal}
	for _, record := range result.Records {
		model := ""
		if record.Kind == decisions.EventStart {
			model = result.ObservedModel
		}
		event, semantic, err := f2bFFIEvent(record, model)
		if err != nil {
			return protocol.Frame{}, err
		}
		pending := f2bFFIPending{index: record.Index}
		if semantic {
			pending.kind = event.Kind
			frame.Events = append(frame.Events, event)
		}
		c.pending = append(c.pending, pending)
	}
	return frame, nil
}

// f2bFFIEvent maps one typed Rust record to the Go event the shared observer
// and relay would see. Block framing records have no Go event equivalent; they
// are returned as non-semantic so the encoder still advances over them.
func f2bFFIEvent(record decisions.EventRecord, model string) (protocol.Event, bool, error) {
	switch record.Kind {
	case decisions.EventStart:
		return protocol.Event{Kind: protocol.EventStart, Model: model}, true, nil
	case decisions.EventBlockStart, decisions.EventBlockEnd:
		return protocol.Event{}, false, nil
	case decisions.EventText:
		return protocol.Event{
			Kind:      protocol.EventText,
			ItemIndex: int(record.Block),
			Text:      record.Text,
			Signature: record.Signature,
		}, true, nil
	case decisions.EventThinking:
		return protocol.Event{
			Kind:      protocol.EventThinking,
			ItemIndex: int(record.Block),
			Text:      record.Text,
		}, true, nil
	case decisions.EventSignature:
		return protocol.Event{
			Kind:      protocol.EventSignature,
			ItemIndex: int(record.Block),
			Signature: record.Signature,
		}, true, nil
	case decisions.EventOpaque:
		return protocol.Event{
			Kind:      protocol.EventOpaque,
			ItemIndex: int(record.Block),
			Text:      record.Text,
		}, true, nil
	case decisions.EventToolStart:
		return protocol.Event{
			Kind:      protocol.EventToolStart,
			Index:     int(record.ToolIndex),
			ID:        record.ID,
			Name:      record.Name,
			Signature: record.Signature,
		}, true, nil
	case decisions.EventToolArgs:
		return protocol.Event{
			Kind:      protocol.EventToolArgs,
			Index:     int(record.ToolIndex),
			ItemIndex: int(record.Block),
			Text:      record.Text,
		}, true, nil
	case decisions.EventUsageEvent:
		return protocol.Event{
			Kind: protocol.EventUsage,
			Usage: protocol.Usage{
				InputTokens:      record.Usage.Input,
				CachedTokens:     record.Usage.CachedRead,
				CacheWriteTokens: record.Usage.CacheWrite,
				OutputTokens:     record.Usage.Output,
				ReasoningTokens:  record.Usage.Reasoning,
			},
		}, true, nil
	case decisions.EventFinish:
		finish, err := f2bFFIFinish(record.Finish)
		if err != nil {
			return protocol.Event{}, false, err
		}
		return protocol.Event{
			Kind:         protocol.EventFinish,
			Finish:       finish,
			StopSequence: record.StopSequence,
		}, true, nil
	default:
		return protocol.Event{}, false, fmt.Errorf("f2b FFI codec: unknown record kind %d", record.Kind)
	}
}

func f2bFFIFinish(finish decisions.EventFinishReason) (protocol.Finish, error) {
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
		return "", fmt.Errorf("f2b FFI codec: unknown finish reason %d", finish)
	}
}

// Encode encodes the next semantic event together with any framing records
// that precede it, preserving the exact retained-record order. The returned
// bytes are all target frames from those steps.
func (c *f2bFFICodec) Encode(event protocol.Event) ([]byte, error) {
	c.out = c.out[:0]
	for {
		if len(c.pending) == 0 {
			return nil, fmt.Errorf("f2b FFI codec: no decoded record for event %d", event.Kind)
		}
		step := c.pending[0]
		c.pending = c.pending[1:]
		result, err := c.stream.EncodeOne(step.index, nil)
		if err != nil {
			return nil, err
		}
		if result.Terminal {
			return nil, errors.New("f2b FFI codec: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
		if step.kind == 0 {
			continue
		}
		if step.kind != event.Kind {
			return nil, fmt.Errorf("f2b FFI codec: event %d reached record for %d", event.Kind, step.kind)
		}
		return c.out, nil
	}
}

// End flushes any trailing framing record, the Rust terminal, and the handle.
func (c *f2bFFICodec) End() ([]byte, error) {
	if c.stream == nil {
		return nil, errors.New("f2b FFI codec: end without a stream")
	}
	defer c.stream.Close()

	c.out = c.out[:0]
	for len(c.pending) > 0 {
		step := c.pending[0]
		c.pending = c.pending[1:]
		if step.kind != 0 {
			return nil, fmt.Errorf("f2b FFI codec: unencoded event %d remains at end", step.kind)
		}
		result, err := c.stream.EncodeOne(step.index, nil)
		if err != nil {
			return nil, err
		}
		if result.Terminal {
			return nil, errors.New("f2b FFI codec: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
	}
	result, err := c.stream.EndOutput()
	if err != nil {
		return nil, err
	}
	if !result.Terminal {
		return nil, errors.New("f2b FFI codec: EndOutput did not report a terminal")
	}
	for _, frame := range result.Frames {
		c.out = append(c.out, frame...)
	}
	return c.out, nil
}

// f2bClientEvent is one decoded client event with only representation-neutral
// values. The generated start ID becomes a fixed placeholder; everything else
// stays exact.
type f2bClientEvent struct {
	Kind         string            `json:"kind"`
	Index        int               `json:"index"`
	ItemIndex    int               `json:"item_index"`
	Text         string            `json:"text,omitempty"`
	ID           string            `json:"id,omitempty"`
	Name         string            `json:"name,omitempty"`
	Signature    string            `json:"signature,omitempty"`
	Usage        *f2bUsageSnapshot `json:"usage,omitempty"`
	Finish       protocol.Finish   `json:"finish,omitempty"`
	StopSequence string            `json:"stop_sequence,omitempty"`
}

// f2bRawClientFrame is one client SSE frame with its complete semantic JSON.
// Mapping is unordered, so member order is the only representation difference
// allowed here; the generated message ID is normalized at its one known path.
type f2bRawClientFrame struct {
	Event   string `json:"event"`
	Data    any    `json:"data"`
	Comment string `json:"comment,omitempty"`
}

// f2bClientOutput is the full client-visible semantic result used before timing.
type f2bClientOutput struct {
	rawFrames     []f2bRawClientFrame
	events        []f2bClientEvent
	model         string
	startID       string
	startPrefix   string
	startLength   int
	text          string
	textDeltas    int
	toolID        string
	toolName      string
	toolArgs      string
	toolArgDeltas int
	usage         protocol.Usage
	wireUsage     f2bAnthropicWireUsage
	finish        protocol.Finish
	terminal      bool
	eventCount    int
}

func f2bDecodeClientWire(tb testing.TB, wire []byte) *f2bClientOutput {
	tb.Helper()
	return f2bDecodeClientWireMode(tb, wire, false)
}

// f2bDecodeClientPrefix decodes the complete frames written before an upstream
// failure. The relay has not finalized the client stream at that point, so a
// truncated close is the expected end of this prefix, not a parity failure.
func f2bDecodeClientPrefix(tb testing.TB, wire []byte) *f2bClientOutput {
	tb.Helper()
	return f2bDecodeClientWireMode(tb, wire, true)
}

func f2bDecodeClientWireMode(tb testing.TB, wire []byte, allowTruncated bool) *f2bClientOutput {
	tb.Helper()
	out := &f2bClientOutput{rawFrames: f2bParseClientFrames(tb, wire)}
	decoder, err := protocol.NewDecoder(f2bClient)
	if err != nil {
		tb.Fatalf("new client decoder: %v", err)
	}
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			if frame.Terminal {
				out.terminal = true
			}
			for _, event := range frame.Events {
				out.eventCount++
				switch event.Kind {
				case protocol.EventStart:
					out.startID, out.model = event.ID, event.Model
					out.startPrefix, out.startLength = f2bGeneratedIDShape(event.ID, "msg_")
					out.events = append(out.events, f2bClientEvent{
						Kind:   f2bEventKindName(event.Kind),
						ID:     f2bNormalizeStartID(event.ID),
						Index:  event.Index,
						Finish: event.Finish,
					})
				case protocol.EventText:
					out.textDeltas++
					out.text += event.Text
					out.events = append(out.events, f2bClientEvent{
						Kind:  f2bEventKindName(event.Kind),
						Index: event.Index,
						Text:  event.Text,
					})
				case protocol.EventToolStart:
					out.toolID, out.toolName = event.ID, event.Name
					out.events = append(out.events, f2bClientEvent{
						Kind: f2bEventKindName(event.Kind),
						ID:   event.ID,
						Name: event.Name,
					})
				case protocol.EventToolArgs:
					out.toolArgDeltas++
					out.toolArgs += event.Text
					out.events = append(out.events, f2bClientEvent{
						Kind:  f2bEventKindName(event.Kind),
						Index: event.Index,
						Text:  event.Text,
					})
				case protocol.EventUsage:
					out.usage = f2bMergeProtocolUsage(out.usage, event.Usage)
					if len(frame.Native) != 0 {
						out.wireUsage = f2bAnthropicWireUsageFromFrame(frame.Native)
					}
					out.events = append(out.events, f2bClientEvent{
						Kind: f2bEventKindName(event.Kind),
						Usage: &f2bUsageSnapshot{
							InputTokens:      event.Usage.InputTokens,
							CachedTokens:     event.Usage.CachedTokens,
							CacheWriteTokens: event.Usage.CacheWriteTokens,
							OutputTokens:     event.Usage.OutputTokens,
						},
					})
				case protocol.EventFinish:
					out.finish = event.Finish
					out.events = append(out.events, f2bClientEvent{
						Kind:         f2bEventKindName(event.Kind),
						Finish:       event.Finish,
						StopSequence: event.StopSequence,
					})
				case protocol.EventThinking, protocol.EventSignature, protocol.EventOpaque, protocol.EventPhase:
					out.events = append(out.events, f2bClientEvent{
						Kind:      f2bEventKindName(event.Kind),
						Index:     event.Index,
						ItemIndex: event.ItemIndex,
						Text:      event.Text,
						ID:        event.ID,
						Name:      event.Name,
						Signature: event.Signature,
					})
				default:
					tb.Fatalf("client wire contains unknown event kind %d", event.Kind)
				}
			}
		}
	}
	frames, err := decoder.Feed(wire)
	if err != nil {
		tb.Fatalf("decode client wire: %v", err)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		var protocolErr *protocol.Error
		if !allowTruncated || !errors.As(err, &protocolErr) || protocolErr.Code != protocol.CodeStreamTruncated {
			tb.Fatalf("close client wire: %v", err)
		}
		return out
	}
	consume(frames)
	return out
}

// f2bParseClientFrames decodes complete SSE frames into their exact semantic
// JSON. json.Number keeps integer spelling exact and maps distinguish a null
// member from an absent one; only member order is ignored.
func f2bParseClientFrames(tb testing.TB, wire []byte) []f2bRawClientFrame {
	tb.Helper()
	var frames []f2bRawClientFrame
	for len(wire) > 0 {
		end := bytes.Index(wire, []byte("\n\n"))
		if end < 0 {
			tb.Fatalf("client wire has an unterminated SSE frame (%d bytes left)", len(wire))
		}
		block := wire[:end]
		wire = wire[end+2:]
		if len(bytes.TrimSpace(block)) == 0 {
			continue
		}
		eventName := ""
		var data []byte
		var comment strings.Builder
		for _, line := range bytes.Split(block, []byte("\n")) {
			switch {
			case bytes.HasPrefix(line, []byte("event: ")):
				eventName = string(line[len("event: "):])
			case bytes.HasPrefix(line, []byte("data: ")):
				data = append(data, line[len("data: "):]...)
			case bytes.HasPrefix(line, []byte(":")):
				if comment.Len() > 0 {
					comment.WriteByte('\n')
				}
				comment.Write(line[1:])
			default:
				tb.Fatalf("client frame has an unexpected line %q", line)
			}
		}
		if len(data) == 0 && comment.Len() == 0 {
			continue
		}
		if len(data) == 0 {
			frames = append(frames, f2bRawClientFrame{Comment: comment.String()})
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			tb.Fatalf("decode %q client frame: %v", eventName, err)
		}
		if eventName == "message_start" {
			if object, ok := value.(map[string]any); ok {
				if message, ok := object["message"].(map[string]any); ok {
					if id, ok := message["id"].(string); ok {
						message["id"] = f2bNormalizeStartID(id)
					}
				}
			}
		}
		frames = append(frames, f2bRawClientFrame{Event: eventName, Data: value, Comment: comment.String()})
	}
	return frames
}

func f2bNormalizeStartID(id string) string {
	if prefix, length := f2bGeneratedIDShape(id, "msg_"); prefix == "msg" && length == 28 {
		return "<generated-msg>"
	}
	return id
}

func f2bEventKindName(kind protocol.EventKind) string {
	switch kind {
	case protocol.EventStart:
		return "start"
	case protocol.EventText:
		return "text"
	case protocol.EventThinking:
		return "thinking"
	case protocol.EventSignature:
		return "signature"
	case protocol.EventOpaque:
		return "opaque"
	case protocol.EventToolStart:
		return "tool_start"
	case protocol.EventToolArgs:
		return "tool_args"
	case protocol.EventUsage:
		return "usage"
	case protocol.EventFinish:
		return "finish"
	case protocol.EventPhase:
		return "phase"
	default:
		return fmt.Sprintf("kind_%d", kind)
	}
}

func f2bClientSnapshot(out *f2bClientOutput, sourceFrames, sourceEvents, outputFrames int) f2bSemanticSnapshot {
	return f2bSemanticSnapshot{
		Model:         out.model,
		StartIDPrefix: out.startPrefix,
		StartIDLength: out.startLength,
		Text:          out.text,
		TextDeltas:    out.textDeltas,
		ToolID:        out.toolID,
		ToolName:      out.toolName,
		ToolArgs:      out.toolArgs,
		ToolArgDeltas: out.toolArgDeltas,
		Usage: f2bUsageSnapshot{
			InputTokens:      out.usage.InputTokens,
			CachedTokens:     out.usage.CachedTokens,
			CacheWriteTokens: out.usage.CacheWriteTokens,
			OutputTokens:     out.usage.OutputTokens,
		},
		WireUsage:    out.wireUsage,
		Finish:       out.finish,
		Terminal:     out.terminal,
		SourceFrames: sourceFrames,
		SourceEvents: sourceEvents,
		OutputFrames: outputFrames,
	}
}

// f2bValidateStreamFacts checks one backend run against the frozen fixture and
// returns its client wire plus the validated per-operation write and byte totals
// the timed loop may recheck without scanning SSE frame boundaries.
func f2bValidateStreamFacts(tb testing.TB, backend string, fixture *f2bStreamFixture, result f2bStreamResult, writer *f2bStreamWriter, capture *bytes.Buffer) ([]byte, int, int) {
	tb.Helper()
	if result.sourceFrames != fixture.inputFrames {
		tb.Fatalf("%s/%s: decoded %d source frames, want %d", backend, fixture.name, result.sourceFrames, fixture.inputFrames)
	}
	if result.sourceEvents != fixture.sourceEvents {
		tb.Fatalf("%s/%s: decoded %d source events, want %d", backend, fixture.name, result.sourceEvents, fixture.sourceEvents)
	}
	if !result.terminal {
		tb.Fatalf("%s/%s: source terminal was not observed", backend, fixture.name)
	}
	if writer.frames != fixture.outputFrames {
		tb.Fatalf("%s/%s: wrote %d client frames, want %d", backend, fixture.name, writer.frames, fixture.outputFrames)
	}
	if writer.writes == 0 || writer.frames == 0 || writer.bytes == 0 || capture.Len() == 0 || writer.writes > writer.frames {
		tb.Fatalf("%s/%s: client output is empty or has empty writes (writes=%d frames=%d bytes=%d)", backend, fixture.name, writer.writes, writer.frames, writer.bytes)
	}
	if result.bytesBeforeEnd == 0 {
		tb.Fatalf("%s/%s: incremental encoder produced no output before End", backend, fixture.name)
	}
	if result.observation.model != f2bModel {
		tb.Fatalf("%s/%s: observed model %q, want %q", backend, fixture.name, result.observation.model, f2bModel)
	}
	if result.observation.finish != fixture.finish {
		tb.Fatalf("%s/%s: observed finish %q, want %q", backend, fixture.name, result.observation.finish, fixture.finish)
	}
	if got := f2bUsageValues(result.observation.usage); got != [2]int64{fixture.promptTokens, fixture.completionTokens} {
		tb.Fatalf("%s/%s: event usage = %v, want [%d %d]", backend, fixture.name, got, fixture.promptTokens, fixture.completionTokens)
	}
	if result.observation.usage.CachedTokens == nil || *result.observation.usage.CachedTokens != fixture.cachedTokens {
		tb.Fatalf("%s/%s: event cached tokens = %v, want %d", backend, fixture.name, result.observation.usage.CachedTokens, fixture.cachedTokens)
	}
	return capture.Bytes(), writer.writes, writer.bytes
}

// f2bValidateGoRawObservation proves the Go reference run really paid the
// pre-cutover raw parse and that its facts agree with the event observer.
func f2bValidateGoRawObservation(tb testing.TB, fixture *f2bStreamFixture, result f2bStreamResult) {
	tb.Helper()
	if result.raw.model.ReturnedModel != f2bModel {
		tb.Fatalf("%s: raw model = %q, want %q", fixture.name, result.raw.model.ReturnedModel, f2bModel)
	}
	if got := f2bUsageObservationValues(result.raw.usage); got != [2]int64{fixture.promptTokens, fixture.completionTokens} {
		tb.Fatalf("%s: raw usage = %v, want [%d %d]", fixture.name, got, fixture.promptTokens, fixture.completionTokens)
	}
	if result.raw.usage.Usage.CachedTokens == nil || *result.raw.usage.Usage.CachedTokens != fixture.cachedTokens {
		tb.Fatalf("%s: raw cached tokens = %v, want %d", fixture.name, result.raw.usage.Usage.CachedTokens, fixture.cachedTokens)
	}
	if err := f2bCompareUsagePointers("Go event usage", result.observation.usage, "Go raw usage", protocol.Usage{
		InputTokens:     result.raw.usage.Usage.PromptTokens,
		CachedTokens:    result.raw.usage.Usage.CachedTokens,
		OutputTokens:    result.raw.usage.Usage.OutputTokens,
		ReasoningTokens: result.raw.usage.Usage.ReasoningTokens,
	}); err != nil {
		tb.Fatalf("%s: %v", fixture.name, err)
	}
}

// f2bValidateObservation compares the Rust event-observation facts against the
// Go event observer and the disabled-here Go raw parse reference.
func f2bValidateObservation(tb testing.TB, fixture *f2bStreamFixture, goResult, rustResult f2bStreamResult) {
	tb.Helper()
	// The Rust decoder owns source model/usage extraction. Its frames carry no
	// Native payload, so the shared loop must not run the pre-cutover Go JSON
	// observation on that path.
	if rustResult.raw.model.ReturnedModel != "" ||
		rustResult.raw.usage.Usage.PromptTokens != nil ||
		rustResult.raw.usage.Usage.CachedTokens != nil ||
		rustResult.raw.usage.Usage.OutputTokens != nil {
		tb.Fatalf("%s: Rust path duplicated the Go raw model/usage observation", fixture.name)
	}
	if rustResult.observation.model != goResult.observation.model {
		tb.Fatalf("%s: Rust observed model %q, Go observed %q", fixture.name, rustResult.observation.model, goResult.observation.model)
	}
	if rustResult.observation.finish != goResult.observation.finish {
		tb.Fatalf("%s: Rust observed finish %q, Go observed %q", fixture.name, rustResult.observation.finish, goResult.observation.finish)
	}
	if err := f2bCompareUsagePointers("Rust event usage", rustResult.observation.usage, "Go event usage", goResult.observation.usage); err != nil {
		tb.Fatalf("%s: %v", fixture.name, err)
	}
	if err := f2bCompareUsagePointers("Rust event usage", rustResult.observation.usage, "Go raw usage", protocol.Usage{
		InputTokens:     goResult.raw.usage.Usage.PromptTokens,
		CachedTokens:    goResult.raw.usage.Usage.CachedTokens,
		OutputTokens:    goResult.raw.usage.Usage.OutputTokens,
		ReasoningTokens: goResult.raw.usage.Usage.ReasoningTokens,
	}); err != nil {
		tb.Fatalf("%s: %v", fixture.name, err)
	}
}

func f2bCompareUsagePointers(leftName string, left protocol.Usage, rightName string, right protocol.Usage) error {
	fields := []struct {
		name        string
		left, right *int64
	}{
		{"input", left.InputTokens, right.InputTokens},
		{"cached", left.CachedTokens, right.CachedTokens},
		{"cache_write", left.CacheWriteTokens, right.CacheWriteTokens},
		{"output", left.OutputTokens, right.OutputTokens},
		{"reasoning", left.ReasoningTokens, right.ReasoningTokens},
	}
	for _, field := range fields {
		if pointerEqual(field.left, field.right) {
			continue
		}
		return fmt.Errorf("%s %s = %s, %s %s = %s", leftName, field.name, f2bPointerText(field.left), rightName, field.name, f2bPointerText(field.right))
	}
	return nil
}

func pointerEqual(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func f2bPointerText(value *int64) string {
	if value == nil {
		return "null"
	}
	return fmt.Sprintf("%d", *value)
}

// f2bCompareRawClientFrames compares every client SSE frame as semantic JSON:
// json.Number keeps numeric spelling exact, maps distinguish null from absent,
// and only member order plus the one generated message ID are normalized.
func f2bCompareRawClientFrames(tb testing.TB, label string, goFrames, rustFrames []f2bRawClientFrame) {
	tb.Helper()
	if reflect.DeepEqual(goFrames, rustFrames) {
		return
	}
	goRaw, _ := json.Marshal(goFrames)
	rustRaw, _ := json.Marshal(rustFrames)
	tb.Fatalf("%s: exact client frame semantics differ\nRust: %s\nGo:   %s", label, rustRaw, goRaw)
}

// f2bCompareClientOutputs is the exact semantic comparison run before timing.
// It compares every ordered client event plus each aggregate fact the frozen
// snapshot covers, and rejects any unexplained difference.
func f2bCompareClientOutputs(tb testing.TB, fixture *f2bStreamFixture, goOut, rustOut *f2bClientOutput, goResult, rustResult f2bStreamResult, goFrames, rustFrames int) {
	tb.Helper()
	compare := func(name string, goValue, rustValue any) {
		if !reflect.DeepEqual(goValue, rustValue) {
			tb.Fatalf("%s/%s: Rust %s = %#v, Go = %#v", "ffi", fixture.name, name, rustValue, goValue)
		}
	}
	compare("model", goOut.model, rustOut.model)
	compare("start prefix", goOut.startPrefix, rustOut.startPrefix)
	compare("start length", goOut.startLength, rustOut.startLength)
	compare("text", goOut.text, rustOut.text)
	compare("text deltas", goOut.textDeltas, rustOut.textDeltas)
	compare("tool id", goOut.toolID, rustOut.toolID)
	compare("tool name", goOut.toolName, rustOut.toolName)
	compare("tool arguments", goOut.toolArgs, rustOut.toolArgs)
	compare("tool argument deltas", goOut.toolArgDeltas, rustOut.toolArgDeltas)
	compare("event usage", goOut.usage, rustOut.usage)
	compare("wire usage", goOut.wireUsage, rustOut.wireUsage)
	compare("finish", goOut.finish, rustOut.finish)
	compare("terminal", goOut.terminal, rustOut.terminal)
	compare("event count", goOut.eventCount, rustOut.eventCount)

	if len(goOut.events) != len(rustOut.events) {
		tb.Fatalf("%s: Rust client events = %d, Go = %d", fixture.name, len(rustOut.events), len(goOut.events))
	}
	for i := range goOut.events {
		if !reflect.DeepEqual(goOut.events[i], rustOut.events[i]) {
			goRaw, _ := json.Marshal(goOut.events[i])
			rustRaw, _ := json.Marshal(rustOut.events[i])
			tb.Fatalf("%s: client event %d differs\nRust: %s\nGo:   %s", fixture.name, i, rustRaw, goRaw)
		}
	}

	f2bCompareRawClientFrames(tb, fixture.name, goOut.rawFrames, rustOut.rawFrames)

	if goOut.startPrefix != "msg" || goOut.startLength != 28 {
		tb.Fatalf("%s: Go message ID %q is not the frozen msg_ shape", fixture.name, goOut.startID)
	}
	if rustOut.startPrefix != "msg" || rustOut.startLength != 28 {
		tb.Fatalf("%s: Rust message ID %q is not the frozen msg_ shape", fixture.name, rustOut.startID)
	}

	if fixture.semanticSHA == "" {
		// Small focused fixtures (for example the privacy rewrite probe) only
		// compare the two fresh semantic results; only the frozen benchmark
		// workloads assert the stored SHA-256.
		return
	}
	goSnapshot := f2bClientSnapshot(goOut, goResult.sourceFrames, goResult.sourceEvents, goFrames)
	rustSnapshot := f2bClientSnapshot(rustOut, rustResult.sourceFrames, rustResult.sourceEvents, rustFrames)
	for backend, snapshot := range map[string]f2bSemanticSnapshot{"Go": goSnapshot, "Rust": rustSnapshot} {
		raw, err := json.Marshal(snapshot)
		if err != nil {
			tb.Fatalf("%s: marshal %s semantic snapshot: %v", fixture.name, backend, err)
		}
		if got := f2bSHA256(raw); got != fixture.semanticSHA {
			tb.Fatalf("%s: %s semantic SHA-256 = %s, want frozen shape %s", fixture.name, backend, got, fixture.semanticSHA)
		}
	}
}

// f2bValidateFFIPair is the gate: both backends run unchanged fixtures with the
// same writer, the Rust handle observes typed facts instead of a Go JSON parse,
// and every ordered client-visible value matches before timing.
func f2bValidateFFIPair(tb testing.TB, fixture *f2bStreamFixture) (outputWrites, outputBytes int) {
	tb.Helper()
	goCapture := &bytes.Buffer{}
	goWriter := &f2bStreamWriter{capture: goCapture}
	goResult, err := f2bRunStream(fixture, f2bGoCodec{}, true, goWriter)
	if err != nil {
		tb.Fatalf("Go baseline %s: %v", fixture.name, err)
	}
	goWire, _, _ := f2bValidateStreamFacts(tb, "go", fixture, goResult, goWriter, goCapture)
	f2bValidateGoRawObservation(tb, fixture, goResult)

	rustCodec := &f2bFFICodec{}
	defer rustCodec.close()
	rustCapture := &bytes.Buffer{}
	rustWriter := &f2bStreamWriter{capture: rustCapture}
	rustResult, err := f2bRunStream(fixture, rustCodec, false, rustWriter)
	if err != nil {
		tb.Fatalf("Rust event codec %s: %v", fixture.name, err)
	}
	rustWire, outputWrites, outputBytes := f2bValidateStreamFacts(tb, "ffi", fixture, rustResult, rustWriter, rustCapture)
	f2bValidateObservation(tb, fixture, goResult, rustResult)

	goOut := f2bDecodeClientWire(tb, goWire)
	rustOut := f2bDecodeClientWire(tb, rustWire)
	f2bCompareClientOutputs(tb, fixture, goOut, rustOut, goResult, rustResult, goWriter.frames, rustWriter.frames)
	return outputWrites, outputBytes
}

// f2bComparatorFixtures returns every shared workload the comparator covers:
// the two compact f2bStreamFixtures plus the independent 64 KiB large-transfer
// tool shape.
func f2bComparatorFixtures(tb testing.TB) []f2bStreamFixture {
	tb.Helper()
	fixtures := append([]f2bStreamFixture(nil), f2bStreamFixtures(tb)...)
	return append(fixtures, f2bLargeTransferFixture(tb))
}

// TestF2bConversationStreamFFIParity is the non-benchmark gate for the pilot.
func TestF2bConversationStreamFFIParity(t *testing.T) {
	fixtures := f2bComparatorFixtures(t)
	for i := range fixtures {
		fixture := fixtures[i]
		t.Run(fixture.name, func(t *testing.T) {
			f2bValidateFFIPair(t, &fixture)
		})
	}
}

// BenchmarkF2bConversationStreamFFI measures the Rust event codec through the
// exact Go observation and writer path used by the Go baseline. It validates
// semantic parity once before the timer starts and reports the same per-op
// metric names, so benchstat can compare it with the Go baseline directly.
func BenchmarkF2bConversationStreamFFI(b *testing.B) {
	fixtures := f2bComparatorFixtures(b)
	for i := range fixtures {
		fixture := fixtures[i]
		b.Run(fixture.name, func(b *testing.B) {
			outputWrites, outputBytes := f2bValidateFFIPair(b, &fixture)
			if b.N == 1 {
				b.Logf("fixture=%s upstream=openai-chat client=anthropic-messages input-frames=%d input-bytes=%d max-frame=%d events=%d output-frames=%d output-writes=%d output-bytes=%d input-sha256=%s semantic-sha256=%s",
					fixture.name, fixture.inputFrames, fixture.inputBytes, fixture.maxFrame, fixture.sourceEvents, fixture.outputFrames, outputWrites, outputBytes, fixture.inputSHA256, fixture.semanticSHA)
			}
			// Drop validation garbage before the framework resets its allocation
			// counters. This keeps GC work caused by setup out of the timed loop.
			runtime.GC()

			b.ReportAllocs()
			b.ResetTimer()
			var writer f2bStreamWriter
			for n := 0; n < b.N; n++ {
				writer.reset()
				codec := &f2bFFICodec{}
				result, err := f2bRunStream(&fixture, codec, false, &writer)
				if err != nil {
					b.Fatalf("%s: run Rust event codec: %v", fixture.name, err)
				}
				if result.sourceFrames != fixture.inputFrames || result.sourceEvents != fixture.sourceEvents ||
					!result.terminal || result.bytesBeforeEnd == 0 ||
					writer.writes != outputWrites || writer.bytes != outputBytes {
					b.Fatalf("%s: invalid stream result frames=%d/%d events=%d/%d terminal=%v before-end=%d writes=%d/%d bytes=%d/%d",
						fixture.name, result.sourceFrames, fixture.inputFrames, result.sourceEvents, fixture.sourceEvents,
						result.terminal, result.bytesBeforeEnd, writer.writes, outputWrites, writer.bytes, outputBytes)
				}
			}
			elapsed := b.Elapsed()
			b.StopTimer()

			totalSourceFrames := b.N * fixture.inputFrames
			b.ReportMetric(float64(fixture.inputFrames), "frames/op")
			b.ReportMetric(float64(fixture.sourceEvents), "events/op")
			b.ReportMetric(float64(fixture.outputFrames), "out-frames/op")
			b.ReportMetric(float64(fixture.inputBytes), "input-B/op")
			b.ReportMetric(float64(fixture.maxFrame), "max-frame-B/op")
			b.ReportMetric(float64(outputBytes), "output-B/op")
			if totalSourceFrames > 0 {
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(totalSourceFrames), "ns/frame")
			}
		})
	}
}

// f2bRunChunks mirrors production's error path: frames returned alongside a
// feed error are delivered before the error is acted on. f2bRunStream cannot be
// used there because it discards those frames.
func f2bRunChunks(tb testing.TB, chunks [][]byte, codec f2bStreamCodec, rawObservation bool) (f2bStreamResult, []byte, error) {
	tb.Helper()
	decoder, err := codec.NewDecoder()
	if err != nil {
		return f2bStreamResult{}, nil, err
	}
	encoder, err := codec.NewEncoder()
	if err != nil {
		return f2bStreamResult{}, nil, err
	}
	capture := &bytes.Buffer{}
	writer := &f2bStreamWriter{capture: capture}
	var result f2bStreamResult
	process := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			result.sourceFrames++
			if rawObservation {
				result.raw.observe(f2bUpstream, frame)
			}
			for _, event := range frame.Events {
				result.sourceEvents++
				result.observation.observe(event)
				out, err := encoder.Encode(event)
				if err != nil {
					return err
				}
				writer.write(out)
			}
			if frame.Terminal {
				result.terminal = true
			}
		}
		return nil
	}
	for _, chunk := range chunks {
		frames, feedErr := decoder.Feed(chunk)
		if err := process(frames); err != nil {
			return result, capture.Bytes(), err
		}
		if feedErr != nil {
			return result, capture.Bytes(), feedErr
		}
	}
	frames, err := decoder.Close()
	if err != nil {
		return result, capture.Bytes(), err
	}
	if err := process(frames); err != nil {
		return result, capture.Bytes(), err
	}
	end, err := encoder.End()
	if err != nil {
		return result, capture.Bytes(), err
	}
	writer.write(end)
	return result, capture.Bytes(), nil
}

// f2bErrorIdentity renders the stable, non-textual failure identity each path
// exposes. The upstream-error difference is the F2b contract gap this probe
// exists to catch.
func f2bErrorIdentity(err error) string {
	if err == nil {
		return "<nil>"
	}
	var protocolErr *protocol.Error
	if errors.As(err, &protocolErr) {
		return "protocol:" + protocolErr.Code
	}
	var codecErr *decisions.EventCodecError
	if errors.As(err, &codecErr) {
		// The fixed upstream-error issue carries the same gateway failure
		// identity as the Go protocol baseline.
		if codecErr.Issue == decisions.EventCodecUpstreamFailed {
			return "protocol:" + protocol.CodeUpstreamFailed
		}
		return fmt.Sprintf("event-codec:%s/%d", codecErr.Issue, codecErr.Detail)
	}
	return fmt.Sprintf("%T:%v", err, err)
}

func f2bErrorChunks(wire []byte, size int, seed int64) [][]byte {
	if size > 0 {
		chunks := make([][]byte, 0, (len(wire)+size-1)/size)
		for len(wire) > 0 {
			end := size
			if end > len(wire) {
				end = len(wire)
			}
			chunks = append(chunks, wire[:end])
			wire = wire[end:]
		}
		return chunks
	}
	random := rand.New(rand.NewSource(seed))
	chunks := make([][]byte, 0, 32)
	for len(wire) > 0 {
		end := 1 + random.Intn(37)
		if end > len(wire) {
			end = len(wire)
		}
		chunks = append(chunks, wire[:end])
		wire = wire[end:]
	}
	return chunks
}

func f2bChatErrorWire(tb testing.TB, text string) []byte {
	tb.Helper()
	var wire bytes.Buffer
	frames, maxFrame := 0, 0
	add := func(choices []f2bChatChoice, chunkUsage *f2bChatUsage) {
		if err := f2bAppendChatFrame(&wire, "chatcmpl-ffi-error", choices, chunkUsage, &frames, &maxFrame); err != nil {
			tb.Fatalf("build error fixture: %v", err)
		}
	}
	add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Role: "assistant"}}}, nil)
	add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Content: text}}}, nil)
	wire.WriteString(`data: {"error":{"message":"synthetic upstream failure","type":"api_error"}}` + "\n\n")
	return wire.Bytes()
}

// TestF2bFFIUpstreamErrorParity splits the same small Chat stream at fixed and
// random read boundaries. It asserts the ordered valid prefix is identical,
// then the typed failure identity. Rust must expose the upstream-error
// distinction; a plain unsupported-source category is not equivalent because
// the gateway's fallback and finite failure evidence depend on it. The typed
// upstream-error issue is mapped to the Go protocol failure identity so this
// probes the gateway contract rather than the codec-internal category.
func TestF2bFFIUpstreamErrorParity(t *testing.T) {
	const prefix = "prefix before the upstream error"
	wire := f2bChatErrorWire(t, prefix)
	cases := []struct {
		name string
		size int
		seed int64
	}{
		{"bytes", 1, 0},
		{"fixed-7", 7, 0},
		{"random-1", 0, 1},
		{"random-2", 0, 2},
		{"random-3", 0, 3},
		// The whole read arrives in one chunk. Rust drains the later error in
		// the same Feed call, so this is the causal case where the valid prefix
		// must still reach the encoder before the error is acted on.
		{"whole-read", len(wire), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunks := f2bErrorChunks(wire, tc.size, tc.seed)
			goResult, goWire, goErr := f2bRunChunks(t, chunks, f2bGoCodec{}, true)
			rustCodec := &f2bFFICodec{}
			defer rustCodec.close()
			rustResult, rustWire, rustErr := f2bRunChunks(t, chunks, rustCodec, false)
			if goErr == nil {
				t.Fatal("Go decoder accepted the upstream error frame")
			}
			if rustErr == nil {
				t.Fatal("Rust codec accepted the upstream error frame")
			}
			if goResult.sourceFrames != rustResult.sourceFrames || goResult.sourceEvents != rustResult.sourceEvents {
				t.Errorf("prefix counts: Rust %d frames/%d events, Go %d/%d",
					rustResult.sourceFrames, rustResult.sourceEvents, goResult.sourceFrames, goResult.sourceEvents)
			}
			if goResult.terminal || rustResult.terminal {
				t.Error("an upstream error frame reported a source terminal")
			}
			goOut := f2bDecodeClientPrefix(t, goWire)
			rustOut := f2bDecodeClientPrefix(t, rustWire)
			if goOut.terminal || rustOut.terminal {
				t.Error("an upstream error produced a client success terminal")
			}
			if bytes.Contains(goWire, []byte("message_stop")) || bytes.Contains(rustWire, []byte("message_stop")) {
				t.Error("an upstream error emitted the success terminal before the failure")
			}
			if goOut.text != prefix {
				t.Errorf("Go delivered prefix %q, want %q", goOut.text, prefix)
			}
			if rustOut.text != prefix {
				t.Errorf("Rust delivered prefix %q, want %q", rustOut.text, prefix)
			}
			if !reflect.DeepEqual(goOut.events, rustOut.events) {
				goRaw, _ := json.Marshal(goOut.events)
				rustRaw, _ := json.Marshal(rustOut.events)
				t.Errorf("ordered prefix differs\nRust: %s\nGo:   %s", rustRaw, goRaw)
			}
			f2bCompareRawClientFrames(t, "upstream-error prefix", goOut.rawFrames, rustOut.rawFrames)
			if got, want := f2bErrorIdentity(rustErr), f2bErrorIdentity(goErr); got != want {
				t.Errorf("Rust codec reports %q for a Chat upstream error; Go baseline reports %q. The fixed upstream-failed decode signal must map to the Go protocol failure identity.", got, want)
			}
		})
	}
}

// f2bMaterializeRecord builds the rewrite a privacy restoration would hand to
// the Rust encoder. Only the fields a restored event can change are taken from
// the client event; identity fields come from the retained record.
func f2bMaterializeRecord(original decisions.EventRecord, event protocol.Event) (decisions.EventRecord, error) {
	switch event.Kind {
	case protocol.EventText:
		return decisions.EventRecord{
			Kind:  decisions.EventText,
			Block: original.Block,
			Text:  event.Text,
		}, nil
	case protocol.EventThinking:
		return decisions.EventRecord{
			Kind:  decisions.EventThinking,
			Block: original.Block,
			Text:  event.Text,
		}, nil
	case protocol.EventToolArgs:
		return decisions.EventRecord{
			Kind:      decisions.EventToolArgs,
			Block:     original.Block,
			ToolIndex: original.ToolIndex,
			Text:      event.Text,
		}, nil
	default:
		return decisions.EventRecord{}, fmt.Errorf("privacy fixture rewrote unexpected event %d", event.Kind)
	}
}

func f2bSmallChatWire(tb testing.TB, text string) []byte {
	tb.Helper()
	var wire bytes.Buffer
	frames, maxFrame := 0, 0
	add := func(choices []f2bChatChoice, chunkUsage *f2bChatUsage) {
		if err := f2bAppendChatFrame(&wire, "chatcmpl-ffi-privacy", choices, chunkUsage, &frames, &maxFrame); err != nil {
			tb.Fatalf("build privacy fixture: %v", err)
		}
	}
	add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Role: "assistant"}}}, nil)
	add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Content: text}}}, nil)
	stop := "stop"
	add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{}, FinishReason: &stop}}, nil)
	add(nil, &f2bChatUsage{PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12})
	wire.WriteString("data: [DONE]\n\n")
	return wire.Bytes()
}

// f2bRunGoRestored decodes, applies the real Go privacy restoration and encodes
// the resulting events, matching the relay's event path.
func f2bRunGoRestored(tb testing.TB, wire []byte, restorer *privacy.Restorer) []byte {
	tb.Helper()
	decoder, err := protocol.NewDecoder(f2bUpstream)
	if err != nil {
		tb.Fatalf("new source decoder: %v", err)
	}
	encoder, err := protocol.NewEncoder(f2bClient)
	if err != nil {
		tb.Fatalf("new client encoder: %v", err)
	}
	restore := newNativeRestore(restorer)
	var out bytes.Buffer
	process := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			for _, event := range frame.Events {
				restored, err := restore.push(event)
				if err != nil {
					return err
				}
				for _, restoredEvent := range restored {
					encoded, err := encoder.Encode(restoredEvent)
					if err != nil {
						return err
					}
					out.Write(encoded)
				}
			}
		}
		return nil
	}
	frames, err := decoder.Feed(wire)
	if err != nil {
		tb.Fatalf("decode privacy wire: %v", err)
	}
	if err := process(frames); err != nil {
		tb.Fatalf("Go privacy restore: %v", err)
	}
	frames, err = decoder.Close()
	if err != nil {
		tb.Fatalf("close privacy wire: %v", err)
	}
	if err := process(frames); err != nil {
		tb.Fatalf("Go privacy restore close: %v", err)
	}
	tail, err := restore.finish()
	if err != nil {
		tb.Fatalf("finish Go privacy restore: %v", err)
	}
	for _, restoredEvent := range tail {
		encoded, err := encoder.Encode(restoredEvent)
		if err != nil {
			tb.Fatalf("encode Go privacy tail: %v", err)
		}
		out.Write(encoded)
	}
	end, err := encoder.End()
	if err != nil {
		tb.Fatalf("end Go client wire: %v", err)
	}
	out.Write(end)
	return out.Bytes()
}

// f2bDecodeFFIAll returns every typed record in stream order plus the observed
// model. Records are Go-owned copies, so they stay valid after later calls.
func f2bDecodeFFIAll(tb testing.TB, stream *decisions.EventStream, wire []byte) ([]decisions.EventRecord, string) {
	tb.Helper()
	var records []decisions.EventRecord
	model := ""
	consume := func(result decisions.EventDecodeResult) {
		if result.ObservedModel != "" {
			model = result.ObservedModel
		}
		records = append(records, result.Records...)
	}
	result, err := stream.DecodeNext(wire, true)
	if err != nil {
		tb.Fatalf("decode privacy wire: %v", err)
	}
	if result.Consumed != len(wire) {
		tb.Fatalf("Rust consumed %d of %d privacy bytes", result.Consumed, len(wire))
	}
	for {
		switch result.Status {
		case decisions.EventDecodeFrame:
			consume(result)
		case decisions.EventDecodeNeedInput:
			tb.Fatal("Rust asked for input after EOF")
		case decisions.EventDecodeEnd:
			return records, model
		default:
			tb.Fatalf("unknown decode status %d", result.Status)
		}
		result, err = stream.DecodeNext(nil, true)
		if err != nil {
			tb.Fatalf("drain privacy wire: %v", err)
		}
	}
}

// f2bRunFFIRestored applies the same Go privacy restoration to Rust records,
// materializes only changed events, and encodes through the Rust event encoder.
func f2bRunFFIRestored(tb testing.TB, wire []byte, restorer *privacy.Restorer) []byte {
	tb.Helper()
	stream, err := decisions.NewEventStream(f2bUpstream, f2bClient, f2bModel, f2bFFIResponseID)
	if err != nil {
		tb.Fatalf("new Rust privacy stream: %v", err)
	}
	defer stream.Close()
	records, _ := f2bDecodeFFIAll(tb, stream, wire)
	restore := newNativeRestore(restorer)
	var out bytes.Buffer
	for _, record := range records {
		event, semantic, err := f2bFFIEvent(record, "")
		if err != nil {
			tb.Fatalf("map Rust privacy record: %v", err)
		}
		if !semantic {
			result, err := stream.EncodeOne(record.Index, nil)
			if err != nil {
				tb.Fatalf("encode Rust framing record: %v", err)
			}
			if result.Terminal {
				tb.Fatal("terminal escaped before EndOutput")
			}
			out.Write(bytes.Join(result.Frames, nil))
			continue
		}
		restored, err := restore.push(event)
		if err != nil {
			tb.Fatalf("Rust privacy restore: %v", err)
		}
		if len(restored) != 1 {
			tb.Fatalf("privacy fixture produced %d client events for one source %d record; the comparator only supports one-to-one rewrites", len(restored), record.Kind)
		}
		var materialized *decisions.EventRecord
		if !reflect.DeepEqual(restored[0], event) {
			rewrite, err := f2bMaterializeRecord(record, restored[0])
			if err != nil {
				tb.Fatalf("materialize Rust privacy record: %v", err)
			}
			materialized = &rewrite
		}
		result, err := stream.EncodeOne(record.Index, materialized)
		if err != nil {
			tb.Fatalf("encode Rust privacy record: %v", err)
		}
		if result.Terminal {
			tb.Fatal("terminal escaped before EndOutput")
		}
		out.Write(bytes.Join(result.Frames, nil))
	}
	tail, err := restore.finish()
	if err != nil {
		tb.Fatalf("finish Rust privacy restore: %v", err)
	}
	if len(tail) != 0 {
		tb.Fatalf("privacy fixture retained %d client events after the source finish", len(tail))
	}
	end, err := stream.EndOutput()
	if err != nil {
		tb.Fatalf("end Rust privacy wire: %v", err)
	}
	if !end.Terminal {
		tb.Fatal("Rust EndOutput did not report a terminal")
	}
	out.Write(bytes.Join(end.Frames, nil))
	return out.Bytes()
}

// TestF2bFFIPrivacyRewriteParity exercises the changed-event path: the real Go
// privacy restorer rewrites one Chat text event, Rust materializes that exact
// record, and both encoders must produce the same ordered client semantics.
func TestF2bFFIPrivacyRewriteParity(t *testing.T) {
	const secret = "privacy_word_ffi_fixture_9f4e"
	fixture := newPrivacyWordFixture(t, secret)
	placeholder := fixture.replacement[secret]
	if placeholder == "" || placeholder == secret {
		t.Fatalf("privacy fixture did not mask %q", secret)
	}
	wire := f2bSmallChatWire(t, "before "+placeholder+" after")

	goWire := f2bRunGoRestored(t, wire, fixture.restorer)
	rustWire := f2bRunFFIRestored(t, wire, fixture.restorer)

	goOut := f2bDecodeClientWire(t, goWire)
	rustOut := f2bDecodeClientWire(t, rustWire)
	f2bCompareClientOutputs(t, &f2bStreamFixture{name: "privacy"}, goOut, rustOut, f2bStreamResult{sourceEvents: goOut.eventCount}, f2bStreamResult{sourceEvents: rustOut.eventCount}, 0, 0)

	want := "before " + secret + " after"
	if goOut.text != want || rustOut.text != want {
		t.Fatalf("restored text: Rust %q, Go %q, want %q", rustOut.text, goOut.text, want)
	}
	if strings.Contains(goOut.text, placeholder) || strings.Contains(rustOut.text, placeholder) {
		t.Fatal("client text still contains the privacy placeholder")
	}
}
