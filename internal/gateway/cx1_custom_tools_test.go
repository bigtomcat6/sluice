package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// TestResponsesCustomToolReplayAdmissionAndSelectedChatBody covers the CX1
// request path in real gateway code: a custom declaration converts to a Chat
// function, and a replayed custom call/output becomes a Chat assistant call and
// tool message before the next dispatch. Unrelated history rejects stay.
func TestResponsesCustomToolReplayAdmissionAndSelectedChatBody(t *testing.T) {
	route := configured.Route{
		API:           "openai-compatible",
		UpstreamModel: "wire",
		Limit:         configured.Limit{Output: 4096},
	}
	tools := `"tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"text"}}]`
	first := `{"model":"build","input":"Synthetic question.",` + tools + `}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, first)
	selected, err := ValidateSelectedRequest(req, route)
	if err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	if !bytes.Contains(selected, []byte(`"name":"synthetic_custom"`)) ||
		!bytes.Contains(selected, []byte(`"required":["input"]`)) ||
		bytes.Contains(selected, []byte(`"type":"custom"`)) {
		t.Fatalf("custom declaration did not become a Chat function: %s", selected)
	}

	history := `{"model":"build","input":[` +
		`{"role":"user","content":"Synthetic question."},` +
		`{"type":"custom_tool_call","call_id":"call_custom","name":"synthetic_custom","input":"free form"},` +
		`{"type":"custom_tool_call_output","call_id":"call_custom","output":"tool result"},` +
		`{"role":"user","content":"Synthetic follow-up."}],` + tools + `}`
	req = nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, history)
	if req.TurnKind != "new_turn" {
		t.Fatalf("custom replay turn = %q", req.TurnKind)
	}
	selected, err = ValidateSelectedRequest(req, route)
	if err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
	var body struct {
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(selected, &body); err != nil {
		t.Fatalf("selected body: %v (%s)", err, selected)
	}
	if len(body.Messages) != 4 ||
		body.Messages[1].ToolCalls[0].Type != "function" ||
		body.Messages[1].ToolCalls[0].ID != "call_custom" ||
		body.Messages[1].ToolCalls[0].Function.Name != "synthetic_custom" ||
		body.Messages[1].ToolCalls[0].Function.Arguments != `{"input":"free form"}` ||
		body.Messages[2].Role != "tool" ||
		body.Messages[2].ToolCallID != "call_custom" ||
		body.Messages[2].Content != "tool result" {
		t.Fatalf("custom replay => Chat history = %+v", body.Messages)
	}

	// The existing call-ID tracking still rejects an unmatched custom result.
	orphan := `{"model":"build","input":[
		{"role":"user","content":"q"},
		{"type":"custom_tool_call_output","call_id":"missing","output":"x"}
	],` + tools + `}`
	_, err = ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(orphan))
	var gatewayErr *Error
	if err == nil || !errors.As(err, &gatewayErr) || gatewayErr.Code != CodeInvalidToolHistory {
		t.Fatalf("orphan custom output admission = %v", err)
	}

	// Unrelated Responses refusals remain refusals.
	reference := `{"model":"build","item_reference":"state","input":"q",` + tools + `}`
	_, err = ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(reference))
	if err == nil {
		t.Fatal("item_reference was admitted")
	}
}

func TestResponsesToolResultAdmissionRequiresMatchingCallKind(t *testing.T) {
	for _, tc := range []struct{ call, result string }{
		{`"type":"function_call","arguments":"{}"`, "custom_tool_call_output"},
		{`"type":"custom_tool_call","input":"free form"`, "function_call_output"},
	} {
		t.Run(tc.result, func(t *testing.T) {
			body := `{"model":"build","input":[{"role":"user","content":"q"},` +
				`{"call_id":"call_1","name":"tool_1",` + tc.call + `},` +
				`{"type":"` + tc.result + `","call_id":"call_1","output":"x"}]}`
			_, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(body))
			var gatewayErr *Error
			if !errors.As(err, &gatewayErr) || gatewayErr.Code != CodeInvalidToolHistory {
				t.Fatalf("mismatched tool result admission = %v, want %s", err, CodeInvalidToolHistory)
			}
		})
	}
}
