package jsonstrict

import (
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// byteScanner validates one JSON document and tracks the same aggregate
// member and token budgets as the legacy token walk. Only object keys are
// decoded into strings; scalar values are validated in place, so a large
// message body is never allocated.
type byteScanner struct {
	raw     []byte
	pos     int
	limits  scanLimits
	members int
	tokens  int
	keyBuf  []byte
	// intern reuses the strings for the small, repeated key names that dominate
	// chat bodies. It is capped so an adversarial body of unique keys cannot
	// turn the cache into an unbounded retained allocation.
	intern map[string]string
}

const (
	maxInlineKeys = 8
	// maxInternedKeyLength and maxInternedKeys bound the retained intern cache.
	maxInternedKeyLength = 64
	maxInternedKeys      = 1024
)

// keySet tracks the decoded keys of one object. Chat objects rarely hold more
// than a handful of keys, so an inline array avoids the map allocation the
// legacy scanner made for every object; larger objects spill to a map.
type keySet struct {
	keys     [maxInlineKeys]string
	n        int
	overflow map[string]struct{}
}

func (k *keySet) containsOrAdd(key string) bool {
	if k.overflow == nil {
		for i := 0; i < k.n; i++ {
			if k.keys[i] == key {
				return true
			}
		}
		if k.n < len(k.keys) {
			k.keys[k.n] = key
			k.n++
			return false
		}
		k.overflow = make(map[string]struct{}, 2*maxInlineKeys)
		for i := 0; i < k.n; i++ {
			k.overflow[k.keys[i]] = struct{}{}
		}
	}
	if _, duplicate := k.overflow[key]; duplicate {
		return true
	}
	k.overflow[key] = struct{}{}
	return false
}

// value consumes one value token. The token budget is charged before the
// token is inspected, matching the legacy decoder's accounting even when the
// token itself is malformed.
func (s *byteScanner) value(depth int) error {
	if err := s.beginToken(); err != nil {
		return err
	}
	return s.container(depth)
}

// memberValue consumes the colon and value after an object key. The legacy
// Token call charges one token for that whole step, so the budget must be
// checked before the colon is validated.
func (s *byteScanner) memberValue(depth int) error {
	if err := s.beginToken(); err != nil {
		return err
	}
	if s.pos >= len(s.raw) || s.raw[s.pos] != ':' {
		return errSyntax
	}
	s.pos++
	s.skipSpace()
	if s.pos >= len(s.raw) {
		return errSyntax
	}
	return s.container(depth)
}

func (s *byteScanner) beginToken() error {
	s.tokens++
	if s.tokens > s.limits.tokens {
		return ErrTooLarge
	}
	s.skipSpace()
	if s.pos >= len(s.raw) {
		return errSyntax
	}
	return nil
}

// more mirrors json.Decoder.More: skip whitespace, then report whether the
// next byte could still belong to the current container. A closing delimiter
// for the wrong container is left for the closing-token check to reject.
func (s *byteScanner) more() bool {
	s.skipSpace()
	return s.pos < len(s.raw) && s.raw[s.pos] != '}' && s.raw[s.pos] != ']'
}

func (s *byteScanner) skipSpace() {
	for s.pos < len(s.raw) {
		switch s.raw[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return
		}
	}
}

func (s *byteScanner) container(depth int) error {
	c := s.raw[s.pos]
	switch c {
	case '{':
		s.pos++
		if depth > s.limits.depth {
			return ErrTooDeep
		}
		return s.object(depth)
	case '[':
		s.pos++
		if depth > s.limits.depth {
			return ErrTooDeep
		}
		return s.array(depth)
	case '"':
		_, _, _, err := s.scanString()
		return err
	case 't':
		return s.literal("true")
	case 'f':
		return s.literal("false")
	case 'n':
		return s.literal("null")
	case '-':
		return s.number()
	default:
		if c >= '0' && c <= '9' {
			return s.number()
		}
		return errSyntax
	}
}

func (s *byteScanner) object(depth int) error {
	var seen keySet
	first := true
	for s.more() {
		if err := s.beginToken(); err != nil {
			return err
		}
		if !first {
			if s.raw[s.pos] != ',' {
				return errSyntax
			}
			s.pos++
			s.skipSpace()
			if s.pos >= len(s.raw) {
				return errSyntax
			}
		}
		key, err := s.key()
		if err != nil {
			return err
		}
		s.members++
		if s.members > s.limits.members {
			return ErrTooLarge
		}
		if seen.containsOrAdd(key) {
			return ErrDuplicateKey
		}
		if err := s.memberValue(depth + 1); err != nil {
			return err
		}
		first = false
	}
	if err := s.beginToken(); err != nil {
		return err
	}
	if s.raw[s.pos] != '}' {
		return errSyntax
	}
	s.pos++
	return nil
}

func (s *byteScanner) array(depth int) error {
	first := true
	for s.more() {
		if err := s.beginToken(); err != nil {
			return err
		}
		if !first {
			if s.raw[s.pos] != ',' {
				return errSyntax
			}
			s.pos++
			s.skipSpace()
			if s.pos >= len(s.raw) {
				return errSyntax
			}
		}
		if err := s.container(depth + 1); err != nil {
			return err
		}
		first = false
	}
	if err := s.beginToken(); err != nil {
		return err
	}
	if s.raw[s.pos] != ']' {
		return errSyntax
	}
	s.pos++
	return nil
}

func (s *byteScanner) literal(want string) error {
	if len(s.raw)-s.pos < len(want) {
		return errSyntax
	}
	for i := 0; i < len(want); i++ {
		if s.raw[s.pos+i] != want[i] {
			return errSyntax
		}
	}
	s.pos += len(want)
	return nil
}

// number validates one JSON number without converting it, so an attacker's
// long or extreme literal never passes through a float.
func (s *byteScanner) number() error {
	if s.raw[s.pos] == '-' {
		s.pos++
		if s.pos >= len(s.raw) {
			return errSyntax
		}
	}
	switch c := s.raw[s.pos]; {
	case c == '0':
		// A leading zero is a complete integer part; following digits are a
		// separate (invalid or trailing) token, exactly as the stdlib scanner
		// treats them.
		s.pos++
	case c >= '1' && c <= '9':
		s.pos++
		s.skipDigits()
	default:
		return errSyntax
	}
	if s.pos < len(s.raw) && s.raw[s.pos] == '.' {
		s.pos++
		if s.pos >= len(s.raw) || !isDigit(s.raw[s.pos]) {
			return errSyntax
		}
		s.skipDigits()
	}
	if s.pos < len(s.raw) && (s.raw[s.pos] == 'e' || s.raw[s.pos] == 'E') {
		s.pos++
		if s.pos < len(s.raw) && (s.raw[s.pos] == '+' || s.raw[s.pos] == '-') {
			s.pos++
		}
		if s.pos >= len(s.raw) || !isDigit(s.raw[s.pos]) {
			return errSyntax
		}
		s.skipDigits()
	}
	return nil
}

func (s *byteScanner) skipDigits() {
	for s.pos < len(s.raw) && isDigit(s.raw[s.pos]) {
		s.pos++
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// scanString consumes one quoted string and returns the content bounds. It
// validates JSON string syntax and escapes but never decodes a value.
func (s *byteScanner) scanString() (start, end int, escaped bool, err error) {
	s.pos++ // opening quote
	start = s.pos
	for s.pos < len(s.raw) {
		c := s.raw[s.pos]
		switch {
		case c == '"':
			end = s.pos
			s.pos++
			return start, end, escaped, nil
		case c == '\\':
			escaped = true
			s.pos++
			if s.pos >= len(s.raw) {
				return 0, 0, false, errSyntax
			}
			switch s.raw[s.pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				s.pos++
			case 'u':
				if s.pos+4 >= len(s.raw) {
					return 0, 0, false, errSyntax
				}
				for i := s.pos + 1; i <= s.pos+4; i++ {
					if !isHex(s.raw[i]) {
						return 0, 0, false, errSyntax
					}
				}
				s.pos += 5
			default:
				return 0, 0, false, errSyntax
			}
		case c < 0x20:
			return 0, 0, false, errSyntax
		default:
			s.pos++
		}
	}
	return 0, 0, false, errSyntax
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// key consumes one object key string and returns the decoded key. The decoded
// form is compared with the same rules as encoding/json: unpaired surrogates
// and invalid UTF-8 bytes both become U+FFFD.
func (s *byteScanner) key() (string, error) {
	if s.pos >= len(s.raw) || s.raw[s.pos] != '"' {
		return "", errSyntax
	}
	start, end, escaped, err := s.scanString()
	if err != nil {
		return "", err
	}
	content := s.raw[start:end]
	if !escaped && utf8.Valid(content) {
		return s.internKey(content), nil
	}
	s.keyBuf = appendDecodedString(s.keyBuf[:0], content)
	return s.internKey(s.keyBuf), nil
}

func (s *byteScanner) internKey(decoded []byte) string {
	if len(decoded) <= maxInternedKeyLength && s.intern != nil {
		// A map lookup with a string([]byte) conversion is allocation-free;
		// only a first occurrence copies the key into an owned string.
		if key, ok := s.intern[string(decoded)]; ok {
			return key
		}
	}
	key := string(decoded)
	if len(decoded) <= maxInternedKeyLength && len(s.intern) < maxInternedKeys {
		if s.intern == nil {
			s.intern = make(map[string]string)
		}
		s.intern[key] = key
	}
	return key
}

func appendDecodedString(dst, src []byte) []byte {
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\\':
			i++
			switch src[i] {
			case '"', '\\', '/':
				dst = append(dst, src[i])
				i++
			case 'b':
				dst = append(dst, '\b')
				i++
			case 'f':
				dst = append(dst, '\f')
				i++
			case 'n':
				dst = append(dst, '\n')
				i++
			case 'r':
				dst = append(dst, '\r')
				i++
			case 't':
				dst = append(dst, '\t')
				i++
			case 'u':
				r := decodeHex4(src[i+1 : i+5])
				i += 5
				if utf16.IsSurrogate(r) {
					pair := unicode.ReplacementChar
					if i+6 <= len(src) && src[i] == '\\' && src[i+1] == 'u' {
						pair = utf16.DecodeRune(r, decodeHex4(src[i+2:i+6]))
					}
					if pair != unicode.ReplacementChar {
						dst = utf8.AppendRune(dst, pair)
						i += 6
						continue
					}
					r = unicode.ReplacementChar
				}
				dst = utf8.AppendRune(dst, r)
			}
		case c < utf8.RuneSelf:
			dst = append(dst, c)
			i++
		default:
			r, size := utf8.DecodeRune(src[i:])
			if r == utf8.RuneError && size == 1 {
				dst = utf8.AppendRune(dst, unicode.ReplacementChar)
				i++
				continue
			}
			dst = append(dst, src[i:i+size]...)
			i += size
		}
	}
	return dst
}

func decodeHex4(b []byte) rune {
	var r rune
	for _, c := range b[:4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c = c - 'a' + 10
		default:
			c = c - 'A' + 10
		}
		r = r<<4 | rune(c)
	}
	return r
}
