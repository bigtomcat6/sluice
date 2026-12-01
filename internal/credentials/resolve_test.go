package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestHotFileKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, []byte("synthetic-secret\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	value, err := Resolve(context.Background(), Ref{Kind: KindFile, Path: path})
	if err != nil || value != "synthetic-secret" {
		t.Fatal("file key unavailable")
	}
}

// Missing byte/length checks would permit an unsafe Authorization value.
func TestHotValidKey(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"minimum", "!", true},
		{"maximum", strings.Repeat("~", 8192), true},
		{"empty", "", false},
		{"oversize", strings.Repeat("a", 8193), false},
		{"space", "synthetic secret", false},
		{"tab", "synthetic\tsecret", false},
		{"injection", "synthetic-secret\r\nX-Test: injected", false},
		{"nul", "synthetic\x00secret", false},
		{"delete", "synthetic\x7fsecret", false},
		{"non-ascii", "synthetic-é", false},
		{"invalid-utf8", "synthetic-\xff", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ValidKey(tc.value) != tc.want {
				t.Fatal("incorrect key boundary validation")
			}
		})
	}
}

// Bypassing the shared Resolve exit must not permit invalid env/OpenCode keys;
// file normalization may remove exactly one terminal LF or CRLF, nothing else.
func TestHotResolveKeyBoundary(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"empty", ""},
		{"oversize", strings.Repeat("s", 8193)},
		{"space", "synthetic-secret with-space"},
		{"leading-space", " synthetic-secret"},
		{"tab", "synthetic-secret\tkey"},
		{"injection", "synthetic-secret\r\nX-Test: injected"},
		{"double-lf", "synthetic-secret\n\n"},
		{"double-crlf", "synthetic-secret\r\n\r\n"},
		{"bare-cr", "synthetic-secret\r"},
		{"non-ascii", "synthetic-secret-é"},
	} {
		for _, kind := range []string{KindEnv, KindFile, KindOpenCode} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ref := Ref{Kind: kind}
				switch kind {
				case KindEnv:
					t.Setenv("HOT_BOUNDARY_KEY", tc.value)
					ref.Env = "HOT_BOUNDARY_KEY"
				case KindFile:
					ref.Path = filepath.Join(t.TempDir(), "key")
					if err := platform.WritePrivateFile(ref.Path, []byte(tc.value)); err != nil {
						t.Fatal(err)
					}
				case KindOpenCode:
					keyJSON, err := json.Marshal(tc.value)
					if err != nil {
						t.Fatal(err)
					}
					ref.Path = writeAuthFile(t, `{"wanted":{"type":"api","key":`+string(keyJSON)+`}}`)
					ref.ProviderID = "wanted"
				}
				got, err := Resolve(context.Background(), ref)
				if err == nil || got != "" {
					t.Fatal("invalid key returned by Resolve")
				}
				if SafeReason(err) == "" || strings.Contains(err.Error()+SafeReason(err), "synthetic-secret") ||
					(tc.value != "" && strings.Contains(err.Error()+SafeReason(err), tc.value)) {
					t.Fatal("failure reason empty or leaked synthetic key")
				}
			})
		}
	}
}

func TestHotFileNormalizationAndReread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	ref := Ref{Kind: KindFile, Path: path}
	if err := platform.WritePrivateFile(path, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ raw, want string }{
		{"synthetic-first-key", "synthetic-first-key"},
		{"synthetic-second-key\n", "synthetic-second-key"},
		{"synthetic-third-key\r\n", "synthetic-third-key"},
		{strings.Repeat("s", 8192) + "\r\n", strings.Repeat("s", 8192)},
	} {
		if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := Resolve(context.Background(), ref); err != nil || got != tc.want {
			t.Fatal("file normalization or per-call reread failed")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := Resolve(context.Background(), ref); got != "" || credCode(t, err) != CodeMissing {
		t.Fatal("removed key file was cached")
	}
}

func TestHotEnvAndOpenCodeDoNotTrim(t *testing.T) {
	for _, suffix := range []string{"\n", "\r\n"} {
		t.Setenv("HOT_NO_TRIM", "synthetic-secret"+suffix)
		keyJSON, err := json.Marshal("synthetic-secret" + suffix)
		if err != nil {
			t.Fatal(err)
		}
		path := writeAuthFile(t, `{"wanted":{"type":"api","key":`+string(keyJSON)+`}}`)
		for _, ref := range []Ref{{Kind: KindEnv, Env: "HOT_NO_TRIM"}, {Kind: KindOpenCode, Path: path, ProviderID: "wanted"}} {
			if got, err := Resolve(context.Background(), ref); err == nil || got != "" || strings.Contains(SafeReason(err), "synthetic-secret") {
				t.Fatal("non-file key was trimmed or exposed")
			}
		}
	}
	t.Setenv("HOT_NO_TRIM", strings.Repeat("s", 8192))
	if got, err := Resolve(context.Background(), Ref{Kind: KindEnv, Env: "HOT_NO_TRIM"}); err != nil || len(got) != 8192 {
		t.Fatal("maximum env key rejected")
	}
}

func TestHotFileSourceBoundary(t *testing.T) {
	for _, name := range []string{"symlink", "directory", "permissions", "oversize"} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && (name == "symlink" || name == "permissions") {
				t.Skip("symlink privilege and mode-bit checks are Unix-only; lexical Windows tests still run")
			}
			path := filepath.Join(t.TempDir(), "synthetic-secret-key")
			want := CodeFileInvalid
			switch name {
			case "directory":
				if err := platform.EnsurePrivateDir(path); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(t.TempDir(), "key")
				if err := platform.WritePrivateFile(target, []byte("synthetic-secret")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if err := platform.WritePrivateFile(path, []byte("synthetic-secret")); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
				want = CodePermissionDenied
			case "oversize":
				if err := platform.WritePrivateFile(path, []byte(strings.Repeat("s", 8195))); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Resolve(context.Background(), Ref{Kind: KindFile, Path: path})
			if got != "" || credCode(t, err) != want {
				t.Fatal("unsafe key file accepted or miscategorized")
			}
			if strings.Contains(err.Error()+SafeReason(err), "synthetic-secret") {
				t.Fatal("source error leaked path or key")
			}
		})
	}
}

func TestHotOpenCodeSelectedEntryBoundary(t *testing.T) {
	path := writeAuthFile(t, `{
		"wanted":{"type":"api","key":"synthetic-selected-key"},
		"invalid-key":{"type":"api","key":"synthetic-secret\r\nInjected: bad"},
		"invalid-shape":{"type":7,"key":{"secret":"synthetic-secret"}},
		"oauth":{"type":"oauth","access":"synthetic-secret","refresh":"synthetic-secret"}
	}`)
	if got, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}); err != nil || got != "synthetic-selected-key" {
		t.Fatal("unselected invalid entry affected selected API key")
	}
	for _, tc := range []struct{ id, code string }{{"invalid-key", CodeFileInvalid}, {"invalid-shape", CodeFileInvalid}, {"oauth", CodeTypeNotSupported}} {
		got, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: tc.id})
		if got != "" || credCode(t, err) != tc.code || strings.Contains(err.Error()+SafeReason(err), "synthetic-secret") {
			t.Fatal("selected invalid entry accepted or exposed")
		}
	}
}

// Error details, unknown codes, wrapped external errors and forged categories
// cannot become a caller-visible safe reason.
func TestHotSafeReason(t *testing.T) {
	fallback := SafeReason(errors.New("synthetic-external-secret"))
	if fallback == "" || strings.Contains(fallback, "synthetic-") {
		t.Fatal("unsafe fallback")
	}
	for _, code := range []string{CodeMissing, CodeTypeNotSupported, CodeFileInvalid, CodePermissionDenied} {
		err := &Error{Code: code, Detail: "synthetic-forged-secret"}
		if reason := SafeReason(err); reason != code {
			t.Fatal("safe category lost or forged detail exposed")
		}
		if SafeReason(fmt.Errorf("synthetic-wrapper-secret: %w", err)) != fallback {
			t.Fatal("non-package wrapper did not use fixed fallback")
		}
	}
	var nilCredential *Error
	for _, err := range []error{
		nil, nilCredential, context.Canceled,
		&Error{Code: "synthetic-forged-code", Detail: "synthetic-forged-secret"},
		&platform.Error{Code: CodeMissing, Detail: "synthetic-external-secret"},
		fmt.Errorf("synthetic-wrapper-secret: %w", errors.New("synthetic-external-secret")),
	} {
		if SafeReason(err) != fallback {
			t.Fatal("external or unknown category did not use fixed fallback")
		}
	}
}

// A typed-nil external error is not a package error and must not be unwrapped.
func TestHotSafeReasonTypedNilExternal(t *testing.T) {
	var err *fs.PathError
	if SafeReason(err) != "credential unavailable" {
		t.Fatal("typed-nil external error did not use fixed fallback")
	}
}

type hotExternalUnwrapError struct{}

func (hotExternalUnwrapError) Error() string { panic("external Error called") }
func (hotExternalUnwrapError) Unwrap() error { panic("external Unwrap called") }

type hotExternalAsError struct{}

func (hotExternalAsError) Error() string { panic("external Error called") }
func (hotExternalAsError) As(any) bool   { panic("external As called") }

// Traversing or formatting arbitrary errors executes untrusted methods.
func TestHotSafeReasonDoesNotInspectExternal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unwrap", hotExternalUnwrapError{}},
		{"as", hotExternalAsError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if SafeReason(tc.err) != "credential unavailable" {
				t.Fatal("external error did not use fixed fallback")
			}
		})
	}
}

func TestHotResolveErrorsDoNotEchoReferenceFields(t *testing.T) {
	path := writeAuthFile(t, `{"synthetic-secret":{"type":"oauth","access":"synthetic-secret"}}`)
	for _, ref := range []Ref{
		{Kind: "synthetic-secret"},
		{Kind: KindEnv, Env: "synthetic-secret\ninvalid-name"},
		{Kind: KindOpenCode, Path: path, ProviderID: "synthetic-secret"},
		{Kind: KindOpenCode, Path: path, ProviderID: "synthetic-secret-missing"},
	} {
		got, err := Resolve(context.Background(), ref)
		if got != "" || err == nil || strings.Contains(err.Error()+SafeReason(err), "synthetic-secret") {
			t.Fatal("credential error echoed untrusted reference field")
		}
	}
}

// Task 7 gives managed_local a real private-accounts source. A metadata-only
// reference (no accounts path or account ID) must still never resolve a secret
// and must not borrow another source; the positive path is covered by
// TestManagedKeyReadEachRequestNoFallback.
func TestManagedLocalRemainsUnsupported(t *testing.T) {
	key, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal})
	if key != "" || err == nil {
		t.Fatal("metadata-only managed kind unexpectedly resolved a secret")
	}
	assertNoSentinels(t, err)
}

// Synthetic secret material. None of these values are real credentials; tests
// assert they never appear in error or log-like strings.
const (
	sentinelSelectedKey = "SYNTH-SELECTED-API-KEY-0001"
	sentinelOtherKey    = "SYNTH-UNSELECTED-API-KEY-0002"
	sentinelAccess      = "SYNTH-ACCESS-SENTINEL-0003"
	sentinelRefresh     = "SYNTH-REFRESH-SENTINEL-0004"
	sentinelEnvKey      = "SYNTH-ENV-API-KEY-0005"
	sentinelReplaceKey  = "SYNTH-REPLACEMENT-KEY-0009"
)

func writeAuthFile(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := platform.WritePrivateFile(path, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	return path
}

func credCode(t *testing.T, err error) string {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *credentials.Error", err)
	}
	return ce.Code
}

func assertNoSentinels(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	text := fmt.Sprintf("%v", err) + fmt.Sprintf("%+v", err)
	for _, sentinel := range []string{sentinelSelectedKey, sentinelOtherKey, sentinelAccess, sentinelRefresh, sentinelEnvKey, sentinelReplaceKey} {
		if strings.Contains(text, sentinel) {
			t.Fatalf("error leaked secret sentinel %q: %v", sentinel, err)
		}
	}
}

// TestOAuthRejectedWithoutWritingSource is the plan's mandated negative case:
// an OAuth entry must never be borrowed as an API key, and the source file must
// be byte-identical afterwards.
func TestOAuthRejectedWithoutWritingSource(t *testing.T) {
	raw := []byte(`{"openai":{"type":"oauth","access":"TEST_ACCESS","refresh":"TEST_REFRESH","expires":1}}`)
	path := writeAuthFile(t, string(raw))
	_, err := Resolve(context.Background(), Ref{
		Kind: "opencode", Path: path, ProviderID: "openai",
	})
	if code := credCode(t, err); code != CodeTypeNotSupported {
		t.Fatalf("OAuth must reach type rejection: code = %s, want %s", code, CodeTypeNotSupported)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, after) {
		t.Fatal("credential source was modified")
	}
}

func TestResolveEnvExactName(t *testing.T) {
	t.Setenv("T04_ROUTER_KEY", sentinelEnvKey)
	t.Setenv("T04_ROUTER_KEY_EXTRA", "SYNTH-DECOY-0006")

	got, err := Resolve(context.Background(), Ref{Kind: KindEnv, Env: "T04_ROUTER_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	if got != sentinelEnvKey {
		t.Fatalf("key = %q, want the exact variable value", got)
	}

	// The environment is re-read on every call; nothing is cached.
	t.Setenv("T04_ROUTER_KEY", "SYNTH-ENV-API-KEY-0007")
	got, err = Resolve(context.Background(), Ref{Kind: KindEnv, Env: "T04_ROUTER_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "SYNTH-ENV-API-KEY-0007" {
		t.Fatalf("key = %q, want the updated variable value", got)
	}

	if _, err := Resolve(context.Background(), Ref{Kind: KindEnv, Env: "T04_ROUTER_ABSENT"}); credCode(t, err) != CodeMissing {
		t.Fatalf("absent variable: code = %s, want %s", credCode(t, err), CodeMissing)
	}
	t.Setenv("T04_ROUTER_EMPTY", "")
	if _, err := Resolve(context.Background(), Ref{Kind: KindEnv, Env: "T04_ROUTER_EMPTY"}); credCode(t, err) != CodeMissing {
		t.Fatalf("empty variable: code = %s, want %s", credCode(t, err), CodeMissing)
	}
	if _, err := Resolve(context.Background(), Ref{Kind: KindEnv}); credCode(t, err) != CodeMissing {
		t.Fatalf("empty name: code = %s, want %s", credCode(t, err), CodeMissing)
	}
}

func TestResolveOpenCodeSelectsExactAPIEntry(t *testing.T) {
	path := writeAuthFile(t, `{
		"wanted": {"type":"api","key":"`+sentinelSelectedKey+`"},
		"other-api": {"type":"api","key":"`+sentinelOtherKey+`"},
		"other-oauth": {"type":"oauth","access":"`+sentinelAccess+`","refresh":"`+sentinelRefresh+`","expires":1}
	}`)

	got, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
	if err != nil {
		t.Fatal(err)
	}
	if got != sentinelSelectedKey {
		t.Fatalf("key = %q, want only the selected provider key", got)
	}
	assertNoSentinels(t, err)

	other, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "other-api"})
	if err != nil {
		t.Fatal(err)
	}
	if other != sentinelOtherKey {
		t.Fatalf("key = %q, want the other provider's own key", other)
	}
}

func TestResolveRejectsSelectedOAuth(t *testing.T) {
	path := writeAuthFile(t, `{"wanted":{"type":"oauth","access":"`+sentinelAccess+`","refresh":"`+sentinelRefresh+`"}}`)
	_, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
	if code := credCode(t, err); code != CodeTypeNotSupported {
		t.Fatalf("code = %s, want %s", code, CodeTypeNotSupported)
	}
	assertNoSentinels(t, err)
}

func TestResolveMissingProviderOrKey(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		id   string
		want string
	}{
		{"provider absent", `{"other":{"type":"api","key":"x"}}`, "wanted", CodeMissing},
		{"empty key", `{"wanted":{"type":"api","key":""}}`, "wanted", CodeMissing},
		{"provider id empty", `{"wanted":{"type":"api","key":"` + sentinelSelectedKey + `"}}`, "", CodeMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthFile(t, tc.raw)
			_, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: tc.id})
			if code := credCode(t, err); code != tc.want {
				t.Fatalf("code = %s, want %s", code, tc.want)
			}
			assertNoSentinels(t, err)
		})
	}
}

func TestResolveDoesNotCacheSource(t *testing.T) {
	path := writeAuthFile(t, `{"wanted":{"type":"api","key":"`+sentinelSelectedKey+`"}}`)
	ctx := context.Background()
	ref := Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}

	if got, err := Resolve(ctx, ref); err != nil || got != sentinelSelectedKey {
		t.Fatalf("first call = %q, %v", got, err)
	}

	if err := os.WriteFile(path, []byte(`{"wanted":{"type":"api","key":"SYNTH-ROTATED-KEY-0008"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Resolve(ctx, ref); err != nil || got != "SYNTH-ROTATED-KEY-0008" {
		t.Fatalf("after replacement = %q, %v; the previous key must not be cached", got, err)
	}

	if err := os.WriteFile(path, []byte(`{"wanted":{"type":"oauth","access":"`+sentinelAccess+`","refresh":"`+sentinelRefresh+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(ctx, ref); credCode(t, err) != CodeTypeNotSupported {
		t.Fatalf("after OAuth replacement: code = %s, want %s", credCode(t, err), CodeTypeNotSupported)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(ctx, ref); credCode(t, err) != CodeMissing {
		t.Fatalf("after deletion: code = %s, want %s", credCode(t, err), CodeMissing)
	}
}

func TestResolveRejectsUnsafeSource(t *testing.T) {
	ctx := context.Background()

	t.Run("malformed JSON", func(t *testing.T) {
		path := writeAuthFile(t, `{"wanted": not json`)
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodeFileInvalid {
			t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
		}
	})

	t.Run("oversize", func(t *testing.T) {
		path := writeAuthFile(t, strings.Repeat("a", maxAuthFileBytes+8))
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodeFileInvalid {
			t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
		}
	})

	t.Run("non-regular", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "private-directory")
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: dir, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodeFileInvalid {
			t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent.json")
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodeMissing {
			t.Fatalf("code = %s, want %s", code, CodeMissing)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks needs a privilege; NOT_RUN on this host")
		}
		target := writeAuthFile(t, `{"wanted":{"type":"api","key":"`+sentinelSelectedKey+`"}}`)
		link := filepath.Join(t.TempDir(), "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: link, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodeFileInvalid {
			t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
		}
	})

	t.Run("insecure permissions", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("mode bits are native-only; NOT_RUN on this host")
		}
		path := writeAuthFile(t, `{"wanted":{"type":"api","key":"`+sentinelSelectedKey+`"}}`)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
		if code := credCode(t, err); code != CodePermissionDenied {
			t.Fatalf("code = %s, want %s", code, CodePermissionDenied)
		}
	})
}

func TestResolveIncompleteJSONRereadsOnce(t *testing.T) {
	path := writeAuthFile(t, `{}`)
	full := `{"wanted":{"type":"api","key":"` + sentinelSelectedKey + `"}}`
	truncated := `{"wanted":{"type":"api","key":"` + sentinelSelectedKey

	var calls int
	read := func(string) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte(truncated), nil
		}
		return []byte(full), nil
	}
	got, err := resolveOpenCode(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}, read)
	if err != nil {
		t.Fatal(err)
	}
	if got != sentinelSelectedKey {
		t.Fatalf("key = %q, want the reread key", got)
	}
	if calls != 2 {
		t.Fatalf("reads = %d, want exactly one reread", calls)
	}
}

func TestResolveIncompleteJSONFailsAfterOneReread(t *testing.T) {
	path := writeAuthFile(t, `{}`)
	var calls int
	read := func(string) ([]byte, error) {
		calls++
		return []byte(`{"wanted":{"type":"api","key":"` + sentinelSelectedKey), nil
	}
	_, err := resolveOpenCode(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}, read)
	if code := credCode(t, err); code != CodeFileInvalid {
		t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
	}
	if calls != 2 {
		t.Fatalf("reads = %d, want at most one reread", calls)
	}
}

func TestResolveMalformedJSONDoesNotLoop(t *testing.T) {
	path := writeAuthFile(t, `{}`)
	var calls int
	read := func(string) ([]byte, error) {
		calls++
		return []byte(`{bad`), nil
	}
	_, err := resolveOpenCode(context.Background(), Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}, read)
	if code := credCode(t, err); code != CodeFileInvalid {
		t.Fatalf("code = %s, want %s", code, CodeFileInvalid)
	}
	if calls != 1 {
		t.Fatalf("reads = %d, want exactly one read for stable malformed JSON", calls)
	}
}

func TestResolveNeverModifiesSource(t *testing.T) {
	raw := `{
		"wanted": {"type":"api","key":"` + sentinelSelectedKey + `"},
		"other-oauth": {"type":"oauth","access":"` + sentinelAccess + `","refresh":"` + sentinelRefresh + `"}
	}`
	path := writeAuthFile(t, raw)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256([]byte(raw))

	ctx := context.Background()
	_, _ = Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"})
	_, _ = Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "other-oauth"})
	_, _ = Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: "absent"})

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(raw), after) {
		t.Fatal("credential source bytes changed")
	}
	if beforeHash != sha256.Sum256(after) {
		t.Fatal("credential source hash changed")
	}
	if beforeInfo.Mode() != afterInfo.Mode() {
		t.Fatalf("credential source mode changed: %v -> %v", beforeInfo.Mode(), afterInfo.Mode())
	}
}

func TestResolveErrorsDoNotLeakSentinels(t *testing.T) {
	ctx := context.Background()
	path := writeAuthFile(t, `{
		"wanted": {"type":"api","key":"`+sentinelSelectedKey+`"},
		"oauth": {"type":"oauth","access":"`+sentinelAccess+`","refresh":"`+sentinelRefresh+`"},
		"other": {"type":"api","key":"`+sentinelOtherKey+`"}
	}`)
	for _, id := range []string{"oauth", "absent"} {
		_, err := Resolve(ctx, Ref{Kind: KindOpenCode, Path: path, ProviderID: id})
		if err == nil {
			t.Fatalf("provider %q unexpectedly resolved", id)
		}
		assertNoSentinels(t, err)
	}
	_, err := Resolve(ctx, Ref{Kind: KindEnv, Env: "T04_SENTINEL_ABSENT"})
	assertNoSentinels(t, err)
}

func TestResolveRejectsUnsupportedKind(t *testing.T) {
	_, err := Resolve(context.Background(), Ref{Kind: "keychain"})
	if code := credCode(t, err); code != CodeTypeNotSupported {
		t.Fatalf("code = %s, want %s", code, CodeTypeNotSupported)
	}
	assertNoSentinels(t, err)
}

// TestResolveRejectsReplacedSource replaces an already-valid private source
// with a symlink, non-regular object or insecure file before the next call. If
// validation were done on the pathname instead of the opened object, the
// replacement would be parsed and its key returned.
func TestResolveRejectsReplacedSource(t *testing.T) {
	ctx := context.Background()
	ref := func(path string) Ref {
		return Ref{Kind: KindOpenCode, Path: path, ProviderID: "wanted"}
	}
	cases := []struct {
		name    string
		replace func(t *testing.T, path string)
	}{
		{
			name: "symlink to private decoy",
			replace: func(t *testing.T, path string) {
				target := filepath.Join(filepath.Dir(path), "decoy.json")
				decoy := `{"wanted":{"type":"api","key":"` + sentinelReplaceKey + `"}}`
				if err := platform.WritePrivateFile(target, []byte(decoy)); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				// The decoy is a valid private source: resolving its own path
				// succeeds, so only the no-follow open keeps the link path from
				// returning its key.
				byTarget, err := Resolve(ctx, ref(target))
				if err != nil || byTarget != sentinelReplaceKey {
					t.Fatalf("setup: decoy target must itself resolve: %q, %v", byTarget, err)
				}
			},
		},
		{
			name: "non-regular",
			replace: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := platform.EnsurePrivateDir(path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "insecure-mode",
			replace: func(t *testing.T, path string) {
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.name != "non-regular" {
				t.Skip("symlinks and mode bits are native-only; NOT_RUN on this host")
			}
			path := writeAuthFile(t, `{"wanted":{"type":"api","key":"`+sentinelSelectedKey+`"}}`)
			if _, err := Resolve(ctx, ref(path)); err != nil {
				t.Fatalf("setup: original source must resolve: %v", err)
			}
			tc.replace(t, path)
			got, err := Resolve(ctx, ref(path))
			if err == nil {
				t.Fatalf("replaced source resolved to %q", got)
			}
			if strings.Contains(got, sentinelReplaceKey) {
				t.Fatal("replacement key was returned")
			}
			assertNoSentinels(t, err)
		})
	}
}

func TestResolveHonorsCancelledContextBeforeRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := writeAuthFile(t, `{"wanted":{"type":"api","key":"`+sentinelSelectedKey+`"}}`)
	refs := []Ref{
		{Kind: KindOpenCode, Path: path, ProviderID: "wanted"},
		{Kind: KindEnv, Env: "T04_ROUTER_CANCELLED"},
	}
	for _, r := range refs {
		if _, err := Resolve(ctx, r); !errors.Is(err, context.Canceled) {
			t.Fatalf("kind %s: err = %v, want context.Canceled", r.Kind, err)
		}
	}
}
