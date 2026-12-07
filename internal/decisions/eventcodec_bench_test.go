package decisions

import (
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func sseFrame(event string, value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var frame []byte
	if event != "" {
		frame = append(frame, "event: "...)
		frame = append(frame, event...)
		frame = append(frame, '\n')
	}
	frame = append(frame, "data: "...)
	frame = append(frame, data...)
	frame = append(frame, '\n', '\n')
	return frame
}

func chatTextDeltaFrames(count int, text string) [][]byte {
	frames := make([][]byte, 0, count+2)
	for index := 0; index < count; index++ {
		delta := map[string]any{
			"id":      "c-bench",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "wire-bench",
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"content": text},
				"finish_reason": nil,
			}},
		}
		if index == 0 {
			delta["choices"] = []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": text},
				"finish_reason": nil,
			}}
		}
		frames = append(frames, sseFrame("", delta))
	}
	frames = append(frames, sseFrame("", map[string]any{
		"id":      "c-bench",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "wire-bench",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": "stop",
		}},
	}))
	frames = append(frames, []byte("data: [DONE]\n\n"))
	return frames
}

func messagesTextDeltaFrames(count int, text string) [][]byte {
	frames := make([][]byte, 0, count+5)
	frames = append(frames,
		sseFrame("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "m-bench", "model": "wire-bench", "role": "assistant",
				"content": []any{}, "usage": map[string]any{"input_tokens": 3, "output_tokens": 0},
			},
		}),
		sseFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		}),
	)
	for index := 0; index < count; index++ {
		frames = append(frames, sseFrame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text},
		}))
	}
	frames = append(frames,
		sseFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		sseFrame("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn"},
			"usage": map[string]any{"output_tokens": 1},
		}),
		sseFrame("message_stop", map[string]any{"type": "message_stop"}),
	)
	return frames
}

// largeToolArgs returns one valid JSON argument object with a large real value.
func largeToolArgs(size int) string {
	return `{"path":"/tmp/report.csv","encoding":"utf-8","rows":"` + strings.Repeat("a", size) + `"}`
}

func fragments(value string, size int) []string {
	var out []string
	for offset := 0; offset < len(value); offset += size {
		end := offset + size
		if end > len(value) {
			end = len(value)
		}
		out = append(out, value[offset:end])
	}
	return out
}

func chatToolArgumentFrames(arguments string, fragment int) [][]byte {
	parts := fragments(arguments, fragment)
	frames := make([][]byte, 0, len(parts)+2)
	for index, part := range parts {
		call := map[string]any{
			"index":    0,
			"function": map[string]any{"arguments": part},
		}
		delta := map[string]any{"tool_calls": []any{call}}
		if index == 0 {
			call["id"] = "call_bench"
			call["type"] = "function"
			call["function"] = map[string]any{"name": "lookup", "arguments": part}
			delta["role"] = "assistant"
		}
		frames = append(frames, sseFrame("", map[string]any{
			"id": "c-tool", "object": "chat.completion.chunk", "created": 1,
			"model": "wire-bench",
			"choices": []any{map[string]any{
				"index": 0, "delta": delta, "finish_reason": nil,
			}},
		}))
	}
	frames = append(frames, sseFrame("", map[string]any{
		"id": "c-tool", "object": "chat.completion.chunk", "created": 1,
		"model": "wire-bench",
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls",
		}},
	}))
	frames = append(frames, []byte("data: [DONE]\n\n"))
	return frames
}

func messagesToolArgumentFrames(arguments string, fragment int) [][]byte {
	parts := fragments(arguments, fragment)
	frames := make([][]byte, 0, len(parts)+5)
	frames = append(frames,
		sseFrame("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "m-tool", "model": "wire-bench", "role": "assistant",
				"content": []any{}, "usage": map[string]any{"input_tokens": 3, "output_tokens": 0},
			},
		}),
		sseFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{
				"type": "tool_use", "id": "call_bench", "name": "lookup", "input": map[string]any{},
			},
		}),
	)
	for _, part := range parts {
		frames = append(frames, sseFrame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": part},
		}))
	}
	frames = append(frames,
		sseFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		sseFrame("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "tool_use"},
			"usage": map[string]any{"output_tokens": 1},
		}),
		sseFrame("message_stop", map[string]any{"type": "message_stop"}),
	)
	return frames
}

func benchmarkEventCodec(b *testing.B, source, target protocol.ID, frames [][]byte) {
	b.Helper()
	total := 0
	for _, frame := range frames {
		total += len(frame)
	}
	b.SetBytes(int64(total))
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		stream, err := NewEventStream(source, target, "wire-bench", "resp-bench")
		if err != nil {
			b.Fatalf("new: %v", err)
		}
		for _, chunk := range frames {
			result, err := stream.DecodeNext(chunk, false)
			if err != nil {
				b.Fatalf("decode: %v", err)
			}
			for result.Status == EventDecodeFrame {
				for _, record := range result.Records {
					if _, err := stream.EncodeOne(record.Index, nil); err != nil {
						b.Fatalf("encode: %v", err)
					}
				}
				result, err = stream.DecodeNext(nil, false)
				if err != nil {
					b.Fatalf("drain: %v", err)
				}
			}
		}
		result, err := stream.DecodeNext(nil, true)
		if err != nil {
			b.Fatalf("eof: %v", err)
		}
		for result.Status == EventDecodeFrame {
			for _, record := range result.Records {
				if _, err := stream.EncodeOne(record.Index, nil); err != nil {
					b.Fatalf("encode eof: %v", err)
				}
			}
			result, err = stream.DecodeNext(nil, true)
			if err != nil {
				b.Fatalf("eof drain: %v", err)
			}
		}
		if result.Status != EventDecodeEnd {
			b.Fatalf("status = %d, want end", result.Status)
		}
		end, err := stream.EndOutput()
		if err != nil || !end.Terminal {
			b.Fatalf("end = %+v, %v", end, err)
		}
		stream.Close()
	}
}

func BenchmarkEventCodecTextDeltas(b *testing.B) {
	const deltas = 4096
	const text = "abcdefghijklmnopqrstuvwxyz012345"
	chat := chatTextDeltaFrames(deltas, text)
	messages := messagesTextDeltaFrames(deltas, text)
	b.Run("chat_to_messages", func(b *testing.B) {
		benchmarkEventCodec(b, protocol.OpenAIChat, protocol.AnthropicMessages, chat)
	})
	b.Run("messages_to_chat", func(b *testing.B) {
		benchmarkEventCodec(b, protocol.AnthropicMessages, protocol.OpenAIChat, messages)
	})
}

func BenchmarkEventCodecToolArguments(b *testing.B) {
	arguments := largeToolArgs(1 << 20)
	chat := chatToolArgumentFrames(arguments, 4096)
	messages := messagesToolArgumentFrames(arguments, 4096)
	b.Run("chat_to_messages", func(b *testing.B) {
		benchmarkEventCodec(b, protocol.OpenAIChat, protocol.AnthropicMessages, chat)
	})
	b.Run("messages_to_chat", func(b *testing.B) {
		benchmarkEventCodec(b, protocol.AnthropicMessages, protocol.OpenAIChat, messages)
	})
}

func TestBenchmarkFixturesAreWellFormed(t *testing.T) {
	for name, frames := range map[string][][]byte{
		"chat_text":     chatTextDeltaFrames(2, "abc"),
		"messages_text": messagesTextDeltaFrames(2, "abc"),
		"chat_tool":     chatToolArgumentFrames(largeToolArgs(32), 8),
		"messages_tool": messagesToolArgumentFrames(largeToolArgs(32), 8),
	} {
		for _, frame := range frames {
			if !strings.Contains(string(frame), "data: ") {
				t.Fatalf("%s frame is not SSE: %q", name, frame)
			}
		}
	}
}
