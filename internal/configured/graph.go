// Package configured compiles the immutable routing authority without I/O.
package configured

import (
	"net"
	"regexp"
	"sort"
	"strconv"
	"unicode/utf8"

	"sluice/internal/protocol"
)

type RequestContext struct {
	EndpointID, Resource string
	Protocol             protocol.ID
	Stream               bool
}
type Error struct{ Code, Path, Reason string }

func (e *Error) Error() string {
	if e.Path != "" {
		return e.Code + ": " + e.Path + ": " + e.Reason
	}
	return e.Code
}
func failure(code string) error { return &Error{Code: code} }

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func text(s string) bool {
	if len(s) < 1 || len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return false
		}
	}
	return true
}

func listener(s string) (int, bool) {
	h, p, e := net.SplitHostPort(s)
	n, e2 := strconv.Atoi(p)
	return n, e == nil && e2 == nil && h == "127.0.0.1" && n >= 1024 && n <= 65535 && strconv.Itoa(n) == p
}

func sortedValues[T any](m map[string]T) []T {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]T, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}
