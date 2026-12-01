package guard

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

// The tokenizer is the model's tokenizer.json as Hugging Face's
// tokenizers library runs it (XLM-RoBERTa's): special tokens split out
// first, then SentencePiece's precompiled normalization (NFKC and the
// like), a split at whitespace, Metaspace's "▁", and a Unigram model
// over its pieces. Each token says which bytes of the text it came
// from, as the library's offsets do. AstrLink Guard's has 40,003 pieces.

const vocabSize = 40003

// MaxTextBytes bounds the bytes sent to Guard per batch, independently of the
// HTTP body limit. The character bound also limits normalization expansion and
// unigram scratch space; the token bound limits inference over all texts.
const (
	MaxTextBytes = 256 << 10
	// MaxBatchTexts bounds one call's input count, independently of its bytes:
	// empty and tiny texts cost inputs without costing bytes. It is not a token
	// count; the tokenizer enforces the separate token budget below. Callers
	// that plan calls before the detector use it as their own per-call bound.
	MaxBatchTexts = 16 << 10
	maxNormalized = 128 << 10
	// maxBatchTokens is the actual token budget shared by one call's texts.
	maxBatchTokens = 16 << 10
	checkMask      = 1024 - 1
)

var (
	// ErrTextTooLarge reports a batch over a tokenizer bound, not a detector failure.
	ErrTextTooLarge = errors.New("guard: text over the tokenizer bound")
	errNilContext   = errors.New("guard: nil context")
)

type tokenBudget struct {
	chars, tokens int // remaining across the batch
}

type tokenizer struct {
	pieces  map[string]int
	scores  []float64
	maxLen  int // the longest piece, in bytes
	unk     int
	unkCost float64
	special []special
	// byFirst groups the specials by their first byte, so the scan tests only
	// the few that can match at a position.
	byFirst [256][]special
	trie    []uint32 // the charsmap's double array
	norm    []byte   // and the strings it points at
	// dropSpace is a pre-tokenizer that starts with WhitespaceSplit (the
	// embedding model's): every run of whitespace is dropped, after a digit too
	dropSpace bool
}

type special struct {
	text   string
	id     int
	lstrip bool
	order  int // position in added_tokens, the last tie-break
}

// token is a piece's id, and the bytes of the text [start, end) it is
// for.
type token struct {
	id         int
	start, end int
}

func loadTokenizerBytes(b []byte, size int) (*tokenizer, error) {
	var f struct {
		AddedTokens []struct {
			ID      int    `json:"id"`
			Content string `json:"content"`
			Special bool   `json:"special"`
			Lstrip  bool   `json:"lstrip"`
		} `json:"added_tokens"`
		Normalizer struct {
			Type        string `json:"type"`
			Normalizers []struct {
				Type    string `json:"type"`
				Charmap string `json:"precompiled_charsmap"`
			} `json:"normalizers"`
			Charmap string `json:"precompiled_charsmap"`
		} `json:"normalizer"`
		PreTokenizer struct {
			Pretokenizers []struct {
				Type string `json:"type"`
			} `json:"pretokenizers"`
		} `json:"pre_tokenizer"`
		Model struct {
			Type  string               `json:"type"`
			UnkID int                  `json:"unk_id"`
			Vocab [][2]json.RawMessage `json:"vocab"`
		} `json:"model"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	if f.Model.Type != "Unigram" || len(f.Model.Vocab) != size {
		return nil, fmt.Errorf("a %s model of %d pieces", f.Model.Type, len(f.Model.Vocab))
	}
	t := &tokenizer{pieces: make(map[string]int, size), scores: make([]float64, size), unk: f.Model.UnkID}
	least := 0.0
	for i, v := range f.Model.Vocab {
		var p string
		if err := json.Unmarshal(v[0], &p); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(v[1], &t.scores[i]); err != nil {
			return nil, err
		}
		if _, ok := t.pieces[p]; !ok {
			t.pieces[p] = i
		}
		t.maxLen = max(t.maxLen, len(p))
		least = min(least, t.scores[i])
	}
	t.unkCost = least - 10
	for _, a := range f.AddedTokens {
		if a.Special {
			t.special = append(t.special, special{text: a.Content, id: a.ID, lstrip: a.Lstrip, order: len(t.special)})
		}
	}
	for _, sp := range t.special {
		if len(sp.text) == 0 {
			return nil, errors.New("empty special token")
		}
		// nextSpecial stops at the first position any special starts at, so a
		// later lstrip match can never move its start before that position. A
		// special whose own text starts with whitespace would break that
		// argument, so such a file is refused rather than mis-tokenized.
		if r, _ := utf8.DecodeRuneInString(sp.text); unicode.IsSpace(r) {
			return nil, errors.New("special token starts with whitespace")
		}
		t.byFirst[sp.text[0]] = append(t.byFirst[sp.text[0]], sp)
	}
	cm := f.Normalizer.Charmap
	if f.Normalizer.Type == "Sequence" && len(f.Normalizer.Normalizers) == 1 {
		cm = f.Normalizer.Normalizers[0].Charmap
	}
	pre := f.PreTokenizer.Pretokenizers
	t.dropSpace = len(pre) > 0 && pre[0].Type == "WhitespaceSplit"
	raw, err := base64.StdEncoding.DecodeString(cm)
	if err != nil || len(raw) < 4 {
		return nil, errors.New("no precompiled charsmap")
	}
	n := int(binary.LittleEndian.Uint32(raw))
	if n%4 != 0 || 4+n > len(raw) {
		return nil, errors.New("bad precompiled charsmap")
	}
	t.trie = make([]uint32, n/4)
	for i := range t.trie {
		t.trie[i] = binary.LittleEndian.Uint32(raw[4+4*i:])
	}
	t.norm = raw[4+n:]
	return t, nil
}

// encode is the test entry for a single text, without <s> and </s>.
func (t *tokenizer) encode(text string) []token {
	out, _ := t.encodeContext(context.Background(), text)
	return out
}

// encodeContext is text's tokens, without <s> and </s>, bounded by ctx and by
// the fixed per-text byte bound. It never returns a partial result: an error
// leaves out nil.
func (t *tokenizer) encodeContext(ctx context.Context, text string) ([]token, error) {
	if len(text) > MaxTextBytes {
		return nil, ErrTextTooLarge
	}
	return t.encodeBounded(ctx, text, &tokenBudget{chars: maxNormalized, tokens: maxBatchTokens})
}

func (t *tokenizer) encodeBounded(ctx context.Context, text string, budget *tokenBudget) ([]token, error) {
	if ctx == nil {
		return nil, errNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []token
	at, checked := 0, 0
	for at < len(text) {
		// A text that is mostly special tokens finds one at nearly every
		// position, so nextSpecial's scan is short; the outer loop still needs
		// its own cancellation check, bounded by bytes consumed rather than by
		// token count.
		if at-checked >= 1<<14 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			checked = at
		}
		s, e, id, err := t.nextSpecial(ctx, text, at)
		if err != nil {
			return nil, err
		}
		if s < 0 {
			s, e = len(text), len(text)
		}
		out, err = t.encodePlain(ctx, out, text[at:s], at, budget)
		if err != nil {
			return nil, err
		}
		if id >= 0 {
			if budget.tokens == 0 {
				return nil, ErrTextTooLarge
			}
			budget.tokens--
			out = append(out, token{id, s, e})
		}
		at = e
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// nextSpecial is the first special token in text from at on (the longest
// there), with the whitespace before it for one that strips it. It scans the
// text once, left to right, instead of searching all of it once per special: a
// text that is nothing but special tokens stays linear in its length. Only the
// specials sharing the position's first byte are compared.
//
// The first position any special starts at decides: no special text starts
// with whitespace, so a later match's stripped start can never move back before
// an earlier match's start. Among the specials at that position the longest
// wins, then the earlier added token.
func (t *tokenizer) nextSpecial(ctx context.Context, text string, at int) (int, int, int, error) {
	best, end, id, order := -1, -1, -1, len(t.special)
	for i := at; i < len(text); i++ {
		if i&(1<<16-1) == 0 {
			if err := ctx.Err(); err != nil {
				return -1, -1, -1, err
			}
		}
		for _, sp := range t.byFirst[text[i]] {
			if !strings.HasPrefix(text[i:], sp.text) {
				continue
			}
			s, e := i, i+len(sp.text)
			if sp.lstrip {
				checked := s
				for s > at {
					if checked-s > checkMask {
						if err := ctx.Err(); err != nil {
							return -1, -1, -1, err
						}
						checked = s
					}
					r, n := utf8.DecodeLastRuneInString(text[at:s])
					if !unicode.IsSpace(r) {
						break
					}
					s -= n
				}
			}
			if best < 0 || s < best || s == best && (e > end || e == end && sp.order < order) {
				best, end, id, order = s, e, sp.id, sp.order
			}
		}
		if best >= 0 {
			break
		}
	}
	if best < 0 {
		return -1, -1, -1, nil
	}
	return best, end, id, nil
}

// nchar is a character of the normalized text, and the bytes of the
// text it came from.
type nchar struct {
	r    rune
	s, e int
}

func (t *tokenizer) encodePlain(ctx context.Context, out []token, text string, base int, budget *tokenBudget) ([]token, error) {
	if text == "" {
		return out, nil
	}
	norm, err := t.normalize(ctx, text, base, budget)
	if err != nil {
		return nil, err
	}
	pieces, err := pretokenize(ctx, norm, t.dropSpace)
	if err != nil {
		return nil, err
	}
	for _, piece := range pieces {
		// Metaspace: spaces become ▁, the piece starts with one, and each
		// ▁ starts a word of its own
		for i := range piece {
			if i&checkMask == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if piece[i].r == ' ' {
				piece[i].r = '▁'
			}
		}
		if piece[0].r != '▁' {
			piece = append([]nchar{{'▁', piece[0].s, piece[0].e}}, piece...)
		}
		w := 0
		for i := 1; i <= len(piece); i++ {
			if i&checkMask == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if i == len(piece) || piece[i].r == '▁' {
				out, err = t.unigram(ctx, out, piece[w:i], budget)
				if err != nil {
					return nil, err
				}
				w = i
			}
		}
	}
	return out, nil
}

// pretokenize splits at whitespace: a run of it is dropped, unless it
// follows a digit and not drop, when each of its characters is a piece
// of its own.
func pretokenize(ctx context.Context, cs []nchar, drop bool) ([][]nchar, error) {
	var out [][]nchar
	w, keepSpace := -1, false
	for i, c := range cs {
		if i&checkMask == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !unicode.IsSpace(c.r) {
			if w < 0 {
				w = i
			}
			continue
		}
		if w >= 0 {
			out = append(out, cs[w:i])
			keepSpace = !drop && cs[i-1].r >= '0' && cs[i-1].r <= '9'
			w = -1
		}
		if keepSpace {
			out = append(out, cs[i:i+1:i+1])
		}
	}
	if w >= 0 {
		out = append(out, cs[w:])
	}
	return out, nil
}

// normalize is SentencePiece's precompiled normalization of text, as the
// tokenizers library does it: each grapheme of under 6 bytes looked up
// whole, and else each of its characters.
func (t *tokenizer) normalize(ctx context.Context, text string, base int, budget *tokenBudget) ([]nchar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]nchar, 0, min(len(text), budget.chars))
	appendChar := func(r rune, s, e int) error {
		if budget.chars == 0 {
			return ErrTextTooLarge
		}
		if budget.chars&checkMask == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		budget.chars--
		out = append(out, nchar{r, s, e})
		return nil
	}
	add := func(part string, at int, to string) error {
		// the first characters of to are the first of part's, in turn;
		// any more are put after the last. Step by the decoded width: a
		// malformed byte comes out as RuneError but takes up one byte,
		// not utf8.RuneLen(RuneError)'s three.
		s, e := 0, 0
		for _, r := range to {
			if e < len(part) {
				s = e
				_, size := utf8.DecodeRuneInString(part[e:])
				e += size
			}
			if err := appendChar(r, base+at+s, base+at+e); err != nil {
				return err
			}
		}
		return nil
	}
	checked := 0
	check := func(at int) error {
		if at-checked > checkMask {
			checked = at
			return ctx.Err()
		}
		return nil
	}
	g := graphemes.FromString(text)
	for g.Next() {
		gr, at := g.Value(), g.Start()
		if err := check(at); err != nil {
			return nil, err
		}
		if len(gr) < 6 {
			if to, ok := t.transform(gr); ok {
				if err := add(gr, at, to); err != nil {
					return nil, err
				}
				continue
			}
		}
		for i := 0; i < len(gr); {
			if err := check(at + i); err != nil {
				return nil, err
			}
			r, size := utf8.DecodeRuneInString(gr[i:])
			part := gr[i : i+size]
			if to, ok := t.transform(part); ok {
				if err := add(part, at+i, to); err != nil {
					return nil, err
				}
			} else {
				if err := appendChar(r, base+at+i, base+at+i+size); err != nil {
					return nil, err
				}
			}
			i += size
		}
	}
	return out, nil
}

// transform is what the charsmap maps the shortest key at the start of s
// to.
func (t *tokenizer) transform(s string) (string, bool) {
	unit := func(i uint32) (uint32, bool) {
		if int(i) >= len(t.trie) {
			return 0, false
		}
		return t.trie[i], true
	}
	offset := func(u uint32) uint32 { return (u >> 10) << ((u & (1 << 9)) >> 6) }
	pos := uint32(0)
	u, ok := unit(pos)
	if !ok {
		return "", false
	}
	pos ^= offset(u)
	for i := 0; i < len(s); i++ {
		c := uint32(s[i])
		if c == 0 {
			break
		}
		pos ^= c
		u, ok = unit(pos)
		if !ok || u&((1<<31)|0xFF) != c {
			return "", false
		}
		pos ^= offset(u)
		if (u>>8)&1 == 1 {
			v, ok := unit(pos)
			if !ok {
				return "", false
			}
			at := int(v & ((1 << 31) - 1))
			if at > len(t.norm) {
				return "", false
			}
			end := at
			for end < len(t.norm) && t.norm[end] != 0 {
				end++
			}
			return string(t.norm[at:end]), true
		}
	}
	return "", false
}

// unigram is the Viterbi best split of word into pieces, as the
// tokenizers library finds it (on a tie the split found first), with a
// run of characters no piece has as one <unk>.
func (t *tokenizer) unigram(ctx context.Context, out []token, word []nchar, budget *tokenBudget) ([]token, error) {
	var sb strings.Builder
	at := make([]int, 0, len(word)+1) // byte offset of each character
	for i, c := range word {
		if i&checkMask == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		at = append(at, sb.Len())
		sb.WriteRune(c.r)
	}
	s := sb.String()
	at = append(at, len(s))
	type node struct {
		score float64
		from  int
		id    int
		set   bool
	}
	best := make([]node, len(at)) // only rune boundaries can be states
	best[0].set = true
	for ci := 0; ci < len(word); ci++ {
		if ci&checkMask == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		from := at[ci]
		if !best[ci].set {
			continue
		}
		base := best[ci].score
		single := false
		for cj := ci + 1; cj <= len(word) && at[cj]-from <= t.maxLen; cj++ {
			to := at[cj]
			id, ok := t.pieces[s[from:to]]
			if !ok {
				continue
			}
			c := base + t.scores[id]
			if n := &best[cj]; !n.set || c > n.score {
				*n = node{c, ci, id, true}
			}
			if cj == ci+1 {
				single = true
			}
		}
		if !single {
			c := base + t.unkCost
			if n := &best[ci+1]; !n.set || c > n.score {
				*n = node{c, ci, t.unk, true}
			}
		}
	}
	var rev []token
	for to, steps := len(word), 0; to > 0; steps++ {
		if steps&checkMask == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		n := best[to]
		if n.id == t.unk && len(rev) > 0 && rev[len(rev)-1].id == t.unk {
			rev[len(rev)-1].start = word[n.from].s
		} else {
			if budget.tokens == 0 {
				return nil, ErrTextTooLarge
			}
			budget.tokens--
			rev = append(rev, token{n.id, word[n.from].s, word[to-1].e})
		}
		to = n.from
	}
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return out, nil
}
