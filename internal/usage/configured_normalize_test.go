package usage

import "testing"

func TestConfiguredUsageUnknownIsNotZero(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		state UsageState
	}{
		{`null`, UsageMissing}, {`{}`, UsageMissing}, {`{"total_tokens":10,"vendor":3}`, UsageMissing},
		{`{"prompt_tokens":3,"completion_tokens":2}`, UsagePartial},
		{`{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}`, UsageComplete},
		{`{"prompt_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}`, UsageInvalid},
		{`{"prompt_tokens":-1}`, UsageInvalid}, {`{"prompt_tokens":1.5}`, UsageInvalid}, {`{"prompt_tokens":9223372036854775808}`, UsageInvalid}, {`{"completion_tokens":"2"}`, UsageInvalid}, {`{"prompt_tokens_details":[]}`, UsageInvalid},
	} {
		u, state, err := NormalizeChat([]byte(tc.raw))
		if state != tc.state || (err != nil) != (tc.state == UsageInvalid) {
			t.Fatalf("%s: %+v %s %v", tc.raw, u, state, err)
		}
		if tc.state == UsageMissing && (u.PromptTokens != nil || u.CachedTokens != nil || u.OutputTokens != nil) {
			t.Fatal("unknown filled with zero")
		}
		if tc.state == UsagePartial && u.CachedTokens != nil {
			t.Fatal("cached derived")
		}
	}
}
