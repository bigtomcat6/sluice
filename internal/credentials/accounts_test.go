package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/platform"
	"sluice/internal/protocol"
)

// Synthetic account keys. None are real credentials.
const (
	sentinelAccountKeyA = "SYNTH-MANAGED-KEY-A-0001"
	sentinelAccountKeyB = "SYNTH-MANAGED-KEY-B-0002"
)

var knownProviders = []string{"opencode-go", "commandcode", "deepseek", "openrouter"}

func newAccountsPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "accounts.json")
}

func writeAccountsRaw(t *testing.T, path, raw string) {
	t.Helper()
	if err := platform.WritePrivateFile(path, []byte(raw)); err != nil {
		t.Fatal(err)
	}
}

func mustWriteAccounts(t *testing.T, path string, doc AccountFile) {
	t.Helper()
	res, err := WriteAccounts(path, doc)
	if err != nil || !res.Committed {
		t.Fatalf("WriteAccounts = %+v, %v", res, err)
	}
}

func readAccountsFile(t *testing.T, path string) AccountFile {
	t.Helper()
	doc, err := ReadAccounts(path)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func sampleAccountFile() AccountFile {
	return AccountFile{Version: 1, Accounts: []Account{
		{ID: "opencode-go", Provider: "opencode-go", Auth: AccountAuth{Type: AuthTypeOpenCode, Ref: "opencode-go"}},
		{ID: "commandcode-2", Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}},
		{ID: "deepseek-env", Provider: "deepseek", Auth: AccountAuth{Type: AuthTypeEnv, Env: "SYNTH_ACCOUNT_ENV"}},
	}, Retired: []string{"old-account"}}
}

func assertNoAccountsTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".accounts-") {
			t.Fatalf("leftover temporary file %q", e.Name())
		}
	}
}

// TestAccountsVersionedStrictArray joins the reader and the catalog-aware
// validator to cover every level of the flat, versioned accounts contract.
func TestAccountsVersionedStrictArray(t *testing.T) {
	t.Run("missing file is version one with non-nil empty arrays", func(t *testing.T) {
		path := newAccountsPath(t)
		doc, err := ReadAccounts(path)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Version != 1 || doc.Accounts == nil || doc.Retired == nil || len(doc.Accounts) != 0 || len(doc.Retired) != 0 {
			t.Fatalf("missing-file shape = %#v", doc)
		}
		if err := ValidateAccountProviders(doc, knownProviders); err != nil {
			t.Fatalf("empty document must validate: %v", err)
		}
	})

	t.Run("flat union and array order preserved", func(t *testing.T) {
		path := newAccountsPath(t)
		writeAccountsRaw(t, path, `{"version":1,"accounts":[
			{"id":"opencode-go","provider":"opencode-go","type":"opencode","ref":"opencode-go"},
			{"id":"commandcode-2","provider":"commandcode","type":"api","key":"`+sentinelAccountKeyA+`"},
			{"id":"deepseek-env","provider":"deepseek","type":"env","env":"SYNTH_ACCOUNT_ENV"}
		],"retired":["old-account"]}`)
		doc, err := ReadAccounts(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Accounts) != 3 {
			t.Fatalf("accounts = %d", len(doc.Accounts))
		}
		if doc.Accounts[0].Auth.Type != AuthTypeOpenCode || doc.Accounts[0].Auth.Ref != "opencode-go" ||
			doc.Accounts[1].Auth.Type != AuthTypeAPI || doc.Accounts[1].Auth.Key != sentinelAccountKeyA ||
			doc.Accounts[2].Auth.Type != AuthTypeEnv || doc.Accounts[2].Auth.Env != "SYNTH_ACCOUNT_ENV" {
			t.Fatalf("flat auth union or order lost: %#v", doc.Accounts)
		}
		if !reflect.DeepEqual(doc.Retired, []string{"old-account"}) {
			t.Fatalf("retired = %v", doc.Retired)
		}
		if err := ValidateAccountProviders(doc, knownProviders); err != nil {
			t.Fatalf("valid document rejected: %v", err)
		}
	})

	validKey := sentinelAccountKeyA
	readErrCases := []struct{ name, raw string }{
		{"top level duplicate key", `{"version":1,"version":1,"accounts":[],"retired":[]}`},
		{"account duplicate key", `{"version":1,"accounts":[{"id":"a","id":"b","provider":"commandcode","type":"api","key":"` + validKey + `"}],"retired":[]}`},
		{"unknown top field", `{"version":1,"accounts":[],"retired":[],"extra":1}`},
		{"unknown account field", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + validKey + `","extra":1}],"retired":[]}`},
		{"illegal version zero", `{"version":0,"accounts":[],"retired":[]}`},
		{"illegal version two", `{"version":2,"accounts":[],"retired":[]}`},
		{"missing version", `{"accounts":[],"retired":[]}`},
		{"null version", `{"version":null,"accounts":[],"retired":[]}`},
		{"missing accounts", `{"version":1,"retired":[]}`},
		{"null accounts", `{"version":1,"accounts":null,"retired":[]}`},
		{"trailing data", `{"version":1,"accounts":[],"retired":[]} {}`},
		{"api mixes ref", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + validKey + `","ref":"x"}],"retired":[]}`},
		{"api mixes env", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + validKey + `","env":"X"}],"retired":[]}`},
		{"opencode mixes key", `{"version":1,"accounts":[{"id":"a","provider":"opencode-go","type":"opencode","ref":"x","key":"` + validKey + `"}],"retired":[]}`},
		{"env mixes ref", `{"version":1,"accounts":[{"id":"a","provider":"deepseek","type":"env","env":"X","ref":"x"}],"retired":[]}`},
		{"api missing key", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api"}],"retired":[]}`},
		{"api null key", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":null}],"retired":[]}`},
		{"opencode missing ref", `{"version":1,"accounts":[{"id":"a","provider":"opencode-go","type":"opencode"}],"retired":[]}`},
		{"env missing env", `{"version":1,"accounts":[{"id":"a","provider":"deepseek","type":"env"}],"retired":[]}`},
		{"unknown type", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"keychain","key":"` + validKey + `"}],"retired":[]}`},
		{"missing type", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","key":"` + validKey + `"}],"retired":[]}`},
		{"bad account id", `{"version":1,"accounts":[{"id":"Bad","provider":"commandcode","type":"api","key":"` + validKey + `"}],"retired":[]}`},
		{"empty account id", `{"version":1,"accounts":[{"id":"","provider":"commandcode","type":"api","key":"` + validKey + `"}],"retired":[]}`},
		{"bad env name", `{"version":1,"accounts":[{"id":"a","provider":"deepseek","type":"env","env":"1BAD"}],"retired":[]}`},
		{"empty provider", `{"version":1,"accounts":[{"id":"a","provider":"","type":"api","key":"` + validKey + `"}],"retired":[]}`},
		{"opencode brace selector", `{"version":1,"accounts":[{"id":"a","provider":"opencode-go","type":"opencode","ref":"a{b}"}],"retired":[]}`},
		{"opencode control selector", `{"version":1,"accounts":[{"id":"a","provider":"opencode-go","type":"opencode","ref":"a\u0001b"}],"retired":[]}`},
	}
	for _, tc := range readErrCases {
		t.Run(tc.name, func(t *testing.T) {
			path := newAccountsPath(t)
			writeAccountsRaw(t, path, tc.raw)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReadAccounts(path); err == nil {
				t.Fatal("invalid accounts document accepted")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("reader modified the accounts file")
			}
		})
	}

	t.Run("catalog-aware validation", func(t *testing.T) {
		api := func(key string) AccountAuth { return AccountAuth{Type: AuthTypeAPI, Key: key} }
		cases := []struct {
			name string
			doc  AccountFile
			ids  []string
		}{
			{"duplicate id", AccountFile{Version: 1, Accounts: []Account{
				{ID: "a", Provider: "commandcode", Auth: api(sentinelAccountKeyA)},
				{ID: "a", Provider: "deepseek", Auth: api(sentinelAccountKeyB)},
			}}, knownProviders},
			{"unknown template", AccountFile{Version: 1, Accounts: []Account{
				{ID: "a", Provider: "nope", Auth: api(sentinelAccountKeyA)},
			}}, knownProviders},
			{"active-retired intersection", AccountFile{Version: 1, Accounts: []Account{
				{ID: "a", Provider: "commandcode", Auth: api(sentinelAccountKeyA)},
			}, Retired: []string{"a"}}, knownProviders},
			{"duplicate retired", AccountFile{Version: 1, Retired: []string{"x", "x"}}, knownProviders},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := ValidateAccountProviders(tc.doc, tc.ids); err == nil {
					t.Fatal("invalid document passed provider validation")
				}
			})
		}
		if err := ValidateAccountProviders(sampleAccountFile(), knownProviders); err != nil {
			t.Fatalf("valid document rejected: %v", err)
		}
	})

	t.Run("write uses flat fields and never null arrays", func(t *testing.T) {
		path := newAccountsPath(t)
		mustWriteAccounts(t, path, sampleAccountFile())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			t.Fatal(err)
		}
		if string(top["accounts"]) == "null" || string(top["retired"]) == "null" {
			t.Fatalf("null array serialized: %s", raw)
		}
		if _, ok := top["version"]; !ok {
			t.Fatalf("version omitted: %s", raw)
		}
		if strings.Contains(string(raw), `"auth"`) {
			t.Fatalf("nested auth leaked to disk: %s", raw)
		}
		back := readAccountsFile(t, path)
		if len(back.Accounts) != len(sampleAccountFile().Accounts) {
			t.Fatalf("roundtrip accounts = %d", len(back.Accounts))
		}
		for i, acc := range back.Accounts {
			if acc.ID != sampleAccountFile().Accounts[i].ID || acc.Auth != sampleAccountFile().Accounts[i].Auth {
				t.Fatalf("roundtrip account %d = %#v", i, acc)
			}
		}
		if back.Retired == nil || len(back.Retired) != 1 || back.Retired[0] != "old-account" {
			t.Fatalf("roundtrip retired = %#v", back.Retired)
		}

		empty := newAccountsPath(t)
		mustWriteAccounts(t, empty, AccountFile{Version: 1})
		raw, err = os.ReadFile(empty)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"accounts":[]`) || !strings.Contains(string(raw), `"retired":[]`) {
			t.Fatalf("empty document did not serialize empty arrays: %s", raw)
		}
	})
}

// faultTempFile wraps a real temporary file so a specific stage can fail.
type faultTempFile struct {
	f                           *os.File
	writeErr, syncErr, closeErr error
}

func (x *faultTempFile) Name() string               { return x.f.Name() }
func (x *faultTempFile) Stat() (os.FileInfo, error) { return x.f.Stat() }
func (x *faultTempFile) Chmod(m os.FileMode) error  { return x.f.Chmod(m) }
func (x *faultTempFile) Write(b []byte) (int, error) {
	if x.writeErr != nil {
		return 0, x.writeErr
	}
	return x.f.Write(b)
}
func (x *faultTempFile) Sync() error {
	if x.syncErr != nil {
		return x.syncErr
	}
	return x.f.Sync()
}
func (x *faultTempFile) Hold() (*os.File, error) { return platform.HoldOpenFile(x.f) }
func (x *faultTempFile) Close() error {
	err := x.f.Close()
	if x.closeErr != nil {
		return x.closeErr
	}
	return err
}

// TestAccountsAtomic0600 covers the §13.1 commit point: temp write, file fsync,
// close and rename are all before commit, and any of them failing leaves the old
// bytes in place with no temporary residue.
func TestAccountsAtomic0600(t *testing.T) {
	oldDoc := sampleAccountFile()
	newDoc := sampleAccountFile()
	newDoc.Accounts = append(newDoc.Accounts, Account{ID: "openrouter-2", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyB}, OpenRouterQuantizations: []string{"fp8"}})

	t.Run("success commits 0600", func(t *testing.T) {
		path := newAccountsPath(t)
		mustWriteAccounts(t, path, oldDoc)
		res, err := WriteAccounts(path, newDoc)
		if err != nil || !res.Committed || len(res.Warnings) != 0 {
			t.Fatalf("success = %+v, %v", res, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v", info.Mode().Perm())
		}
		assertNoAccountsTemp(t, filepath.Dir(path))
		back := readAccountsFile(t, path)
		if len(back.Accounts) != len(newDoc.Accounts) {
			t.Fatalf("committed accounts = %d", len(back.Accounts))
		}
	})

	t.Run("first write creates 0600", func(t *testing.T) {
		path := newAccountsPath(t)
		res, err := WriteAccounts(path, newDoc)
		if err != nil || !res.Committed {
			t.Fatalf("create = %+v, %v", res, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v", info.Mode().Perm())
		}
		assertNoAccountsTemp(t, filepath.Dir(path))
	})

	stageErr := errors.New("synthetic stage failure")
	for _, tc := range []struct {
		name    string
		install func(t *testing.T)
	}{
		{"write failure", func(t *testing.T) {
			installFaultTemp(t, &faultTempFile{writeErr: stageErr})
		}},
		{"fsync failure", func(t *testing.T) {
			installFaultTemp(t, &faultTempFile{syncErr: stageErr})
		}},
		{"close failure", func(t *testing.T) {
			installFaultTemp(t, &faultTempFile{closeErr: stageErr})
		}},
		{"rename failure", func(t *testing.T) {
			prev := accountsRename
			accountsRename = func(string, string) error { return stageErr }
			t.Cleanup(func() { accountsRename = prev })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := newAccountsPath(t)
			mustWriteAccounts(t, path, oldDoc)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			tc.install(t)
			res, err := WriteAccounts(path, newDoc)
			if err == nil || res.Committed {
				t.Fatalf("failed stage committed: %+v, %v", res, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("old bytes changed on a pre-commit failure")
			}
			assertNoAccountsTemp(t, filepath.Dir(path))
		})
	}

	t.Run("symlink target rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks need a privilege; NOT_RUN on this host")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "accounts.json")
		decoy := filepath.Join(dir, "decoy.json")
		writeAccountsRaw(t, decoy, `{"version":1,"accounts":[],"retired":[]}`)
		decoyBefore, _ := os.ReadFile(decoy)
		if err := os.Symlink(decoy, path); err != nil {
			t.Fatal(err)
		}
		res, err := WriteAccounts(path, newDoc)
		if err == nil || res.Committed {
			t.Fatalf("symlink target accepted: %+v", res)
		}
		if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatal("symlink target was followed or replaced")
		}
		decoyAfter, _ := os.ReadFile(decoy)
		if !bytes.Equal(decoyBefore, decoyAfter) {
			t.Fatal("symlink target decoy was modified")
		}
		assertNoAccountsTemp(t, dir)
	})

	t.Run("replacement race rejected", func(t *testing.T) {
		path := newAccountsPath(t)
		mustWriteAccounts(t, path, oldDoc)
		decoyRaw := `{"version":1,"accounts":[],"retired":[]}`
		prev := newAccountsTemp
		swapped := false
		newAccountsTemp = func(dir string) (accountsTempFile, error) {
			if !swapped {
				swapped = true
				if err := os.Remove(path); err != nil {
					return nil, err
				}
				if err := platform.WritePrivateFile(path, []byte(decoyRaw)); err != nil {
					return nil, err
				}
			}
			f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
			if err != nil {
				return nil, err
			}
			return accountsStagingFile{f}, nil
		}
		t.Cleanup(func() { newAccountsTemp = prev })
		res, err := WriteAccounts(path, newDoc)
		if err == nil || res.Committed {
			t.Fatalf("replacement race accepted: %+v", res)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != decoyRaw {
			t.Fatal("replacement was overwritten")
		}
		assertNoAccountsTemp(t, filepath.Dir(path))
	})

	t.Run("creation race rejected", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "accounts.json")
		decoyRaw := `{"version":1,"accounts":[],"retired":[]}`
		prev := newAccountsTemp
		created := false
		newAccountsTemp = func(dir string) (accountsTempFile, error) {
			if !created {
				created = true
				if err := platform.WritePrivateFile(path, []byte(decoyRaw)); err != nil {
					return nil, err
				}
			}
			f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
			if err != nil {
				return nil, err
			}
			return accountsStagingFile{f}, nil
		}
		t.Cleanup(func() { newAccountsTemp = prev })
		res, err := WriteAccounts(path, newDoc)
		if err == nil || res.Committed {
			t.Fatalf("creation race accepted: %+v", res)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != decoyRaw {
			t.Fatal("racing creation was overwritten")
		}
		assertNoAccountsTemp(t, dir)
	})
}

func installFaultTemp(t *testing.T, fault *faultTempFile) {
	t.Helper()
	prev := newAccountsTemp
	newAccountsTemp = func(dir string) (accountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
		if err != nil {
			return nil, err
		}
		fault.f = f
		return fault, nil
	}
	t.Cleanup(func() { newAccountsTemp = prev })
}

// TestAccountsPostRenameDirectorySyncFailure fixes the commit point at rename:
// a directory fsync failure afterwards is a success with a warning, never a
// fabricated "unchanged" failure.
func TestAccountsPostRenameDirectorySyncFailure(t *testing.T) {
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())

	newDoc := sampleAccountFile()
	newDoc.Accounts = append(newDoc.Accounts, Account{ID: "extra", Provider: "deepseek", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyB}})

	prev := syncAccountsDir
	syncAccountsDir = func(string) error { return errors.New("synthetic directory sync failure") }
	t.Cleanup(func() { syncAccountsDir = prev })

	res, err := WriteAccounts(path, newDoc)
	if err != nil || !res.Committed {
		t.Fatalf("post-rename failure = %+v, %v; want committed success", res, err)
	}
	if !reflect.DeepEqual(res.Warnings, []string{"accounts_directory_sync_failed"}) {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	back := readAccountsFile(t, path)
	if len(back.Accounts) != len(newDoc.Accounts) {
		t.Fatalf("committed file was not the new content: %d accounts", len(back.Accounts))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	assertNoAccountsTemp(t, filepath.Dir(path))
}

// TestManagedKeyReadEachRequestNoFallback proves managed_local resolution reads
// the private router file per request, matches the provider ID exactly and
// never borrows an env, file or OpenCode source.
func TestManagedKeyReadEachRequestNoFallback(t *testing.T) {
	mustWriteManaged := func(t *testing.T, path string, accounts AccountFile) {
		t.Helper()
		doc := EmptyRouter()
		for _, a := range accounts.Accounts {
			preset := a.Provider
			doc.Providers = append(doc.Providers, RouterProvider{ID: a.ID, Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: a.Auth.Type, Key: a.Auth.Key, Env: a.Auth.Env, Ref: a.Auth.Ref}, Models: []RouterProviderModel{}})
		}
		if _, err := WriteRouter(path, doc); err != nil {
			t.Fatal(err)
		}
	}
	apiDoc := func(key string) AccountFile {
		return AccountFile{Version: 1, Accounts: []Account{
			{ID: "acct-a", Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeAPI, Key: key}},
		}}
	}

	t.Run("reread each request without caching", func(t *testing.T) {
		path := newAccountsPath(t)
		mustWriteManaged(t, path, apiDoc(sentinelAccountKeyA))
		ref := Ref{Kind: KindManagedLocal, Path: path, ProviderID: "acct-a"}
		got, err := Resolve(context.Background(), ref)
		if err != nil || got != sentinelAccountKeyA {
			t.Fatalf("first = %q, %v", got, err)
		}
		mustWriteManaged(t, path, apiDoc(sentinelAccountKeyB))
		got, err = Resolve(context.Background(), ref)
		if err != nil || got != sentinelAccountKeyB {
			t.Fatalf("second = %q, %v; stale key cached", got, err)
		}
	})

	t.Run("no cross source fallback", func(t *testing.T) {
		path := newAccountsPath(t)
		t.Setenv("SYNTH_MANAGED_ENV", sentinelAccountKeyA)
		mustWriteManaged(t, path, AccountFile{Version: 1, Accounts: []Account{
			{ID: "env-acct", Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeEnv, Env: "SYNTH_MANAGED_ENV"}},
		}})
		if got, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal, Path: path, ProviderID: "env-acct"}); err == nil || got != "" {
			t.Fatal("managed resolution borrowed an env source")
		}
		mustWriteManaged(t, path, AccountFile{Version: 1, Accounts: []Account{
			{ID: "oc-acct", Provider: "opencode-go", Auth: AccountAuth{Type: AuthTypeOpenCode, Ref: "wanted"}},
		}})
		if got, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal, Path: path, ProviderID: "oc-acct"}); err == nil || got != "" {
			t.Fatal("managed resolution borrowed an OpenCode source")
		}
		t.Setenv("absent", sentinelAccountKeyA)
		got, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal, Path: path, ProviderID: "absent"})
		if err == nil || got != "" {
			t.Fatal("absent managed account resolved")
		}
		assertNoSentinels(t, err)
	})

	t.Run("invalid managed keys rejected without echo", func(t *testing.T) {
		for _, bad := range []string{"", strings.Repeat("k", 1025), "SYNTH-\u00e9", "SYNTH KEY"} {
			encoded, err := json.Marshal(bad)
			if err != nil {
				t.Fatal(err)
			}
			raw := `{"version":1,"models":[],"providers":[{"id":"acct","preset":"commandcode","auth":{"type":"api","key":` + string(encoded) + `},"models":[]}],"links":[],"retired":{"providers":[]}}`
			path := newAccountsPath(t)
			writeAccountsRaw(t, path, raw)
			got, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal, Path: path, ProviderID: "acct"})
			if err == nil || got != "" {
				t.Fatalf("invalid managed key %q resolved", bad)
			}
			if strings.Contains(err.Error()+SafeReason(err), bad) && bad != "" {
				t.Fatal("credential error echoed the key")
			}
			assertNoSentinels(t, err)
		}
	})

	t.Run("opencode oauth still rejected", func(t *testing.T) {
		authPath := writeAuthFile(t, `{"wanted":{"type":"oauth","access":"`+sentinelAccess+`","refresh":"`+sentinelRefresh+`"}}`)
		if _, err := Resolve(context.Background(), Ref{Kind: KindOpenCode, Path: authPath, ProviderID: "wanted"}); credCode(t, err) != CodeTypeNotSupported {
			t.Fatalf("want %s, got %v", CodeTypeNotSupported, err)
		}
	})
}

// TestAccountsExactFieldNames fixes finding 5: encoding/json matches keys
// case-insensitively, so a "Version"/"Key" alias must be rejected before the
// struct decode rather than silently overwriting a credential.
func TestAccountsExactFieldNames(t *testing.T) {
	key := sentinelAccountKeyA
	cases := []struct{ name, raw string }{
		{"version alias", `{"version":2,"Version":1,"accounts":[],"retired":[]}`},
		{"version uppercase", `{"Version":1,"accounts":[],"retired":[]}`},
		{"accounts alias", `{"version":1,"Accounts":[],"retired":[]}`},
		{"retired alias", `{"version":1,"accounts":[],"Retired":[]}`},
		{"account id alias", `{"version":1,"accounts":[{"Id":"a","provider":"commandcode","type":"api","key":"` + key + `"}],"retired":[]}`},
		{"account key alias", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","Key":"` + key + `","key":"` + key + `"}],"retired":[]}`},
		{"account type alias", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","Type":"api","key":"` + key + `"}],"retired":[]}`},
		{"account unknown field", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + key + `","extra":1}],"retired":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := newAccountsPath(t)
			writeAccountsRaw(t, path, tc.raw)
			if _, err := ReadAccounts(path); err == nil {
				t.Fatal("case-aliased or unknown field accepted")
			}
		})
	}
}

// TestAccountsIdentityAndNullInvariants fixes finding 4: explicit nulls,
// invalid retired IDs, duplicate active IDs and active-retired intersections
// must be rejected by the reader, the writer and managed resolution alike.
func TestAccountsIdentityAndNullInvariants(t *testing.T) {
	key := sentinelAccountKeyA
	readCases := []struct{ name, raw string }{
		{"retired null", `{"version":1,"accounts":[],"retired":null}`},
		{"retired entry null", `{"version":1,"accounts":[],"retired":[null]}`},
		{"retired invalid id", `{"version":1,"accounts":[],"retired":["Bad"]}`},
		{"retired empty id", `{"version":1,"accounts":[],"retired":[""]}`},
		{"retired non-string", `{"version":1,"accounts":[],"retired":[5]}`},
		{"duplicate active id", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + key + `"},{"id":"a","provider":"deepseek","type":"api","key":"` + key + `"}],"retired":[]}`},
		{"duplicate retired id", `{"version":1,"accounts":[],"retired":["gone","gone"]}`},
		{"active-retired intersection", `{"version":1,"accounts":[{"id":"a","provider":"commandcode","type":"api","key":"` + key + `"}],"retired":["a"]}`},
	}
	for _, tc := range readCases {
		t.Run("read/"+tc.name, func(t *testing.T) {
			path := newAccountsPath(t)
			writeAccountsRaw(t, path, tc.raw)
			if _, err := ReadAccounts(path); err == nil {
				t.Fatal("invalid identity or null invariant accepted by reader")
			}
		})
	}

	api := func(id, key string) Account {
		return Account{ID: id, Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeAPI, Key: key}}
	}
	writeCases := []struct {
		name string
		doc  AccountFile
	}{
		{"duplicate active id", AccountFile{Version: 1, Accounts: []Account{api("a", key), api("a", key)}}},
		{"duplicate retired id", AccountFile{Version: 1, Retired: []string{"gone", "gone"}}},
		{"invalid retired id", AccountFile{Version: 1, Retired: []string{"Bad"}}},
		{"active-retired intersection", AccountFile{Version: 1, Accounts: []Account{api("a", key)}, Retired: []string{"a"}}},
	}
	for _, tc := range writeCases {
		t.Run("write/"+tc.name, func(t *testing.T) {
			path := newAccountsPath(t)
			res, err := WriteAccounts(path, tc.doc)
			if err == nil || res.Committed {
				t.Fatalf("invalid document committed: %+v", tc.doc)
			}
		})
	}

	t.Run("resolution rejects duplicate managed id", func(t *testing.T) {
		raw := `{"version":1,"accounts":[{"id":"dup","provider":"commandcode","type":"api","key":"` + sentinelAccountKeyA + `"},{"id":"dup","provider":"deepseek","type":"api","key":"` + sentinelAccountKeyB + `"}],"retired":[]}`
		path := newAccountsPath(t)
		writeAccountsRaw(t, path, raw)
		got, err := Resolve(context.Background(), Ref{Kind: KindManagedLocal, Path: path, ProviderID: "dup"})
		if err == nil || got != "" {
			t.Fatal("duplicate managed id resolved to a key")
		}
		assertNoSentinels(t, err)
	})
}

// TestAccountsSerializedSizeBound fixes finding 3: the writer must reject a
// document its own reader cannot read (over 1 MiB) before staging, leaving the
// old bytes and no residue.
func TestAccountsSerializedSizeBound(t *testing.T) {
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	big := AccountFile{Version: 1}
	for i := 0; i < 1000; i++ {
		big.Accounts = append(big.Accounts, Account{
			ID:       fmt.Sprintf("acct-%04d", i),
			Provider: "commandcode",
			Auth:     AccountAuth{Type: AuthTypeAPI, Key: strings.Repeat("k", 1024)},
		})
	}
	res, err := WriteAccounts(path, big)
	if err == nil || res.Committed {
		t.Fatalf("unreadable oversized document committed: %+v", res)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("old bytes changed on size rejection")
	}
	assertNoAccountsTemp(t, filepath.Dir(path))

	// The reader really cannot read what the writer would have committed.
	raw, err := marshalAccounts(big)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= maxAccountsFileBytes {
		t.Fatalf("test document is only %d bytes; expected over the reader bound", len(raw))
	}
}

// swapTempFile closes the real staging descriptor and then replaces its
// pathname, forcing the source-identity check finding 2 requires.
type swapTempFile struct {
	f       *os.File
	swap    func(path string)
	swapped bool
}

func (x *swapTempFile) Name() string               { return x.f.Name() }
func (x *swapTempFile) Stat() (os.FileInfo, error) { return x.f.Stat() }
func (x *swapTempFile) Chmod(m os.FileMode) error  { return x.f.Chmod(m) }
func (x *swapTempFile) Write(b []byte) (int, error) {
	return x.f.Write(b)
}
func (x *swapTempFile) Sync() error {
	return x.f.Sync()
}
func (x *swapTempFile) Hold() (*os.File, error) { return platform.HoldOpenFile(x.f) }
func (x *swapTempFile) Close() error {
	err := x.f.Close()
	if x.swap != nil && !x.swapped {
		x.swapped = true
		x.swap(x.f.Name())
	}
	return err
}

// TestAccountsStagingSourceReplacement fixes finding 2: replacing the staging
// pathname after it was written must be detected before rename, not published.
func TestAccountsStagingSourceReplacement(t *testing.T) {
	decoy := []byte(`{"version":1,"accounts":[{"id":"decoy","provider":"commandcode","type":"api","key":"` + sentinelAccountKeyB + `"}],"retired":[]}`)
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newDoc := sampleAccountFile()
	newDoc.Accounts = append(newDoc.Accounts, Account{ID: "extra", Provider: "deepseek", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyB}})

	prev := newAccountsTemp
	newAccountsTemp = func(dir string) (accountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
		if err != nil {
			return nil, err
		}
		return &swapTempFile{f: f, swap: func(staging string) {
			_ = os.Remove(staging)
			_ = platform.WritePrivateFile(staging, decoy)
		}}, nil
	}
	t.Cleanup(func() { newAccountsTemp = prev })

	res, err := WriteAccounts(path, newDoc)
	if err == nil || res.Committed {
		t.Fatalf("replaced staging source was published: %+v", res)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("destination changed on source replacement")
	}
	if bytes.Equal(after, decoy) {
		t.Fatal("decoy staging content was published")
	}
	assertNoAccountsTemp(t, filepath.Dir(path))
}

// TestAccountsWindowsPrivateRoundtrip is the native Windows privacy roundtrip.
// It genuinely only runs on Windows; everywhere else it is NOT_RUN, so a
// cross-compile is never presented as native evidence.
func TestAccountsWindowsPrivateRoundtrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows private-file roundtrip NOT_RUN on this host (cross-compile build only)")
	}
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())
	back := readAccountsFile(t, path)
	if len(back.Accounts) != len(sampleAccountFile().Accounts) {
		t.Fatalf("native Windows roundtrip accounts = %d", len(back.Accounts))
	}
}
