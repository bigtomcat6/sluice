package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestChatWebSearchOptionsRefusal pins the one Chat request option that
// enables a server tool loop. It is a named semantic refusal, not an anonymous
// unknown extension.
func TestChatWebSearchOptionsRefusal(t *testing.T) {
	_, _, err := DecodeRequest(OpenAIChat, []byte(`{"model":"m1","messages":[{"role":"user","content":"Synthetic question."}],"web_search_options":{}}`), RequestOptions{Strict: true})
	conversion, ok := err.(*Error)
	if !ok || conversion.Code != CodeUnsupported || !conversion.UnsupportedField {
		t.Fatalf("error = %v", err)
	}
	if conversion.Field != "web_search_options" || !strings.Contains(conversion.Detail, "semantic tool") {
		t.Fatalf("refusal = field %q detail %q", conversion.Field, conversion.Detail)
	}
}

// TestMessagesNestedToolResultCacheControl pins the nested tool-result text
// marker that the preflight decoder must accept and count as a cache loss. The
// same-wire result text stays exactly as the client wrote it.
func TestMessagesNestedToolResultCacheControl(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":64,"messages":[` +
		`{"role":"user","content":"Use the synthetic tool."},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_wire_1","name":"lookup","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_wire_1","content":[` +
		`{"type":"text","text":"Synthetic result.","cache_control":{"type":"ephemeral"}}]}]}]}`)
	req, losses, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("nested cache marker refused: %v", err)
	}
	if !containsLoss(losses, LossCacheControl) {
		t.Fatalf("nested cache loss = %v", losses)
	}
	if len(req.Messages) != 3 || len(req.Messages[2].Parts[0].Content) != 1 ||
		req.Messages[2].Parts[0].Content[0].Text != "Synthetic result." {
		t.Fatalf("nested result text changed: %+v", req.Messages)
	}

	same, sameErr := ConvertRequest(AnthropicMessages, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if sameErr != nil {
		t.Fatalf("same-wire nested marker: %v", sameErr)
	}
	if !bytes.Contains(same.Body, []byte(`"Synthetic result."`)) || bytes.Contains(same.Body, []byte("cache_control")) {
		t.Fatalf("same-wire nested result = %s", same.Body)
	}
	if !containsLoss(same.Lossy, LossCacheControl) {
		t.Fatalf("same-wire nested losses = %v", same.Lossy)
	}
}

// TestMessagesMidHistorySystemShape pins the client shape that keeps a system
// entry after a conversation turn. It must stay admitted, keep its position in
// the shared representation, and reach Chat and Responses in that position.
func TestMessagesMidHistorySystemShape(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":64,"messages":[` +
		`{"role":"user","content":"Synthetic question."},` +
		`{"role":"assistant","content":"Synthetic answer."},` +
		`{"role":"system","content":"Synthetic reminder."}]}`)
	req, losses, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("mid-history system refused: %v", err)
	}
	if len(losses) != 0 {
		t.Fatalf("mid-history system losses = %v", losses)
	}
	if len(req.Messages) != 3 || req.Messages[2].Role != RoleSystem || textOf(req.Messages[2].Parts, "") != "Synthetic reminder." {
		t.Fatalf("mid-history system lost: %+v", req.Messages)
	}

	chat, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Chat target refused mid-history system: %v", err)
	}
	if len(chat.Lossy) != 0 {
		t.Fatalf("Chat target losses = %v", chat.Lossy)
	}
	var chatBody struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(chat.Body, &chatBody); err != nil {
		t.Fatal(err)
	}
	if len(chatBody.Messages) != 3 || chatBody.Messages[2].Role != "system" || !bytes.Contains(chatBody.Messages[2].Content, []byte("Synthetic reminder.")) {
		t.Fatalf("Chat system position changed: %s", chat.Body)
	}

	responses, err := ConvertRequest(AnthropicMessages, OpenAIResponses, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Responses target refused mid-history system: %v", err)
	}
	if len(responses.Lossy) != 0 {
		t.Fatalf("Responses target losses = %v", responses.Lossy)
	}
	if !bytes.Contains(responses.Body, []byte(`"role":"system"`)) || !bytes.Contains(responses.Body, []byte("Synthetic reminder.")) {
		t.Fatalf("Responses system position changed: %s", responses.Body)
	}
}

// TestMessagesPromptHintsAndStructuredOutput pins the accepted cache markers,
// client metadata and output_config.format. A target without the member drops
// the hint and records the fixed loss instead of refusing the request.
func TestMessagesPromptHintsAndStructuredOutput(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":64,` +
		`"metadata":{"user_id":"synthetic-user"},` +
		`"system":[{"type":"text","text":"Synthetic system.","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question.","cache_control":{"type":"ephemeral"}}]}],` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{}},"cache_control":{"type":"ephemeral"}}],` +
		`"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}`)
	req, losses, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("Messages hint shape refused: %v", err)
	}
	if !containsLoss(losses, LossCacheControl) || !containsLoss(losses, LossHintField) {
		t.Fatalf("hint losses = %v", losses)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != FormatJSONSchema ||
		!bytes.Contains(req.ResponseFormat.Schema, []byte(`"ok"`)) {
		t.Fatalf("structured output lost: %+v", req.ResponseFormat)
	}

	same, err := ConvertRequest(AnthropicMessages, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("same-wire Messages refused: %v", err)
	}
	if bytes.Contains(same.Body, []byte("cache_control")) || bytes.Contains(same.Body, []byte(`"metadata"`)) {
		t.Fatalf("dropped hint reached the target: %s", same.Body)
	}
	if !bytes.Contains(same.Body, []byte(`"output_config":{"format":{"type":"json_schema"`)) ||
		!bytes.Contains(same.Body, []byte(`"ok":{"type":"boolean"}`)) {
		t.Fatalf("same-wire structured output changed: %s", same.Body)
	}
	if !containsLoss(same.Lossy, LossCacheControl) || !containsLoss(same.Lossy, LossHintField) {
		t.Fatalf("same-wire losses = %v", same.Lossy)
	}

	chat, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Chat target refused structured output: %v", err)
	}
	if !bytes.Contains(chat.Body, []byte(`"json_schema"`)) ||
		!bytes.Contains(chat.Body, []byte(`"ok":{"type":"boolean"}`)) {
		t.Fatalf("Chat structured output map changed: %s", chat.Body)
	}
	if bytes.Contains(chat.Body, []byte("cache_control")) || bytes.Contains(chat.Body, []byte(`"metadata"`)) {
		t.Fatalf("dropped hint reached Chat: %s", chat.Body)
	}
	if !containsLoss(chat.Lossy, LossCacheControl) || !containsLoss(chat.Lossy, LossHintField) {
		t.Fatalf("Chat losses = %v", chat.Lossy)
	}

	responses, err := ConvertRequest(AnthropicMessages, OpenAIResponses, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Responses target refused structured output: %v", err)
	}
	if !bytes.Contains(responses.Body, []byte(`"text":{"format"`)) ||
		!bytes.Contains(responses.Body, []byte(`"ok":{"type":"boolean"}`)) {
		t.Fatalf("Responses structured output map changed: %s", responses.Body)
	}
}

// TestMessagesToolErrorIsStrippedAndCounted pins the failed tool result that
// the Chat wire cannot spell: the result text stays, the flag is dropped, and
// the fixed loss is recorded rather than refusing the history.
func TestMessagesToolErrorIsStrippedAndCounted(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":64,"messages":[` +
		`{"role":"user","content":"Use the synthetic tool."},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_wire_1","name":"lookup","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_wire_1","content":"not found","is_error":true}]}]}`)
	chat, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("failed tool result refused: %v", err)
	}
	if !containsLoss(chat.Lossy, LossToolError) {
		t.Fatalf("tool error loss = %v", chat.Lossy)
	}
	if bytes.Contains(chat.Body, []byte("is_error")) || !bytes.Contains(chat.Body, []byte("not found")) {
		t.Fatalf("failed tool result conversion = %s", chat.Body)
	}

	same, err := ConvertRequest(AnthropicMessages, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil || len(same.Lossy) != 0 || !bytes.Contains(same.Body, []byte(`"is_error":true`)) {
		t.Fatalf("same-wire failed result = %s losses=%v err=%v", same.Body, same.Lossy, err)
	}
}

// TestResponsesNamespaceAndCompactionShapes pins the Responses client shape
// that declares namespaced tools, replays a namespace-qualified call, and
// carries a sealed compaction item. Admission accepts it; the flat alias is
// deterministic and reversible for the target that has only one name slot.
func TestResponsesNamespaceAndCompactionShapes(t *testing.T) {
	body := []byte(`{"model":"m1","input":[` +
		`{"type":"compaction","encrypted_content":"synthetic-sealed-compaction"},` +
		`{"type":"message","role":"user","content":"Synthetic question."},` +
		`{"type":"function_call","call_id":"call_wire_1","namespace":"synthetic_ns","name":"lookup","arguments":"{}"}],` +
		`"tools":[{"type":"namespace","name":"synthetic_ns","description":"Synthetic namespace.","tools":[` +
		`{"type":"function","name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{}},"strict":false}]}],` +
		`"tool_choice":{"type":"function","namespace":"synthetic_ns","name":"lookup"},` +
		`"text":{"format":{"type":"json_schema","name":"synthetic_result","strict":true,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}`)
	req, losses, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("namespace/compaction shape refused: %v", err)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "synthetic_ns__lookup" {
		t.Fatalf("namespaced tools = %+v", req.Tools)
	}
	if req.ToolChoice == nil || req.ToolChoice.Name != "synthetic_ns__lookup" {
		t.Fatalf("namespaced tool choice = %+v", req.ToolChoice)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != FormatJSONSchema {
		t.Fatalf("flat text format = %+v", req.ResponseFormat)
	}
	if len(losses) != 0 {
		t.Fatalf("source decode losses = %v", losses)
	}

	chat, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Chat target refused namespaced request: %v", err)
	}
	if !bytes.Contains(chat.Body, []byte(`"name":"synthetic_ns__lookup"`)) {
		t.Fatalf("flat tool alias lost: %s", chat.Body)
	}
	if !containsLoss(chat.Lossy, LossCompaction) {
		t.Fatalf("foreign compaction loss = %v", chat.Lossy)
	}
	if containsLoss(chat.Lossy, LossThinkingSignature) {
		t.Fatalf("compaction was misclassified as sealed reasoning: %v", chat.Lossy)
	}
	if bytes.Contains(chat.Body, []byte("synthetic-sealed-compaction")) {
		t.Fatalf("foreign compaction ciphertext reached Chat: %s", chat.Body)
	}

	customBody := []byte(`{"model":"m1","input":"Synthetic question.","tools":[{"type":"namespace","name":"synthetic_ns","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/"}}]}]}`)
	customReq, customLosses, err := DecodeRequest(OpenAIResponses, customBody, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("namespace custom child refused: %v", err)
	}
	if len(customReq.Tools) != 1 || customReq.Tools[0].Name != "synthetic_ns__synthetic_custom" || !customReq.Tools[0].Custom {
		t.Fatalf("namespace custom tools = %+v", customReq.Tools)
	}
	if !containsLoss(customLosses, LossHintField) {
		t.Fatalf("custom format loss = %v", customLosses)
	}
	customChat, err := ConvertRequest(OpenAIResponses, OpenAIChat, customBody, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Chat target refused namespace custom tool: %v", err)
	}
	if !bytes.Contains(customChat.Body, []byte(`"name":"synthetic_ns__synthetic_custom"`)) ||
		!bytes.Contains(customChat.Body, []byte(`"input":{"type":"string"}`)) ||
		bytes.Contains(customChat.Body, []byte(`"format"`)) {
		t.Fatalf("namespace custom -> Chat = %s", customChat.Body)
	}
	if _, err := ConvertRequest(OpenAIResponses, AnthropicMessages, customBody, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
		t.Fatal("Messages target accepted a Responses custom tool")
	}

	emitted, err := ConvertRequest(OpenAIChat, OpenAIResponses,
		[]byte(`{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"response_format":{"type":"json_schema","json_schema":{"name":"synthetic_result","schema":{"type":"object"},"strict":true}}}`),
		RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("Chat schema -> Responses: %v", err)
	}
	if _, _, err := DecodeRequest(OpenAIResponses, emitted.Body, RequestOptions{Strict: true}); err != nil {
		t.Fatalf("Responses refused its own flat text.format: %v", err)
	}
}

// TestResponsesSpecificRefusals pins the two client shapes that stay refused
// with a named, stable category: server-state item references and server-side
// web search.
func TestResponsesSpecificRefusals(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
		text  string
	}{
		{
			name:  "item reference",
			body:  `{"model":"m1","input":[{"type":"item_reference","id":"synthetic-item"}]}`,
			field: "item_reference",
			text:  "item_reference",
		},
		{
			name:  "web search item",
			body:  `{"model":"m1","input":[{"type":"web_search_call","id":"synthetic-search"}]}`,
			field: "input",
			text:  "web search",
		},
		{
			name:  "web search tool",
			body:  `{"model":"m1","input":"Synthetic question.","tools":[{"type":"web_search"}]}`,
			field: "tools",
			text:  "web search",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeRequest(OpenAIResponses, []byte(tc.body), RequestOptions{Strict: true})
			conversion, ok := err.(*Error)
			if !ok || conversion.Code != CodeUnsupported || !conversion.UnsupportedField {
				t.Fatalf("error = %v", err)
			}
			if conversion.Field != tc.field || !strings.Contains(conversion.Detail, tc.text) {
				t.Fatalf("refusal = field %q detail %q", conversion.Field, conversion.Detail)
			}
		})
	}
}

// TestResponsesMidHistorySystemShape pins a system entry after a turn for the
// Responses wire and its exact re-encoding position.
func TestResponsesMidHistorySystemShape(t *testing.T) {
	body := []byte(`{"model":"m1","input":[` +
		`{"type":"message","role":"user","content":"Synthetic question."},` +
		`{"type":"message","role":"assistant","content":"Synthetic answer."},` +
		`{"type":"message","role":"system","content":"Synthetic reminder."}]}`)
	req, losses, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("mid-history system refused: %v", err)
	}
	if len(losses) != 0 || len(req.Messages) != 3 || req.Messages[2].Role != RoleSystem {
		t.Fatalf("mid-history system lost: %+v losses=%v", req.Messages, losses)
	}
	out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Contains(out, []byte(`"type":"message","role":"system"`)) || !bytes.Contains(out, []byte("Synthetic reminder.")) {
		t.Fatalf("system position changed: %s", out)
	}
}

func containsLoss(losses []string, want string) bool {
	for _, loss := range losses {
		if loss == want {
			return true
		}
	}
	return false
}

// TestResponsesCompactionOnlyIsHistory keeps an accepted compaction item from
// being mistaken for a new turn or losing the following user message.
func TestResponsesCompactionOnlyIsHistory(t *testing.T) {
	body := []byte(`{"model":"m1","input":[{"type":"compaction","id":"cmp_synthetic","encrypted_content":"synthetic-sealed-compaction"},{"type":"message","role":"user","content":"Synthetic question."}]}`)
	req, _, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != RoleAssistant || req.Messages[1].Role != RoleUser {
		t.Fatalf("compaction history = %+v", req.Messages)
	}
	if req.Messages[0].Parts[0].ID != "cmp_synthetic" || req.Messages[0].Parts[0].Opaque != "synthetic-sealed-compaction" || !req.Messages[0].Parts[0].Compaction {
		t.Fatalf("compaction identity lost: %+v", req.Messages[0].Parts[0])
	}
}

// TestResponsesC4AdditionalToolsAndHints pins the mid-conversation developer
// tool declaration, reasoning.context and replay message ids as valid source
// shapes. The declaration's tools join the request tool set, while a foreign
// target's conversion owns any placement or hint loss.
func TestResponsesC4AdditionalToolsAndHints(t *testing.T) {
	body := []byte(`{"model":"m1","reasoning":{"effort":"high","context":"all_turns"},"input":[` +
		`{"type":"message","role":"developer","id":"msg_dev","content":"Synthetic instructions."},` +
		`{"type":"additional_tools","role":"developer","id":"at_01","tools":[` +
		`{"type":"function","name":"extra","parameters":{"type":"object"}},` +
		`{"type":"namespace","name":"repo","tools":[{"type":"function","name":"status","parameters":{"type":"object"}}]}]},` +
		`{"type":"message","role":"user","id":"msg_user","content":"Synthetic question."},` +
		`{"type":"message","role":"assistant","id":"msg_asst","content":"Synthetic answer."}]}`)
	req, losses, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("C4 Responses shape refused: %v", err)
	}
	if len(req.Tools) != 2 || req.Tools[0].Name != "extra" || req.Tools[1].Name != "repo__status" {
		t.Fatalf("declared tools = %+v", req.Tools)
	}
	if len(req.Messages) != 2 || req.Messages[1].Role != RoleAssistant ||
		textOf(req.Messages[1].Parts, "") != "Synthetic answer." {
		t.Fatalf("conversation changed: %+v", req.Messages)
	}
	for _, m := range req.Messages {
		if m.Role == RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if p.ID != "" {
				t.Fatalf("message id retained: %+v", p)
			}
		}
	}
	if !containsLoss(losses, LossHintField) {
		t.Fatalf("reasoning.context hint loss = %v", losses)
	}

	invalid := map[string]string{
		"additional role":     `{"model":"m1","input":[{"type":"additional_tools","role":"user","tools":[]},{"role":"user","content":"q"}]}`,
		"additional no tools": `{"model":"m1","input":[{"type":"additional_tools","role":"developer"},{"role":"user","content":"q"}]}`,
		"additional tool bag": `{"model":"m1","input":[{"type":"additional_tools","role":"developer","tools":{}},{"role":"user","content":"q"}]}`,
		"reasoning context":   `{"model":"m1","reasoning":{"context":"sometimes"},"input":"q"}`,
		"reasoning number":    `{"model":"m1","reasoning":{"context":7},"input":"q"}`,
		"user id":             `{"model":"m1","input":[{"type":"message","role":"user","id":7,"content":"q"}]}`,
		"additional id":       `{"model":"m1","input":[{"type":"additional_tools","role":"developer","id":7,"tools":[]},{"role":"user","content":"q"}]}`,
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, _, err := DecodeRequest(OpenAIResponses, []byte(raw), RequestOptions{}); err == nil {
				t.Fatal("invalid C4 Responses shape accepted")
			}
		})
	}

	// An extra sibling on a known additional_tools item is stripped and
	// reported; the declaration still decodes.
	requireUnknownStripped(t, OpenAIResponses,
		[]byte(`{"model":"m1","input":[{"type":"additional_tools","role":"developer","tools":[],"private":true},{"role":"user","content":"q"}]}`),
		"/input/0/private")
}

// TestMessagesC4HintsDecodeAndPreserveContext pins the accepted Messages tool
// defer_loading and thinking.display hints plus the raw context_management
// payload. Same-wire conversion keeps the history control and drops only the
// presentation hints.
func TestMessagesC4HintsDecodeAndPreserveContext(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":64,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"},` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":true},{"name":"plain","input_schema":{"type":"object"},"defer_loading":false}],` +
		`"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},` +
		`"messages":[{"role":"user","content":"Synthetic question."}]}`)
	req, losses, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("C4 Messages shape refused: %v", err)
	}
	if len(req.Tools) != 2 || req.Tools[0].Name != "lookup" {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if !bytes.Contains(req.ContextManagement, []byte("clear_thinking_20251015")) {
		t.Fatalf("context_management lost: %s", req.ContextManagement)
	}
	if !containsLoss(losses, LossHintField) {
		t.Fatalf("hint losses = %v", losses)
	}

	same, err := ConvertRequest(AnthropicMessages, AnthropicMessages, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("same-wire Messages refused: %v", err)
	}
	if bytes.Contains(same.Body, []byte("defer_loading")) || bytes.Contains(same.Body, []byte(`"display"`)) {
		t.Fatalf("hint reached the target: %s", same.Body)
	}
	if !bytes.Contains(same.Body, []byte(`"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`)) {
		t.Fatalf("context_management changed: %s", same.Body)
	}
	if !bytes.Contains(same.Body, []byte(`"thinking":{"type":"adaptive"}`)) || !bytes.Contains(same.Body, []byte(`"output_config":{"effort":"high"}`)) {
		t.Fatalf("resolved thinking changed: %s", same.Body)
	}

	invalid := map[string]string{
		"defer type":       `{"model":"m1","max_tokens":64,"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":"yes"}],"messages":[{"role":"user","content":"q"}]}`,
		"display value":    `{"model":"m1","max_tokens":64,"thinking":{"type":"adaptive","display":"loud"},"messages":[{"role":"user","content":"q"}]}`,
		"display type":     `{"model":"m1","max_tokens":64,"thinking":{"type":"adaptive","display":true},"messages":[{"role":"user","content":"q"}]}`,
		"context object":   `{"model":"m1","max_tokens":64,"context_management":[],"messages":[{"role":"user","content":"q"}]}`,
		"context empty":    `{"model":"m1","max_tokens":64,"context_management":{"edits":[]},"messages":[{"role":"user","content":"q"}]}`,
		"context edit":     `{"model":"m1","max_tokens":64,"context_management":{"edits":[{"keep":"all"}]},"messages":[{"role":"user","content":"q"}]}`,
		"context extra":    `{"model":"m1","max_tokens":64,"context_management":{"edits":[],"private":true},"messages":[{"role":"user","content":"q"}]}`,
		"context no edits": `{"model":"m1","max_tokens":64,"context_management":{},"messages":[{"role":"user","content":"q"}]}`,
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, _, err := DecodeRequest(AnthropicMessages, []byte(raw), RequestOptions{}); err == nil {
				t.Fatal("invalid C4 Messages shape accepted")
			}
		})
	}
}
