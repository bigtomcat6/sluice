// Adapted from magpie's internal/redact/known.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes remove the process-global value and
// bit indexes, scope detection to one endpoint-session HMAC partition, use a
// frozen Policy for kind/allow gating, return every eligible overlapping
// Candidate span, and use a bounded multi-pattern scan. The reference's sent-known
// cache and global shape/value maps were not copied.
package privacy

import (
	"context"
	"sort"
	"strings"
	"unicode/utf8"
)

// minKnown is the shortest value recognized again without its original
// context. Shorter values are too likely to occur in ordinary text.
const minKnown = 8

type knownValueEntry struct {
	value string
	kinds []string
}

type knownIndex struct {
	values map[string]*knownValueEntry
	// Instance-local test seam, called after construction and before scanning.
	onScan  func(buildWork int)
	onBuild func(knownBuildStats)
}

func newKnownIndex() *knownIndex {
	return &knownIndex{}
}

func (k *knownIndex) add(kind, value string) {
	if k == nil || kind == "TERM" || len(value) < minKnown || !utf8.ValidString(value) {
		return
	}
	if k.values == nil {
		k.values = make(map[string]*knownValueEntry)
	}
	entry := k.values[value]
	if entry == nil {
		entry = &knownValueEntry{value: value}
		k.values[value] = entry
	}
	for _, existing := range entry.kinds {
		if existing == kind {
			return
		}
	}
	entry.kinds = append(entry.kinds, kind)
	sort.Strings(entry.kinds)
}

// spans returns every eligible overlapping known value. Task 2's
// ResolveCandidates owns action and overlap/block resolution.
func (k *knownIndex) spans(text string, eligible func(kind, value string) bool) []Candidate {
	out, _ := k.spansWork(text, eligible)
	return out
}

// spansRaw is the request-local planning view: it returns every eligible
// overlapping span without applying the placeholder-shaped guard. The caller
// applies the guard after assigning the frozen policy action, so an explicit
// block is preserved while mask/warn inside a produced placeholder stays out.
func (k *knownIndex) spansRaw(text string, eligible func(kind, value string) bool) []Candidate {
	out, _ := k.spansWorkRaw(text, eligible)
	return out
}

// spansWork counts actual scan steps so tests can prove a same-prefix
// miss is bounded by text length rather than the number of indexed values.
func (k *knownIndex) spansWork(text string, eligible func(kind, value string) bool) ([]Candidate, int) {
	out, work := k.spansWorkRaw(text, eligible)
	return outsidePlaceholders(text, out), work
}

func (k *knownIndex) spansWorkRaw(text string, eligible func(kind, value string) bool) ([]Candidate, int) {
	out, work, _ := k.spansContext(context.Background(), text, eligible)
	return out, work
}

// standsAlone says text[a:b] is the known value itself, not a piece of a
// longer one. This keeps the reference's false-positive protections.
func standsAlone(kind, s string, a, b int) bool {
	before, after := byte(0), byte(0)
	if a > 0 {
		before = s[a-1]
	}
	if b < len(s) {
		after = s[b]
	}
	is := func(c byte, set string) bool { return c != 0 && strings.IndexByte(set, c) >= 0 }
	switch kind {
	case "PHONE", "BANK_CARD":
		return !is(before, digits) && !is(after, digits)
	case "ID_CARD", "IBAN", "SSN", "PASSPORT", "SERIAL":
		return !is(before, alnum) && !is(after, alnum)
	case "IP", "MAC":
		if is(before, alnum+".:") || is(after, alnum+":") {
			return false
		}
		return after != '.' || b+1 >= len(s) || !is(s[b+1], digits)
	case "EMAIL":
		if is(before, alnum+"._%+-") || is(after, alnum+"_%+") {
			return false
		}
		return !is(after, ".-") || b+1 >= len(s) || !is(s[b+1], alnum)
	}
	return !(is(before, alnum) && is(s[a], alnum)) && !(is(after, alnum) && is(s[b-1], alnum))
}

func (l *MappingLease) knownEligibleLocked(kind, value string) bool {
	if l.policy.data == nil {
		return false
	}
	settings := l.policy.data.settings
	if !settings.Enabled || kind == "TERM" {
		return false
	}
	if allowedValue(settings.Allow, value) {
		return false
	}
	return knownKindEnabled(settings, l.policy.data.rules, kind)
}

// Known recognizes this request's session values in new contexts under the
// lease's frozen policy. Idle history is read live from its budgeted partition;
// the lease holds no uncharged copy. It never exposes another session's
// values, an allow-listed value, or a kind the policy has turned off.
func (l *MappingLease) Known(text string) []Candidate {
	out, _ := l.KnownContext(context.Background(), text)
	return out
}

// KnownContext is the fail-closed production path; cancellation or bounded
// search admission failure must not be mistaken for an empty match set.
func (l *MappingLease) KnownContext(ctx context.Context, text string) ([]Candidate, error) {
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	if !utf8.ValidString(text) {
		return nil, nil
	}
	out, err := l.knownBatchContext(ctx, []string{text}, len(text))
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return out[0], nil
}

// The batch observes history once while its charged entries are protected by
// the store's ordinary ownership lock. Only positions/kinds leave this scope.
func (l *MappingLease) knownBatchContext(ctx context.Context, texts []string, maxText int) ([][]Candidate, error) {
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	if l == nil || l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return make([][]Candidate, len(texts)), nil
	}
	store := l.store
	if err := store.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer store.mu.Unlock()
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	if l.closed || l.store.destroyed || l.policy.data == nil || !l.policy.data.settings.Enabled {
		return make([][]Candidate, len(texts)), nil
	}
	var history *knownIndex
	if partition := store.partitions[l.scope.SessionHMAC]; partition != nil && partition.known != nil {
		history = partition.known
	}
	out := make([][]Candidate, len(texts))
	for _, index := range []*knownIndex{history, l.known} {
		machine, err := index.buildContext(ctx, maxText, l.knownEligibleLocked)
		if err != nil {
			return nil, err
		}
		for i, text := range texts {
			if !utf8.ValidString(text) {
				continue
			}
			spans, _, err := machine.scanContext(ctx, text)
			if err != nil {
				return nil, err
			}
			out[i] = append(out[i], spans...)
		}
	}
	for i, text := range texts {
		for j := range out[i] {
			if j&1023 == 0 {
				if err := maskingContextError(ctx); err != nil {
					return nil, err
				}
			}
			out[i][j].Action = actionFor(l.policy.data.settings, out[i][j].Kind)
		}
		var err error
		out[i], err = knownOutsidePlaceholders(ctx, text, out[i])
		if err != nil {
			return nil, err
		}
		out[i], err = dedupeKnownContext(ctx, out[i])
		if err != nil {
			return nil, err
		}
	}
	return out, maskingContextError(ctx)
}

func dedupeKnownContext(ctx context.Context, in []Candidate) ([]Candidate, error) {
	if len(in) < 2 {
		return in, maskingContextError(ctx)
	}
	seen := make(map[Candidate]struct{}, len(in))
	out := in[:0]
	for i, c := range in {
		if i&1023 == 0 {
			if err := maskingContextError(ctx); err != nil {
				return nil, err
			}
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out, maskingContextError(ctx)
}

// Placeholder spans are ordered and disjoint. Binary search avoids multiplying
// a legitimate overlap set by every placeholder in a large request.
func knownOutsidePlaceholders(ctx context.Context, text string, in []Candidate) ([]Candidate, error) {
	if len(in) == 0 {
		return in, maskingContextError(ctx)
	}
	spans, err := knownPlaceholderSpans(ctx, text)
	if err != nil {
		return nil, err
	}
	out := in[:0]
	for i, c := range in {
		if i&1023 == 0 {
			if err := maskingContextError(ctx); err != nil {
				return nil, err
			}
		}
		at := sort.Search(len(spans), func(j int) bool { return spans[j][1] > c.Start })
		if c.Action == blockAction || at == len(spans) || spans[at][0] >= c.End {
			out = append(out, c)
		}
	}
	return out, maskingContextError(ctx)
}

// Same grammar as placeholderRe, but cancellation is checked during long
// kind names as well as between matches. Every byte is visited O(1) times.
func knownPlaceholderSpans(ctx context.Context, text string) ([][2]int, error) {
	w := knownWork{ctx: ctx}
	var spans [][2]int
	upper := func(b byte) bool { return b >= 'A' && b <= 'Z' }
	for i := 0; i+2 < len(text); i++ {
		if !w.step() {
			return nil, w.err
		}
		if text[i] != '{' || text[i+1] != '{' || !upper(text[i+2]) {
			continue
		}
		j, underscore := i+3, -1
		for j < len(text) && (upper(text[j]) || text[j] >= '0' && text[j] <= '9' || text[j] == '_') {
			if !w.step() {
				return nil, w.err
			}
			if text[j] == '_' {
				underscore = j
			}
			j++
		}
		if underscore >= 0 {
			end := underscore + 1
			for end < len(text) && end-underscore <= 26 && (text[end] >= 'a' && text[end] <= 'z' || text[end] >= '2' && text[end] <= '7') {
				end++
			}
			n := end - underscore - 1
			if (n == 8 || n == 26) && end+1 < len(text) && text[end] == '}' && text[end+1] == '}' {
				spans = append(spans, [2]int{i, end + 2})
				i = end + 1
				continue
			}
		}
		i = j - 1
	}
	return spans, maskingContextError(ctx)
}
