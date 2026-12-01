package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestCJ2(t *testing.T) {
	positives := []struct {
		name, raw string
		v         Value
	}{
		{"null", "null", NullValue()}, {"true", "true", BoolValue(true)}, {"false", "false", BoolValue(false)},
		{"zero", "0", UintValue(0)}, {"integer", "42", UintValue(42)}, {"maxuint", "9007199254740991", UintValue(MaxUint)},
		{"key_order", `{"A":2,"_":3,"a":1}`, ObjectValue(map[string]Value{"a": UintValue(1), "A": UintValue(2), "_": UintValue(3)})},
		{"array_order", `[1,2,3]`, ArrayValue([]Value{UintValue(1), UintValue(2), UintValue(3)})},
		{"nested", `{"a":"é","b":[1,{"c":[]}]}`, ObjectValue(map[string]Value{"b": ArrayValue([]Value{UintValue(1), ObjectValue(map[string]Value{"c": ArrayValue(nil)})}), "a": StringValue("é")})},
		{"slash", `"a/b"`, StringValue("a/b")}, {"unicode", `"é"`, StringValue("é")},
		{"slash_object", `{"p":"a/b"}`, ObjectValue(map[string]Value{"p": StringValue("a/b")})},
		{"mixed_array", `{"x":[true,null,7]}`, ObjectValue(map[string]Value{"x": ArrayValue([]Value{BoolValue(true), NullValue(), UintValue(7)})})},
		{"slash_newline", `"a/b\n"`, StringValue("a/b\n")},
		{"minimal_escaping", `"\"\\\n\t\r\b\f\u0000\u001f"`, StringValue("\"\\\n\t\r\b\f\x00\x1f")},
		{"html_raw", `"<>&  "`, StringValue("<>&\u2028\u2029")},
	}
	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			encoded, c := EncodeCJ2(tc.v, DocumentLimits)
			if c != "" || string(encoded) != tc.raw {
				t.Fatalf("encoder %s: %q", c, encoded)
			}
			v, c := ParseCJ2([]byte(tc.raw), DocumentLimits)
			if c != "" {
				t.Fatalf("parser %s", c)
			}
			again, c := EncodeCJ2(v, DocumentLimits)
			if c != "" || string(again) != tc.raw {
				t.Fatal("canonical equality")
			}
		})
	}
	negatives := []struct {
		name, raw string
		code      Code
	}{
		{"duplicate", `{"a":1,"a":2}`, ECanonical}, {"escaped_duplicate", `{"\u0061":1,"a":2}`, ECanonical},
		{"unordered", `{"b":1,"a":2}`, ECanonical}, {"space_value", `{"a": 1}`, ECanonical}, {"space_key", `{ "a":1}`, ECanonical}, {"space_array", `[1, 2]`, ECanonical},
		{"lf", "{}\n", ECanonical}, {"tab", "\t{}", ECanonical}, {"extra", "{}x", ECanonical}, {"two_values", "1 2", ECanonical}, {"empty", "", ECanonical},
		{"null_lf", "null\n", ECanonical}, {"array_lf", "[]\n", ECanonical},
		{"bom", "\xef\xbb\xbf{}", ECanonical}, {"utf8", "\"\xff\"", ECanonical}, {"negative", "-1", ECanonical}, {"minus_zero", "-0", ECanonical}, {"plus", "+1", ECanonical},
		{"leading_zero", "01", ECanonical}, {"float", "1.0", ECanonical}, {"exponent", "1e3", ECanonical}, {"nan", "NaN", ECanonical}, {"infinity", "Infinity", ECanonical}, {"hex", "0x1", ECanonical},
		{"overflow", "9007199254740992", EBounds}, {"digits17", "10000000000000000", EBounds},
		{"escape_ascii", `"\u0041"`, ECanonical}, {"escape_slash", `"\/"`, ECanonical}, {"escape_unicode", `"\u00e9"`, ECanonical}, {"escape_upper", `"\u001F"`, ECanonical},
		{"high_surrogate", `"\ud800"`, ECanonical}, {"low_surrogate", `"\udfff"`, ECanonical}, {"surrogate_pair", `"\ud83d\ude00"`, ECanonical},
		{"raw_control", "\"\x01\"", ECanonical}, {"unknown_escape", `"\x"`, ECanonical}, {"unterminated", `"abc`, ECanonical},
		{"input_bound", strings.Repeat("x", 2097153), EBounds}, {"string_bound", `"` + strings.Repeat("a", 262145) + `"`, EBounds},
		{"depth_container", strings.Repeat("[", 33) + strings.Repeat("]", 33), EBounds},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			if _, c := ParseCJ2([]byte(tc.raw), DocumentLimits); c != tc.code {
				t.Fatalf("want %s got %s", tc.code, c)
			}
		})
	}
	t.Run("typed_owned", func(t *testing.T) {
		b, c := ParseCJ2([]byte("true"), DocumentLimits)
		if c != "" {
			t.Fatal(c)
		}
		if _, ok := b.Uint(); ok {
			t.Fatal("bool is integer")
		}
		if x, ok := b.Bool(); !ok || !x {
			t.Fatal("bool lost")
		}
		u, _ := ParseCJ2([]byte("1"), DocumentLimits)
		if _, ok := u.Bool(); ok {
			t.Fatal("integer is bool")
		}
		zero, _ := ParseCJ2([]byte("0"), DocumentLimits)
		falseValue, _ := ParseCJ2([]byte("false"), DocumentLimits)
		if _, ok := zero.Bool(); ok {
			t.Fatal("zero became false")
		}
		if _, ok := falseValue.Uint(); ok {
			t.Fatal("false became zero")
		}
		raw := []byte(`{"a":[1]}`)
		v, c := ParseCJ2(raw, DocumentLimits)
		if c != "" {
			t.Fatal(c)
		}
		raw[0] = 'x'
		o, _ := v.Object()
		o["a"] = NullValue()
		a, _ := v.Get("a")
		list, _ := a.Array()
		list[0] = NullValue()
		got, c := EncodeCJ2(v, DocumentLimits)
		if c != "" || string(got) != `{"a":[1]}` {
			t.Fatal("borrowed getter/input")
		}
		in := map[string]Value{"a": ArrayValue([]Value{UintValue(1)})}
		owned := ObjectValue(in)
		in["a"] = NullValue()
		got, c = EncodeCJ2(owned, DocumentLimits)
		if c != "" || string(got) != `{"a":[1]}` {
			t.Fatal("borrowed constructor")
		}
		if _, ok := (Value{}).Object(); ok {
			t.Fatal("invalid value became object")
		}
		inputArray := []Value{UintValue(7)}
		ownedArray := ArrayValue(inputArray)
		inputArray[0] = NullValue()
		encoded, code := EncodeCJ2(ownedArray, DocumentLimits)
		if code != "" || string(encoded) != "[7]" {
			t.Fatal("borrowed array constructor")
		}
	})
	t.Run("exact_bounds", func(t *testing.T) {
		raw := []byte(strings.Repeat("[", 32) + "0" + strings.Repeat("]", 32))
		if _, c := ParseCJ2(raw, DocumentLimits); c != "" {
			t.Fatal(c)
		}
		raw = []byte(`"` + strings.Repeat("a", 262144) + `"`)
		if _, c := ParseCJ2(raw, DocumentLimits); c != "" {
			t.Fatal(c)
		}
		for _, lim := range []Limits{DocumentLimits, WireLimits, ManifestLimits, ReportLimits} {
			raw := []byte("[" + strings.Repeat("0,", (lim.Bytes-3)/2) + "0]")
			lim.Bytes = len(raw)
			if _, c := ParseCJ2(raw, lim); c != "" {
				t.Fatal(c)
			}
			if _, c := ParseCJ2(append(raw, ' '), lim); c != EBounds {
				t.Fatal(c)
			}
		}
		if _, c := EncodeCJ2(UintValue(MaxUint+1), DocumentLimits); c != EBounds {
			t.Fatal(c)
		}
		if _, c := EncodeCJ2(StringValue(strings.Repeat("a", 262145)), DocumentLimits); c != EBounds {
			t.Fatal(c)
		}
		if _, c := EncodeCJ2(Value{}, DocumentLimits); c != ECanonical {
			t.Fatal(c)
		}
		if _, c := EncodeCJ2(StringValue("\xff"), DocumentLimits); c != ECanonical {
			t.Fatal(c)
		}
		// Escaped controls must honor output bytes, not just decoded string size.
		if _, c := EncodeCJ2(StringValue(strings.Repeat("\x00", 12)), Limits{72, 32, 12}); c != EBounds {
			t.Fatal(c)
		}
		a := UintValue(0)
		for i := 0; i < 33; i++ {
			a = ArrayValue([]Value{a})
		}
		if _, c := EncodeCJ2(a, DocumentLimits); c != EBounds {
			t.Fatal(c)
		}
		if _, c := ParseCJ2(bytes.Repeat([]byte("1"), 17), DocumentLimits); c != EBounds {
			t.Fatal(c)
		}
	})
}

func TestContractDifferential(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/contract-vectors.cj2")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		SchemaID  string `json:"schema_id"`
		PythonSHA string `json:"python_sha"`
		Scope     string `json:"scope"`
		Rows      []struct {
			Kind     string `json:"kind"`
			Name     string `json:"name"`
			Raw      string `json:"raw_base64"`
			Code     Code   `json:"code"`
			Rejected string `json:"rejected_sha256"`
			Output   string `json:"output_sha256"`
			Manifest string `json:"manifest_sha256"`
			Input    string `json:"input_sha256"`
		} `json:"rows"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&corpus); err != nil {
		t.Fatal(err)
	}
	if corpus.SchemaID != "HAI_GO_CONTRACT_DIFFERENTIAL_V3" || corpus.PythonSHA != "818b01d01cd65ecb6dd4a530961bceba400d634e" || corpus.Scope != "PUBLIC_SYNTHETIC_TEST_ONLY" || len(corpus.Rows) != 85 {
		t.Fatal("reference identity/count", len(corpus.Rows))
	}
	digestString := func(d Digest) string { return hex.EncodeToString(d[:]) }
	for _, r := range corpus.Rows {
		t.Run(r.Kind+"_"+r.Name, func(t *testing.T) {
			input, err := base64.StdEncoding.Strict().DecodeString(r.Raw)
			if err != nil {
				t.Fatal(err)
			}
			if digestString(RejectedDigest(input)) != r.Rejected {
				t.Fatal("independent full rejected digest")
			}
			var out []byte
			var code Code
			switch r.Kind {
			case "cj2":
				var v Value
				v, code = ParseCJ2(input, DocumentLimits)
				if code == "" {
					out, code = EncodeCJ2(v, DocumentLimits)
				}
			case "body":
				out, code = decodeBody(string(input))
			case "wire":
				var b Bundle
				b, code = ParseBundle(input)
				if code == "" {
					out, code = EncodeBundle(b)
					if digestString(ManifestDigest(b.Manifest)) != r.Manifest || digestString(InputDigest(input)) != r.Input {
						t.Fatal("independent reference digest")
					}
				}
			default:
				t.Fatal("unknown vector kind")
			}
			if code != r.Code {
				t.Fatalf("Go/Python code discrepancy want %s got %s", r.Code, code)
			}
			if code == "" && digestString(Digest(sha256.Sum256(out))) != r.Output {
				t.Fatal("independent encoded output hash")
			}
		})
	}
}
