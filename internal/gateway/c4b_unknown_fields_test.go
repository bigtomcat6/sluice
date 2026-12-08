package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// TestC4bSameWireStripsUnknownSiblings exercises the real native admission,
// source preflight and same-wire selection paths. Unknown siblings are
// protocol-owned members only: opaque values and trusted overlays are never
// filtered, and every body is synthetic.
func TestC4bSameWireStripsUnknownSiblings(t *testing.T) {
	const chatBody = `{"model":"build","temperature":0.1234567890123456789,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Synthetic question.","private":1}],"message_extra":2}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","private":true},"extra":3}}],` +
		`"private_root":true}`

	t.Run("chat raw", func(t *testing.T) {
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat}, chatBody)
		if _, err := FreezeRequestBudget(req, 1000); err != nil {
			t.Fatalf("budget: %v", err)
		}
		if _, err := CandidateSourceNeedsTools(req, selectedOptionTarget(t, protocol.OpenAIChat)); err != nil {
			t.Fatalf("tools preflight: %v", err)
		}
		route := selectedOptionTarget(t, protocol.OpenAIChat)
		route.ProviderBody = map[string]json.RawMessage{
			"private_overlay": json.RawMessage(`{"synthetic":true}`),
		}
		selected, err := ValidateSelectedRequestResult(req, route)
		if err != nil {
			t.Fatalf("selected: %v", err)
		}
		if !strings.Contains(strings.Join(selected.Lossy, ","), protocol.LossUnknownField) {
			t.Fatalf("losses = %v, want %s", selected.Lossy, protocol.LossUnknownField)
		}
		for _, unknown := range []string{"private_root", "message_extra", `"extra":3`, `"private":1`} {
			if bytes.Contains(selected.Body, []byte(unknown)) {
				t.Fatalf("unknown sibling leaked: %s", selected.Body)
			}
		}
		for _, want := range []string{"0.1234567890123456789", "Synthetic question.", `"private_overlay":{"synthetic":true}`} {
			if !bytes.Contains(selected.Body, []byte(want)) {
				t.Fatalf("selected body lost %s: %s", want, selected.Body)
			}
		}
	})
}

func TestC4bResponsesSameWireKeepsSealedHistory(t *testing.T) {
	const body = `{"model":"build","max_output_tokens":128,"input":[` +
		`{"type":"reasoning","encrypted_content":"synthetic-sealed","private":1},` +
		`{"type":"additional_tools","role":"developer","id":"at_01","tools":[` +
		`{"type":"function","name":"extra","parameters":{"type":"object"}}]},` +
		`{"type":"message","role":"user","id":"msg_user","content":"Synthetic question.","private":2}],` +
		`"private_root":true}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
	if _, err := FreezeRequestBudget(req, 1000); err != nil {
		t.Fatalf("budget: %v", err)
	}
	if _, err := CandidateSourceNeedsTools(req, responsesPassthroughRoute()); err != nil {
		t.Fatalf("tools preflight: %v", err)
	}
	selected, err := ValidateSelectedRequestResult(req, responsesPassthroughRoute())
	if err != nil {
		t.Fatalf("selected: %v", err)
	}
	if !strings.Contains(strings.Join(selected.Lossy, ","), protocol.LossUnknownField) {
		t.Fatalf("losses = %v, want %s", selected.Lossy, protocol.LossUnknownField)
	}
	raw := string(selected.Body)
	if strings.Contains(raw, "private_root") || strings.Contains(raw, `"private":2`) || strings.Contains(raw, `"private":1`) {
		t.Fatalf("unknown sibling leaked: %s", selected.Body)
	}
	if !strings.Contains(raw, "synthetic-sealed") || !strings.Contains(raw, "at_01") || !strings.Contains(raw, "msg_user") {
		t.Fatalf("sealed history or replay metadata lost: %s", selected.Body)
	}
	if strings.Index(raw, `"additional_tools"`) > strings.Index(raw, `"Synthetic question."`) {
		t.Fatalf("in-conversation declaration position changed: %s", selected.Body)
	}
}

func TestC4bMessagesSameWireStripsUnknownSiblings(t *testing.T) {
	const body = `{"model":"build","max_tokens":64,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Synthetic question.","private":1}],"message_extra":2}],` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object","private":true},"private":3}],` +
		`"private_root":true}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, body)
	if _, err := FreezeRequestBudget(req, 1000); err != nil {
		t.Fatalf("budget: %v", err)
	}
	if _, err := CandidateSourceNeedsTools(req, selectedOptionTarget(t, protocol.AnthropicMessages)); err != nil {
		t.Fatalf("tools preflight: %v", err)
	}
	selected, err := ValidateSelectedRequestResult(req, selectedOptionTarget(t, protocol.AnthropicMessages))
	if err != nil {
		t.Fatalf("selected: %v", err)
	}
	if !strings.Contains(strings.Join(selected.Lossy, ","), protocol.LossUnknownField) {
		t.Fatalf("losses = %v, want %s", selected.Lossy, protocol.LossUnknownField)
	}
	raw := string(selected.Body)
	for _, unknown := range []string{"private_root", "message_extra", `"private":1`, `"private":3`} {
		if strings.Contains(raw, unknown) {
			t.Fatalf("unknown sibling leaked: %s", selected.Body)
		}
	}
	if !strings.Contains(raw, "Synthetic question.") || !strings.Contains(raw, `"private":true`) {
		// The tool schema is opaque and keeps its private key.
		t.Fatalf("content or opaque schema changed: %s", selected.Body)
	}
}

// Raw Chat keeps reasoning_details opaque so the sent body still proves the
// learned-field location. Canonical conversion refuses the same field.
func TestC4bRawChatReasoningDetailsStaysForLearnedRefusal(t *testing.T) {
	const body = `{"model":"build","messages":[` +
		`{"role":"user","content":"Synthetic question."},` +
		`{"role":"assistant","content":"Synthetic answer.","reasoning_details":[{"signature":"synthetic-sig"}]}]}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat}, body)
	selected, err := ValidateSelectedRequestResult(req, selectedOptionTarget(t, protocol.OpenAIChat))
	if err != nil {
		t.Fatalf("selected: %v", err)
	}
	if !bytes.Contains(selected.Body, []byte(`"reasoning_details":[{"signature":"synthetic-sig"}]`)) {
		t.Fatalf("raw Chat lost reasoning_details: %s", selected.Body)
	}
	if !upstream.BodyCarriesFieldAt(selected.Body, upstream.UnknownFieldSignal{
		Field:        upstream.UnknownFieldReasoningDetails,
		Location:     upstream.UnknownFieldLocationAssistantMessage,
		MessageIndex: 1,
	}) {
		t.Fatalf("sent body no longer proves the learned reasoning_details location: %s", selected.Body)
	}

	if _, err := protocol.ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, []byte(body),
		protocol.RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
		t.Fatal("canonical cross-wire conversion accepted reasoning_details")
	}
}

func TestC4bResponsesFileIDRefusalBesideAlternateSource(t *testing.T) {
	for name, body := range map[string]string{
		"image": `{"model":"build","input":[{"role":"user","content":[` +
			`{"type":"input_image","image_url":"https://example.invalid/a.png","file_id":"file_1"}]}]}`,
		"file": `{"model":"build","input":[{"role":"user","content":[` +
			`{"type":"input_file","file_url":"https://example.invalid/a.pdf","file_id":"file_1"}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
			_, budgetErr := FreezeRequestBudget(req, 1000)
			_, selectedErr := ValidateSelectedRequestResult(req, responsesPassthroughRoute())
			if budgetErr == nil && selectedErr == nil {
				t.Fatal("file_id beside an alternate Responses source was accepted")
			}
			if budgetErr != nil {
				wantSelectedCode(t, budgetErr, CodeUnsupportedContent)
			} else {
				wantSelectedCode(t, selectedErr, CodeUnsupportedContent)
			}
			if _, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, []byte(body), protocol.RequestOptions{Strict: true}); err == nil {
				t.Fatal("Responses decoder accepted file_id beside an alternate source")
			}
		})
	}
}

func TestC4bKnownSemanticRefusalsStay(t *testing.T) {
	cases := []struct {
		name     string
		protocol protocol.ID
		body     string
		code     string
	}{
		{"chat web search", protocol.OpenAIChat,
			`{"model":"build","messages":[{"role":"user","content":"hi"}],"web_search_options":{}}`,
			CodeUnsupportedFeature},
		{"responses item reference", protocol.OpenAIResponses,
			`{"model":"build","input":[{"type":"item_reference","id":"private-item"}]}`,
			CodeUnsupportedFeature},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateNativeRequest(configured.RequestContext{Protocol: tc.protocol}, []byte(tc.body))
			var gatewayError *Error
			if err == nil || !asGatewayError(err, &gatewayError) || gatewayError.Code != tc.code {
				t.Fatalf("error = %v, want %s", err, tc.code)
			}
		})
	}
}

func asGatewayError(err error, target **Error) bool {
	for err != nil {
		if gatewayError, ok := err.(*Error); ok {
			*target = gatewayError
			return true
		}
		type unwrapper interface{ Unwrap() error }
		unwrapped, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = unwrapped.Unwrap()
	}
	return false
}
