package modelcatalog

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// limitCandidate holds one provider's observed context and output values for
// cross-provider voting.
type limitCandidate struct {
	context *int64
	output  *int64
}

// dateSnapshotRe matches a trailing date snapshot in either the compact
// (-20250929) or dashed (-2025-09-29) spelling.
var dateSnapshotRe = regexp.MustCompile(`-\d{4}-?\d{2}-?\d{2}$`)

// NormalizeModelID reduces a model identifier to its canonical bare form for
// cross-provider matching: lowercase, strip the last "/" prefix segment, remove
// trailing date snapshots, and drop leading/trailing bracket tags that stand as
// their own space-separated token (ASCII or full-width brackets). Tag removal
// and date removal repeat so a combined suffix such as "m-20250929 (WB)" fully
// collapses. Unknown internal text and internal whitespace are preserved.
func NormalizeModelID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		id = id[idx+1:]
	}
	for {
		changed := false
		if next, ok := stripLeadingTag(id); ok {
			id, changed = next, true
		}
		if next, ok := stripTrailingTag(id); ok {
			id, changed = next, true
		}
		if next := strings.TrimSpace(dateSnapshotRe.ReplaceAllString(id, "")); next != id {
			id, changed = next, true
		}
		if !changed {
			return id
		}
	}
}

// bracketTag reports whether s is one whole bracketed token with non-empty
// contents. A bare "(" or unbalanced text is ordinary model-id text.
func bracketTag(s string) bool {
	for _, pair := range [][2]string{
		{"(", ")"}, {"[", "]"}, {"（", "）"}, {"【", "】"}, {"<", ">"},
	} {
		if len(s) > len(pair[0])+len(pair[1]) &&
			strings.HasPrefix(s, pair[0]) && strings.HasSuffix(s, pair[1]) {
			return true
		}
	}
	return false
}

// stripLeadingTag removes one leading bracket-tag token and the whitespace
// separating it from the rest. The caller guarantees no leading whitespace.
func stripLeadingTag(s string) (string, bool) {
	end := strings.IndexFunc(s, unicode.IsSpace)
	if end <= 0 || !bracketTag(s[:end]) {
		return s, false
	}
	rest := strings.TrimLeftFunc(s[end:], unicode.IsSpace)
	if rest == "" {
		return s, false
	}
	return rest, true
}

// stripTrailingTag removes one trailing bracket-tag token and the whitespace
// separating it from the rest.
func stripTrailingTag(s string) (string, bool) {
	idx := strings.LastIndexFunc(s, unicode.IsSpace)
	if idx < 0 {
		return s, false
	}
	_, size := utf8.DecodeRuneInString(s[idx:])
	token := s[idx+size:]
	if token == "" || !bracketTag(token) {
		return s, false
	}
	rest := strings.TrimRightFunc(s[:idx], unicode.IsSpace)
	if rest == "" {
		return s, false
	}
	return rest, true
}

// DescribeResult is one model id's resolved limits from the catalog.
type DescribeResult struct {
	ID           string `json:"id"`
	ContextLimit *int64 `json:"context_limit"`
	OutputLimit  *int64 `json:"output_limit"`
	Match        string `json:"match"` // "exact", "same_model", or ""
	// OutputDefaulted marks a same_model hit whose output was synthesized from
	// context because no provider published an output ceiling.
	OutputDefaulted bool `json:"-"`
}

// Describe resolves one model id for an optional base URL: an exact
// base-plus-id catalog match wins; an ambiguous exact match stays empty; and a
// clean miss falls back to the normalized cross-provider lookup.
func (m Metadata) Describe(baseURL, id string) DescribeResult {
	match := MatchMetadata(baseURL, id, m)
	if match.Ambiguous {
		return DescribeResult{ID: id}
	}
	if match.Item != nil {
		return DescribeResult{
			ID:           id,
			ContextLimit: cloneValue(match.Item.ContextLimit),
			OutputLimit:  cloneValue(match.Item.OutputLimit),
			Match:        "exact",
		}
	}
	return LookupByNormalizedID(id, m)
}

// LookupByNormalizedID searches the prebuilt normalized index for the target
// id. Each provider contributes at most one vote per field: the value of its
// row whose raw id already equals the normalized id when that value is usable,
// otherwise the provider's alias mode with a smaller-value tie. Provider votes
// are then combined by mode with the same tie break. A context-only hit
// synthesizes output = min(32000, context); output is then capped to context.
// It never returns "exact"; callers must have already missed the exact match.
func LookupByNormalizedID(id string, m Metadata) DescribeResult {
	normalized := NormalizeModelID(id)
	if normalized == "" {
		return DescribeResult{ID: id}
	}
	refs := m.normalized[normalized]
	if len(refs) == 0 {
		return DescribeResult{ID: id}
	}

	grouped := make(map[string][]normalizedRef, len(refs))
	for _, ref := range refs {
		grouped[ref.provider] = append(grouped[ref.provider], ref)
	}
	votes := make([]limitCandidate, 0, len(grouped))
	for _, group := range grouped {
		votes = append(votes, limitCandidate{
			context: providerFieldVote(group, normalized, func(item *CatalogItem) *int64 { return item.ContextLimit }),
			output:  providerFieldVote(group, normalized, func(item *CatalogItem) *int64 { return item.OutputLimit }),
		})
	}

	ctx := modeValue(votes, func(c limitCandidate) *int64 { return c.context })
	out := modeValue(votes, func(c limitCandidate) *int64 { return c.output })
	defaulted := false
	if ctx != nil && out == nil {
		v := int64(32000)
		if *ctx < v {
			v = *ctx
		}
		out = &v
		defaulted = true
	}
	if ctx != nil && out != nil && *out > *ctx {
		v := *ctx
		out = &v
	}
	return DescribeResult{
		ID:              id,
		ContextLimit:    ctx,
		OutputLimit:     out,
		Match:           "same_model",
		OutputDefaulted: defaulted,
	}
}

// providerFieldVote returns one provider's vote for one field. A usable value
// from the row whose raw id exactly equals the normalized id wins; otherwise
// the provider's alias rows vote by mode with a smaller-value tie.
func providerFieldVote(rows []normalizedRef, normalized string, field func(*CatalogItem) *int64) *int64 {
	exact := make([]int64, 0, 1)
	aliases := make([]int64, 0, len(rows))
	for _, ref := range rows {
		value := field(&ref.row.item)
		if value == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(ref.row.item.UpstreamID), normalized) {
			exact = append(exact, *value)
		} else {
			aliases = append(aliases, *value)
		}
	}
	if len(exact) > 0 {
		return modeInt64(exact)
	}
	return modeInt64(aliases)
}

// modeInt64 returns the most frequent value, breaking a tie toward the smaller
// value. A nil result means no value was supplied.
func modeInt64(values []int64) *int64 {
	if len(values) == 0 {
		return nil
	}
	counts := make(map[int64]int, len(values))
	for _, value := range values {
		counts[value]++
	}
	best, bestCount := int64(0), -1
	for value, count := range counts {
		if count > bestCount || (count == bestCount && value < best) {
			best, bestCount = value, count
		}
	}
	return &best
}

// modeValue returns the most frequent non-nil candidate value, breaking a tie
// toward the smaller value. A nil result means no candidate supplied one.
func modeValue(candidates []limitCandidate, extract func(limitCandidate) *int64) *int64 {
	values := make([]int64, 0, len(candidates))
	for _, c := range candidates {
		if v := extract(c); v != nil {
			values = append(values, *v)
		}
	}
	return modeInt64(values)
}
