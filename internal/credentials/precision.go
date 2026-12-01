package credentials

import "strings"

// quantizationOrder is the frozen twelve-entry OpenRouter quantization enum in
// canonical order (design §14.1). "unknown" is a legal member and never means
// "any"; there is no wildcard.
var quantizationOrder = []string{
	"int4", "int8", "fp4", "mxfp4", "nvfp4", "fp6",
	"fp8", "mxfp8", "fp16", "bf16", "fp32", "unknown",
}

var quantizationRank = func() map[string]int {
	ranks := make(map[string]int, len(quantizationOrder))
	for i, q := range quantizationOrder {
		ranks[q] = i
	}
	return ranks
}()

// NormalizeQuantizations canonicalizes an OpenRouter quantization set. A nil
// input means "default" (the field is omitted); a non-nil empty slice is
// invalid. Members are trimmed, lowercased, checked against the frozen enum,
// deduplicated and returned in canonical order. It is a pure function and never
// imports the catalog.
func NormalizeQuantizations(values []string) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	if len(values) == 0 {
		return nil, credErr(CodeFileInvalid, "precision set must not be empty")
	}
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := quantizationRank[v]; !ok {
			return nil, credErr(CodeFileInvalid, "precision set contains an unknown quantization")
		}
		seen[v] = true
	}
	out := make([]string, 0, len(seen))
	for _, q := range quantizationOrder {
		if seen[q] {
			out = append(out, q)
		}
	}
	return out, nil
}

// ParsePrecision parses the CLI/TUI precision grammar. The whole token
// "default" restores the default (nil); otherwise the input is one value or an
// ASCII comma-separated list normalized by NormalizeQuantizations. It never
// falls back to default and never accepts an empty or malformed list.
func ParsePrecision(text string) ([]string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, credErr(CodeFileInvalid, "precision input is empty")
	}
	if strings.EqualFold(trimmed, "default") {
		return nil, nil
	}
	return NormalizeQuantizations(strings.Split(trimmed, ","))
}
