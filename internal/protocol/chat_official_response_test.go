package protocol

import (
	"strings"
	"testing"
)

// TestChatResponseOfficialAnnotationsAndObfuscation pins the Task VI Chat
// response tolerance: empty or null annotations carry no citations, and the
// official stream's top-level obfuscation is bookkeeping rather than content.
func TestChatResponseOfficialAnnotations(t *testing.T) {
	for _, annotations := range []string{`[]`, `null`} {
		body := `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"hi","annotations":` + annotations + `}]},"finish_reason":"stop"}]}`
		resp, _, err := DecodeResponse(OpenAIChat, []byte(body), ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("annotations %s: %v", annotations, err)
		}
		if len(resp.Parts) != 1 || resp.Parts[0].Text != "hi" {
			t.Fatalf("annotations %s parts = %+v", annotations, resp.Parts)
		}
	}

	body := `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"hi","annotations":[{"type":"url_citation"}]}]},"finish_reason":"stop"}]}`
	if _, _, err := DecodeResponse(OpenAIChat, []byte(body), ResponseOptions{Strict: true}); err == nil {
		t.Fatal("non-empty annotations were accepted")
	}
}

// TestChatResponseMessageAnnotations pins the message-level shape: an empty or
// null list carries no citations, while a non-empty or malformed list still
// cannot be converted. This is separate from a content part's annotations.
func TestChatResponseMessageAnnotations(t *testing.T) {
	for _, annotations := range []string{`[]`, `null`} {
		body := `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi","annotations":` + annotations + `},"finish_reason":"stop"}]}`
		resp, _, err := DecodeResponse(OpenAIChat, []byte(body), ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("message annotations %s: %v", annotations, err)
		}
		if len(resp.Parts) != 1 || resp.Parts[0].Text != "hi" {
			t.Fatalf("message annotations %s parts = %+v", annotations, resp.Parts)
		}
	}

	for _, annotations := range []string{`[{"type":"url_citation"}]`, `"not-an-array"`} {
		body := `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi","annotations":` + annotations + `},"finish_reason":"stop"}]}`
		if _, _, err := DecodeResponse(OpenAIChat, []byte(body), ResponseOptions{Strict: true}); err == nil {
			t.Fatalf("message annotations %s were accepted", annotations)
		}
	}
}

func TestChatStreamTopObfuscation(t *testing.T) {
	wire := "" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"obfuscation\":\"opaque\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	out, err := convertStream(OpenAIChat, OpenAIChat, []byte(wire), 0)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !strings.Contains(string(out), `"content":"hi"`) || !strings.Contains(string(out), `"finish_reason":"stop"`) {
		t.Fatalf("output = %s", out)
	}
}
