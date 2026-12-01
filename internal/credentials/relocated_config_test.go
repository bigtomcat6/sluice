package credentials

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCredentialPathClassificationBothOS relocates the schema-2 config
// TestCredentialPathClassification assertion table verbatim. It is a pure
// lexical credentials rule, so it belongs to ParseReference's package rather
// than the declaration parser. Both OS branches run on every host; no file or
// account is accessed.
func TestCredentialPathClassificationBothOS(t *testing.T) {
	for _, tc := range []struct {
		name, path      string
		windows, wantOK bool
	}{
		{"unix absolute", "/home/me/.local/share/opencode/auth.json", false, true},
		{"unix relative", "auth.json", false, false},
		{"unix device", "/dev/null", false, false},
		{"unix device via traversal", "/tmp/../dev/null", false, false},
		{"unix device via double slash", "//dev/null", false, false},
		{"unix device via dot segment", "/tmp/./../dev/tty", false, false},
		{"unix normalized absolute", "/tmp/../tmp/opencode/auth.json", false, true},
		{"unix normalized root", "/tmp/..", false, false},
		{"unix directory", "/home/me/opencode/", false, false},
		{"unix root", "/", false, false},
		{"unix url", "https://example.com/auth.json", false, false},
		{"windows drive absolute", `C:\Users\example\AppData\Roaming\opencode\auth.json`, true, true},
		{"windows drive absolute slashes", "C:/Users/example/opencode/auth.json", true, true},
		{"windows unc share", `\\server\share\auth.json`, true, true},
		{"windows relative", `opencode\auth.json`, true, false},
		{"windows reserved NUL", `C:\NUL`, true, false},
		{"windows reserved NUL extension", `C:\tmp\NUL.txt`, true, false},
		{"windows reserved CON", `C:\CON`, true, false},
		{"windows reserved COM1", `C:\com1`, true, false},
		{"windows reserved COM superscript 1", `C:\COM¹`, true, false},
		{"windows reserved COM superscript 2", `C:\com²`, true, false},
		{"windows reserved LPT superscript 3", `C:\LPT³`, true, false},
		{"windows reserved COM superscript extension", `C:\tmp\COM¹.txt`, true, false},
		{"windows device namespace dot", `\\.\C:\auth.json`, true, false},
		{"windows device namespace question", `\\?\C:\auth.json`, true, false},
		{"windows drive root", `C:\`, true, false},
		{"windows url", "https://example.com/auth.json", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (CredentialPathReason(tc.path, tc.windows) == "") != tc.wantOK {
				t.Fatal("incorrect path classification")
			}
		})
	}
}

// TestOpenCodeReferenceRequiresSafeAuthPath relocates the schema-2 config
// TestOpenCodeCredentialReference assertion: a valid {opencode:...} reference
// selects its entry id and composes the supplied absolute auth path, and an
// unsafe auth path is rejected without any file access.
func TestOpenCodeReferenceRequiresSafeAuthPath(t *testing.T) {
	authPath := filepath.Join(t.TempDir(), "missing-auth.json")
	ref, err := ParseReference("{opencode:synthetic-entry}", authPath)
	if err != nil || ref != (Ref{Kind: KindOpenCode, Path: authPath, ProviderID: "synthetic-entry"}) {
		t.Fatal("opencode reference differs", ref, err)
	}
	for _, bad := range []string{"auth.json", "/dev/null", "/tmp/../dev/null"} {
		if _, err := ParseReference("{opencode:synthetic-entry}", bad); err == nil {
			t.Fatal("unsafe credential file accepted", bad)
		}
	}
}

// TestOpenCodeCredentialFileOnWindows relocates the schema-2 config
// TestOpenCodeCredentialFileOnWindows assertion to the reference boundary.
func TestOpenCodeCredentialFileOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive-letter syntax is only absolute on Windows")
	}
	if _, err := ParseReference("{opencode:synthetic-entry}", `C:\Users\example\opencode\auth.json`); err != nil {
		t.Fatal("valid Windows auth path rejected", err)
	}
	if _, err := ParseReference("{opencode:synthetic-entry}", `C:\NUL`); err == nil {
		t.Fatal("DOS device accepted")
	}
}

// TestRelocatedConfigReferenceDiagnostics relocates the schema-2 config
// TestHotReferenceDiagnostics subtest table to ParseReference. The config-level
// opencode_auth_file dependency no longer exists; supplying an auth path is now
// an explicit ParseReference argument, so "missing" and "empty" auth both mean
// "no valid auth path". The removed TOML field itself is rejected by
// config.TestSchema3RejectsRemovedOpenCodeAuthFile (F8).
func TestRelocatedConfigReferenceDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, raw, auth string }{
		{"missing auth", "{opencode:synthetic-entry-sentinel}", ""},
		{"empty auth", "{opencode:synthetic-entry-sentinel}", ""},
		{"relative auth", "{opencode:synthetic-entry-sentinel}", "synthetic-auth-sentinel"},
		{"empty opencode entry", "{opencode:}", ""},
		{"nested opencode entry", "{opencode:{synthetic-entry-sentinel}}", ""},
		{"control opencode entry", "{opencode:synthetic-entry-sentinel\n}", ""},
		{"unclosed opencode", "{opencode:synthetic-entry-sentinel", ""},
		{"bad env", "{env:synthetic-entry-sentinel}", ""},
		{"relative file", "{file:synthetic-entry-sentinel}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := ParseReference(tc.raw, tc.auth)
			if err == nil || ref != (Ref{}) {
				t.Fatal("invalid reference accepted")
			}
			if strings.Contains(err.Error(), "synthetic-entry-sentinel") || strings.Contains(err.Error(), "synthetic-auth-sentinel") {
				t.Fatal("reference or auth path leaked", err)
			}
		})
	}
}

// TestRelocatedConfigCredentialPresence relocates the schema-2 config
// TestV2CredentialPresence assertion: syntactically valid opencode references
// are accepted with a supplied auth path even when the file does not exist
// (the parser never reads it), while malformed selectors and unsafe auth paths
// are rejected.
func TestRelocatedConfigCredentialPresence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "missing-auth.json")
	for _, raw := range []string{"{opencode:example-chat}", "{opencode:example-code}"} {
		if _, err := ParseReference(raw, file); err != nil {
			t.Fatal("parser read a missing source", err)
		}
	}
	if _, err := ParseReference("{opencode:}", file); err == nil {
		t.Fatal("empty opencode selector accepted")
	}
	for _, auth := range []string{"relative/auth.json", "/dev/null"} {
		if _, err := ParseReference("{opencode:example-chat}", auth); err == nil {
			t.Fatal("unsafe opencode auth path accepted")
		}
	}
}
