// Incremental restoration adapted from magpie's internal/redact/writer.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes keep one bounded candidate tail per
// logical channel, maintain inner-arguments JSON string state across pushes,
// and emit expansions in bounded chunks instead of assembling a whole reply.
package privacy

import (
	"sort"
	"strings"
	"unicode/utf8"
)

type restoreChannel struct {
	tail     string
	inString bool
	escaped  bool
	// prev is the last input byte already emitted on this channel. A body that
	// begins a later fragment still sees the lexical context it would have in
	// one string, so "x" then a body does not restore just because they were
	// split across pushes.
	prev byte
	// hasPrev reports whether prev holds a byte from an earlier push.
	hasPrev bool
}

// RestoreBudget bounds live payload representations in one restoration
// operation. Callers reserve the borrowed input first and share the budget
// across every channel drained by that operation. Emitted output stays charged;
// only internal temporary copies are released. A nil budget preserves the
// existing synchronous Chat API, whose caller owns its separate frame budget.
type RestoreBudget struct {
	limit int
	held  int
}

// RestoreActivityBudget admits the native part's shared input / restoration /
// encoder reservation without making privacy an owner of the native group.
type RestoreActivityBudget interface {
	Reserve(int) error
	Release(int)
}

func reserveRestoreActivity(b RestoreActivityBudget, n int) error {
	if b == nil {
		return nil
	}
	return b.Reserve(n)
}

func releaseRestoreActivity(b RestoreActivityBudget, n int) {
	if b != nil {
		b.Release(n)
	}
}

func NewRestoreBudget(limit int) *RestoreBudget { return &RestoreBudget{limit: limit} }

// Reserve must succeed before a representation is allocated or retained.
// A budget is operation-local and is not safe for concurrent use.
func (b *RestoreBudget) Reserve(n int) error {
	if b == nil {
		return nil
	}
	if n < 0 || b.held > b.limit || n > b.limit-b.held {
		return unavailableError()
	}
	b.held += n
	return nil
}

func (b *RestoreBudget) Release(n int) {
	if b != nil {
		b.held -= n
	}
}

// Push restores one fragment for key and synchronously hands each bounded
// result to emit. A replacement's count is attached to the emitted result that
// completes it; this method does not assume any downstream write succeeded.
// An emit error stops the stream and releases this channel's retained state.
func (r *Restorer) Push(key ChannelKey, fragment string, emit func(TextResult) error) error {
	return r.PushWithBudget(key, fragment, nil, emit)
}

// PushWithBudget also reserves concatenation, output and tail-copy payloads
// before allocating them. The input fragment must already be reserved.
func (r *Restorer) PushWithBudget(key ChannelKey, fragment string, budget RestoreActivityBudget, emit func(TextResult) error) error {
	if err := validateRestoreChannelKey(key); err != nil {
		return err
	}
	if emit == nil {
		return invalidError()
	}
	if r == nil {
		return unavailableError()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return unavailableError()
	}
	table, err := r.restoreTableLocked()
	if err != nil {
		return err
	}
	channel := r.channels[key]
	if channel == nil {
		if len(r.channels) >= maxRestoreChannels {
			return unavailableError()
		}
		channel = &restoreChannel{}
		if r.channels == nil {
			r.channels = make(map[ChannelKey]*restoreChannel)
		}
		r.channels[key] = channel
	}

	combined := fragment
	if channel.tail != "" {
		size := len(channel.tail) + len(fragment)
		if err := reserveRestoreActivity(budget, size); err != nil {
			r.deleteRestoreChannelLocked(key)
			return err
		}
		defer releaseRestoreActivity(budget, size)
		combined = channel.tail + fragment
	}
	prev, hasPrev := channel.prev, channel.hasPrev
	matches := table.matches(combined, prev, hasPrev)
	tailStart := table.restoreTailStart(combined, matches)
	// A fragment may end inside a multi-byte rune. Hold the rune's leading
	// bytes so each emitted fragment is protocol-encodable UTF-8.
	tailStart = restoreAlignRuneStart(combined, tailStart)
	tailBytes := len(combined) - tailStart
	if r.pendingBytes-len(channel.tail)+tailBytes > maxRestorePendingBytes {
		r.deleteRestoreChannelLocked(key)
		return unavailableError()
	}

	mode := PlainText
	if key.Field == FieldArguments {
		mode = JSONArguments
	}
	if err := r.emitRestorePrefix(channel, combined, tailStart, matches, mode, budget, emit); err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	if err := reserveRestoreActivity(budget, tailBytes); err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	defer releaseRestoreActivity(budget, tailBytes)

	r.pendingBytes -= len(channel.tail)
	if tailStart > 0 {
		// Remember the last byte actually emitted, so the next fragment's body
		// boundary decision sees the same preceding character.
		channel.prev = combined[tailStart-1]
		channel.hasPrev = true
	}
	if tailBytes == 0 {
		channel.tail = ""
	} else {
		// Clone the exact-size tail so a large fragment's backing array is
		// released after this push.
		channel.tail = strings.Clone(combined[tailStart:])
		r.pendingBytes += tailBytes
	}
	return nil
}

// Finish restores and emits whatever this channel still holds. A tail that
// cannot be a complete replacement is released unchanged. Other channels keep
// their independent tails.
func (r *Restorer) Finish(key ChannelKey, emit func(TextResult) error) error {
	return r.FinishWithBudget(key, nil, emit)
}

// FinishWithBudget shares the operation's retained-output reservation.
func (r *Restorer) FinishWithBudget(key ChannelKey, budget RestoreActivityBudget, emit func(TextResult) error) error {
	if err := validateRestoreChannelKey(key); err != nil {
		return err
	}
	if emit == nil {
		return invalidError()
	}
	if r == nil {
		return unavailableError()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return unavailableError()
	}
	channel := r.channels[key]
	if channel == nil {
		return nil
	}
	table, err := r.restoreTableLocked()
	if err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	mode := PlainText
	if key.Field == FieldArguments {
		mode = JSONArguments
	}
	matches := table.matches(channel.tail, channel.prev, channel.hasPrev)
	err = r.emitRestorePrefix(channel, channel.tail, len(channel.tail), matches, mode, budget, emit)
	r.deleteRestoreChannelLocked(key)
	return err
}

// Drain releases the candidate tail this channel retains without ending the
// channel, so a boundary that cannot complete a replacement still lets later
// fragments continue with the same lexical state. Only Finish and Close drop the
// channel. Draining cannot complete a replacement, because Push retains exactly
// the bytes a later fragment could still change.
//
// A tail may end inside a multi-byte rune. That suffix is kept rather than
// emitted, because it is not encodable on its own and a later fragment completes
// it; Drain therefore only forwards a prefix that ends on a rune boundary.
func (r *Restorer) Drain(key ChannelKey, emit func(TextResult) error) error {
	return r.DrainWithBudget(key, nil, emit)
}

// DrainWithBudget shares the operation's retained-output reservation.
func (r *Restorer) DrainWithBudget(key ChannelKey, budget RestoreActivityBudget, emit func(TextResult) error) error {
	if err := validateRestoreChannelKey(key); err != nil {
		return err
	}
	if emit == nil {
		return invalidError()
	}
	if r == nil {
		return unavailableError()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return unavailableError()
	}
	channel := r.channels[key]
	if channel == nil || channel.tail == "" {
		return nil
	}
	table, err := r.restoreTableLocked()
	if err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	tail := channel.tail
	keep := restorePartialRuneStart(tail)
	drainable := tail[:keep]
	mode := PlainText
	if key.Field == FieldArguments {
		mode = JSONArguments
	}
	var matches []restoreMatch
	if drainable != "" {
		matches = table.matches(drainable, channel.prev, channel.hasPrev)
	}
	err = r.emitRestorePrefix(channel, drainable, len(drainable), matches, mode, budget, emit)
	if err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	size := len(tail) - keep
	if err := reserveRestoreActivity(budget, size); err != nil {
		r.deleteRestoreChannelLocked(key)
		return err
	}
	defer releaseRestoreActivity(budget, size)
	// Only the drained prefix leaves the pending budget; the kept rune remainder
	// stays charged under the same channel.
	r.pendingBytes -= len(drainable)
	if r.pendingBytes < 0 {
		r.pendingBytes = 0
	}
	// The drained bytes are now emitted, so the following fragment sees them as
	// its preceding context exactly as if they had never been withheld. The kept
	// rune prefix is not part of that context yet.
	if drainable != "" {
		channel.prev = drainable[len(drainable)-1]
		channel.hasPrev = true
	}
	if keep < len(tail) {
		// Clone the exact-size remainder so a large fragment's backing array is
		// released after this drain.
		channel.tail = strings.Clone(tail[keep:])
	} else {
		channel.tail = ""
	}
	return nil
}

// restorePartialRuneStart returns the index where a trailing incomplete multi-byte
// rune begins, or len(s) when s ends on a rune boundary.
func restorePartialRuneStart(s string) int {
	for i := 1; i <= utf8.UTFMax && i <= len(s); i++ {
		if !restoreRuneStart(s[len(s)-i]) {
			// A continuation byte, so the rune starts earlier.
			continue
		}
		if r, size := utf8.DecodeRuneInString(s[len(s)-i:]); r == utf8.RuneError && size == 1 {
			return len(s) - i
		}
		return len(s)
	}
	return len(s)
}

// Pending returns the channels that still retain a candidate tail, in a stable
// order. Empty channels are not reported and are released by Finish or Close.
func (r *Restorer) Pending() []ChannelKey {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.channels) == 0 {
		return nil
	}
	pending := make([]ChannelKey, 0, len(r.channels))
	for key, channel := range r.channels {
		if channel.tail != "" {
			pending = append(pending, key)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].Choice != pending[j].Choice {
			return pending[i].Choice < pending[j].Choice
		}
		if pending[i].ToolIndex != pending[j].ToolIndex {
			return pending[i].ToolIndex < pending[j].ToolIndex
		}
		return pending[i].Field < pending[j].Field
	})
	return pending
}

// Close releases every retained candidate tail and the request-local mapping
// index. The mapping lease remains owned by Prepared and is closed separately.
// Close is safe to call more than once and concurrently with Push/Finish.
func (r *Restorer) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	r.table = nil
	r.channels = nil
	r.pendingBytes = 0
}

// restoreAlignRuneStart moves a retained-tail start to a rune boundary, so the
// text before it can be emitted as valid UTF-8. A match never starts inside a
// rune, so backing over continuation bytes stays outside any replacement. When
// nothing else is retained, a rune the fragment ends in the middle of is held
// until its remaining bytes arrive.
func restoreAlignRuneStart(s string, start int) int {
	if start < len(s) {
		for start > 0 && !restoreRuneStart(s[start]) {
			start--
		}
		return start
	}
	p := len(s)
	for p > 0 && !restoreRuneStart(s[p-1]) {
		p--
	}
	if p == 0 {
		return start
	}
	if r, size := utf8.DecodeRuneInString(s[p-1:]); r == utf8.RuneError && size == 1 {
		return p - 1
	}
	return start
}

func validateRestoreChannelKey(key ChannelKey) error {
	if key.Choice < 0 || key.ToolIndex < 0 {
		return invalidError()
	}
	switch key.Field {
	case FieldContent, FieldReasoning, FieldArguments:
		return nil
	default:
		return invalidError()
	}
}

func (r *Restorer) deleteRestoreChannelLocked(key ChannelKey) {
	if r.channels == nil {
		return
	}
	if channel := r.channels[key]; channel != nil {
		r.pendingBytes -= len(channel.tail)
		if r.pendingBytes < 0 {
			r.pendingBytes = 0
		}
		delete(r.channels, key)
	}
}

func (r *Restorer) emitRestorePrefix(channel *restoreChannel, s string, stop int, matches []restoreMatch, mode TextMode, budget RestoreActivityBudget, emit func(TextResult) error) error {
	sink := &restoreChunkSink{emit: emit, limit: maxRestoreChunkBytes}
	if budget != nil {
		// Measure without allocating an expansion or changing JSON lexical state.
		// The builder then grows once per chunk: no uncharged growth copies.
		measure := &restoreChunkSink{measure: true}
		state := *channel
		if err := writeRestorePrefix(&state, s, stop, matches, mode, measure); err != nil {
			return err
		}
		if err := budget.Reserve(measure.remaining); err != nil {
			return err
		}
		sink.remaining, sink.budgeted = measure.remaining, true
	}
	return writeRestorePrefix(channel, s, stop, matches, mode, sink)
}

func writeRestorePrefix(channel *restoreChannel, s string, stop int, matches []restoreMatch, mode TextMode, sink *restoreChunkSink) error {
	last := 0
	for _, match := range matches {
		if match.end > stop {
			break
		}
		plain := s[last:match.start]
		if err := sink.addText(plain); err != nil {
			return err
		}
		if mode == JSONArguments {
			channel.inString, channel.escaped = restoreScanJSON(plain, channel.inString, channel.escaped)
		}
		original := match.entry.original
		if mode == JSONArguments && channel.inString {
			if err := sink.addJSONEscaped(original); err != nil {
				return err
			}
			// Escaped string content cannot close or reopen the inner string.
			channel.escaped = false
		} else {
			if err := sink.addText(original); err != nil {
				return err
			}
			if mode == JSONArguments {
				channel.inString, channel.escaped = restoreScanJSON(original, channel.inString, channel.escaped)
			}
		}
		sink.addCount(match.entry.replacement)
		last = match.end
	}
	plain := s[last:stop]
	if err := sink.addText(plain); err != nil {
		return err
	}
	if mode == JSONArguments {
		channel.inString, channel.escaped = restoreScanJSON(plain, channel.inString, channel.escaped)
	}
	return sink.flush()
}

type restoreChunkSink struct {
	emit      func(TextResult) error
	buf       strings.Builder
	counts    map[string]uint64
	limit     int
	measure   bool
	budgeted  bool
	remaining int
}

func (s *restoreChunkSink) addText(text string) error {
	if s.measure {
		s.remaining += len(text)
		return nil
	}
	for len(text) > 0 {
		space := s.limit - s.buf.Len()
		if space <= 0 {
			if err := s.flush(); err != nil {
				return err
			}
			space = s.limit
		}
		if s.budgeted && s.buf.Cap() == 0 {
			s.buf.Grow(min(s.limit, s.remaining))
		}
		n := len(text)
		if n > space {
			n = space
			// A chunk must not end inside a multi-byte rune: the caller encodes
			// each emitted fragment as protocol text.
			for n > 0 && !restoreRuneStart(text[n]) {
				n--
			}
			if n == 0 {
				if s.buf.Len() == 0 {
					// No rune boundary within a whole chunk: the input is not
					// valid UTF-8, so no safe fragment can be emitted.
					return invalidError()
				}
				if err := s.flush(); err != nil {
					return err
				}
				continue
			}
		}
		s.buf.WriteString(text[:n])
		text = text[n:]
		if len(text) > 0 && s.buf.Len() >= s.limit {
			if err := s.flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *restoreChunkSink) addJSONEscaped(text string) error {
	if s.measure {
		n := restoreJSONEscapedLen(text)
		if n < 0 {
			return invalidError()
		}
		s.remaining += n
		return nil
	}
	if !utf8.ValidString(text) {
		return invalidError()
	}
	// Write escaped spans directly: encoding a temporary quoted piece would
	// otherwise coexist with both the reserved input and output chunks.
	const hex = "0123456789abcdef"
	start := 0
	for i := 0; i < len(text); {
		c := text[i]
		escape, size := "", 1
		switch c {
		case '"':
			escape = `\"`
		case '\\':
			escape = `\\`
		case '\b':
			escape = `\b`
		case '\f':
			escape = `\f`
		case '\n':
			escape = `\n`
		case '\r':
			escape = `\r`
		case '\t':
			escape = `\t`
		default:
			if c >= utf8.RuneSelf {
				r, n := utf8.DecodeRuneInString(text[i:])
				size = n
				if r == '\u2028' {
					escape = `\u2028`
				}
				if r == '\u2029' {
					escape = `\u2029`
				}
			}
		}
		if escape != "" || c < 0x20 {
			if err := s.addText(text[start:i]); err != nil {
				return err
			}
			if c < 0x20 && escape == "" {
				if err := s.addText(`\u00`); err != nil {
					return err
				}
				if err := s.addText(hex[c>>4 : (c>>4)+1]); err != nil {
					return err
				}
				if err := s.addText(hex[c&15 : (c&15)+1]); err != nil {
					return err
				}
			} else if err := s.addText(escape); err != nil {
				return err
			}
			start = i + size
		}
		i += size
	}
	return s.addText(text[start:])
}

func (s *restoreChunkSink) addCount(replacement string) {
	if s.measure {
		return
	}
	if s.counts == nil {
		s.counts = make(map[string]uint64)
	}
	s.counts[replacement]++
}

func (s *restoreChunkSink) flush() error {
	if s.measure {
		return nil
	}
	if s.buf.Len() == 0 && len(s.counts) == 0 {
		return nil
	}
	result := TextResult{Text: s.buf.String()}
	s.remaining -= len(result.Text)
	if len(s.counts) > 0 {
		result.Restored = make(map[string]uint64, len(s.counts))
		for key, count := range s.counts {
			result.Restored[key] = count
		}
	}
	s.buf.Reset()
	s.counts = nil
	return s.emit(result)
}
