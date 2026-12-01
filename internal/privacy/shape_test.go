package privacy

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func shapeClass(c byte) byte {
	switch {
	case c >= 'A' && c <= 'Z':
		return 'A'
	case c >= 'a' && c <= 'z':
		return 'a'
	case c >= '0' && c <= '9':
		return '0'
	default:
		return c
	}
}

func sameShapeForm(form, original string) bool {
	if len(form) != len(original) || keyHead(form) != keyHead(original) {
		return false
	}
	head := len(keyHead(original))
	for i := head; i < len(original); i++ {
		if form[i] != original[i] && (original[i] == '-' || original[i] == '_' || original[i] == '.') {
			return false
		}
		if original[i] != '-' && original[i] != '_' && original[i] != '.' && shapeClass(form[i]) != shapeClass(original[i]) {
			return false
		}
	}
	return true
}

func replaceableShapeBytes(v string) int {
	head := len(keyHead(v))
	n := 0
	for i := head; i < len(v); i++ {
		if v[i] != '-' && v[i] != '_' && v[i] != '.' {
			n++
		}
	}
	return n
}

func TestPrivacyFormatShape(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = true
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-shape"}, p)

	raw := "sk_syntheticABC123def456GHI789"
	formatted, err := lease.Replace("API_KEY", raw)
	if err != nil {
		t.Fatalf("format-preserving replace: %v", err)
	}
	if formatted == raw || strings.Contains(formatted, raw) || strings.Contains(formatted, "{{") {
		t.Fatal("format-preserving replacement did not replace the key")
	}
	if !sameShapeForm(formatted, raw) {
		t.Fatalf("formatted value does not keep the vendor prefix, length and character classes: %q", formatted)
	}
	if !strings.HasPrefix(formatted, "sk_") || replaceableShapeBytes(raw) < 6 {
		t.Fatal("format fixture does not exercise the vendor prefix and random minimum")
	}

	again := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-shape-other"}, p)
	if repeated := mustReplace(t, again, "API_KEY", raw); repeated != formatted {
		t.Fatalf("format-preserving output was not deterministic: %q != %q", repeated, formatted)
	}
	rebuilt := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	rebuiltLease := mustBegin(t, rebuilt, Scope{SessionHMAC: "synthetic-session-shape-rebuild"}, p)
	if repeated := mustReplace(t, rebuiltLease, "API_KEY", raw); repeated != formatted {
		t.Fatal("format-preserving output changed after rebuild")
	}

	for _, fallback := range []struct {
		kind  string
		value string
	}{
		{"API_KEY", "sk_abc1"},                // shorter than 8 bytes
		{"API_KEY", "sk_ABC12"},               // fewer than 6 replaceable characters
		{"EMAIL", "synthetic@example.test"},   // personal data is not shaped
		{"PASSWORD", "has space 12345"},       // not a shape-safe alphabet
		{"SECRET", "--------"},                // no replaceable characters
		{"SECRET", strings.Repeat("a", 4097)}, // over 4096 bytes
	} {
		got, err := lease.Replace(fallback.kind, fallback.value)
		if err != nil {
			t.Fatalf("fallback %s: %v", fallback.kind, err)
		}
		if !strings.HasPrefix(got, "{{") || got == fallback.value {
			t.Fatalf("%s fallback did not use a normal placeholder", fallback.kind)
		}
	}

	unsafe := "密码-synthetic-0001"
	got, err := lease.Replace("PASSWORD", unsafe)
	if err != nil {
		t.Fatalf("multibyte fallback: %v", err)
	}
	if !strings.HasPrefix(got, "{{") || !utf8.ValidString(got) {
		t.Fatal("unsafe format fallback broke UTF-8")
	}

	separated := "sk-proj-Ab12_Cd34.Ef56"
	separatedForm, err := lease.Replace("API_KEY", separated)
	if err != nil {
		t.Fatalf("separated shape: %v", err)
	}
	if !sameShapeForm(separatedForm, separated) {
		t.Fatalf("fixed separators changed: %q", separatedForm)
	}

	hexValue := "9f2c4e1a7b3d5c8e9f2c4e1a7b3d5c8e"
	hexForm, err := lease.Replace("SECRET", hexValue)
	if err != nil {
		t.Fatalf("hex shape: %v", err)
	}
	if len(hexForm) != len(hexValue) || strings.Trim(hexForm, "0123456789abcdef") != "" || hexForm == hexValue {
		t.Fatalf("hex key did not stay lowercase hex: %q", hexForm)
	}

	longValue := strings.Repeat("a", 4096)
	longForm, err := lease.Replace("SECRET", longValue)
	if err != nil {
		t.Fatalf("4096-byte shape: %v", err)
	}
	if len(longForm) != len(longValue) || strings.Contains(longForm, "{{") || longForm == longValue {
		t.Fatal("4096-byte value was not shaped")
	}

	seam := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	seam.shapeSeedOverride = func(kind, value string) []byte {
		return bytes.Repeat([]byte{10}, 32)
	}
	seamLease := mustBegin(t, seam, Scope{SessionHMAC: "synthetic-session-shape-collision"}, p)
	first := mustReplace(t, seamLease, "SECRET", "sk_bbbbbb")
	if _, err := seamLease.Replace("SECRET", "sk_cccccc"); err == nil {
		t.Fatal("format collision with an existing shaped output was accepted")
	}
	if got, ok := seamLease.snapshotMappings()[first]; !ok || got != "sk_bbbbbb" {
		t.Fatal("format collision revoked the existing mapping")
	}
	identicalLease := mustBegin(t, seam, Scope{SessionHMAC: "synthetic-session-shape-identical"}, p)
	if _, err := identicalLease.Replace("SECRET", "sk_aaaaaa"); err == nil {
		t.Fatal("format output identical to the original was accepted")
	}
}
