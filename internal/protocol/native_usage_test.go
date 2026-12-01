package protocol

import (
	"encoding/json"
	"testing"
)

func assertCount(t *testing.T, got *int64, want *int64) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("counter got %v want %v", got, want)
	}
}

func TestNativeUsageFacts(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		id                   ID
		raw                  string
		input, cache, output *int64
	}{
		{"chat_null", OpenAIChat, `{"usage":{"prompt_tokens":null,"completion_tokens":null}}`, nil, nil, nil},
		{"chat_zero", OpenAIChat, `{"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`, int64p(0), int64p(0), int64p(0)},
		{"responses", OpenAIResponses, `{"response":{"usage":{"input_tokens":5,"output_tokens":0,"input_tokens_details":{"cached_tokens":null}}}}`, int64p(5), nil, int64p(0)},
		{"anthropic", AnthropicMessages, `{"message":{"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":2}}}`, int64p(15), int64p(7), int64p(2)},
		{"anthropic_missing", AnthropicMessages, `{"usage":{"input_tokens":3,"cache_read_input_tokens":7}}`, nil, int64p(7), nil},
		{"gemini_missing_thoughts", Gemini, `{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":3}}`, int64p(10), int64p(2), nil},
		{"gemini_zero_thoughts", Gemini, `{"usageMetadata":{"candidatesTokenCount":3,"thoughtsTokenCount":0}}`, nil, nil, int64p(3)},
		{"ollama", Ollama, `{"prompt_eval_count":5,"eval_count":4}`, int64p(5), nil, int64p(4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ReadUsage(tc.id, json.RawMessage(tc.raw))
			if o.Invalid {
				t.Fatal("valid usage invalid")
			}
			assertCount(t, o.Usage.InputTokens, tc.input)
			assertCount(t, o.Usage.CachedTokens, tc.cache)
			assertCount(t, o.Usage.OutputTokens, tc.output)
		})
	}
}

func TestNativeUsageOverflowAndAccumulation(t *testing.T) {
	for _, tc := range []struct {
		id  ID
		raw string
	}{
		{OpenAIChat, `{"usage":{"prompt_tokens":-1}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens":"1"}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens":1.0}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens":9223372036854775808}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens_details":[]}}`},
		{OpenAIChat, `{"usage":{"prompt_tokens":0,"prompt_tokens":1}}`},
		{AnthropicMessages, `{"usage":{"input_tokens":9223372036854775807,"cache_creation_input_tokens":1,"cache_read_input_tokens":0}}`},
		{Gemini, `{"usageMetadata":{"candidatesTokenCount":9223372036854775807,"thoughtsTokenCount":1}}`},
	} {
		o := ReadUsage(tc.id, json.RawMessage(tc.raw))
		if !o.Invalid || o.Usage.Known() {
			t.Fatalf("invalid usage retained facts for %s", tc.id)
		}
	}
	first := Usage{InputTokens: int64p(10), OutputTokens: int64p(3)}
	next := first.merge(Usage{OutputTokens: int64p(5)})
	assertCount(t, next.InputTokens, int64p(10))
	assertCount(t, next.OutputTokens, int64p(5))
}

// TestSystemOneUsageObservation fixes the decision protocol's native usage
// profile: only the top-level snake_case input_tokens/output_tokens counters
// count. There is no verified cache or reasoning counter, so those stay
// unknown. Malformed telemetry is explicitly invalid and never becomes a
// pseudo-count, while otherwise valid answers still pass response validation.
func TestSystemOneUsageObservation(t *testing.T) {
	answers := `"answers":{"q":{"type":"noul","noul":0}}`
	for _, tc := range []struct {
		name          string
		raw           string
		input, output *int64
		invalid       bool
	}{
		{name: "input_and_output", raw: `{` + answers + `,"usage":{"input_tokens":11,"output_tokens":7}}`, input: int64p(11), output: int64p(7)},
		{name: "zero_is_known", raw: `{` + answers + `,"usage":{"input_tokens":0,"output_tokens":0}}`, input: int64p(0), output: int64p(0)},
		{name: "null_counters_unknown", raw: `{"usage":{"input_tokens":null,"output_tokens":null}}`},
		{name: "missing_usage_unknown", raw: `{` + answers + `}`},
		{name: "answer_score_is_not_usage", raw: `{"answers":{"q":{"type":"score","score":123456,"confidence":0.99}}}`},
		{name: "sibling_counters_are_not_usage", raw: `{"input_tokens":5,"output_tokens":6}`},
		{name: "null_usage_unknown", raw: `{"usage":null}`},
		{name: "only_known_counter", raw: `{` + answers + `,"usage":{"input_tokens":3}}`, input: int64p(3)},
		{name: "ignore_siblings_and_unknown_fields", raw: `{"input_tokens":99,"output_tokens":98,"usage":{"input_tokens":1,"output_tokens":2,"cached_tokens":7,"total_tokens":500,"confidence":0.9}}`, input: int64p(1), output: int64p(2)},
		{name: "invalid_negative", raw: `{"usage":{"input_tokens":-1}}`, invalid: true},
		{name: "invalid_fraction", raw: `{"usage":{"input_tokens":1.0}}`, invalid: true},
		{name: "invalid_string", raw: `{"usage":{"output_tokens":"7"}}`, invalid: true},
		{name: "invalid_overflow", raw: `{"usage":{"input_tokens":9223372036854775808}}`, invalid: true},
		{name: "invalid_usage_shape", raw: `{"usage":[]}`, invalid: true},
		{name: "invalid_duplicate_counter", raw: `{"usage":{"input_tokens":1,"input_tokens":2}}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ReadUsage(SystemOne, json.RawMessage(tc.raw))
			if o.Invalid != tc.invalid {
				t.Fatalf("invalid=%v, want %v", o.Invalid, tc.invalid)
			}
			assertCount(t, o.Usage.InputTokens, tc.input)
			assertCount(t, o.Usage.OutputTokens, tc.output)
			assertCount(t, o.Usage.CachedTokens, nil)
			assertCount(t, o.Usage.ReasoningTokens, nil)
		})
	}

	t.Run("invalid telemetry does not fail answers", func(t *testing.T) {
		body := []byte(`{"answers":{"q":{"type":"noul","noul":0}},"usage":{"input_tokens":-1}}`)
		if err := ValidateSystemOneResponse(body); err != nil {
			t.Fatalf("valid answers rejected: %v", err)
		}
		if o := ReadUsage(SystemOne, body); !o.Invalid || o.Usage.Known() {
			t.Fatalf("invalid usage retained facts: %#v", o)
		}
	})
}
