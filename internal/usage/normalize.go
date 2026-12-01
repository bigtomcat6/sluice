package usage

import (
	"bytes"
	"encoding/json"
)

// NormalizeChat normalizes a standard chat usage object without a wire profile.
// A valid primary cached count (including zero) wins; unknown permits fallback,
// but invalid primary data is never masked by a valid fallback.
func NormalizeChat(raw json.RawMessage) (Usage, UsageState, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return Usage{}, UsageMissing, nil
	}
	if trimmed[0] != '{' {
		return Usage{}, UsageInvalid, usageErr(CodeMalformedUsage, "usage is not a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return Usage{}, UsageInvalid, usageErr(CodeMalformedUsage, "usage is not a JSON object")
	}

	prompt, err := countField(fields, "prompt_tokens")
	if err != nil {
		return Usage{}, UsageInvalid, err
	}
	cached, err := cachedField(fields, "prompt_tokens_details")
	if err == nil && cached == nil {
		cached, err = countField(fields, "prompt_cache_hit_tokens")
	}
	if err != nil {
		return Usage{}, UsageInvalid, err
	}
	output, err := countField(fields, "completion_tokens")
	if err != nil {
		return Usage{}, UsageInvalid, err
	}
	// The reasoning count is read for the answer-text metric only. A malformed
	// or out-of-range value stays unknown here: it must not change the legacy
	// three-counter state or turn an otherwise valid usage invalid. The new
	// metric rejects a missing pair on its own.
	reasoning := reasoningField(fields, "completion_tokens_details")

	// C is a subset of P, so C > P is internally inconsistent. total_tokens is
	// deliberately ignored: it never participates in arithmetic.
	if prompt != nil && cached != nil && *cached > *prompt {
		return Usage{}, UsageInvalid, usageErr(CodeInvalidUsage, "cached_tokens must not exceed prompt_tokens")
	}

	known := 0
	if prompt != nil {
		known++
	}
	if cached != nil {
		known++
	}
	if output != nil {
		known++
	}
	u := Usage{PromptTokens: prompt, CachedTokens: cached, OutputTokens: output, ReasoningTokens: reasoning}
	switch known {
	case 0:
		return Usage{}, UsageMissing, nil
	case 3:
		return u, UsageComplete, nil
	default:
		return u, UsagePartial, nil
	}
}

// reasoningField reads details.reasoning_tokens leniently. Unknown stays nil;
// an invalid value is treated as unknown instead of invalidating the legacy
// usage record, because only the new answer-text metric depends on this count.
func reasoningField(fields map[string]json.RawMessage, detailsName string) *int64 {
	raw, ok := fields[detailsName]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return nil
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &details); err != nil {
		return nil
	}
	reasoning, ok := details["reasoning_tokens"]
	if !ok {
		return nil
	}
	value, err := parseCount(reasoning, detailsName+".reasoning_tokens")
	if err != nil {
		return nil
	}
	return value
}

// countField parses one nullable integer counter. An absent or null field is
// unknown, not zero.
func countField(fields map[string]json.RawMessage, name string) (*int64, error) {
	raw, ok := fields[name]
	if !ok {
		return nil, nil
	}
	return parseCount(raw, name)
}

func parseCount(raw json.RawMessage, name string) (*int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	// Reject strings, booleans, arrays and objects before decoding a number.
	first := trimmed[0]
	if first != '-' && (first < '0' || first > '9') {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is not an integer", name)
	}
	var n json.Number
	if err := json.Unmarshal(trimmed, &n); err != nil {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is not an integer", name)
	}
	// Int64 rejects fractions, exponents and values beyond int64.
	v, err := n.Int64()
	if err != nil {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is not an in-range integer", name)
	}
	if v < 0 {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is negative", name)
	}
	return &v, nil
}

// cachedField reads prompt_tokens_details.cached_tokens. The details object is
// optional and may itself be null; a wrong type is invalid.
func cachedField(fields map[string]json.RawMessage, detailsName string) (*int64, error) {
	raw, ok := fields[detailsName]
	if !ok {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is not an object", detailsName)
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &details); err != nil {
		return nil, usageErr(CodeInvalidUsage, "usage field %q is not an object", detailsName)
	}
	cached, ok := details["cached_tokens"]
	if !ok {
		return nil, nil
	}
	return parseCount(cached, detailsName+".cached_tokens")
}
