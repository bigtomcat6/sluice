package usage

import (
	"encoding/json"
	"strings"
	"testing"
)

// Catches fallback masking an invalid primary, treating unknown as zero, and
// counting reasoning or total tokens as output a second time.
func TestHotCacheFallback(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		state     UsageState
		p, c, o   *int64
	}{
		{"primary zero", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(0), i64(2)},
		{"primary wins", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3},"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(3), i64(2)},
		{"primary ignores invalid fallback", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":-1}`, UsageComplete, i64(10), i64(0), i64(2)},
		{"fallback", `{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(8), i64(2)},
		{"primary null", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":null},"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(8), i64(2)},
		{"details null", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":null,"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(8), i64(2)},
		{"details absent counter", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{},"prompt_cache_hit_tokens":8}`, UsageComplete, i64(10), i64(8), i64(2)},
		{"fallback zero", `{"prompt_cache_hit_tokens":0}`, UsagePartial, nil, i64(0), nil},
		{"unknown cache", `{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":null}`, UsagePartial, i64(10), nil, i64(2)},
		{"unknown", `{}`, UsageMissing, nil, nil, nil},
		{"null", `null`, UsageMissing, nil, nil, nil},
		{"absent", ``, UsageMissing, nil, nil, nil},
		{"all null", `{"prompt_tokens":null,"completion_tokens":null,"prompt_tokens_details":{"cached_tokens":null},"prompt_cache_hit_tokens":null}`, UsageMissing, nil, nil, nil},
		{"output not reasoning", `{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":8,"total_tokens":999,"completion_tokens_details":{"reasoning_tokens":7}}`, UsageComplete, i64(10), i64(8), i64(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, state, err := NormalizeChat(json.RawMessage(tc.raw))
			if err != nil || state != tc.state || !ptrEqual(u.PromptTokens, tc.p) || !ptrEqual(u.CachedTokens, tc.c) || !ptrEqual(u.OutputTokens, tc.o) {
				t.Fatalf("usage=%+v state=%s err=%v", u, state, err)
			}
		})
	}
}

func TestHotUsageInvalid(t *testing.T) {
	for _, raw := range []string{
		`{"prompt_tokens":-1}`, `{"completion_tokens":0.5}`, `{"completion_tokens":9223372036854775808}`,
		`{"prompt_tokens":5,"prompt_cache_hit_tokens":6}`, `{"prompt_tokens":5,"prompt_tokens_details":{"cached_tokens":6},"prompt_cache_hit_tokens":0}`,
		`{"prompt_tokens_details":[],"prompt_cache_hit_tokens":0}`, `[]`, `{"prompt_tokens":`,
	} {
		assertHotUsageInvalid(t, raw)
	}
	for _, value := range []string{"-1", "0.5", "9223372036854775808", `"SYNTHETIC_INVALID_COUNT"`, "true", "{}", "[]", "1e3"} {
		assertHotUsageInvalid(t, `{"prompt_tokens_details":{"cached_tokens":`+value+`},"prompt_cache_hit_tokens":0}`)
		assertHotUsageInvalid(t, `{"prompt_cache_hit_tokens":`+value+`}`)
	}
}

func assertHotUsageInvalid(t *testing.T, raw string) {
	t.Helper()
	u, state, err := NormalizeChat(json.RawMessage(raw))
	if err == nil || state != UsageInvalid || u.PromptTokens != nil || u.CachedTokens != nil || u.OutputTokens != nil {
		t.Fatalf("invalid usage retained: %+v %s %v", u, state, err)
	}
	if strings.Contains(err.Error(), "SYNTHETIC_INVALID_COUNT") || strings.Contains(err.Error(), raw) {
		t.Fatal("raw usage leaked to error")
	}
}
