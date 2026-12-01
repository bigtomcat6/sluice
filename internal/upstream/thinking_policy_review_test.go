package upstream

import (
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
)

// reviewOverlayRoute is the exact Mistral DeepSeek target with overlay scopes.
func reviewOverlayRoute(provider, model, endpoint map[string]json.RawMessage) configured.Route {
	route := policyRoute(thinking.Follow)
	route.ProviderBody, route.ModelBody, route.EndpointBody = provider, model, endpoint
	return route
}

// TestFollowOverlaySourceWinsAcrossFields pins the priority chain: an overlay
// control of any shape beats every client thinking control, including one in a
// higher precedence tier. Unrelated template members are preserved and a
// structural template error still fails even when the overlay wins.
func TestFollowOverlaySourceWinsAcrossFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		overlay  map[string]json.RawMessage
		client   string
		want     string
		kwargs   string
		controls []string
	}{
		{
			name:     "overlay enable beats client template off",
			overlay:  map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)},
			client:   `"thinking":{"type":"disabled"},"reasoning_effort":"low","chat_template_kwargs":{"thinking":false,"keep":1}`,
			want:     `"high"`,
			kwargs:   `{"keep":1}`,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
		{
			name:     "overlay effort beats client switch off",
			overlay:  map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"max"`)},
			client:   `"thinking":{"type":"disabled"},"chat_template_kwargs":{"thinking":false,"keep":1}`,
			want:     `"max"`,
			kwargs:   `{"keep":1}`,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
		{
			name:     "overlay off beats client on",
			overlay:  map[string]json.RawMessage{"enable_thinking": json.RawMessage(`false`)},
			client:   `"chat_template_kwargs":{"thinking":true,"keep":1},"reasoning":{"effort":"max"}`,
			want:     `"none"`,
			kwargs:   `{"keep":1}`,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
		{
			name:     "overlay template on beats client switch off",
			overlay:  map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"thinking":true,"extra":7}`)},
			client:   `"thinking":{"type":"disabled"},"chat_template_kwargs":{"thinking":false,"keep":1}`,
			want:     `"high"`,
			kwargs:   `{"extra":7}`,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
		{
			name:     "unrelated overlay keeps client control",
			overlay:  map[string]json.RawMessage{"temperature": json.RawMessage(`0.5`)},
			client:   `"thinking":{"type":"disabled"}`,
			want:     `"none"`,
			controls: []string{"thinking", "reasoning", "enable_thinking", "chat_template_kwargs"},
		},
		{
			name:     "template overlay without thinking keeps client control",
			overlay:  map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"keep":2}`)},
			client:   `"thinking":{"type":"disabled"}`,
			want:     `"none"`,
			kwargs:   `{"keep":2}`,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
		{
			name:     "endpoint overlay outranks provider overlay",
			overlay:  map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"disabled"}`)},
			client:   ``,
			want:     `"high"`,
			kwargs:   ``,
			controls: []string{"thinking", "reasoning", "enable_thinking"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := reviewOverlayRoute(tc.overlay, nil, nil)
			if tc.name == "endpoint overlay outranks provider overlay" {
				route.EndpointBody = map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}
			}
			body := `{"model":"build","messages":[{"role":"user","content":"x"}],"seed":1`
			if tc.client != "" {
				body += "," + tc.client
			}
			top := policyBody(t, route, body+`}`)
			policyWant(t, top, "reasoning_effort", tc.want)
			policyWant(t, top, "chat_template_kwargs", tc.kwargs)
			for _, key := range tc.controls {
				policyWant(t, top, key, "")
			}
			policyWant(t, top, "seed", "1")
		})
	}

	// The structural template validator still runs even when the overlay wins.
	route := reviewOverlayRoute(map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}, nil, nil)
	_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"chat_template_kwargs":[1]}`))
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeInvalidBody {
		t.Fatalf("error = %v, want invalid_body", err)
	}
}

// TestOverlaySourceUsesEffectiveControlOwner pins that a higher scope replacing
// chat_template_kwargs without thinking also removes a lower scope's template
// control, while client controls still apply.
func TestOverlaySourceUsesEffectiveControlOwner(t *testing.T) {
	route := reviewOverlayRoute(
		map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"thinking":true,"keep":1}`)},
		nil,
		map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"keep":2}`)},
	)
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"disabled"}}`)
	policyWant(t, top, "reasoning_effort", `"none"`)
	policyWant(t, top, "thinking", "")
	policyWant(t, top, "chat_template_kwargs", `{"keep":2}`)

	// A lower scope's template switch is not effective after a higher template
	// overlay replaces it, but that same lower scope's direct control still is.
	route = reviewOverlayRoute(
		map[string]json.RawMessage{
			"chat_template_kwargs": json.RawMessage(`{"thinking":false}`),
			"enable_thinking":      json.RawMessage(`true`),
		},
		nil,
		map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`{"keep":2}`)},
	)
	top = policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}]}`)
	policyWant(t, top, "reasoning_effort", `"high"`)
	policyWant(t, top, "enable_thinking", "")
	policyWant(t, top, "chat_template_kwargs", `{"keep":2}`)
}

// TestChatTemplateFollowUsesOverlaySourcePriority pins the same source rule on
// the generic chat-template translator: an overlay switch beats every client
// switch, including a higher client tier, and unrelated template members stay.
func TestChatTemplateFollowUsesOverlaySourcePriority(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate,
		ProviderBody: map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}}
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"chat_template_kwargs":{"thinking":false,"keep":1},"reasoning_effort":"low"}`)
	policyWant(t, top, "reasoning_effort", "")
	policyWant(t, top, "thinking", "")
	policyWant(t, top, "enable_thinking", "")
	policyWant(t, top, "chat_template_kwargs", `{"keep":1,"thinking":true}`)
}

// TestExplicitStyleMustKeepRuleDefaultOn pins that an explicit style overrides
// only the serialization. The exact model row still owns default-on and its
// accepted levels, so either the style spells the row's contract or the target
// is refused. The style never falls back to a different wire shape.
func TestExplicitStyleMustKeepRuleDefaultOn(t *testing.T) {
	for _, style := range []string{thinking.StyleDeepSeek, thinking.StyleChatTemplate} {
		for _, controls := range []string{``, `"reasoning_effort":"max"`, `"reasoning_effort":"none"`} {
			t.Run(style+"/"+controls, func(t *testing.T) {
				route := policyRoute(thinking.Follow)
				route.ThinkingStyle = style
				body := `{"model":"build","messages":[{"role":"user","content":"x"}]`
				if controls != "" {
					body += "," + controls
				}
				_, err := AssembleBody(route, json.RawMessage(body+`}`))
				refusal := policyError(t, err)
				if refusal.Field != "reasoning_effort" {
					t.Fatalf("field = %q", refusal.Field)
				}
				if err := ValidateThinkingTarget(route); err != nil {
					t.Fatalf("follow validation should defer client intent to assembly: %v", err)
				}
			})
		}

		t.Run(style+"/forced refuted", func(t *testing.T) {
			route := policyRoute("high")
			route.ThinkingStyle = style
			refusal := policyError(t, ValidateThinkingTarget(route))
			if refusal.Field != "reasoning_effort" {
				t.Fatalf("field = %q", refusal.Field)
			}
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
			if assembly := policyError(t, err); assembly.Field != refusal.Field {
				t.Fatalf("assembly field = %q, want %q", assembly.Field, refusal.Field)
			}
		})
	}

	// The scoped passthrough exception survives: a target outside the table with
	// an explicit non-template style keeps the client fields untouched.
	route := policyRoute(thinking.Follow)
	route.UpstreamModel = "unknown-model"
	route.BaseURL = "https://unknown.example.invalid/v1"
	route.ThinkingStyle = thinking.StyleDeepSeek
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled"},"reasoning_effort":"low"}`)
	policyWant(t, top, "thinking", `{"type":"enabled"}`)
	policyWant(t, top, "reasoning_effort", `"low"`)
}

// TestFollowCompatibleSwitchRetainsEffort pins that a higher-tier on switch
// keeps a compatible explicit effort from a lower tier, refuses an unverified
// on effort, and still lets an explicit off switch win.
func TestFollowCompatibleSwitchRetainsEffort(t *testing.T) {
	for _, tc := range []struct {
		name, controls, want string
	}{
		{"enabled keeps max", `"thinking":{"type":"enabled"},"reasoning_effort":"max",`, `"max"`},
		{"enabled keeps reasoning max", `"thinking":{"type":"enabled"},"reasoning":{"effort":"max"},`, `"max"`},
		{"template keeps max", `"chat_template_kwargs":{"thinking":true},"reasoning_effort":"max",`, `"max"`},
		{"disabled wins over max", `"thinking":{"type":"disabled"},"reasoning_effort":"max",`, `"none"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := policyRoute(thinking.Follow)
			top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`"seed":1}`)
			policyWant(t, top, "reasoning_effort", tc.want)
			if tc.name == "disabled wins over max" {
				policyWant(t, top, "thinking", "")
			} else {
				policyWant(t, top, "thinking", "")
				policyWant(t, top, "chat_template_kwargs", "")
			}
		})
	}

	for _, tc := range []struct {
		name, controls string
	}{
		{"enabled low refused", `"thinking":{"type":"enabled"},"reasoning_effort":"low",`},
		{"enabled reasoning low refused", `"thinking":{"type":"enabled"},"reasoning":{"effort":"low"},`},
		{"conflicting lower efforts refused", `"thinking":{"type":"enabled"},"reasoning":{"effort":"max"},"reasoning_effort":"high",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := policyRoute(thinking.Follow)
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`"seed":1}`))
			refusal := policyError(t, err)
			if refusal.Field != "reasoning_effort" {
				t.Fatalf("field = %q", refusal.Field)
			}
		})
	}

	// AMD keeps a reasoning object's effort by turning it into the depth control
	// the gateway actually reads.
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"thinking":{"type":"enabled"},"reasoning":{"effort":"max"},"seed":1}`)
	policyWant(t, top, "reasoning_effort", `"max"`)
	policyWant(t, top, "reasoning", "")
	policyWant(t, top, "chat_template_kwargs", `{"thinking":true}`)
	policyWant(t, top, "seed", "1")
}

// TestUnreadableControlsAreTypedRefusals pins the boundary: an untranslatable
// but structurally valid thinking control is a typed refusal, while a template
// container that cannot be parsed remains a body error.
func TestUnreadableControlsAreTypedRefusals(t *testing.T) {
	for _, tc := range []struct{ name, controls string }{
		{"thinking string", `"thinking":"auto"`},
		{"thinking type number", `"thinking":{"type":7}`},
		{"reasoning string", `"reasoning":"auto"`},
		{"enable thinking string", `"enable_thinking":"true"`},
		{"effort number", `"reasoning_effort":7`},
		{"enabled string", `"reasoning":{"enabled":"yes"}`},
		{"reasoning effort number", `"reasoning":{"effort":7}`},
		{"template thinking string", `"chat_template_kwargs":{"thinking":"yes"}`},
	} {
		for _, target := range []struct {
			name  string
			route configured.Route
		}{
			{"mistral rule", policyRoute(thinking.Follow)},
			{"amd template", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
				ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}},
		} {
			t.Run(tc.name+"/"+target.name, func(t *testing.T) {
				_, err := AssembleBody(target.route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`}`))
				policyError(t, err)
			})
		}
	}

	// An overridden unreadable client control does not veto the overlay.
	route := reviewOverlayRoute(map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}, nil, nil)
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":"auto"}`)
	policyWant(t, top, "reasoning_effort", `"high"`)
	policyWant(t, top, "thinking", "")

	// A template container is structural, not a semantic refusal.
	route = reviewOverlayRoute(map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}, nil, nil)
	_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"chat_template_kwargs":[1]}`))
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeInvalidBody {
		t.Fatalf("error = %v, want invalid_body", err)
	}
}

// TestForcedKeepsUnrelatedTemplateBytes pins that clearing a thinking member
// never reserializes a template object that did not have one.
func TestForcedKeepsUnrelatedTemplateBytes(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://unknown.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: "high"}
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"chat_template_kwargs":{ "keep" : 9007199254740993 }}`)
	policyWant(t, top, "chat_template_kwargs", `{ "keep" : 9007199254740993 }`)
	policyWant(t, top, "thinking", `{"type":"enabled"}`)
}
