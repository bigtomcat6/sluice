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

// TestSelectedNativeOversizedConversionIsRefusedBeforeSend pins the production
// seam's typed size boundary: a body admitted at the hard cap may still expand
// past it during target encoding, and that outcome must stay the existing
// body_too_large refusal instead of reaching validation or a send.
func TestSelectedNativeOversizedConversionIsRefusedBeforeSend(t *testing.T) {
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"x"}]}`)
	// The admitted body exactly fills the bound; the Anthropic target adds its
	// required max_tokens and content wrapper, so the encoded body must exceed
	// it and be refused by the conversion itself.
	req := selectedChatRequestWithin(t, string(raw), requestbudget.Limits{HardCap: int64(len(raw))})
	route := selectedOptionTarget(t, protocol.AnthropicMessages)

	body, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err == nil || body != nil || losses != nil {
		t.Fatalf("over-cap conversion admitted: body=%s losses=%v", body, losses)
	}
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeBodyTooLarge {
		t.Fatalf("over-cap conversion error = %v, want %s", err, CodeBodyTooLarge)
	}
}

// TestSelectedNativeLongTopLevelKeyIsToleratedAndStripped pins the admitted
// input boundary: Go has no per-key byte cap, so a long unknown top-level key
// must reach the selected conversion. The unknown top-level key and its
// empty-key message sibling are stripped from the outbound request, while the
// known conversation and target envelope survive.
func TestSelectedNativeLongTopLevelKeyIsToleratedAndStripped(t *testing.T) {
	key := strings.Repeat("0", 257)
	raw := `{"model":"build","` + key + `":0,"messages":[{"role":"user","content":"x","":""}]}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.Ollama}, raw)
	body, _, err := selectedOptionBody(t, req, selectedOptionTarget(t, protocol.OpenAIChat), true, nil)
	if err != nil {
		t.Fatalf("long top-level key was rejected: %v", err)
	}
	if bytes.Contains(body, []byte(key)) || bytes.Contains(body, []byte(`"":`)) {
		t.Fatalf("unknown field reached the target: %s", body)
	}
	selectedOptionJSONEqual(t, string(body),
		`{"messages":[{"content":"x","role":"user"}],"model":"wire-chat","stream":true,"stream_options":{"include_usage":true}}`)
}
