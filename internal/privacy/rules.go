// Ported from magpie's internal/redact/redact.go and rules.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes replace the mask/restore engine with
// Candidate spans, use this package's immutable compiled Policy, and expose
// deterministic action/overlap resolution. No global value store, plugin
// settings, Scrub cache, or model runtime was brought over.
package privacy

import (
	"encoding/binary"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// Which finder found a candidate.
const (
	ByRule  = "rule"
	ByYours = "yours"
	ByWord  = "word"
	ByModel = "model"
	ByKnown = "known"
)

// What is done with a candidate. Task 4 performs the replacement, send, or
// whole-request block; Task 2 only preserves the decision.
const (
	maskAction  = "mask"
	warnAction  = "warn"
	blockAction = "block"
)

// Candidate is one value's byte range in a text and the category and action
// that apply to it. It deliberately contains no value or replacement.
type Candidate struct {
	Start, End int
	Kind, By   string
	Action     string
}

// CategoryDescriptor is the GUI-facing category contract. Kinds are the safe
// placeholder kinds the category's rules produce.
type CategoryDescriptor struct {
	ID        string   `json:"id"`
	Kinds     []string `json:"kinds"`
	DefaultOn bool     `json:"default_on"`
}

var categoryDescriptors = []CategoryDescriptor{
	{ID: "ssn", Kinds: []string{"SSN"}, DefaultOn: true},
	{ID: "passport", Kinds: []string{"PASSPORT"}, DefaultOn: true},
	{ID: "iban", Kinds: []string{"IBAN"}, DefaultOn: true},
	{ID: "birthday", Kinds: []string{"BIRTHDAY"}, DefaultOn: true},
	{ID: "mac", Kinds: []string{"MAC"}, DefaultOn: true},
	{ID: "serial", Kinds: []string{"SERIAL"}, DefaultOn: true},
	{ID: "home", Kinds: []string{"USERNAME"}, DefaultOn: false},
	{ID: "userhost", Kinds: []string{"USERNAME", "HOSTNAME"}, DefaultOn: false},
	{ID: "ip", Kinds: []string{"IP"}, DefaultOn: false},
	{ID: "bucket", Kinds: []string{"BUCKET"}, DefaultOn: false},
}

// Categories returns a deep copy of the fixed category table. No caller can
// mutate the package's table through the result.
func Categories() []CategoryDescriptor {
	out := make([]CategoryDescriptor, len(categoryDescriptors))
	for i, c := range categoryDescriptors {
		out[i] = CategoryDescriptor{
			ID:        c.ID,
			Kinds:     append([]string(nil), c.Kinds...),
			DefaultOn: c.DefaultOn,
		}
	}
	return out
}

// FindCandidates finds the policy's built-in rules, custom rules, and words.
// Model and known-value candidates are added by their callers and passed to
// ResolveCandidates together with these. The result is already filtered by
// the allow list and the reference's identifier/decimal protections, but
// overlapping candidates are not yet collapsed.
func FindCandidates(text string, p Policy) ([]Candidate, error) {
	if !utf8.ValidString(text) {
		return nil, invalidError()
	}
	if p.data == nil {
		return nil, unavailableError()
	}
	settings := p.data.settings
	if !settings.Enabled {
		return nil, nil
	}

	var out []Candidate
	if settings.Secrets {
		out = append(out, matchDetectorRules(text, secretRules, nil)...)
		out = append(out, matchCustomRules(text, p.data.rules)...)
	}
	if settings.Personal {
		out = append(out, matchDetectorRules(text, personalRules, func(cat string) bool {
			return categoryEnabled(settings, cat)
		})...)
	}
	out = append(out, matchWords(text, settings.Words, settings.WordsAnyCase)...)
	for i := range out {
		out[i].Action = actionFor(settings, out[i].Kind)
	}
	return filterCandidateValues(text, settings, out), nil
}

// ResolveCandidates validates a complete candidate set, applies the allow
// list before any action, applies the model's own checks, and resolves
// overlaps deterministically. Candidate activities supplied by callers are
// preserved; an empty action follows the policy.
func ResolveCandidates(text string, p Policy, in []Candidate) ([]Candidate, error) {
	out, err := actionableCandidates(text, p, in)
	if err != nil {
		return nil, err
	}
	return resolveOverlaps(out), nil
}

func actionableCandidates(text string, p Policy, in []Candidate) ([]Candidate, error) {
	if !utf8.ValidString(text) {
		return nil, invalidError()
	}
	if p.data == nil {
		return nil, unavailableError()
	}
	settings := p.data.settings
	if !settings.Enabled {
		return nil, nil
	}

	out := make([]Candidate, 0, len(in))
	var modelPeople []Candidate
	for _, c := range in {
		if err := validateCandidate(text, c); err != nil {
			return nil, err
		}
		if c.By == ByModel {
			if !settings.ModelEnabled || !modelKindEnabled(settings, c.Kind) {
				continue
			}
			trimmed, ok := trimModelCandidate(text, c)
			if !ok {
				continue
			}
			c = trimmed
			if c.Kind == "PERSON" {
				modelPeople = append(modelPeople, c)
			}
		}
		if c.By == ByKnown && !knownKindEnabled(settings, p.data.rules, c.Kind) {
			continue
		}
		out = append(out, c)
	}

	// Chinese names are a post-processing step of the model, not a rule of
	// their own. ModelEnabled is the frozen policy's signal that the model
	// path is part of this request.
	if settings.ModelEnabled && settings.Personal && categoryEnabled(settings, "personal") {
		out = append(out, zhNameCandidates(text, modelPeople)...)
	}
	out = filterCandidateValues(text, settings, out)
	for i := range out {
		out[i].Action = actionFor(settings, out[i].Kind)
	}
	return out, nil
}

// chunkedMaskUnions collects the connected cross-kind mask ranges in a split
// detector text, after the original spans have passed all policy checks.
func chunkedMaskUnions(in []Candidate) [][2]int {
	var masks []Candidate
	for _, c := range in {
		if c.By == ByModel && c.Action == maskAction {
			masks = append(masks, c)
		}
	}
	if len(masks) < 2 {
		return nil
	}
	sort.Slice(masks, func(i, j int) bool { return masks[i].Start < masks[j].Start })
	var unions [][2]int
	for i := 0; i < len(masks); {
		first := masks[i]
		end, crossKind := first.End, false
		i++
		for i < len(masks) && masks[i].Start < end {
			end = max(end, masks[i].End)
			crossKind = crossKind || masks[i].Kind != first.Kind
			i++
		}
		if crossKind {
			unions = append(unions, [2]int{first.Start, end})
		}
	}
	return unions
}

// preserveChunkedMasks keeps existing winners if they cover the union. Where
// the only winner touching it is a contained model mask, widen that winner;
// otherwise fail closed rather than displace an unrelated selection.
func preserveChunkedMasks(selected []Candidate, unions [][2]int, preserveFormat bool) bool {
	fullyMasks := func(c Candidate) bool {
		// A format-preserving secret can leave original prefixes visible.
		return c.Action == maskAction && (!preserveFormat || isPersonalKind(c.Kind))
	}
	j := 0
	for _, union := range unions {
		start, end := union[0], union[1]
		for j < len(selected) && selected[j].End <= start {
			j++
		}
		covered := start
		for k := j; k < len(selected) && covered < end && selected[k].Start <= covered && fullyMasks(selected[k]); k++ {
			covered = selected[k].End
		}
		if covered >= end {
			continue
		}
		if j == len(selected) || (j+1 < len(selected) && selected[j+1].Start < end) {
			return false
		}
		winner := &selected[j]
		if winner.By != ByModel || !fullyMasks(*winner) || winner.Start < start || winner.End > end {
			return false
		}
		winner.Start, winner.End = start, end
	}
	return true
}

func validateCandidate(text string, c Candidate) error {
	if c.Start < 0 || c.End <= c.Start || c.End > len(text) ||
		!utf8.RuneStart(text[c.Start]) || (c.End < len(text) && !utf8.RuneStart(text[c.End])) {
		return invalidError()
	}
	switch c.By {
	case ByRule, ByYours, ByWord, ByModel, ByKnown:
	default:
		return invalidError()
	}
	if !validCandidateKind(c.Kind) {
		return invalidError()
	}
	switch c.Action {
	case "", maskAction, warnAction, blockAction:
	default:
		return invalidError()
	}
	return nil
}

func validCandidateKind(kind string) bool {
	if kind == "" || len(kind) > MaxKindBytes || kind[0] < 'A' || kind[0] > 'Z' {
		return false
	}
	for i := 1; i < len(kind); i++ {
		c := kind[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func actionFor(settings Settings, kind string) string {
	if action, ok := settings.Actions[kind]; ok && action != "" {
		return action
	}
	return maskAction
}

func filterCandidateValues(text string, settings Settings, in []Candidate) []Candidate {
	if len(in) == 0 {
		return in
	}
	allow := settings.Allow
	out := in[:0]
	for _, c := range in {
		value := text[c.Start:c.End]
		if allowedValue(allow, value) {
			continue
		}
		out = append(out, c)
	}
	out = noNumbers(text, out)
	out = noIDs(text, out)
	return outsidePlaceholders(text, out)
}

func allowedValue(allow []string, value string) bool {
	for _, a := range allow {
		if strings.EqualFold(a, value) {
			return true
		}
	}
	return false
}

// The first form is the reference's 8-character tag still accepted by the
// outside-placeholder guard; Task 3 emits the 26-character encoding of a
// 128-bit tag.
var placeholderRe = regexp.MustCompile(`\{\{[A-Z][A-Z0-9_]*_(?:[a-z2-7]{8}|[a-z2-7]{26})\}\}`)

// outsidePlaceholders keeps a candidate from masking the inside of a
// placeholder already present in the text. Task 4 owns made-up keys; this
// guard only protects the wire shape this package itself emits.
func outsidePlaceholders(text string, in []Candidate) []Candidate {
	if len(in) == 0 || !strings.Contains(text, "{{") {
		return in
	}
	spans := placeholderRe.FindAllStringIndex(text, -1)
	if len(spans) == 0 {
		return in
	}
	return slices.DeleteFunc(in, func(c Candidate) bool {
		// An explicit block is security-relevant even when its value happens to
		// look like a placeholder this package emits. Do not let a crafted,
		// syntactically token-looking input become an escape hatch.
		if c.Action == blockAction {
			return false
		}
		// The resolver revisits known candidates too. Preserve the known
		// guard's O(log P) lookup here rather than multiplying outputs by
		// every placeholder region a second time.
		at := sort.Search(len(spans), func(j int) bool { return spans[j][1] > c.Start })
		return at < len(spans) && spans[at][0] < c.End
	})
}

// sourceRank is the approved order: built-in secret, custom rule, word,
// built-in personal, model, known. The two built-in rule families share
// ByRule, so their kind decides the rank.
func sourceRank(c Candidate) int {
	switch c.By {
	case ByYours:
		return 1
	case ByWord:
		return 2
	case ByModel:
		return 4
	case ByKnown:
		return 5
	case ByRule:
		if isPersonalKind(c.Kind) {
			return 3
		}
		return 0
	}
	return 6
}

// resolveOverlaps repeatedly chooses the longest remaining complete interval,
// then source order, then kind/start, and removes only candidates overlapping
// that selected interval. Candidates compatible with every selection survive
// even when a transitive chain connects them. Every valid block candidate is
// kept as well: a larger mask must never swallow the fact that the request has
// to be blocked.
func resolveOverlaps(in []Candidate) []Candidate {
	out, _ := resolveOverlapsCount(in)
	return out
}

func resolveOverlapsCount(in []Candidate) ([]Candidate, int) {
	if len(in) < 2 {
		return in, 0
	}
	// Disjoint candidates are all selected; checking them once avoids
	// building an interval index that would never be consulted.
	byStart := append([]Candidate(nil), in...)
	sort.SliceStable(byStart, func(i, j int) bool {
		if byStart[i].Start != byStart[j].Start {
			return byStart[i].Start < byStart[j].Start
		}
		return byStart[i].End > byStart[j].End
	})
	work := 0
	maxEnd := 0
	disjoint := true
	for i, c := range byStart {
		work++
		if i > 0 && c.Start < maxEnd {
			disjoint = false
			break
		}
		if c.End > maxEnd {
			maxEnd = c.End
		}
	}
	if disjoint {
		return byStart, work
	}

	// The repeated-best algorithm is exactly this static priority order:
	// longest complete interval, earliest start, fixed source order, finder,
	// then kind. Sort once, then test each candidate against the selected
	// intervals through a Fenwick index of their starts.
	ordered := append([]Candidate(nil), in...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return betterWinner(ordered[i], ordered[j])
	})
	starts := make([]int, 0, len(in))
	for _, c := range in {
		starts = append(starts, c.Start)
	}
	sort.Ints(starts)
	starts = compactInts(starts)
	bit := newIndexFenwick(len(starts))
	selectedEnds := make([]int, len(starts))
	selectedSet := make(map[Candidate]struct{}, len(in))
	selected := make([]Candidate, 0, len(in))
	for _, c := range ordered {
		work++
		if overlapsSelected(c, starts, selectedEnds, bit) {
			continue
		}
		selected = append(selected, c)
		selectedSet[c] = struct{}{}
		idx := sort.SearchInts(starts, c.Start)
		selectedEnds[idx] = c.End
		bit.add(idx + 1)
	}
	// Every surviving block candidate is security-relevant. It may overlap
	// a selected display interval; Task 4 decides block before masking. The
	// selected set is also the dedupe map for skipped duplicate blocks.
	for _, c := range in {
		work++
		if c.Action != blockAction {
			continue
		}
		if _, ok := selectedSet[c]; ok {
			continue
		}
		selected = append(selected, c)
		selectedSet[c] = struct{}{}
	}
	sort.SliceStable(selected, func(i, j int) bool {
		a, b := selected[i], selected[j]
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End > b.End
		}
		return sourceRank(a) < sourceRank(b)
	})
	return compactCandidates(selected), work
}

func compactInts(in []int) []int {
	if len(in) < 2 {
		return in
	}
	out := in[:1]
	for _, v := range in[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}

func overlapsSelected(c Candidate, starts, selectedEnds []int, bit *indexFenwick) bool {
	upper := sort.Search(len(starts), func(i int) bool { return starts[i] > c.Start })
	le := bit.prefix(upper)
	if le > 0 {
		idx := bit.kth(le) - 1
		if selectedEnds[idx] > c.Start {
			return true
		}
	}
	lower := sort.SearchInts(starts, c.End)
	return bit.prefix(lower) > le
}

// indexFenwick holds counts at compressed start coordinates. It is the only
// interval index needed: selected intervals never overlap each other.
type indexFenwick struct{ tree []int }

func newIndexFenwick(n int) *indexFenwick { return &indexFenwick{tree: make([]int, n+1)} }

func (f *indexFenwick) add(i int) {
	for i < len(f.tree) {
		f.tree[i]++
		i += i & -i
	}
}

func (f *indexFenwick) prefix(i int) int {
	sum := 0
	for i > 0 {
		sum += f.tree[i]
		i -= i & -i
	}
	return sum
}

func (f *indexFenwick) kth(k int) int {
	idx := 0
	step := 1
	for step<<1 < len(f.tree) {
		step <<= 1
	}
	for ; step > 0; step >>= 1 {
		next := idx + step
		if next < len(f.tree) && f.tree[next] < k {
			idx = next
			k -= f.tree[next]
		}
	}
	return idx + 1
}

func containsCandidate(list []Candidate, want Candidate) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

func compactCandidates(in []Candidate) []Candidate {
	if len(in) < 2 {
		return in
	}
	seen := make(map[Candidate]struct{}, len(in))
	out := in[:0]
	for _, c := range in {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func betterWinner(a, b Candidate) bool {
	la, lb := a.End-a.Start, b.End-b.Start
	if la != lb {
		return la > lb
	}
	if a.Start != b.Start {
		return a.Start < b.Start
	}
	if sourceRank(a) != sourceRank(b) {
		return sourceRank(a) < sourceRank(b)
	}
	if a.By != b.By {
		return a.By < b.By
	}
	return a.Kind < b.Kind
}

// ---- built-in rule matching ------------------------------------------------------

// builtinRule finds one kind of value. The match is group 1 when the pattern
// has one, else all of it. bound are characters that may not touch it; ok and
// at are the reference's secondary checks.
type builtinRule struct {
	kind     string
	re       *regexp.Regexp
	markers  []string
	fold     []string
	bound    string
	ok       func(string) bool
	at       func(string, int, int) bool
	fix      func(string, int, int) (int, int, bool)
	back     int
	ahead    int
	cat      string
	anyGroup bool
	groups   []string
	groupOK  []func(string) bool
}

func matchDetectorRules(text string, rules []builtinRule, cover func(string) bool) []Candidate {
	var out []Candidate
	var split [][2]int
	lower := ""
	for _, r := range rules {
		if cover != nil && !cover(r.cat) {
			continue
		}
		if len(r.markers) > 0 && !containsAny(text, r.markers) {
			continue
		}
		if len(r.fold) > 0 {
			if lower == "" {
				lower = lowerASCII(text)
			}
			if !containsAny(lower, r.fold) {
				continue
			}
		}
		for _, m := range ruleMatches(text, lower, r) {
			if len(r.groups) > 0 {
				took := false
				for g, kind := range r.groups {
					a, b := m[2*g+2], m[2*g+3]
					if a >= 0 && ruleTakes(text, a, b, r.bound, nil, nil, r.groupOK[g]) {
						out = append(out, Candidate{Start: a, End: b, Kind: kind, By: ByRule})
						took = true
					}
				}
				if took {
					split = append(split, [2]int{m[2], m[1]})
				}
				continue
			}
			a, b := m[0], m[1]
			for g := 1; 2*g+1 < len(m); g++ {
				if m[2*g] >= 0 {
					a, b = m[2*g], m[2*g+1]
					break
				}
				if !r.anyGroup {
					break
				}
			}
			ok := r.ok
			if r.fix != nil {
				var good bool
				if a, b, good = r.fix(text, a, b); !good {
					continue
				}
				ok = nil
			}
			if ruleTakes(text, a, b, r.bound, ok, r.at, nil) {
				out = append(out, Candidate{Start: a, End: b, Kind: r.kind, By: ByRule})
			}
		}
	}
	// user@host is split into a user and a host; an EMAIL another rule found
	// from the same authority is not one address.
	for _, sp := range split {
		out = slices.DeleteFunc(out, func(c Candidate) bool {
			return c.Kind == "EMAIL" && c.Start == sp[0] && c.End <= sp[1]
		})
	}
	return out
}

func ruleTakes(text string, a, b int, bound string, ok func(string) bool, at func(string, int, int) bool, groupOK func(string) bool) bool {
	if b <= a {
		return false
	}
	if bound != "" && (a > 0 && strings.IndexByte(bound, text[a-1]) >= 0 ||
		b < len(text) && strings.IndexByte(bound, text[b]) >= 0) {
		return false
	}
	if groupOK != nil {
		return groupOK(text[a:b])
	}
	if ok != nil && !ok(text[a:b]) {
		return false
	}
	return at == nil || at(text, a, b)
}

func ruleMatches(text, lower string, r builtinRule) [][]int {
	if r.ahead == 0 {
		return r.re.FindAllStringSubmatchIndex(text, -1)
	}
	var windows [][2]int
	for _, f := range r.fold {
		for i := 0; ; {
			j := strings.Index(lower[i:], f)
			if j < 0 {
				break
			}
			at := i + j
			i = at + len(f)
			start := max(0, at-r.back)
			if nl := strings.LastIndexByte(text[start:at], '\n'); nl >= 0 {
				start += nl + 1
			} else if start > 0 {
				for start < at && (strings.IndexByte(alnum+"_.-", text[start-1]) >= 0 || text[start]&0xc0 == 0x80) {
					start++
				}
				if start == at && strings.IndexByte(alnum+"_", text[at-1]) >= 0 {
					continue
				}
			}
			windows = append(windows, [2]int{start, runeBoundaryForward(text, min(len(text), i+r.ahead))})
		}
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i][0] < windows[j][0] })
	var out [][]int
	for k := 0; k < len(windows); k++ {
		w := windows[k]
		for k+1 < len(windows) && windows[k+1][0] <= w[1] {
			k++
			w[1] = max(w[1], windows[k][1])
		}
		for w[1] < len(text) {
			matches := findWindowMatches(text, r.re, w[0], w[1])
			if !matchesEndAt(matches, w[1]) {
				out = append(out, matches...)
				break
			}
			next := runeBoundaryForward(text, min(len(text), w[1]+max(32, r.ahead)))
			if next == w[1] {
				out = append(out, matches...)
				break
			}
			w[1] = next
		}
		if w[1] == len(text) {
			out = append(out, findWindowMatches(text, r.re, w[0], w[1])...)
		}
	}
	return dedupeMatchIndexes(out)
}

func findWindowMatches(text string, re *regexp.Regexp, start, end int) [][]int {
	var out [][]int
	for _, m := range re.FindAllStringSubmatchIndex(text[start:end], -1) {
		for x := range m {
			if m[x] >= 0 {
				m[x] += start
			}
		}
		out = append(out, m)
	}
	return out
}

func matchesEndAt(matches [][]int, end int) bool {
	for _, m := range matches {
		if m[1] == end {
			return true
		}
	}
	return false
}

func dedupeMatchIndexes(in [][]int) [][]int {
	out, _ := dedupeMatchIndexesCount(in)
	return out
}

func dedupeMatchIndexesCount(in [][]int) ([][]int, int) {
	if len(in) < 2 {
		return in, 0
	}
	seen := make(map[string]struct{}, len(in))
	out := in[:0]
	work := 0
	for _, m := range in {
		work++ // tuple visit
		key, keyWork := matchTupleKeyCount(m)
		work += keyWork // one step per index encoded
		work++          // hash lookup
		if _, ok := seen[key]; ok {
			continue
		}
		work++ // hash insertion
		seen[key] = struct{}{}
		out = append(out, m)
	}
	return out, work
}

func matchTupleKey(m []int) string {
	key, _ := matchTupleKeyCount(m)
	return key
}

func matchTupleKeyCount(m []int) (string, int) {
	if len(m) == 0 {
		return "", 0
	}
	buf := make([]byte, 0, len(m)*8)
	var word [8]byte
	work := 0
	for _, v := range m {
		binary.LittleEndian.PutUint64(word[:], uint64(int64(v)))
		buf = append(buf, word[:]...)
		work++
	}
	return string(buf), work
}

func runeBoundaryForward(s string, i int) int {
	if i <= 0 {
		return 0
	}
	if i >= len(s) {
		return len(s)
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func containsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

const (
	alnum   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	tokenCh = alnum + "_-"
	digits  = "0123456789"
)

// secretRules are the reference's credential rules, unchanged in what they
// find apart from their result representation.
var secretRules = []builtinRule{
	{kind: "PRIVATE_KEY", re: regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----[\s\S]+?-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`), markers: []string{"PRIVATE KEY"}},
	{kind: "API_KEY", re: regexp.MustCompile(`sk-(?:ant-|proj-|or-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}`), markers: []string{"sk-"}, bound: tokenCh},
	{kind: "API_KEY", re: regexp.MustCompile(`[a-z]{2,4}_sk_[A-Za-z0-9_-]{20,}`), markers: []string{"_sk_"}, bound: tokenCh, ok: secretValue},
	{kind: "API_KEY", re: regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{40,}|glpat-[A-Za-z0-9_-]{20,})`), markers: []string{"gh", "github_pat_", "glpat-"}, bound: tokenCh},
	{kind: "API_KEY", re: regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`), markers: []string{"AIza"}, bound: tokenCh},
	{kind: "API_KEY", re: regexp.MustCompile(`xox[abposr]-[0-9A-Za-z-]{10,}`), markers: []string{"xox"}, bound: tokenCh},
	{kind: "API_KEY", re: regexp.MustCompile(`(?:sk|rk)_live_[0-9A-Za-z]{20,}`), markers: []string{"_live_"}, bound: tokenCh},
	{kind: "API_KEY", re: regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`), markers: []string{"AKIA", "ASIA"}, bound: alnum},
	{kind: "API_KEY", re: regexp.MustCompile(`(?:hf_[A-Za-z0-9]{30,}|gsk_[A-Za-z0-9]{40,}|xai-[A-Za-z0-9]{40,}|npm_[A-Za-z0-9]{36}|pypi-[A-Za-z0-9_-]{50,}|dop_v1_[a-f0-9]{64}|SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43})`),
		markers: []string{"hf_", "gsk_", "xai-", "npm_", "pypi-", "dop_v1_", "SG."}, bound: tokenCh},
	{kind: "TOKEN", re: regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), markers: []string{"eyJ"}, bound: tokenCh},
	{kind: "PASSWORD", re: regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s:@/?#"'<>]*:([^\s@/?#"'<>]{3,})@`), markers: []string{"://"}, ok: notAVariable},
	{kind: "SECRET", re: regexp.MustCompile(`(?i)[A-Za-z0-9_.-]*(?:` + secretNames.pattern() + `)[A-Za-z0-9_.-]*` + quote + `[ \t]*[:=][ \t]*` + quote + `(` + secretCh + `{8,})`),
		markers: secretNames.markers(), ok: secretValue, at: notCode},
	{kind: "SECRET", re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-])` + quote + `key` + quote + `[ \t]*[:=][ \t]*` + quote + `(` + secretCh + `{16,})`),
		markers: fieldNames{{"key", "key"}}.markers(), ok: secretValue, at: notCode},
	{kind: "PASSWORD", re: cjkNamed(cjkPasswordNames), fold: lowerAll(cjkPasswordNames), back: 64, ahead: 100, ok: notAVariable},
	{kind: "SECRET", re: cjkNamed(cjkKeyNames), fold: lowerAll(cjkKeyNames), back: 64, ahead: 100, at: keyAt},
	{kind: "SECRET", re: regexp.MustCompile(`(?i)(?:` + secretNames.pattern() + `|pwd|api[ ]key|access[ ]key|secret[ ]key|key|\bpin(?:[ ]?code)?)` + quote +
		`[ \t]*(?:[为為是][ \t]*[:：]?|：)[ \t]*(?:\\?["'“「])?(` + secretCh + `{3,}[A-Za-z0-9_\-/+=~!@#%^&*])`),
		fold: cjkCopulas, back: 24, ahead: 260, at: keyAt},
}

var cjkPasswordNames = []string{"密码", "密碼", "口令", "PIN码", "PIN碼", "PIN 码", "安全码", "安全碼", "パスワード", "暗証番号", "비밀번호", "암호", "비번"}

var cjkKeyNames = []string{
	"密钥", "密鑰", "秘钥", "秘鑰", "私钥", "私鑰", "金钥", "金鑰", "令牌", "权杖", "權杖", "授权码", "授權碼",
	"秘密鍵", "トークン", "シークレット", "APIキー", "アクセスキー",
	"トークン", "비밀키", "API 키", "API키",
}

var cjkCopulas = []string{"为", "為", "是", "："}

func lowerAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.ToLower(n)
	}
	return out
}

func cjkNamed(names []string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:` + strings.Join(names, "|") + `)[ \t]*(?:[:：=][ \t]*|[为為是][ \t]*[:：]?[ \t]*|は[ \t]*|는[ \t]*)?(?:\\?["'“「])?(` + secretCh + `{3,63}[A-Za-z0-9_\-/+=~!@#%^&*])`)
}

type fieldNames []struct{ re, marker string }

var secretNames = fieldNames{
	{"password", "pass"}, {"passwd", "pass"},
	{"secret", "secret"},
	{"token", "token"},
	{`api[_-]?key`, "key"}, {`access[_-]?key`, "key"}, {`private[_-]?key`, "key"},
	{"credential", "credential"},
}

func (f fieldNames) pattern() string {
	res := make([]string, len(f))
	for i, n := range f {
		res[i] = n.re
	}
	return strings.Join(res, "|")
}

func (f fieldNames) markers() []string {
	var out []string
	for _, n := range f {
		for _, m := range []string{n.marker, strings.ToUpper(n.marker), strings.ToUpper(n.marker[:1]) + n.marker[1:]} {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

const (
	quote    = `(?:\\?["'])?`
	secretCh = `[A-Za-z0-9_\-./+=~!@#%^&*]`
)

func notAVariable(v string) bool {
	if v == "" || strings.ContainsAny(v[:1], "$%{<[*") {
		return false
	}
	return strings.Trim(v, "*xX.") != ""
}

func keyValue(v string) bool {
	if !notAVariable(v) {
		return false
	}
	letter := strings.IndexFunc(v, func(r rune) bool { return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' }) >= 0
	return letter && (strings.ContainsAny(v, digits) || len(v) >= 16)
}

func keyAt(s string, a, b int) bool {
	v := s[a:b]
	if keyValue(v) {
		return true
	}
	if len(v) < 6 || strings.Trim(v, digits) != "" {
		return false
	}
	before := strings.TrimRight(s[:a], " \t\"'“「\\")
	after := strings.TrimLeft(s[b:], " \t")
	for _, c := range keySeparators {
		if strings.HasSuffix(before, c) {
			for _, u := range quantityUnits {
				if strings.HasPrefix(after, u) {
					return false
				}
			}
			return true
		}
	}
	return false
}

var keySeparators = []string{"为", "為", "是", "：", ":", "=", "は", "는"}

var quantityUnits = []string{"位", "比特", "字节", "字節", "个", "個", "次", "秒", "毫秒", "分钟", "分鐘", "小时", "小時", "天", "年", "bit", "byte", "ms", "sec", "min", "ビット", "バイト", "비트", "바이트"}

func secretValue(v string) bool {
	if !notAVariable(v) || strings.HasPrefix(v, "process.env") || strings.HasPrefix(v, "os.") {
		return false
	}
	return strings.ContainsAny(v, digits) && strings.IndexFunc(v, func(r rune) bool { return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' }) >= 0
}

var identPath = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*$`)

func notCode(s string, a, b int) bool {
	if !identPath.MatchString(s[a:b]) {
		return true
	}
	rest := strings.TrimLeft(s[b:], " \t")
	if strings.HasPrefix(rest, "(") {
		return false
	}
	if a > 0 && (s[a-1] == '"' || s[a-1] == '\'') || !strings.HasSuffix(strings.TrimRight(s[:a], " \t"), ":") {
		return true
	}
	return rest == "" || !strings.ContainsRune(";,)}]|?&<>", rune(rest[0]))
}

// ---- reference identifier and decimal protections -------------------------------

// kindCategories is the categories in which a kind is personal data.
func kindCategories(kind string) []string {
	return personalKindCategories[kind]
}

func isPersonalKind(kind string) bool { return len(personalKindCategories[kind]) > 0 }

func noNumbers(s string, found []Candidate) []Candidate {
	return slices.DeleteFunc(found, func(c Candidate) bool {
		personal := isPersonalKind(c.Kind)
		return personal && c.By != ByWord && c.By != ByYours &&
			(inDecimal(s, c.Start, c.End) || jsonNumber(s, c.Start, c.End))
	})
}

func jsonNumber(s string, a, b int) bool {
	if a >= b || strings.Trim(s[a:b], digits) != "" {
		return false
	}
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	k := b
	for k < len(s) && space(s[k]) {
		k++
	}
	if k < len(s) && strings.IndexByte(",}]", s[k]) < 0 {
		return false
	}
	i := a - 1
	for i >= 0 && space(s[i]) {
		i--
	}
	if i < 0 {
		return false
	}
	switch s[i] {
	case ':':
		for i--; i >= 0 && space(s[i]); i-- {
		}
		return i >= 0 && s[i] == '"'
	case '[', ',':
		for ; i >= 0; i-- {
			if s[i] == '[' {
				return true
			}
			if strings.IndexByte(digits+",.-+eE", s[i]) < 0 && !space(s[i]) {
				return false
			}
		}
	}
	return false
}

func inDecimal(s string, a, b int) bool {
	isDigit := func(i int) bool { return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9' }
	return isDigit(a) && a >= 2 && s[a-1] == '.' && isDigit(a-2) ||
		isDigit(b-1) && b+1 < len(s) && s[b] == '.' && isDigit(b+1)
}

func noIDs(s string, found []Candidate) []Candidate {
	return slices.DeleteFunc(found, func(c Candidate) bool {
		if c.By == ByWord || c.By == ByYours {
			return false
		}
		l, r, ok := idAround(s, c.Start, c.End)
		if !ok {
			return false
		}
		if c.Start > l || c.End < r {
			return true
		}
		switch c.By {
		case ByKnown:
			return false
		case ByModel:
			return c.Kind != "SECRET" || uuidRe.MatchString(s[l:r])
		case ByRule:
			switch c.Kind {
			case "PASSWORD", "API_KEY", "TOKEN", "PRIVATE_KEY":
				return false
			case "SECRET":
				return !credentialField(s, l)
			}
		}
		return true
	})
}

func idAround(s string, a, b int) (l, r int, ok bool) {
	l, r = a, b
	for l > 0 && hexOrHyphen(s[l-1]) {
		l--
	}
	for r < len(s) && hexOrHyphen(s[r]) {
		r++
	}
	for l < r && s[l] == '-' {
		l++
	}
	for r > l && s[r-1] == '-' {
		r--
	}
	if a < l || b > r || strings.IndexFunc(s[l:r], func(c rune) bool { return c > 0x7f || !hexOrHyphen(byte(c)) }) >= 0 ||
		!idShaped(s[l:r]) {
		return 0, 0, false
	}
	return l, r, true
}

func hexOrHyphen(c byte) bool {
	return c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func idShaped(v string) bool {
	return uuidRe.MatchString(v) || len(v) >= 32 && !strings.Contains(v, "-")
}

func credentialField(s string, at int) bool {
	i := at
	for i > 0 && strings.IndexByte(" \t\"'\\", s[i-1]) >= 0 {
		i--
	}
	if i == 0 || s[i-1] != ':' && s[i-1] != '=' {
		return false
	}
	i--
	for i > 0 && strings.IndexByte(" \t\"'\\", s[i-1]) >= 0 {
		i--
	}
	j := i
	for j > 0 && strings.IndexByte(alnum+"_.-", s[j-1]) >= 0 {
		j--
	}
	words := nameWords(s[j:i])
	if len(words) < 2 && (len(words) == 0 || words[0] == "key") {
		return false
	}
	switch words[len(words)-1] {
	case "id", "ids", "uuid", "guid":
		return false
	}
	for _, w := range words {
		switch w {
		case "page", "next", "cursor", "continuation", "csrf", "xsrf", "trace", "request", "idempotency", "sync", "nonce",
			"hash", "digest", "checksum", "sha", "fingerprint", "etag":
			return false
		}
	}
	return true
}

func nameWords(name string) []string {
	var out []string
	w := []byte{}
	flush := func() {
		if len(w) > 0 {
			out = append(out, string(w))
			w = w[:0]
		}
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_' || c == '-' || c == '.':
			flush()
		case c >= 'A' && c <= 'Z':
			if i > 0 && name[i-1] >= 'a' && name[i-1] <= 'z' {
				flush()
			}
			w = append(w, c+'a'-'A')
		default:
			w = append(w, c)
		}
	}
	flush()
	return out
}
