package protocol

import (
	"encoding/json"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

const maxInt64 = int64(^uint64(0) >> 1)

// UsageObservation is one native usage read. Invalid means the usage object or
// one of its counters was malformed; Usage is then empty so no pseudo-counts
// survive. An absent or null usage is not invalid: it is simply unknown.
type UsageObservation struct {
	Usage   Usage
	Invalid bool
}

// ReadUsage extracts and validates the native usage object from a complete
// response body or one stream frame. Missing usage is unknown, never zero.
func ReadUsage(id ID, raw json.RawMessage) UsageObservation {
	if len(raw) == 0 {
		return UsageObservation{}
	}
	if len(raw) > maxResponseBytes {
		return UsageObservation{Invalid: true}
	}
	if !utf8.Valid(raw) || !jsonstrict.ValidUnicode(raw) {
		return UsageObservation{Invalid: true}
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return UsageObservation{Invalid: true}
	}
	if firstByte(raw) != '{' {
		// A stream terminal such as [DONE] is not a usage observation.
		return UsageObservation{}
	}
	top, err := decodeObject(raw, "usage")
	if err != nil {
		return UsageObservation{Invalid: true}
	}

	usageRaw, present, invalid := usageMember(id, top)
	if invalid {
		return UsageObservation{Invalid: true}
	}
	if !present {
		return UsageObservation{}
	}
	fields := top
	if usageRaw != nil {
		fields, err = decodeObject(usageRaw, "usage")
		if err != nil {
			return UsageObservation{Invalid: true}
		}
	}

	u, ok := readUsageFields(id, fields)
	if !ok {
		return UsageObservation{Invalid: true}
	}
	return UsageObservation{Usage: u}
}

// usageMember locates the usage object within a protocol's envelope. A nil raw
// with present true means the envelope itself is the usage object.
func usageMember(id ID, top object) (raw json.RawMessage, present, invalid bool) {
	switch id {
	case OpenAIChat:
		if raw, ok := top.get("usage"); ok {
			return raw, true, false
		}
		if hasCounters(top, "prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens") {
			return nil, true, false
		}
	case OpenAIResponses:
		if response, ok := top.get("response"); ok {
			envelope, err := decodeObject(response, "response")
			if err != nil {
				return nil, false, true
			}
			if raw, ok := envelope.get("usage"); ok {
				return raw, true, false
			}
			if hasCounters(envelope, "input_tokens", "output_tokens") {
				return response, true, false
			}
			return nil, false, false
		}
		if raw, ok := top.get("usage"); ok {
			return raw, true, false
		}
		if hasCounters(top, "input_tokens", "output_tokens") {
			return nil, true, false
		}
	case AnthropicMessages:
		if message, ok := top.get("message"); ok {
			envelope, err := decodeObject(message, "message")
			if err != nil {
				return nil, false, true
			}
			if raw, ok := envelope.get("usage"); ok {
				return raw, true, false
			}
			return nil, false, false
		}
		if raw, ok := top.get("usage"); ok {
			return raw, true, false
		}
		if hasCounters(top, "input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens") {
			return nil, true, false
		}
	case Gemini:
		if raw, ok := top.get("usageMetadata"); ok {
			return raw, true, false
		}
		if hasCounters(top, "promptTokenCount", "candidatesTokenCount", "thoughtsTokenCount", "cachedContentTokenCount") {
			return nil, true, false
		}
	case Ollama:
		if hasCounters(top, "prompt_eval_count", "eval_count") {
			return nil, true, false
		}
	case SystemOne:
		// System One reports usage only as a top-level object. Sibling
		// counters are not part of the fixed profile and are ignored.
		if raw, ok := top.get("usage"); ok {
			return raw, true, false
		}
	default:
		return nil, false, true
	}
	return nil, false, false
}

func hasCounters(o object, keys ...string) bool {
	for _, key := range keys {
		if _, ok := o.get(key); ok {
			return true
		}
	}
	return false
}

func readUsageFields(id ID, o object) (Usage, bool) {
	switch id {
	case OpenAIChat:
		return chatUsageFields(o)
	case OpenAIResponses:
		return responsesUsageFields(o)
	case AnthropicMessages:
		return anthropicUsageFields(o)
	case Gemini:
		return geminiUsageFields(o)
	case Ollama:
		return ollamaUsageFields(o)
	case SystemOne:
		return systemOneUsageFields(o)
	}
	return Usage{}, false
}

func chatUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	r.take(&r.u.InputTokens, "prompt_tokens")
	r.take(&r.u.OutputTokens, "completion_tokens")
	r.take(&r.u.CachedTokens, "prompt_tokens_details", "cached_tokens")
	r.take(&r.u.CachedTokens, "prompt_cache_hit_tokens")
	r.take(&r.u.ReasoningTokens, "completion_tokens_details", "reasoning_tokens")
	return checkedUsage(r)
}

func responsesUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	r.take(&r.u.InputTokens, "input_tokens")
	r.take(&r.u.OutputTokens, "output_tokens")
	r.take(&r.u.CachedTokens, "input_tokens_details", "cached_tokens")
	r.take(&r.u.ReasoningTokens, "output_tokens_details", "reasoning_tokens")
	return checkedUsage(r)
}

// anthropicUsageFields keeps Anthropic's split input counters. The whole
// prompt is known only when uncached, cache-write and cache-read counts are
// all known; an absent cache counter is unknown, not zero.
func anthropicUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	var uncached *int64
	r.take(&uncached, "input_tokens")
	r.take(&r.u.CacheWriteTokens, "cache_creation_input_tokens")
	r.take(&r.u.CachedTokens, "cache_read_input_tokens")
	r.take(&r.u.OutputTokens, "output_tokens")
	if uncached != nil && r.u.CacheWriteTokens != nil && r.u.CachedTokens != nil {
		sum, ok := addMax(*uncached, *r.u.CacheWriteTokens)
		if !ok {
			return Usage{}, false
		}
		sum, ok = addMax(sum, *r.u.CachedTokens)
		if !ok {
			return Usage{}, false
		}
		r.u.InputTokens = &sum
	}
	return checkedUsage(r)
}

// geminiUsageFields follows Gemini's split output. candidatesTokenCount
// excludes thoughts, which thoughtsTokenCount reports only for thinking
// models. Without that field the whole output is unknown, not the candidate
// count alone.
func geminiUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	var candidates *int64
	r.take(&r.u.InputTokens, "promptTokenCount")
	r.take(&candidates, "candidatesTokenCount")
	r.take(&r.u.ReasoningTokens, "thoughtsTokenCount")
	r.take(&r.u.CachedTokens, "cachedContentTokenCount")
	if candidates != nil && r.u.ReasoningTokens != nil {
		total, ok := addMax(*candidates, *r.u.ReasoningTokens)
		if !ok {
			return Usage{}, false
		}
		r.u.OutputTokens = &total
	}
	return checkedUsage(r)
}

func ollamaUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	r.take(&r.u.InputTokens, "prompt_eval_count")
	r.take(&r.u.OutputTokens, "eval_count")
	return checkedUsage(r)
}

// systemOneUsageFields reads the two verified decision counters. System One has
// no cache or reasoning counter evidence, so those remain unknown, never zero.
func systemOneUsageFields(o object) (Usage, bool) {
	r := readUsage(o)
	r.take(&r.u.InputTokens, "input_tokens")
	r.take(&r.u.OutputTokens, "output_tokens")
	return checkedUsage(r)
}

func checkedUsage(r *usageReader) (Usage, bool) {
	if !r.ok {
		return Usage{}, false
	}
	if r.u.InputTokens != nil && r.u.CachedTokens != nil && *r.u.CachedTokens > *r.u.InputTokens {
		return Usage{}, false
	}
	return r.u, true
}

func addMax(a, b int64) (int64, bool) {
	if b > 0 && a > maxInt64-b {
		return 0, false
	}
	return a + b, true
}

// counter reads a nonnegative integer at path. ok is false when a value is
// present but is not a nonnegative integer; an absent value is nil and ok.
func counter(o object, path ...string) (*int64, bool) {
	cur := o
	for i, key := range path {
		raw, present := cur.get(key)
		if !present {
			return nil, true
		}
		if i == len(path)-1 {
			v, err := decodeInt(raw, "usage counter")
			if err != nil || v < 0 {
				return nil, false
			}
			return &v, true
		}
		next, err := decodeObject(raw, "usage details")
		if err != nil {
			return nil, false
		}
		cur = next
	}
	return nil, true
}

// usageReader accumulates counters; the first known value for a field wins.
type usageReader struct {
	o  object
	u  Usage
	ok bool
}

func readUsage(o object) *usageReader { return &usageReader{o: o, ok: true} }

func (r *usageReader) take(dst **int64, path ...string) {
	v, ok := counter(r.o, path...)
	if !ok {
		r.ok = false
	}
	if *dst == nil {
		*dst = v
	}
}
