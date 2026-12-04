//go:build sluice_jsonstrict_rust

package jsonstrict

import (
	"errors"
	"strings"
	"testing"
)

// TestRustFFIBackendLinked proves this test binary linked and called the Rust
// static library rather than falling back to the pure-Go scanner.
func TestRustFFIBackendLinked(t *testing.T) {
	if !rustBackend {
		t.Fatal("Rust backend build tag is set but rustBackend is false")
	}
	if got := rustABIVersion(); got != 1 {
		t.Fatalf("Rust ABI version = %d, want 1", got)
	}
	if err := CheckNoDuplicateKeys([]byte(`{"a":1,"a":2}`)); !errors.Is(err, ErrDuplicateKey) {
		t.Fatalf("linked Rust scan error = %v, want ErrDuplicateKey", err)
	}
}

// TestRustFFIResultClasses pins every fixed result code to the Go sentinel the
// public API promises, including the unexported trailing/syntax classes.
func TestRustFFIResultClasses(t *testing.T) {
	defaults := defaultScanLimits
	cases := []struct {
		name   string
		raw    string
		limits scanLimits
		want   error
	}{
		{name: "ok", raw: `{}`, limits: defaults},
		{name: "duplicate", raw: `{"a":1,"a":2}`, limits: defaults, want: ErrDuplicateKey},
		{name: "too-deep", raw: `[]`, limits: scanLimits{depth: 0, members: 8, tokens: 8}, want: ErrTooDeep},
		{name: "too-large-members", raw: `{"a":1}`, limits: scanLimits{depth: 8, members: 0, tokens: 8}, want: ErrTooLarge},
		{name: "too-large-tokens", raw: `{}`, limits: scanLimits{depth: 8, members: 8, tokens: 0}, want: ErrTooLarge},
		{name: "trailing", raw: `{} {}`, limits: defaults, want: errTrailingValue},
		{name: "syntax", raw: `{`, limits: defaults, want: errSyntax},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rustCheck([]byte(tc.raw), tc.limits)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("rustCheck(%q) = %v, want nil", tc.raw, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("rustCheck(%q) = %v, want %v", tc.raw, err, tc.want)
			}
		})
	}
}

// TestRustFFIErrorsDoNotEchoInput repeats the public no-leak contract across
// the FFI boundary; Rust result codes carry no input text by construction.
func TestRustFFIErrorsDoNotEchoInput(t *testing.T) {
	const sentinel = "TEST_ONLY_FFI_INPUT_SENTINEL"
	bodies := []string{
		`{"` + sentinel + `":1,"` + sentinel + `":2}`,
		`{"` + sentinel + `":1} x`,
		`{"` + sentinel + `":1,}`,
		`{"` + sentinel + `":1`,
	}
	for _, body := range bodies {
		err := CheckNoDuplicateKeys([]byte(body))
		if err == nil {
			t.Fatalf("body %s: expected an error", body)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("body %s: FFI error leaked input: %v", body, err)
		}
	}
}
