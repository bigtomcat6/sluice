package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// A valid unsupported image format becomes the fixed notice; malformed base64,
// an empty payload, and a malformed HTTP(S) reference keep the strict fallback.
func TestChatImageSourceNoticeRequiresValidSource(t *testing.T) {
	const avifPayload = "AVIF"
	for _, tc := range []struct {
		name   string
		source string
		want   bool
	}{
		{"valid avif", "data:image/avif;base64," + avifPayload, true},
		{"parameters outside image URL grammar", "data:image/avif;charset=utf-8;base64," + avifPayload, false},
		{"malformed avif parameter", "data:image/avif;garbage;base64,AAAA", false},
		{"malformed avif payload", "data:image/avif;base64,@@@@", false},
		{"empty avif payload", "data:image/avif;base64,", false},
		{"noncanonical padding", "data:image/avif;base64,AB==", false},
		{"nonimage data url", "data:text/plain;base64,AAAA", false},
		{"supported png is not a notice candidate", "data:image/png;base64,AAAA", false},
		{"valid http", "http://images.example.test/a.png", true},
		{"valid https", "https://images.example.test/a.png", true},
		{"valid scoped IPv6", "http://[fe80::1%25en%30]:8080/a.png", true},
		{"malformed authority escape", "http://%zz/a.png", false},
		{"escaped authority separator", "https://images%2Fexample.test/a.png", false},
		{"invalid authority byte", "https://images|example.test/a.png", false},
		{"empty http", "http://", false},
		{"empty authority", "http:///a.png", false},
		{"userinfo", "http://user@images.example.test/a.png", false},
		{"fragment", "http://images.example.test/a.png#frag", false},
		{"other scheme", "ftp://images.example.test/a.png", false},
		{"relative", "/a.png", false},
		{"control character", "http://images.example.test/a\n.png", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chatImageSourceNotice(tc.source); got != tc.want {
				t.Fatalf("chatImageSourceNotice(%q) = %v, want %v", tc.source, got, tc.want)
			}
		})
	}
}

func TestChatStreamImageNoticeRequiresValidSource(t *testing.T) {
	const avifPayload = "AVIF"
	for _, tc := range []struct {
		name   string
		source string
		notice bool
	}{
		{"valid avif", "data:image/avif;base64," + avifPayload, true},
		{"valid http", "http://images.example.test/a.png", true},
		{"malformed avif", "data:image/avif;base64,@@@@", false},
		{"malformed avif parameter", "data:image/avif;garbage;base64,AAAA", false},
		{"empty avif", "data:image/avif;base64,", false},
		{"malformed png", "data:image/png;base64,@@@@", false},
		{"empty http", "http://", false},
		{"empty authority", "http:///a.png", false},
		{"malformed authority escape", "https://%zz/a.png", false},
		{"userinfo", "http://user@images.example.test/a.png", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoder, err := NewDecoderForTarget(OpenAIChat, OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			frames, err := decoder.Feed(chatNoticeStream(tc.source))
			images := 0
			for _, frame := range frames {
				for _, event := range frame.Events {
					if event.Kind != EventImage {
						continue
					}
					images++
					if event.ImageData != "" || event.ImageURL != "" || event.ImageMediaType != "" {
						t.Fatalf("notice image carried a source: %+v", event)
					}
				}
			}
			if tc.notice {
				if err != nil {
					t.Fatalf("valid notice source failed: %v", err)
				}
				if images != 1 {
					t.Fatalf("image events = %d, want 1", images)
				}
				return
			}
			if err == nil {
				t.Fatalf("malformed source %q became the notice", tc.source)
			}
			if images != 0 {
				t.Fatalf("malformed source supplied %d image events", images)
			}
			if strings.Contains(err.Error(), tc.source) || strings.Contains(err.Error(), "images.example.test") {
				t.Fatalf("malformed source leaked: %v", err)
			}
		})
	}
}

func chatNoticeStream(source string) []byte {
	frames := []map[string]any{
		{
			"id": "chat-notice", "object": "chat.completion.chunk", "created": 1, "model": "wire-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}},
		},
		{
			"id": "chat-notice", "object": "chat.completion.chunk", "created": 1, "model": "wire-model",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"images": []any{map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": source},
				}}},
				"finish_reason": nil,
			}},
		},
		{
			"id": "chat-notice", "object": "chat.completion.chunk", "created": 1, "model": "wire-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		},
	}
	var wire bytes.Buffer
	for _, frame := range frames {
		encoded, err := json.Marshal(frame)
		if err != nil {
			panic(err)
		}
		wire.WriteString("data: ")
		wire.Write(encoded)
		wire.WriteString("\n\n")
	}
	wire.WriteString("data: [DONE]\n\n")
	return wire.Bytes()
}
