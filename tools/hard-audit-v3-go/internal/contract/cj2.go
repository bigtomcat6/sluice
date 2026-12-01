package contract

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"unicode/utf8"
)

const MaxUint = uint64(9007199254740991)

type Limits struct{ Bytes, Depth, StringBytes int }

var (
	DocumentLimits = Limits{2097152, 32, 262144}
	WireLimits     = Limits{3145728, 32, 349528}
	ManifestLimits = Limits{65536, 32, 262144}
	ReportLimits   = Limits{65536, 32, 262144}
)

type Value struct {
	tag uint8
	u   uint64
	b   bool
	s   string
	a   []Value
	o   map[string]Value
}

func NullValue() Value                           { return Value{tag: 1} }
func BoolValue(b bool) Value                     { return Value{tag: 2, b: b} }
func UintValue(u uint64) Value                   { return Value{tag: 3, u: u} }
func StringValue(s string) Value                 { return Value{tag: 4, s: s} }
func ArrayValue(a []Value) Value                 { v := Value{tag: 5, a: a}; return v.clone() }
func ObjectValue(o map[string]Value) Value       { v := Value{tag: 6, o: o}; return v.clone() }
func (v Value) IsNull() bool                     { return v.tag == 1 }
func (v Value) Bool() (bool, bool)               { return v.b, v.tag == 2 }
func (v Value) Uint() (uint64, bool)             { return v.u, v.tag == 3 }
func (v Value) String() (string, bool)           { return v.s, v.tag == 4 }
func (v Value) Array() ([]Value, bool)           { return v.clone().a, v.tag == 5 }
func (v Value) Object() (map[string]Value, bool) { return v.clone().o, v.tag == 6 }
func (v Value) Get(k string) (Value, bool)       { x, ok := v.o[k]; return x.clone(), ok && v.tag == 6 }
func (v Value) clone() Value {
	if v.tag == 5 {
		a := make([]Value, len(v.a))
		for i, x := range v.a {
			a[i] = x.clone()
		}
		v.a = a
	}
	if v.tag == 6 {
		o := make(map[string]Value, len(v.o))
		for k, x := range v.o {
			o[k] = x.clone()
		}
		v.o = o
	}
	return v
}

// The lexical pass runs before Decoder can allocate strings or repair UTF-8.
// It bounds decoded string bytes (including keys), numbers and container depth.
func scanCJ2(raw []byte, l Limits) Code {
	if l.Bytes < 0 || l.Depth < 1 || l.Depth > 32 || l.StringBytes < 0 || len(raw) > l.Bytes {
		return EBounds
	}
	if !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		return ECanonical
	}
	depth := 0
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		switch {
		case ch == '"':
			n := 0
			closed := false
			for i++; i < len(raw); i++ {
				ch = raw[i]
				if ch == '"' {
					closed = true
					break
				}
				if ch < 32 {
					return ECanonical
				}
				if ch == '\\' {
					i++
					if i >= len(raw) {
						return ECanonical
					}
					switch raw[i] {
					case '"', '\\', 'b', 'f', 'n', 'r', 't':
						n++
					case 'u':
						if i+4 >= len(raw) || raw[i+1] != '0' || raw[i+2] != '0' {
							return ECanonical
						}
						hi, lo := hexNibble(raw[i+3]), hexNibble(raw[i+4])
						if hi < 0 || lo < 0 {
							return ECanonical
						}
						c := hi*16 + lo
						if c >= 32 || c == 8 || c == 9 || c == 10 || c == 12 || c == 13 {
							return ECanonical
						}
						i += 4
						n++
					default:
						return ECanonical
					}
				} else {
					n++
				}
				if n > l.StringBytes {
					return EBounds
				}
			}
			if !closed {
				return ECanonical
			}
		case ch == '[' || ch == '{':
			if depth >= l.Depth {
				return EBounds
			}
			depth++
		case ch == ']' || ch == '}':
			depth--
			if depth < 0 {
				return ECanonical
			}
		case ch >= '0' && ch <= '9':
			start := i
			for i+1 < len(raw) && raw[i+1] >= '0' && raw[i+1] <= '9' {
				i++
			}
			if i > start && raw[start] == '0' {
				return ECanonical
			}
			if i-start+1 > 16 {
				return EBounds
			}
			n, err := strconv.ParseUint(string(raw[start:i+1]), 10, 64)
			if err != nil || n > MaxUint {
				return EBounds
			}
			if i+1 < len(raw) && (raw[i+1] == '.' || raw[i+1] == 'e' || raw[i+1] == 'E') {
				return ECanonical
			}
		case ch == ' ' || ch == '\n' || ch == '\r' || ch == '\t' || ch == '-' || ch == '+':
			return ECanonical
		}
	}
	return ""
}
func hexNibble(b byte) int {
	if b >= '0' && b <= '9' {
		return int(b - '0')
	}
	if b >= 'a' && b <= 'f' {
		return int(b-'a') + 10
	}
	return -1
}

func ParseCJ2(raw []byte, l Limits) (Value, Code) {
	if c := scanCJ2(raw, l); c != "" {
		return Value{}, c
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, c := readValue(d, 0, l)
	if c != "" {
		return Value{}, c
	}
	if _, err := d.Token(); err != io.EOF {
		return Value{}, ECanonical
	}
	encoded, c := EncodeCJ2(v, l)
	if c != "" {
		return Value{}, c
	}
	if !bytes.Equal(encoded, raw) {
		return Value{}, ECanonical
	}
	return v, ""
}
func readValue(d *json.Decoder, depth int, l Limits) (Value, Code) {
	if depth > l.Depth {
		return Value{}, EBounds
	}
	tok, err := d.Token()
	if err != nil {
		return Value{}, ECanonical
	}
	switch x := tok.(type) {
	case nil:
		return NullValue(), ""
	case bool:
		return BoolValue(x), ""
	case string:
		return StringValue(x), ""
	case json.Number:
		n, err := strconv.ParseUint(string(x), 10, 64)
		if err != nil {
			return Value{}, ECanonical
		}
		if n > MaxUint {
			return Value{}, EBounds
		}
		return UintValue(n), ""
	case json.Delim:
		if depth >= l.Depth {
			return Value{}, EBounds
		}
		if x == '[' {
			a := []Value{}
			for d.More() {
				v, c := readValue(d, depth+1, l)
				if c != "" {
					return Value{}, c
				}
				a = append(a, v)
			}
			close, err := d.Token()
			if err != nil || close != json.Delim(']') {
				return Value{}, ECanonical
			}
			return Value{tag: 5, a: a}, ""
		}
		if x == '{' {
			o := map[string]Value{}
			for d.More() {
				tok, err := d.Token()
				if err != nil {
					return Value{}, ECanonical
				}
				k, ok := tok.(string)
				if !ok {
					return Value{}, ECanonical
				}
				if _, duplicate := o[k]; duplicate {
					return Value{}, ECanonical
				}
				v, c := readValue(d, depth+1, l)
				if c != "" {
					return Value{}, c
				}
				o[k] = v
			}
			close, err := d.Token()
			if err != nil || close != json.Delim('}') {
				return Value{}, ECanonical
			}
			return Value{tag: 6, o: o}, ""
		}
	}
	return Value{}, ECanonical
}

type cjEncoder struct {
	out    []byte
	limits Limits
}

func (e *cjEncoder) put(s string) Code {
	if len(s) > e.limits.Bytes-len(e.out) {
		return EBounds
	}
	e.out = append(e.out, s...)
	return ""
}
func (e *cjEncoder) text(s string) Code {
	if len(s) > e.limits.StringBytes {
		return EBounds
	}
	if !utf8.ValidString(s) {
		return ECanonical
	}
	if c := e.put(`"`); c != "" {
		return c
	}
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 32 && ch != '"' && ch != '\\' {
			continue
		}
		if c := e.put(s[start:i]); c != "" {
			return c
		}
		var escaped string
		switch ch {
		case '"':
			escaped = `\"`
		case '\\':
			escaped = `\\`
		case 8:
			escaped = `\b`
		case 9:
			escaped = `\t`
		case 10:
			escaped = `\n`
		case 12:
			escaped = `\f`
		case 13:
			escaped = `\r`
		default:
			escaped = `\u00` + string([]byte{"0123456789abcdef"[ch>>4], "0123456789abcdef"[ch&15]})
		}
		if c := e.put(escaped); c != "" {
			return c
		}
		start = i + 1
	}
	if c := e.put(s[start:]); c != "" {
		return c
	}
	return e.put(`"`)
}
func (e *cjEncoder) value(v Value, depth int) Code {
	if depth > e.limits.Depth {
		return EBounds
	}
	switch v.tag {
	case 1:
		return e.put("null")
	case 2:
		if v.b {
			return e.put("true")
		}
		return e.put("false")
	case 3:
		if v.u > MaxUint {
			return EBounds
		}
		return e.put(strconv.FormatUint(v.u, 10))
	case 4:
		return e.text(v.s)
	case 5, 6:
		if depth >= e.limits.Depth {
			return EBounds
		}
		if v.tag == 5 {
			if c := e.put("["); c != "" {
				return c
			}
			for i, x := range v.a {
				if i > 0 {
					if c := e.put(","); c != "" {
						return c
					}
				}
				if c := e.value(x, depth+1); c != "" {
					return c
				}
			}
			return e.put("]")
		}
		// Even the minimum encoding must fit before allocating the key sort slice.
		if len(v.o) > (e.limits.Bytes-len(e.out))/5 {
			return EBounds
		}
		keys := make([]string, 0, len(v.o))
		for k := range v.o {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if c := e.put("{"); c != "" {
			return c
		}
		for i, k := range keys {
			if i > 0 {
				if c := e.put(","); c != "" {
					return c
				}
			}
			if c := e.text(k); c != "" {
				return c
			}
			if c := e.put(":"); c != "" {
				return c
			}
			if c := e.value(v.o[k], depth+1); c != "" {
				return c
			}
		}
		return e.put("}")
	}
	return ECanonical
}
func EncodeCJ2(v Value, l Limits) ([]byte, Code) {
	if l.Bytes < 0 || l.Depth < 1 || l.Depth > 32 || l.StringBytes < 0 {
		return nil, EBounds
	}
	e := cjEncoder{limits: l}
	if c := e.value(v, 0); c != "" {
		return nil, c
	}
	return e.out, ""
}
