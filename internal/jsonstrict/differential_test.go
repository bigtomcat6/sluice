package jsonstrict

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// scanResultClass is the closed set of outcomes CheckNoDuplicateKeys may
// produce. Differential tests compare classes, never message text, so a
// refactor cannot pass by only agreeing that some error happened.
type scanResultClass int

const (
	scanSuccess scanResultClass = iota
	scanDuplicateKey
	scanTooDeep
	scanTooLarge
	scanTrailingValue
	scanSyntaxError
)

func scanResultClassOf(err error) scanResultClass {
	switch {
	case err == nil:
		return scanSuccess
	case errors.Is(err, ErrDuplicateKey):
		return scanDuplicateKey
	case errors.Is(err, ErrTooDeep):
		return scanTooDeep
	case errors.Is(err, ErrTooLarge):
		return scanTooLarge
	case errors.Is(err, errTrailingValue):
		return scanTrailingValue
	default:
		return scanSyntaxError
	}
}

var differentialScanLimits = []scanLimits{
	defaultScanLimits,
	{depth: 1, members: 1, tokens: 1},
	{depth: 3, members: 4, tokens: 8},
	{depth: 8, members: 16, tokens: 32},
}

func requireSameScanResult(t *testing.T, label string, raw []byte, limits scanLimits) {
	t.Helper()
	want := scanResultClassOf(legacyCheckNoDuplicateKeys(raw, limits))
	got := scanResultClassOf(checkNoDuplicateKeys(raw, limits))
	if got != want {
		t.Fatalf("%s: limits %+v: new class %s, legacy class %s\ninput %q", label, limits, got, want, raw)
	}
}

// TestCheckNoDuplicateKeysMatchesLegacyCases runs every existing jsonstrict
// input through the frozen legacy oracle and the production scanner. It covers
// check_test.go, number_test.go, unicode_test.go and the depth/member/token
// boundaries from config_contract_test.go.
func TestCheckNoDuplicateKeysMatchesLegacyCases(t *testing.T) {
	type testCase struct {
		name   string
		body   string
		limits *scanLimits
	}
	depthAtLimit := strings.Repeat(`{"x":`, MaxDepth) + `1` + strings.Repeat(`}`, MaxDepth)
	depthOverLimit := strings.Repeat(`{"x":`, MaxDepth+1) + `1` + strings.Repeat(`}`, MaxDepth+1)
	excessiveNesting := strings.Repeat("[", 10001) + strings.Repeat("]", 10001)
	const secret = "TEST_ONLY_KEY_SENTINEL"

	cases := []testCase{
		// check_test.go: duplicate keys.
		{name: "root-duplicate", body: `{"a":1,"a":2}`},
		{name: "object-inside-array-duplicate", body: `{"messages":[{"role":"user","role":"assistant"}]}`},
		{name: "nested-object-duplicate", body: `{"stream_options":{"include_usage":true,"include_usage":false}}`},
		{name: "object-array-duplicate", body: `{"tool_calls":[{"id":"a","id":"b"}]}`},
		{name: "function-object-duplicate", body: `{"function":{"name":"x","name":"y"}}`},
		{name: "deep-tool-schema-duplicate", body: `{"tools":[{"type":"function","function":{"parameters":{"type":"object","type":"array"}}}]}`},
		{name: "decoded-escaped-key-duplicate", body: `{"\u0061":1,"a":2}`},
		{name: "array-of-nested-duplicate", body: `[{"a":1,"a":2},{"b":3}]`},
		// check_test.go: accepted JSON.
		{name: "empty-object", body: `{}`},
		{name: "empty-array", body: `[]`},
		{name: "nested-objects", body: `{"a":{"b":{"c":1}}}`},
		{name: "array-of-objects", body: `[{"a":1},{"a":2}]`},
		{name: "distinct-nested", body: `{"messages":[{"role":"user"},{"role":"assistant"}]}`},
		{name: "escaped-keys", body: `{"a\u0062c":1,"\u0061":2}`},
		{name: "unicode-distinct", body: `{"\u00e9":1,"e":2}`},
		{name: "primitives", body: `[1,true,false,null,"s",1.25,-2e3]`},
		{name: "mixed", body: `{"a":[{"b":1},{"b":2}],"c":null,"d":true,"e":false,"f":1.5,"g":"x"}`},
		{name: "huge-number", body: `{"big":123456789012345678901234567890,"neg":-1}`},
		{name: "whitespace", body: "  {\n\t\"a\" : [ 1, 2 ] }  "},
		{name: "duplicate-across-siblings", body: `{"a":{"x":1},"b":{"x":2}}`},
		{name: "string-with-braces", body: `{"text":"{not an object} [nor array]"}`},
		// check_test.go: malformed and trailing input.
		{name: "empty", body: ``},
		{name: "whitespace-only", body: `   `},
		{name: "unterminated-object", body: `{"a":1`},
		{name: "unterminated-array", body: `[1,2`},
		{name: "unterminated-string", body: `{"a":"b}`},
		{name: "trailing-object", body: `{"a":1}{"b":2}`},
		{name: "trailing-garbage", body: `{"a":1} x`},
		{name: "trailing-scalar", body: `{"a":1} 2`},
		{name: "single-quotes", body: `{'a':1}`},
		{name: "trailing-comma", body: `{"a":1,}`},
		{name: "bare-key", body: `{a:1}`},
		{name: "two-values-array", body: `[]{}`},
		{name: "eof-after-colon", body: `{"a":`},
		{name: "eof-after-colon-space", body: `{"a": `},
		{name: "eof-after-member-comma", body: `{"a":1,`},
		{name: "eof-after-member-comma-space", body: `{"a":1, `},
		{name: "eof-after-key", body: `{"a"`},
		{name: "eof-in-array", body: `[1,`},
		{name: "eof-in-array-space", body: `[1, `},
		{name: "excessive-nesting", body: excessiveNesting},
		// check_test.go: no key text may leak.
		{name: "secret-duplicate", body: `{"` + secret + `":1,"` + secret + `":2}`},
		{name: "secret-nested-duplicate", body: `{"messages":[{"` + secret + `":1,"` + secret + `":2}]}`},
		{name: "secret-escaped-duplicate", body: `{"\u0054\u0045\u0053\u0054_ONLY_KEY_SENTINEL":1,"TEST_ONLY_KEY_SENTINEL":2}`},
		// check_test.go: depth boundaries.
		{name: "depth-at-limit", body: depthAtLimit},
		{name: "depth-over-limit", body: depthOverLimit},
		// check_test.go: explicit member and token budgets.
		{name: "member-budget-at-limit", body: `{"a":1,"b":2}`, limits: &scanLimits{depth: 8, members: 2, tokens: 64}},
		{name: "member-budget-over-limit", body: `{"a":1,"b":2}`, limits: &scanLimits{depth: 8, members: 1, tokens: 64}},
		{name: "token-budget-at-limit", body: `{"a":1}`, limits: &scanLimits{depth: 8, members: 8, tokens: 4}},
		{name: "token-budget-over-limit", body: `{"a":1}`, limits: &scanLimits{depth: 8, members: 8, tokens: 3}},
		// number_test.go, valid and invalid numeric fragments.
		{name: "number-0", body: `0`},
		{name: "number-neg-0", body: `-0`},
		{name: "number-2", body: `2`},
		{name: "number-2.0000", body: `2.0000`},
		{name: "number-200e-2", body: `200e-2`},
		{name: "number-0.2e1", body: `0.2e1`},
		{name: "number-fraction-long", body: `1.999999999999999999999`},
		{name: "number-underflow", body: `1e-999999999999999999999`},
		{name: "number-zero-huge-exponent", body: `0e999999999999999999999`},
		{name: "number-spaced", body: ` 1.23 `},
		{name: "number-too-large", body: `2.0000000000000000000001`},
		{name: "number-negative-underflow", body: `-1e-999`},
		{name: "number-overflow", body: `1e999999999999999999999`},
		{name: "number-3", body: `3`},
		{name: "number-20", body: `20`},
		{name: "number-0.21e1", body: `0.21e1`},
		{name: "number-quoted", body: `"1"`},
		{name: "number-null", body: `null`},
		{name: "number-NaN", body: `NaN`},
		{name: "number-plus", body: `+1`},
		{name: "number-leading-zero", body: `01`},
		// unicode_test.go: accepted and rejected unicode/escape shapes.
		{name: "unicode-ascii", body: `{"text":"router"}`},
		{name: "unicode-utf8-replacement", body: `"�"`},
		{name: "unicode-escaped-replacement", body: `"\ufffd"`},
		{name: "unicode-supplementary", body: `"🚀"`},
		{name: "unicode-surrogate-pair", body: `{"text":"\ud83d\ude80"}`},
		{name: "unicode-uppercase-pair", body: `"\uD83D\uDE80"`},
		{name: "unicode-surrogate-boundaries", body: `["\ud800\udc00","\udbff\udfff"]`},
		{name: "unicode-escaped-backslash", body: `"\\ud800"`},
		{name: "unicode-escaped-quote", body: `"\"\ud83d\ude80"`},
		{name: "unicode-invalid-utf8", body: "\"\xff\""},
		{name: "unicode-invalid-utf8-key", body: "{\"\xff\":1}"},
		{name: "unicode-unpaired-high", body: `"\ud800"`},
		{name: "unicode-unpaired-low", body: `"\udfff"`},
		{name: "unicode-high-then-scalar", body: `"\ud800\u0061"`},
		{name: "unicode-high-then-high", body: `"\ud800\ud800"`},
		{name: "unicode-unpaired-key", body: `{"\ud800":1}`},
		{name: "unicode-truncated-escape", body: `"\ud80`},
		{name: "unicode-truncated-pair", body: `"\ud800\udc0`},
		{name: "unicode-invalid-hex", body: `"\uxxxx"`},
		{name: "unicode-trailing-backslash", body: `"\`},
	}

	for _, tc := range cases {
		if tc.limits != nil {
			requireSameScanResult(t, tc.name, []byte(tc.body), *tc.limits)
			continue
		}
		for _, limits := range differentialScanLimits {
			requireSameScanResult(t, tc.name, []byte(tc.body), limits)
		}
	}
}

// TestCheckNoDuplicateKeysMatchesLegacyFragments composes short grammar
// fragments into root values and containers. It targets the parser/tokenizer
// seams (separators, truncated values, escapes and budgets) that random byte
// fuzzing reaches more slowly.
func TestCheckNoDuplicateKeysMatchesLegacyFragments(t *testing.T) {
	fragments := []string{
		`{`, `}`, `[`, `]`, `:`, `,`,
		`"a"`, `"b"`, `"\u0061"`, `"\ud800"`, `"\udbff"`, `"\ud83d\ude80"`, `"\\ud800"`,
		`1`, `0`, `01`, `-`, `-0`, `1.`, `1e`, `1e+`, `1e2`, `123456789012345678901234567890`,
		`true`, `false`, `null`, `tru`, `"`, `\`, `\u`, ` `, "\t", "\x00", "\xff", `.`, `e`, `+`,
	}
	wrap := []func(string) string{
		func(body string) string { return body },
		func(body string) string { return "[" + body + "]" },
		func(body string) string { return "{" + body + "}" },
		func(body string) string { return `{"k":` + body + `}` },
		func(body string) string { return body + " " },
	}
	for _, a := range fragments {
		for _, b := range fragments {
			for _, apply := range wrap {
				body := []byte(apply(a + b))
				for _, limits := range differentialScanLimits {
					requireSameScanResult(t, "fragment-pair", body, limits)
				}
			}
		}
	}
	// A smaller fragment set exercises one more token of lookahead.
	short := []string{`{`, `}`, `[`, `]`, `:`, `,`, `"a"`, `1`, `0`, `-`, `1.`, `true`, `"`, `\`, ` `, "\xff"}
	for _, a := range short {
		for _, b := range short {
			for _, c := range short {
				body := []byte("[" + a + b + c + "]")
				for _, limits := range differentialScanLimits {
					requireSameScanResult(t, "fragment-triple", body, limits)
				}
			}
		}
	}
}

// FuzzCheckNoDuplicateKeysMatchesLegacy compares the production scanner with
// the frozen Go 1.25 legacy scanner over the same limit sets. CI runs the
// seeds; a local Go 1.25.14 run uses the full fuzz budget.
func FuzzCheckNoDuplicateKeysMatchesLegacy(f *testing.F) {
	seeds := []string{
		`{}`,
		`[]`,
		`{"\u0061":1,"a":2}`,
		`{"\ud800":1,"\udbff":2}`,
		`{"\ud800":1,"\udfff":2}`,
		`{"\ud83d\ude80":1,"🚀":2}`,
		`{"\ud800\udc00":1,"\ud800":2}`,
		`{"\udbff\udfff":1,"\uffff":2}`,
		`{"a":1,"b":2,"c":3,"d":4}`,
		`{"a":{"b":{"c":[1,2,3,{"d":4,"d":5}]}}}`,
		strings.Repeat(`{"x":`, MaxDepth) + `1` + strings.Repeat(`}`, MaxDepth),
		strings.Repeat(`{"x":`, MaxDepth+1) + `1` + strings.Repeat(`}`, MaxDepth+1),
		`{"a":[1,2,3,4,5,6,7,8]}`,
		`{"a":1} 2`,
		`{"a":1}{"b":2}`,
		`{"a":1} [`,
		"\xff",
		"{\"\xff\":1,\"\\ufffd\":2}",
		"{\"\xff\xfe\":1}",
		`"bad \ud800 escape"`,
		`{"\ud8000":0,"\ud800"}`,
		`{"\ud8000":0,"\ud800"`,
		`"bad \ud800\ud800 escape"`,
		`"bad \ud800\ud800\udc00 escape"`,
		`{"big":1234567890123456789012345678901234567890,"neg":-1e-999999999999999999999}`,
		`{"escaped\/key":1,"escaped\/key":2}`,
		`{"\u0000":1,"\u0000":2}`,
		`{"a":"unterminated`,
		`[{"a":1},{"a":2}]`,
		`{"a":1,}`,
		`{,}`,
		`{"a" 1}`,
		`{"a":1 "b":2}`,
		`[1,]`,
		`[1 2]`,
		`[1:2]`,
	}
	for _, seed := range seeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		for i, limits := range differentialScanLimits {
			want := scanResultClassOf(legacyCheckNoDuplicateKeys(raw, limits))
			got := scanResultClassOf(checkNoDuplicateKeys(raw, limits))
			if got != want {
				t.Fatalf("limit set %d (%+v): new class %s, legacy class %s\ninput %q", i, limits, got, want, raw)
			}
		}
	})
}

// TestScanResultClassNames keeps failure output readable.
func (c scanResultClass) String() string {
	switch c {
	case scanSuccess:
		return "success"
	case scanDuplicateKey:
		return "duplicate-key"
	case scanTooDeep:
		return "too-deep"
	case scanTooLarge:
		return "too-large"
	case scanTrailingValue:
		return "trailing-value"
	case scanSyntaxError:
		return "syntax-error"
	default:
		return fmt.Sprintf("scanResultClass(%d)", int(c))
	}
}
