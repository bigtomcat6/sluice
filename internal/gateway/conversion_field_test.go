package gateway

import (
	"errors"
	"strings"
	"testing"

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
	if ge.SafeField() != "" {
		t.Fatalf("SafeField = %q, want empty", ge.SafeField())
	}
	if reason := ge.SafeReason(); reason != "request contains an unknown field" {
		t.Fatalf("SafeReason = %q", reason)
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
