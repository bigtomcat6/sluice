package platform

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestInstanceLockExclusive(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(dir); err == nil {
		t.Fatal("second owner unexpectedly acquired lock")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release2, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
}

func TestStaleLockPathnameDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, LockName), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := AcquireLock(dir)
	if err != nil {
		t.Fatalf("a leftover lock pathname must not block a new owner: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func envOf(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func fixedHome(home string) func() (string, error) {
	return func() (string, error) { return home, nil }
}

func brokenHome() (string, error) { return "", errors.New("home unavailable") }

// sampleBearerToken builds a fixed, printable bearer-token value: the
// raw-base64url encoding of BearerTokenEntropyBytes repeated seed bytes. It is
// synthetic and lets tests exercise the exact final secret contract.
func sampleBearerToken(seed byte) []byte {
	raw := bytes.Repeat([]byte{seed}, BearerTokenEntropyBytes)
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(raw)))
	base64.RawURLEncoding.Encode(encoded, raw)
	return encoded
}

// newPrivateTestStateDir creates a test state directory that satisfies the
// production private policy. Tests that seed semantic secret state must start
// from a policy-valid object so the object under test reaches content
// validation instead of being rejected earlier as insecure. On Windows a bare
// os.Mkdir inherits the parent DACL and is not the approved current-user/SYSTEM
// policy, so the fixture routes through the production EnsurePrivateDir.
func newPrivateTestStateDir(t *testing.T) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := EnsurePrivateDir(stateDir); err != nil {
		t.Fatalf("create private state fixture: %v", err)
	}
	return stateDir
}

// writePrivateTestFile creates a test file that satisfies the production
// private policy. On Windows a bare os.WriteFile inherits the parent DACL and
// is not the approved policy, so the fixture routes through the production
// WritePrivateFile.
func writePrivateTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := WritePrivateFile(path, data); err != nil {
		t.Fatalf("write private fixture %s: %v", filepath.Base(path), err)
	}
}

func TestDefaultPaths(t *testing.T) {
	t.Run("darwin supports spaces and unicode", func(t *testing.T) {
		home := "/Users/测试 user"
		got, err := defaultPaths("darwin", envOf(nil), fixedHome(home))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			t.Skip("darwin separators are only observable on a POSIX host")
		}
		wantConfig := filepath.Join(home, "Library", "Application Support", AppDirNameDarwin, "config.toml")
		wantState := filepath.Join(home, "Library", "Application Support", AppDirNameDarwin, "state")
		if got.ConfigPath != wantConfig || got.StateDir != wantState {
			t.Fatalf("got %+v, want config %q state %q", got, wantConfig, wantState)
		}
	})

	t.Run("linux XDG unset falls back to home", func(t *testing.T) {
		home := "/home/测试 user"
		got, err := defaultPaths("linux", envOf(nil), fixedHome(home))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			t.Skip("POSIX separators are only observable on a POSIX host")
		}
		wantConfig := filepath.Join(home, ".config", AppDirNameLinux, "config.toml")
		wantState := filepath.Join(home, ".local", "state", AppDirNameLinux)
		if got.ConfigPath != wantConfig || got.StateDir != wantState {
			t.Fatalf("got %+v, want config %q state %q", got, wantConfig, wantState)
		}
	})

	t.Run("linux XDG set wins over home", func(t *testing.T) {
		got, err := defaultPaths("linux", envOf(map[string]string{
			"XDG_CONFIG_HOME": "/xdg/config",
			"XDG_STATE_HOME":  "/xdg/state",
		}), fixedHome("/home/u"))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			t.Skip("POSIX separators are only observable on a POSIX host")
		}
		wantConfig := filepath.Join("/xdg/config", AppDirNameLinux, "config.toml")
		wantState := filepath.Join("/xdg/state", AppDirNameLinux)
		if got.ConfigPath != wantConfig || got.StateDir != wantState {
			t.Fatalf("got %+v, want config %q state %q", got, wantConfig, wantState)
		}
	})

	t.Run("windows uses APPDATA and LOCALAPPDATA", func(t *testing.T) {
		appData := `C:\Users\测试 user\AppData\Roaming`
		localAppData := `C:\Users\测试 user\AppData\Local`
		got, err := defaultPaths("windows", envOf(map[string]string{
			"APPDATA":      appData,
			"LOCALAPPDATA": localAppData,
		}), brokenHome)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got.ConfigPath, appData) ||
			!strings.Contains(got.ConfigPath, AppDirNameWindows) ||
			!strings.HasSuffix(got.ConfigPath, "config.toml") {
			t.Fatalf("config path %q is not under APPDATA", got.ConfigPath)
		}
		if !strings.HasPrefix(got.StateDir, localAppData) ||
			!strings.Contains(got.StateDir, AppDirNameWindows) ||
			!strings.HasSuffix(got.StateDir, "state") {
			t.Fatalf("state dir %q is not under LOCALAPPDATA", got.StateDir)
		}
		if runtime.GOOS == "windows" {
			wantConfig := appData + `\` + AppDirNameWindows + `\config.toml`
			wantState := localAppData + `\` + AppDirNameWindows + `\state`
			if got.ConfigPath != wantConfig || got.StateDir != wantState {
				t.Fatalf("got %+v, want config %q state %q", got, wantConfig, wantState)
			}
		}
	})

	t.Run("missing required environment fails", func(t *testing.T) {
		if _, err := defaultPaths("windows", envOf(nil), fixedHome(`C:\Users\example`)); err == nil {
			t.Fatal("missing APPDATA must fail")
		}
		if _, err := defaultPaths("linux", envOf(nil), fixedHome("")); err == nil {
			t.Fatal("missing XDG and home must fail")
		}
		if _, err := defaultPaths("plan9", envOf(nil), fixedHome("/home/u")); err == nil {
			t.Fatal("an unsupported OS must fail")
		}
	})
}

func TestDefaultPathsResolvesHomeLazily(t *testing.T) {
	if _, err := defaultPaths("linux", envOf(map[string]string{
		"XDG_CONFIG_HOME": "/xdg/config",
		"XDG_STATE_HOME":  "/xdg/state",
	}), brokenHome); err != nil {
		t.Fatalf("linux with both XDG values must not need a home directory: %v", err)
	}
	if _, err := defaultPaths("windows", envOf(map[string]string{
		"APPDATA":      `C:\Users\example\AppData\Roaming`,
		"LOCALAPPDATA": `C:\Users\example\AppData\Local`,
	}), brokenHome); err != nil {
		t.Fatalf("windows must not need a home directory: %v", err)
	}
	if _, err := defaultPaths("linux", envOf(nil), brokenHome); err == nil {
		t.Fatal("linux XDG fallback must fail when home is unavailable")
	}
	if _, err := defaultPaths("darwin", envOf(nil), brokenHome); err == nil {
		t.Fatal("darwin must fail when home is unavailable")
	}
}

func TestPrivateSDDLIsUserOnly(t *testing.T) {
	const sid = "S-1-5-21-1111111111-2222222222-3333333333-1001"
	for _, isDir := range []bool{true, false} {
		sddl := privateSDDL(sid, isDir)
		if !strings.Contains(sddl, sid) {
			t.Fatalf("directory=%v SDDL %q does not grant the current user", isDir, sddl)
		}
		if !strings.HasPrefix(sddl, "D:P") {
			t.Fatalf("directory=%v SDDL %q must be a protected DACL", isDir, sddl)
		}
		for _, public := range []string{";;;WD", ";;;BU", ";;;AU", ";;;GU"} {
			if strings.Contains(sddl, public) {
				t.Fatalf("SDDL %q grants a public principal %q", sddl, public)
			}
		}
		if isDir && !strings.Contains(sddl, "OICI") {
			t.Fatalf("directory SDDL %q must inherit to children", sddl)
		}
	}
}

func TestPrivateApplySecurityInformationProtectsDACL(t *testing.T) {
	const protectedFlag = 0x80000000
	if protectedDaclSecurityInformation != protectedFlag {
		t.Fatalf("PROTECTED_DACL_SECURITY_INFORMATION = %#x, want %#x", protectedDaclSecurityInformation, protectedFlag)
	}
	mask := privateApplySecurityInformation()
	if mask&ownerSecurityInformation == 0 {
		t.Fatal("the apply mask must include OWNER_SECURITY_INFORMATION so a fresh object is owned by the current user, not the creating token's default (possibly group) owner")
	}
	if mask&daclSecurityInformation == 0 {
		t.Fatal("the apply mask must include DACL_SECURITY_INFORMATION")
	}
	if mask&protectedDaclSecurityInformation == 0 {
		t.Fatal("the apply mask must include PROTECTED_DACL_SECURITY_INFORMATION so parent ACEs are not inherited")
	}
	want := uint32(ownerSecurityInformation | daclSecurityInformation | protectedDaclSecurityInformation)
	if mask != want {
		t.Fatalf("apply mask = %#x, want %#x", mask, want)
	}
}

// TestNormalizeAutoInheritControlBits proves Windows' non-semantic DACL
// auto-inheritance control tokens ("AI"/"AR") are dropped before the exact
// owner+DACL comparison, while the protected ("P") token and every ACE
// (including inherited ACEs carrying the "ID" flag) are preserved.
func TestNormalizeAutoInheritControlBits(t *testing.T) {
	const sid = "S-1-5-21-1111111111-2222222222-3333333333-1001"
	protected := privateSDDL(sid, true)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"protected-unchanged", "O:" + sid + protected, "O:" + sid + protected},
		{"protected-auto-inherited", "O:" + sid + strings.Replace(protected, "D:P", "D:PAI", 1), "O:" + sid + protected},
		{"auto-inherit-required", "O:" + sid + strings.Replace(protected, "D:P", "D:PAR", 1), "O:" + sid + protected},
		{"unprotected-auto-inherited", "O:" + sid + strings.Replace(protected, "D:P", "D:AI", 1), "O:" + sid + strings.Replace(protected, "D:P", "D:", 1)},
		{"inherited-ace-flag-preserved", "O:" + sid + "D:PAI(A;ID;FA;;;" + sid + ")", "O:" + sid + "D:P(A;ID;FA;;;" + sid + ")"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeAutoInheritControlBits(tc.in); got != tc.want {
				t.Fatalf("normalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestPrivateSDDLComparisonStillRejectsUnsafe proves the auto-inherit
// normalization never lets an unsafe or non-approved object pass the exact
// owner+DACL comparison: an unprotected DACL, an inherited ACE, an extra ACE,
// and a different owner must all still be rejected.
func TestPrivateSDDLComparisonStillRejectsUnsafe(t *testing.T) {
	const sid = "S-1-5-21-1111111111-2222222222-3333333333-1001"
	expected := normalizeAutoInheritControlBits("O:" + sid + privateSDDL(sid, true))
	unsafe := []struct {
		name   string
		actual string
	}{
		{"unprotected-auto-inherited", "O:" + sid + strings.Replace(privateSDDL(sid, true), "D:P", "D:AI", 1)},
		{"inherited-ace", "O:" + sid + "D:PAI(A;ID;FA;;;" + sid + ")(A;OICI;FA;;;SY)"},
		{"extra-ace", "O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")(A;OICI;FA;;;SY)(A;OICI;FA;;;WD)"},
		{"different-owner", "O:S-1-5-32-544" + privateSDDL(sid, true)},
	}
	for _, tc := range unsafe {
		if strings.EqualFold(normalizeAutoInheritControlBits(tc.actual), expected) {
			t.Fatalf("%s must not match the approved policy", tc.name)
		}
	}
}

func TestNativePrivateObjectPolicy(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows protected-DACL verification is NOT_RUN on this host")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := checkPrivateObject(dir, true); err != nil {
		t.Fatalf("a freshly created state directory must satisfy the approved protected DACL: %v", err)
	}
	if err := EnsureState(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range secretNames {
		if _, err := checkPrivateObject(filepath.Join(dir, name), false); err != nil {
			t.Fatalf("secret %s must satisfy the approved protected DACL: %v", name, err)
		}
	}
}

// TestPrivateTestFixturesSatisfyPolicy guards the private-state fixtures used
// by the semantic secret tests. A fixture must carry the approved owner+DACL
// policy so those tests reach content validation (CodeStateSecretMissing)
// instead of being rejected earlier for insecure permissions. On Windows the
// legacy direct os.Mkdir/os.WriteFile precondition inherited the parent DACL
// and produced the wrong classification; the helpers route through the
// production EnsurePrivateDir/WritePrivateFile policy instead.
func TestPrivateTestFixturesSatisfyPolicy(t *testing.T) {
	stateDir := newPrivateTestStateDir(t)
	if _, err := checkPrivateObject(stateDir, true); err != nil {
		t.Fatalf("state fixture must satisfy the private policy: %v", err)
	}
	path := filepath.Join(stateDir, SecretDataToken)
	writePrivateTestFile(t, path, []byte("short"))
	if _, err := checkPrivateObject(path, false); err != nil {
		t.Fatalf("secret fixture must satisfy the private policy: %v", err)
	}
	// A malformed value on a policy-valid fixture must reach content
	// validation, not be misclassified as insecure permissions.
	_, err := ReadSecret(stateDir, SecretDataToken)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
}

func TestSecretPolicyIsFixed(t *testing.T) {
	want := []string{SecretDataToken, SecretControlToken, SecretSessionHMACKey}
	if len(secretNames) != len(want) {
		t.Fatalf("secretNames has %d entries, want %d", len(secretNames), len(want))
	}
	for i, name := range want {
		if secretNames[i] != name {
			t.Fatalf("secretNames[%d] = %q, want %q", i, secretNames[i], name)
		}
	}
	for _, name := range []string{"../escape", "data-token2", "", "session-hmac-key "} {
		if isSecretName(name) {
			t.Fatalf("isSecretName accepted %q", name)
		}
	}
}

func TestEnsureStateCreatesPrintableBearerTokensAndRawHMACKey(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}

	dataToken, err := ReadSecret(stateDir, SecretDataToken)
	if err != nil {
		t.Fatal(err)
	}
	controlToken, err := ReadSecret(stateDir, SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	hmacKey, err := ReadSecret(stateDir, SecretSessionHMACKey)
	if err != nil {
		t.Fatal(err)
	}

	for name, token := range map[string][]byte{
		SecretDataToken:    dataToken,
		SecretControlToken: controlToken,
	} {
		if len(token) != BearerTokenEncodedBytes {
			t.Fatalf("%s length = %d, want %d", name, len(token), BearerTokenEncodedBytes)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(string(token))
		if err != nil {
			t.Fatalf("%s is not base64url: %v", name, err)
		}
		if len(decoded) != BearerTokenEntropyBytes {
			t.Fatalf("%s entropy length = %d, want %d", name, len(decoded), BearerTokenEntropyBytes)
		}
		req, err := http.NewRequest(http.MethodGet, "http://example.test/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+string(token))
		var encoded bytes.Buffer
		if err := req.Write(&encoded); err != nil {
			t.Fatalf("%s cannot be serialized as an HTTP bearer token: %v", name, err)
		}
	}

	if len(hmacKey) != SessionHMACKeyBytes {
		t.Fatalf("hmac length = %d, want %d", len(hmacKey), SessionHMACKeyBytes)
	}
	if bytes.Equal(dataToken, controlToken) {
		t.Fatal("data and control tokens must differ")
	}
}

// TestReadSecretRejectsMalformedBearerToken proves a malformed existing
// data-token file can never be returned as a usable bearer token.
func TestReadSecretRejectsMalformedBearerToken(t *testing.T) {
	cases := []struct {
		name  string
		value []byte
	}{
		{"raw-entropy", bytes.Repeat([]byte{0x01}, BearerTokenEntropyBytes)},
		{"short-text", []byte(strings.Repeat("A", BearerTokenEncodedBytes-1))},
		{"long-text", []byte(strings.Repeat("A", BearerTokenEncodedBytes+1))},
		{"non-base64url", []byte(strings.Repeat("!", BearerTokenEncodedBytes))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := newPrivateTestStateDir(t)
			writePrivateTestFile(t, filepath.Join(stateDir, SecretDataToken), tc.value)
			_, err := ReadSecret(stateDir, SecretDataToken)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
				t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
			}
		})
	}
}

// TestReadSecretRejectsWrongLengthHMACKey proves a wrong-length HMAC key file
// is rejected instead of being accepted as a session key.
func TestReadSecretRejectsWrongLengthHMACKey(t *testing.T) {
	for _, size := range []int{SessionHMACKeyBytes - 1, SessionHMACKeyBytes + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			stateDir := newPrivateTestStateDir(t)
			writePrivateTestFile(t, filepath.Join(stateDir, SecretSessionHMACKey), bytes.Repeat([]byte{7}, size))
			_, err := ReadSecret(stateDir, SecretSessionHMACKey)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
				t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
			}
		})
	}

	// A raw 32-byte value is the valid HMAC key shape and is returned as-is.
	stateDir := newPrivateTestStateDir(t)
	want := bytes.Repeat([]byte{0x7e}, SessionHMACKeyBytes)
	writePrivateTestFile(t, filepath.Join(stateDir, SecretSessionHMACKey), want)
	got, err := ReadSecret(stateDir, SecretSessionHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("a raw 32-byte HMAC key must be returned unchanged")
	}
}

// TestEnsureStateRejectsMalformedExistingBearerToken proves an existing
// database with a malformed token file still fails closed and is never
// regenerated.
func TestEnsureStateRejectsMalformedExistingBearerToken(t *testing.T) {
	stateDir := newPrivateTestStateDir(t)
	if err := os.WriteFile(filepath.Join(stateDir, DatabaseName), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A 43-byte value that is not valid base64url text: the encoded length
	// matches, so only content validation can reject it.
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), []byte(strings.Repeat("!", BearerTokenEncodedBytes))); err != nil {
		t.Fatal(err)
	}

	err := EnsureState(stateDir)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
	for _, name := range secretNames {
		if name == SecretDataToken {
			continue
		}
		if _, statErr := os.Lstat(filepath.Join(stateDir, name)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s must never be generated while identity is pinned", name)
		}
	}
}

// readSecretFiles reads all three secret files verbatim so a test can prove
// that failed validation never rewrites persisted bytes.
func readSecretFiles(t *testing.T, stateDir string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte, len(secretNames))
	for _, name := range secretNames {
		data, err := os.ReadFile(filepath.Join(stateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	return files
}

// TestEnsureStateRejectsEqualPersistedBearerTokens proves that an existing
// state whose data and control tokens are individually valid but identical
// fails closed instead of collapsing authorization separation, and never
// rotates the persisted bytes.
func TestEnsureStateRejectsEqualPersistedBearerTokens(t *testing.T) {
	for _, withDB := range []bool{false, true} {
		t.Run("db="+strconv.FormatBool(withDB), func(t *testing.T) {
			stateDir := newPrivateTestStateDir(t)
			equal := sampleBearerToken(0x51)
			if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), equal); err != nil {
				t.Fatal(err)
			}
			if err := WritePrivateFile(filepath.Join(stateDir, SecretControlToken), equal); err != nil {
				t.Fatal(err)
			}
			if err := WritePrivateFile(filepath.Join(stateDir, SecretSessionHMACKey), bytes.Repeat([]byte{0x62}, SessionHMACKeyBytes)); err != nil {
				t.Fatal(err)
			}
			if withDB {
				if err := os.WriteFile(filepath.Join(stateDir, DatabaseName), []byte("db"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := readSecretFiles(t, stateDir)

			err := EnsureState(stateDir)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
				t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
			}
			after := readSecretFiles(t, stateDir)
			for _, name := range secretNames {
				if !bytes.Equal(before[name], after[name]) {
					t.Fatalf("%s was rotated by a failed validation", name)
				}
			}
		})
	}
}

// TestProvisionSecretsRegeneratesCollidingBearerCandidate proves that a
// brand-new initialization which draws a control candidate equal to the
// already-persisted data token regenerates only the not-yet-persisted candidate
// and never mutates the persisted data token.
func TestProvisionSecretsRegeneratesCollidingBearerCandidate(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dataToken := sampleBearerToken(0x71)
	distinct := sampleBearerToken(0x72)
	hmacKey := bytes.Repeat([]byte{0x73}, SessionHMACKeyBytes)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), dataToken); err != nil {
		t.Fatal(err)
	}

	calls := map[string]int{}
	generate := func(name string) ([]byte, error) {
		calls[name]++
		switch name {
		case SecretControlToken:
			if calls[name] == 1 {
				return append([]byte(nil), dataToken...), nil
			}
			return append([]byte(nil), distinct...), nil
		case SecretSessionHMACKey:
			return append([]byte(nil), hmacKey...), nil
		default:
			return nil, errors.New("unexpected generation request")
		}
	}

	if err := provisionSecrets(stateDir, generate); err != nil {
		t.Fatal(err)
	}
	if calls[SecretControlToken] != 2 {
		t.Fatalf("control candidate generated %d times, want 2 (one collision, then a distinct value)", calls[SecretControlToken])
	}
	gotData, err := os.ReadFile(filepath.Join(stateDir, SecretDataToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotData, dataToken) {
		t.Fatal("the persisted data token was rotated")
	}
	gotControl, err := os.ReadFile(filepath.Join(stateDir, SecretControlToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotControl, distinct) {
		t.Fatalf("control token = %q, want the regenerated distinct value", gotControl)
	}
	if bytes.Equal(gotControl, gotData) {
		t.Fatal("data and control tokens must differ")
	}
}

// TestProvisionSecretsFailsClosedOnPersistentCollision proves an unresolvable
// generated collision fails closed without ever writing a duplicate control
// token or rotating the persisted data token.
func TestProvisionSecretsFailsClosedOnPersistentCollision(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dataToken := sampleBearerToken(0x81)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), dataToken); err != nil {
		t.Fatal(err)
	}

	generate := func(name string) ([]byte, error) {
		switch name {
		case SecretControlToken:
			return append([]byte(nil), dataToken...), nil
		case SecretSessionHMACKey:
			return bytes.Repeat([]byte{0x82}, SessionHMACKeyBytes), nil
		default:
			return nil, errors.New("unexpected generation request")
		}
	}

	err := provisionSecrets(stateDir, generate)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
	if _, statErr := os.Lstat(filepath.Join(stateDir, SecretControlToken)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a colliding control token must never be persisted")
	}
	gotData, err := os.ReadFile(filepath.Join(stateDir, SecretDataToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotData, dataToken) {
		t.Fatal("the persisted data token was rotated")
	}
}

// TestProvisionSecretsPreflightsPersistedControlBeforeDataCandidate proves the
// preflight reads an existing control token before any missing file is written,
// so a first data candidate that collides with it is retried and only the
// distinct value is persisted. The persisted control bytes never change.
func TestProvisionSecretsPreflightsPersistedControlBeforeDataCandidate(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	controlToken := sampleBearerToken(0x91)
	distinct := sampleBearerToken(0x92)
	hmacKey := bytes.Repeat([]byte{0x93}, SessionHMACKeyBytes)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretControlToken), controlToken); err != nil {
		t.Fatal(err)
	}

	calls := map[string]int{}
	generate := func(name string) ([]byte, error) {
		calls[name]++
		switch name {
		case SecretDataToken:
			if calls[name] == 1 {
				return append([]byte(nil), controlToken...), nil
			}
			return append([]byte(nil), distinct...), nil
		case SecretSessionHMACKey:
			return append([]byte(nil), hmacKey...), nil
		default:
			return nil, errors.New("unexpected generation request")
		}
	}

	if err := provisionSecrets(stateDir, generate); err != nil {
		t.Fatal(err)
	}
	if calls[SecretDataToken] != 2 {
		t.Fatalf("data candidate generated %d times, want 2 (one collision, then a distinct value)", calls[SecretDataToken])
	}
	gotControl, err := os.ReadFile(filepath.Join(stateDir, SecretControlToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotControl, controlToken) {
		t.Fatal("the persisted control token was rotated")
	}
	gotData, err := os.ReadFile(filepath.Join(stateDir, SecretDataToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotData, distinct) {
		t.Fatalf("data token = %q, want the regenerated distinct value", gotData)
	}
	if bytes.Equal(gotData, gotControl) {
		t.Fatal("data and control tokens must differ")
	}
}

// TestProvisionSecretsRejectsEqualPersistedBeforeGeneratingMissing proves that
// equal persisted bearer tokens are rejected during preflight, before any
// missing secret (here the HMAC key) is generated or written.
func TestProvisionSecretsRejectsEqualPersistedBeforeGeneratingMissing(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	equal := sampleBearerToken(0xa1)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), equal); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(filepath.Join(stateDir, SecretControlToken), equal); err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	for _, name := range []string{SecretDataToken, SecretControlToken} {
		data, err := os.ReadFile(filepath.Join(stateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		before[name] = data
	}

	calls := 0
	generate := func(name string) ([]byte, error) {
		calls++
		return bytes.Repeat([]byte{0xa2}, SessionHMACKeyBytes), nil
	}

	err := provisionSecrets(stateDir, generate)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
	if calls != 0 {
		t.Fatalf("generator called %d times; equal persisted bearers must be rejected before any generation", calls)
	}
	if _, statErr := os.Lstat(filepath.Join(stateDir, SecretSessionHMACKey)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a missing HMAC key must not be created when persisted bearers are equal")
	}
	for _, name := range []string{SecretDataToken, SecretControlToken} {
		after, err := os.ReadFile(filepath.Join(stateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before[name], after) {
			t.Fatalf("%s was rotated by a failed preflight", name)
		}
	}
}

func assertExactlyThreeValidSecrets(t *testing.T, stateDir string) {
	t.Helper()
	seen := make(map[string]bool, len(secretNames))
	for _, name := range secretNames {
		value, err := ReadSecret(stateDir, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if seen[string(value)] {
			t.Fatalf("%s reuses another secret value", name)
		}
		seen[string(value)] = true
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := 0
	for _, entry := range entries {
		if isSecretName(entry.Name()) {
			secrets++
		}
	}
	if secrets != len(secretNames) {
		t.Fatalf("found %d secret files, want %d", secrets, len(secretNames))
	}
}

func TestEnsureStateCreatesDistinctSecrets(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "测试 state")
	if err := EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}
	assertExactlyThreeValidSecrets(t, stateDir)
}

func TestEnsureStateCreatesNativeDefaultChain(t *testing.T) {
	base := t.TempDir()
	switch runtime.GOOS {
	case "darwin":
		t.Setenv("HOME", base)
	case "linux":
		t.Setenv("HOME", base)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("XDG_STATE_HOME", "")
	case "windows":
		t.Skip("native Windows default path is verified on a Windows host")
	default:
		t.Skipf("unsupported OS %s", runtime.GOOS)
	}
	paths, err := DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paths.StateDir, base) {
		t.Fatalf("state dir %q is not under the temporary base %q", paths.StateDir, base)
	}
	if err := EnsureState(paths.StateDir); err != nil {
		t.Fatalf("a clean default state path must initialize: %v", err)
	}
	info, err := os.Lstat(paths.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %#o, want 0700", info.Mode().Perm())
	}
	assertExactlyThreeValidSecrets(t, paths.StateDir)
}

func TestEnsureStateDoesNotOverwriteExistingSecrets(t *testing.T) {
	stateDir := newPrivateTestStateDir(t)
	existing := sampleBearerToken(0x33)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), existing); err != nil {
		t.Fatal(err)
	}
	if err := EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(stateDir, SecretDataToken))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, existing) {
		t.Fatal("an existing secret was overwritten")
	}
	control, err := ReadSecret(stateDir, SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(control, existing) {
		t.Fatal("a generated secret duplicated an existing value")
	}
}

func TestEnsureStateRejectsMissingSecretWithExistingDatabase(t *testing.T) {
	stateDir := newPrivateTestStateDir(t)
	if err := os.WriteFile(filepath.Join(stateDir, DatabaseName), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), sampleBearerToken(0x44)); err != nil {
		t.Fatal(err)
	}

	err := EnsureState(stateDir)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, SecretSessionHMACKey)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a missing identity secret must never be regenerated")
	}
}

func TestEnsureStateRejectsInvalidExistingSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows existing-object owner/DACL verification is native-only; NOT_RUN on this host")
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"symlink", func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(target, sampleBearerToken(0x09), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"short", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"group readable", func(t *testing.T, path string) {
			if err := os.WriteFile(path, sampleBearerToken(0x03), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"owner read only", func(t *testing.T, path string) {
			if err := os.WriteFile(path, sampleBearerToken(0x04), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		for _, withDB := range []bool{false, true} {
			t.Run(tc.name+"/db="+strconv.FormatBool(withDB), func(t *testing.T) {
				stateDir := filepath.Join(t.TempDir(), "state")
				if err := os.Mkdir(stateDir, 0o700); err != nil {
					t.Fatal(err)
				}
				tc.setup(t, filepath.Join(stateDir, SecretDataToken))
				if withDB {
					if err := os.WriteFile(filepath.Join(stateDir, DatabaseName), []byte("db"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				err := EnsureState(stateDir)
				if err == nil {
					t.Fatal("an invalid existing secret must be rejected")
				}
				if !withDB {
					return
				}
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
					t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
				}
				for _, name := range secretNames {
					if name == SecretDataToken {
						continue
					}
					if _, statErr := os.Lstat(filepath.Join(stateDir, name)); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("%s must not be generated while identity is pinned", name)
					}
				}
			})
		}
	}
}

func TestReadSecretDoesNotFollowSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reparse-point handling is native-only; NOT_RUN on this host")
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, sampleBearerToken(0x07), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(stateDir, SecretDataToken)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecret(stateDir, SecretDataToken); err == nil {
		t.Fatal("ReadSecret must not follow a secret symlink")
	}
}

func TestReadSecretReadsValidSecret(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	want := sampleBearerToken(0x3c)
	if err := WritePrivateFile(filepath.Join(stateDir, SecretDataToken), want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSecret(stateDir, SecretDataToken)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadSecret = %x, want %x", got, want)
	}
}

func TestReadSecretSizeAndMissingSemantics(t *testing.T) {
	cases := []struct {
		name  string
		write func(t *testing.T, path string)
	}{
		{"missing", func(t *testing.T, path string) {}},
		{"short", func(t *testing.T, path string) {
			writePrivateTestFile(t, path, bytes.Repeat([]byte{1}, BearerTokenEncodedBytes-1))
		}},
		{"long", func(t *testing.T, path string) {
			writePrivateTestFile(t, path, bytes.Repeat([]byte{1}, BearerTokenEncodedBytes+1))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := newPrivateTestStateDir(t)
			tc.write(t, filepath.Join(stateDir, SecretDataToken))
			_, err := ReadSecret(stateDir, SecretDataToken)
			var perr *Error
			if !errors.As(err, &perr) || perr.Code != CodeStateSecretMissing {
				t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
			}
		})
	}
}

// TestReadSecretRejectsReplacement deterministically replaces the pathname in
// the window between name authorization and the real open. ReadSecret must bind
// validation and reading to the opened object, so a symlink, non-regular object
// or insecure file can never yield secret bytes.
func TestReadSecretRejectsReplacement(t *testing.T) {
	secret := sampleBearerToken(0x5a)
	decoy := sampleBearerToken(0xa5)
	cases := []struct {
		name    string
		replace func(t *testing.T, path string)
	}{
		{
			name: "symlink",
			replace: func(t *testing.T, path string) {
				target := filepath.Join(filepath.Dir(path), "decoy")
				if err := os.WriteFile(target, decoy, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := checkPrivateObject(target, false); err != nil {
					t.Fatalf("setup: decoy must be a valid private secret: %v", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "non-regular",
			replace: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "insecure-mode",
			replace: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, decoy, 0o644); err != nil {
					t.Fatal(err)
				}
				// The invoking umask can clear group and other bits, so set
				// the intentionally insecure mode explicitly.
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
			stateDir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(stateDir, SecretDataToken)
			if err := WritePrivateFile(path, secret); err != nil {
				t.Fatal(err)
			}
			// The original object satisfies a path-based check, so a
			// validate-then-read implementation would have accepted it.
			if _, err := checkPrivateObject(path, false); err != nil {
				t.Fatalf("setup: original secret must be private: %v", err)
			}

			original := openPrivateFile
			defer func() { openPrivateFile = original }()
			openPrivateFile = func(p string) (*os.File, error) {
				tc.replace(t, p)
				return original(p)
			}

			got, err := ReadSecret(stateDir, SecretDataToken)
			if err == nil {
				t.Fatalf("replacement yielded %d secret bytes", len(got))
			}
			if bytes.Contains(got, decoy) {
				t.Fatal("replacement secret bytes were returned")
			}
		})
	}
}

func TestEnsureStateDatabaseAppearsDuringInit(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	release, err := acquireInitLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- EnsureState(stateDir) }()
	if err := os.WriteFile(filepath.Join(stateDir, DatabaseName), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeStateSecretMissing {
		t.Fatalf("err = %v, want code %s", err, CodeStateSecretMissing)
	}
	for _, name := range secretNames {
		if _, statErr := os.Lstat(filepath.Join(stateDir, name)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s must not be generated after the database appeared", name)
		}
	}
}

func TestConcurrentInitializersAcrossProcesses(t *testing.T) {
	if os.Getenv("PLATFORM_INIT_HELPER") == "1" {
		if err := EnsureState(os.Getenv("PLATFORM_INIT_DIR")); err != nil {
			t.Fatalf("helper initializer: %v", err)
		}
		return
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	const processes = 4
	var wg sync.WaitGroup
	errs := make([]error, processes)
	for i := 0; i < processes; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestConcurrentInitializersAcrossProcesses$")
			cmd.Env = append(os.Environ(),
				"PLATFORM_INIT_HELPER=1",
				"PLATFORM_INIT_DIR="+stateDir,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs[i] = fmt.Errorf("%v: %s", err, out)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("initializer %d failed: %v", i, err)
		}
	}
	assertExactlyThreeValidSecrets(t, stateDir)
}

func TestWritePrivateFileRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if err := WritePrivateFile(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(path, []byte("second")); err == nil {
		t.Fatal("an existing file must not be overwritten")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first" {
		t.Fatalf("content changed to %q", got)
	}
}

func TestWritePrivateFileRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege; Windows privacy is a native DACL check")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(link, []byte("secret")); err == nil {
		t.Fatal("writing through a symlink must fail")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}

func TestEnsurePrivateDirRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege; Windows privacy is a native DACL check")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(link); err == nil {
		t.Fatal("a symlinked state directory must be rejected")
	}
}

func TestEnsurePrivateDirRejectsSymlinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege; Windows privacy is a native DACL check")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(filepath.Join(link, "state")); err == nil {
		t.Fatal("a symlinked parent component must be rejected")
	}
}

func TestEnsurePrivateDirRejectsNonDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(path); err == nil {
		t.Fatal("a regular file at the state path must be rejected")
	}
}

// TestReadPrivateFile covers the read-side boundary used for an explicitly
// configured credential file: one no-follow open, validation of the opened
// object, and a bounded read.
func TestReadPrivateFile(t *testing.T) {
	const maxBytes = 1 << 10
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	want := []byte(`{"wanted":{"type":"api","key":"SYNTH"}}`)
	writePrivateTestFile(t, path, want)
	got, err := ReadPrivateFile(path, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read %q, want %q", got, want)
	}

	if _, err := ReadPrivateFile(filepath.Join(dir, "absent"), maxBytes); err == nil {
		t.Fatal("an absent file must be rejected")
	}

	oversize := filepath.Join(dir, "oversize")
	writePrivateTestFile(t, oversize, bytes.Repeat([]byte("a"), maxBytes+1))
	if _, err := ReadPrivateFile(oversize, maxBytes); err == nil {
		t.Fatal("an oversized file must be rejected rather than truncated")
	}

	if runtime.GOOS == "windows" {
		t.Skip("mode bits are native-only; NOT_RUN on this host")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateFile(path, maxBytes); err == nil {
		t.Fatal("a group/other-readable file must be rejected")
	}
}

// TestReadPrivateFileRejectsReplacement proves validation happens on the opened
// descriptor, not on a previously checked pathname: a valid private file is
// atomically replaced with the object under test before the read.
func TestReadPrivateFileRejectsReplacement(t *testing.T) {
	const maxBytes = 1 << 20
	cases := []struct {
		name    string
		replace func(t *testing.T, path string)
	}{
		{
			name: "symlink",
			replace: func(t *testing.T, path string) {
				target := filepath.Join(filepath.Dir(path), "target.json")
				if err := os.WriteFile(target, []byte(`{"k":"v"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				// The decoy is itself a valid private file, so only the
				// no-follow open can make the symlink path fail.
				if _, err := ReadPrivateFile(target, maxBytes); err != nil {
					t.Fatalf("setup: decoy target must itself be readable: %v", err)
				}
			},
		},
		{
			name: "non-regular",
			replace: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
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
			path := filepath.Join(t.TempDir(), "auth.json")
			writePrivateTestFile(t, path, []byte(`{"k":"v"}`))
			// The original object satisfies a path-based check, so a
			// validate-then-open implementation would have accepted it.
			if _, err := checkPrivateObject(path, false); err != nil {
				t.Fatalf("setup: original file must be private: %v", err)
			}
			tc.replace(t, path)
			data, err := ReadPrivateFile(path, maxBytes)
			if err == nil {
				t.Fatalf("replacement was read as %d bytes", len(data))
			}
		})
	}
}
