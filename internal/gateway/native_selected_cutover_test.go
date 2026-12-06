package gateway

import (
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

// TestSelectedNativeLongTopLevelKeyKeepsTheGoCategory pins the admitted input
// boundary: Go has no per-key byte cap, so a long unknown top-level key must
// reach the selected conversion and keep the unsupported-feature category
// instead of becoming an invalid body at the Rust snapshot.
func TestSelectedNativeLongTopLevelKeyKeepsTheGoCategory(t *testing.T) {
	key := strings.Repeat("0", 257)
	raw := `{"model":"build","` + key + `":0,"messages":[{"role":"user","content":"x","":""}]}`
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.Ollama}, raw)
	_, _, err := selectedOptionBody(t, req, selectedOptionTarget(t, protocol.OpenAIChat), true, nil)
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeUnsupportedFeature {
		t.Fatalf("long top-level key error = %v, want %s", err, CodeUnsupportedFeature)
	}
}
