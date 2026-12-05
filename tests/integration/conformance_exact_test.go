package integration

// Test-only exact JSON loader and comparison for the scoped format-2 decision
// corpus. Format-2 expectations are complete client values, so the loader must
// not collapse duplicate members or trailing tokens, and comparison must keep
// native JSON types, array order and exact numeric values. See
// docs/protocol-conformance.md, "Exact format-2 comparison".

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestExactConformanceJSONNumbers(t *testing.T) {
	equal := [][2]string{
		{"1", "1.0"},
		{"1", "1e0"},
		{"1.0", "10e-1"},
		{"0", "-0"},
		{"0", "0.0e99"},
		{"42", "4.2e1"},
		{"0.95", "9.5e-1"},
	}
	for _, pair := range equal {
		ok, err := exactConformanceJSONEqual([]byte(pair[0]), []byte(pair[1]))
		if err != nil || !ok {
			t.Fatalf("%s vs %s: ok=%v err=%v, want equal", pair[0], pair[1], ok, err)
		}
	}
	different := [][2]string{
		{"0.1", "0.10000000000000001"},
		{"1", "1.0000000000000001"},
		{"1", "-1"},
		{"1e1", "1"},
		{"9007199254740993", "9007199254740992"},
	}
	for _, pair := range different {
		ok, err := exactConformanceJSONEqual([]byte(pair[0]), []byte(pair[1]))
		if err != nil || ok {
			t.Fatalf("%s vs %s: ok=%v err=%v, want different", pair[0], pair[1], ok, err)
		}
	}
	// The signed 64-bit bounds are formatted from the constants so the test does
	// not depend on a hand-written 19-digit literal.
	maxExponent := strconv.FormatInt(math.MaxInt64, 10)
	maxPlusOne := strconv.FormatUint(uint64(math.MaxInt64)+1, 10)
	maxPlusTwo := strconv.FormatUint(uint64(math.MaxInt64)+2, 10)
	for _, raw := range []string{
		"1e" + maxPlusOne,            // int64 max + 1
		"1e-" + maxPlusTwo,           // int64 min - 1
		"1e999999999999999999999999", // far outside the exponent range
		"10e" + maxExponent,          // trailing-zero strip overflows
	} {
		if _, err := parseExactConformanceJSON([]byte(raw)); err == nil {
			t.Fatalf("number %s with an out-of-range exponent was accepted", raw)
		} else if !strings.Contains(err.Error(), "exponent") {
			t.Fatalf("number %s: error %v does not name the exponent", raw, err)
		}
	}
	for _, raw := range []string{
		"1e" + maxExponent, // int64 max is inside the range
		"1e-" + maxPlusOne, // int64 min is inside the range
	} {
		if _, err := parseExactConformanceJSON([]byte(raw)); err != nil {
			t.Fatalf("number %s at the exponent bound was rejected: %v", raw, err)
		}
	}
}

func TestExactConformanceJSONRejectsDuplicateAndTrailing(t *testing.T) {
	for _, raw := range []string{
		`{"a":1,"a":2}`,
		`{"outer":{"a":1,"a":2}}`,
		`{"list":[{"a":1,"a":2}]}`,
		`{"a":1}{"b":2}`,
		`{"a":1} []`,
		`{"a":1} null`,
	} {
		if _, err := parseExactConformanceJSON([]byte(raw)); err == nil {
			t.Fatalf("ambiguous document %s was accepted", raw)
		}
	}
	if value, err := parseExactConformanceJSON([]byte(" \n{\"a\":1}\n ")); err != nil {
		t.Fatalf("surrounding whitespace was rejected: %v", err)
	} else if _, ok := value.object["a"]; !ok {
		t.Fatalf("parsed document lost its member: %+v", value)
	}
}

func TestExactConformanceJSONPreservesTypesAndOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  string
		want string
		ok   bool
	}{
		{"string is not object", `{"arguments":{"p":1}}`, `{"arguments":"{\"p\":1}"}`, false},
		{"string whitespace is exact", `{"arguments":"{\"p\": 1}"}`, `{"arguments":"{\"p\":1}"}`, false},
		{"string value exact", `{"x":"one"}`, `{"x":"two"}`, false},
		{"array order", `{"x":[1,2]}`, `{"x":[2,1]}`, false},
		{"array length", `{"x":[1,2]}`, `{"x":[1]}`, false},
		{"object member order", `{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{"missing member", `{"a":1}`, `{"a":1,"b":2}`, false},
		{"extra member", `{"a":1,"b":2}`, `{"a":1}`, false},
		{"null is not absent", `{"a":null}`, `{}`, false},
		{"bool is not number", `{"a":true}`, `{"a":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := exactConformanceJSONEqual([]byte(tc.got), []byte(tc.want))
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.ok {
				t.Fatalf("equal=%v want %v", ok, tc.ok)
			}
		})
	}
}

func formatTwoResponseFixture(id, body, expectBody string) string {
	return fmt.Sprintf(`{
		"format": 2,
		"kind": "response",
		"id": %q,
		"description": "format 2 response",
		"upstream": "openai-decisions",
		"client": "openai-decisions",
		"upstream_model": "fixture-model",
		"stream": false,
		"client_body": {"model": "build", "input": "text"},
		"upstream_body": %q,
		"expect": {"status": 200, "content_type": "application/json", "body": %s}
	}`, id, body, expectBody)
}

func formatTwoPreflightFixture(id, extra string) string {
	return fmt.Sprintf(`{
		"format": 2,
		"kind": "error",
		"id": %q,
		"description": "format 2 preflight",
		"upstream": "openai-decisions",
		"client": "openai-decisions",
		"upstream_model": "fixture-model",
		"stream": false,
		"client_body": {"model": "build", "input": "text"},
		"expect": {"status": 400, "error_code": "unsupported_feature", "upstream_sends": 0}%s
	}`, id, extra)
}

func requireStrictConformanceFailure(t *testing.T, kind, id, raw, want string) {
	t.Helper()
	inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
		conformanceSource(kind, "testdata/conformance/"+kind+"/"+id+".json", raw),
	})
	if err != nil {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("inventory failure %q does not contain %q", err, want)
		}
		return
	}
	err, fatal := runConformanceValidation(func(tb conformanceTestFatal) error {
		_, err := prepareConformanceReplay(tb, inventory, []byte("[]"), []byte("[]"))
		return err
	})
	if err != nil {
		t.Fatalf("manifest setup: %v", err)
	}
	if fatal == "" {
		t.Fatalf("fixture %s passed strict validation", id)
	}
	if !strings.Contains(fatal, want) {
		t.Fatalf("validation failure %q does not contain %q", fatal, want)
	}
}

func TestFormatTwoLoaderRejectsAmbiguousDocuments(t *testing.T) {
	requireStrictConformanceFailure(t, "response", "response-exact-duplicate",
		formatTwoResponseFixture("response-exact-duplicate", `{"model":"fixture-model","answers":[]}`,
			`{"model":"fixture-model","answers":[],"answers":[]}`),
		"duplicate object key")
	requireStrictConformanceFailure(t, "response", "response-exact-trailing",
		formatTwoResponseFixture("response-exact-trailing", `{"model":"fixture-model","answers":[]}`,
			`{"model":"fixture-model","answers":[]}`)+` {"extra":true}`,
		"trailing data")
	requireStrictConformanceFailure(t, "response", "response-exact-exponent",
		formatTwoResponseFixture("response-exact-exponent", `{"model":"fixture-model","answers":[]}`,
			`{"model":"fixture-model","answers":[],"usage":{"total":1e999999999999999999999999}}`),
		"exponent")
}

func TestFormatTwoLoaderRejectsDuplicateMembersOutsideExpectBody(t *testing.T) {
	raw := strings.Replace(
		formatTwoResponseFixture("response-exact-duplicate-client", `{"model":"fixture-model","answers":[]}`,
			`{"model":"fixture-model","answers":[]}`),
		`"client_body": {"model": "build", "input": "text"}`,
		`"client_body": {"model": "build", "input": "text", "input": "again"}`, 1)
	requireStrictConformanceFailure(t, "response", "response-exact-duplicate-client", raw, "duplicate object key")
}

func TestFormatTwoLoaderRequiresObjectExpectBody(t *testing.T) {
	requireStrictConformanceFailure(t, "response", "response-exact-string-body",
		formatTwoResponseFixture("response-exact-string-body", `{"model":"fixture-model","answers":[]}`, `"not an object"`),
		"must be a JSON object")
	requireStrictConformanceFailure(t, "response", "response-exact-array-body",
		formatTwoResponseFixture("response-exact-array-body", `{"model":"fixture-model","answers":[]}`, `[]`),
		"must be a JSON object")
}

func TestFormatTwoPreflightForbidsUpstreamFieldsEvenWhenZero(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
	}{
		{"explicit zero status", `,"upstream_status":0`},
		{"explicit empty body", `,"upstream_body":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "error-exact-" + strings.ReplaceAll(tc.name, " ", "-")
			requireStrictConformanceFailure(t, "error", id,
				formatTwoPreflightFixture(id, tc.extra), "omits upstream_status and upstream_body")
		})
	}
}

func TestFormatTwoLoaderAcceptsWellFormedCases(t *testing.T) {
	inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
		conformanceSource("response", "testdata/conformance/response/response-exact-ok.json",
			formatTwoResponseFixture("response-exact-ok", `{"model":"fixture-model","answers":[]}`,
				`{"model":"fixture-model","answers":[]}`)),
		conformanceSource("error", "testdata/conformance/error/error-exact-ok.json",
			formatTwoPreflightFixture("error-exact-ok", "")),
	})
	if err != nil {
		t.Fatal(err)
	}
	cases, err := prepareConformanceReplay(t, inventory, []byte("[]"), []byte("[]"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 || cases[0].response == nil || cases[1].error == nil {
		t.Fatalf("well-formed format 2 cases were not strict-decoded: %+v", cases)
	}
}
