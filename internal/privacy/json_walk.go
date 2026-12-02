// Adapted from magpie's internal/redact/json.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes walk decoded, segmented JSON paths,
// classify protocol structure explicitly, layer tool-arguments JSON, and keep
// only byte-range edits so untouched tokens never pass through a decoder.
package privacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

var errInvalidJSON = errors.New("invalid JSON walk")

const maxJSONWalkDepth = jsonstrict.MaxDepth

type objectMeta struct {
	role             string
	typ              string
	signature        string
	thoughtSignature string
	encrypted        string
	data             string
}

type jsonTextPass interface {
	Text(s string) (string, error)
	Mark() int
	Rollback(mark int)
	Changed() bool
}

type collectPass struct {
	texts []string
}

func (p *collectPass) Text(s string) (string, error) {
	p.texts = append(p.texts, s)
	return s, nil
}
func (p *collectPass) Mark() int         { return len(p.texts) }
func (p *collectPass) Rollback(mark int) { p.texts = p.texts[:mark] }
func (p *collectPass) Changed() bool     { return false }

type transformPass struct {
	plans   []string
	index   int
	changed bool
}

func (p *transformPass) Text(s string) (string, error) {
	if p.index >= len(p.plans) {
		return "", errInvalidJSON
	}
	out := p.plans[p.index]
	p.index++
	if out != s {
		p.changed = true
	}
	return out, nil
}
func (p *transformPass) Mark() int { return p.index }
func (p *transformPass) Rollback(mark int) {
	p.index = mark
}
func (p *transformPass) Changed() bool { return p.changed }

type jsonWalker struct {
	in []byte
	// limits are the admitted decoded bound for the final document. A zero
	// Limits keeps the leaf default for direct internal callers and charges no
	// shared reservation; the HTTP edge's hold is otherwise charged as the
	// edited output grows.
	limits  requestbudget.Limits
	id      protocol.ID
	opts    walkOptions
	out     bytes.Buffer
	last    int
	changed bool
}

// walkOptions carries preparation provenance into the semantic walk. It is
// empty for every ordinary privacy caller.
type walkOptions struct {
	vibeAttribution bool
}

// walkerDocumentLimit is the decoded bound for one walked document.
func walkerDocumentLimit(limits requestbudget.Limits) int64 {
	if limits.HardCap > 0 {
		return limits.HardCap
	}
	return jsonstrict.MaxBytes
}

// leafDocumentLimit is the same bound for a helper that only received its
// limit. Zero keeps the leaf default.
func leafDocumentLimit(limit int64) int64 {
	if limit > 0 {
		return limit
	}
	return jsonstrict.MaxBytes
}

// walkerReserve admits one already measured output prefix for this document.
// The walker writes only admitted bytes, so an expanded masked document is
// refused before the growth is allocated.
func walkerReserve(limits requestbudget.Limits, n int64) error {
	if limits.HardCap <= 0 {
		if n > jsonstrict.MaxBytes {
			return payloadTooLargeError()
		}
		return nil
	}
	if err := limits.ReserveMeasured(n); err != nil {
		return budgetRefusal(err)
	}
	return nil
}

// budgetRefusal maps the request budget's fixed categories onto privacy's
// stable errors: above the hard cap is 413, missing shared room is 503.
func budgetRefusal(err error) error {
	switch {
	case errors.Is(err, requestbudget.ErrOverHardCap):
		return payloadTooLargeError()
	case errors.Is(err, requestbudget.ErrNoSpace):
		return budgetUnavailableError()
	}
	return err
}

// collectJSONTexts returns every eligible decoded text in a Chat body in stable
// document order. Valid serialized tool arguments contribute their inner string
// values; invalid or incomplete arguments contribute the whole string as text.
func collectJSONTexts(raw []byte) ([]string, error) {
	return collectProtocolTexts(protocol.OpenAIChat, raw)
}

// collectProtocolTexts is the same stable collection for a native request body.
// The protocol selects semantic slots; a Chat body keeps its original path
// rules byte for byte. It allocates no edited output, only the collected text
// list.
func collectProtocolTexts(id protocol.ID, raw []byte) ([]string, error) {
	return collectProtocolTextsWithin(id, raw, requestbudget.Limits{}, walkOptions{})
}

// collectProtocolTextsWithin is collectProtocolTexts with the admitted decoded
// bound for the document. Collection does not edit bytes, so the bound only
// gates the input size.
func collectProtocolTextsWithin(id protocol.ID, raw []byte, limits requestbudget.Limits, opts walkOptions) ([]string, error) {
	if _, ok := protocol.Lookup(id); !ok {
		return nil, errInvalidJSON
	}
	if err := walkerReserve(limits, int64(len(raw))); err != nil {
		return nil, err
	}
	pass := &collectPass{}
	if _, _, err := walkJSONWithin(raw, pass, false, id, limits, opts); err != nil {
		return nil, err
	}
	return pass.texts, nil
}

// transformJSONTexts applies one precomputed result per collected text and
// returns the byte-preserving output.
func transformJSONTexts(raw []byte, plans []string) ([]byte, error) {
	return transformProtocolTexts(protocol.OpenAIChat, raw, plans)
}

// transformProtocolTexts applies one result per native collected text. It
// consumes exactly the collection's plan list, so a changed semantic profile
// fails instead of silently shifting plans onto different slots.
func transformProtocolTexts(id protocol.ID, raw []byte, plans []string) ([]byte, error) {
	return transformProtocolTextsWithin(id, raw, plans, requestbudget.Limits{}, walkOptions{})
}

// transformProtocolTextsWithin is transformProtocolTexts with the admitted
// decoded bound. Every written slice is admitted before it is appended, so the
// edited output is never built past the bound.
func transformProtocolTextsWithin(id protocol.ID, raw []byte, plans []string, limits requestbudget.Limits, opts walkOptions) ([]byte, error) {
	if _, ok := protocol.Lookup(id); !ok {
		return nil, errInvalidJSON
	}
	if err := walkerReserve(limits, int64(len(raw))); err != nil {
		return nil, err
	}
	pass := &transformPass{plans: plans}
	out, _, err := walkJSONWithin(raw, pass, false, id, limits, opts)
	if err != nil {
		return nil, err
	}
	if pass.index != len(plans) {
		return nil, errInvalidJSON
	}
	return out, nil
}

func walkJSON(raw []byte, pass jsonTextPass, inner bool, id protocol.ID) ([]byte, bool, error) {
	return walkJSONWithin(raw, pass, inner, id, requestbudget.Limits{}, walkOptions{})
}

func walkJSONWithin(raw []byte, pass jsonTextPass, inner bool, id protocol.ID, limits requestbudget.Limits, opts walkOptions) ([]byte, bool, error) {
	w := &jsonWalker{in: raw, limits: limits, id: id, opts: opts}
	i := w.skipWS(0)
	end, _, err := w.value(i, nil, 1, objectMeta{}, pass, inner)
	if err != nil {
		return nil, false, err
	}
	if w.skipWS(end) != len(w.in) {
		return nil, false, errInvalidJSON
	}
	if !w.changed {
		return w.in, false, nil
	}
	tail := len(w.in) - w.last
	if err := walkerReserve(w.limits, int64(w.out.Len()+tail)); err != nil {
		return nil, false, err
	}
	w.out.Write(w.in[w.last:])

	return w.out.Bytes(), true, nil
}

func (w *jsonWalker) skipWS(i int) int {
	for i < len(w.in) {
		switch w.in[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func (w *jsonWalker) value(i int, path []pathSegment, depth int, parentMeta objectMeta, pass jsonTextPass, inner bool) (int, bool, error) {
	if i >= len(w.in) {
		return i, false, errInvalidJSON
	}
	switch c := w.in[i]; c {
	case '{':
		meta := objectMeta{}
		if !inner && w.id == protocol.OpenAIChat && parentMeta.typ == "thinking" && isChatThinkingText(path) {
			meta.typ = parentMeta.typ
		}
		if !inner && objectMetaNeeded(w.id, path) {
			var err error
			meta, err = w.objectMetaAt(i, path)
			if err != nil {
				return i, false, err
			}
		}
		if !inner && jsonOpaqueObject(w.id, path, meta) {
			end, err := w.skipValue(i, depth)
			return end, false, err
		}
		if !inner && nativeArgumentsObject(w.id, path) {
			return w.object(i, path, depth, objectMeta{}, pass, true)
		}
		return w.object(i, path, depth, meta, pass, inner)
	case '[':
		return w.array(i, path, depth, parentMeta, pass, inner)
	case '"':
		return w.stringValue(i, path, parentMeta, pass, inner)
	case 't':
		if !bytes.HasPrefix(w.in[i:], []byte("true")) {
			return i, false, errInvalidJSON
		}
		return i + 4, false, nil
	case 'f':
		if !bytes.HasPrefix(w.in[i:], []byte("false")) {
			return i, false, errInvalidJSON
		}
		return i + 5, false, nil
	case 'n':
		if !bytes.HasPrefix(w.in[i:], []byte("null")) {
			return i, false, errInvalidJSON
		}
		return i + 4, false, nil
	default:
		if c == '-' || c >= '0' && c <= '9' {
			return scanJSONNumber(w.in, i)
		}
		return i, false, errInvalidJSON
	}
}

func (w *jsonWalker) object(i int, path []pathSegment, depth int, meta objectMeta, pass jsonTextPass, inner bool) (int, bool, error) {
	if depth > maxJSONWalkDepth {
		return i, false, errInvalidJSON
	}
	i = w.skipWS(i + 1)
	changed := false
	if i < len(w.in) && w.in[i] == '}' {
		return i + 1, false, nil
	}
	for {
		if i >= len(w.in) || w.in[i] != '"' {
			return i, false, errInvalidJSON
		}
		keyEnd, keyOK := scanJSONString(w.in, i)
		if !keyOK {
			return i, false, errInvalidJSON
		}
		var key string
		if err := json.Unmarshal(w.in[i:keyEnd], &key); err != nil {
			return i, false, errInvalidJSON
		}
		i = w.skipWS(keyEnd)
		if i >= len(w.in) || w.in[i] != ':' {
			return i, false, errInvalidJSON
		}
		i = w.skipWS(i + 1)
		child := appendKey(path, key)
		var childChanged bool
		var err error
		i, childChanged, err = w.value(i, child, depth+1, meta, pass, inner)
		if err != nil {
			return i, false, err
		}
		changed = changed || childChanged
		i = w.skipWS(i)
		if i < len(w.in) && w.in[i] == ',' {
			i = w.skipWS(i + 1)
			continue
		}
		if i < len(w.in) && w.in[i] == '}' {
			return i + 1, changed, nil
		}
		return i, false, errInvalidJSON
	}
}

func (w *jsonWalker) array(i int, path []pathSegment, depth int, meta objectMeta, pass jsonTextPass, inner bool) (int, bool, error) {
	if depth > maxJSONWalkDepth {
		return i, false, errInvalidJSON
	}
	i = w.skipWS(i + 1)
	changed := false
	if i < len(w.in) && w.in[i] == ']' {
		return i + 1, false, nil
	}
	for index := 0; ; index++ {
		var childChanged bool
		var err error
		i, childChanged, err = w.value(i, appendIndex(path, index), depth+1, meta, pass, inner)
		if err != nil {
			return i, false, err
		}
		changed = changed || childChanged
		i = w.skipWS(i)
		if i < len(w.in) && w.in[i] == ',' {
			i = w.skipWS(i + 1)
			continue
		}
		if i < len(w.in) && w.in[i] == ']' {
			return i + 1, changed, nil
		}
		return i, false, errInvalidJSON
	}
}

func (w *jsonWalker) stringValue(i int, path []pathSegment, meta objectMeta, pass jsonTextPass, inner bool) (int, bool, error) {
	end, ok := scanJSONString(w.in, i)
	if !ok {
		return i, false, errInvalidJSON
	}
	var s string
	if hasJSONEscape(w.in[i:end]) {
		if err := json.Unmarshal(w.in[i:end], &s); err != nil {
			return i, false, errInvalidJSON
		}
	} else {
		s = string(w.in[i+1 : end-1])
	}
	key := ""
	if len(path) > 0 && !path[len(path)-1].isIndex {
		key = path[len(path)-1].key
	}
	mode := jsonStringScan
	if !inner {
		if w.opts.vibeAttribution && w.id == protocol.OpenAIChat && isGeneratedVibeMetadataField(path) {
			mode = jsonStringOpaque
		} else {
			mode = jsonStringModeFor(w.id, path, key, meta)
		}
	}
	switch mode {
	case jsonStringOpaque:
		return end, false, nil
	case jsonStringArguments:
		return w.argumentsValue(i, end, s, pass)
	default:
		transformed, err := pass.Text(s)
		if err != nil {
			return i, false, err
		}
		if transformed == s {
			return end, false, nil
		}
		return w.writeStringEdit(i, end, transformed)
	}
}

func (w *jsonWalker) argumentsValue(start, end int, s string, pass jsonTextPass) (int, bool, error) {
	mark := pass.Mark()
	innerOut, innerChanged, err := walkJSONWithin([]byte(s), pass, true, w.id, w.limits, w.opts)
	if err != nil {
		if !errors.Is(err, errInvalidJSON) {
			return start, false, err
		}
		pass.Rollback(mark)
		transformed, textErr := pass.Text(s)
		if textErr != nil {
			return start, false, textErr
		}
		if transformed == s {
			return end, false, nil
		}
		return w.writeStringEdit(start, end, transformed)
	}
	if !innerChanged {
		return end, false, nil
	}
	return w.writeStringEdit(start, end, string(innerOut))
}

// writeStringEdit appends one edited string in place. The quoted replacement is
// measured before it is built and the running output is admitted before every
// write, so a replacement that would push the document past the admitted bound
// is refused instead of allocated. (The inner arguments walk uses its own
// buffer and plans; its final size is bounded by this document's bound because
// the outer edit is measured exactly here.)
func (w *jsonWalker) writeStringEdit(start, end int, transformed string) (int, bool, error) {
	quotedLen := requestbudget.JSONQuotedLen(transformed)
	if quotedLen < 0 {
		return start, false, errInvalidJSON
	}
	if start < w.last {
		return start, false, errInvalidJSON
	}
	if err := walkerReserve(w.limits, int64(w.out.Len()+(start-w.last)+quotedLen)); err != nil {
		return start, false, err
	}
	w.out.Write(w.in[w.last:start])
	quoted, err := quoteJSONStringWithin(transformed, quotedLen, walkerDocumentLimit(w.limits))
	if err != nil {
		return start, false, err
	}
	w.out.Write(quoted)
	w.last = end
	w.changed = true
	return end, true, nil
}

// objectMetaAt reads only the immediate string fields needed for path-scoped
// signed/reasoning and tool-name decisions. Other values are structurally
// skipped without changing them.
func (w *jsonWalker) objectMetaAt(i int, path []pathSegment) (objectMeta, error) {
	var meta objectMeta
	i = w.skipWS(i + 1)
	if i < len(w.in) && w.in[i] == '}' {
		return meta, nil
	}
	for {
		if i >= len(w.in) || w.in[i] != '"' {
			return meta, errInvalidJSON
		}
		keyEnd, ok := scanJSONString(w.in, i)
		if !ok {
			return meta, errInvalidJSON
		}
		var key string
		if err := json.Unmarshal(w.in[i:keyEnd], &key); err != nil {
			return meta, errInvalidJSON
		}
		i = w.skipWS(keyEnd)
		if i >= len(w.in) || w.in[i] != ':' {
			return meta, errInvalidJSON
		}
		i = w.skipWS(i + 1)
		if i < len(w.in) && w.in[i] == '"' {
			end, ok := scanJSONString(w.in, i)
			if !ok {
				return meta, errInvalidJSON
			}
			var value string
			if hasJSONEscape(w.in[i:end]) {
				if err := json.Unmarshal(w.in[i:end], &value); err != nil {
					return meta, errInvalidJSON
				}
			} else {
				value = string(w.in[i+1 : end-1])
			}
			switch key {
			case "role":
				meta.role = value
			case "type":
				meta.typ = value
			case "signature":
				meta.signature = value
			case "thoughtSignature", "thought_signature":
				meta.thoughtSignature = value
			case "encrypted_content":
				meta.encrypted = value
			case "data":
				meta.data = value
			}
			i = end
		} else {
			end, err := w.skipValue(i, 2)
			if err != nil {
				return meta, err
			}
			i = end
		}
		i = w.skipWS(i)
		if i < len(w.in) && w.in[i] == ',' {
			i = w.skipWS(i + 1)
			continue
		}
		if i < len(w.in) && w.in[i] == '}' {
			return meta, nil
		}
		return meta, errInvalidJSON
	}
}

func objectMetaNeeded(id protocol.ID, path []pathSegment) bool {
	if id == protocol.OpenAIChat {
		return chatObjectMetaNeeded(path)
	}
	return nativeObjectMetaNeeded(id, path)
}

func chatObjectMetaNeeded(path []pathSegment) bool {
	return isMessagesMessage(path) || isMessagesContentItem(path) || isToolCall(path) || isMessageReasoningDetail(path)
}

func (w *jsonWalker) skipValue(i, depth int) (int, error) {
	if i >= len(w.in) {
		return i, errInvalidJSON
	}
	switch c := w.in[i]; c {
	case '{':
		if depth > maxJSONWalkDepth {
			return i, errInvalidJSON
		}
		i = w.skipWS(i + 1)
		if i < len(w.in) && w.in[i] == '}' {
			return i + 1, nil
		}
		for {
			if i >= len(w.in) || w.in[i] != '"' {
				return i, errInvalidJSON
			}
			end, ok := scanJSONString(w.in, i)
			if !ok {
				return i, errInvalidJSON
			}
			i = w.skipWS(end)
			if i >= len(w.in) || w.in[i] != ':' {
				return i, errInvalidJSON
			}
			i = w.skipWS(i + 1)
			var err error
			i, err = w.skipValue(i, depth+1)
			if err != nil {
				return i, err
			}
			i = w.skipWS(i)
			if i < len(w.in) && w.in[i] == ',' {
				i = w.skipWS(i + 1)
				continue
			}
			if i < len(w.in) && w.in[i] == '}' {
				return i + 1, nil
			}
			return i, errInvalidJSON
		}
	case '[':
		if depth > maxJSONWalkDepth {
			return i, errInvalidJSON
		}
		i = w.skipWS(i + 1)
		if i < len(w.in) && w.in[i] == ']' {
			return i + 1, nil
		}
		for {
			var err error
			i, err = w.skipValue(i, depth+1)
			if err != nil {
				return i, err
			}
			i = w.skipWS(i)
			if i < len(w.in) && w.in[i] == ',' {
				i = w.skipWS(i + 1)
				continue
			}
			if i < len(w.in) && w.in[i] == ']' {
				return i + 1, nil
			}
			return i, errInvalidJSON
		}
	case '"':
		end, ok := scanJSONString(w.in, i)
		if !ok {
			return i, errInvalidJSON
		}
		return end, nil
	case 't':
		if bytes.HasPrefix(w.in[i:], []byte("true")) {
			return i + 4, nil
		}
	case 'f':
		if bytes.HasPrefix(w.in[i:], []byte("false")) {
			return i + 5, nil
		}
	case 'n':
		if bytes.HasPrefix(w.in[i:], []byte("null")) {
			return i + 4, nil
		}
	default:
		if c == '-' || c >= '0' && c <= '9' {
			end, _, err := scanJSONNumber(w.in, i)
			return end, err
		}
	}
	return i, errInvalidJSON
}

func scanJSONString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	for j := i + 1; j < len(b); j++ {
		c := b[j]
		if c == '"' {
			return j + 1, true
		}
		if c < 0x20 {
			return i, false
		}
		if c != '\\' {
			continue
		}
		j++
		if j >= len(b) {
			return i, false
		}
		switch b[j] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			if j+4 >= len(b) {
				return i, false
			}
			for k := 1; k <= 4; k++ {
				if !isHexByte(b[j+k]) {
					return i, false
				}
			}
			j += 4
		default:
			return i, false
		}
	}
	return i, false
}

func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func hasJSONEscape(b []byte) bool {
	return bytes.IndexByte(b, '\\') >= 0
}

func scanJSONNumber(b []byte, i int) (int, bool, error) {
	start := i
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return start, false, errInvalidJSON
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return start, false, errInvalidJSON
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return start, false, errInvalidJSON
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return start, false, errInvalidJSON
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i, true, nil
}

func quoteJSONString(s string) ([]byte, error) {
	n := jsonQuotedLen(s)
	if n < 0 || n > jsonstrict.MaxBytes {
		return nil, payloadTooLargeError()
	}
	return quoteJSONStringWithin(s, n, jsonstrict.MaxBytes)
}

// quoteJSONStringWithin encodes one already-measured string under the admitted
// document bound. quotedLen is the exact length JSONQuotedLen returned, so the
// buffer is sized once and the encoder never needs to grow it. A negative or
// over-budget length is refused before allocating.
func quoteJSONStringWithin(s string, quotedLen int, limit int64) ([]byte, error) {
	if quotedLen < 0 || int64(quotedLen) > leafDocumentLimit(limit) {
		return nil, payloadTooLargeError()
	}
	var b bytes.Buffer
	b.Grow(quotedLen)
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, errInvalidJSON
	}
	out := b.Bytes()
	return out[:len(out)-1], nil // drop the encoder's newline
}

// jsonQuotedLen is the exact encoding/json length for a valid UTF-8 string with
// escapeHTML disabled. It is used to reject final expansion before allocation.
func jsonQuotedLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			n += 2
			i++
		case c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
			n += 2
			i++
		case c < 0x20:
			n += 6
			i++
		case c < utf8.RuneSelf:
			n++
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				return -1
			}
			if r == '\u2028' || r == '\u2029' {
				n += 6
			} else {
				n += size
			}
			i += size
		}
	}
	return n
}

// unitReplacement is one selected mask edit inside a decoded text.
type unitReplacement struct {
	start, end int
	value      string
}

func applyUnitReplacements(text string, replacements []unitReplacement) (string, error) {
	return applyUnitReplacementsWithin(text, replacements, 0, nil, 0)
}

// applyUnitReplacementsWithin is applyUnitReplacements with the admitted decoded
// bound and the request's shared reservation. The exact replacement length is
// computed first; base is the cumulative byte length of the plans already built
// for this request, so the hold covers the largest plan representation instead
// of charging each plan again. The bound and the shared reservation are both
// checked before the builder allocates, so an insufficient budget fails closed
// instead of first building a larger string.
func applyUnitReplacementsWithin(text string, replacements []unitReplacement, limit int64, hold *requestbudget.Hold, base int64) (string, error) {
	if len(replacements) == 0 {
		return text, nil
	}
	newLen := len(text)
	lastEnd := 0
	for _, r := range replacements {
		if r.start < lastEnd || r.end < r.start || r.end > len(text) {
			return "", errInvalidJSON
		}
		newLen += len(r.value) - (r.end - r.start)
		if int64(newLen) > leafDocumentLimit(limit) {
			return "", payloadTooLargeError()
		}
		lastEnd = r.end
	}
	total := base + int64(newLen)
	if total < base || total > leafDocumentLimit(limit) {
		return "", payloadTooLargeError()
	}
	if hold != nil {
		if err := hold.ReserveRepresentation(total); err != nil {
			return "", budgetRefusal(err)
		}
	}
	var b strings.Builder
	b.Grow(newLen)
	last := 0
	for _, r := range replacements {
		b.WriteString(text[last:r.start])
		b.WriteString(r.value)
		last = r.end
	}
	b.WriteString(text[last:])
	return b.String(), nil
}
