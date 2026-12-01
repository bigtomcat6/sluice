// Adapted from magpie's internal/redact/shape.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes use this package's instance key,
// preserve a separate shape domain, reject identical or colliding outputs,
// and return an eligible/fallback signal instead of consulting a global value
// map. The reference's mutable shape registry and restore helpers were not
// copied.
package privacy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	shapeDomain    = "modelrouter/privacy-shape/v1"
	minShape       = 8
	maxShape       = 4096
	minShapeRandom = 6
)

// keyPrefixes name a key's kind across more than one part and are kept as
// written. keyHead keeps one part of a few letters.
var keyPrefixes = []string{
	"sk-ant-api03-",
	"sk-ant-oat01-",
	"sk-ant-admin01-",
	"sk-proj-",
	"sk-svcacct-",
	"sk-or-v1-",
	"github_pat_",
}

// namedValue is a name before = or : and the value after it.
var namedValue = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*[ \t]*[=:][ \t]*()`)

func keyHead(v string) string {
	for _, p := range keyPrefixes {
		if strings.HasPrefix(v, p) {
			return p
		}
	}
	if strings.HasPrefix(v, "AKIA") || strings.HasPrefix(v, "ASIA") {
		return v[:4]
	}
	for i := 0; i < len(v) && i <= 4; i++ {
		c := v[i]
		if (c == '-' || c == '_') && i > 0 {
			return v[:i+1]
		}
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			break
		}
	}
	return ""
}

func splitName(v string) (name, key string) {
	if m := namedValue.FindStringSubmatchIndex(v); m != nil {
		return v[:m[2]], v[m[2]:]
	}
	return "", v
}

func shapeByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
}

func (s *TokenStore) shapeSeed(kind, value string) []byte {
	if s.shapeSeedOverride != nil {
		return s.shapeSeedOverride(kind, value)
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(shapeDomain))
	mac.Write([]byte{0})
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

// shapeReplacement returns (formatted, true, nil) only when the value is an
// eligible secret. A false eligibility signal means normal placeholder
// fallback. An identical or otherwise impossible shape is an error.
func (s *TokenStore) shapeReplacement(kind, value string) (string, bool, error) {
	if isPersonalKind(kind) || kind == "TERM" || len(value) < minShape || len(value) > maxShape {
		return "", false, nil
	}
	name, key := splitName(value)
	if len(key) < minShape || len(key) > maxShape || !utf8.ValidString(key) {
		return "", false, nil
	}
	for i := 0; i < len(key); i++ {
		if !shapeByte(key[i]) {
			return "", false, nil
		}
	}
	formatted, eligible, err := shapeValueFromSeed(key, s.shapeSeed(kind, key))
	if err != nil || !eligible {
		return "", false, err
	}
	return name + formatted, true, nil
}

// shapeValueFromSeed is the deterministic formatter. It preserves the vendor
// head, total length, separators, and eligible character classes. At least six
// positions must be replaceable.
func shapeValueFromSeed(value string, seed []byte) (string, bool, error) {
	if len(value) < minShape || len(value) > maxShape || !utf8.ValidString(value) {
		return "", false, nil
	}
	for i := 0; i < len(value); i++ {
		if !shapeByte(value[i]) {
			return "", false, nil
		}
	}
	head := keyHead(value)
	rest := value[len(head):]

	hexLower, hexUpper := true, true
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c >= '0' && c <= '9', c == '-' || c == '_' || c == '.':
		case c >= 'a' && c <= 'f':
			hexUpper = false
		case c >= 'A' && c <= 'F':
			hexLower = false
		default:
			hexLower, hexUpper = false, false
		}
	}

	var stream []byte
	n := uint64(0)
	next := func(k int) byte {
		if len(stream) == 0 {
			mac := hmac.New(sha256.New, seed)
			var counter [8]byte
			binary.BigEndian.PutUint64(counter[:], n)
			n++
			mac.Write(counter[:])
			stream = mac.Sum(nil)
		}
		b := stream[0]
		stream = stream[1:]
		return b % byte(k)
	}

	const (
		upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
		lower = "abcdefghijklmnopqrstuvwxyz"
		digit = "0123456789"
	)
	out := make([]byte, 0, len(value))
	out = append(out, head...)
	made := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		set := ""
		switch {
		case c == '-' || c == '_' || c == '.':
			out = append(out, c)
			continue
		case hexLower:
			set = digit + "abcdef"
		case hexUpper:
			set = digit + "ABCDEF"
		case c >= 'A' && c <= 'Z':
			set = upper
		case c >= 'a' && c <= 'z':
			set = lower
		default:
			set = digit
		}
		made++
		out = append(out, set[next(len(set))])
	}
	if made < minShapeRandom {
		return "", false, nil
	}
	formatted := string(out)
	if formatted == value {
		return "", false, invalidError()
	}
	return formatted, true, nil
}
