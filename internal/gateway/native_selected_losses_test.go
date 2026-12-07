package gateway

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

func carryRequestWithin(t *testing.T, body string, records map[string]reasoningcarry.Record) ValidatedRequest {
	t.Helper()
	req := selectedChatRequestWithin(t, body, requestbudget.Limits{HardCap: int64(len(body)) + 64})
	req.Carry = &ReasoningCarryRequest{records: records}
	return req
}

func TestSelectedNativeSameWireKeepsGoCodecPath(t *testing.T) {
	body := `{"model":"build","max_tokens":64,"messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_a","name":"f","input":{"precise":1.2300e+45}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_a","content":"ok"}]}]}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, body)
	out, losses, err := selectedOptionBody(t, req, selectedOptionTarget(t, protocol.AnthropicMessages), true, nil)
	if err != nil {
		t.Fatalf("same-wire conversion: %v", err)
	}
	// A same-protocol Messages request keeps its exact wire spelling through
	// the audited Go codec path: source field order and exact raw argument
	// bytes are not reserialized.
	want := `{"model":"claude-opus-4-6","max_tokens":64,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"go"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_a","name":"f","input":{"precise":1.2300e+45}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_a","content":"ok"}]}],"stream":false}`
	if string(out) != want {
		t.Fatalf("same-wire body = %s, want Go codec path output %s", out, want)
	}
	if len(losses) != 0 {
		t.Fatalf("same-wire losses = %v, want none", losses)
	}
}

// TestSelectedNativeCrossWireStillUsesRustOperation pins that a cross-wire pair
// stays on the linked Rust request operation even though recognized same-wire
// pairs now take the Go codec path.
func TestSelectedNativeCrossWireStillUsesRustOperation(t *testing.T) {
	body := `{"model":"build","messages":[{"role":"user","content":"go"}]}`
	req := selectedChatRequest(t, body)
	route := selectedOptionTarget(t, protocol.AnthropicMessages)
	out, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err != nil {
		t.Fatalf("cross-wire conversion: %v", err)
	}
	// A plain Chat body carries no thinking control, so the frozen intent is
	// nil and the gateway's cross-wire inputs are exactly these options and the
	// assembled source body.
	options := selectedConversationOptions(req, route, protocol.AnthropicMessages, nil, true, nil)
	assembled, err := upstream.AssembleNativeSourceBodyWithin(route, req.Body, req.bodyLimits().HardCapLimit())
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	converted, err := decisions.ConvertRequest(protocol.OpenAIChat, protocol.AnthropicMessages, assembled, options, nil)
	if err != nil {
		t.Fatalf("linked conversion: %v", err)
	}
	defer converted.Release()
	if !bytes.Equal(out, converted.Body) {
		t.Fatalf("cross-wire body does not match the linked Rust conversion\ngw=%s\nrs=%s", out, converted.Body)
	}
	// The same-wire Go codec path emits the source field order; if a cross-wire
	// pair were routed there, its body would equal this one.
	goOptions := selectedProtocolRequestOptions(options)
	decoded, _, derr := protocol.DecodeRequestWithin(protocol.OpenAIChat, assembled, goOptions, req.bodyLimits().HardCapLimit())
	if derr != nil {
		t.Fatalf("go decode: %v", derr)
	}
	goBody, _, gerr := protocol.EncodeRequestWithin(protocol.AnthropicMessages, decoded, goOptions, req.bodyLimits().HardCapLimit())
	if gerr != nil {
		t.Fatalf("go encode: %v", gerr)
	}
	if bytes.Equal(out, goBody) {
		t.Fatalf("cross-wire pair used the same-wire Go codec path")
	}
	if len(losses) != 0 {
		t.Fatalf("cross-wire losses = %v, want none", losses)
	}
}

// TestSelectedCarrySerializedOverflowRetainsCompletedRestoreLosses pins the
// link between the restore loss bits and the typed serialized overflow: the
// admitted body fits its cap, the foreign restore completes (recording
// thinking_signature), and the encoded target body then fails the cap. The
// gateway still refuses with 413-style CodeBodyTooLarge and no sendable body,
// but the completed restore loss survives.
func TestSelectedCarrySerializedOverflowRetainsCompletedRestoreLosses(t *testing.T) {
	route := carryTestRoute(t, protocol.Ollama)
	raw := `{"model":"build","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`
	req := carryRequestWithin(t, raw, map[string]reasoningcarry.Record{
		"rep_a": {
			Replacement: "rep_a", Original: "call_a", Round: "r1", BeforeCall: 0,
			Issuer: carryIssuer(route),
			Items: []reasoningcarry.Item{
				{ID: "rs_a", Summary: strings.Repeat("s", 512), Ciphertext: "cipherA"},
			},
		},
	})
	out, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err == nil || out != nil {
		t.Fatalf("overflow admitted: %s", out)
	}
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeBodyTooLarge {
		t.Fatalf("overflow error = %v, want %s", err, CodeBodyTooLarge)
	}
	if want := []string{protocol.LossThinkingSignature}; !reflect.DeepEqual(losses, want) {
		t.Fatalf("post-restore overflow losses = %v, want %v", losses, want)
	}
}
