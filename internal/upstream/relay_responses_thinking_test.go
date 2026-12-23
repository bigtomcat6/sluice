package upstream

import (
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func relayResponsesRoute(level string) configured.Route {
	return configured.Route{
		ModelID: "large", UpstreamModel: "channel/gpt-6.2-sol", API: "openai-responses",
		BaseURL: "https://relay-a.example/v1", Thinking: level,
	}
}

// TestRelayResponsesThinking pins which intents reach a Responses target that
// is neither official nor an exact native row. An explicit effort has the same
// spelling on every Responses wire, so the upstream decides; a budget or an on
// without a level still has no spelling and is refused before send.
func TestRelayResponsesThinking(t *testing.T) {
	chat := func(controls string) (protocol.ID, json.RawMessage) {
		return protocol.OpenAIChat, json.RawMessage(`{"model":"m","messages":[{"role":"user","content":"x"}]` + controls + `}`)
	}
	messages := func(controls string) (protocol.ID, json.RawMessage) {
		return protocol.AnthropicMessages, json.RawMessage(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"x"}]` + controls + `}`)
	}
	responses := func(controls string) (protocol.ID, json.RawMessage) {
		return protocol.OpenAIResponses, json.RawMessage(`{"model":"m","input":"x"` + controls + `}`)
	}
	for _, tc := range []struct {
		name     string
		level    string
		source   func(string) (protocol.ID, json.RawMessage)
		controls string
		effort   string
		disabled bool
		absent   bool
		refused  bool
	}{
		{name: "chat low", source: chat, controls: `,"reasoning_effort":"low"`, effort: "low"},
		{name: "chat high", source: chat, controls: `,"reasoning_effort":"high"`, effort: "high"},
		{name: "chat xhigh", source: chat, controls: `,"reasoning_effort":"xhigh"`, effort: "xhigh"},
		{name: "chat max", source: chat, controls: `,"reasoning_effort":"max"`, effort: "max"},
		{name: "chat none", source: chat, controls: `,"reasoning_effort":"none"`, disabled: true},
		{name: "chat no intent", source: chat, absent: true},
		{name: "chat on without level", source: chat, controls: `,"enable_thinking":true`, refused: true},
		{name: "chat budget", source: chat, controls: `,"thinking":{"type":"enabled","budget_tokens":4096}`, refused: true},
		{name: "messages effort", source: messages, controls: `,"output_config":{"effort":"high"}`, refused: true},
		{name: "forced high over chat", level: "high", source: chat, controls: `,"reasoning_effort":"low"`, effort: "high"},
		{name: "forced max over chat", level: "max", source: chat, effort: "max"},
		{name: "forced off over chat", level: "off", source: chat, controls: `,"reasoning_effort":"high"`, disabled: true},
		{name: "forced high over responses", level: "high", source: responses, controls: `,"reasoning":{"effort":"low"}`, effort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, body := tc.source(tc.controls)
			_, intent, preserve, err := ResolveThinking(relayResponsesRoute(tc.level), source, body)
			if tc.refused {
				var refusal *ThinkingUnsupportedError
				if !errors.As(err, &refusal) {
					t.Fatalf("intent=%+v err=%v, want a typed refusal", intent, err)
				}
				return
			}
			if err != nil || preserve {
				t.Fatalf("err=%v preserve=%v", err, preserve)
			}
			if tc.absent {
				if intent != nil {
					t.Fatalf("intent=%+v, want none", intent)
				}
				return
			}
			if intent == nil || intent.Effort != tc.effort || intent.Disabled != tc.disabled || intent.BudgetTokens != nil {
				t.Fatalf("intent=%+v, want effort=%q disabled=%v", intent, tc.effort, tc.disabled)
			}
		})
	}
}

// TestAdaptiveThinkingTarget pins who may answer without reasoning tokens.
func TestAdaptiveThinkingTarget(t *testing.T) {
	const official, relay = "https://api.openai.com/v1", "https://relay-a.example/v1"
	for _, tc := range []struct {
		api, base, model string
		want             bool
	}{
		{"openai-responses", official, "gpt-6.2-sol", true},
		{"openai-responses", official, "gpt-6.3-astra", true},
		{"openai-responses", official, "gpt-unlisted", true},
		{"openai-compatible", relay, "gpt-6.2-sol", true},
		{"openai-responses", relay, "channel/gpt-6.2-sol", true},
		{"openai-compatible", relay, "a/b/gpt-6.3-astra", true},
		{"openai-responses", relay, "channel/gpt-6-1-sol", true},
		{"openai-compatible", relay, "gpt-5-6-terra", true},
		{"openai-compatible", relay, "gpt-6-9-sol", false},
		{"openai-compatible", relay, "gpt-unlisted", false},
		{"openai-compatible", relay, "gpt-6.2-sol/other", false},
		{"openai-compatible", relay, "deepseek-v4.1-flash", false},
	} {
		route := configured.Route{API: tc.api, BaseURL: tc.base, UpstreamModel: tc.model}
		if got := IsAdaptiveThinkingTarget(route); got != tc.want {
			t.Errorf("%s %s = %v, want %v", tc.base, tc.model, got, tc.want)
		}
	}
}
