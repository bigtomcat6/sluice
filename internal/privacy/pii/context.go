package pii

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"sluice/internal/privacy"
)

const (
	maxContextViews     = 32
	maxContextBytes     = 64 << 10
	maxTextContextViews = 4
)

// A code identifier can change the pinned bidirectional model's PERSON path
// even when a name precedes it in a different sentence. Keep full inference,
// and also classify bounded natural-text views outside standalone snake-case
// identifiers. These are model inputs, never local name guesses. No view is
// truncated and every returned span still passes the original-text policy.
type contextView struct{ index, start, end int }

func planContextViews(texts []string, pending []int) []contextView {
	var views []contextView
	bytes := 0
	for _, index := range pending {
		if len(views) == maxContextViews {
			break
		}
		text := texts[index]
		start, local := 0, 0
		marked := false
		add := func(a, b int) {
			if local == maxTextContextViews || len(views) == maxContextViews {
				return
			}
			part := strings.TrimSpace(text[a:b])
			if part == "" || len(part) > batchChunkBytes || len(part) > maxContextBytes-bytes || strings.IndexFunc(part, unicode.IsLetter) < 0 {
				return
			}
			a += strings.Index(text[a:b], part)
			views = append(views, contextView{index: index, start: a, end: a + len(part)})
			bytes += len(part)
			local++
		}
		for at := 0; at < len(text) && local < maxTextContextViews && len(views) < maxContextViews; {
			if !contextWordByte(text[at]) {
				at++
				continue
			}
			a, underscore, letter := at, false, false
			for at < len(text) && contextWordByte(text[at]) {
				c := text[at]
				underscore = underscore || c == '_'
				letter = letter || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
				at++
			}
			if !underscore || !letter {
				continue
			}
			// An ASCII run attached to a non-ASCII word is not standalone.
			if a > 0 {
				r, _ := utf8.DecodeLastRuneInString(text[:a])
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					continue
				}
			}
			if at < len(text) {
				r, _ := utf8.DecodeRuneInString(text[at:])
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					continue
				}
			}
			marked = true
			add(start, a)
			start = at
		}
		if marked {
			add(start, len(text))
		}
	}
	return views
}

// contextViewInputs deduplicates the planned views into the helper's independent
// inputs and records each view's input position. Joining these fragments with
// paragraph separators would recreate the contextual failure being avoided, so
// every distinct fragment is its own input in one call.
func contextViewInputs(texts []string, pending []int) (inputs []string, positions []int, views []contextView) {
	views = planContextViews(texts, pending)
	if len(views) == 0 {
		return nil, nil, nil
	}
	unique := make(map[string]int)
	positions = make([]int, len(views))
	for i, v := range views {
		part := texts[v.index][v.start:v.end]
		position, ok := unique[part]
		if !ok {
			position = len(inputs)
			unique[part] = position
			inputs = append(inputs, part)
		}
		positions[i] = position
	}
	return inputs, positions, views
}

// applyContextViews keeps only a PERSON reading that lies inside its view,
// offsets it back onto the original text and appends it once. Readings of other
// labels stay with the full-text pass; the view pass exists only to restore a
// name the pinned model needs natural context to see.
func applyContextViews(texts []string, views []contextView, positions []int, found [][]privacy.Found, matches [][]privacy.Found) {
	seen := make(map[int]map[privacy.Found]bool)
	for i, v := range views {
		if positions[i] < 0 || positions[i] >= len(found) {
			continue
		}
		if seen[v.index] == nil {
			seen[v.index] = make(map[privacy.Found]bool)
			for _, s := range matches[v.index] {
				seen[v.index][s] = true
			}
		}
		for _, s := range found[positions[i]] {
			if s.Label != "private_person" {
				continue
			}
			s.Start += v.start
			s.End += v.start
			if !seen[v.index][s] {
				matches[v.index] = append(matches[v.index], s)
				seen[v.index][s] = true
			}
		}
	}
}

func contextWordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
