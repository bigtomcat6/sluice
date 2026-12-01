package thinking

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// TestTargetRuleMatchesExactTarget pins the model layer of the compatibility
// table: the protocol, canonical base URL and configured upstream model must all
// match exactly. Provider IDs and public aliases are not part of the key.
func TestTargetRuleMatchesExactTarget(t *testing.T) {
	target := Target{
		Protocol: ProtocolOpenAIChat,
		BaseURL:  MistralChatBaseURL,
		Model:    "deepseek-v4-1-flash-1017",
	}
	if _, ok := TargetRule(target); !ok {
		t.Fatal("known target has no rule")
	}
	for _, tc := range []struct {
		name   string
		target Target
	}{
		{"case", Target{"OpenAI-Chat", target.BaseURL, target.Model}},
		{"trailing slash", Target{target.Protocol, target.BaseURL + "/", target.Model}},
		{"default port", Target{target.Protocol, "https://api.mistral.ai:443/v1", target.Model}},
		{"suffix lookalike", Target{target.Protocol, "https://api.mistral.ai.example/v1", target.Model}},
		{"different path", Target{target.Protocol, "https://api.mistral.ai/proxy/v1", target.Model}},
		{"different port", Target{target.Protocol, "https://api.mistral.ai:444/v1", target.Model}},
		{"other protocol", Target{"openai-responses", target.BaseURL, target.Model}},
		{"public alias", Target{target.Protocol, target.BaseURL, "deepseek-v4.1-flash"}},
		{"suffix model", Target{target.Protocol, target.BaseURL, target.Model + "-preview"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := TargetRule(tc.target); ok {
				t.Fatalf("TargetRule(%+v) matched; the key must be exact", tc.target)
			}
		})
	}
}

// TestMistralDeepSeekTargetMatrix pins the only model row in the first version.
// Its rows are the values that may be forced; low and every other level are
// deliberately absent because they are unverified or unsupported.
func TestMistralDeepSeekTargetMatrix(t *testing.T) {
	target := Target{ProtocolOpenAIChat, MistralChatBaseURL, "deepseek-v4-1-flash-1017"}
	rule, ok := TargetRule(target)
	if !ok {
		t.Fatal("known target has no rule")
	}
	if rule.ControlField != "reasoning_effort" || !rule.DefaultOn {
		t.Fatalf("rule = %+v, want reasoning_effort with thinking on by default", rule)
	}
	if got, want := rule.Efforts, []string{"high", "max"}; !slices.Equal(got, want) {
		t.Fatalf("efforts = %v, want %v", got, want)
	}
	for _, tc := range []struct{ level, want string }{
		{"off", `{"reasoning_effort":"none"}`},
		{"on", `{"reasoning_effort":"high"}`},
		{"high", `{"reasoning_effort":"high"}`},
		{"max", `{"reasoning_effort":"max"}`},
	} {
		t.Run(tc.level, func(t *testing.T) {
			got, ok := rule.Parameters(tc.level)
			if !ok {
				t.Fatalf("level %q is not expressible", tc.level)
			}
			var want map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("parameters = %v, want %s", got, tc.want)
			}
		})
	}
	for _, level := range []string{"follow", "low", "medium", "", "HIGH"} {
		if _, ok := rule.Parameters(level); ok {
			t.Fatalf("level %q unexpectedly expressible", level)
		}
	}
	for _, effort := range []string{"high", "max"} {
		if !rule.SupportsEffort(effort) {
			t.Fatalf("effort %q unexpectedly unsupported", effort)
		}
	}
	for _, effort := range []string{"none", "low", "medium", "on", ""} {
		if rule.SupportsEffort(effort) {
			t.Fatalf("effort %q unexpectedly supported", effort)
		}
	}
}

// TestTargetRuleReturnsFreshParameters keeps static table values immutable: a
// caller editing one response must not change the next resolution.
func TestTargetRuleReturnsFreshParameters(t *testing.T) {
	rule, ok := TargetRule(Target{ProtocolOpenAIChat, MistralChatBaseURL, "deepseek-v4-1-flash-1017"})
	if !ok {
		t.Fatal("known target has no rule")
	}
	first, ok := rule.Parameters("high")
	if !ok {
		t.Fatal("high is not expressible")
	}
	first["reasoning_effort"][0] = 'X'
	delete(first, "reasoning_effort")
	second, _ := rule.Parameters("high")
	if string(second["reasoning_effort"]) != `"high"` {
		t.Fatalf("static table mutated: %v", second)
	}
	rule.Efforts[0] = "low"
	again, _ := TargetRule(Target{ProtocolOpenAIChat, MistralChatBaseURL, "deepseek-v4-1-flash-1017"})
	if !slices.Equal(again.Efforts, []string{"high", "max"}) {
		t.Fatalf("efforts slice aliases table: %v", again.Efforts)
	}
}

// TestAddressRuleIsExactTarget pins the address layer independently of a model
// row: only the exact canonical Chat endpoint is known.
func TestAddressRuleIsExactTarget(t *testing.T) {
	if !AddressRule(ProtocolOpenAIChat, MistralChatBaseURL) {
		t.Fatal("Mistral Chat address is not known")
	}
	for _, tc := range []struct{ protocol, base string }{
		{"openai-responses", MistralChatBaseURL},
		{ProtocolOpenAIChat, MistralChatBaseURL + "/"},
		{ProtocolOpenAIChat, "https://api.mistral.ai:443/v1"},
		{ProtocolOpenAIChat, "https://api.mistral.ai.example/v1"},
		{ProtocolOpenAIChat, "https://api.mistral.ai/proxy/v1"},
	} {
		if AddressRule(tc.protocol, tc.base) {
			t.Fatalf("AddressRule(%q, %q) matched; the key must be exact", tc.protocol, tc.base)
		}
	}
}
