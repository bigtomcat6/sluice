package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// A 5 MiB output image is about 7 MiB of base64 in one SSE data line. This
// end-to-end gateway regression feeds the raw Chat stream through the real
// 64 KiB transfer reader and proves both image-capable targets finish without a
// frame refusal: Responses carries the exact bare payload and Messages carries
// only the fixed notice.

type largeImageReadCloser struct {
	reader  io.Reader
	reads   int
	largest int
}

func (r *largeImageReadCloser) Read(p []byte) (int, error) {
	r.reads++
	if len(p) > r.largest {
		r.largest = len(p)
	}
	return r.reader.Read(p)
}

func (r *largeImageReadCloser) Close() error { return nil }

func largeOutputImagePNG() string {
	raw := make([]byte, 5<<20)
	copy(raw, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	return base64.StdEncoding.EncodeToString(raw)
}

func largeOutputChatChunk(delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"id": "chat-large-image", "object": "chat.completion.chunk",
		"created": 1, "model": "wire-model",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func largeImageChatSSE(payload string) []byte {
	frames := []map[string]any{
		largeOutputChatChunk(map[string]any{"role": "assistant"}, nil),
		largeOutputChatChunk(map[string]any{"images": []any{map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:image/png;base64," + payload},
		}}}, nil),
		largeOutputChatChunk(map[string]any{}, "stop"),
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

func largeImageRelayOptions(target protocol.ID) RelayOptions {
	options := relayOpts("", testRequestID, true)
	options.ClientProtocol = target
	options.UpstreamProtocol = protocol.OpenAIChat
	return options
}

func TestLargeChatOutputImageStreamsThroughGateway(t *testing.T) {
	const downstreamEventBound = 16 << 20
	payload := largeOutputImagePNG()
	wire := largeImageChatSSE(payload)

	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		t.Run(string(target), func(t *testing.T) {
			body := &largeImageReadCloser{reader: bytes.NewReader(wire)}
			resp := &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
				Body:       body,
			}
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, resp, largeImageRelayOptions(target))
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("relay failed: terminal=%s code=%q err=%v", result.TerminalState, result.ErrorCode, err)
			}
			if !result.BusinessSuccess {
				t.Fatal("validated 5 MiB output image was not business success")
			}
			if body.reads < 2 || body.largest > StreamCopyBufferBytes {
				t.Fatalf("gateway reads = %d, largest request = %d; want multi-read at the fixed %d-byte buffer",
					body.reads, body.largest, StreamCopyBufferBytes)
			}

			out := rec.Body.Bytes()
			switch target {
			case protocol.OpenAIResponses:
				if !bytes.Contains(out, []byte(payload)) {
					t.Fatal("Responses body did not forward the 5 MiB image payload")
				}
				found := false
				for _, event := range outputLargeSSEEvents(t, out, downstreamEventBound) {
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
				if bytes.Contains(out, []byte("data:image/png;base64,")) {
					t.Fatal("Responses body leaked the source data URL")
				}
			case protocol.AnthropicMessages:
				if !bytes.Contains(out, []byte("An image was generated, but this interface cannot return it.")) {
					t.Fatal("Messages body is missing the fixed image notice")
				}
				if bytes.Contains(out, []byte(payload)) || bytes.Contains(out, []byte("data:image/png;base64,")) {
					t.Fatal("Messages body leaked the image payload or source URL")
				}
			}
		})
	}
}

func outputLargeSSEEvents(t *testing.T, data []byte, bound int) []map[string]any {
	t.Helper()
	events, err := ParseSSE(bytes.NewReader(data), bound)
	if err != nil {
		t.Fatalf("parse downstream: %v", err)
	}
	var values []map[string]any
	for _, event := range events {
		if len(event.Data) == 0 || event.Data[0] != '{' {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal(event.Data, &value); err != nil {
			t.Fatalf("downstream event is not JSON: %v", err)
		}
		values = append(values, value)
	}
	return values
}
