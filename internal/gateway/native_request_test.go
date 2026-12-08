package gateway

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

func nativeRequest(t *testing.T, rc configured.RequestContext, body string) ValidatedRequest {
	t.Helper()
	req, err := ValidateNativeRequest(rc, []byte(body))
	if err != nil {
		t.Fatalf("ValidateNativeRequest(%q): %v", body, err)
	}
	return req
}

// nativeRequestWithin uses an explicit small bound so a boundary test never
// allocates a production-sized body.
func nativeRequestWithin(t *testing.T, rc configured.RequestContext, body string, limits requestbudget.Limits) ValidatedRequest {
	t.Helper()
	req, err := ValidateNativeRequestWithin(rc, []byte(body), limits)
	if err != nil {
		t.Fatalf("ValidateNativeRequestWithin(%q): %v", body, err)
	}
	return req
}

func wantNativeCode(t *testing.T, rc configured.RequestContext, body, code string) {
	t.Helper()
	req, err := ValidateNativeRequest(rc, []byte(body))
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("body=%q got=%+v err=%v want code=%s", body, req, err, code)
	}
	if req.Body != nil || req.Model != "" || req.Protocol != "" || req.Stream || req.TurnKind != "" {
		t.Fatalf("invalid request returned facts: %+v", req)
	}
}

func TestNativeRequestShapeAndTurn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rc       configured.RequestContext
		body     string
		model    string
		protocol protocol.ID
		stream   bool
		turn     string
	}{
		{"chat default", configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, `{"model":"build","messages":[{"role":"user","content":"new"}]}`, "build", protocol.OpenAIChat, false, "new_turn"},
		{"chat stream", configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, `{"model":"build","stream":true,"messages":[{"role":"assistant","content":"done"}]}`, "build", protocol.OpenAIChat, true, "continuation"},
		{"responses default", configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"new"}`, "build", protocol.OpenAIResponses, false, "new_turn"},
		{"responses stream", configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","stream":true,"input":[{"type":"message","role":"assistant","content":"done"}]}`, "build", protocol.OpenAIResponses, true, "continuation"},
		{"messages default", configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}, `{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"new"}]}`, "build", protocol.AnthropicMessages, false, "new_turn"},
		{"messages stream", configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}, `{"model":"build","stream":true,"max_tokens":10,"messages":[{"role":"assistant","content":"done"}]}`, "build", protocol.AnthropicMessages, true, "continuation"},
		{"messages mid system", configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}, `{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"system","content":"reminder"}]}`, "build", protocol.AnthropicMessages, false, "new_turn"},
		{"messages mid system continuation", configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}, `{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"q"},{"role":"system","content":"reminder"},{"role":"assistant","content":"a"}]}`, "build", protocol.AnthropicMessages, false, "continuation"},
		{"responses compaction", configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","input":[{"type":"compaction","encrypted_content":"synthetic-sealed"},{"role":"user","content":"next"}]}`, "build", protocol.OpenAIResponses, false, "new_turn"},
		{"responses compaction only", configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","input":[{"type":"message","role":"user","content":"q"},{"type":"compaction","encrypted_content":"synthetic-sealed"}]}`, "build", protocol.OpenAIResponses, false, "continuation"},
		{"gemini generate", configured.RequestContext{Resource: "gemini", Protocol: protocol.Gemini, EndpointID: "build"}, `{"contents":[{"role":"user","parts":[{"text":"new"}]}]}`, "build", protocol.Gemini, false, "new_turn"},
		{"gemini stream", configured.RequestContext{Resource: "gemini", Protocol: protocol.Gemini, EndpointID: "build", Stream: true}, `{"contents":[{"role":"user","parts":[{"text":"new"}]}]}`, "build", protocol.Gemini, true, "new_turn"},
		{"ollama default", configured.RequestContext{Resource: "ollama", Protocol: protocol.Ollama}, `{"model":"build","messages":[{"role":"user","content":"new"}]}`, "build", protocol.Ollama, true, "new_turn"},
		{"ollama nonstream", configured.RequestContext{Resource: "ollama", Protocol: protocol.Ollama}, `{"model":"build","stream":false,"messages":[{"role":"assistant","content":"done"}]}`, "build", protocol.Ollama, false, "continuation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := nativeRequest(t, tc.rc, tc.body)
			if req.Model != tc.model || req.Protocol != tc.protocol || req.Stream != tc.stream || req.TurnKind != tc.turn {
				t.Fatalf("got=%+v want model=%s protocol=%s stream=%v turn=%s", req, tc.model, tc.protocol, tc.stream, tc.turn)
			}
			if string(req.Body) != tc.body {
				t.Fatalf("body changed: %q", req.Body)
			}
		})
	}
}

func TestNativeRequestStrictDocument(t *testing.T) {
	chat := configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}
	base := `{"model":"build","messages":[{"role":"user","content":"x"}]`
	for _, tc := range []struct{ name, body, code string }{
		{"duplicate", base + `,"vendor":{"a":1,"a":2}}`, CodeDuplicateField},
		{"escaped duplicate", base + `,"vendor":{"a":1,"\u0061":2}}`, CodeDuplicateField},
		{"depth", base + `,"vendor":` + strings.Repeat("[", 64) + `0` + strings.Repeat("]", 64) + `}`, CodeDepthExceeded},
		{"utf8", base + `,"vendor":"` + string([]byte{0xff}) + `"}`, CodeInvalidJSON},
		{"unicode", base + `,"vendor":"\ud800"}`, CodeInvalidJSON},
		{"trailing", base + `} {}`, CodeInvalidJSON},
		{"array", `[]`, CodeInvalidJSON},
		{"null", `null`, CodeInvalidJSON},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNativeCode(t, chat, tc.body, tc.code) })
	}

	messages := configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}
	for _, maxTokens := range []string{"", `,"max_tokens":null`, `,"max_tokens":0`, `,"max_tokens":-1`, `,"max_tokens":"10"`, `,"max_tokens":1.5`, `,"max_tokens":true`, `,"max_tokens":999999999999999999999`} {
		wantNativeCode(t, messages, `{"model":"build"`+maxTokens+`,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest)
	}

	for _, tc := range []struct {
		name    string
		rc      configured.RequestContext
		body    string
		code    string
		invalid bool
	}{
		{"chat invalid route", chat, `{"model":"Bad Route","messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest, true},
		{"chat empty route", chat, `{"model":"","messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest, true},
		{"chat missing route", chat, `{"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest, true},
		{"responses invalid route", configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"a/b","input":"x"}`, CodeInvalidRequest, true},
		{"messages invalid route", messages, `{"model":"a.b","max_tokens":10,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest, true},
		{"ollama invalid route", configured.RequestContext{Protocol: protocol.Ollama}, `{"model":"1build","messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest, true},
		{"gemini invalid route", configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "Bad"}, `{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeInvalidRequest, true},
		{"gemini missing route", configured.RequestContext{Protocol: protocol.Gemini}, `{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeInvalidRequest, true},
		{"gemini body model", configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"}, `{"model":"other","contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeUnsupportedParam, true},
		{"gemini body model null", configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"}, `{"model":null,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeUnsupportedParam, true},
		{"gemini body stream", configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"}, `{"stream":false,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeUnsupportedParam, true},
		{"gemini body stream null", configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"}, `{"stream":null,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`, CodeUnsupportedParam, true},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNativeCode(t, tc.rc, tc.body, tc.code) })
	}
}

// TestNativeBodyBoundedBeforeParsing uses a small injected bound: the body is
// measured and refused before any JSON parse or protocol decode.
func TestNativeBodyBoundedBeforeParsing(t *testing.T) {
	chat := configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}
	limits := requestbudget.Limits{HardCap: 1024}
	if _, err := ValidateNativeRequestWithin(chat, bytes.Repeat([]byte(" "), 1025), limits); gatewayCode(t, err) != CodeBodyTooLarge {
		t.Fatal(err)
	}
}

func TestNativeToolContinuation(t *testing.T) {
	chat := configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}
	chatCalls := `{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":"not JSON {"}},{"id":"two","type":"function","function":{"name":"g","arguments":""}}]}`
	chatResults := `{"role":"tool","tool_call_id":"one","content":"1"},{"role":"tool","tool_call_id":"two","content":"2"}`
	for _, tc := range []struct{ name, history, turn, code string }{
		{"last results", chatCalls + `,` + chatResults, "continuation", ""},
		{"new user", chatCalls + `,` + chatResults + `,{"role":"user","content":"next"}`, "new_turn", ""},
		{"assistant", chatCalls + `,` + chatResults + `,{"role":"assistant","content":"done"}`, "continuation", ""},
		{"orphan", `{"role":"tool","tool_call_id":"orphan","content":"x"}`, "", CodeInvalidToolHistory},
		{"duplicate call id", `{"role":"assistant","tool_calls":[{"id":"dup","type":"function","function":{"name":"f","arguments":""}},{"id":"dup","type":"function","function":{"name":"g","arguments":""}}]}`, "", CodeInvalidToolHistory},
		{"duplicate call reuse", `{"role":"assistant","tool_calls":[{"id":"dup","type":"function","function":{"name":"f","arguments":""}}]},{"role":"tool","tool_call_id":"dup","content":"ok"},{"role":"assistant","tool_calls":[{"id":"dup","type":"function","function":{"name":"g","arguments":""}}]},{"role":"tool","tool_call_id":"dup","content":"ok"}`, "", CodeInvalidToolHistory},
		{"unresolved", chatCalls, "", CodeInvalidToolHistory},
	} {
		t.Run("chat/"+tc.name, func(t *testing.T) {
			body := `{"model":"build","messages":[` + tc.history + `],"id":"resp-session","user":"user-session","metadata":{"session":"meta-session"}}`
			if tc.code != "" {
				wantNativeCode(t, chat, body, tc.code)
				return
			}
			req := nativeRequest(t, chat, body)
			if req.TurnKind != tc.turn || req.Model != "build" || req.Protocol != protocol.OpenAIChat {
				t.Fatalf("got=%+v want turn=%s", req, tc.turn)
			}
		})
	}

	messages := configured.RequestContext{Protocol: protocol.AnthropicMessages}
	messagesCall := `{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"f","input":{}}]}`
	messagesResult := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}`
	for _, tc := range []struct{ name, history, turn, code string }{
		{"pure result", messagesCall + `,` + messagesResult, "continuation", ""},
		{"text plus result", messagesCall + `,{"role":"user","content":[{"type":"text","text":"next"},{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}`, "new_turn", ""},
		{"orphan result", `{"role":"user","content":[{"type":"tool_result","tool_use_id":"missing","content":"ok"}]}`, "", CodeInvalidToolHistory},
		{"duplicate call", `{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"f","input":{}},{"type":"tool_use","id":"call_1","name":"g","input":{}}]}`, "", CodeInvalidToolHistory},
		{"duplicate result", messagesCall + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"a"},{"type":"tool_result","tool_use_id":"call_1","content":"b"}]}`, "", CodeInvalidToolHistory},
		{"unresolved", messagesCall, "", CodeInvalidToolHistory},
		{"unresolved empty user", messagesCall + `,{"role":"user","content":[]}`, "", CodeInvalidToolHistory},
	} {
		t.Run("messages/"+tc.name, func(t *testing.T) {
			body := `{"model":"build","max_tokens":10,"messages":[` + tc.history + `]}`
			if tc.code != "" {
				wantNativeCode(t, messages, body, tc.code)
				return
			}
			req := nativeRequest(t, messages, body)
			if req.TurnKind != tc.turn {
				t.Fatalf("got=%+v want turn=%s", req, tc.turn)
			}
		})
	}

	responses := configured.RequestContext{Protocol: protocol.OpenAIResponses}
	responsesCall := `{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"}`
	responsesResult := `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
	for _, tc := range []struct{ name, input, turn, code string }{
		{"pure result", `[` + responsesCall + `,` + responsesResult + `]`, "continuation", ""},
		{"new user", `[` + responsesCall + `,` + responsesResult + `,{"type":"message","role":"user","content":"next"}]`, "new_turn", ""},
		{"orphan result", `[` + responsesResult + `]`, "", CodeInvalidToolHistory},
		{"duplicate call", `[{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},{"type":"function_call","call_id":"call_1","name":"g","arguments":"{}"}]`, "", CodeInvalidToolHistory},
		{"duplicate result", `[` + responsesCall + `,` + responsesResult + `,` + responsesResult + `]`, "", CodeInvalidToolHistory},
		{"unresolved", `[` + responsesCall + `]`, "", CodeInvalidToolHistory},
	} {
		t.Run("responses/"+tc.name, func(t *testing.T) {
			body := `{"model":"build","input":` + tc.input + `}`
			if tc.code != "" {
				wantNativeCode(t, responses, body, tc.code)
				return
			}
			req := nativeRequest(t, responses, body)
			if req.TurnKind != tc.turn {
				t.Fatalf("got=%+v want turn=%s", req, tc.turn)
			}
		})
	}

	gemini := configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"}
	geminiCall := `{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"f"}}]}`
	geminiResult := `{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"f","response":{"result":"ok"}}}]}`
	for _, tc := range []struct{ name, contents, turn, code string }{
		{"pure result", `[` + geminiCall + `,` + geminiResult + `]`, "continuation", ""},
		{"new text", `[` + geminiCall + `,` + geminiResult + `,{"role":"user","parts":[{"text":"next"}]}]`, "new_turn", ""},
		{"orphan result", `[` + geminiResult + `]`, "", CodeInvalidToolHistory},
		{"duplicate call", `[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"f"}},{"functionCall":{"id":"call_1","name":"g"}}]}]`, "", CodeInvalidToolHistory},
		{"conflicting name", `[` + geminiCall + `,{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"g","response":{"result":"ok"}}}]}]`, "", CodeInvalidToolHistory},
		{"ambiguous name", `[{"role":"model","parts":[{"functionCall":{"name":"f"}},{"functionCall":{"name":"f"}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":"ok"}}}]}]`, "", CodeInvalidToolHistory},
		{"unresolved", `[` + geminiCall + `]`, "", CodeInvalidToolHistory},
		{"unresolved empty user", `[` + geminiCall + `,{"role":"user","parts":[]}]`, "", CodeInvalidToolHistory},
	} {
		t.Run("gemini/"+tc.name, func(t *testing.T) {
			body := `{"contents":` + tc.contents + `}`
			if tc.code != "" {
				wantNativeCode(t, gemini, body, tc.code)
				return
			}
			req := nativeRequest(t, gemini, body)
			if req.TurnKind != tc.turn {
				t.Fatalf("got=%+v want turn=%s", req, tc.turn)
			}
		})
	}

	ollama := configured.RequestContext{Protocol: protocol.Ollama}
	ollamaCall := `{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]}`
	ollamaResult := `{"role":"tool","tool_call_id":"call_1","tool_name":"f","content":"ok"}`
	for _, tc := range []struct{ name, history, turn, code string }{
		{"pure result", ollamaCall + `,` + ollamaResult, "continuation", ""},
		{"new user", ollamaCall + `,` + ollamaResult + `,{"role":"user","content":"next"}`, "new_turn", ""},
		{"orphan result", `{"role":"tool","tool_call_id":"missing","content":"ok"}`, "", CodeInvalidToolHistory},
		{"duplicate call", `{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"f"}},{"id":"call_1","function":{"name":"g"}}]}`, "", CodeInvalidToolHistory},
		{"conflicting name", ollamaCall + `,{"role":"tool","tool_call_id":"call_1","tool_name":"g","content":"ok"}`, "", CodeInvalidToolHistory},
		{"ambiguous name", `{"role":"assistant","tool_calls":[{"function":{"name":"f"}},{"function":{"name":"f"}}]},{"role":"tool","tool_name":"f","content":"ok"}`, "", CodeInvalidToolHistory},
		{"unresolved", ollamaCall, "", CodeInvalidToolHistory},
	} {
		t.Run("ollama/"+tc.name, func(t *testing.T) {
			body := `{"model":"build","messages":[` + tc.history + `]}`
			if tc.code != "" {
				wantNativeCode(t, ollama, body, tc.code)
				return
			}
			req := nativeRequest(t, ollama, body)
			if req.TurnKind != tc.turn {
				t.Fatalf("got=%+v want turn=%s", req, tc.turn)
			}
		})
	}
}

// TestNativeRequestSpecificClientRefusals pins the two Responses server-state
// shapes that stay refused with a named category instead of a generic item
// error.
func TestNativeRequestSpecificClientRefusals(t *testing.T) {
	responses := configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}
	for _, tc := range []struct {
		name  string
		body  string
		field string
		text  string
	}{
		{
			name:  "item reference",
			body:  `{"model":"build","input":[{"type":"item_reference","id":"synthetic-item"}]}`,
			field: "item_reference",
			text:  "item_reference",
		},
		{
			name:  "web search item",
			body:  `{"model":"build","input":[{"type":"web_search_call","id":"synthetic-search"}]}`,
			field: "input",
			text:  "web search",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateNativeRequest(responses, []byte(tc.body))
			var gatewayError *Error
			if !errors.As(err, &gatewayError) || gatewayError.Code != CodeUnsupportedFeature {
				t.Fatalf("error = %v", err)
			}
			if gatewayError.SafeField() != tc.field || !strings.Contains(gatewayError.SafeReason(), tc.text) {
				t.Fatalf("refusal = field %q reason %q", gatewayError.SafeField(), gatewayError.SafeReason())
			}
		})
	}
}
