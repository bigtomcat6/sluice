package jsonstrict

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// NumberInZeroToTwo checks the configured temperature range exactly, without
// float rounding, underflow or allocating a power of ten for an untrusted
// exponent. It never rewrites the wire literal. Work is linear in literal size.
func NumberInZeroToTwo(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !json.Valid(raw) || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return false
	}
	s := string(raw)
	negative := s[0] == '-'
	if negative {
		s = s[1:]
	}
	mantissa, exponent, _ := strings.Cut(strings.ToLower(s), "e")
	point := strings.IndexByte(mantissa, '.')
	if point < 0 {
		point = len(mantissa)
	}
	digits := strings.ReplaceAll(mantissa, ".", "")
	nonzero := strings.TrimLeft(digits, "0")
	if nonzero == "" {
		return true
	} // Includes negative zero, regardless of exponent.
	if negative {
		return false
	}
	shift := 0
	if exponent != "" {
		var err error
		shift, err = strconv.Atoi(exponent)
		if err != nil {
			return exponent[0] == '-'
		} // Valid JSON: only exponent overflow remains.
		if shift > len(raw)+2 {
			return false
		}
		if shift < -len(raw)-2 {
			return true
		}
	}
	// Position of the decimal point relative to the first nonzero digit.
	order := point - (len(digits) - len(nonzero)) + shift
	if order < 1 {
		return true
	}
	if order > 1 || nonzero[0] > '2' {
		return false
	}
	return nonzero[0] < '2' || strings.TrimRight(nonzero[1:], "0") == ""
}
