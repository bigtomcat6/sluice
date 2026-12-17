package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// The Go raw-wire half of the large SSE bound regression. A Chat assistant
// image of 5 MiB becomes about 7 MiB of bare base64 inside one SSE data line.
// These tests feed the public decoder in realistic 64 KiB reads, encode both
// image-capable targets, and prove the hard line/cumulative-event refusals
// deliver no partial frame.

const largeOutputImageNotice = "An image was generated, but this interface cannot return it."

var largePNGSignature = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}

func largePNGBase64(byteLen int) string {
	raw := make([]byte, byteLen)
	copy(raw, largePNGSignature)
	return base64.StdEncoding.EncodeToString(raw)
}

func largeChatChunk(delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"id": "chat-large-image", "object": "chat.completion.chunk",
		"created": 1, "model": "wire-model",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func largeChatImageWire(payload string) []byte {
	frames := []map[string]any{
		largeChatChunk(map[string]any{"role": "assistant"}, nil),
		largeChatChunk(map[string]any{"images": []any{map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:image/png;base64," + payload},
		}}}, nil),
		largeChatChunk(map[string]any{}, "stop"),
	}
	var wire bytes.Buffer
	for _, frame := range frames {
		data, err := json.Marshal(frame)
		if err != nil {
			panic(err)
		}
		wire.WriteString("data: ")
		wire.Write(data)
		wire.WriteString("\n\n")
	}
	wire.WriteString("data: [DONE]\n\n")
	return wire.Bytes()
}

// feedLargeChatWire uses the native stream relay's fixed 64 KiB read size so a
// single 7 MiB event is assembled from many real reads, never one whole frame.
func feedLargeChatWire(t *testing.T, wire []byte, target ID) []Event {
	t.Helper()
	decoder, err := NewDecoderForTarget(OpenAIChat, target)
	if err != nil {
		t.Fatalf("new decoder: %v", err)
	}
	var events []Event
	for start := 0; start < len(wire); {
		end := start + 64*1024
		if end > len(wire) {
			end = len(wire)
		}
		frames, err := decoder.Feed(wire[start:end])
		if err != nil {
			t.Fatalf("feed at %d: %v", start, err)
		}
		for _, frame := range frames {
			events = append(events, frame.Events...)
		}
		start = end
	}
	frames, err := decoder.Close()
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	for _, frame := range frames {
		events = append(events, frame.Events...)
	}
	return events
}

func encodeConvertedEvents(t *testing.T, target ID, events []Event) []byte {
	t.Helper()
	encoder, err := NewEncoderForTarget(OpenAIChat, target)
	if err != nil {
		t.Fatalf("new encoder: %v", err)
	}
	var out []byte
	for _, event := range events {
		encoded, err := encoder.Encode(event)
		if err != nil {
			t.Fatalf("encode event %d: %v", event.Kind, err)
		}
		out = append(out, encoded...)
	}
	tail, err := encoder.End()
	if err != nil {
		t.Fatalf("end encoder: %v", err)
	}
	return append(out, tail...)
}

func largeSSEJSON(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var values []map[string]any
	for _, block := range bytes.Split(data, []byte("\n\n")) {
		for _, line := range bytes.Split(block, []byte("\n")) {
			payload, ok := bytes.CutPrefix(line, []byte("data: "))
			if !ok {
				continue
			}
			var value map[string]any
			if err := json.Unmarshal(payload, &value); err != nil {
				t.Fatalf("downstream event is not JSON: %v", err)
			}
			values = append(values, value)
		}
	}
	return values
}

func TestLargeChatOutputImageFitsSSEBoundsForBothTargets(t *testing.T) {
	payload := largePNGBase64(5 << 20)
	wire := largeChatImageWire(payload)

	for _, target := range []ID{OpenAIResponses, AnthropicMessages} {
		t.Run(string(target), func(t *testing.T) {
			events := feedLargeChatWire(t, wire, target)
			var image *Event
			for index := range events {
				if events[index].Kind == EventImage {
					image = &events[index]
					break
				}
			}
			if image == nil {
				t.Fatal("decoded stream lost the 5 MiB output image")
			}
			if image.ImageData != payload || image.ImageMediaType != "image/png" {
				t.Fatalf("decoded image = %d bytes of %q, want the exact bare payload", len(image.ImageData), image.ImageMediaType)
			}

			out := encodeConvertedEvents(t, target, events)
			switch target {
			case OpenAIResponses:
				found := false
				for _, event := range largeSSEJSON(t, out) {
					item, _ := event["item"].(map[string]any)
					if event["type"] != "response.output_item.done" || item["type"] != "image_generation_call" {
						continue
					}
					found = true
					result, _ := item["result"].(string)
					if result != payload {
						t.Fatalf("Responses result = %d bytes, want the exact %d-byte bare payload", len(result), len(payload))
					}
					if strings.HasPrefix(result, "data:") {
						t.Fatal("Responses image result kept the data-URL prefix")
					}
				}
				if !found {
					t.Fatal("Responses stream has no completed image_generation_call")
				}
				if !bytes.Contains(out, []byte(payload)) {
					t.Fatal("Responses stream did not carry the 5 MiB image bytes")
				}
				if bytes.Contains(out, []byte("data:image/png;base64,")) {
					t.Fatal("Responses stream leaked the source data URL")
				}
			case AnthropicMessages:
				if !bytes.Contains(out, []byte(largeOutputImageNotice)) {
					t.Fatal("Messages stream is missing the fixed image notice")
				}
				if bytes.Contains(out, []byte(payload)) || bytes.Contains(out, []byte("data:image/png;base64,")) {
					t.Fatal("Messages stream leaked the image payload or source URL")
				}
			}
		})
	}
}

func TestLargeSSEOverBoundLineIsRefusedWithoutPartialFrame(t *testing.T) {
	decoder, err := NewDecoderForTarget(OpenAIChat, OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	prefix := []byte("data: {\"id\":\"chat-large-image\",\"object\":\"chat.completion.chunk\"," +
		"\"created\":1,\"model\":\"wire-model\",\"choices\":[{\"index\":0," +
		"\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
	oversized := []byte("data: " + strings.Repeat("x", maxCrossStreamFrameBytes) + "\n\n")
	wire := append(prefix, oversized...)

	frames, feedErr := decoder.Feed(wire)
	var protocolErr *Error
	if !errors.As(feedErr, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
		t.Fatalf("oversized line error = %v, want %s", feedErr, CodeFrameTooLarge)
	}
	if len(frames) != 1 {
		t.Fatalf("valid prefix frames = %d, want the one frame before the refusal", len(frames))
	}
	for _, frame := range frames {
		for _, event := range frame.Events {
			if event.Kind == EventImage {
				t.Fatal("oversized line dispatched a partial image event")
			}
		}
	}
}

func TestLargeSSECumulativeEventOverBoundIsRefusedWithoutPartialFrame(t *testing.T) {
	line := strings.Repeat("x", maxCrossStreamFrameBytes/2)
	wire := []byte("data: " + line + "\ndata: " + line + "\n\n")
	if lineBytes := len(line) + len("data: ") + 1; lineBytes > maxCrossStreamFrameBytes {
		t.Fatalf("each line must stay under the frame bound to isolate the cumulative case")
	}
	if 2*(len(line)+len("data: ")+1) <= maxCrossStreamFrameBytes {
		t.Fatal("the event must exceed the frame bound only after both lines accumulate")
	}

	decoder, err := NewDecoderForTarget(OpenAIChat, OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	frames, feedErr := decoder.Feed(wire)
	var protocolErr *Error
	if !errors.As(feedErr, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
		t.Fatalf("cumulative event error = %v, want %s", feedErr, CodeFrameTooLarge)
	}
	if len(frames) != 0 {
		t.Fatalf("cumulative over-bound event dispatched %d partial frames", len(frames))
	}
}

func TestOutputImageOverFrameBoundIsRefusedOnEncode(t *testing.T) {
	encoder, err := NewEncoderForTarget(OpenAIChat, OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Encode(Event{Kind: EventStart, Model: "wire-model"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	_, err = encoder.Encode(Event{
		Kind:           EventImage,
		ImageData:      strings.Repeat("A", maxCrossStreamFrameBytes),
		ImageMediaType: "image/png",
	})
	var protocolErr *Error
	if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
		t.Fatalf("oversized output image error = %v, want %s", err, CodeFrameTooLarge)
	}
}

// The 16 MiB image-route override must not leak into ordinary constructors or
// unrelated raw paths. This pins the old 1 MiB bound for Chat JSON, Ollama
// NDJSON, Gemini native parts, and the default Responses encoder.
func TestDefaultFrameBoundStaysOneMiBForUnrelatedPaths(t *testing.T) {
	text := strings.Repeat("x", 2<<20)
	chatWire := func() []byte {
		var wire bytes.Buffer
		for _, frame := range []map[string]any{
			largeChatChunk(map[string]any{"role": "assistant"}, nil),
			largeChatChunk(map[string]any{"content": text}, nil),
			largeChatChunk(map[string]any{}, "stop"),
		} {
			data, err := json.Marshal(frame)
			if err != nil {
				t.Fatal(err)
			}
			wire.WriteString("data: ")
			wire.Write(data)
			wire.WriteString("\n\n")
		}
		wire.WriteString("data: [DONE]\n\n")
		return wire.Bytes()
	}

	t.Run("default Chat decoder", func(t *testing.T) {
		decoder, err := NewDecoder(OpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		_, err = decoder.Feed(chatWire())
		var protocolErr *Error
		if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
			t.Fatalf("default Chat frame error = %v, want %s", err, CodeFrameTooLarge)
		}
	})

	for _, target := range []ID{OpenAIResponses, AnthropicMessages} {
		t.Run("image route "+string(target), func(t *testing.T) {
			decoder, err := NewDecoderForTarget(OpenAIChat, target)
			if err != nil {
				t.Fatal(err)
			}
			wire := chatWire()
			var events []Event
			for start := 0; start < len(wire); {
				end := start + 64*1024
				if end > len(wire) {
					end = len(wire)
				}
				frames, err := decoder.Feed(wire[start:end])
				if err != nil {
					t.Fatalf("feed at %d: %v", start, err)
				}
				for _, frame := range frames {
					events = append(events, frame.Events...)
				}
				start = end
			}
			found := false
			for _, event := range events {
				if event.Kind == EventText && event.Text == text {
					found = true
				}
			}
			if !found {
				t.Fatal("image route lost the 2 MiB Chat text chunk")
			}
		})
	}

	t.Run("Ollama NDJSON", func(t *testing.T) {
		line := []byte(strings.Repeat("x", 2<<20) + "\n")
		defaultDecoder, err := NewDecoder(Ollama)
		if err != nil {
			t.Fatal(err)
		}
		unrelatedDecoder, err := NewDecoderForTarget(Ollama, OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		for name, decoder := range map[string]*Decoder{
			"default":         defaultDecoder,
			"unrelated route": unrelatedDecoder,
		} {
			_, err := decoder.Feed(line)
			var protocolErr *Error
			if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
				t.Fatalf("%s NDJSON frame error = %v, want %s", name, err, CodeFrameTooLarge)
			}
		}
	})

	t.Run("Gemini native part", func(t *testing.T) {
		encoder, err := NewEncoderForTarget(OpenAIChat, Gemini)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventStart, Model: "wire-model"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		_, err = encoder.Encode(Event{Kind: EventText, Text: text})
		var protocolErr *Error
		if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
			t.Fatalf("Gemini output error = %v, want %s", err, CodeFrameTooLarge)
		}
	})

	t.Run("Ollama NDJSON output", func(t *testing.T) {
		encoder, err := NewEncoderForTarget(OpenAIChat, Ollama)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventStart, Model: "wire-model"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		_, err = encoder.Encode(Event{Kind: EventText, Text: text})
		var protocolErr *Error
		if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
			t.Fatalf("Ollama output error = %v, want %s", err, CodeFrameTooLarge)
		}
	})

	t.Run("default Responses encoder", func(t *testing.T) {
		encoder, err := NewEncoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventStart, Model: "wire-model"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		_, err = encoder.Encode(Event{
			Kind:           EventImage,
			ImageData:      strings.Repeat("A", 2<<20),
			ImageMediaType: "image/png",
		})
		var protocolErr *Error
		if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge {
			t.Fatalf("default Responses image error = %v, want %s", err, CodeFrameTooLarge)
		}
	})
}
