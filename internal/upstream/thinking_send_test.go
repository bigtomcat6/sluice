package upstream

import (
	"bytes"
	"encoding/json"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// TestAssembleChatThinkingSendRequirement pins the tri-state that must travel with a
// selected Chat body. It comes from the same forced/overlay/client precedence
// as assembly and is never inferred later by the relay.
func TestAssembleChatThinkingSendRequirement(t *testing.T) {
	exact := policyRoute(thinking.Follow)
	generic := configured.Route{
		UpstreamModel: "wire",
		API:           "openai-compatible",
		BaseURL:       "https://unknown.example.invalid/v1",
		ModelID:       "deepseek-v4.1-flash",
		Thinking:      thinking.Follow,
	}
	template := policyChatTemplateRoute()

	for _, tc := range []struct {
		name  string
		route configured.Route
		raw   string
		want  ThinkingSendRequirement
	}{
		{"forced high replaces client off", policyRoute("high"),
			`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"none"}`, ThinkingSendRequired},
		{"forced off replaces client high", policyRoute("off"),
			`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high"}`, ThinkingSendNotRequired},
		{"exact target default-on without client intent", exact,
			`{"model":"build","messages":[{"role":"user","content":"x"}]}`, ThinkingSendRequired},
		{"exact target explicit off", exact,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"none"}`, ThinkingSendNotRequired},
		{"exact target client on without level", exact,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled"}}`, ThinkingSendRequired},
		{"template target defaults on", template,
			`{"model":"build","messages":[{"role":"user","content":"x"}]}`, ThinkingSendRequired},
		{"template target explicit off", template,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"chat_template_kwargs":{"thinking":false}}`, ThinkingSendNotRequired},
		{"passthrough target without intent stays unset", generic,
			`{"model":"build","messages":[{"role":"user","content":"x"}]}`, ThinkingSendUnset},
		{"passthrough target client on", generic,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"enable_thinking":true}`, ThinkingSendRequired},
		{"passthrough target client max", generic,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"max"}`, ThinkingSendRequired},
		{"passthrough target client off", generic,
			`{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"disabled"}}`, ThinkingSendNotRequired},
		{"overlay off outranks client high", func() configured.Route {
			route := exact
			route.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"disabled"}`)}
			return route
		}(), `{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high"}`, ThinkingSendNotRequired},
		{"forced high outranks overlay off", func() configured.Route {
			route := policyRoute("high")
			route.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"disabled"}`)}
			return route
		}(), `{"model":"build","messages":[{"role":"user","content":"x"}]}`, ThinkingSendRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.raw)
			_, got, err := AssembleBodyWithThinkingRequirementWithin(tc.route, raw, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("requirement = %v, want %v", got, tc.want)
			}
			if !bytes.Equal(raw, []byte(tc.raw)) {
				t.Fatalf("assembly mutated its input: %s", raw)
			}
		})
	}
}

func TestAssembleChatThinkingSendRequirementRejectsUnrepresentableFollowIntent(t *testing.T) {
	route := policyRoute(thinking.Follow)
	_, _, err := AssembleBodyWithThinkingRequirementWithin(route, json.RawMessage(
		`{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled","budget_tokens":4096}}`), 0)
	if refusal := policyError(t, err); refusal.Field != "thinking.budget_tokens" {
		t.Fatalf("field = %q, want thinking.budget_tokens", refusal.Field)
	}
}

// TestResolveThinkingMessageEnabledNeedsBudget keeps the Messages source strict:
// thinking.type=enabled without a positive budget is malformed, not an
// on-without-level intent that may be silently repaired into another target's
// switch.
func TestResolveThinkingMessageEnabledNeedsBudget(t *testing.T) {
	route := nativeThinkingRoute("anthropic-messages", thinking.Follow)
	_, _, _, err := ResolveThinking(route, protocol.AnthropicMessages, json.RawMessage(
		`{"model":"build","max_tokens":32768,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled"}}`))
	if refusal := policyError(t, err); refusal.Field != "thinking.budget_tokens" {
		t.Fatalf("field = %q, want thinking.budget_tokens", refusal.Field)
	}
}
