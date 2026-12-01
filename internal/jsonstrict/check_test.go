package jsonstrict

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckNoDuplicateKeysRejectsNestedDuplicates pins the exact contract from
// the plan: a duplicate object key is rejected at every nesting level, including
// duplicates inside arrays, tool calls and arbitrary tool schemas.
func TestCheckNoDuplicateKeysRejectsNestedDuplicates(t *testing.T) {
	cases := map[string]string{
		"root":                  `{"a":1,"a":2}`,
		"object-inside-array":   `{"messages":[{"role":"user","role":"assistant"}]}`,
		"nested-object":         `{"stream_options":{"include_usage":true,"include_usage":false}}`,
		"object-array":          `{"tool_calls":[{"id":"a","id":"b"}]}`,
		"function-object":       `{"function":{"name":"x","name":"y"}}`,
		"deep-tool-schema":      `{"tools":[{"type":"function","function":{"parameters":{"type":"object","type":"array"}}}]}`,
		"decoded-escaped-key":   `{"\u0061":1,"a":2}`,
		"array-of-nested-dupes": `[{"a":1,"a":2},{"b":3}]`,
	}
	for name, body := range cases {
		if err := CheckNoDuplicateKeys([]byte(body)); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("%s: err = %v, want ErrDuplicateKey", name, err)
		}
	}
}

// TestCheckNoDuplicateKeysAcceptsValidJSON proves the walker is structural: it
// does not reject distinct keys, arrays, escaped keys, numbers, booleans or
// null, and it does not route numbers through a lossy float.
func TestCheckNoDuplicateKeysAcceptsValidJSON(t *testing.T) {
	cases := map[string]string{
		"empty-object":         `{}`,
		"empty-array":          `[]`,
		"nested-objects":       `{"a":{"b":{"c":1}}}`,
		"array-of-objects":     `[{"a":1},{"a":2}]`,
		"distinct-nested":      `{"messages":[{"role":"user"},{"role":"assistant"}]}`,
		"escaped-keys":         `{"a\u0062c":1,"\u0061":2}`,
		"unicode-distinct":     `{"\u00e9":1,"e":2}`,
		"primitives":           `[1,true,false,null,"s",1.25,-2e3]`,
		"mixed":                `{"a":[{"b":1},{"b":2}],"c":null,"d":true,"e":false,"f":1.5,"g":"x"}`,
		"huge-number":          `{"big":123456789012345678901234567890,"neg":-1}`,
		"whitespace":           "  {\n\t\"a\" : [ 1, 2 ] }  ",
		"duplicate-across-sib": `{"a":{"x":1},"b":{"x":2}}`,
		"string-with-braces":   `{"text":"{not an object} [nor array]"}`,
	}
	for name, body := range cases {
		if err := CheckNoDuplicateKeys([]byte(body)); err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
	}
}

// TestCheckNoDuplicateKeysRejectsMalformedAndTrailing proves malformed input and
// any second value after the first complete value are non-nil errors, and are
// never misreported as a duplicate key.
func TestCheckNoDuplicateKeysRejectsMalformedAndTrailing(t *testing.T) {
	cases := map[string]string{
		"empty":               ``,
		"whitespace-only":     `   `,
		"unterminated-object": `{"a":1`,
		"unterminated-array":  `[1,2`,
		"unterminated-string": `{"a":"b}`,
		"trailing-object":     `{"a":1}{"b":2}`,
		"trailing-garbage":    `{"a":1} x`,
		"trailing-scalar":     `{"a":1} 2`,
		"single-quotes":       `{'a':1}`,
		"trailing-comma":      `{"a":1,}`,
		"bare-key":            `{a:1}`,
		"two-values-array":    `[]{}`,
		// The stdlib decoder bounds nesting at 10000; the recursive walker must
		// fail closed instead of exhausting the stack.
		"excessive-nesting": strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
	}
	for name, body := range cases {
		err := CheckNoDuplicateKeys([]byte(body))
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		if errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("%s: malformed input misreported as a duplicate key", name)
		}
	}
}

// TestDuplicateKeyErrorDoesNotIncludeKeyText is mandatory: an arbitrary key can
// carry sensitive user content, so neither the sentinel error nor the concrete
// error may echo the decoded key.
func TestDuplicateKeyErrorDoesNotIncludeKeyText(t *testing.T) {
	const secret = "TEST_ONLY_KEY_SENTINEL"
	bodies := []string{
		`{"` + secret + `":1,"` + secret + `":2}`,
		`{"messages":[{"` + secret + `":1,"` + secret + `":2}]}`,
		`{"\u0054\u0045\u0053\u0054_ONLY_KEY_SENTINEL":1,"TEST_ONLY_KEY_SENTINEL":2}`,
	}
	for _, body := range bodies {
		err := CheckNoDuplicateKeys([]byte(body))
		if !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("body %s: err = %v, want ErrDuplicateKey", body, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("duplicate error leaked key text: %v", err)
		}
	}
}

// TestCheckNoDuplicateKeysDepthBoundary pins the shared depth contract: exactly
// config.MaxJSONDepth nested containers pass, one more is ErrTooDeep. The bodies
// are a few hundred bytes, so the boundary is exercised without a huge
// allocation.
func TestCheckNoDuplicateKeysDepthBoundary(t *testing.T) {
	atLimit := []byte(strings.Repeat(`{"x":`, MaxDepth) + `1` + strings.Repeat(`}`, MaxDepth))
	if err := CheckNoDuplicateKeys(atLimit); err != nil {
		t.Fatalf("depth %d rejected: %v", MaxDepth, err)
	}
	overLimit := []byte(strings.Repeat(`{"x":`, MaxDepth+1) + `1` + strings.Repeat(`}`, MaxDepth+1))
	if err := CheckNoDuplicateKeys(overLimit); !errors.Is(err, ErrTooDeep) {
		t.Fatalf("depth %d err = %v, want ErrTooDeep", MaxDepth+1, err)
	}
}

// TestCheckNoDuplicateKeysEnforcesMemberBudget proves the aggregate object
// member budget is applied exactly at its boundary.
func TestCheckNoDuplicateKeysEnforcesMemberBudget(t *testing.T) {
	body := []byte(`{"a":1,"b":2}`)
	if err := checkNoDuplicateKeys(body, scanLimits{depth: 8, members: 2, tokens: 64}); err != nil {
		t.Fatalf("at member budget rejected: %v", err)
	}
	if err := checkNoDuplicateKeys(body, scanLimits{depth: 8, members: 1, tokens: 64}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over member budget err = %v, want ErrTooLarge", err)
	}
}

// TestCheckNoDuplicateKeysEnforcesTokenBudget proves the aggregate token budget
// is applied exactly at its boundary. The trailing EOF probe is not a token.
func TestCheckNoDuplicateKeysEnforcesTokenBudget(t *testing.T) {
	body := []byte(`{"a":1}`) // exactly four structural tokens: { "a" 1 }
	if err := checkNoDuplicateKeys(body, scanLimits{depth: 8, members: 8, tokens: 4}); err != nil {
		t.Fatalf("at token budget rejected: %v", err)
	}
	if err := checkNoDuplicateKeys(body, scanLimits{depth: 8, members: 8, tokens: 3}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over token budget err = %v, want ErrTooLarge", err)
	}
}

// TestDefaultScanLimitsCoverMaximumBody proves the production budgets cannot
// reject any body that already passed the router's 8 MiB raw-size bound:
// tokens never exceed bytes, and every object member needs at least four bytes.
func TestDefaultScanLimitsCoverMaximumBody(t *testing.T) {
	if defaultScanLimits.depth != MaxDepth {
		t.Fatalf("depth limit = %d, want %d", defaultScanLimits.depth, MaxDepth)
	}
	if defaultScanLimits.tokens < MaxBytes {
		t.Fatalf("token budget %d cannot cover a %d-byte body", defaultScanLimits.tokens, MaxBytes)
	}
	if defaultScanLimits.members*4 < MaxBytes {
		t.Fatalf("member budget %d cannot cover a %d-byte body", defaultScanLimits.members, MaxBytes)
	}
}

// TestErrDuplicateKeyIsStable proves the sentinel text is fixed and free of any
// input-derived value.
func TestErrDuplicateKeyIsStable(t *testing.T) {
	if ErrDuplicateKey == nil {
		t.Fatal("ErrDuplicateKey is nil")
	}
	if ErrDuplicateKey.Error() != "duplicate JSON object key" {
		t.Fatalf("ErrDuplicateKey = %q", ErrDuplicateKey.Error())
	}
}
