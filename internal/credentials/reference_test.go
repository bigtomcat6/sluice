package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Rejecting references or resolving them during parsing breaks config-only validation.
func TestHotCredentialReferences(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "router-key")
	authPath := filepath.Join(t.TempDir(), "auth.json")
	for _, tc := range []struct{ raw, auth, kind, env, path, id string }{
		{"{env:HOT_KEY}", "", "env", "HOT_KEY", "", ""},
		{"{file:" + keyPath + "}", "", "file", "", keyPath, ""},
		{"{opencode:commandcode2}", authPath, "opencode", "", authPath, "commandcode2"},
	} {
		ref, err := ParseReference(tc.raw, tc.auth)
		if err != nil || ref != (Ref{Kind: tc.kind, Env: tc.env, Path: tc.path, ProviderID: tc.id}) {
			t.Fatalf("reference kind mismatch: %v", err)
		}
	}
	for _, raw := range []string{"plain-secret-sentinel", "{env:}", "{file:relative}", "{file:/dev/null}", "{opencode:p}"} {
		if _, err := ParseReference(raw, ""); err == nil || strings.Contains(err.Error(), "plain-secret-sentinel") {
			t.Fatal("unsafe reference accepted or echoed")
		}
	}
}

// Accepting trailing text, malformed names or control bytes breaks the pure
// reference boundary. Bounds preserve the existing V2 reference text rules.
func TestHotReferenceSyntaxBoundary(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "key")
	authPath := filepath.Join(t.TempDir(), "auth.json")
	for _, tc := range []struct{ name, raw, auth string }{
		{"plaintext", "synthetic-plaintext-key", ""},
		{"trailing", "{env:HOT_KEY}synthetic-secret", ""},
		{"trailing-brace", "{opencode:wanted}synthetic-secret}", authPath},
		{"file-trailing-brace", "{file:" + keyPath + "}synthetic-secret}", ""},
		{"prefix", "synthetic-secret{env:HOT_KEY}", ""},
		{"missing-close", "{env:HOT_KEY", ""},
		{"nested", "{opencode:{wanted}}", authPath},
		{"env-digit", "{env:1HOT_KEY}", ""},
		{"env-space", "{env:HOT KEY}", ""},
		{"env-long", "{env:" + strings.Repeat("a", 129) + "}", ""},
		{"empty-entry", "{opencode:}", authPath},
		{"entry-control", "{opencode:wanted\n}", authPath},
		{"entry-long", "{opencode:" + strings.Repeat("a", 257) + "}", authPath},
		{"entry-invalid-utf8", "{opencode:\xff}", authPath},
		{"file-nul", "{file:" + keyPath + "\x00}", ""},
		{"file-control", "{file:" + keyPath + "\x7f}", ""},
		{"file-long", "{file:" + keyPath + strings.Repeat("a", 4096) + "}", ""},
		{"auth-relative", "{opencode:wanted}", "relative"},
		{"auth-control", "{opencode:wanted}", authPath + "\n"},
		{"auth-long", "{opencode:wanted}", authPath + strings.Repeat("a", 4096)},
		{"unknown-source", "{unknown:synthetic-secret}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := ParseReference(tc.raw, tc.auth)
			if err == nil || ref != (Ref{}) {
				t.Fatal("invalid reference accepted")
			}
			if strings.Contains(err.Error()+SafeReason(err), "synthetic-") {
				t.Fatal("reference error leaked input")
			}
		})
	}
}

// Looking up values or stat-ing paths in ParseReference would reject these
// syntactically valid references before request/switch-time resolution.
func TestHotReferenceDoesNotReadSources(t *testing.T) {
	t.Setenv("HOT_REFERENCE_ONLY", "synthetic-invalid\nkey")
	authPath := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(authPath, []byte("synthetic-not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, tc := range []struct{ raw, auth string }{
		{"{env:HOT_REFERENCE_ONLY}", ""},
		{"{file:" + dir + "}", ""},
		{"{opencode:wanted}", authPath},
		{"{opencode:entry with spaces:and-colon}", authPath},
		{"{opencode:" + strings.Repeat("a", 256) + "}", authPath},
		{"{env:_" + strings.Repeat("a", 127) + "}", ""},
	} {
		if _, err := ParseReference(tc.raw, tc.auth); err != nil {
			t.Fatal("parser read a source or narrowed existing reference syntax")
		}
	}
	longPath := "/" + strings.Repeat("a", 4095)
	if runtime.GOOS == "windows" {
		longPath = `C:\` + strings.Repeat("a", 4093)
	}
	if _, err := ParseReference("{file:"+longPath+"}", ""); err != nil {
		t.Fatal("maximum reference path rejected")
	}
}

// All OS lexical branches run on every host, including the DOS device aliases.
func TestHotCredentialPathRules(t *testing.T) {
	for _, tc := range []struct {
		path        string
		windows, ok bool
	}{
		{"/tmp/auth.json", false, true},
		{"/tmp/../auth.json", false, true},
		{"/tmp/../dev/null", false, false},
		{"//dev/null", false, false},
		{"/dev", false, false},
		{"/", false, false},
		{"/tmp/..", false, false},
		{"/tmp/auth/", false, false},
		{"relative", false, false},
		{"https://host/auth", false, false},
		{`C:\auth.json`, true, true},
		{`C:/auth.json`, true, true},
		{`C:auth.json`, true, false},
		{`\auth.json`, true, false},
		{`\\server\share\auth.json`, true, true},
		{`\\server`, true, false},
		{`\\server\`, true, false},
		{`\\server\\auth.json`, true, false},
		{`C:\NUL.txt`, true, false},
		{`C:\con`, true, false},
		{`C:\PRN. `, true, false},
		{`C:\AUX:key`, true, false},
		{`C:\COM1`, true, false},
		{`C:\LPT9.txt`, true, false},
		{`C:\COM¹.txt`, true, false},
		{`C:\LPT³`, true, false},
		{`\\?\C:\auth.json`, true, false},
		{`\\.\C:\auth.json`, true, false},
		{`//?/C:/auth.json`, true, false},
		{`//./C:/auth.json`, true, false},
		{`C:\`, true, false},
		{`C:`, true, false},
		{`C:\dir\`, true, false},
		{"/" + strings.Repeat("a", 4096), false, true},
		{"/tmp/\x01auth", false, true},
	} {
		if (CredentialPathReason(tc.path, tc.windows) == "") != tc.ok {
			t.Fatal("incorrect lexical path classification")
		}
	}
}
