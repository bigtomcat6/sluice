package upstream

import (
	"encoding/json"
	"reflect"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
)

func TestThinkingAssembleBodyMatrix(t *testing.T) {
	for _, tc := range []struct{ model, level, normal, openrouter string }{
		{"custom", "off", `{"thinking":{"type":"disabled"}}`, `{"reasoning":{"effort":"none"}}`},
		{"deepseek-v4.1-flash", "low", `{"thinking":{"type":"enabled"},"reasoning_effort":"low"}`, `{"reasoning":{"effort":"low"}}`},
		{"deepseek-v4.1-pro", "high", `{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`, `{"reasoning":{"effort":"high"}}`},
		{"custom", "max", `{"thinking":{"type":"enabled"},"reasoning_effort":"max"}`, `{"reasoning":{"effort":"max"}}`},
		{"glm-4.6", "off", `{"thinking":{"type":"disabled"}}`, `{"reasoning":{"effort":"none"}}`},
		{"glm-4.6", "on", `{"thinking":{"type":"enabled"}}`, `{"reasoning":{"enabled":true}}`},
		{"gpt-oss-120b", "low", `{"reasoning_effort":"low"}`, `{"reasoning":{"effort":"low"}}`},
		{"gpt-oss-120b", "medium", `{"reasoning_effort":"medium"}`, `{"reasoning":{"effort":"medium"}}`},
		{"gpt-oss-120b", "high", `{"reasoning_effort":"high"}`, `{"reasoning":{"effort":"high"}}`},
	} {
		for _, preset := range []string{"custom", "openrouter"} {
			t.Run(tc.model+"/"+tc.level+"/"+preset, func(t *testing.T) {
				// Decode so the pre-feature RED tests behavior rather than failing to compile.
				var route configured.Route
				if err := json.Unmarshal([]byte(`{"ModelID":"`+tc.model+`","Thinking":"`+tc.level+`"}`), &route); err != nil {
					t.Fatal(err)
				}
				route.UpstreamModel, route.TemplateID, route.ReasoningField = "wire", preset, "reasoning"
				route.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"provider":true}`)}
				route.ModelBody = map[string]json.RawMessage{"reasoning": json.RawMessage(`{"model":true}`)}
				route.EndpointBody = map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"endpoint"`)}
				body, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"assistant","reasoning_content":"history","content":"ok"}],"thinking":{"inbound":true},"reasoning":{"inbound":true},"reasoning_effort":"inbound","seed":9223372036854775807}`))
				if err != nil {
					t.Fatal(err)
				}
				var got, want map[string]json.RawMessage
				_ = json.Unmarshal(body, &got)
				expected := tc.normal
				if preset == "openrouter" {
					expected = tc.openrouter
				}
				_ = json.Unmarshal([]byte(expected), &want)
				for _, key := range []string{"reasoning_effort", "reasoning", "thinking"} {
					if !reflect.DeepEqual(got[key], want[key]) {
						t.Errorf("%s: got %s want %s", key, got[key], want[key])
					}
				}
				if string(got["seed"]) != `9223372036854775807` || string(got["messages"]) != `[{"content":"ok","reasoning":"history","role":"assistant"}]` {
					t.Fatalf("unrelated body/history changed: %s", body)
				}
			})
		}
	}
}

// TestThinkingStyleAssembleBodyMatrix pins the chat-template gateway wire
// shape end to end: the DeepSeek thinking object and OpenRouter reasoning never
// reach it, the switch lives in chat_template_kwargs (merged with the client's
// other template arguments), and an explicit provider style wins over the
// OpenRouter template heuristic.
func TestThinkingStyleAssembleBodyMatrix(t *testing.T) {
	for _, tc := range []struct {
		model, level, template, kwargs, effort string
	}{
		{"deepseek-v4.1-flash", "low", "custom", `{"enable_thinking":"keep","thinking":true}`, `"low"`},
		{"deepseek-v4.1-flash", "high", "custom", `{"enable_thinking":"keep","thinking":true}`, `"high"`},
		{"deepseek-v4.1-flash", "max", "custom", `{"enable_thinking":"keep","thinking":true}`, `"max"`},
		{"deepseek-v4.1-flash", "low", "openrouter", `{"enable_thinking":"keep","thinking":true}`, `"low"`},
		{"deepseek-v4.1-flash", "off", "custom", `{"enable_thinking":"keep","thinking":false}`, ``},
		{"glm-4.6", "on", "custom", `{"enable_thinking":"keep","thinking":true}`, ``},
	} {
		t.Run(tc.model+"/"+tc.level+"/"+tc.template, func(t *testing.T) {
			route := configured.Route{ModelID: tc.model, Thinking: tc.level, ThinkingStyle: thinking.StyleChatTemplate, UpstreamModel: "wire", TemplateID: tc.template, ReasoningField: "reasoning"}
			body, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"ok"}],"thinking":{"inbound":true},"reasoning":{"inbound":true},"reasoning_effort":"inbound","chat_template_kwargs":{"thinking":"inbound","enable_thinking":"keep"}}`))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			_ = json.Unmarshal(body, &got)
			for _, key := range []string{"thinking", "reasoning"} {
				if _, exists := got[key]; exists {
					t.Fatalf("%s reached a chat-template gateway: %s", key, body)
				}
			}
			if string(got["chat_template_kwargs"]) != tc.kwargs {
				t.Fatalf("chat_template_kwargs = %s, want %s", got["chat_template_kwargs"], tc.kwargs)
			}
			if tc.effort == "" {
				if _, exists := got["reasoning_effort"]; exists {
					t.Fatalf("switch-only level injected a depth: %s", body)
				}
				return
			}
			if string(got["reasoning_effort"]) != tc.effort {
				t.Fatalf("reasoning_effort = %s, want %s", got["reasoning_effort"], tc.effort)
			}
		})
	}
}

// TestThinkingFollowChatTemplate pins how follow mode carries a client's
// thinking intent to a chat-template gateway, which otherwise answers
// reasoning_effort-only requests without reasoning and rejects the DeepSeek
// thinking object (live AMD evidence 2026-11-04).
func TestThinkingFollowChatTemplate(t *testing.T) {
	for _, tc := range []struct{ name, inbound, want string }{
		{"effort enables", `{"reasoning_effort":"high"}`, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"high"}`},
		{"effort none disables", `{"reasoning_effort":"none"}`, `{"chat_template_kwargs":{"thinking":false},"reasoning_effort":"none"}`},
		{"deepseek switch enabled", `{"thinking":{"type":"enabled"},"reasoning_effort":"max"}`, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"max"}`},
		{"deepseek switch disabled wins", `{"thinking":{"type":"disabled"},"reasoning_effort":"high"}`, `{"chat_template_kwargs":{"thinking":false}}`},
		{"merges other kwargs", `{"reasoning_effort":"low","chat_template_kwargs":{"x":1}}`, `{"chat_template_kwargs":{"thinking":true,"x":1},"reasoning_effort":"low"}`},
		{"explicit kwargs kept", `{"reasoning_effort":"high","chat_template_kwargs":{"thinking":false}}`, `{"chat_template_kwargs":{"thinking":false}}`},
		{"no intent defaults on", `{"temperature":1}`, `{"chat_template_kwargs":{"thinking":true},"temperature":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate, UpstreamModel: "wire", TemplateID: "custom"}
			var inbound map[string]json.RawMessage
			_ = json.Unmarshal([]byte(tc.inbound), &inbound)
			inbound["model"] = json.RawMessage(`"build"`)
			inbound["messages"] = json.RawMessage(`[{"role":"user","content":"x"}]`)
			raw, _ := json.Marshal(inbound)
			body, err := AssembleBody(route, raw)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]json.RawMessage
			_ = json.Unmarshal(body, &got)
			_ = json.Unmarshal([]byte(tc.want), &want)
			delete(got, "model")
			delete(got, "messages")
			if !reflect.DeepEqual(normalized(t, got), normalized(t, want)) {
				t.Fatalf("body = %s, want %s", body, tc.want)
			}
		})
	}
	route := configured.Route{ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate, UpstreamModel: "wire"}
	if _, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","chat_template_kwargs":[1]}`)); err == nil {
		t.Fatal("non-object chat_template_kwargs was accepted")
	}
	if _, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":"auto"}`)); err == nil {
		t.Fatal("unreadable thinking shape was accepted")
	}
}

func normalized(t *testing.T, fields map[string]json.RawMessage) map[string]any {
	t.Helper()
	out := map[string]any{}
	for key, raw := range fields {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		out[key] = value
	}
	return out
}

func TestThinkingFollowByteIdentical(t *testing.T) {
	for _, preset := range []string{"custom", "openrouter"} {
		route := configured.Route{UpstreamModel: "wire", TemplateID: preset, EndpointBody: map[string]json.RawMessage{"reasoning_effort": json.RawMessage(` "endpoint" `)}}
		raw := json.RawMessage(`{"model":"build","messages":[ { "role":"user", "content":"x" } ],"thinking": { "type" : "enabled" },"reasoning":{"effort":"high"},"seed":9223372036854775807}`)
		body, err := AssembleBody(route, raw)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(`{"Thinking":"follow"}`), &route)
		follow, err := AssembleBody(route, raw)
		want := `{"messages":[ { "role":"user", "content":"x" } ],"model":"wire","reasoning":{"effort":"high"},"reasoning_effort": "endpoint" ,"seed":9223372036854775807,"thinking":{ "type" : "enabled" }}`
		if err != nil || string(body) != want || string(follow) != want {
			t.Fatalf("follow changed old assembly bytes: %s / %s / %v", body, follow, err)
		}
	}
}
