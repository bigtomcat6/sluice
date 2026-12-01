package contract

import (
	"bytes"
	"encoding/json"
	"hard-audit-v3-go/internal/testfixture"
	"testing"
)

// Test-only independent encoder: stdlib map/uint/string JSON with HTML escaping
// disabled; repair only JSON's mandatory U+2028/U+2029 escapes, skipping escaped
// backslashes so a literal "\\u2028" is not altered. No operational use.
func independentCJ2(v Value) []byte {
	var native func(Value) any
	native = func(v Value) any {
		switch v.tag {
		case 1:
			return nil
		case 2:
			return v.b
		case 3:
			return v.u
		case 4:
			return v.s
		case 5:
			a := make([]any, len(v.a))
			for i, x := range v.a {
				a[i] = native(x)
			}
			return a
		case 6:
			o := map[string]any{}
			for k, x := range v.o {
				o[k] = native(x)
			}
			return o
		}
		panic("invalid test value")
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(native(v)); err != nil {
		panic("independent test encoder")
	}
	raw := b.Bytes()
	raw = raw[:len(raw)-1]
	out := []byte{}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			if i+6 <= len(raw) && string(raw[i:i+6]) == `\u2028` {
				out = append(out, []byte("\u2028")...)
				i += 5
				continue
			}
			if i+6 <= len(raw) && string(raw[i:i+6]) == `\u2029` {
				out = append(out, []byte("\u2029")...)
				i += 5
				continue
			}
			out = append(out, raw[i], raw[i+1])
			i++
			continue
		}
		out = append(out, raw[i])
	}
	return out
}

func FuzzCJ2(f *testing.F) {
	for _, s := range []string{"null", "true", "0", "9007199254740991", `"é"`, `{"a":[1,2,{"b":"x/y"}],"c":true,"d":null}`, `{"a":1,"a":2}`, `"\ud800"`, `-0`, `"\u0000"`, "\"<>&\u2028\u2029\"", `"\\u2028"`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 2097152 {
			return
		}
		v, c := ParseCJ2(raw, Limits{2097152, 32, 262144})
		if c != "" {
			if c != ECanonical && c != EBounds {
				t.Fatal("unknown code", c)
			}
			return
		}
		out, c := EncodeCJ2(v, Limits{2097152, 32, 262144})
		if c != "" || !bytes.Equal(out, raw) || !bytes.Equal(independentCJ2(v), raw) {
			t.Fatal("accepted noncanonical input", c)
		}
		// A second value accessor/copy cannot change the accepted bytes.
		owned := v.clone()
		out, c = EncodeCJ2(owned, Limits{2097152, 32, 262144})
		if c != "" || !bytes.Equal(out, raw) {
			t.Fatal("copy changed bytes")
		}
	})
}
func FuzzWire(f *testing.F) {
	for _, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		f.Add(c.Bundle)
		f.Add(testfixture.Mutate(c, "wire-trailing-lf").Bundle)
		f.Add(testfixture.Mutate(c, "wire-bool-version").Bundle)
	}
	for _, s := range []string{"null", "{}", `{"format":"HARD_AUDIT_BYTE_BUNDLE","manifest":{},"members":[],"version":true}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > WireMax {
			return
		}
		b, c := ParseBundle(raw)
		if c != "" {
			if c != ECanonical && c != EBounds && c != ESchema && c != EDigest {
				t.Fatal("unknown code", c)
			}
			return
		}
		out, c := EncodeBundle(b)
		if c != "" || !bytes.Equal(out, raw) {
			t.Fatal("accepted noncanonical wire", c)
		}
		v, c := ParseCJ2(raw, Limits{WireMax, 32, BodyMax})
		if c != "" || !bytes.Equal(independentCJ2(v), raw) {
			t.Fatal("independent wire reencoding")
		}
		if InputDigest(raw) != InputDigest(out) || ManifestDigest(b.Manifest) == (Digest{}) {
			t.Fatal("digest instability")
		}
	})
}

// Deterministic generated values and exhaustive single-byte mutations replace
// Python's seeded PRNG mechanics without weakening any property predicate.
func TestCJ2Properties(t *testing.T) {
	next := uint64(20261003)
	rand := func() uint64 { next = next*6364136223846793005 + 1; return next >> 11 }
	var gen func(int) Value
	gen = func(depth int) Value {
		choice := rand() % 6
		if depth > 4 {
			choice %= 4
		}
		switch choice {
		case 0:
			return NullValue()
		case 1:
			return BoolValue(rand()%2 == 1)
		case 2:
			return UintValue(rand() & ((1 << 40) - 1))
		case 3:
			a := []rune("abcXYZ019/_ é")
			s := []rune{}
			n := int(rand() % 12)
			for i := 0; i < n; i++ {
				s = append(s, a[rand()%uint64(len(a))])
			}
			return StringValue(string(s))
		case 4:
			a := []Value{}
			n := int(rand() % 4)
			for i := 0; i < n; i++ {
				a = append(a, gen(depth+1))
			}
			return ArrayValue(a)
		default:
			o := map[string]Value{}
			keys := []string{"a", "b", "A", "_", "z", "é"}
			n := int(rand() % 4)
			for i := 0; i < n; i++ {
				o[keys[rand()%6]] = gen(depth + 1)
			}
			return ObjectValue(o)
		}
	}
	t.Run("generated_roundtrip_1000", func(t *testing.T) {
		for i := 0; i < 1000; i++ {
			v := gen(0)
			raw, c := EncodeCJ2(v, DocumentLimits)
			if c != "" {
				t.Fatal(c)
			}
			got, c := ParseCJ2(raw, DocumentLimits)
			if c != "" {
				t.Fatal(c)
			}
			again, c := EncodeCJ2(got, DocumentLimits)
			if c != "" || !bytes.Equal(raw, again) {
				t.Fatal("roundtrip")
			}
		}
	})
	t.Run("byte_mutations", func(t *testing.T) {
		base := []byte(`{"a":[1,2,{"b":"x/y"}],"c":true,"d":null}`)
		rejected := 0
		for i := range base {
			for b := 0; b < 256; b++ {
				raw := append([]byte(nil), base...)
				raw[i] = byte(b)
				if bytes.Equal(raw, base) {
					continue
				}
				v, c := ParseCJ2(raw, DocumentLimits)
				if c != "" {
					rejected++
					continue
				}
				again, c := EncodeCJ2(v, DocumentLimits)
				if c != "" || !bytes.Equal(raw, again) {
					t.Fatal("silently normalized")
				}
			}
		}
		if rejected == 0 {
			t.Fatal("no negative mutations")
		}
	})
	t.Run("generated_uints_500", func(t *testing.T) {
		for i := 0; i < 500; i++ {
			n := rand() & MaxUint
			raw, c := EncodeCJ2(UintValue(n), DocumentLimits)
			if c != "" {
				t.Fatal(c)
			}
			v, c := ParseCJ2(raw, DocumentLimits)
			got, ok := v.Uint()
			if c != "" || !ok || got != n {
				t.Fatal("uint bound/type")
			}
		}
	})
}
