package gateway

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// TestMessagesHintShapesReachRequirements pins that the request admission and
// capability preflight accept the accepted Messages client shapes. A later
// conversion stage owns the exact target spelling; these checks only need the
// source to stay admitted.
func TestMessagesHintShapesReachRequirements(t *testing.T) {
	body := `{"model":"build","max_tokens":64,` +
		`"metadata":{"user_id":"synthetic-user"},` +
		`"system":[{"type":"text","text":"Synthetic system.","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question.","cache_control":{"type":"ephemeral"}}]},` +
		`{"role":"assistant","content":"Synthetic answer."},` +
		`{"role":"system","content":"Synthetic reminder."}],` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{}},"cache_control":{"type":"ephemeral"}}],` +
		`"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, body)
	if req.TurnKind != "new_turn" {
		t.Fatalf("turn = %s", req.TurnKind)
	}
	if _, err := FreezeRequestBudget(req, 1000); err != nil {
		t.Fatalf("budget: %v", err)
	}
	route := configured.Route{API: "anthropic-messages", UpstreamModel: "wire", Limit: configured.Limit{Context: 100000, Output: 1000}}
	needs, err := CandidateSourceNeedsTools(req, route)
	if err != nil || !needs {
		t.Fatalf("tools=%v err=%v", needs, err)
	}
}

// TestResponsesClientShapesReachRequirements pins that a namespace tool is
// counted as a tool requirement and a sealed compaction item is not, while
// both remain admitted and their budget still freezes.
func TestResponsesClientShapesReachRequirements(t *testing.T) {
	namespace := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":[{"type":"function_call","call_id":"call_wire_1","namespace":"synthetic_ns","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_wire_1","output":"found"}],`+
			`"tools":[{"type":"namespace","name":"synthetic_ns","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}]}`)
	route := configured.Route{API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Context: 100000, Output: 1000}}
	needs, err := CandidateSourceNeedsTools(namespace, route)
	if err != nil || !needs {
		t.Fatalf("namespace tools=%v err=%v", needs, err)
	}
	if _, err := FreezeRequestBudget(namespace, 1000); err != nil {
		t.Fatalf("namespace budget: %v", err)
	}

	compaction := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":[{"type":"compaction","encrypted_content":"synthetic-sealed"},{"role":"user","content":"q"}]}`)
	needs, err = CandidateSourceNeedsTools(compaction, route)
	if err != nil || needs {
		t.Fatalf("compaction tools=%v err=%v", needs, err)
	}
	if _, err := FreezeRequestBudget(compaction, 1000); err != nil {
		t.Fatalf("compaction budget: %v", err)
	}
}

// TestChatWebSearchOptionsSpecificRefusal pins the Chat server-tool option as
// a named admission refusal rather than an anonymous unknown field or a raw
// forward.
func TestChatWebSearchOptionsSpecificRefusal(t *testing.T) {
	_, err := ValidateNativeRequest(configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat},
		[]byte(`{"model":"build","messages":[{"role":"user","content":"Synthetic question."}],"web_search_options":{}}`))
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeUnsupportedFeature {
		t.Fatalf("error = %v", err)
	}
	if gatewayError.SafeField() != "web_search_options" || !strings.Contains(gatewayError.SafeReason(), "semantic tool") {
		t.Fatalf("refusal = field %q reason %q", gatewayError.SafeField(), gatewayError.SafeReason())
	}
}

// TestResponsesWebSearchSelectedRefusal pins the selected-body refusal for a
// server-side web search tool: admission keeps the body, then the same-family
// Responses capability/tool audit refuses it by name before any send.
func TestResponsesWebSearchSelectedRefusal(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"Synthetic question.","tools":[{"type":"web_search"}]}`)
	_, err := ValidateSelectedRequest(req, responsesPassthroughRoute())
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeUnsupportedFeature {
		t.Fatalf("error = %v", err)
	}
	if gatewayError.SafeField() != "tools" || !strings.Contains(gatewayError.SafeReason(), "web search") {
		t.Fatalf("refusal = field %q reason %q", gatewayError.SafeField(), gatewayError.SafeReason())
	}
}

// TestSealedCompactionOriginFiltering pins the origin decision for a sealed
// compaction item: the issuing start target keeps it byte for byte, while any
// other target receives the rest of the history and the same fixed loss as a
// foreign sealed reasoning item.
func TestSealedCompactionOriginFiltering(t *testing.T) {
	const body = `{"model":"build","input":[` +
		`{"type":"compaction","id":"cmp_synthetic","encrypted_content":"SYNTHETIC_SEALED_COMPACTION"},` +
		`{"type":"message","role":"user","content":"Synthetic question."}],` +
		`"max_output_tokens":100}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
	start := responsesPassthroughRoute()
	req.History = NewResponsesHistory(start, nil, false)
	kept, err := ValidateSelectedRequestResult(req, start)
	if err != nil {
		t.Fatalf("issuer: %v", err)
	}
	if !bytes.Contains(kept.Body, []byte("SYNTHETIC_SEALED_COMPACTION")) ||
		!bytes.Contains(kept.Body, []byte(`"id":"cmp_synthetic"`)) || len(kept.Lossy) != 0 {
		t.Fatalf("issuer body=%s losses=%v", kept.Body, kept.Lossy)
	}

	other := start
	other.ProviderID = "relay-b"
	dropped, err := ValidateSelectedRequestResult(req, other)
	if err != nil {
		t.Fatalf("alternate: %v", err)
	}
	if bytes.Contains(dropped.Body, []byte("SYNTHETIC_SEALED_COMPACTION")) ||
		bytes.Contains(dropped.Body, []byte("cmp_synthetic")) ||
		!strings.Contains(strings.Join(dropped.Lossy, ","), protocol.LossCompaction) {
		t.Fatalf("alternate body=%s losses=%v", dropped.Body, dropped.Lossy)
	}
	if strings.Contains(strings.Join(dropped.Lossy, ","), protocol.LossThinkingSignature) {
		t.Fatalf("compaction was misclassified as sealed reasoning: %v", dropped.Lossy)
	}
	if !bytes.Contains(dropped.Body, []byte("Synthetic question.")) {
		t.Fatalf("alternate lost unrelated history: %s", dropped.Body)
	}
}
