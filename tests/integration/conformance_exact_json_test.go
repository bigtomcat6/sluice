package integration

// Exact JSON value loading and comparison for the scoped format-2 decision
// corpus. encoding/json is deliberately not used for the value tree: it
// collapses duplicate object members and loses numeric spelling, while format-2
// expectations are complete client values. See docs/protocol-conformance.md,
// "Exact format-2 comparison".

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	exactJSONMaxDepth = 128
	exactJSONMaxNodes = 2_000_000
)

type exactJSONKind int

const (
	exactJSONNull exactJSONKind = iota
	exactJSONBool
	exactJSONNumber
	exactJSONString
	exactJSONArray
	exactJSONObject
)

// exactJSONValue is one parsed JSON value. Object member order is insignificant;
// array order and every native JSON type are preserved.
type exactJSONValue struct {
	kind    exactJSONKind
	boolean bool
	number  exactNumber
	text    string
	array   []exactJSONValue
	object  map[string]exactJSONValue
}

// exactJSONNumber keeps a canonical lossless decimal form: sign, significant
// digits without leading or trailing zeros, and the base-10 exponent of the
// last digit. Numbers equal exactly when their decimal values are equal.
type exactNumber struct {
	negative bool
	digits   string
	exponent int64
}

func (n exactNumber) equal(other exactNumber) bool {
	return n.negative == other.negative && n.digits == other.digits && n.exponent == other.exponent
}

func (n exactNumber) text() string {
	form := n.digits
	if n.exponent != 0 {
		form += "e" + strconv.FormatInt(n.exponent, 10)
	}
	if n.negative {
		form = "-" + form
	}
	return form
}

// parseExactConformanceJSON strictly parses one JSON document. Invalid UTF-8,
// duplicate object keys at any depth, a number outside the signed 64-bit
// exponent range, and trailing tokens are rejected. A zero value is only
// returned for the JSON literal null; callers must check ok.
func parseExactConformanceJSON(raw []byte) (exactJSONValue, error) {
	if !utf8.Valid(raw) {
		return exactJSONValue{}, errors.New("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	parser := exactJSONParser{decoder: decoder}
	value, err := parser.parseValue(0)
	if err != nil {
		return exactJSONValue{}, err
	}
	if err := parser.expectEOF(); err != nil {
		return exactJSONValue{}, err
	}
	return value, nil
}

type exactJSONParser struct {
	decoder *json.Decoder
	nodes   int
}

func (p *exactJSONParser) parseValue(depth int) (exactJSONValue, error) {
	p.nodes++
	if p.nodes > exactJSONMaxNodes {
		return exactJSONValue{}, errors.New("document has too many JSON values")
	}
	if depth > exactJSONMaxDepth {
		return exactJSONValue{}, fmt.Errorf("document nests JSON deeper than %d levels", exactJSONMaxDepth)
	}
	token, err := p.decoder.Token()
	if err != nil {
		return exactJSONValue{}, err
	}
	switch value := token.(type) {
	case nil:
		return exactJSONValue{kind: exactJSONNull}, nil
	case bool:
		return exactJSONValue{kind: exactJSONBool, boolean: value}, nil
	case string:
		return exactJSONValue{kind: exactJSONString, text: value}, nil
	case json.Number:
		number, err := parseExactJSONNumber(value.String())
		if err != nil {
			return exactJSONValue{}, err
		}
		return exactJSONValue{kind: exactJSONNumber, number: number}, nil
	case json.Delim:
		switch value {
		case '[':
			return p.parseArray(depth)
		case '{':
			return p.parseObject(depth)
		}
	}
	return exactJSONValue{}, fmt.Errorf("unexpected JSON token %v", token)
}

func (p *exactJSONParser) parseArray(depth int) (exactJSONValue, error) {
	out := exactJSONValue{kind: exactJSONArray}
	for p.decoder.More() {
		item, err := p.parseValue(depth + 1)
		if err != nil {
			return exactJSONValue{}, err
		}
		out.array = append(out.array, item)
	}
	if _, err := p.decoder.Token(); err != nil {
		return exactJSONValue{}, err
	}
	return out, nil
}

func (p *exactJSONParser) parseObject(depth int) (exactJSONValue, error) {
	out := exactJSONValue{kind: exactJSONObject, object: map[string]exactJSONValue{}}
	for p.decoder.More() {
		token, err := p.decoder.Token()
		if err != nil {
			return exactJSONValue{}, err
		}
		key, ok := token.(string)
		if !ok {
			return exactJSONValue{}, errors.New("object key is not a string")
		}
		if _, duplicate := out.object[key]; duplicate {
			return exactJSONValue{}, fmt.Errorf("duplicate object key %q", key)
		}
		value, err := p.parseValue(depth + 1)
		if err != nil {
			return exactJSONValue{}, err
		}
		out.object[key] = value
	}
	if _, err := p.decoder.Token(); err != nil {
		return exactJSONValue{}, err
	}
	return out, nil
}

func (p *exactJSONParser) expectEOF() error {
	if _, err := p.decoder.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing data")
		}
		return fmt.Errorf("trailing data: %w", err)
	}
	return nil
}

func parseExactJSONNumber(raw string) (exactNumber, error) {
	text := raw
	negative := strings.HasPrefix(text, "-")
	if negative {
		text = text[1:]
	}
	mantissa := text
	var exponent int64
	if index := strings.IndexAny(text, "eE"); index >= 0 {
		mantissa = text[:index]
		exponentText := text[index+1:]
		exponentNegative := strings.HasPrefix(exponentText, "-")
		if exponentNegative || strings.HasPrefix(exponentText, "+") {
			exponentText = exponentText[1:]
		}
		magnitude, err := strconv.ParseUint(exponentText, 10, 64)
		if err != nil {
			return exactNumber{}, fmt.Errorf("number %q has an exponent outside the signed 64-bit range", raw)
		}
		switch {
		case exponentNegative && magnitude == 1<<63:
			exponent = -1 << 63
		case magnitude > 1<<63-1:
			return exactNumber{}, fmt.Errorf("number %q has an exponent outside the signed 64-bit range", raw)
		case exponentNegative:
			exponent = -int64(magnitude)
		default:
			exponent = int64(magnitude)
		}
	}
	digits := mantissa
	if index := strings.IndexByte(mantissa, '.'); index >= 0 {
		fraction := mantissa[index+1:]
		digits = mantissa[:index] + fraction
		fractionDigits := int64(len(fraction))
		if exponent < -1<<63+fractionDigits {
			return exactNumber{}, fmt.Errorf("number %q has an exponent outside the signed 64-bit range", raw)
		}
		exponent -= fractionDigits
	}

	firstNonZero := strings.IndexFunc(digits, func(r rune) bool { return r != '0' })
	if firstNonZero < 0 {
		return exactNumber{digits: "0"}, nil
	}
	digits = digits[firstNonZero:]
	for len(digits) > 1 && strings.HasSuffix(digits, "0") {
		if exponent == 1<<63-1 {
			return exactNumber{}, fmt.Errorf("number %q has an exponent outside the signed 64-bit range", raw)
		}
		digits = digits[:len(digits)-1]
		exponent++
	}
	return exactNumber{negative: negative, digits: digits, exponent: exponent}, nil
}

// exactConformanceJSONEqual parses both documents strictly and compares the
// complete values: identical object member sets, ordered arrays, matching JSON
// types and losslessly equal numbers. A load or comparison error is reported
// separately from a difference.
func exactConformanceJSONEqual(got, want []byte) (bool, error) {
	differences, err := exactConformanceJSONDifferences(got, want)
	return len(differences) == 0, err
}

// exactConformanceJSONDifferences parses both documents and reports every
// structural difference; a load failure is reported separately.
func exactConformanceJSONDifferences(got, want []byte) ([]string, error) {
	gotValue, err := parseExactConformanceJSON(got)
	if err != nil {
		return nil, fmt.Errorf("actual is not exact JSON: %w", err)
	}
	wantValue, err := parseExactConformanceJSON(want)
	if err != nil {
		return nil, fmt.Errorf("expectation is not exact JSON: %w", err)
	}
	return exactJSONDifferences(wantValue, gotValue, "$"), nil
}

// exactJSONDifferences lists every mismatch with a stable path so a failing
// expectation reports all deviations instead of only the first one.
func exactJSONDifferences(want, got exactJSONValue, path string) []string {
	var out []string
	exactJSONDiff(want, got, path, &out)
	return out
}

func exactJSONDiff(want, got exactJSONValue, path string, out *[]string) {
	switch {
	case want.kind != got.kind:
		*out = append(*out, fmt.Sprintf("%s: expected %s but found %s", path, want.kind, got.kind))
	case want.kind == exactJSONNull:
		return
	case want.kind == exactJSONBool:
		if want.boolean != got.boolean {
			*out = append(*out, fmt.Sprintf("%s: expected %t but found %t", path, want.boolean, got.boolean))
		}
	case want.kind == exactJSONNumber:
		if !want.number.equal(got.number) {
			*out = append(*out, fmt.Sprintf("%s: expected number %s but found %s", path, want.number.text(), got.number.text()))
		}
	case want.kind == exactJSONString:
		if want.text != got.text {
			*out = append(*out, fmt.Sprintf("%s: expected string %q but found %q", path, want.text, got.text))
		}
	case want.kind == exactJSONArray:
		if len(want.array) != len(got.array) {
			*out = append(*out, fmt.Sprintf("%s: expected %d array items but found %d", path, len(want.array), len(got.array)))
		}
		for i := 0; i < len(want.array) && i < len(got.array); i++ {
			exactJSONDiff(want.array[i], got.array[i], fmt.Sprintf("%s[%d]", path, i), out)
		}
	case want.kind == exactJSONObject:
		for key, wantValue := range want.object {
			gotValue, ok := got.object[key]
			if !ok {
				*out = append(*out, fmt.Sprintf("%s: missing member %q", path, key))
				continue
			}
			exactJSONDiff(wantValue, gotValue, path+"."+key, out)
		}
		for key := range got.object {
			if _, ok := want.object[key]; !ok {
				*out = append(*out, fmt.Sprintf("%s: unexpected member %q", path, key))
			}
		}
	}
}

func (k exactJSONKind) String() string {
	switch k {
	case exactJSONNull:
		return "null"
	case exactJSONBool:
		return "boolean"
	case exactJSONNumber:
		return "number"
	case exactJSONString:
		return "string"
	case exactJSONArray:
		return "array"
	case exactJSONObject:
		return "object"
	default:
		return "unknown"
	}
}
