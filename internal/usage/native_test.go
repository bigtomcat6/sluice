package usage

import (
	"encoding/json"
	"sluice/internal/protocol"
	"testing"
)

func TestNativeUsageProjectionAndMerge(t *testing.T) {
	parse := func(raw string) Observation { return NormalizeNative(protocol.OpenAIChat, json.RawMessage(raw)) }
	missing := parse(`{"usage":null}`)
	if missing.State != UsageMissing {
		t.Fatal(missing.State)
	}
	first := parse(`{"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
	if first.State != UsagePartial {
		t.Fatal(first.State)
	}
	next := MergeNative(first, parse(`{"usage":{"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":5}}`))
	if next.State != UsageComplete || *next.Usage.PromptTokens != 10 || *next.Usage.CachedTokens != 0 || *next.Usage.OutputTokens != 5 {
		t.Fatalf("bad cumulative facts %#v", next)
	}
	next = MergeNative(next, missing)
	if next.State != UsageComplete || *next.Usage.OutputTokens != 5 {
		t.Fatal("unknown cleared previous count")
	}
	next = MergeNative(next, parse(`{"usage":{"completion_tokens":-1}}`))
	next = MergeNative(next, first)
	if next.State != UsageInvalid || next.Usage.PromptTokens != nil || next.Usage.OutputTokens != nil || next.Usage.CachedTokens != nil {
		t.Fatal("invalid not sticky/empty")
	}
	bad := MergeNative(parse(`{"usage":{"prompt_tokens":1}}`), parse(`{"usage":{"prompt_tokens_details":{"cached_tokens":2}}}`))
	if bad.State != UsageInvalid || bad.Usage.PromptTokens != nil {
		t.Fatal("merged cache exceeds input")
	}
}

// TestSystemOneNativeUsageProjection fixes the decision protocol's existing
// nullable projection. System One reports no verified cache counter, so the
// state stays partial rather than claiming a complete or zero-filled record.
func TestSystemOneNativeUsageProjection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    string
		state  UsageState
		prompt *int64
		output *int64
	}{
		{name: "partial_cache_unknown", raw: `{"usage":{"input_tokens":11,"output_tokens":7}}`, state: UsagePartial, prompt: i64(11), output: i64(7)},
		{name: "zero_known", raw: `{"usage":{"input_tokens":0,"output_tokens":0}}`, state: UsagePartial, prompt: i64(0), output: i64(0)},
		{name: "missing", raw: `{"answers":{}}`, state: UsageMissing},
		{name: "null", raw: `{"usage":null}`, state: UsageMissing},
		{name: "invalid_negative", raw: `{"usage":{"input_tokens":-1}}`, state: UsageInvalid},
		{name: "invalid_overflow", raw: `{"usage":{"output_tokens":9223372036854775808}}`, state: UsageInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := NormalizeNative(protocol.SystemOne, json.RawMessage(tc.raw))
			if o.State != tc.state {
				t.Fatalf("state=%s, want %s", o.State, tc.state)
			}
			if !ptrEqual(o.Usage.PromptTokens, tc.prompt) || !ptrEqual(o.Usage.OutputTokens, tc.output) {
				t.Fatalf("usage=%#v, want prompt=%v output=%v", o.Usage, tc.prompt, tc.output)
			}
			if o.Usage.CachedTokens != nil {
				t.Fatalf("cache was not left unknown: %v", *o.Usage.CachedTokens)
			}
		})
	}
}
