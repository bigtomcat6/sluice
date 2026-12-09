package protocol

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// TestResponsesCustomToolShapes pins CX1's Responses-to-Chat rule at the Go
// admission boundary: top-level, additional_tools and namespace custom
// declarations become function tools with the fixed input schema, and history
// custom calls replay as the Chat function envelope. Messages keeps refusing
// the source.
func TestResponsesCustomToolShapes(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`{"model":"m1","input":"Synthetic question.","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"text"}}]}`),
		[]byte(`{"model":"m1","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/"}}]},{"role":"user","content":"Synthetic question."}]}`),
	} {
		req, losses, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("custom shape refused: %v", err)
		}
		if len(req.Tools) != 1 || req.Tools[0].Name != "synthetic_custom" || !req.Tools[0].Custom {
			t.Fatalf("custom tools = %+v", req.Tools)
		}
		if !bytes.Equal(req.Tools[0].Parameters, customToolSchema) {
			t.Fatalf("custom schema = %s", req.Tools[0].Parameters)
		}
		if !containsLoss(losses, LossHintField) {
			t.Fatalf("custom format loss = %v", losses)
		}
		chat, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
		if err != nil {
			t.Fatalf("Chat target refused custom tool: %v", err)
		}
		if !bytes.Contains(chat.Body, []byte(`"type":"function"`)) ||
			!bytes.Contains(chat.Body, []byte(`"name":"synthetic_custom"`)) ||
			!bytes.Contains(chat.Body, []byte(`"required":["input"]`)) {
			t.Fatalf("custom -> Chat = %s", chat.Body)
		}
		if _, err := ConvertRequest(OpenAIResponses, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
			t.Fatal("Messages target accepted a Responses custom tool")
		}
	}

	round := []byte(`{"model":"m1","input":[
		{"role":"user","content":"Synthetic question."},
		{"type":"custom_tool_call","call_id":"call_custom","namespace":"synthetic_ns","name":"synthetic_custom","input":"line one\n\"quoted\" text"},
		{"type":"custom_tool_call_output","call_id":"call_custom","output":"tool result"},
		{"role":"user","content":"Synthetic follow-up."}
	],"tools":[{"type":"namespace","name":"synthetic_ns","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool."}]}]}`)
	converted, err := ConvertRequest(OpenAIResponses, OpenAIChat, round, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("custom round: %v", err)
	}
	var decoded struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(converted.Body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 4 ||
		decoded.Messages[1].ToolCalls[0].Function.Name != "synthetic_ns__synthetic_custom" ||
		decoded.Messages[1].ToolCalls[0].Function.Arguments != "{\"input\":\"line one\\n\\\"quoted\\\" text\"}" ||
		decoded.Messages[2].Role != "tool" || decoded.Messages[2].ToolCallID != "call_custom" ||
		decoded.Messages[2].Content != "tool result" ||
		decoded.Messages[3].Content != "Synthetic follow-up." {
		t.Fatalf("custom round messages = %+v", decoded.Messages)
	}
}

func TestResponsesCustomToolShapeUnknownSiblingsAreStripped(t *testing.T) {
	body := []byte(`{"model":"m1","input":[` +
		`{"role":"user","content":"Synthetic question."},` +
		`{"type":"custom_tool_call","call_id":"call_custom","name":"synthetic_custom","input":"free form","private":"x"},` +
		`{"type":"custom_tool_call_output","call_id":"call_custom","output":"tool result","private":"x"}],` +
		`"tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/","private":"x"},"private":"x"}]}`)
	req, _, paths, err := DecodeRequestDetailed(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("custom shape with unknown siblings refused: %v", err)
	}
	want := []string{"/input/1/private", "/input/2/private", "/tools/0/format/private", "/tools/0/private"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("custom unknown paths = %v, want %v", paths, want)
	}
	if len(req.Tools) != 1 || !req.Tools[0].Custom || len(req.Messages) != 3 {
		t.Fatalf("custom shape = tools=%+v messages=%+v", req.Tools, req.Messages)
	}
	converted, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("custom shape conversion: %v", err)
	}
	if bytes.Contains(converted.Body, []byte(`"private"`)) {
		t.Fatalf("custom unknown sibling survived conversion: %s", converted.Body)
	}
}

func TestResponsesCustomResultCannotReplayAnOrdinaryCallToMessages(t *testing.T) {
	body := []byte(`{"model":"m1","input":[{"role":"user","content":"q"},
		{"type":"function_call","call_id":"call_1","name":"tool_1","arguments":"{}"},
		{"type":"custom_tool_call_output","call_id":"call_1","output":"x"}]}`)
	if _, err := ConvertRequest(OpenAIResponses, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
		t.Fatal("Messages accepted a custom result for an ordinary function call")
	}
}
