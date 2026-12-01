// Restore algorithms adapted from magpie's internal/redact/redact.go,
// internal/redact/writer.go, internal/redact/shape.go and
// internal/redact/json.go at 4a33cf0a986e419b93d1bb10f161291faba4e134
// (MIT; see THIRD_PARTY_NOTICES.md). Local changes use only this request
// lease's mappings, bound every retained buffer, keep JSON string state per
// channel, and split large expansions into bounded emitted chunks. There is
// no process-global value or restoration history.
package privacy

import (
	"strings"
)

type restoreEntry struct {
	replacement string
	original    string
}

type restoreTrieNode struct {
	next  map[byte]int
	entry *restoreEntry
}

type restoreTrie struct {
	nodes []restoreTrieNode

	// fail, depth, and proper exist only on the shape trie, where buildLinks
	// links each node to its longest proper suffix that is also a node. A
	// retained shape tail is then one transition per input byte instead of a
	// comparison against every known shape. proper marks nodes whose string is
	// a strict prefix of some shape.
	fail   []int
	depth  []int
	proper []bool

	// work counts automaton transitions and suffix hops when non-nil. It is a
	// narrow instance-scoped diagnostic seam for regression tests; production
	// leaves it nil so every step costs one branch.
	work *int
}

func newRestoreTrie() *restoreTrie {
	return &restoreTrie{nodes: []restoreTrieNode{{next: make(map[byte]int)}}}
}

func (t *restoreTrie) insert(text string, entry *restoreEntry) {
	if t == nil {
		return
	}
	node := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		next, ok := t.nodes[node].next[c]
		if !ok {
			next = len(t.nodes)
			t.nodes[node].next[c] = next
			t.nodes = append(t.nodes, restoreTrieNode{next: make(map[byte]int)})
		}
		node = next
	}
	t.nodes[node].entry = entry
}

// buildShapeLinks prepares the shape trie for single-pass tail matching. It is
// only called on the shape trie: keys there are exact, case-sensitive strings,
// so suffix links over the same byte alphabet are enough. Every node records
// its depth and whether a longer shape continues through it.
func (t *restoreTrie) buildShapeLinks() {
	if t == nil || len(t.nodes) == 0 {
		return
	}
	n := len(t.nodes)
	t.fail = make([]int, n)
	t.depth = make([]int, n)
	t.proper = make([]bool, n)
	for i := 1; i < n; i++ {
		t.proper[i] = len(t.nodes[i].next) > 0
	}
	// Breadth-first, so a node's fail target is linked before its children.
	queue := make([]int, 0, n)
	for _, child := range t.nodes[0].next {
		t.depth[child] = 1
		queue = append(queue, child)
	}
	for head := 0; head < len(queue); head++ {
		node := queue[head]
		for c, child := range t.nodes[node].next {
			t.depth[child] = t.depth[node] + 1
			for f := t.fail[node]; ; {
				if next, ok := t.nodes[f].next[c]; ok && next != child {
					t.fail[child] = next
					break
				}
				if f == 0 {
					break
				}
				f = t.fail[f]
			}
			queue = append(queue, child)
		}
	}
}

// shapeTailLen returns the length of the longest suffix of s that is a proper
// prefix of a known shape. It is one transition per byte plus bounded suffix
// hops, independent of how many shapes exist.
func (t *restoreTrie) shapeTailLen(s string) int {
	if t == nil || len(t.nodes) < 2 {
		return 0
	}
	if t.fail == nil {
		t.buildShapeLinks()
	}
	node := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		for {
			if t.work != nil {
				*t.work++
			}
			if next, ok := t.nodes[node].next[c]; ok {
				node = next
				break
			}
			if node == 0 {
				break
			}
			node = t.fail[node]
		}
	}
	// The final state is the longest suffix that is a prefix of some shape.
	// A complete shape is restored rather than held, so walk its suffix links
	// to the longest proper prefix.
	for node != 0 && !t.proper[node] {
		if t.work != nil {
			*t.work++
		}
		node = t.fail[node]
	}
	return t.depth[node]
}

// match returns the longest terminal entry starting at i. fold compares ASCII
// case-insensitively so placeholder bodies accept the variants models write.
func (t *restoreTrie) match(s string, i int, fold bool) (*restoreEntry, int, bool) {
	if t == nil || len(t.nodes) == 0 || i < 0 || i >= len(s) {
		return nil, i, false
	}
	node := 0
	var entry *restoreEntry
	end := i
	for j := i; j < len(s); j++ {
		c := s[j]
		if fold {
			c = restoreLowerASCII(c)
		}
		next, ok := t.nodes[node].next[c]
		if !ok {
			break
		}
		node = next
		if t.nodes[node].entry != nil {
			entry = t.nodes[node].entry
			end = j + 1
		}
	}
	return entry, end, entry != nil
}

func (t *restoreTrie) hasPrefix(text string, fold bool) bool {
	if t == nil || len(t.nodes) == 0 || text == "" {
		return false
	}
	node := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if fold {
			c = restoreLowerASCII(c)
		}
		next, ok := t.nodes[node].next[c]
		if !ok {
			return false
		}
		node = next
	}
	return true
}

type restoreTable struct {
	bodyTrie  *restoreTrie
	shapeTrie *restoreTrie
}

func newRestoreTable(mappings map[string]string) *restoreTable {
	table := &restoreTable{
		bodyTrie:  newRestoreTrie(),
		shapeTrie: newRestoreTrie(),
	}
	for replacement, original := range mappings {
		entry := &restoreEntry{replacement: replacement, original: original}
		if body, ok := restorePlaceholderBody(replacement); ok {
			table.bodyTrie.insert(strings.ToLower(body), entry)
			continue
		}
		table.shapeTrie.insert(replacement, entry)
	}
	// The shape trie is small and fixed per request; linking it once here keeps
	// every later tail lookup on the single-pass automaton.
	table.shapeTrie.buildShapeLinks()
	return table
}

// restorePlaceholderBody extracts KIND_tag from a canonical placeholder. Shape
// replacements are vendor-formatted strings and use the exact-match index.
func restorePlaceholderBody(replacement string) (string, bool) {
	if len(replacement) < 6 || replacement[0] != '{' || replacement[1] != '{' ||
		replacement[len(replacement)-2] != '}' || replacement[len(replacement)-1] != '}' {
		return "", false
	}
	body := replacement[2 : len(replacement)-2]
	if body == "" || body[0] < 'A' || body[0] > 'Z' || !strings.Contains(body, "_") {
		return "", false
	}
	for i := 0; i < len(body); i++ {
		if !restoreWordByte(body[i]) {
			return "", false
		}
	}
	// A model may change the case of the whole body. The canonical index uses
	// the lowercase form; counts still report the replacement as written.
	return body, true
}

type restoreMatch struct {
	start, end int
	// holdStart is the earliest byte a later fragment could still change: the
	// opening braces and edge spaces when the closing side is undecided.
	holdStart int
	entry     *restoreEntry
	// complete is true when the brace decision is final. It is false when the
	// buffer ends inside the closing edge of a placeholder, so the same
	// characters may gain a brace in the next fragment and swallow one more.
	complete bool
}

// matches finds replacements in s. prev is the last input byte already emitted
// on this channel, so a body that begins a later fragment still sees the
// lexical context it would have in one string.
func (t *restoreTable) matches(s string, prev byte, hasPrev bool) []restoreMatch {
	if t == nil || len(s) == 0 {
		return nil
	}
	var out []restoreMatch
	for i := 0; i < len(s); {
		if entry, end, ok := t.shapeTrie.match(s, i, false); ok {
			out = append(out, restoreMatch{start: i, end: end, holdStart: i, entry: entry, complete: true})
			i = end
			continue
		}
		if match, ok := t.bodyMatchAt(s, i, prev, hasPrev); ok {
			out = append(out, match)
			i = match.end
			continue
		}
		i++
	}
	return out
}

func (t *restoreTable) bodyMatchAt(s string, i int, prev byte, hasPrev bool) (restoreMatch, bool) {
	if i > 0 && restoreWordByte(s[i-1]) {
		return restoreMatch{}, false
	}
	// The byte before this fragment is not in s, but it is in the logical
	// stream: a body written after a word byte must stay text, not restore.
	if i == 0 && hasPrev && restoreWordByte(prev) {
		return restoreMatch{}, false
	}
	entry, bodyEnd, ok := t.bodyTrie.match(s, i, true)
	if !ok {
		return restoreMatch{}, false
	}
	if bodyEnd < len(s) && restoreWordByte(s[bodyEnd]) {
		return restoreMatch{}, false
	}
	start, end, holdStart, decided := restoreBraces(s, i, bodyEnd)
	return restoreMatch{
		start:     start,
		end:       end,
		holdStart: holdStart,
		entry:     entry,
		complete:  decided,
	}, true
}

// restoreBraces widens a placeholder body over the braces and edge spaces a
// model may have written around it. A lone brace on one side is the text's own
// and stays, as in the reference algorithm. decided is false when the buffer
// ends inside the closing edge, where a later fragment could still add a brace
// and widen the span; the caller then holds the match instead of emitting it.
// start is the widened span, and keep is the earliest byte that must be held
// while the closing edge is undecided.
func restoreBraces(s string, start, end int) (int, int, int, bool) {
	leftStart, left := start, 0
	for leftStart > 0 && (s[leftStart-1] == ' ' || s[leftStart-1] == '\t') {
		leftStart--
	}
	for left < 2 && leftStart > 0 && s[leftStart-1] == '{' {
		leftStart--
		left++
	}
	rightEnd, right := end, 0
	for rightEnd < len(s) && (s[rightEnd] == ' ' || s[rightEnd] == '\t') {
		rightEnd++
	}
	for right < 2 && rightEnd < len(s) && s[rightEnd] == '}' {
		rightEnd++
		right++
	}
	if left == 2 || left == 1 && right >= 1 {
		start = leftStart
	}
	if right == 2 || right == 1 && left >= 1 {
		end = rightEnd
	}
	// Two closing braces are the most the scan ever takes, and any byte other
	// than a closing brace ends the possibility of another one. Only a buffer
	// that stops before either leaves the span open.
	decided := right >= 2 || rightEnd < len(s)
	keep := start
	if left > 0 {
		// An opening brace already present may yet gain a closing partner, so
		// it has to travel with the undecided body.
		keep = leftStart
	}
	return start, end, keep, decided
}

// restoreTailStart is the first byte that must be retained because it may
// begin a replacement completed by a later push.
func (t *restoreTable) restoreTailStart(s string, matches []restoreMatch) int {
	if t == nil {
		return len(s)
	}
	best := len(s)
	if n := t.shapeTrie.shapeTailLen(s); n > 0 {
		best = len(s) - n
	}
	if i := t.braceTailStart(s); i >= 0 && i < best {
		best = i
	}
	if i := t.wordTailStart(s); i >= 0 && i < best {
		best = i
	}
	// A complete replacement at the end of a push is emitted, not held for a
	// suffix that merely resembles the start of another replacement.
	if len(matches) > 0 {
		last := matches[len(matches)-1]
		if last.complete && last.end == len(s) {
			best = len(s)
		}
	}
	// Never cut inside a replacement. An incomplete one is held whole, and one
	// whose closing edge could still grow is held from its opening edge so the
	// already-emitted characters cannot disagree with ordinary restoration.
	for _, match := range matches {
		if !match.complete {
			if match.holdStart < best {
				best = match.holdStart
			}
			continue
		}
		if match.end > best && match.start < best {
			best = match.start
		}
	}
	if best < 0 {
		return 0
	}
	return best
}

// braceTailStart holds from the last opening brace through a possible
// placeholder body, edge spaces, and at most one closing brace. Complete
// braces or an over-long candidate are not held.
func (t *restoreTable) braceTailStart(s string) int {
	i := strings.LastIndexByte(s, '{')
	if i < 0 {
		return -1
	}
	if i > 0 && s[i-1] == '{' {
		i--
	}
	tail := s[i:]
	if len(tail) > maxRestoreBraceTail || strings.Contains(tail, "}}") {
		return -1
	}
	body := strings.TrimLeft(tail, "{")
	body = strings.TrimLeft(body, " \t")
	if body == "" {
		return i
	}
	if c := body[0]; !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
		return -1
	}
	j := 0
	for j < len(body) && restoreWordByte(body[j]) {
		j++
	}
	rest := strings.TrimLeft(body[j:], " \t")
	if rest != "" && rest != "}" {
		return -1
	}
	if j == 0 || !t.bodyTrie.hasPrefix(body[:j], true) {
		return -1
	}
	return i
}

// wordTailStart holds the last word while it may become a placeholder body
// written without opening braces, including one closing brace still waiting
// for its partner. Two closing braces already complete that form.
func (t *restoreTable) wordTailStart(s string) int {
	end := len(s)
	right := 0
	for end > 0 && right < 2 && s[end-1] == '}' {
		end--
		right++
	}
	if right == 2 {
		return -1
	}
	start := end
	for start > 0 && restoreWordByte(s[start-1]) {
		start--
	}
	if start == end || !t.bodyTrie.hasPrefix(s[start:end], true) {
		return -1
	}
	return start
}

func restoreWordByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_'
}

func restoreLowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// RestoreText restores one ordinary text value. It never validates the input
// as JSON, so opaque or incomplete arguments stay admitted. The output follows
// the existing 32 MiB non-stream response bound.
func (r *Restorer) RestoreText(text string, mode TextMode) (TextResult, error) {
	if mode != PlainText && mode != JSONArguments {
		return TextResult{}, invalidError()
	}
	if len(text) > maxRestoreTextBytes {
		return TextResult{}, payloadTooLargeError()
	}
	if r == nil {
		return TextResult{}, unavailableError()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return TextResult{}, unavailableError()
	}
	table, err := r.restoreTableLocked()
	if err != nil {
		return TextResult{}, err
	}
	matches := table.matches(text, 0, false)
	if len(matches) == 0 {
		return TextResult{Text: text}, nil
	}

	var out strings.Builder
	counts := make(map[string]uint64)
	inString, escaped := false, false
	last := 0
	appendText := func(value string) error {
		if out.Len()+len(value) > maxRestoreTextBytes {
			return payloadTooLargeError()
		}
		out.WriteString(value)
		return nil
	}
	for _, match := range matches {
		plain := text[last:match.start]
		if err := appendText(plain); err != nil {
			return TextResult{}, err
		}
		if mode == JSONArguments {
			inString, escaped = restoreScanJSON(plain, inString, escaped)
		}
		original := match.entry.original
		if mode == JSONArguments && inString {
			escapedLen := restoreJSONEscapedLen(original)
			if escapedLen < 0 {
				return TextResult{}, invalidError()
			}
			if out.Len()+escapedLen > maxRestoreTextBytes {
				return TextResult{}, payloadTooLargeError()
			}
			if err := restoreAppendJSONEscaped(&out, original); err != nil {
				return TextResult{}, err
			}
		} else {
			if err := appendText(original); err != nil {
				return TextResult{}, err
			}
			if mode == JSONArguments {
				inString, escaped = restoreScanJSON(original, inString, escaped)
			}
		}
		counts[match.entry.replacement]++
		last = match.end
	}
	if err := appendText(text[last:]); err != nil {
		return TextResult{}, err
	}
	return TextResult{Text: out.String(), Restored: counts}, nil
}

func (r *Restorer) restoreTableLocked() (*restoreTable, error) {
	if r.closed || r.lease == nil {
		return nil, unavailableError()
	}
	if r.table != nil {
		return r.table, nil
	}
	mappings := r.lease.snapshotMappings()
	if mappings == nil {
		return nil, unavailableError()
	}
	r.table = newRestoreTable(mappings)
	return r.table, nil
}

// restoreScanJSON follows one decoded arguments string's inner-JSON state so a
// replacement is escaped only where a JSON string actually is open.
func restoreScanJSON(s string, inString, escaped bool) (bool, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
				escaped = false
			}
			continue
		}
		if escaped {
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '"':
			inString = false
		}
	}
	return inString, escaped
}

func restoreJSONEscapedLen(s string) int {
	n := jsonQuotedLen(s)
	if n < 2 {
		return -1
	}
	return n - 2
}

const restoreEscapePieceBytes = 32 << 10

// restoreAppendJSONEscaped escapes a freed value as inner-JSON string content
// in bounded pieces, so a large original is never held as one expansion.
func restoreAppendJSONEscaped(out *strings.Builder, s string) error {
	for len(s) > 0 {
		n := len(s)
		if n > restoreEscapePieceBytes {
			n = restoreEscapePieceBytes
		}
		for n > 0 && n < len(s) && !restoreRuneStart(s[n]) {
			n--
		}
		if n == 0 {
			return invalidError()
		}
		piece, err := restoreEscapeJSON(s[:n])
		if err != nil {
			return err
		}
		if out.Len()+len(piece) > maxRestoreTextBytes {
			return payloadTooLargeError()
		}
		out.WriteString(piece)
		s = s[n:]
	}
	return nil
}

func restoreEscapeJSON(s string) (string, error) {
	quoted, err := quoteJSONString(s)
	if err != nil {
		return "", err
	}
	if len(quoted) < 2 {
		return "", invalidError()
	}
	return string(quoted[1 : len(quoted)-1]), nil
}

func restoreRuneStart(c byte) bool { return c&0xC0 != 0x80 }
