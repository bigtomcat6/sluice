package decisions

import (
	"bytes"
	"encoding/binary"
	"errors"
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
