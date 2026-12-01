package protocol

// Final whole-branch review F1: every signed part/event is either preserved by
// its exact same protocol origin or refused. No target encoder may strip an
// ordinary Gemini thoughtSignature (text or tool call), and a native signed
// event stream must not end with a fabricated success terminal.

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestFinalSignedGeminiPartsCrossProtocolRejected(t *testing.T) {
	const (
		text = `{"candidates":[{"content":{"role":"model","parts":[{"text":"SIGNED_TEXT","thoughtSignature":"SIGNED_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
		tool = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_signed","name":"lookup","args":{"q":"x"}},"thoughtSignature":"SIGNED_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
	)
	for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Ollama} {
		for name, body := range map[string]string{"text": text, "tool": tool} {
			t.Run(string(target)+"/"+name, func(t *testing.T) {
				if _, err := ConvertResponse(Gemini, target, []byte(body), ResponseOptions{Strict: true}); err == nil {
					t.Fatalf("signed Gemini %s crossed into %s", name, target)
				}
			})
		}
	}
}

func TestFinalSignedGeminiPartsSameProtocolPreserved(t *testing.T) {
	const body = `{"candidates":[{"content":{"role":"model","parts":[{"text":"SIGNED_TEXT","thoughtSignature":"SIGNED_SIG"},{"functionCall":{"id":"call_signed","name":"lookup","args":{"q":"x"}},"thoughtSignature":"TOOL_SIG"},{"text":"","thoughtSignature":"ONLY_SIG"}]},"finishReason":"STOP","index":0}],"modelVersion":"wire-large"}`
	resp, _, err := DecodeResponse(Gemini, []byte(body), ResponseOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := EncodeResponse(Gemini, resp, ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("same-protocol signed Gemini output was refused: %v", err)
	}
	for _, signature := range []string{"SIGNED_SIG", "TOOL_SIG", "ONLY_SIG"} {
		if !bytes.Contains(out, []byte(signature)) {
			t.Fatalf("same-protocol signature %s was stripped: %s", signature, out)
		}
	}
}

func TestFinalSignedAnthropicStreamToChatRejected(t *testing.T) {
	e, err := NewEncoder(OpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventStart, Model: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventThinking, ItemIndex: 0, Text: "signed thought"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventSignature, ItemIndex: 0, Signature: "SIGNED_SIG", Origin: AnthropicMessages}); err == nil {
		t.Fatal("signed thinking event crossed into Chat")
	}
	if out, err := e.End(); err == nil && bytes.Contains(out, []byte("[DONE]")) {
		t.Fatalf("signed event still fabricated a Chat success terminal: %s", out)
	}
}

func TestFinalSignedForeignPartsRejected(t *testing.T) {
	for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Ollama} {
		signedText := Response{Parts: []Part{{Kind: PartText, Text: "x", Signature: "SIG", Origin: Gemini}}, Finish: FinishStop}
		if _, _, err := EncodeResponse(target, &signedText, ResponseOptions{Strict: true}); err == nil {
			t.Fatalf("signed text crossed into %s", target)
		}
		signedCall := Response{Parts: []Part{{Kind: PartToolCall, ID: "call_1", Name: "f", Args: json.RawMessage(`{"x":1}`), Signature: "SIG", Origin: Gemini}}, Finish: FinishToolCalls}
		if _, _, err := EncodeResponse(target, &signedCall, ResponseOptions{Strict: true}); err == nil {
			t.Fatalf("signed tool call crossed into %s", target)
		}
	}
	if _, _, err := EncodeResponse(Gemini, &Response{Parts: []Part{{Kind: PartText, Text: "x", Signature: "SIG", Origin: AnthropicMessages}}, Finish: FinishStop}, ResponseOptions{Strict: true}); err == nil {
		t.Fatal("foreign signed text crossed into Gemini")
	}
	if _, _, err := EncodeResponse(Gemini, &Response{Parts: []Part{{Kind: PartToolCall, ID: "call_1", Name: "f", Args: json.RawMessage(`{}`), Signature: "SIG", Origin: AnthropicMessages}}, Finish: FinishToolCalls}, ResponseOptions{Strict: true}); err == nil {
		t.Fatal("foreign signed tool call crossed into Gemini")
	}
}

func TestFinalSignedGeminiRequestPartsCrossProtocolRejected(t *testing.T) {
	for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Ollama} {
		for name, body := range map[string]string{
			"text": `{"contents":[{"role":"user","parts":[{"text":"Q"}]},{"role":"model","parts":[{"text":"A","thoughtSignature":"SIG"}]}]}`,
			"tool": `{"contents":[{"role":"user","parts":[{"text":"Q"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"f","args":{}},"thoughtSignature":"SIG"}]}]}`,
		} {
			t.Run(string(target)+"/"+name, func(t *testing.T) {
				if _, err := ConvertRequest(Gemini, target, []byte(body), RequestOptions{Strict: true, DefaultMaxTokens: 64}); err == nil {
					t.Fatalf("signed Gemini request %s crossed into %s", name, target)
				}
			})
		}
	}
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"Q"}]},{"role":"model","parts":[{"text":"A","thoughtSignature":"SIG"},{"functionCall":{"id":"call_1","name":"f","args":{}},"thoughtSignature":"TOOL_SIG"}]}]}`)
	out, _, err := EncodeRequest(Gemini, mustDecodeGeminiRequest(t, body), RequestOptions{})
	if err != nil {
		t.Fatalf("same-protocol signed Gemini request was refused: %v", err)
	}
	if !bytes.Contains(out, []byte("SIG")) || !bytes.Contains(out, []byte("TOOL_SIG")) {
		t.Fatalf("same-protocol request signatures were stripped: %s", out)
	}
}

func mustDecodeGeminiRequest(t *testing.T, body []byte) *Request {
	t.Helper()
	req, _, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"})
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestFinalSignedSystemAndNestedContentRejected(t *testing.T) {
	req := &Request{
		Model:  "m",
		System: []Part{{Kind: PartText, Text: "system", Signature: "SIG", Origin: Gemini}},
		Messages: []Message{{Role: RoleUser, Parts: []Part{{
			Kind: PartToolResult, CallID: "call_1", Name: "f",
			Content: []Part{{Kind: PartText, Text: "nested", Signature: "SIG", Origin: Gemini}},
		}}}},
	}
	for _, target := range []ID{Gemini, OpenAIChat, AnthropicMessages, OpenAIResponses, Ollama} {
		if _, _, err := EncodeRequest(target, req, RequestOptions{DefaultMaxTokens: 64}); err == nil {
			t.Fatalf("signed system content crossed into %s", target)
		}
	}
	req.System = nil
	for _, target := range []ID{Gemini, OpenAIChat, AnthropicMessages, OpenAIResponses, Ollama} {
		if _, _, err := EncodeRequest(target, req, RequestOptions{DefaultMaxTokens: 64}); err == nil {
			t.Fatalf("signed nested tool content crossed into %s", target)
		}
	}
}

func TestFinalSignedSameProtocolThinkingPreserved(t *testing.T) {
	resp := Response{Parts: []Part{{Kind: PartThinking, Text: "TH", Signature: "SIG", Origin: AnthropicMessages}, {Kind: PartText, Text: "Hi"}}, Finish: FinishStop}
	if _, _, err := EncodeResponse(AnthropicMessages, &resp, ResponseOptions{Strict: true}); err != nil {
		t.Fatalf("same-protocol signed thinking was refused: %v", err)
	}
	empty := Response{Parts: []Part{{Kind: PartThinking, Text: "TH", Origin: AnthropicMessages}, {Kind: PartText, Text: "Hi"}}, Finish: FinishStop}
	out, _, err := EncodeResponse(AnthropicMessages, &empty, ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("empty-signature same-protocol thinking was refused: %v", err)
	}
	if !bytes.Contains(out, []byte(`"signature":""`)) {
		t.Fatalf("empty same-protocol signature part was not preserved: %s", out)
	}
}
