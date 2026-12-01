package session

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func testSecret() []byte { return bytes.Repeat([]byte{0x2a}, 32) }
func assertSessionCode(t *testing.T, err error, want string) {
	t.Helper()
	var se *Error
	if err == nil || !errors.As(err, &se) || se.Code != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}
func TestConflictingSessionHeadersRejected(t *testing.T) {
	_, err := IdentifyEndpoint(http.Header{"X-Session-Id": {"session-a"}, "X-Session-Affinity": {"session-b"}}, "deepseek", testSecret())
	assertSessionCode(t, err, CodeSessionHeaderConflict)
}
func TestIdentifyAliasesCaseInsensitive(t *testing.T) {
	for _, alias := range []string{"x-router-session", "x-opencode-session", "x-session-affinity", "x-session-id"} {
		t.Run(alias, func(t *testing.T) {
			want, err := IdentifyEndpoint(http.Header{"X-Session-Id": {"session-1"}}, "deepseek", testSecret())
			if err != nil {
				t.Fatal(err)
			}
			for _, spelling := range []string{alias, http.CanonicalHeaderKey(alias), strings.ToUpper(alias)} {
				got, err := IdentifyEndpoint(http.Header{spelling: {"session-1"}}, "deepseek", testSecret())
				if err != nil || got != want {
					t.Fatal("alias changed identity", err)
				}
			}
		})
	}
}
func TestIdentifySameValueAcrossAliasesAccepted(t *testing.T) {
	want, _ := IdentifyEndpoint(http.Header{"X-Session-Id": {"session-1"}}, "deepseek", testSecret())
	got, err := IdentifyEndpoint(http.Header{"X-Session-Id": {"session-1"}, "X-Router-Session": {"session-1"}, "X-Opencode-Session": {"session-1"}, "X-Session-Affinity": {"session-1"}}, "deepseek", testSecret())
	if err != nil || got != want {
		t.Fatal("identical aliases changed identity", err)
	}
}
func TestIdentifyLengthBounds(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		ok        bool
	}{{"one byte", "a", true}, {"256 bytes", strings.Repeat("a", 256), true}, {"257 bytes", strings.Repeat("a", 257), false}, {"empty value", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := IdentifyEndpoint(http.Header{"X-Session-Id": {tc.raw}}, "deepseek", testSecret())
			if (err == nil) != tc.ok {
				t.Fatal("length policy changed", err)
			}
		})
	}
}
func TestIdentifyCharacterRejections(t *testing.T) {
	for _, tc := range []struct{ name, raw, code string }{{"comma joined", "a,b", CodeSessionHeaderConflict}, {"space", "a b", CodeSessionInvalid}, {"tab", "a\tb", CodeSessionInvalid}, {"control", "a\x01b", CodeSessionInvalid}, {"non ascii", "café", CodeSessionInvalid}, {"delete", "a\x7fb", CodeSessionInvalid}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := IdentifyEndpoint(http.Header{"X-Session-Id": {tc.raw}}, "deepseek", testSecret())
			assertSessionCode(t, err, tc.code)
		})
	}
}
func TestIdentifyRejectionCodes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		h        http.Header
		endpoint string
		secret   []byte
		code     string
	}{
		{"missing", http.Header{}, "deepseek", testSecret(), CodeSessionRequired},
		{"multiple values one alias", http.Header{"X-Session-Id": {"a", "b"}}, "deepseek", testSecret(), CodeSessionHeaderConflict},
		{"empty endpoint", http.Header{"X-Session-Id": {"a"}}, "", testSecret(), CodeModelRequired},
		{"empty secret", http.Header{"X-Session-Id": {"a"}}, "deepseek", nil, CodeSecretInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := IdentifyEndpoint(tc.h, tc.endpoint, tc.secret)
			assertSessionCode(t, err, tc.code)
		})
	}
}
func TestIdentifyDeterministicAndSeparated(t *testing.T) {
	h := http.Header{"X-Session-Id": {"raw-session"}}
	base, err := IdentifyEndpoint(h, "deepseek", testSecret())
	if err != nil || len(base) != 64 {
		t.Fatal("invalid HMAC", err)
	}
	again, _ := IdentifyEndpoint(h, "deepseek", testSecret())
	if base != again {
		t.Fatal("nondeterministic HMAC")
	}
	otherRaw, _ := IdentifyEndpoint(http.Header{"X-Session-Id": {"raw-session-2"}}, "deepseek", testSecret())
	otherEndpoint, _ := IdentifyEndpoint(h, "other-endpoint", testSecret())
	otherSecret, _ := IdentifyEndpoint(h, "deepseek", bytes.Repeat([]byte{0x2b}, 32))
	for _, got := range []string{otherRaw, otherEndpoint, otherSecret} {
		if got == base {
			t.Fatal("HMAC tuple not separated")
		}
	}
}
func TestIdentifyErrorsNeverEchoRawValue(t *testing.T) {
	const sentinel = "SENTINEL-RAW-SESSION-VALUE"
	for _, h := range []http.Header{{"X-Session-Id": {sentinel}, "X-Router-Session": {sentinel + "-x"}}, {"X-Session-Id": {strings.Repeat(sentinel, 20)}}} {
		_, err := IdentifyEndpoint(h, "deepseek", testSecret())
		if err == nil || strings.Contains(err.Error(), sentinel) {
			t.Fatal("raw identity leaked", err)
		}
	}
}
