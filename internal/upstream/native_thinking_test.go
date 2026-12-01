package upstream

import (
	"encoding/json"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func nativeThinkingRoute(api, level string) configured.Route {
	return configured.Route{
		ModelID: "deepseek-v4.1-flash",
		API:     api,
		BaseURL: map[string]string{
			"openai-responses":   "https://api.openai.com/v1",
			"anthropic-messages": "https://api.anthropic.com",
			"gemini":             "https://generativelanguage.googleapis.com/v1beta",
			"ollama":             "http://127.0.0.1:11434",
		}[api],
		UpstreamModel: map[string]string{
			"openai-responses":   "gpt-5.2",
			"anthropic-messages": "claude-opus-4-6",
			"gemini":             "gemini-2.5-flash",
			"ollama":             "gpt-oss:20b",
		}[api],
		Thinking: level,
	}
}

func nativeThinkingBody(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		t.Fatal(err)
	}
	return top
}

// TestResolveThinkingForcedReplacesNativeSourceControls pins the ordering that
// matters on the wire: a forced level is applied after overlays but before any
// source decode, so conflicting client controls are removed without being
// interpreted.
func TestResolveThinkingForcedReplacesNativeSourceControls(t *testing.T) {
	route := nativeThinkingRoute("anthropic-messages", "high")
	body := json.RawMessage(`{"model":"build","max_tokens":32768,` +
		`"messages":[{"role":"user","content":"x"}],` +
		`"thinking":{"type":"enabled","budget_tokens":4096},` +
		`"output_config":{"effort":"medium"}}`)

	cleaned, intent, preserve, err := ResolveThinking(route, protocol.AnthropicMessages, body)
	if err != nil {
		t.Fatal(err)
	}
	if preserve {
		t.Fatalf("a known target must be translated, not preserved")
	}
	top := nativeThinkingBody(t, string(cleaned))
	if _, exists := top["thinking"]; exists {
		t.Fatalf("client thinking survived the forced level: %s", cleaned)
	}
	if _, exists := top["output_config"]; exists {
		t.Fatalf("client effort survived the forced level: %s", cleaned)
	}
	if intent == nil || intent.Effort != "high" || intent.Disabled {
		t.Fatalf("resolved intent = %+v, want high", intent)
	}
}

// TestResolveThinkingNativeOverlayOutranksClient pins overlay > client for a
// native source. The highest configured scope that owns a control supplies the
// whole effective intent, so the client cannot re-enable thinking underneath an
// overlay that turned it off.
func TestResolveThinkingNativeOverlayOutranksClient(t *testing.T) {
	route := nativeThinkingRoute("anthropic-messages", thinking.Follow)
	route.ProviderBody = map[string]json.RawMessage{
		"thinking": json.RawMessage(`{"type":"disabled"}`),
	}
	body := json.RawMessage(`{"model":"build","max_tokens":32768,` +
		`"messages":[{"role":"user","content":"x"}],` +
		`"output_config":{"effort":"high"}}`)

	_, intent, _, err := ResolveThinking(route, protocol.AnthropicMessages, body)
	if err != nil {
		t.Fatal(err)
	}
	if intent == nil || !intent.Disabled {
		t.Fatalf("resolved intent = %+v, want explicit off", intent)
	}

	route.Thinking = "high"
	_, intent, _, err = ResolveThinking(route, protocol.AnthropicMessages, body)
	if err != nil {
		t.Fatal(err)
	}
	if intent == nil || intent.Effort != "high" {
		t.Fatalf("forced level lost to the overlay: %+v", intent)
	}
}

// TestResolveThinkingGeminiOverlayUsesMergedGenerationConfig pins the Gemini
// overlay rule: generationConfig is one top-level overlay value, so a higher
// scope that replaces it also removes any lower thinkingConfig. The merged body
// is the effective source; looking the control up in a lower scope instead
// would resurrect a value the overlay actually removed.
func TestResolveThinkingGeminiOverlayUsesMergedGenerationConfig(t *testing.T) {
	client := json.RawMessage(`{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
	resolve := func(t *testing.T, route configured.Route) (json.RawMessage, *protocol.Reasoning) {
		t.Helper()
		assembled, err := AssembleNativeBodyWithin(route, client, 0)
		if err != nil {
			t.Fatal(err)
		}
		cleaned, intent, _, err := ResolveThinking(route, protocol.Gemini, assembled)
		if err != nil {
			t.Fatal(err)
		}
		return cleaned, intent
	}

	t.Run("higher scope removes the lower control", func(t *testing.T) {
		route := nativeThinkingRoute("gemini", thinking.Follow)
		route.ProviderBody = map[string]json.RawMessage{
			"generationConfig": json.RawMessage(`{"thinkingConfig":{"thinkingBudget":-1}}`),
		}
		route.ModelBody = map[string]json.RawMessage{
			"generationConfig": json.RawMessage(`{"temperature":0.2}`),
		}

		cleaned, intent := resolve(t, route)
		if intent != nil {
			t.Fatalf("resolved intent = %+v, want none: the higher scope removed the lower control", intent)
		}
		raw, exists := nativeThinkingBody(t, string(cleaned))["generationConfig"]
		if !exists {
			t.Fatalf("generationConfig missing from %s", cleaned)
		}
		var generation map[string]json.RawMessage
		if err := json.Unmarshal(raw, &generation); err != nil {
			t.Fatal(err)
		}
		if _, exists := generation["thinkingConfig"]; exists {
			t.Fatalf("lower thinkingConfig survived its scope replacement: %s", cleaned)
		}
	})

	t.Run("higher scope supplies the control", func(t *testing.T) {
		route := nativeThinkingRoute("gemini", thinking.Follow)
		route.ProviderBody = map[string]json.RawMessage{
			"generationConfig": json.RawMessage(`{"thinkingConfig":{"thinkingBudget":0}}`),
		}
		route.EndpointBody = map[string]json.RawMessage{
			"generationConfig": json.RawMessage(`{"thinkingConfig":{"thinkingBudget":4096}}`),
		}

		_, intent := resolve(t, route)
		if intent == nil || intent.BudgetTokens == nil || *intent.BudgetTokens != 4096 {
			t.Fatalf("resolved intent = %+v, want budget 4096", intent)
		}
	})
}
