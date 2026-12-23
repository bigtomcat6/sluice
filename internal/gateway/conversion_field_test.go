package gateway

import (
	"encoding/json"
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

// TestMessagesMetadataFallbackDoesNotOverrideConfiguredSafetyIdentifier pins
// the source-predecode overlay order: a configured top-level safety_identifier
// already present on the Messages source wins over the client's
// metadata.user_id fallback.
func TestMessagesMetadataFallbackDoesNotOverrideConfiguredSafetyIdentifier(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"client-user"}}`)
	selected, err := ValidateSelectedRequestResult(request, configured.Route{
		API:           "openai-responses",
		UpstreamModel: "wire",
		Limit:         configured.Limit{Output: 32768},
		ProviderBody:  map[string]json.RawMessage{"safety_identifier": json.RawMessage(`"configured-safety"`)},
	})
	if err != nil {
		t.Fatalf("conversion refused: %v", err)
	}
	if !strings.Contains(string(selected.Body), `"safety_identifier":"configured-safety"`) {
		t.Fatalf("configured safety identifier missing: %s", selected.Body)
	}
	if strings.Contains(string(selected.Body), "client-user") {
		t.Fatalf("client metadata overrode the configured value: %s", selected.Body)
	}
}

// TestSelectedRequestPublishesTypedPromptCacheLoss pins that the additive v2
// exact counts reach the selected route's fixed label list, not only the
// legacy thinking/hint booleans.
func TestSelectedRequestPublishesTypedPromptCacheLoss(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"Synthetic question.","prompt_cache_options":{"mode":"explicit","ttl":"30m"}}`)
	selected, err := ValidateSelectedRequestResult(request, configured.Route{
		API:           "anthropic-messages",
		UpstreamModel: "wire",
		Limit:         configured.Limit{Output: 32768},
	})
	if err != nil {
		t.Fatalf("conversion refused: %v", err)
	}
	if !containsString(selected.Lossy, protocol.LossPromptCacheOptions) {
		t.Fatalf("loss labels = %v, want %s", selected.Lossy, protocol.LossPromptCacheOptions)
	}
	if strings.Contains(strings.Join(selected.Lossy, " "), "explicit") {
		t.Fatalf("loss labels carried a client value: %v", selected.Lossy)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestChatToolRequestReachesRelayResponses pins the whole body a real Chat
// client variant (xhigh effort, low verbosity, function tools) produces on a
// Responses relay that has no verified row.
func TestChatToolRequestReachesRelayResponses(t *testing.T) {
	body := `{"model":"client","stream":false,"max_tokens":128,"reasoning_effort":"xhigh","verbosity":"low",` +
		`"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"read","description":"d","parameters":{"type":"object","properties":{}}}}]}`
	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		configured.Route{
			ModelID: "client", UpstreamModel: "channel/gpt-6.2-sol", API: "openai-responses",
			BaseURL: "https://relay-a.example/v1", Limit: configured.Limit{Context: 1 << 20, Output: 4096},
		},
	)
	if err != nil {
		t.Fatalf("relay Responses target refused the request: %v", err)
	}
	var got, want any
	const expected = `{"model":"channel/gpt-6.2-sol","stream":false,"store":false,"max_output_tokens":128,` +
		`"reasoning":{"effort":"xhigh"},"text":{"verbosity":"low"},` +
		`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],` +
		`"tools":[{"type":"function","name":"read","description":"d","parameters":{"type":"object","properties":{}}}]}`
	if json.Unmarshal(selected.Body, &got) != nil || json.Unmarshal([]byte(expected), &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %s\nwant   %s", selected.Body, expected)
	}
}
