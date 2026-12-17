package decisions

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/usage"
)

func chatEventStream() []byte {
	frames := []string{
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"he"},"finish_reason":null}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"content":"llo"},"finish_reason":null}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"data: [DONE]",
	}
	return []byte(strings.Join(frames, "\n\n") + "\n\n")
}

func messagesEventStream() []byte {
	frames := []string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m1","model":"wire-b","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`,
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		"event: message_stop",
		`data: {"type":"message_stop"}`,
	}
	return []byte(strings.Join(frames, "\n\n") + "\n\n")
}

func toolArgumentsEventStream() []byte {
	frames := []string{
		`data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}}]}`,
		`data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x\"}"}}]}}]}`,
		`data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"data: [DONE]",
	}
	return []byte(strings.Join(frames, "\n\n") + "\n\n")
}

func decodeEventFrames(t *testing.T, stream *EventStream, body []byte, split int) []EventDecodeResult {
	t.Helper()
	var frames []EventDecodeResult
	offset := 0
	eof := len(body) == 0
	for {
		end := len(body)
		if !eof {
			end = offset + split
			if end > len(body) {
				end = len(body)
			}
		}
		chunk := body[offset:end]
		if end == len(body) {
			eof = true
		}
		result, err := stream.DecodeNext(chunk, eof)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		offset += result.Consumed
		if offset > len(body) {
			t.Fatalf("consumed past body: %d > %d", offset, len(body))
		}
		switch result.Status {
		case EventDecodeFrame:
			frames = append(frames, result)
		case EventDecodeNeedInput:
		case EventDecodeEnd:
			if offset != len(body) {
				t.Fatalf("ended at %d of %d", offset, len(body))
			}
			return frames
		default:
			t.Fatalf("unknown status %d", result.Status)
		}
	}
}

func encodeEventFrame(t *testing.T, stream *EventStream, frame EventDecodeResult, rewrites map[uint64]EventRecord) ([][]byte, bool) {
	t.Helper()
	var output [][]byte
	semantic := false
	for _, record := range frame.Records {
		var materialized *EventRecord
		if rewrite, ok := rewrites[record.Index]; ok {
			materialized = &rewrite
		}
		result, err := stream.EncodeOne(record.Index, materialized)
		if err != nil {
			t.Fatalf("encode %d: %v", record.Index, err)
		}
		if result.Terminal {
			t.Fatal("terminal escaped before EndOutput")
		}
		semantic = semantic || result.Semantic
		output = append(output, result.Frames...)
	}
	return output, semantic
}

func joined(frames [][]byte) string {
	var buffer bytes.Buffer
	for _, frame := range frames {
		buffer.Write(frame)
	}
	return buffer.String()
}

func recordCount(frames []EventDecodeResult) int {
	total := 0
	for _, frame := range frames {
		total += len(frame.Records)
	}
	return total
}

func chatImageEventStream() []byte {
	const payload = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	frames := []string{
		`data: {"id":"c3","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"Here"},"finish_reason":null}]}`,
		`data: {"id":"c3","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}}]},"finish_reason":null}]}`,
		`data: {"id":"c3","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"data: [DONE]",
	}
	return []byte(strings.Join(frames, "\n\n") + "\n\n")
}

func TestEventCodecChatOutputImagesReachResponsesAndMessages(t *testing.T) {
	const payload = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	const notice = "An image was generated, but this interface cannot return it."
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		stream, err := NewEventStream(protocol.OpenAIChat, target, "client-model", "resp")
		if err != nil {
			t.Fatalf("%s: new: %v", target, err)
		}
		frames := decodeEventFrames(t, stream, chatImageEventStream(), 7)
		var output [][]byte
		for _, frame := range frames {
			encoded, _ := encodeEventFrame(t, stream, frame, nil)
			output = append(output, encoded...)
		}
		end, err := stream.EndOutput()
		if err != nil {
			t.Fatalf("%s: end: %v", target, err)
		}
		output = append(output, end.Frames...)
		stream.Close()
		wire := joined(output)
		switch target {
		case protocol.OpenAIResponses:
			if !strings.Contains(wire, `"image_generation_call"`) || !strings.Contains(wire, payload) {
				t.Fatalf("Responses did not return the image: %s", wire)
			}
		case protocol.AnthropicMessages:
			if !strings.Contains(wire, notice) {
				t.Fatalf("Messages did not return the notice: %s", wire)
			}
			if strings.Contains(wire, payload) {
				t.Fatalf("Messages leaked the image payload: %s", wire)
			}
		}
	}
}

func TestEventCodecChatUnsupportedOutputImagesBecomeTheFixedNotice(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	const avif = "U1lOVEhFVElDLUFWSUY="
	frames := []string{
		`data: {"id":"c4","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"Here"},"finish_reason":null}]}`,
		`data: {"id":"c4","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"images":[{"type":"image_url","image_url":{"url":"data:image/avif;base64,` + avif + `"}}]},"finish_reason":null}]}`,
		`data: {"id":"c4","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"data: [DONE]",
	}
	body := []byte(strings.Join(frames, "\n\n") + "\n\n")
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		stream, err := NewEventStream(protocol.OpenAIChat, target, "client-model", "resp")
		if err != nil {
			t.Fatalf("%s: new: %v", target, err)
		}
		decoded := decodeEventFrames(t, stream, body, 7)
		var output [][]byte
		imageRecords := 0
		for _, frame := range decoded {
			for _, record := range frame.Records {
				if record.Kind == EventImage {
					imageRecords++
					if record.ImageData != "" || record.ImageURL != "" || record.ImageMediaType != "" {
						t.Fatalf("%s: notice image carried a source: %+v", target, record)
					}
				}
			}
			encoded, _ := encodeEventFrame(t, stream, frame, nil)
			output = append(output, encoded...)
		}
		end, err := stream.EndOutput()
		if err != nil {
			t.Fatalf("%s: end: %v", target, err)
		}
		output = append(output, end.Frames...)
		stream.Close()
		wire := joined(output)
		if imageRecords != 1 {
			t.Fatalf("%s: image records = %d, want 1", target, imageRecords)
		}
		if !strings.Contains(wire, notice) {
			t.Fatalf("%s: missing notice: %s", target, wire)
		}
		if strings.Contains(wire, avif) || strings.Contains(wire, "data:image") || strings.Contains(wire, `"image_generation_call"`) {
			t.Fatalf("%s: unsupported image leaked: %s", target, wire)
		}
	}
}

func TestEventCodecChatToMessagesContinuationRewriteAndTeardown(t *testing.T) {
	body := chatEventStream()
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, body, 7)
	if got := recordCount(frames); got != 6 {
		t.Fatalf("records = %d, want 6", got)
	}
	if frames[0].ObservedModel != "wire-a" {
		t.Fatalf("observed model = %q", frames[0].ObservedModel)
	}
	rewrites := map[uint64]EventRecord{}
	for _, frame := range frames {
		for _, record := range frame.Records {
			if record.Kind == EventText && record.Text == "llo" {
				rewrites[record.Index] = EventRecord{
					Kind:  EventText,
					Block: record.Block,
					Text:  "LLO",
				}
			}
		}
	}
	if len(rewrites) != 1 {
		t.Fatalf("rewrites = %d, want 1", len(rewrites))
	}
	var output [][]byte
	for _, frame := range frames {
		encoded, _ := encodeEventFrame(t, stream, frame, rewrites)
		output = append(output, encoded...)
		if strings.Contains(joined(output), "message_stop") {
			t.Fatal("terminal content was written before EndOutput")
		}
	}
	text := joined(output)
	if !strings.Contains(text, "LLO") || strings.Contains(text, `"llo"`) {
		t.Fatalf("rewrite was not applied: %s", text)
	}
	end, err := stream.EndOutput()
	if err != nil {
		t.Fatalf("end output: %v", err)
	}
	if !end.Terminal {
		t.Fatal("EndOutput did not report a terminal")
	}
	tail := joined(end.Frames)
	if !strings.Contains(tail, "message_stop") || !strings.Contains(tail, "end_turn") {
		t.Fatalf("terminal frames = %s", tail)
	}
	stream.Close()
	stream.Close()
}

func TestEventCodecMessagesToChatEveryByteSplit(t *testing.T) {
	body := messagesEventStream()
	stream, err := NewEventStream(protocol.AnthropicMessages, protocol.OpenAIChat, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, body, 1)
	if got := recordCount(frames); got == 0 {
		t.Fatal("no records decoded")
	}
	model := ""
	for _, frame := range frames {
		if frame.ObservedModel != "" {
			model = frame.ObservedModel
		}
	}
	if model != "wire-b" {
		t.Fatalf("observed model = %q", model)
	}
	var output [][]byte
	for _, frame := range frames {
		encoded, _ := encodeEventFrame(t, stream, frame, nil)
		output = append(output, encoded...)
	}
	text := joined(output)
	if !strings.Contains(text, `"content":"hi"`) {
		t.Fatalf("text frame = %s", text)
	}
	if strings.Contains(text, "[DONE]") {
		t.Fatal("[DONE] was written before EndOutput")
	}
	end, err := stream.EndOutput()
	if err != nil {
		t.Fatalf("end output: %v", err)
	}
	if !end.Terminal || !strings.Contains(joined(end.Frames), "[DONE]") {
		t.Fatalf("terminal = %+v", end)
	}
}

func TestEventCodecToolArgumentsAcrossFragments(t *testing.T) {
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, toolArgumentsEventStream(), 3)
	var output [][]byte
	for _, frame := range frames {
		encoded, _ := encodeEventFrame(t, stream, frame, nil)
		output = append(output, encoded...)
	}
	text := joined(output)
	if !strings.Contains(text, `"type":"tool_use"`) || !strings.Contains(text, "input_json_delta") {
		t.Fatalf("tool frames = %s", text)
	}
	end, err := stream.EndOutput()
	if err != nil || !end.Terminal {
		t.Fatalf("end = %+v, %v", end, err)
	}
}

func TestEventCodecTypedMalformedTruncatedOrderAndState(t *testing.T) {
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	_, err = stream.DecodeNext([]byte("data: {not json}\n\n"), false)
	var failure *EventCodecError
	if !errors.As(err, &failure) || failure.Issue != EventCodecMalformed {
		t.Fatalf("malformed error = %v", err)
	}

	truncated, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer truncated.Close()
	_, err = truncated.DecodeNext([]byte(`data: {"choices":[]}`), true)
	if !errors.As(err, &failure) || failure.Issue != EventCodecTruncated {
		t.Fatalf("truncated error = %v", err)
	}

	ordered, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer ordered.Close()
	frames := decodeEventFrames(t, ordered, chatEventStream(), 13)
	if len(frames[0].Records) == 0 {
		t.Fatal("first frame has no records")
	}
	_, err = ordered.EncodeOne(frames[0].Records[0].Index+1, nil)
	if !errors.As(err, &failure) || failure.Issue != EventCodecOrder {
		t.Fatalf("order error = %v", err)
	}

	early, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer early.Close()
	if _, err := early.DecodeNext(chatEventStream()[:20], false); err != nil {
		t.Fatalf("partial decode: %v", err)
	}
	_, err = early.EndOutput()
	if !errors.As(err, &failure) || failure.Issue != EventCodecState {
		t.Fatalf("early end error = %v", err)
	}
}

func TestEventCodecVersionIsVerifiedIndependently(t *testing.T) {
	if err := Verify(); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got := EventCodecFormat(); got != EventCodecFormatVersion {
		t.Fatalf("format = %d", got)
	}
	err := verifyEventCodecFormat(EventCodecFormatVersion + 1)
	if err == nil || !strings.Contains(err.Error(), "event codec format mismatch") || !strings.Contains(err.Error(), "rebuild") {
		t.Fatalf("version error = %v", err)
	}
}

func TestEventRecordEnvelopeRejectsFutureVersion(t *testing.T) {
	blob := make([]byte, eventRecordsHeaderBytes)
	binary.LittleEndian.PutUint32(blob[0:4], EventCodecFormatVersion+1)
	if _, _, _, err := parseEventRecords(blob); !errors.As(err, new(*EventCodecError)) {
		t.Fatalf("future version = %v", err)
	}
}

func TestEventCodecEmptyObservedModelCrossesTheWire(t *testing.T) {
	body := []byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}` + "\n\n")
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	result, err := stream.DecodeNext(body, false)
	if err != nil {
		t.Fatalf("an empty model observation must stay on the wire: %v", err)
	}
	if result.Status != EventDecodeFrame {
		t.Fatalf("status = %d, want frame", result.Status)
	}
	if result.ObservedModel != "" {
		t.Fatalf("observed model = %q, want empty", result.ObservedModel)
	}
	found := false
	for _, record := range result.Records {
		if record.Kind == EventText && record.Text == "hi" {
			found = true
		}
	}
	if !found {
		t.Fatalf("text record missing from %+v", result.Records)
	}
}

func eventFactPointer(value int64) *int64 {
	return &value
}

func TestEventCodecFrameFactsInheritMissingNullInvalidAndZeroStates(t *testing.T) {
	zeroUsage := EventUsageObservation{
		Observed:   true,
		State:      EventUsageComplete,
		Input:      eventFactPointer(0),
		CachedRead: eventFactPointer(0),
		Output:     eventFactPointer(0),
	}
	missingUsage := EventUsageObservation{Observed: true, State: EventUsageMissing}
	invalidUsage := EventUsageObservation{Observed: true, State: EventUsageInvalid}
	cases := []struct {
		name  string
		frame string
		model EventModelObservation
		usage EventUsageObservation
	}{
		{
			name:  "missing",
			frame: `{"id":"c1","choices":[{"index":0,"delta":{"content":"a"}}]}`,
			model: EventModelObservation{Observed: true},
			usage: missingUsage,
		},
		{
			name:  "null",
			frame: `{"id":"c1","model":null,"usage":null,"choices":[{"index":0,"delta":{"content":"a"}}]}`,
			model: EventModelObservation{Observed: true},
			usage: missingUsage,
		},
		{
			name:  "invalid",
			frame: `{"id":"c1","model":" padded ","usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
			model: EventModelObservation{Observed: true, Invalid: true},
			usage: invalidUsage,
		},
		{
			name:  "zero",
			frame: `{"id":"c1","model":"","usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
			model: EventModelObservation{Observed: true},
			usage: zeroUsage,
		},
		{
			// The raw lexical usage entry point must keep Go's int64 reading of
			// -0 instead of turning it into an invalid or negative count.
			name:  "negative zero",
			frame: `{"id":"c1","model":"wire-a","usage":{"prompt_tokens":-0,"completion_tokens":-0,"prompt_tokens_details":{"cached_tokens":-0}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
			model: EventModelObservation{Observed: true, Declared: true, Model: "wire-a"},
			usage: zeroUsage,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			defer stream.Close()
			result, err := stream.DecodeNext([]byte("data: "+tc.frame+"\n\n"), false)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if result.Status != EventDecodeFrame {
				t.Fatalf("status = %d, want frame", result.Status)
			}
			if result.Facts.Payload != EventPayloadJSON {
				t.Fatalf("payload = %d, want JSON", result.Facts.Payload)
			}
			if result.Facts.Model != tc.model {
				t.Fatalf("model facts = %+v, want %+v", result.Facts.Model, tc.model)
			}
			if !reflect.DeepEqual(result.Facts.Usage, tc.usage) {
				t.Fatalf("usage facts = %+v, want %+v", result.Facts.Usage, tc.usage)
			}
			if !result.Facts.HasAnswerBranch || result.Facts.AnswerBranch != 0 {
				t.Fatalf("answer branch = %+v, want present zero", result.Facts)
			}
			if result.Facts.DroppedTool {
				t.Fatalf("plain text frame reported a dropped tool: %+v", result.Facts)
			}
			if !result.Facts.Recovered || len(result.Facts.TerminalReasoning) != 0 {
				t.Fatalf("recovery/terminal facts = %+v", result.Facts)
			}
		})
	}
}

func TestEventCodecChatDoneAndEofKeepTheirFactBoundary(t *testing.T) {
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	payloadless, err := stream.DecodeNext([]byte("data:    \n\n"), false)
	if err != nil || payloadless.Status != EventDecodeFrame {
		t.Fatalf("payloadless frame = %+v, %v", payloadless, err)
	}
	if !reflect.DeepEqual(payloadless.Facts, EventFrameFacts{}) {
		t.Fatalf("payloadless frame fabricated facts: %+v", payloadless.Facts)
	}
	if start, err := stream.DecodeNext([]byte(`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`+"\n\n"), false); err != nil || start.Status != EventDecodeFrame {
		t.Fatalf("start = %+v, %v", start, err)
	}
	if finish, err := stream.DecodeNext([]byte(`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"), false); err != nil || finish.Status != EventDecodeFrame {
		t.Fatalf("finish = %+v, %v", finish, err)
	}
	done, err := stream.DecodeNext([]byte("data: [DONE]\n\n"), false)
	if err != nil {
		t.Fatalf("decode DONE: %v", err)
	}
	if done.Status != EventDecodeFrame || !done.SourceTerminal {
		t.Fatalf("DONE result = %+v", done)
	}
	if done.Facts.Payload != EventPayloadChatDone {
		t.Fatalf("payload = %d, want Chat DONE", done.Facts.Payload)
	}
	if done.Facts.Model.Observed != true || done.Facts.Model.Declared || done.Facts.Model.Invalid {
		t.Fatalf("Chat DONE model facts = %+v", done.Facts.Model)
	}
	if done.Facts.Usage.Observed {
		t.Fatalf("Chat DONE has a usage channel: %+v", done.Facts.Usage)
	}
	if !done.Facts.Recovered {
		t.Fatalf("Chat DONE recovery = %+v", done.Facts)
	}
	end, err := stream.DecodeNext(nil, true)
	if err != nil {
		t.Fatalf("EOF: %v", err)
	}
	if end.Status != EventDecodeEnd {
		t.Fatalf("EOF status = %d, want clean end", end.Status)
	}
	if !reflect.DeepEqual(end.Facts, EventFrameFacts{}) {
		t.Fatalf("clean EOF fabricated facts: %+v", end.Facts)
	}

	empty, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer empty.Close()
	bare, err := empty.DecodeNext(nil, true)
	var failure *EventCodecError
	if !errors.As(err, &failure) || failure.Issue != EventCodecTruncated {
		t.Fatalf("bare Chat EOF = %+v, %v; want typed truncation", bare, err)
	}
	if !reflect.DeepEqual(bare.Facts, EventFrameFacts{}) {
		t.Fatalf("bare Chat EOF fabricated facts: %+v", bare.Facts)
	}
}

func TestEventCodecResponsesTerminalReasoningIsTerminalOnly(t *testing.T) {
	body := []byte(strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"r1","object":"response","model":"wire-r","status":"in_progress","output":[]}}`,
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"r1","status":"completed","model":"wire-r","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hi","annotations":[]}]},{"type":"reasoning","id":"rs_1","encrypted_content":"sealed-1","summary":[]},{"type":"reasoning","id":"rs_2","encrypted_content":"sealed-2","summary":[]}]}}`,
	}, "\n\n") + "\n\n")
	stream, err := NewEventStream(protocol.OpenAIResponses, protocol.OpenAIChat, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, body, 11)
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want created and terminal", len(frames))
	}
	if len(frames[0].Facts.TerminalReasoning) != 0 {
		t.Fatalf("non-terminal frame carried sealed reasoning: %+v", frames[0].Facts.TerminalReasoning)
	}
	want := []EventTerminalReasoning{
		{ID: "rs_1", ItemIndex: 1, EncryptedContent: "sealed-1", Origin: protocol.OpenAIResponses},
		{ID: "rs_2", ItemIndex: 2, EncryptedContent: "sealed-2", Origin: protocol.OpenAIResponses},
	}
	if !reflect.DeepEqual(frames[1].Facts.TerminalReasoning, want) {
		t.Fatalf("terminal reasoning = %+v, want %+v", frames[1].Facts.TerminalReasoning, want)
	}
}

func TestEventRecordEnvelopeRejectsMalformedFactSections(t *testing.T) {
	valid, err := encodeEventRecord(EventRecord{
		Kind:         EventText,
		Block:        1,
		Text:         "hi",
		Signature:    "sig",
		HasSignature: true,
	})
	if err != nil {
		t.Fatalf("encode record: %v", err)
	}
	if _, _, _, err := parseEventRecords(valid); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	mutate := func(change func([]byte)) []byte {
		blob := append([]byte(nil), valid...)
		change(blob)
		return blob
	}
	cases := []struct {
		name string
		blob []byte
	}{
		{
			name: "facts offset inside records",
			blob: mutate(func(blob []byte) {
				binary.LittleEndian.PutUint32(blob[20:24], uint32(eventRecordsHeaderBytes))
			}),
		},
		{
			name: "facts section too short",
			blob: mutate(func(blob []byte) {
				binary.LittleEndian.PutUint32(blob[24:28], eventFactsBytes-1)
			}),
		},
		{
			name: "unknown fact flag",
			blob: mutate(func(blob []byte) {
				factsOffset := binary.LittleEndian.Uint32(blob[20:24])
				binary.LittleEndian.PutUint16(blob[factsOffset:factsOffset+2], 1<<7)
			}),
		},
		{
			name: "overlapping record strings",
			blob: mutate(func(blob []byte) {
				record := blob[eventRecordsHeaderBytes : eventRecordsHeaderBytes+eventRecordBytes]
				binary.LittleEndian.PutUint32(record[72:76], 0)
				binary.LittleEndian.PutUint32(record[76:80], 5)
				binary.LittleEndian.PutUint32(record[80:84], 0)
				binary.LittleEndian.PutUint32(record[84:88], 5)
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := parseEventRecords(tc.blob); !errors.As(err, new(*EventCodecError)) {
				t.Fatalf("malformed envelope accepted or wrong error: %v", err)
			}
		})
	}
}

func TestEventCodecFrameFactsMatchNativeObservationOracle(t *testing.T) {
	frames := []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"a"}}]}`,
		`{"id":"c1","model":null,"usage":null,"choices":[{"index":0,"delta":{"content":"a"}}]}`,
		`{"id":"c1","model":" padded ","usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
		`{"id":"c1","model":"wire-a","usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
		`{"id":"c1","model":"wire-a","usage":{"prompt_tokens":-0,"completion_tokens":-0,"prompt_tokens_details":{"cached_tokens":-0}},"choices":[{"index":0,"delta":{"content":"a"}}]}`,
	}
	for _, raw := range frames {
		stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		result, err := stream.DecodeNext([]byte("data: "+raw+"\n\n"), false)
		stream.Close()
		if err != nil {
			t.Fatalf("%s: decode: %v", raw, err)
		}
		var modelOracle responsemodel.Observation
		modelOracle.ObserveNative(protocol.OpenAIChat, []byte(raw))
		wantModel := EventModelObservation{
			Observed: true,
			Declared: modelOracle.ReturnedModel != "",
			Model:    modelOracle.ReturnedModel,
			Invalid:  modelOracle.Invalid,
		}
		if result.Facts.Model != wantModel {
			t.Fatalf("%s: model facts = %+v, oracle %+v", raw, result.Facts.Model, wantModel)
		}
		usageOracle := usage.NormalizeNative(protocol.OpenAIChat, []byte(raw))
		wantUsage := EventUsageObservation{Observed: true}
		switch usageOracle.State {
		case usage.UsageMissing:
			wantUsage.State = EventUsageMissing
		case usage.UsagePartial:
			wantUsage.State = EventUsagePartial
		case usage.UsageComplete:
			wantUsage.State = EventUsageComplete
		case usage.UsageInvalid:
			wantUsage.State = EventUsageInvalid
		default:
			t.Fatalf("%s: unknown oracle usage state %q", raw, usageOracle.State)
		}
		wantUsage.Input = usageOracle.Usage.PromptTokens
		wantUsage.CachedRead = usageOracle.Usage.CachedTokens
		wantUsage.Output = usageOracle.Usage.OutputTokens
		wantUsage.Reasoning = usageOracle.Usage.ReasoningTokens
		if !reflect.DeepEqual(result.Facts.Usage, wantUsage) {
			t.Fatalf("%s: usage facts = %+v, oracle %+v", raw, result.Facts.Usage, wantUsage)
		}
	}
}

// sessionFrames decodes a complete body through the session API. The caller's
// consume function must emit or drop every record and then release the frame.
func sessionFrames(t *testing.T, stream *EventStream, body []byte, split int, consume func(EventDecodeResult)) {
	t.Helper()
	offset := 0
	eof := len(body) == 0
	for {
		end := len(body)
		if !eof {
			end = offset + split
			if end > len(body) {
				end = len(body)
			}
		}
		chunk := body[offset:end]
		if end == len(body) {
			eof = true
		}
		result, err := stream.DecodeFrame(chunk, eof)
		if err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		offset += result.Consumed
		if offset > len(body) {
			t.Fatalf("consumed past body: %d > %d", offset, len(body))
		}
		switch result.Status {
		case EventDecodeFrame:
			consume(result)
			if err := stream.FinishFrame(); err != nil {
				t.Fatalf("finish frame: %v", err)
			}
		case EventDecodeNeedInput:
		case EventDecodeEnd:
			if offset != len(body) {
				t.Fatalf("ended at %d of %d", offset, len(body))
			}
			return
		default:
			t.Fatalf("unknown status %d", result.Status)
		}
	}
}

func TestEventCodecSessionSplitDropAndDetachedTail(t *testing.T) {
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()

	var output [][]byte
	frame := 0
	sessionFrames(t, stream, chatEventStream(), 5, func(result EventDecodeResult) {
		frame++
		for _, record := range result.Records {
			switch {
			case frame == 1 && record.Kind == EventText:
				for _, piece := range []string{"HE", "Y"} {
					encoded, err := stream.Emit(record.Index, EventEditText, EventEdits{Text: piece})
					if err != nil {
						t.Fatalf("split emit: %v", err)
					}
					if encoded.Terminal {
						t.Fatal("terminal escaped a split emit")
					}
					output = append(output, encoded.Frames...)
				}
			case frame == 2 && record.Kind == EventText:
				// Drop this delta by never emitting its live reference.
			default:
				encoded, err := stream.Emit(record.Index, EventEditNone, EventEdits{})
				if err != nil {
					t.Fatalf("emit %d: %v", record.Index, err)
				}
				if encoded.Terminal {
					t.Fatal("terminal escaped an emission")
				}
				output = append(output, encoded.Frames...)
			}
		}
	})

	detached, err := stream.EmitValue(EventRecord{
		Kind:  EventUsageEvent,
		Usage: EventUsage{Input: eventFactPointer(4), Output: eventFactPointer(7)},
	})
	if err != nil {
		t.Fatalf("detached usage: %v", err)
	}
	if detached.Terminal {
		t.Fatal("detached usage escaped a terminal")
	}
	output = append(output, detached.Frames...)

	end, done, err := stream.EndOutputStep()
	if err != nil {
		t.Fatalf("end output: %v", err)
	}
	if !done || !end.Terminal {
		t.Fatal("the ordinary end step did not report its terminal")
	}
	output = append(output, end.Frames...)

	text := joined(output)
	if !strings.Contains(text, `"text":"HE"`) || !strings.Contains(text, `"text":"Y"`) {
		t.Fatalf("split pieces missing: %s", text)
	}
	if strings.Contains(text, "llo") {
		t.Fatalf("dropped delta was emitted: %s", text)
	}
	if got := strings.Count(text, "event: content_block_delta"); got != 2 {
		t.Fatalf("content deltas = %d, want 2: %s", got, text)
	}
	usageAt := strings.Index(text, `"usage"`)
	doneAt := strings.Index(text, "message_stop")
	if usageAt < 0 || doneAt < 0 || usageAt > doneAt {
		t.Fatalf("detached usage did not precede the terminal: %s", text)
	}
}

func TestEventCodecSessionRejectionsAreTypedBeforeBytes(t *testing.T) {
	newStream := func() *EventStream {
		t.Helper()
		stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "client-model", "resp")
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		return stream
	}
	firstFrame := func(stream *EventStream) EventDecodeResult {
		t.Helper()
		result, err := stream.DecodeFrame(chatEventStream(), true)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if result.Status != EventDecodeFrame {
			t.Fatalf("status = %d, want frame", result.Status)
		}
		return result
	}
	expect := func(name string, err error, issue EventCodecIssue, detail uint16) {
		t.Helper()
		var failure *EventCodecError
		if !errors.As(err, &failure) || failure.Issue != issue || failure.Detail != detail {
			t.Fatalf("%s: err = %v, want %s/%d", name, err, issue, detail)
		}
	}

	t.Run("repeated structural ref", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		start := result.Records[0]
		if start.Kind != EventStart {
			t.Fatalf("first record = %d, want Start", start.Kind)
		}
		if encoded, err := stream.Emit(start.Index, EventEditNone, EventEdits{}); err != nil || encoded.Terminal {
			t.Fatalf("first structural emit = %+v, %v", encoded, err)
		}
		encoded, err := stream.Emit(start.Index, EventEditNone, EventEdits{})
		expect("repeat", err, EventCodecOrder, eventDetailReference)
		if len(encoded.Frames) != 0 {
			t.Fatalf("the rejected repeat emitted %d frames", len(encoded.Frames))
		}
	})

	t.Run("stale ref after finish frame", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		index := result.Records[0].Index
		if err := stream.FinishFrame(); err != nil {
			t.Fatalf("finish: %v", err)
		}
		_, err := stream.Emit(index, EventEditNone, EventEdits{})
		expect("stale emit", err, EventCodecOrder, eventDetailReference)
	})

	t.Run("second frame before finish", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		_ = firstFrame(stream)
		_, err := stream.DecodeFrame(nil, false)
		expect("second frame", err, EventCodecOrder, eventDetailReference)
	})

	t.Run("detached value before finish", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		_ = firstFrame(stream)
		_, err := stream.EmitValue(EventRecord{Kind: EventStart})
		expect("detached value", err, EventCodecOrder, eventDetailReference)
	})

	t.Run("finish without a live frame", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		err := stream.FinishFrame()
		expect("finish", err, EventCodecState, eventDetailReference)
	})

	t.Run("unknown edit bit", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		text := eventRecordOfKind(t, result, EventText)
		_, err := stream.Emit(text.Index, EventEditMask(1<<15), EventEdits{})
		expect("unknown bit", err, EventCodecState, eventDetailEdit)
	})

	t.Run("value without its bit", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		text := eventRecordOfKind(t, result, EventText)
		_, err := stream.Emit(text.Index, EventEditNone, EventEdits{Text: "x"})
		expect("value without bit", err, EventCodecState, eventDetailEdit)
	})

	t.Run("field does not belong to the record", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		text := eventRecordOfKind(t, result, EventText)
		_, err := stream.Emit(text.Index, EventEditID, EventEdits{ID: "call_x"})
		expect("field mismatch", err, EventCodecState, eventDetailEdit)
	})

	t.Run("both set and clear", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		text := eventRecordOfKind(t, result, EventText)
		_, err := stream.Emit(text.Index, EventEditSignature|EventEditSignatureClear, EventEdits{})
		expect("set and clear", err, EventCodecState, eventDetailEdit)
	})

	t.Run("clear bits carry no value", func(t *testing.T) {
		stream := newStream()
		defer stream.Close()
		result := firstFrame(stream)
		text := eventRecordOfKind(t, result, EventText)
		encoded, err := stream.Emit(text.Index, EventEditSignatureClear, EventEdits{})
		if err != nil || encoded.Terminal {
			t.Fatalf("signature clear = %+v, %v", encoded, err)
		}
	})
}

func eventRecordOfKind(t *testing.T, result EventDecodeResult, kind EventKind) EventRecord {
	t.Helper()
	for _, record := range result.Records {
		if record.Kind == kind {
			return record
		}
	}
	t.Fatalf("no record of kind %d in %+v", kind, result.Records)
	return EventRecord{}
}

func pushResponsesEvent(body *bytes.Buffer, event string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(body, "event: %s\ndata: %s\n\n", event, raw)
}

func responsesPhaseStream() []byte {
	message := func(id, phase any, text string) map[string]any {
		item := map[string]any{
			"type":   "message",
			"id":     id,
			"status": "completed",
			"role":   "assistant",
			"content": []any{
				map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
			},
		}
		if phase != nil {
			item["phase"] = phase
		}
		return item
	}
	var body bytes.Buffer
	pushResponsesEvent(&body, "response.created", map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": "resp_up", "object": "response", "model": "wire-r", "status": "in_progress", "output": []any{}},
	})
	pushResponsesEvent(&body, "response.output_item.added", map[string]any{
		"type":         "response.output_item.added",
		"output_index": 0,
		"item":         map[string]any{"type": "message", "id": "msg_1", "status": "in_progress", "role": "assistant", "phase": nil, "content": []any{}},
	})
	pushResponsesEvent(&body, "response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": "msg_1", "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
	pushResponsesEvent(&body, "response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "hi",
	})
	pushResponsesEvent(&body, "response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": 0, "item": message("msg_1", "", "hi"),
	})
	pushResponsesEvent(&body, "response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": 1,
		"item": map[string]any{"type": "message", "id": "msg_2", "status": "in_progress", "role": "assistant", "content": []any{}},
	})
	pushResponsesEvent(&body, "response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": "msg_2", "output_index": 1, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
	pushResponsesEvent(&body, "response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": "msg_2", "output_index": 1, "content_index": 0, "delta": "there",
	})
	pushResponsesEvent(&body, "response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": 1, "item": message("msg_2", nil, "there"),
	})
	pushResponsesEvent(&body, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": "resp_up", "object": "response", "model": "wire-r", "status": "completed",
			"output": []any{message("msg_1", "commentary", "hi"), message("msg_2", nil, "there")},
			"input_transformations": []any{
				map[string]any{"id": "private", "action": "removed", "reason": "organization_mismatch"},
				map[string]any{"id": "private", "action": "removed", "reason": "not_a_known_reason"},
				map[string]any{"id": "private", "action": "removed", "reason": "turn_boundary"},
			},
		},
	})
	return body.Bytes()
}

func TestEventCodecResponsesPhaseAndTransformationFacts(t *testing.T) {
	stream, err := NewEventStream(protocol.OpenAIResponses, protocol.OpenAIResponses, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, responsesPhaseStream(), 7)
	if len(frames) == 0 {
		t.Fatal("no frames")
	}
	var sawNull, sawEmpty, sawCommentary, sawAbsent bool
	for _, frame := range frames {
		for _, phase := range frame.Facts.Phases {
			switch phase.Phase.State {
			case ResponsePhaseNull:
				sawNull = true
				if phase.Before == nil {
					t.Fatal("an explicit null phase lost its apply-before record")
				}
			case ResponsePhaseValue:
				switch phase.Phase.Value {
				case "":
					sawEmpty = true
				case "commentary":
					sawCommentary = true
				}
			case ResponsePhaseAbsent:
				sawAbsent = true
			}
		}
		for _, transformation := range frame.Facts.InputTransformations {
			if transformation == ResponseInputTransformationUnknown {
				// The finite unknown reason is expected only on the terminal.
				if !frame.SourceTerminal {
					t.Fatalf("an unknown transformation reached a non-terminal frame: %+v", frame.Facts)
				}
			}
		}
	}
	if !sawNull || !sawEmpty || !sawCommentary {
		t.Fatalf("phase states null=%v empty=%v commentary=%v", sawNull, sawEmpty, sawCommentary)
	}
	if sawAbsent {
		t.Fatal("an absent source phase became a fact")
	}
	terminal := frames[len(frames)-1]
	if !terminal.SourceTerminal {
		t.Fatal("the last frame is not the source terminal")
	}
	want := []ResponseInputTransformation{
		ResponseInputTransformationOrganizationMismatch,
		ResponseInputTransformationUnknown,
		ResponseInputTransformationTurnBoundary,
	}
	if !reflect.DeepEqual(terminal.Facts.InputTransformations, want) {
		t.Fatalf("transformations = %+v, want %+v", terminal.Facts.InputTransformations, want)
	}
	if !sawCommentary {
		t.Fatal("the terminal phase update was not exposed")
	}
}

func messagesToolArgsBody(args []string) []byte {
	var body bytes.Buffer
	pushResponsesEvent(&body, "message_start", map[string]any{
		"type": "message_start", "message": map[string]any{
			"id": "msg_tools", "model": "wire-m", "role": "assistant", "content": []any{}, "usage": map[string]any{},
		},
	})
	for index, argument := range args {
		pushResponsesEvent(&body, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("call_%d", index), "name": "lookup", "input": map[string]any{}},
		})
		for offset := 0; offset < len(argument); offset += 64 * 1024 {
			end := offset + 64*1024
			if end > len(argument) {
				end = len(argument)
			}
			pushResponsesEvent(&body, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": argument[offset:end]},
			})
		}
		pushResponsesEvent(&body, "content_block_stop", map[string]any{
			"type": "content_block_stop", "index": index,
		})
	}
	pushResponsesEvent(&body, "message_delta", map[string]any{
		"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": map[string]any{"output_tokens": 1},
	})
	pushResponsesEvent(&body, "message_stop", map[string]any{"type": "message_stop"})
	return body.Bytes()
}

func parseEncodedSSE(t *testing.T, output []byte) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, block := range strings.Split(string(output), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var value map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &value); err != nil {
				t.Fatalf("encoded event is not JSON: %v\n%s", err, line)
			}
			events = append(events, value)
		}
	}
	return events
}

func TestEventCodecEndOutputStepDrainsLargeTail(t *testing.T) {
	fiveMiB := strings.Repeat("\\", 5*1024*1024)
	fourMiB := strings.Repeat("\\", 4*1024*1024)
	body := messagesToolArgsBody([]string{fiveMiB, fourMiB})
	stream, err := NewEventStream(protocol.AnthropicMessages, protocol.OpenAIResponses, "client-model", "resp")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer stream.Close()
	frames := decodeEventFrames(t, stream, body, 1024*1024)
	var output [][]byte
	for _, frame := range frames {
		encoded, _ := encodeEventFrame(t, stream, frame, nil)
		output = append(output, encoded...)
	}

	var endBytes int
	steps := 0
	for {
		step, done, err := stream.EndOutputStep()
		if err != nil {
			t.Fatalf("end step %d: %v", steps, err)
		}
		steps++
		if step.Terminal != done {
			t.Fatalf("step %d terminal=%v done=%v", steps, step.Terminal, done)
		}
		endBytes += len(bytes.Join(step.Frames, nil))
		output = append(output, step.Frames...)
		if done {
			break
		}
		if steps >= 8 {
			t.Fatal("end steps did not reach the terminal")
		}
	}
	if steps < 2 {
		t.Fatalf("end steps = %d, want a tail split across bounded steps", steps)
	}
	if endBytes <= eventMaxStepBytes {
		t.Fatalf("combined end tail = %d, want above one step", endBytes)
	}
	events := parseEncodedSSE(t, bytes.Join(output, nil))
	var done int
	var completed map[string]any
	for _, event := range events {
		switch event["type"] {
		case "response.output_item.done":
			done++
		case "response.completed":
			completed = event
		}
	}
	if done != 2 {
		t.Fatalf("response.output_item.done count = %d, want 2", done)
	}
	if completed == nil {
		t.Fatal("the terminal snapshot was not encoded")
	}
	response, _ := completed["response"].(map[string]any)
	items, _ := response["output"].([]any)
	if len(items) != 2 {
		t.Fatalf("terminal output items = %d, want 2", len(items))
	}
	for index, want := range []string{fiveMiB, fourMiB} {
		item, _ := items[index].(map[string]any)
		if got, _ := item["arguments"].(string); got != want {
			t.Fatalf("terminal arguments %d changed: %d bytes", index, len(got))
		}
	}
}

func TestEventRecordEnvelopeValidatesV3FactSections(t *testing.T) {
	valid, err := encodeEventRecord(EventRecord{Kind: EventStart})
	if err != nil {
		t.Fatalf("encode record: %v", err)
	}
	// Append one explicit-null phase fact and one transformation entry.
	withFacts := append([]byte(nil), valid...)
	withFacts = append(withFacts, make([]byte, eventPhaseBytes+eventTransformationBytes)...)
	factsOffset := int(binary.LittleEndian.Uint32(withFacts[20:24]))
	factsLen := eventFactsBytes + eventPhaseBytes + eventTransformationBytes
	binary.LittleEndian.PutUint32(withFacts[24:28], uint32(factsLen))
	binary.LittleEndian.PutUint16(withFacts[factsOffset+6:factsOffset+8], 1)
	binary.LittleEndian.PutUint32(withFacts[factsOffset+60:factsOffset+64], 1)
	phase := withFacts[factsOffset+eventFactsBytes : factsOffset+eventFactsBytes+eventPhaseBytes]
	phase[24] = responsePhaseNull
	withFacts[len(withFacts)-1] = 6 // unknown transformation
	if _, _, _, err := parseEventRecords(withFacts); err != nil {
		t.Fatalf("valid v3 facts rejected: %v", err)
	}

	mutate := func(change func([]byte)) []byte {
		blob := append([]byte(nil), withFacts...)
		change(blob)
		return blob
	}
	cases := []struct {
		name string
		blob []byte
	}{
		{
			name: "phase count does not match the section size",
			blob: mutate(func(blob []byte) {
				binary.LittleEndian.PutUint16(blob[factsOffset+6:factsOffset+8], 2)
			}),
		},
		{
			name: "absent phase state",
			blob: mutate(func(blob []byte) {
				blob[factsOffset+eventFactsBytes+24] = responsePhaseAbsent
			}),
		},
		{
			name: "before value without its presence",
			blob: mutate(func(blob []byte) {
				binary.LittleEndian.PutUint64(blob[factsOffset+eventFactsBytes+8:factsOffset+eventFactsBytes+16], 1)
			}),
		},
		{
			name: "unknown transformation tag",
			blob: mutate(func(blob []byte) {
				blob[len(blob)-1] = 7
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := parseEventRecords(tc.blob); !errors.As(err, new(*EventCodecError)) {
				t.Fatalf("malformed v3 facts accepted or wrong error: %v", err)
			}
		})
	}
}
