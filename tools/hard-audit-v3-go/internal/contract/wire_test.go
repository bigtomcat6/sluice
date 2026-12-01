package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hard-audit-v3-go/internal/testfixture"
	"strings"
	"testing"
)

func wireValue(t *testing.T, raw []byte) Value {
	t.Helper()
	v, c := ParseCJ2(raw, WireLimits)
	if c != "" {
		t.Fatal(c)
	}
	return v
}
func wireBytes(t *testing.T, v Value) []byte {
	t.Helper()
	raw, c := EncodeCJ2(v, WireLimits)
	if c != "" {
		t.Fatal(c)
	}
	return raw
}
func set(v Value, k string, x Value) Value { o, _ := v.Object(); o[k] = x; return ObjectValue(o) }
func omit(v Value, k string) Value         { o, _ := v.Object(); delete(o, k); return ObjectValue(o) }
func field(v Value, k string) Value        { x, _ := v.Get(k); return x }
func str(v Value) string                   { s, _ := v.String(); return s }
func files(v Value) []Value                { a, _ := field(v, "files").Array(); return a }
func envelopeMembers(v Value) []Value      { a, _ := field(v, "members").Array(); return a }
func replaceManifestFile(v Value, index int, k string, x Value) Value {
	m := field(v, "manifest")
	a := files(m)
	a[index] = set(a[index], k, x)
	return set(v, "manifest", set(m, "files", ArrayValue(a)))
}
func replaceMember(v Value, index int, k string, x Value) Value {
	a := envelopeMembers(v)
	a[index] = set(a[index], k, x)
	return set(v, "members", ArrayValue(a))
}

func TestWire(t *testing.T) {
	cases := []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)}
	for i, c := range cases {
		t.Run([]string{"synthetic", "incident", "go1", "go2", "go3"}[i], func(t *testing.T) {
			b, code := ParseBundle(c.Bundle)
			if code != "" {
				t.Fatal(code)
			}
			raw, code := EncodeBundle(b)
			if code != "" || !bytes.Equal(raw, c.Bundle) {
				t.Fatal("wire equality", code)
			}
			reg := wireValue(t, c.Registry)
			want := str(field(reg, "manifest_sha256"))
			h := ManifestDigest(b.Manifest)
			if hex.EncodeToString(h[:]) != want {
				t.Fatal("literal manifest pin")
			}
			h = InputDigest(c.Bundle)
			if hex.EncodeToString(h[:]) != str(field(reg, "input_sha256")) {
				t.Fatal("literal input pin")
			}
			if h != Digest(sha256.Sum256(append([]byte("HARD_AUDIT_BYTE_BUNDLE_V2\x00"), c.Bundle...))) {
				t.Fatal("input domain")
			}
			if h == ManifestDigest(b.Manifest) {
				t.Fatal("domains aliased")
			}
			original := append([]byte(nil), c.Bundle...)
			c.Bundle[0] = 'x'
			if _, code := EncodeBundle(b); code != "" {
				t.Fatal("borrowed input")
			}
			raw, _ = EncodeBundle(b)
			if !bytes.Equal(raw, original) {
				t.Fatal("input mutation")
			}
		})
	}
	base := wireValue(t, testfixture.Synthetic().Bundle)
	negative := []struct {
		name string
		v    Value
		code Code
	}{
		{"envelope_extra", set(base, "x", UintValue(1)), ESchema}, {"envelope_missing", omit(base, "version"), ESchema},
		{"format", set(base, "format", StringValue("OTHER")), ESchema}, {"version", set(base, "version", UintValue(1)), ESchema}, {"bool_version", set(base, "version", BoolValue(true)), ESchema},
		{"manifest_partial", set(base, "manifest", ObjectValue(map[string]Value{"schema_id": StringValue("HAI_MANIFEST_V2"), "files": field(field(base, "manifest"), "files")})), ESchema},
		{"manifest_root_array", set(base, "manifest", ArrayValue(nil)), ESchema},
		{"member_extra", replaceMember(base, 0, "extra", BoolValue(true)), ESchema},
		{"member_name_unicode", replaceMember(base, 0, "logical_name", StringValue("é")), ESchema},
		{"member_missing", set(base, "members", ArrayValue(envelopeMembers(base)[:1])), ESchema},
		{"member_not_manifest", replaceMember(base, 1, "logical_name", StringValue("candidate-identity.json")), ESchema},
		{"member_none", set(base, "members", ArrayValue(nil)), ESchema},
		{"member_duplicate", set(base, "members", ArrayValue(append(envelopeMembers(base), envelopeMembers(base)[0]))), ESchema},
		{"member_unsorted", set(base, "members", ArrayValue([]Value{envelopeMembers(base)[1], envelopeMembers(base)[0]})), ESchema},
		{"member_payload_noncanonical", replaceMember(base, 0, "data_base64", StringValue(base64.StdEncoding.EncodeToString([]byte("{not json")))), ECanonical},
		{"member_payload_lf", replaceMember(base, 0, "data_base64", StringValue(base64.StdEncoding.EncodeToString([]byte("{}\n")))), ECanonical},
		{"member_sha", replaceManifestFile(base, 0, "sha256", StringValue(strings.Repeat("00", 32))), EDigest},
		{"member_size", replaceManifestFile(set(base, "manifest", set(field(base, "manifest"), "total_bytes", UintValue(31))), 0, "byte_size", UintValue(16)), EDigest},
		{"file_duplicate", set(base, "manifest", set(field(base, "manifest"), "files", ArrayValue([]Value{files(field(base, "manifest"))[0], files(field(base, "manifest"))[0]}))), ESchema},
		{"file_context", replaceManifestFile(base, 0, "candidate", StringValue(strings.Repeat("e", 40))), ESchema},
		{"file_package", replaceManifestFile(base, 0, "package_sha256", StringValue(strings.Repeat("e", 64))), ESchema},
		{"file_auth", replaceManifestFile(base, 0, "authorization_ref", StringValue("SYNTHETIC_AUTH_V2")), ESchema},
		{"file_role", replaceManifestFile(base, 0, "schema_id", StringValue("SYNTHETIC_B_V2")), ESchema},
		{"file_purpose", replaceManifestFile(base, 0, "purpose", StringValue("CANDIDATE_IDENTITY")), ESchema},
		{"file_path", replaceManifestFile(base, 0, "relative_path", StringValue("../approved-a.json")), ESchema},
		{"file_hash_upper", replaceManifestFile(base, 0, "source_record_sha256", StringValue(strings.Repeat("A", 64))), ESchema},
	}
	for _, k := range []string{"manifest_sha256", "input_sha256", "root_sha256", "notes"} {
		negative = append(negative, struct {
			name string
			v    Value
			code Code
		}{"manifest_" + k, set(base, "manifest", set(field(base, "manifest"), k, StringValue(strings.Repeat("a", 64)))), ESchema})
	}
	for _, tc := range negative {
		t.Run(tc.name, func(t *testing.T) {
			if _, c := ParseBundle(wireBytes(t, tc.v)); c != tc.code {
				t.Fatalf("want %s got %s", tc.code, c)
			}
		})
	}
	t.Run("manifest_closed", func(t *testing.T) {
		m := field(base, "manifest")
		o, _ := m.Object()
		for k := range o {
			if _, c := ParseBundle(wireBytes(t, set(base, "manifest", omit(m, k)))); c != ESchema {
				t.Fatal("missing", k, c)
			}
		}
		for _, x := range files(m) {
			o, _ := x.Object()
			for k := range o {
				a := files(m)
				a[0] = omit(a[0], k)
				if _, c := ParseBundle(wireBytes(t, set(base, "manifest", set(m, "files", ArrayValue(a))))); c != ESchema {
					t.Fatal("entry missing", k, c)
				}
			}
			break
		}
		for _, p := range []string{"INCIDENT", "GO_BOUNDARY", "UNKNOWN"} {
			if _, c := ParseBundle(wireBytes(t, set(base, "manifest", set(m, "profile", StringValue(p))))); c != ESchema {
				t.Fatal("profile", p, c)
			}
		}
		for _, k := range []string{"manifest_version", "total_files", "total_bytes"} {
			if _, c := ParseBundle(wireBytes(t, set(base, "manifest", set(m, k, BoolValue(true))))); c != ESchema {
				t.Fatal("bool", k, c)
			}
		}
		for _, date := range []string{"0000-01-01T00:00:00Z", "2026-02-29T00:00:00Z", "2026-01-01T24:00:00Z", "2026-01-01T00:00:60Z"} {
			if _, c := ParseBundle(wireBytes(t, set(base, "manifest", set(m, "created_at_utc", StringValue(date))))); c != ESchema {
				t.Fatal("calendar", c)
			}
		}
	})
	t.Run("base64", func(t *testing.T) {
		for _, raw := range [][]byte{nil, []byte("a"), []byte("ab"), []byte("abc"), bytes.Repeat([]byte{0, 255}, 10), bytes.Repeat([]byte("a"), 262144)} {
			s := base64.StdEncoding.EncodeToString(raw)
			got, c := decodeBody(s)
			if c != "" || !bytes.Equal(got, raw) {
				t.Fatal("roundtrip", c)
			}
		}
		for _, bad := range []string{"QQ", "QQ==\n", "QQ==\r", "Q Q==", "QQ+=", "QQ-_", "Q===", "é", "QR==", "YWJ="} {
			if _, c := decodeBody(bad); c != ECanonical {
				t.Fatal("bad base64", bad, c)
			}
		}
		if _, c := decodeBody(strings.Repeat("A", 349532)); c != EBounds {
			t.Fatal(c)
		}
		if _, c := decodeBody(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), 262145))); c != EBounds {
			t.Fatal("decoded preflight", c)
		}
	})
	t.Run("full_rejected_domain", func(t *testing.T) {
		raw := bytes.Repeat([]byte("x"), 3145728+5000)
		if _, c := ParseBundle(raw); c != EBounds {
			t.Fatal(c)
		}
		want := Digest(sha256.Sum256(append([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"), raw...)))
		if RejectedDigest(raw) != want || RejectedDigest(raw) == RejectedDigest(raw[:3145728]) {
			t.Fatal("prefix digest")
		}
	})
	t.Run("large_wire", func(t *testing.T) {
		v := wireValue(t, testfixture.GoBoundary(1).Bundle)
		m := field(v, "manifest")
		ff := files(m)
		mm := envelopeMembers(v)
		data := []byte(`{"d":"` + strings.Repeat("x", 262136) + `"}`)
		if len(data) != 262144 {
			t.Fatal(len(data))
		}
		h := sha256.Sum256(data)
		for i := range ff {
			ff[i] = set(set(ff[i], "byte_size", UintValue(262144)), "sha256", StringValue(hex.EncodeToString(h[:])))
		}
		for i := range mm {
			mm[i] = set(mm[i], "data_base64", StringValue(base64.StdEncoding.EncodeToString(data)))
		}
		m = set(set(m, "files", ArrayValue(ff)), "total_bytes", UintValue(2097152))
		v = set(set(v, "manifest", m), "members", ArrayValue(mm))
		raw := wireBytes(t, v)
		if len(raw) <= 2097152 || len(raw) > 3145728 {
			t.Fatal("wrong context fixture")
		}
		if _, c := ParseCJ2(raw, DocumentLimits); c != EBounds {
			t.Fatal(c)
		}
		b, c := ParseBundle(raw)
		if c != "" {
			t.Fatal("legal wire", c)
		}
		again, c := EncodeBundle(b)
		if c != "" || !bytes.Equal(raw, again) {
			t.Fatal("large encode", c)
		}
		over := append([]byte(nil), data...)
		over = append(over, ' ')
		bad := replaceMember(v, 0, "data_base64", StringValue(base64.StdEncoding.EncodeToString(over)))
		if _, c := ParseBundle(wireBytes(t, bad)); c != EBounds {
			t.Fatal(c)
		}
	})
	t.Run("count_bound", func(t *testing.T) {
		a := envelopeMembers(base)
		for len(a) < 33 {
			a = append(a, a[0])
		}
		if _, c := ParseBundle(wireBytes(t, set(base, "members", ArrayValue(a)))); c != ESchema {
			t.Fatal(c)
		}
	})
	t.Run("canonical_wire", func(t *testing.T) {
		for _, raw := range [][]byte{append(testfixture.Synthetic().Bundle, '\n'), append([]byte(" "), testfixture.Synthetic().Bundle...), bytes.Replace(testfixture.Synthetic().Bundle, []byte(`{"format"`), []byte(`{"format" `), 1), []byte(`{"version":2,"format":"HARD_AUDIT_BYTE_BUNDLE"}`)} {
			if _, c := ParseBundle(raw); c != ECanonical {
				t.Fatal(c)
			}
		}
	})
	t.Run("manifest_hash_primitive", func(t *testing.T) {
		m := ObjectValue(map[string]Value{"schema_id": StringValue("HAI_MANIFEST_V2"), "files": ArrayValue([]Value{ObjectValue(map[string]Value{"logical_name": StringValue("a.json")})})})
		raw := []byte(`{"files":[{"logical_name":"a.json"}],"schema_id":"HAI_MANIFEST_V2"}`)
		if ManifestDigest(m) != Digest(sha256.Sum256(raw)) {
			t.Fatal("independent CJ2 hash")
		}
	})
	t.Run("encode_rejects", func(t *testing.T) {
		b, c := ParseBundle(testfixture.Synthetic().Bundle)
		if c != "" {
			t.Fatal(c)
		}
		b.Members[0].Data = bytes.Repeat([]byte("x"), 262145)
		if _, c := EncodeBundle(b); c != EBounds {
			t.Fatal(c)
		}
	})

	t.Run("allocation_bounds", func(t *testing.T) {
		if _, c := ParseBundle(bytes.Repeat([]byte("x"), WireMax+1)); c != EBounds {
			t.Fatal(c)
		}
		v := wireValue(t, testfixture.GoBoundary(1).Bundle)
		big := base64.StdEncoding.EncodeToString([]byte(`"` + strings.Repeat("x", 250000-2) + `"`))
		a := envelopeMembers(v)
		a = append(a, ObjectValue(map[string]Value{"logical_name": StringValue("approved-a.json"), "data_base64": StringValue(big)}))
		for i := range a {
			a[i] = set(a[i], "data_base64", StringValue(big))
		}
		// Nine known, unique sorted role names isolate cumulative allocation bounds
		// before the (independently invalid) nine-role profile can be promoted.
		ordered := append([]Value{a[len(a)-1]}, a[:len(a)-1]...)
		if _, c := ParseBundle(wireBytes(t, set(v, "members", ArrayValue(ordered)))); c != EBounds {
			t.Fatal("total preflight", c)
		}
		huge := set(field(base, "manifest"), "unknown", StringValue(strings.Repeat("x", 65536)))
		if _, c := ParseBundle(wireBytes(t, set(base, "manifest", huge))); c != EBounds {
			t.Fatal("manifest bytes", c)
		}
	})
	t.Run("order_and_ownership", func(t *testing.T) {
		m := field(base, "manifest")
		a := files(m)
		a[0], a[1] = a[1], a[0]
		v := set(base, "manifest", set(m, "files", ArrayValue(a)))
		raw := wireBytes(t, v)
		b, c := ParseBundle(raw)
		if c != "" {
			t.Fatal("manifest array ordering", c)
		}
		b.Members[0], b.Members[1] = b.Members[1], b.Members[0]
		before := b.Members[0].LogicalName
		out, c := EncodeBundle(b)
		if c != "" || !bytes.Equal(raw, out) || b.Members[0].LogicalName != before {
			t.Fatal("sorted private members / fixed manifest order", c)
		}
		b.Members[0].Data[0] = 'x'
		fresh, c := ParseBundle(raw)
		if c != "" || fresh.Members[1].Data[0] == 'x' {
			t.Fatal("borrowed decoded buffer")
		}
	})
}
