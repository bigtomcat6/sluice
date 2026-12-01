package upstream

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const officialChatBase = "https://api.openai.com/v1"

func officialChatRoute(model, thinking string) configured.Route {
	return configured.Route{
		ModelID:       model,
		UpstreamModel: model,
		API:           "openai-compatible",
		BaseURL:       officialChatBase,
		Thinking:      thinking,
	}
}

func officialResponsesRoute(model, thinking string) configured.Route {
	return configured.Route{
		ModelID:       model,
		UpstreamModel: model,
		API:           "openai-responses",
		BaseURL:       officialChatBase,
		Thinking:      thinking,
	}
}

func officialTop(t *testing.T, body json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode body: %v (%s)", err, body)
	}
	return top
}

func officialString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode string: %v (%s)", err, raw)
	}
	return value
}

func requireThinkingRefusal(t *testing.T, err error) {
	t.Helper()
	var refusal *ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a typed thinking refusal", err)
	}
}

const officialChatToolBody = `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]}`

func TestOfficialChatForcedPolicy(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		thinking string
		body     string
		want     string
		refuse   bool
	}{
		{name: "high", model: "gpt-5.4", thinking: "high", want: "high"},
		{name: "off allowed", model: "gpt-5.4", thinking: "off", want: "none"},
		{name: "on maps high", model: "gpt-6.1-terra", thinking: "on", want: "high"},
		{name: "medium", model: "gpt-6.1-terra", thinking: "medium", want: "medium"},
		{name: "max supported", model: "gpt-6.1-terra", thinking: "max", want: "max"},
		{name: "max follow rejected when forced", model: "gpt-6.2-astra", thinking: "max", refuse: true},
		{name: "max unsupported", model: "gpt-5.5", thinking: "max", refuse: true},
		{name: "off unsupported", model: "gpt-6.2-astra", thinking: "off", refuse: true},
		{name: "tools need none", model: "gpt-5.4", thinking: "high", body: officialChatToolBody, refuse: true},
		{name: "tools none allowed", model: "gpt-5.4", thinking: "off", body: officialChatToolBody, want: "none"},
		{name: "chat tools unsupported", model: "gpt-6.1-terra", thinking: "on", body: officialChatToolBody, refuse: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`
			}
			out, _, err := AssembleBodyWithThinkingRequirementWithin(officialChatRoute(tc.model, tc.thinking), json.RawMessage(body), 1<<20)
			if tc.refuse {
				requireThinkingRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			top := officialTop(t, out)
			if got := officialString(t, top["reasoning_effort"]); got != tc.want {
				t.Fatalf("reasoning_effort = %q, want %q (%s)", got, tc.want, out)
			}
			for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
				if _, exists := top[key]; exists {
					t.Fatalf("official Chat sent %q (%s)", key, out)
				}
			}
		})
	}
}

func TestOfficialChatParameters(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"max_tokens":77,"n":1,"temperature":0.5}`
	out, _, err := AssembleBodyWithThinkingRequirementWithin(officialChatRoute("gpt-5.4", "high"), json.RawMessage(body), 1<<20)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	top := officialTop(t, out)
	if _, exists := top["max_tokens"]; exists {
		t.Fatalf("official Chat kept max_tokens (%s)", out)
	}
	if raw, exists := top["max_completion_tokens"]; !exists || string(raw) != "77" {
		t.Fatalf("max_completion_tokens = %s, want 77 (%s)", raw, out)
	}
	if _, exists := top["n"]; exists {
		t.Fatalf("official Chat kept n:1 (%s)", out)
	}
	if raw, exists := top["temperature"]; !exists || string(raw) != "0.5" {
		t.Fatalf("temperature = %s, want 0.5 (%s)", raw, out)
	}
	if _, exists := top["thinking"]; exists {
		t.Fatalf("official Chat sent thinking (%s)", out)
	}

	// An existing max_completion_tokens value keeps its bytes.
	body = `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"max_completion_tokens":88}`
	out, _, err = AssembleBodyWithThinkingRequirementWithin(officialChatRoute("gpt-5.4", "high"), json.RawMessage(body), 1<<20)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	top = officialTop(t, out)
	if raw := top["max_completion_tokens"]; string(raw) != "88" {
		t.Fatalf("max_completion_tokens = %s, want 88 (%s)", raw, out)
	}

	// A non-official target keeps its exact bytes.
	other := officialChatRoute("gpt-5.4", "high")
	other.BaseURL = "https://api.openai.com/v1.evil"
	out, _, err = AssembleBodyWithThinkingRequirementWithin(other, json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"max_tokens":77,"n":1}`), 1<<20)
	if err != nil {
		t.Fatalf("assemble non-official: %v", err)
	}
	top = officialTop(t, out)
	if raw, exists := top["max_tokens"]; !exists || string(raw) != "77" {
		t.Fatalf("non-official target changed max_tokens (%s)", out)
	}
	if _, exists := top["max_completion_tokens"]; exists {
		t.Fatalf("non-official target normalized the limit (%s)", out)
	}
	if raw, exists := top["n"]; !exists || string(raw) != "1" {
		t.Fatalf("non-official target changed n (%s)", out)
	}
}

// TestOfficialChatOverlayNormalization proves the limit and control rewrite
// runs after configured overlays: an overlay limit is renamed, an overlay
// thinking switch is replaced by the forced level, and neither legacy spelling
// survives.
func TestOfficialChatOverlayNormalization(t *testing.T) {
	route := officialChatRoute("gpt-5.4", "high")
	route.ProviderBody = map[string]json.RawMessage{
		"max_tokens": json.RawMessage("123"),
		"thinking":   json.RawMessage(`{"type":"disabled"}`),
	}
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`
	out, _, err := AssembleBodyWithThinkingRequirementWithin(route, json.RawMessage(body), 1<<20)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	top := officialTop(t, out)
	if raw, exists := top["max_completion_tokens"]; !exists || string(raw) != "123" {
		t.Fatalf("max_completion_tokens = %s, want overlay value 123 (%s)", raw, out)
	}
	for _, key := range []string{"max_tokens", "thinking"} {
		if _, exists := top[key]; exists {
			t.Fatalf("official Chat kept %q (%s)", key, out)
		}
	}
	if raw := top["reasoning_effort"]; officialString(t, raw) != "high" {
		t.Fatalf("reasoning_effort = %s, want high (%s)", raw, out)
	}
}

func TestOfficialChatFollowPolicy(t *testing.T) {
	tests := []struct {
		name   string
		model  string
		body   string
		want   string
		refuse bool
		absent bool
	}{
		{name: "effort passthrough", model: "gpt-5.4", body: `,"reasoning_effort":"xhigh"`, want: "xhigh"},
		{name: "max supported", model: "gpt-6.1-terra", body: `,"reasoning_effort":"max"`, want: "max"},
		{name: "max follow passthrough", model: "gpt-6.2-astra", body: `,"reasoning_effort":"max"`, want: "max"},
		{name: "max unsupported", model: "gpt-5.5", body: `,"reasoning_effort":"max"`, refuse: true},
		{name: "none unsupported", model: "gpt-6.2-astra", body: `,"reasoning_effort":"none"`, refuse: true},
		{name: "on maps high", model: "gpt-5.4", body: `,"thinking":{"type":"enabled"}`, want: "high"},
		{name: "off spells none", model: "gpt-5.4", body: `,"thinking":{"type":"disabled"}`, want: "none"},
		{name: "no intent stays absent", model: "gpt-6.1-terra", body: ``, absent: true},
		{name: "unlisted model passes max", model: "gpt-9-preview", body: `,"reasoning_effort":"max"`, want: "max"},
		{name: "tools default none allowed", model: "gpt-5.4", body: `,"tools":[{"type":"function","function":{"name":"f"}}]`, absent: true},
		{name: "tools default medium refused", model: "gpt-6.1-terra", body: `,"tools":[{"type":"function","function":{"name":"f"}}]`, refuse: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + tc.body + `}`
			out, _, err := AssembleBodyWithThinkingRequirementWithin(officialChatRoute(tc.model, "follow"), json.RawMessage(body), 1<<20)
			if tc.refuse {
				requireThinkingRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			top := officialTop(t, out)
			raw, exists := top["reasoning_effort"]
			if tc.absent {
				if exists {
					t.Fatalf("reasoning_effort = %s, want absent (%s)", raw, out)
				}
				return
			}
			if !exists {
				t.Fatalf("reasoning_effort absent, want %q (%s)", tc.want, out)
			}
			if got := officialString(t, raw); got != tc.want {
				t.Fatalf("reasoning_effort = %q, want %q (%s)", got, tc.want, out)
			}
		})
	}
}

func TestOfficialResponsesResolve(t *testing.T) {
	chatBody := func(extra string) json.RawMessage {
		return json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + extra + `}`)
	}
	responsesBody := func(extra string) json.RawMessage {
		return json.RawMessage(`{"model":"client","input":"hi","stream":false` + extra + `}`)
	}
	tests := []struct {
		name        string
		route       configured.Route
		source      protocol.ID
		body        json.RawMessage
		refuse      bool
		effort      string
		disabled    bool
		absent      bool
		requirement ThinkingSendRequirement
	}{
		{
			name:   "Chat source without intent is refused",
			route:  officialResponsesRoute("gpt-5.4", "follow"),
			source: protocol.OpenAIChat,
			body:   chatBody(""),
			refuse: true,
		},
		{
			name:   "Chat source high is refused",
			route:  officialResponsesRoute("gpt-5.4", "follow"),
			source: protocol.OpenAIChat,
			body:   chatBody(`,"reasoning_effort":"high"`),
			refuse: true,
		},
		{
			name:        "Chat source none is allowed",
			route:       officialResponsesRoute("gpt-5.4", "follow"),
			source:      protocol.OpenAIChat,
			body:        chatBody(`,"reasoning_effort":"none"`),
			disabled:    true,
			requirement: ThinkingSendNotRequired,
		},
		{
			name:        "forced off is allowed for Chat source",
			route:       officialResponsesRoute("gpt-5.4", "off"),
			source:      protocol.OpenAIChat,
			body:        chatBody(""),
			disabled:    true,
			requirement: ThinkingSendNotRequired,
		},
		{
			name:   "forced high is refused for Chat source",
			route:  officialResponsesRoute("gpt-5.4", "high"),
			source: protocol.OpenAIChat,
			body:   chatBody(""),
			refuse: true,
		},
		{
			name:        "Responses source high passes",
			route:       officialResponsesRoute("gpt-5.4", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(`,"reasoning":{"effort":"high"}`),
			effort:      "high",
			requirement: ThinkingSendRequired,
		},
		{
			name:        "Responses source max supported",
			route:       officialResponsesRoute("gpt-6.1-terra", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(`,"reasoning":{"effort":"max"}`),
			effort:      "max",
			requirement: ThinkingSendRequired,
		},
		{
			name:   "Responses source max unsupported",
			route:  officialResponsesRoute("gpt-5.5", "follow"),
			source: protocol.OpenAIResponses,
			body:   responsesBody(`,"reasoning":{"effort":"max"}`),
			refuse: true,
		},
		{
			name:   "forced max follow is refused",
			route:  officialResponsesRoute("gpt-6.2-astra", "max"),
			source: protocol.OpenAIResponses,
			body:   responsesBody(`,"reasoning":{"effort":"high"}`),
			refuse: true,
		},
		{
			name:        "Responses source keeps max follow",
			route:       officialResponsesRoute("gpt-6.2-astra", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(`,"reasoning":{"effort":"max"}`),
			effort:      "max",
			requirement: ThinkingSendRequired,
		},
		{
			name:        "Responses source no intent medium default",
			route:       officialResponsesRoute("gpt-6.1-terra", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(""),
			absent:      true,
			requirement: ThinkingSendRequired,
		},
		{
			name:        "Responses source no intent none default",
			route:       officialResponsesRoute("gpt-5.4", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(""),
			absent:      true,
			requirement: ThinkingSendNotRequired,
		},
		{
			name:        "unlisted Responses source no intent is unknown",
			route:       officialResponsesRoute("gpt-9-preview", "follow"),
			source:      protocol.OpenAIResponses,
			body:        responsesBody(""),
			absent:      true,
			requirement: ThinkingSendUnset,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, intent, preserve, err := ResolveThinking(tc.route, tc.source, tc.body)
			if tc.refuse {
				requireThinkingRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if preserve {
				t.Fatal("official target preserved the source control")
			}
			top := officialTop(t, out)
			for _, key := range []string{"reasoning", "reasoning_effort", "thinking", "enable_thinking"} {
				if _, exists := top[key]; exists {
					t.Fatalf("official target kept %q (%s)", key, out)
				}
			}
			if tc.absent {
				if intent != nil {
					t.Fatalf("intent = %+v, want none", intent)
				}
			} else if intent == nil || strings.ToLower(intent.Effort) != tc.effort {
				t.Fatalf("intent = %+v, want effort %q", intent, tc.effort)
			}
			got, official := OfficialSendRequirement(tc.route, protocol.OpenAIResponses, intent)
			if !official {
				t.Fatal("official Responses target was not recognized")
			}
			if got != tc.requirement {
				t.Fatalf("requirement = %v, want %v", got, tc.requirement)
			}
		})
	}
}

// officialTableModels is the Task VI model table. The rule values themselves
// are pinned independently in the catalog package; this list keeps the wire
// behavior tests hand-written per model.
var officialTableModels = []string{
	"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-astra",
	"gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol",
	"gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.5", "gpt-5.4",
}

func officialAssembleChat(t *testing.T, model, level, extra string) (map[string]json.RawMessage, ThinkingSendRequirement, error) {
	t.Helper()
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + extra + `}`
	out, requirement, err := AssembleBodyWithThinkingRequirementWithin(officialChatRoute(model, level), json.RawMessage(body), 1<<20)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	return officialTop(t, out), requirement, nil
}

func requireOfficialChatEffort(t *testing.T, top map[string]json.RawMessage, want string) {
	t.Helper()
	raw, exists := top["reasoning_effort"]
	if !exists {
		t.Fatalf("reasoning_effort absent, want %q", want)
	}
	if got := officialString(t, raw); got != want {
		t.Fatalf("reasoning_effort = %q, want %q", got, want)
	}
	for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
		if _, exists := top[key]; exists {
			t.Fatalf("official Chat sent %q", key)
		}
	}
}

// TestOfficialChatTableBehavior drives every table model through the Chat
// policy cells that differ by row: none, max, tools and the model default.
func TestOfficialChatTableBehavior(t *testing.T) {
	const tools = `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]`
	for _, model := range officialTableModels {
		rule, known := thinking.OfficialModelRule(model)
		if !known {
			t.Fatalf("%s is missing from the official table", model)
		}
		t.Run(model, func(t *testing.T) {
			t.Run("forced off", func(t *testing.T) {
				top, requirement, err := officialAssembleChat(t, model, "off", "")
				if !rule.None {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "none")
				if requirement != ThinkingSendNotRequired {
					t.Fatalf("requirement = %v, want NotRequired", requirement)
				}
			})

			t.Run("forced high", func(t *testing.T) {
				top, requirement, err := officialAssembleChat(t, model, "high", "")
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "high")
				if requirement != ThinkingSendRequired {
					t.Fatalf("requirement = %v, want Required", requirement)
				}
			})

			t.Run("forced high with tools", func(t *testing.T) {
				_, _, err := officialAssembleChat(t, model, "high", tools)
				requireThinkingRefusal(t, err)
			})

			t.Run("forced off with tools", func(t *testing.T) {
				top, _, err := officialAssembleChat(t, model, "off", tools)
				if rule.ChatTools == thinking.OfficialChatToolsUnsupported {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "none")
			})

			t.Run("forced max", func(t *testing.T) {
				top, _, err := officialAssembleChat(t, model, "max", "")
				if rule.Max != thinking.OfficialMaxSupported {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "max")
			})

			t.Run("follow no intent", func(t *testing.T) {
				top, requirement, err := officialAssembleChat(t, model, "follow", "")
				if err != nil {
					t.Fatal(err)
				}
				if _, exists := top["reasoning_effort"]; exists {
					t.Fatalf("follow no intent injected a control: %v", top)
				}
				want := ThinkingSendRequired
				if rule.DefaultEffort == thinking.OfficialDefaultNone {
					want = ThinkingSendNotRequired
				}
				if requirement != want {
					t.Fatalf("requirement = %v, want %v", requirement, want)
				}
			})

			t.Run("follow no intent with tools", func(t *testing.T) {
				top, _, err := officialAssembleChat(t, model, "follow", tools)
				if rule.ChatTools == thinking.OfficialChatToolsUnsupported {
					requireThinkingRefusal(t, err)
					return
				}
				if rule.DefaultEffort != thinking.OfficialDefaultNone {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, exists := top["reasoning_effort"]; exists {
					t.Fatalf("follow no intent injected a control: %v", top)
				}
			})

			t.Run("follow off", func(t *testing.T) {
				top, _, err := officialAssembleChat(t, model, "follow", `,"reasoning_effort":"none"`)
				if !rule.None {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "none")
			})

			t.Run("follow high with tools", func(t *testing.T) {
				_, _, err := officialAssembleChat(t, model, "follow", `,"reasoning_effort":"high"`+tools)
				requireThinkingRefusal(t, err)
			})

			t.Run("follow max", func(t *testing.T) {
				top, _, err := officialAssembleChat(t, model, "follow", `,"reasoning_effort":"max"`)
				if rule.Max == thinking.OfficialMaxUnsupported {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				requireOfficialChatEffort(t, top, "max")
			})
		})
	}
}

func officialResponsesBody(extra string) json.RawMessage {
	return json.RawMessage(`{"model":"client","input":"hi","stream":false` + extra + `}`)
}

// TestOfficialResponsesTableBehavior drives every table model through the
// Responses cells. Chat is never allowed to reach this official target without
// an explicit off, regardless of the model's own default.
func TestOfficialResponsesTableBehavior(t *testing.T) {
	for _, model := range officialTableModels {
		rule, known := thinking.OfficialModelRule(model)
		if !known {
			t.Fatalf("%s is missing from the official table", model)
		}
		route := officialResponsesRoute(model, "follow")
		t.Run(model, func(t *testing.T) {
			t.Run("forced off", func(t *testing.T) {
				forced := route
				forced.Thinking = "off"
				_, intent, _, err := ResolveThinking(forced, protocol.OpenAIResponses, officialResponsesBody(""))
				if !rule.None {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || !intent.Disabled {
					t.Fatalf("intent = %+v, want disabled", intent)
				}
			})

			t.Run("forced max", func(t *testing.T) {
				forced := route
				forced.Thinking = "max"
				_, intent, _, err := ResolveThinking(forced, protocol.OpenAIResponses, officialResponsesBody(""))
				if rule.Max != thinking.OfficialMaxSupported {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || intent.Effort != "max" {
					t.Fatalf("intent = %+v, want max", intent)
				}
			})

			t.Run("follow no intent", func(t *testing.T) {
				_, intent, _, err := ResolveThinking(route, protocol.OpenAIResponses, officialResponsesBody(""))
				if err != nil {
					t.Fatal(err)
				}
				if intent != nil {
					t.Fatalf("intent = %+v, want none", intent)
				}
				want := ThinkingSendRequired
				if rule.DefaultEffort == thinking.OfficialDefaultNone {
					want = ThinkingSendNotRequired
				}
				got, official := OfficialSendRequirement(route, protocol.OpenAIResponses, intent)
				if !official || got != want {
					t.Fatalf("requirement = %v official=%v, want %v", got, official, want)
				}
			})

			t.Run("follow high", func(t *testing.T) {
				_, intent, _, err := ResolveThinking(route, protocol.OpenAIResponses, officialResponsesBody(`,"reasoning":{"effort":"high"}`))
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || intent.Effort != "high" {
					t.Fatalf("intent = %+v, want high", intent)
				}
			})

			t.Run("follow off", func(t *testing.T) {
				_, intent, _, err := ResolveThinking(route, protocol.OpenAIResponses, officialResponsesBody(`,"reasoning":{"effort":"none"}`))
				if !rule.None {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || !intent.Disabled {
					t.Fatalf("intent = %+v, want disabled", intent)
				}
			})

			t.Run("follow max", func(t *testing.T) {
				_, intent, _, err := ResolveThinking(route, protocol.OpenAIResponses, officialResponsesBody(`,"reasoning":{"effort":"max"}`))
				if rule.Max == thinking.OfficialMaxUnsupported {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || intent.Effort != "max" {
					t.Fatalf("intent = %+v, want max", intent)
				}
			})

			t.Run("chat source explicit none", func(t *testing.T) {
				body := json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"reasoning_effort":"none"}`)
				_, intent, _, err := ResolveThinking(route, protocol.OpenAIChat, body)
				if !rule.None {
					requireThinkingRefusal(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if intent == nil || !intent.Disabled {
					t.Fatalf("intent = %+v, want disabled", intent)
				}
			})

			t.Run("chat source high", func(t *testing.T) {
				body := json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"reasoning_effort":"high"}`)
				_, _, _, err := ResolveThinking(route, protocol.OpenAIChat, body)
				requireThinkingRefusal(t, err)
			})

			t.Run("chat source no intent", func(t *testing.T) {
				body := json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`)
				_, _, _, err := ResolveThinking(route, protocol.OpenAIChat, body)
				requireThinkingRefusal(t, err)
			})
		})
	}
}

// officialChatHistoryBody is a tool-call/result history without a tools
// definition. The official Chat capability gate must see this as a tool request
// because the official wire rejects a tool message that has no definitions too.
const officialChatHistoryBody = `{"model":"client","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}],"stream":false`

// TestOfficialChatToolHistoryGate covers the tool gate inputs and the unlisted
// model fallback: definitions or call/result history both count, an unlisted
// model cannot prove its omitted default, and only explicit none passes with tools.
func TestOfficialChatToolHistoryGate(t *testing.T) {
	const definitions = `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]`
	tests := []struct {
		name   string
		model  string
		level  string
		body   string
		refuse bool
		absent bool
		effort string
	}{
		{
			name: "history only unsupported tools", model: "gpt-6.1-terra", level: "off",
			body: officialChatHistoryBody + `,"reasoning_effort":"none"}`, refuse: true,
		},
		{
			name: "history only none-only none", model: "gpt-6-sol", level: "follow",
			body: officialChatHistoryBody + `,"reasoning_effort":"none"}`, effort: "none",
		},
		{
			name: "history only none-only omitted default", model: "gpt-6-sol", level: "follow",
			body: officialChatHistoryBody + `}`, refuse: true,
		},
		{
			name: "definitions unlisted omitted", model: "gpt-9-preview", level: "follow",
			body: `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + definitions + `}`, refuse: true,
		},
		{
			name: "definitions unlisted none", model: "gpt-9-preview", level: "follow",
			body: `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + definitions + `,"reasoning_effort":"none"}`, effort: "none",
		},
		{
			name: "definitions unlisted high", model: "gpt-9-preview", level: "follow",
			body: `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + definitions + `,"reasoning_effort":"high"}`, refuse: true,
		},
		{
			name: "history unlisted omitted", model: "gpt-9-preview", level: "follow",
			body: officialChatHistoryBody + `}`, refuse: true,
		},
		{
			name: "history unlisted none", model: "gpt-9-preview", level: "follow",
			body: officialChatHistoryBody + `,"reasoning_effort":"none"}`, effort: "none",
		},
		{
			name: "history unlisted unfamiliar", model: "gpt-9-preview", level: "follow",
			body: officialChatHistoryBody + `,"reasoning_effort":"future-level"}`, refuse: true,
		},
		{
			name: "tool-free unlisted omitted", model: "gpt-9-preview", level: "follow",
			body: `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`, absent: true,
		},
		{
			name: "tool-free unlisted value", model: "gpt-9-preview", level: "follow",
			body: `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"reasoning_effort":"future-level"}`, effort: "future-level",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := AssembleBodyWithThinkingRequirementWithin(officialChatRoute(tc.model, tc.level), json.RawMessage(tc.body), 1<<20)
			if tc.refuse {
				requireThinkingRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			top := officialTop(t, out)
			raw, exists := top["reasoning_effort"]
			if tc.absent {
				if exists {
					t.Fatalf("reasoning_effort = %s, want absent (%s)", raw, out)
				}
				return
			}
			if !exists {
				t.Fatalf("reasoning_effort absent, want %q (%s)", tc.effort, out)
			}
			if got := officialString(t, raw); got != tc.effort {
				t.Fatalf("reasoning_effort = %q, want %q (%s)", got, tc.effort, out)
			}
		})
	}
}

// TestOfficialResponsesLegacyRowPrecedence pins the address policy ahead of the
// old exact gpt-5.2 native row: every non-Responses source needs an explicit
// none, while a native Responses source keeps its own effort, including max.
func TestOfficialResponsesLegacyRowPrecedence(t *testing.T) {
	chatBody := func(extra string) json.RawMessage {
		return json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false` + extra + `}`)
	}
	responsesBody := func(extra string) json.RawMessage {
		return json.RawMessage(`{"model":"client","input":"hi","stream":false` + extra + `}`)
	}
	route := officialResponsesRoute("gpt-5.2", "follow")
	tests := []struct {
		name     string
		source   protocol.ID
		body     json.RawMessage
		refuse   bool
		preserve bool
		effort   string
		disabled bool
		absent   bool
	}{
		{name: "Chat source no intent", source: protocol.OpenAIChat, body: chatBody(""), refuse: true},
		{name: "Chat source high", source: protocol.OpenAIChat, body: chatBody(`,"reasoning_effort":"high"`), refuse: true},
		{name: "Chat source none", source: protocol.OpenAIChat, body: chatBody(`,"reasoning_effort":"none"`), disabled: true},
		{name: "Responses source max", source: protocol.OpenAIResponses, body: responsesBody(`,"reasoning":{"effort":"max"}`), effort: "max"},
		{name: "Responses source xhigh", source: protocol.OpenAIResponses, body: responsesBody(`,"reasoning":{"effort":"xhigh"}`), effort: "xhigh"},
		{name: "Responses source no intent", source: protocol.OpenAIResponses, body: responsesBody(""), absent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, intent, preserve, err := ResolveThinking(route, tc.source, tc.body)
			if tc.refuse {
				requireThinkingRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if preserve {
				t.Fatal("official Responses target preserved its source control")
			}
			top := officialTop(t, out)
			if _, exists := top["reasoning"]; exists {
				t.Fatalf("official Responses kept the source reasoning control (%s)", out)
			}
			switch {
			case tc.absent:
				if intent != nil {
					t.Fatalf("intent = %+v, want none", intent)
				}
			case tc.disabled:
				if intent == nil || !intent.Disabled {
					t.Fatalf("intent = %+v, want disabled", intent)
				}
			default:
				if intent == nil || intent.Effort != tc.effort {
					t.Fatalf("intent = %+v, want effort %q", intent, tc.effort)
				}
			}
		})
	}

	// A non-official same-protocol target still preserves unfamiliar source
	// controls instead of applying the official address policy.
	other := officialResponsesRoute("gpt-5.2", "follow")
	other.BaseURL = "https://proxy.invalid/v1"
	body := responsesBody(`,"reasoning":{"effort":"max"}`)
	out, _, preserve, err := ResolveThinking(other, protocol.OpenAIResponses, body)
	if err != nil || !preserve {
		t.Fatalf("non-official target preserve=%v err=%v", preserve, err)
	}
	if !strings.Contains(string(out), `"reasoning":{"effort":"max"}`) {
		t.Fatalf("non-official target changed source bytes: %s", out)
	}
}

// TestOfficialForcedMediumAlias pins the public-alias path: the forced level is
// validated against the configured wire model, not the public model ID.
func TestOfficialForcedMediumAlias(t *testing.T) {
	chat := officialChatRoute("gpt-5.4", "medium")
	chat.ModelID = "large"
	out, _, err := AssembleBodyWithThinkingRequirementWithin(chat,
		json.RawMessage(`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`), 1<<20)
	if err != nil {
		t.Fatalf("Chat alias medium: %v", err)
	}
	if raw := officialTop(t, out)["reasoning_effort"]; officialString(t, raw) != "medium" {
		t.Fatalf("Chat alias reasoning_effort = %s", raw)
	}

	responses := officialResponsesRoute("gpt-5.4", "medium")
	responses.ModelID = "large"
	_, intent, _, err := ResolveThinking(responses, protocol.OpenAIResponses, officialResponsesBody(""))
	if err != nil {
		t.Fatalf("Responses alias medium: %v", err)
	}
	if intent == nil || intent.Effort != "medium" {
		t.Fatalf("Responses alias intent = %+v, want medium", intent)
	}
}
