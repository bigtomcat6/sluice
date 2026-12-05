package gateway

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// A field-shaped conversion refusal keeps its safe field and fixed detail on
// the gateway error, so the client message and request log can name it.
func TestSelectedProtocolErrorKeepsField(t *testing.T) {
	mapped := selectedProtocolError(&protocol.Error{
		Code:             protocol.CodeUnsupported,
		Detail:           `stateful Responses field previous_response_id cannot be converted`,
		Field:            "previous_response_id",
		UnsupportedField: true,
	})
	ge, ok := mapped.(*Error)
	if !ok || ge.Code != CodeUnsupportedFeature {
		t.Fatalf("mapped = %#v, want unsupported_feature", mapped)
	}
	if ge.SafeField() != "previous_response_id" {
		t.Fatalf("SafeField = %q", ge.SafeField())
	}
	if reason := ge.SafeReason(); !strings.Contains(reason, "previous_response_id") {
		t.Fatalf("SafeReason = %q, want the field name", reason)
	}
}

func TestSelectedProtocolErrorKeepsUnknownFieldAnonymous(t *testing.T) {
	mapped := selectedProtocolError(&protocol.Error{
		Code:             protocol.CodeUnsupported,
		Detail:           "request contains an unknown field",
		UnsupportedField: true,
	})
	ge := mapped.(*Error)
	if ge.SafeField() != unknownFieldLabel {
		t.Fatalf("SafeField = %q, want %q", ge.SafeField(), unknownFieldLabel)
	}
	if reason := ge.SafeReason(); reason != "request contains an unknown field" {
		t.Fatalf("SafeReason = %q", reason)
	}
}

// A converted body's fixed loss labels survive selection so the request log can
// record hint_field without carrying any client key or value.
func TestSelectedRequestRecordsFixedHintLoss(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat},
		`{"model":"build","stream":false,"messages":[{"role":"user","content":"hi"}],"verbosity":"low","prompt_cache_key":"synthetic-key"}`)
	selected, err := ValidateSelectedRequestResult(request, matrixTargetRoute(protocol.AnthropicMessages, "follow"))
	if err != nil {
		t.Fatalf("hint-only conversion refused: %v", err)
	}
	if want := []string{protocol.LossHintField}; !reflect.DeepEqual(selected.Lossy, want) {
		t.Fatalf("loss labels = %v, want %v", selected.Lossy, want)
	}
	if strings.Contains(strings.Join(selected.Lossy, " "), "synthetic-key") {
		t.Fatalf("loss labels carried a client value: %v", selected.Lossy)
	}
}

// A Responses target carries every accepted OpenAI hint, so selection records
// no drop for the same source when the target is Responses.
func TestSelectedRequestRecordsNoHintLossForResponsesTarget(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat},
		`{"model":"build","stream":false,"messages":[{"role":"user","content":"hi"}],"verbosity":"low","prompt_cache_key":"synthetic-key"}`)
	selected, err := ValidateSelectedRequestResult(request, configured.Route{
		API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Output: 32768},
	})
	if err != nil {
		t.Fatalf("Responses conversion refused: %v", err)
	}
	if len(selected.Lossy) != 0 {
		t.Fatalf("loss labels = %v, want none", selected.Lossy)
	}
}

// Field-shaped refusals for a Responses input item and a hosted tool use the
// owning fixed-table name, never the client-chosen item or tool type.
func TestResponsesUnsupportedInputAndHostedToolNameFixedFields(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{
			name:  "input item reference",
			body:  `{"model":"build","input":[{"type":"item_reference","id":"private-item"}]}`,
			field: "item_reference",
		},
		{
			name:  "hosted tool call item",
			body:  `{"model":"build","input":[{"type":"web_search_call_private","id":"private-item"}]}`,
			field: "input",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(tc.body))
			var ge *Error
			if !errors.As(err, &ge) || ge.Code != CodeUnsupportedFeature {
				t.Fatalf("error = %v, want unsupported_feature", err)
			}
			if field := ge.SafeField(); field != tc.field {
				t.Fatalf("SafeField = %q, want %q", field, tc.field)
			}
			if reason := ge.SafeReason(); !strings.Contains(reason, tc.field) || strings.Contains(reason, "private-item") {
				t.Fatalf("SafeReason = %q", reason)
			}
		})
	}
}

// Chat's xhigh effort reaches the conversion vocabulary. The official model
// table has no xhigh level, so the official Responses target refuses it with a
// typed reason that names reasoning.effort instead of silently rewriting it.
func TestChatXHighToOfficialResponsesNamesTheRefusal(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"xhigh"}`
	_, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-responses", "gpt-6.2-sol", "follow"),
	)
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a typed thinking refusal naming the field", err)
	}
	if refusal.Field != "reasoning.effort" {
		t.Fatalf("refusal field = %q, want reasoning.effort", refusal.Field)
	}
}
