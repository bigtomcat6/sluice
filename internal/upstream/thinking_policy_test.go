package upstream

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
)

func policyRoute(level string) configured.Route {
	return configured.Route{
		ModelID:        "public-alias",
		ProviderID:     "not-the-address",
		UpstreamModel:  "deepseek-v4-1-flash-1017",
		API:            "openai-compatible",
		BaseURL:        "https://API.MISTRAL.AI:443/v1/",
		Thinking:       level,
		TemplateID:     "custom",
		ReasoningField: "reasoning_content",
	}
}

func policyBody(t *testing.T, route configured.Route, raw string) map[string]json.RawMessage {
	t.Helper()
	body, err := AssembleBody(route, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	return top
}

func policyError(t *testing.T, err error) *ThinkingUnsupportedError {
	t.Helper()
	var refusal *ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want *ThinkingUnsupportedError", err)
	}
	return refusal
}

func policyChatTemplateRoute() configured.Route {
	return configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}
}

func policyThinkingTargets() []struct {
	name  string
	route configured.Route
} {
	return []struct {
		name  string
		route configured.Route
	}{
		{"mistral rule", policyRoute(thinking.Follow)},
		{"chat template", policyChatTemplateRoute()},
	}
}

func policyWant(t *testing.T, top map[string]json.RawMessage, key, want string) {
	t.Helper()
	got, exists := top[key]
	if want == "" {
		if exists {
			t.Fatalf("%s = %s, want absent", key, got)
		}
		return
	}
	if string(got) != want {
		t.Fatalf("%s = %s, want %s", key, got, want)
	}
}

// TestForcedMistralDeepSeekSendsOnlyReasoningEffort pins the model row: the
// exact canonical endpoint plus upstream wire model selects reasoning_effort
// even when the public alias and provider ID say something else. Forced levels
// replace every conflicting client switch and keep unrelated template args.
func TestForcedMistralDeepSeekSendsOnlyReasoningEffort(t *testing.T) {
	raw := `{"model":"build","messages":[{"role":"user","content":"x"}],` +
		`"thinking":{"type":"disabled"},"reasoning":{"effort":"none"},` +
		`"reasoning_effort":"low","enable_thinking":false,` +
		`"chat_template_kwargs":{"thinking":false,"keep":9007199254740993},` +
		`"seed":9223372036854775807}`
	for _, tc := range []struct{ level, want string }{
		{"off", `"none"`},
		{"on", `"high"`},
		{"high", `"high"`},
		{"max", `"max"`},
	} {
		t.Run(tc.level, func(t *testing.T) {
			route := policyRoute(tc.level)
			top := policyBody(t, route, raw)
			policyWant(t, top, "reasoning_effort", tc.want)
			for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
				policyWant(t, top, key, "")
			}
			policyWant(t, top, "chat_template_kwargs", `{"keep":9007199254740993}`)
			policyWant(t, top, "seed", `9223372036854775807`)
		})
	}
}

func TestForcedMistralDeepSeekRejectsUnverifiedLevels(t *testing.T) {
	for _, level := range []string{"low", "medium"} {
		t.Run(level, func(t *testing.T) {
			route := policyRoute(level)
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
			refusal := policyError(t, err)
			if refusal.Field != "reasoning_effort" {
				t.Fatalf("field = %q, want reasoning_effort", refusal.Field)
			}
			if refusal.Target.Protocol != thinking.ProtocolOpenAIChat ||
				refusal.Target.BaseURL != thinking.MistralChatBaseURL ||
				refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
				t.Fatalf("target identity = %+v", refusal.Target)
			}
			if strings.Contains(err.Error(), level) {
				t.Fatalf("error leaked the configured value: %v", err)
			}
		})
	}
}

// TestForcedMistralOtherModelRejected proves the address layer does not fall
// back to the legacy DeepSeek shape for a model without a known mapping.
func TestForcedMistralOtherModelRejected(t *testing.T) {
	route := policyRoute("high")
	route.UpstreamModel = "mistral-large-latest"
	err := ValidateThinkingTarget(route)
	refusal := policyError(t, err)
	if refusal.Field != "thinking" {
		t.Fatalf("field = %q, want thinking", refusal.Field)
	}
	if _, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`)); err == nil {
		t.Fatal("assembly accepted an inexpressible forced level")
	}
}

// TestFollowMistralDeepSeekTranslatesClientIntent covers the default-on model
// row, its explicit-off precedence and its refusal of unverified levels.
func TestFollowMistralDeepSeekTranslatesClientIntent(t *testing.T) {
	for _, tc := range []struct {
		name, controls, want string
	}{
		{"no intent defaults on", ``, `"high"`},
		{"high", `"reasoning_effort":"high",`, `"high"`},
		{"max", `"reasoning_effort":"max",`, `"max"`},
		{"none is off", `"reasoning_effort":"none",`, `"none"`},
		{"switch disabled beats effort", `"thinking":{"type":"disabled"},"reasoning_effort":"high",`, `"none"`},
		{"switch enabled without level", `"thinking":{"type":"enabled"},`, `"high"`},
		{"adaptive without level", `"thinking":{"type":"adaptive"},`, `"high"`},
		{"reasoning object with effort", `"reasoning":{"effort":"max"},`, `"max"`},
		{"reasoning object enabled", `"reasoning":{"enabled":true},`, `"high"`},
		{"enable thinking", `"enable_thinking":true,`, `"high"`},
		{"template switch false", `"chat_template_kwargs":{"thinking":false,"keep":1},`, `"none"`},
		{"enabled keeps verified lower effort", `"thinking":{"type":"enabled"},"reasoning_effort":"high",`, `"high"`},
		{"disabled overrides unverified lower effort", `"thinking":{"type":"disabled"},"reasoning_effort":"low",`, `"none"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := policyRoute(thinking.Follow)
			top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`"seed":1}`)
			policyWant(t, top, "reasoning_effort", tc.want)
			for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
				policyWant(t, top, key, "")
			}
			if tc.controls == `"chat_template_kwargs":{"thinking":false,"keep":1},` {
				policyWant(t, top, "chat_template_kwargs", `{"keep":1}`)
			}
			policyWant(t, top, "seed", "1")
		})
	}
}

func TestFollowMistralDeepSeekRejectsUnsupportedIntent(t *testing.T) {
	for _, tc := range []struct {
		name, controls, field string
	}{
		{"low effort", `"reasoning_effort":"low",`, "reasoning_effort"},
		{"medium effort", `"reasoning_effort":"medium",`, "reasoning_effort"},
		{"reasoning low", `"reasoning":{"effort":"low"},`, "reasoning_effort"},
		{"enabled keeps unverified low", `"thinking":{"type":"enabled"},"reasoning_effort":"low",`, "reasoning_effort"},
		{"enabled keeps unverified reasoning low", `"thinking":{"type":"enabled"},"reasoning":{"effort":"low"},`, "reasoning_effort"},
		{"enabled conflicting lower efforts", `"thinking":{"type":"enabled"},"reasoning":{"effort":"max"},"reasoning_effort":"high",`, "reasoning_effort"},
		{"conflicting levels", `"reasoning":{"effort":"high"},"reasoning_effort":"max",`, "reasoning_effort"},
		{"conflicting switches", `"reasoning":{"enabled":true},"enable_thinking":false,`, "enable_thinking"},
		{"reasoning object conflict", `"reasoning":{"enabled":true,"effort":"none"},`, "reasoning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := policyRoute(thinking.Follow)
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`"seed":1}`))
			refusal := policyError(t, err)
			if refusal.Field != tc.field {
				t.Fatalf("field = %q, want %q", refusal.Field, tc.field)
			}
		})
	}
}

// TestFollowRejectsUnexpressiblePositiveBudget pins that a caller's positive
// thinking budget asks for a depth neither known translator can express. It is
// a typed target refusal, including when a higher-tier client switch would
// otherwise turn thinking on; a silently ignored or dropped budget would lose
// the caller's intent.
func TestFollowRejectsUnexpressiblePositiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name, controls, field string
	}{
		{"reasoning max tokens", `"reasoning":{"max_tokens":4096}`, "reasoning.max_tokens"},
		{"reasoning enabled with max tokens", `"reasoning":{"enabled":true,"max_tokens":4096}`, "reasoning.max_tokens"},
		{"reasoning effort with max tokens", `"reasoning":{"effort":"high","max_tokens":4096}`, "reasoning.max_tokens"},
		{"thinking budget", `"thinking":{"budget_tokens":4096}`, "thinking.budget_tokens"},
		{"thinking enabled with budget", `"thinking":{"type":"enabled","budget_tokens":4096}`, "thinking.budget_tokens"},
		{"thinking adaptive with budget", `"thinking":{"type":"adaptive","budget_tokens":4096}`, "thinking.budget_tokens"},
		{"switch retains lower reasoning budget", `"thinking":{"type":"enabled"},"reasoning":{"max_tokens":4096}`, "reasoning.max_tokens"},
		{"template switch retains lower reasoning budget", `"chat_template_kwargs":{"thinking":true},"reasoning":{"max_tokens":4096}`, "reasoning.max_tokens"},
		{"template switch retains lower thinking budget", `"chat_template_kwargs":{"thinking":true},"thinking":{"budget_tokens":4096}`, "thinking.budget_tokens"},
		{"enable thinking retains lower reasoning budget", `"enable_thinking":true,"reasoning":{"max_tokens":4096}`, "reasoning.max_tokens"},
	} {
		for _, target := range policyThinkingTargets() {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				_, err := AssembleBody(target.route, json.RawMessage(
					`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`,"seed":1}`))
				refusal := policyError(t, err)
				if refusal.Field != tc.field {
					t.Fatalf("field = %q, want %q", refusal.Field, tc.field)
				}
				if refusal.Target.UpstreamModel != target.route.UpstreamModel {
					t.Fatalf("target = %+v", refusal.Target)
				}
				if target.name == "mistral rule" && refusal.Target.BaseURL != thinking.MistralChatBaseURL {
					t.Fatalf("target = %+v", refusal.Target)
				}
				if strings.Contains(refusal.Error(), "4096") {
					t.Fatalf("error leaked the budget value: %v", refusal)
				}
			})
		}
	}
}

// TestFollowZeroBudgetIsExplicitOff pins the only readable non-positive budget:
// zero turns thinking off, matching the approved explicit-close forms.
func TestFollowZeroBudgetIsExplicitOff(t *testing.T) {
	for _, controls := range []string{
		`"reasoning":{"max_tokens":0}`,
		`"reasoning":{"enabled":false,"max_tokens":0}`,
		`"reasoning":{"effort":"none","max_tokens":0}`,
		`"thinking":{"budget_tokens":0}`,
		`"thinking":{"type":"disabled","budget_tokens":0}`,
	} {
		t.Run(controls, func(t *testing.T) {
			mistral := policyBody(t, policyRoute(thinking.Follow),
				`{"model":"build","messages":[{"role":"user","content":"x"}],`+controls+`}`)
			policyWant(t, mistral, "reasoning_effort", `"none"`)
			for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
				policyWant(t, mistral, key, "")
			}

			amd := policyBody(t, policyChatTemplateRoute(),
				`{"model":"build","messages":[{"role":"user","content":"x"}],`+controls+`}`)
			policyWant(t, amd, "chat_template_kwargs", `{"thinking":false}`)
			for _, key := range []string{"thinking", "reasoning", "enable_thinking", "reasoning_effort"} {
				policyWant(t, amd, key, "")
			}
		})
	}
}

// TestFollowBudgetConflictsAndUnreadableShapesAreRefused covers contradictory
// switch/budget pairs, invalid budgets, and governing unknown nested members.
// None may silently open thinking or drop the budget's meaning.
func TestFollowBudgetConflictsAndUnreadableShapesAreRefused(t *testing.T) {
	for _, tc := range []struct{ name, controls, field string }{
		{"enabled false with positive budget", `"reasoning":{"enabled":false,"max_tokens":4096}`, "reasoning"},
		{"enabled true with zero budget", `"reasoning":{"enabled":true,"max_tokens":0}`, "reasoning"},
		{"effort none with positive budget", `"reasoning":{"effort":"none","max_tokens":4096}`, "reasoning"},
		{"negative reasoning budget", `"reasoning":{"max_tokens":-1}`, "reasoning"},
		{"string reasoning budget", `"reasoning":{"max_tokens":"4096"}`, "reasoning"},
		{"null reasoning budget", `"reasoning":{"max_tokens":null}`, "reasoning"},
		{"fractional reasoning budget", `"reasoning":{"max_tokens":1.5}`, "reasoning"},
		{"unknown reasoning member", `"reasoning":{"vendor":true}`, "reasoning"},
		{"disabled with positive budget", `"thinking":{"type":"disabled","budget_tokens":4096}`, "thinking"},
		{"enabled with zero budget", `"thinking":{"type":"enabled","budget_tokens":0}`, "thinking"},
		{"negative thinking budget", `"thinking":{"budget_tokens":-1}`, "thinking"},
		{"string thinking budget", `"thinking":{"budget_tokens":"4096"}`, "thinking"},
		{"null thinking budget", `"thinking":{"budget_tokens":null}`, "thinking"},
		{"fractional thinking budget", `"thinking":{"budget_tokens":1.5}`, "thinking"},
		{"unknown thinking member", `"thinking":{"type":"enabled","summary":"auto"}`, "thinking"},
	} {
		for _, target := range policyThinkingTargets() {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				_, err := AssembleBody(target.route, json.RawMessage(
					`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`}`))
				if refusal := policyError(t, err); refusal.Field != tc.field {
					t.Fatalf("field = %q, want %q", refusal.Field, tc.field)
				}
			})
		}
	}
}

// TestFollowBudgetPrecedenceKeepsEstablishedTiers pins that an explicit higher
// switch still overrides a lower zero budget, while an unreadable lower member
// does not veto that switch. Empty objects carry no unknown member and keep
// their established default-on meaning.
func TestFollowBudgetPrecedenceKeepsEstablishedTiers(t *testing.T) {
	for _, target := range policyThinkingTargets() {
		for _, tc := range []struct {
			name, controls string
			on             bool
		}{
			{"higher switch wins over zero budget", `"thinking":{"type":"enabled"},"reasoning":{"max_tokens":0}`, true},
			{"template switch wins over zero budget", `"chat_template_kwargs":{"thinking":true},"reasoning":{"max_tokens":0}`, true},
			{"higher off switch wins over positive budget", `"thinking":{"type":"disabled"},"reasoning":{"max_tokens":4096}`, false},
			{"template off switch wins over positive budget", `"chat_template_kwargs":{"thinking":false},"reasoning":{"max_tokens":4096}`, false},
			{"template switch ignores unknown lower reasoning", `"chat_template_kwargs":{"thinking":true},"reasoning":{"vendor":true}`, true},
			{"template switch ignores unknown lower thinking", `"chat_template_kwargs":{"thinking":true},"thinking":{"type":"enabled","summary":"auto"}`, true},
			{"empty reasoning object defaults on", `"reasoning":{}`, true},
			{"empty thinking object defaults on", `"thinking":{}`, true},
		} {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				top := policyBody(t, target.route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`}`)
				if target.name == "mistral rule" {
					want := `"none"`
					if tc.on {
						want = `"high"`
					}
					policyWant(t, top, "reasoning_effort", want)
				} else {
					want := `{"thinking":false}`
					if tc.on {
						want = `{"thinking":true}`
					}
					policyWant(t, top, "chat_template_kwargs", want)
				}
			})
		}
	}
}

// TestFollowBudgetOverlayAndForcedPrecedence pins that overlay-owned controls
// replace a client budget without a veto, while an overlay budget is itself
// refused. Forced levels clear the client's budget before translation.
func TestFollowBudgetOverlayAndForcedPrecedence(t *testing.T) {
	client := `{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning":{"max_tokens":4096}}`

	mistral := reviewOverlayRoute(map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}, nil, nil)
	top := policyBody(t, mistral, client)
	policyWant(t, top, "reasoning_effort", `"high"`)

	amd := policyChatTemplateRoute()
	amd.ProviderBody = map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)}
	top = policyBody(t, amd, client)
	policyWant(t, top, "chat_template_kwargs", `{"thinking":true}`)

	for _, target := range policyThinkingTargets() {
		route := target.route
		route.ProviderBody = map[string]json.RawMessage{"reasoning": json.RawMessage(`{"max_tokens":4096}`)}
		_, err := AssembleBody(route, json.RawMessage(client))
		if refusal := policyError(t, err); refusal.Field != "reasoning.max_tokens" {
			t.Fatalf("%s field = %q", target.name, refusal.Field)
		}

		route.ProviderBody = map[string]json.RawMessage{"reasoning": json.RawMessage(`{"vendor":true}`)}
		_, err = AssembleBody(route, json.RawMessage(client))
		if refusal := policyError(t, err); refusal.Field != "reasoning" {
			t.Fatalf("%s field = %q", target.name, refusal.Field)
		}
	}

	for _, tc := range []struct{ level, want string }{
		{"off", `"none"`},
		{"high", `"high"`},
		{"max", `"max"`},
	} {
		t.Run("forced/"+tc.level, func(t *testing.T) {
			top := policyBody(t, policyRoute(tc.level), client)
			policyWant(t, top, "reasoning_effort", tc.want)
			policyWant(t, top, "reasoning", "")
		})
	}

	forcedAMD := policyChatTemplateRoute()
	forcedAMD.Thinking = "high"
	top = policyBody(t, forcedAMD, client)
	policyWant(t, top, "chat_template_kwargs", `{"thinking":true}`)
	policyWant(t, top, "reasoning_effort", `"high"`)
	policyWant(t, top, "reasoning", "")
}

// TestFollowBudgetPassthroughTargetsStayUnchanged pins the scoped empty-style
// exception: a target without a known translating rule never interprets a
// budget, so its bytes remain untouched.
func TestFollowBudgetPassthroughTargetsStayUnchanged(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://unknown.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, TemplateID: "custom"}
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"thinking":{"budget_tokens":4096},"reasoning":{"max_tokens":4096},"enable_thinking":true}`)
	policyWant(t, top, "thinking", `{"budget_tokens":4096}`)
	policyWant(t, top, "reasoning", `{"max_tokens":4096}`)
	policyWant(t, top, "enable_thinking", `true`)
}

// TestFollowMistralOtherModelLeavesControlsAlone preserves the approved
// passthrough for Mistral models without a model row. Store and history rules
// still apply later, at preparation.
func TestFollowMistralOtherModelLeavesControlsAlone(t *testing.T) {
	route := policyRoute(thinking.Follow)
	route.UpstreamModel = "mistral-large-latest"
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"thinking":{"type":"enabled"},"reasoning":{"effort":"low"},"reasoning_effort":"low",`+
		`"enable_thinking":true,"chat_template_kwargs":{"thinking":true,"keep":1}}`)
	policyWant(t, top, "thinking", `{"type":"enabled"}`)
	policyWant(t, top, "reasoning", `{"effort":"low"}`)
	policyWant(t, top, "reasoning_effort", `"low"`)
	policyWant(t, top, "enable_thinking", `true`)
	policyWant(t, top, "chat_template_kwargs", `{"thinking":true,"keep":1}`)
}

// TestFollowChatTemplateDefaultsOnAndTranslatesIntent pins the chat-template
// target's confirmed default-on behavior and the existing precedence: explicit
// template toggle, then legacy thinking.type, then the remaining controls.
func TestFollowChatTemplateDefaultsOnAndTranslatesIntent(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}
	for _, tc := range []struct {
		name, controls string
		on             bool
	}{
		{"no intent defaults on", ``, true},
		{"adaptive", `"thinking":{"type":"adaptive"},`, true},
		{"reasoning object", `"reasoning":{"effort":"high"},`, true},
		{"enable thinking", `"enable_thinking":true,`, true},
		{"enable thinking false", `"enable_thinking":false,`, false},
		{"reasoning none", `"reasoning":{"effort":"none"},`, false},
		{"template switch false", `"chat_template_kwargs":{"thinking":false},`, false},
		{"template switch beats positive effort", `"chat_template_kwargs":{"thinking":false},"reasoning_effort":"high",`, false},
		{"switch disabled beats effort", `"thinking":{"type":"disabled"},"reasoning_effort":"high",`, false},
		{"switch enabled beats none", `"thinking":{"type":"enabled"},"reasoning_effort":"none",`, true},
		{"explicit template switch beats unknown lower type", `"chat_template_kwargs":{"thinking":false},"thinking":{"type":"vendor"},`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`"seed":1}`)
			want := `{"thinking":false}`
			if tc.on {
				want = `{"thinking":true}`
			}
			policyWant(t, top, "chat_template_kwargs", want)
			for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
				policyWant(t, top, key, "")
			}
			policyWant(t, top, "seed", "1")
		})
	}
}

func TestFollowChatTemplateKeepsEffortAndRejectsUnreadableControls(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}
	top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"chat_template_kwargs":{"keep":1},"reasoning_effort":"high"}`)
	policyWant(t, top, "reasoning_effort", `"high"`)
	policyWant(t, top, "chat_template_kwargs", `{"keep":1,"thinking":true}`)

	top = policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}],`+
		`"chat_template_kwargs":{"thinking":false,"keep":1},"reasoning_effort":"high"}`)
	policyWant(t, top, "reasoning_effort", "")
	policyWant(t, top, "chat_template_kwargs", `{"keep":1,"thinking":false}`)

	for _, tc := range []struct{ name, controls string }{
		{"unknown switch", `"thinking":{"type":"vendor"}`},
		{"conflicting controls", `"reasoning":{"enabled":true},"enable_thinking":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`}`))
			policyError(t, err)
		})
	}

	for _, tc := range []struct{ name, controls string }{
		{"thinking not object", `"thinking":"auto"`},
		{"reasoning not object", `"reasoning":[1]`},
		{"enable thinking not bool", `"enable_thinking":"true"`},
		{"effort not string", `"reasoning_effort":7`},
		{"reasoning enabled not bool", `"reasoning":{"enabled":"yes"}`},
		{"reasoning effort not string", `"reasoning":{"effort":7}`},
		{"template thinking not bool", `"chat_template_kwargs":{"thinking":"yes"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],`+tc.controls+`}`))
			policyError(t, err)
		})
	}

	// The template container itself stays a structural body error.
	_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"chat_template_kwargs":[1]}`))
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeInvalidBody {
		t.Fatalf("error = %v, want invalid_body", err)
	}
}

// TestFollowPassthroughPoliciesStayUnchanged covers the empty-style transition
// target, the OpenRouter template, and Z.ai. The first version must not turn
// these into translating or default-on targets.
func TestFollowPassthroughPoliciesStayUnchanged(t *testing.T) {
	raw := `{"model":"build","messages":[{"role":"user","content":"x"}],` +
		`"thinking":{"type":"enabled"},"reasoning":{"effort":"low"},"reasoning_effort":"low",` +
		`"enable_thinking":true,"chat_template_kwargs":{"thinking":true,"keep":1}}`
	for _, tc := range []struct {
		name  string
		route configured.Route
	}{
		{"default", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://unknown.example.invalid/v1", ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, TemplateID: "custom"}},
		{"openrouter", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://openrouter.ai/api/v1", ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, TemplateID: "openrouter"}},
		{"zai", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://api.z.ai/api/paas/v4", ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, TemplateID: "custom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := policyBody(t, tc.route, raw)
			policyWant(t, top, "thinking", `{"type":"enabled"}`)
			policyWant(t, top, "reasoning", `{"effort":"low"}`)
			policyWant(t, top, "reasoning_effort", `"low"`)
			policyWant(t, top, "enable_thinking", `true`)
			policyWant(t, top, "chat_template_kwargs", `{"thinking":true,"keep":1}`)
		})
	}
}

// TestForcedLegacyTargetsKeepApprovedShapes clears only conflicting switches.
func TestForcedLegacyTargetsKeepApprovedShapes(t *testing.T) {
	raw := `{"model":"build","messages":[{"role":"user","content":"x"}],` +
		`"thinking":{"type":"disabled"},"reasoning":{"effort":"none"},"reasoning_effort":"low",` +
		`"enable_thinking":false,"chat_template_kwargs":{"thinking":false,"keep":9007199254740993}}`
	for _, tc := range []struct {
		name                                    string
		route                                   configured.Route
		wantThinking, wantEffort, wantReasoning string
	}{
		{"default transition", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://unknown.example.invalid/v1", ModelID: "deepseek-v4.1-flash", Thinking: "high"}, `{"type":"enabled"}`, `"high"`, ""},
		{"zai", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://api.z.ai/api/paas/v4", ModelID: "deepseek-v4.1-flash", Thinking: "high"}, `{"type":"enabled"}`, `"high"`, ""},
		{"openrouter", configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://openrouter.ai/api/v1", ModelID: "deepseek-v4.1-flash", Thinking: "high", TemplateID: "openrouter"}, ``, ``, `{"effort":"high"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := policyBody(t, tc.route, raw)
			policyWant(t, top, "thinking", tc.wantThinking)
			policyWant(t, top, "reasoning_effort", tc.wantEffort)
			policyWant(t, top, "reasoning", tc.wantReasoning)
			policyWant(t, top, "enable_thinking", "")
			policyWant(t, top, "chat_template_kwargs", `{"keep":9007199254740993}`)
		})
	}
}

// TestMistralAddressRulesRemainAddressScoped proves the model row follows the
// canonical endpoint, not a lookalike host, a different path, or another
// protocol. Those targets keep the approved empty-style transition shape.
func TestMistralAddressRulesRemainAddressScoped(t *testing.T) {
	route := policyRoute("high")
	for _, tc := range []struct{ name, api, base string }{
		{"lookalike host", "openai-compatible", "https://api.mistral.ai.example/v1"},
		{"other path", "openai-compatible", "https://api.mistral.ai/proxy/v1"},
		{"other port", "openai-compatible", "https://api.mistral.ai:444/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route.API, route.BaseURL = tc.api, tc.base
			top := policyBody(t, route, `{"model":"build","messages":[{"role":"user","content":"x"}]}`)
			policyWant(t, top, "thinking", `{"type":"enabled"}`)
			policyWant(t, top, "reasoning_effort", `"high"`)
		})
	}
}

// TestForcedExplicitStyleMisconfigurationStaysConfigurationError pins the
// existing behavior for an explicit route-level style. Every frozen candidate
// shares the same saved style and model level, so this is not a target refusal
// that routing could skip past.
func TestForcedExplicitStyleMisconfigurationStaysConfigurationError(t *testing.T) {
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://unknown.example.invalid/v1",
		ModelID: "glm-4.6", Thinking: "high", ThinkingStyle: thinking.StyleDeepSeek}
	for name, call := range map[string]func() error{
		"validation": func() error { return ValidateThinkingTarget(route) },
		"assembly": func() error {
			_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var upstreamErr *Error
			if err := call(); !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeInvalidTarget {
				t.Fatalf("error = %v, want %s", err, CodeInvalidTarget)
			}
		})
	}
}

func TestThinkingTargetValidationAndRedaction(t *testing.T) {
	known := policyRoute("high")
	if err := ValidateThinkingTarget(known); err != nil {
		t.Fatalf("known high target rejected: %v", err)
	}
	for _, level := range []string{thinking.Follow, ""} {
		route := policyRoute(level)
		if err := ValidateThinkingTarget(route); err != nil {
			t.Fatalf("%q target rejected: %v", level, err)
		}
	}
	low := policyRoute("low")
	refusal := policyError(t, ValidateThinkingTarget(low))
	if refusal.Target.BaseURL != thinking.MistralChatBaseURL || refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("target identity = %+v", refusal.Target)
	}
	if strings.Contains(refusal.Error(), "not-the-address") || strings.Contains(refusal.Error(), "public-alias") {
		t.Fatalf("error leaked provider or public identity: %v", refusal)
	}

	nonChat := policyRoute("high")
	nonChat.API = "openai-responses"
	if err := ValidateThinkingTarget(nonChat); err != nil {
		t.Fatalf("non-Chat target is task two's input: %v", err)
	}

	defaultTarget := policyRoute("low")
	defaultTarget.API, defaultTarget.BaseURL = "openai-compatible", "https://unknown.example.invalid/v1"
	if err := ValidateThinkingTarget(defaultTarget); err != nil {
		t.Fatalf("empty-style transition level rejected: %v", err)
	}

	const sentinel = "private-sentinel-value"
	route := configured.Route{UpstreamModel: "wire", API: "openai-compatible", BaseURL: "https://amd.example.invalid/v1",
		ModelID: "deepseek-v4.1-flash", Thinking: thinking.Follow, ThinkingStyle: thinking.StyleChatTemplate}
	_, err := AssembleBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"thinking":{"type":"`+sentinel+`"}}`))
	refusal = policyError(t, err)
	if strings.Contains(refusal.Error(), sentinel) {
		t.Fatalf("error leaked a request value: %v", refusal)
	}
}

// TestAssembleChatTargetBodyAppliesTheSamePolicy covers the converted-source
// entry point; both Chat assembly functions must agree.
func TestAssembleChatTargetBodyAppliesTheSamePolicy(t *testing.T) {
	route := policyRoute(thinking.Follow)
	body, err := AssembleChatTargetBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"low"}`))
	if err == nil || body != nil {
		t.Fatalf("inexpressible converted body admitted: %s/%v", body, err)
	}
	policyError(t, err)

	body, err = AssembleChatTargetBody(route, json.RawMessage(
		`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning":{"max_tokens":4096}}`))
	if err == nil || body != nil {
		t.Fatalf("unexpressible converted budget admitted: %s/%v", body, err)
	}
	if refusal := policyError(t, err); refusal.Field != "reasoning.max_tokens" {
		t.Fatalf("field = %q, want reasoning.max_tokens", refusal.Field)
	}

	body, err = AssembleChatTargetBody(route, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	policyWant(t, top, "reasoning_effort", `"high"`)
}

// TestMistralPreparationStillOwnsAddressRules proves the model policy leaves the
// approved #133 store/history normalization intact.
func TestMistralPreparationStillOwnsAddressRules(t *testing.T) {
	route := policyRoute(thinking.Follow)
	route.ProviderID = "mistral"
	route.API, route.BaseURL = "openai-compatible", "https://api.mistral.ai/v1"
	assembled, err := AssembleBody(route, json.RawMessage(`{"model":"build","store":false,"messages":[`+
		`{"role":"assistant","reasoning_content":"earlier","content":null},{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareNativeRequest(route, assembled, false, "synthetic-key", "")
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(prepared.Body, &top); err != nil {
		t.Fatal(err)
	}
	policyWant(t, top, "reasoning_effort", `"high"`)
	policyWant(t, top, "store", "")
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	if got := string(messages[0]["content"]); got != `[{"type":"thinking","thinking":[{"type":"text","text":"earlier"}]}]` {
		t.Fatalf("history thinking shape = %s", got)
	}
}
