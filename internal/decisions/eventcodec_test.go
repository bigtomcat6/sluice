package decisions

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"sluice/internal/protocol"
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
	if _, _, err := parseEventRecords(blob); !errors.As(err, new(*EventCodecError)) {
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
