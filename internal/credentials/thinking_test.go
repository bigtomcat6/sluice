package credentials

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func thinkingDocument(model, global, local string) []byte {
	return []byte(`{"version":1,"models":[{"id":"` + model + `","context_limit":100,"output_limit":10` + global + `}],"providers":[],"links":[{"id":"build","models":["` + model + `"],"model":"` + model + `","providers":[]` + local + `}],"retired":{"providers":[]}}`)
}

// Rejecting valid saved levels, admitting the wrong model's levels, or treating
// null map values as empty strings all break this trust-boundary contract.
func TestThinkingRouterValidation(t *testing.T) {
	for _, tc := range []struct {
		id     string
		levels []string
	}{
		{"deepseek-v4.1-flash", []string{"follow", "off", "low", "high", "max"}},
		{"deepseek-v4.1-pro", []string{"follow", "off", "low", "high", "max"}},
		{"unknown", []string{"follow", "off", "low", "high", "max"}},
		{"glm-4.6", []string{"follow", "off", "on"}},
		{"gpt-oss-120b", []string{"follow", "low", "medium", "high"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			for _, level := range []string{"follow", "off", "low", "medium", "high", "max", "on", "", "HIGH"} {
				allowed := false
				for _, v := range tc.levels {
					allowed = allowed || v == level
				}
				for _, scope := range []string{"global", "local"} {
					t.Run(scope+"/"+level, func(t *testing.T) {
						global, local := `,"thinking":"`+level+`"`, ""
						path := "models[0].thinking"
						valid := allowed && level != "follow"
						if level == "" {
							path = "router.models[0].thinking"
						}
						if scope == "local" {
							global, local = "", `,"thinking":{"`+tc.id+`":"`+level+`"}`
							path, valid = "links[0].thinking."+tc.id, allowed
						}
						_, err := ParseRouter(thinkingDocument(tc.id, global, local))
						if valid {
							if err != nil {
								t.Fatal(err)
							}
						} else {
							var field *RouterValidationError
							if !errors.As(err, &field) || field.Path != path {
								t.Fatalf("want %s rejection, got %v", path, err)
							}
						}
					})
				}
			}
		})
	}
}

// thinkingStyleDocument builds a schema-4 document with one custom provider
// carrying the given thinking_style spelling.
func thinkingStyleDocument(style string) []byte {
	return []byte(`{"version":4,"models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","preset":null,"base_url":"https://example.com/v1","auth":{"type":"api","key":"k"},"models":[{"model":"m"}]` + style + `}],"links":[{"id":"build","models":["m"],"model":"m"}],"target_groups":[],"retired":{"providers":[]}}`)
}

// The provider thinking_style selects the thinking wire shape at request time;
// an unknown spelling must be refused at both the saved-document and control
// boundaries instead of silently degrading to the DeepSeek switch.
func TestThinkingStyleProviderValidation(t *testing.T) {
	for _, tc := range []struct{ raw, path string }{
		{"", ""},
		{`,"thinking_style":"deepseek"`, ""},
		{`,"thinking_style":"chat_template_kwargs"`, ""},
		{`,"thinking_style":"reasoning_effort"`, "providers[0].thinking_style"},
		{`,"thinking_style":"effort"`, "providers[0].thinking_style"},
		{`,"thinking_style":"DEEPSEEK"`, "providers[0].thinking_style"},
		{`,"thinking_style":null`, "router.providers[0].thinking_style"},
		{`,"thinking_style":7`, "router.providers[0].thinking_style"},
	} {
		_, err := ParseRouter(thinkingStyleDocument(tc.raw))
		if tc.path == "" {
			if err != nil {
				t.Fatalf("style %q: want acceptance, got %v", tc.raw, err)
			}
			continue
		}
		var field *RouterValidationError
		if !errors.As(err, &field) || field.Path != tc.path {
			t.Fatalf("style %q: want %s rejection, got %v", tc.raw, tc.path, err)
		}
	}
}

func TestThinkingRouterStrictShapeAndCanonicalOmission(t *testing.T) {
	for _, tc := range []struct{ global, local, path string }{
		{`,"thinking":null`, "", "router.models[0].thinking"},
		{`,"thinking":true`, "", "router.models[0].thinking"},
		{"", `,"thinking":null`, "router.links[0].thinking"},
		{"", `,"thinking":[]`, "router.links[0].thinking"},
		{"", `,"thinking":{"m":null}`, "router.links[0].thinking.m"},
		{"", `,"thinking":{"m":1}`, "router.links[0].thinking.m"},
		{"", `,"thinking":{"absent":"high"}`, "links[0].thinking"},
		{`,"thinking_levels":["follow"]`, "", "router.models[0]"},
		{`,"thinking_known":true`, "", "router.models[0]"},
	} {
		_, err := ParseRouter(thinkingDocument("m", tc.global, tc.local))
		var field *RouterValidationError
		if !errors.As(err, &field) || field.Path != tc.path {
			t.Errorf("want %s, got %v", tc.path, err)
		}
	}
	for _, local := range []string{"", `,"thinking":{}`} {
		doc, err := ParseRouter(thinkingDocument("m", "", local))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "router.json")
		if _, err := WriteRouter(path, doc); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(raw), "thinking") || doc.Version != 1 {
			t.Fatalf("canonical old/follow document: %s %v", raw, err)
		}
	}
}

func TestThinkingCandidateOmissionRemovesAndOwnsMaps(t *testing.T) {
	current, err := ParseRouter(thinkingDocument("m", `,"thinking":"high"`, `,"thinking":{"m":"max"}`))
	if err != nil {
		t.Fatal(err)
	}
	current.Links[0].Body = map[string]json.RawMessage{"seed": json.RawMessage(`9223372036854775807`)}
	links := []RouterLink{{ID: "build", Model: "m", Models: []string{"m"}, Providers: []string{}}}
	models := []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}}
	next, err := BuildRouterCandidate(current, models, []RouterProvider{}, links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(next)
	if strings.Contains(string(raw), "thinking") || string(next.Links[0].Body["seed"]) != `9223372036854775807` {
		t.Fatalf("thinking must clear but hidden body must stay: %s", raw)
	}
	next, err = BuildRouterCandidate(current, current.Models, []RouterProvider{}, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise ownership through JSON so the RED run compiles before new fields exist.
	var projection map[string]any
	b, _ := json.Marshal(next)
	_ = json.Unmarshal(b, &projection)
	if projection["links"].([]any)[0].(map[string]any)["thinking"].(map[string]any)["m"] != "max" {
		t.Fatal("lost local thinking")
	}
	next.Links[0].Thinking["m"] = "low"
	next.Models[0].Thinking = "off"
	if current.Links[0].Thinking["m"] != "max" || current.Models[0].Thinking != "high" {
		t.Fatal("candidate aliases input thinking")
	}
}

func officialAliasDocument(baseURL, modelThinking, linkThinking string) []byte {
	return []byte(`{"version":6,"models":[{"id":"large","context_limit":1000,"output_limit":200` + modelThinking + `}],"providers":[{"id":"official","name":"OpenAI","preset":null,"base_url":"` + baseURL + `","protocol":"openai-responses","auth":{"type":"api","key":"FAKE_ALIAS_ONLY"},"models":[{"model":"large","upstream":"gpt-5.4"}]}],"links":[{"id":"build","models":["large"],"model":"large","route":[{"provider":"official"}],"attempts":1` + linkThinking + `}],"retired":{"providers":[]}}`)
}

// exactMistralDocument maps one public alias to the exact Mistral target whose
// table row spells only off/on/high/max.
func exactMistralDocument(modelID, modelThinking, linkThinking string) []byte {
	return []byte(`{"version":6,"models":[{"id":"` + modelID + `","context_limit":1000,"output_limit":200` + modelThinking + `}],"providers":[{"id":"mistral","name":"Mistral","preset":null,"base_url":"https://api.mistral.ai/v1","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_MISTRAL_ONLY"},"models":[{"model":"` + modelID + `","upstream":"deepseek-v4-1-flash-1017"}]}],"links":[{"id":"build","models":["` + modelID + `"],"model":"` + modelID + `","route":[{"provider":"mistral"}],"attempts":1` + linkThinking + `}],"retired":{"providers":[]}}`)
}

// The public gpt-oss-120b alias spells low/medium/high; the exact
// Mistral row spells off/high/max. The union must load (an older build may have
// saved either spelling) while a save accepts only what the exact target spells.
const exactMistralModel = "gpt-oss-120b"

func TestThinkingRouterExactStyleMatchesDispatch(t *testing.T) {
	doc, err := ParseRouter(exactMistralDocument(exactMistralModel, "", `,"thinking":{"`+exactMistralModel+`":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].ThinkingStyle = "chat_template_kwargs"
	levels, _ := RouterThinkingLevels(doc, exactMistralModel)
	if len(levels) != 1 || levels[0] != "follow" {
		t.Errorf("incompatible explicit style was advertised: %v", levels)
	}
	if _, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil); err == nil {
		t.Error("saved a level the dispatch policy refuses")
	}
}

func TestThinkingRouterUsesInstanceModelKey(t *testing.T) {
	doc, err := ParseRouter(exactMistralDocument(exactMistralModel, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = append(doc.Models, RouterModel{ID: "client-alias", ContextLimit: 100, OutputLimit: 10})
	link := &doc.Links[0]
	link.Model, link.Models, link.SpecMode = "client-alias", []string{"client-alias"}, routepolicy.SpecModeMin
	link.Route = []routepolicy.Card{{Provider: "mistral", Model: exactMistralModel}}
	link.Thinking = map[string]string{"client-alias": "high"}
	if _, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil); err == nil {
		t.Error("saved a thinking override under a key dispatch never looks up")
	}
	link.Thinking = map[string]string{exactMistralModel: "high"}
	if next, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil); err != nil || next.Links[0].Thinking[exactMistralModel] != "high" {
		t.Fatalf("could not save the reachable instance's model key: %v", err)
	}
}

func TestThinkingRouterRejectsLevelNoExactTargetCanSpell(t *testing.T) {
	for _, scope := range []string{"model", "link"} {
		for _, level := range []string{"low", "medium"} {
			t.Run(scope+"/"+level, func(t *testing.T) {
				modelThinking, linkThinking := "", ""
				if scope == "model" {
					modelThinking = `,"thinking":"` + level + `"`
				} else {
					linkThinking = `,"thinking":{"` + exactMistralModel + `":"` + level + `"}`
				}
				doc, err := ParseRouter(exactMistralDocument(exactMistralModel, modelThinking, linkThinking))
				if err != nil {
					t.Fatalf("load validation must tolerate the saved level: %v", err)
				}
				_, err = BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil)
				var field *RouterValidationError
				want := "models[0].thinking"
				if scope == "link" {
					want = "links[0].thinking." + exactMistralModel
				}
				if !errors.As(err, &field) || field.Path != want {
					t.Fatalf("save accepted %q (%v); want %s rejection", level, err, want)
				}
			})
		}
	}
	for _, scope := range []string{"model", "link"} {
		for _, level := range []string{"off", "on", "high", "max"} {
			t.Run(scope+"/accepts_"+level, func(t *testing.T) {
				modelThinking, linkThinking := "", ""
				if scope == "model" {
					modelThinking = `,"thinking":"` + level + `"`
				} else {
					linkThinking = `,"thinking":{"` + exactMistralModel + `":"` + level + `"}`
				}
				doc, err := ParseRouter(exactMistralDocument(exactMistralModel, modelThinking, linkThinking))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil); err != nil {
					t.Fatalf("exact target level %q refused: %v", level, err)
				}
			})
		}
	}
}

// The projected vocabulary follows the exact target rows: the alias row's low
// cannot be offered when every configured target for the model is the exact
// Mistral row. An unresolved target keeps the public row.
func TestRouterThinkingLevelsFollowsExactTargetRows(t *testing.T) {
	doc, err := ParseRouter(exactMistralDocument(exactMistralModel, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	levels, known := RouterThinkingLevels(doc, exactMistralModel)
	if !known {
		t.Fatal("the public row should stay known")
	}
	for _, level := range []string{"low", "medium"} {
		if containsLevel(levels, level) {
			t.Fatalf("exact target offered unsupported %q: %v", level, levels)
		}
	}
	for _, level := range []string{"follow", "off", "on", "high", "max"} {
		if !containsLevel(levels, level) {
			t.Fatalf("exact target lost %q: %v", level, levels)
		}
	}
	// A second, unresolved target can express the public vocabulary, so the
	// alias row returns.
	doc.Providers = append(doc.Providers, RouterProvider{ID: "plain", Protocol: protocol.OpenAIChat, BaseURL: "https://plain.invalid/v1", Models: []RouterProviderModel{{Model: exactMistralModel}}})
	levels, _ = RouterThinkingLevels(doc, exactMistralModel)
	for _, level := range []string{"low", "medium", "max"} {
		if !containsLevel(levels, level) {
			t.Fatalf("unresolved target lost %q: %v", level, levels)
		}
	}
	doc.Providers[1].Auth = RouterAuth{Type: "api", Key: "FAKE_OTHER_ONLY"}
	doc.Links[0].Thinking = map[string]string{exactMistralModel: "low"}
	if _, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "not supported by any configured target") {
		t.Fatalf("an off-route provider must not widen route choices: %v", err)
	}
}

func containsLevel(levels []string, level string) bool {
	for _, candidate := range levels {
		if candidate == level {
			return true
		}
	}
	return false
}

// TestThinkingRouterOfficialAliasMedium pins both saved scopes: a public alias
// mapped to the exact official gpt-5.4 accepts forced medium, while the same
// alias on another address keeps the public model's vocabulary.
func TestThinkingRouterOfficialAliasMedium(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"model scope", officialAliasDocument("https://api.openai.com/v1", `,"thinking":"medium"`, "")},
		{"link scope", officialAliasDocument("https://api.openai.com/v1", "", `,"thinking":{"large":"medium"}`)},
		{"link scope equivalent URL", officialAliasDocument("https://API.OPENAI.COM:443/v1/", "", `,"thinking":{"large":"medium"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseRouter(tc.raw)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			levels, known := RouterThinkingLevels(doc, "large")
			if known {
				t.Fatalf("alias reported as a known public model")
			}
			if levels[0] != "follow" || !containsLevel(levels, "medium") {
				t.Fatalf("levels = %v, want follow first and medium on the official wire mapping", levels)
			}
			if tc.name == "model scope" {
				if doc.Models[0].Thinking != "medium" {
					t.Fatalf("model thinking = %q", doc.Models[0].Thinking)
				}
			} else if doc.Links[0].Thinking["large"] != "medium" {
				t.Fatalf("link thinking = %v", doc.Links[0].Thinking)
			}
		})
	}

	for _, base := range []string{
		"https://proxy.invalid/v1",
		"https://API.OPENAI.COM.EVIL:443/v1/",
		"https://API.OPENAI.COM:444/v1/",
		"https://API.OPENAI.COM:443/proxy/v1/",
	} {
		t.Run(base, func(t *testing.T) {
			doc, err := ParseRouter(officialAliasDocument(base, "", ""))
			if err != nil {
				t.Fatal(err)
			}
			if levels, _ := RouterThinkingLevels(doc, "large"); containsLevel(levels, "medium") {
				t.Fatalf("non-official alias offered medium: %v", levels)
			}
			if _, err := ParseRouter(officialAliasDocument(base, `,"thinking":"medium"`, "")); err == nil {
				t.Fatal("non-official alias accepted forced medium")
			}
		})
	}
}
