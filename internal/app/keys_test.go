package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// keysSyntheticValue is written only into isolated temporary router documents.
// No test prints it, and no assertion forwards it from stdout/stderr.
const keysSyntheticValue = "SYNTHETIC_PROVIDER_KEY_SENTINEL"

func keysRouterDocument(version int) credentials.RouterDocument {
	preset := "deepseek"
	doc := credentials.EmptyRouter()
	doc.Version = version
	doc.Models = []credentials.RouterModel{{ID: catalog.PublicModel, ContextLimit: 1_000_000, OutputLimit: 384_000}}
	doc.Providers = []credentials.RouterProvider{{
		ID: "a", Name: "A", Preset: &preset, Protocol: protocol.OpenAIChat,
		Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: keysSyntheticValue},
		Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel}},
	}}
	doc.Links = []credentials.RouterLink{{
		ID: "deepseek", Models: []string{catalog.PublicModel}, Model: catalog.PublicModel,
		Route: []routepolicy.Card{{Provider: "a"}}, Attempts: 1,
	}}
	return doc
}

func writeKeysRouter(t *testing.T, stateDir string, version int) string {
	t.Helper()
	path := filepath.Join(stateDir, "router.json")
	if _, err := credentials.WriteRouter(path, keysRouterDocument(version)); err != nil {
		t.Fatalf("write synthetic router document: %v", err)
	}
	return path
}

func keysCLI(t *testing.T, deps cliDeps, configPath, stateDir string, args ...string) (int, string, string) {
	t.Helper()
	full := append([]string{"--config", configPath, "--state-dir", stateDir}, args...)
	return runCLIWithDeps(t, deps, full...)
}

// stripProviderKeyBackupNotices removes the single fixed startup notice about
// existing plaintext backups. A fixture that starts from a legacy router
// document legitimately creates one, so exact startup-log assertions filter
// that record rather than forbidding the reviewed notice.
func stripProviderKeyBackupNotices(log string) string {
	lines := strings.Split(log, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, `"msg":"provider_key_backups_present"`) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// keysStartupFixture prepares a disposable state directory with a plaintext
// v6/v7 router and an open store for direct startup-protection tests.
func keysStartupFixture(t *testing.T, version int) (config.Loaded, []catalog.Template, *store.Store, string, string) {
	t.Helper()
	_, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, version)
	templates, err := catalog.Load()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return hotConfig(t), templates, st, routerPath, stateDir
}

// keysCompileRules returns the strictly compiled allocation identities for one
// document, using the same compiler as startup protection.
func keysCompileRules(t *testing.T, cfg config.Loaded, routerPath string, templates []catalog.Template, doc credentials.RouterDocument) []routepolicy.RuleIdentity {
	t.Helper()
	revision, err := randomViewRevision()
	if err != nil {
		t.Fatalf("view revision: %v", err)
	}
	view, err := compileRouterDocument(cfg, routerPath, templates, doc, revision)
	if err != nil {
		t.Fatalf("compile router document: %v", err)
	}
	return view.Graph().AllocationRules()
}

func TestKeysUnprotectDispatch(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	// Isolated test paths may contain a symlinked system prefix; the CLI
	// normalizes them once at dispatch, as serve/init/migrate also do.
	wantStateDir, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	wantRouterPath, err := filepath.EvalSymlinks(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	backups := map[string][]byte{
		routerPath + ".v6-0123456789ab.bak":             []byte("SYNTHETIC_ROUTER_BACKUP_SENTINEL"),
		filepath.Join(stateDir, "accounts.json"):        []byte("SYNTHETIC_ACCOUNTS_SENTINEL"),
		filepath.Join(stateDir, "accounts.json.v1.bak"): []byte("SYNTHETIC_ACCOUNTS_BACKUP_SENTINEL"),
	}
	for path, raw := range backups {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}

	var order []string
	var gotState string
	var gotProtect bool
	deps := cliDeps{
		routerKeyStageCleanup: func(dir string) error {
			order = append(order, "cleanup")
			if dir != wantStateDir {
				t.Errorf("cleanup state directory = %q", dir)
			}
			return nil
		},
		readRouterSnapshot: func(path string) (credentials.RouterDocument, string, error) {
			order = append(order, "read")
			if path != wantRouterPath {
				t.Errorf("router path = %q", path)
			}
			return keysRouterDocument(credentials.RouterVersionCurrent), strings.Repeat("0", 64), nil
		},
		routerKeyMigration: func(_ context.Context, dir string, protect bool) error {
			order = append(order, "migrate")
			gotState, gotProtect = dir, protect
			return nil
		},
	}

	code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("keys unprotect = %d stdout=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(out, "provider keys unprotected") {
		t.Fatalf("keys unprotect output = %q", out)
	}
	if gotState != wantStateDir || gotProtect {
		t.Fatalf("migration = %q protect=%t, want %q protect=false", gotState, gotProtect, wantStateDir)
	}
	if !reflect.DeepEqual(order, []string{"cleanup", "read", "migrate"}) {
		t.Fatalf("key migration order = %v", order)
	}
	for path, want := range backups {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("backup %s: %v", filepath.Base(path), err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("backup %s was modified", filepath.Base(path))
		}
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("app changed router.json outside the credentials migration: %v", err)
	}
	if strings.Contains(out+stderr, keysSyntheticValue) {
		t.Fatal("key value leaked to command output")
	}
}

func TestKeysRefusesLiveCoreStateLock(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	deps := cliDeps{
		routerKeyStageCleanup: func(string) error {
			t.Fatal("keys cleaned staging while another instance held the state lock")
			return nil
		},
		readRouterSnapshot: func(string) (credentials.RouterDocument, string, error) {
			t.Fatal("keys read router.json while another instance held the state lock")
			return credentials.RouterDocument{}, "", nil
		},
		routerKeyMigration: func(context.Context, string, bool) error {
			t.Fatal("keys migrated while another instance held the state lock")
			return nil
		},
	}
	want := "sluice: " + platform.CodeLocked + ": another router instance holds the state directory lock\n"
	code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm")
	if code != ExitUnavailable || out != "" || stderr != want {
		t.Fatalf("keys unprotect with a live lock = %d %q %q", code, out, stderr)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("lock refusal changed router.json: %v", err)
	}
}

// TestKeysRefusesPendingLegacyRootBeforeRootCreation is the regression for the
// offline key command taking the user-instance lock in the current default root
// while only the legacy data root exists. Creating that root would turn the next
// ordinary start into a both-roots conflict before the one-time directory
// migration could run. The refusal is read-only and must not initiate the
// directory migration or touch any legacy key document.
func TestKeysRefusesPendingLegacyRootBeforeRootCreation(t *testing.T) {
	t.Run("default paths", func(t *testing.T) { checkKeysPendingLegacyRefusal(t, false) })
	t.Run("explicit paths", func(t *testing.T) { checkKeysPendingLegacyRefusal(t, true) })
}

func checkKeysPendingLegacyRefusal(t *testing.T, explicit bool) {
	t.Helper()
	root := t.TempDir()
	isolateTestHome(t, root)
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	defaults := defaultTestPaths(t)
	legacy, err := platform.LegacyDefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	legacyLayout := platform.LayoutFor(legacy)
	if err := platform.EnsurePrivateDir(legacyLayout.StateDir); err != nil {
		t.Fatal(err)
	}
	legacyRouter := []byte(`{"version":7,"synthetic":"legacy router document"}`)
	legacyKey := []byte("SYNTHETIC_LEGACY_CREDENTIAL_KEY_SENTINEL")
	routerPath := filepath.Join(legacyLayout.StateDir, "router.json")
	keyPath := filepath.Join(legacyLayout.StateDir, credentials.CredentialKeyFileName)
	writeMigrationFile(t, routerPath, legacyRouter)
	writeMigrationFile(t, keyPath, legacyKey)
	before := migrationSnapshot(t, legacyLayout.StateRoot)

	deps := productionCLIDeps()
	deps.migrateLegacyPaths = func(context.Context) error {
		t.Error("keys initiated the directory migration")
		return nil
	}

	customConfig := filepath.Join(root, "custom", "config.toml")
	customState := filepath.Join(root, "custom", "state")
	args := []string{"keys", "unprotect", "--confirm"}
	if explicit {
		args = append([]string{"--config", customConfig, "--state-dir", customState}, args...)
	}
	code, out, stderr := runTriggerCommand(t, deps, args...)
	if code != ExitUnavailable || out != "" || !strings.Contains(stderr, "legacy Sluice directory") {
		t.Errorf("keys with a pending legacy root = %d out=%q stderr=%q", code, out, stderr)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, legacyLayout.StateRoot))
	if raw, err := os.ReadFile(routerPath); err != nil || !bytes.Equal(raw, legacyRouter) {
		t.Fatalf("legacy router document changed: %v", err)
	}
	if raw, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(raw, legacyKey) {
		t.Fatalf("legacy credential file changed: %v", err)
	}
	for _, path := range []string{customConfig, customState} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("refusal created %s: %v", path, err)
		}
	}
	assertNoDefaultRoots(t, defaults)
}

// TestKeysExplicitRootsUnaffectedByLegacyGuard proves the read-only guard does
// not block an explicit custom config/state pair when no legacy data root is
// pending.
func TestKeysExplicitRootsUnaffectedByLegacyGuard(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	if err := credentials.MigrateRouterKeys(context.Background(), stateDir, true); err != nil {
		t.Fatal("could not protect the synthetic router document")
	}

	deps := productionCLIDeps()
	deps.migrateLegacyPaths = func(context.Context) error {
		t.Fatal("keys initiated the directory migration")
		return nil
	}
	code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm")
	if code != ExitSuccess || stderr != "" || out != "provider keys unprotected\n" {
		t.Fatalf("explicit roots with no pending legacy root = %d out=%q stderr=%q", code, out, stderr)
	}
	doc, _, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil || doc.KeyProtection != nil || len(doc.Providers) != 1 || doc.Providers[0].Auth.Key != keysSyntheticValue {
		t.Fatal("unprotect did not restore the synthetic plaintext key")
	}
}

func TestKeysRequiresExplicitUnprotectConfirm(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	deps := cliDeps{
		routerKeyStageCleanup: func(string) error { t.Fatal("usage error reached cleanup"); return nil },
		readRouterSnapshot: func(string) (credentials.RouterDocument, string, error) {
			t.Fatal("usage error reached router read")
			return credentials.RouterDocument{}, "", nil
		},
		routerKeyMigration: func(context.Context, string, bool) error {
			t.Fatal("usage error reached migration")
			return nil
		},
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"keys"}, keysUsage},
		{[]string{"keys", "unprotect"}, keysUsage},
		{[]string{"keys", "unprotect", "--yes"}, keysUsage},
		{[]string{"keys", "unprotect", "--confirm", "extra"}, keysUsage},
		{[]string{"keys", "protect"}, "unknown keys command"},
		{[]string{"keys", "protect", "extra"}, "unknown keys command"},
		{[]string{"keys", "unknown"}, "unknown keys command"},
	} {
		code, out, stderr := keysCLI(t, deps, configPath, stateDir, tc.args...)
		if code != ExitInput || out != "" || !strings.Contains(stderr, tc.want) {
			t.Fatalf("keys %v = %d %q %q, want usage %q", tc.args, code, out, stderr, tc.want)
		}
	}
	// An unknown verb is untrusted command-line text and could be a pasted
	// secret. The refusal must be fixed and must never echo it.
	const sentinel = "KEYS_UNKNOWN_VERB_SENTINEL"
	code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", sentinel)
	if code != ExitInput || out != "" {
		t.Fatalf("unknown keys verb was not refused")
	}
	if strings.Contains(stderr, sentinel) {
		t.Fatal("unknown keys verb echoed the untrusted argument")
	}
	if stderr != "sluice: unknown keys command\n"+keysUsage+"\n" {
		t.Fatalf("unknown keys verb = %q, want the fixed usage error", stderr)
	}
}

func TestKeysRejectsMissingLegacyAndTamperedRouter(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := filepath.Join(stateDir, "router.json")
	if err := os.Remove(routerPath); err != nil {
		t.Fatal(err)
	}
	var migrations int
	deps := cliDeps{
		routerKeyStageCleanup: func(string) error { return nil },
		routerKeyMigration: func(context.Context, string, bool) error {
			migrations++
			return nil
		},
	}
	if code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm"); code != ExitInput || out != "" || !strings.Contains(stderr, "router configuration is missing") {
		t.Fatalf("missing router = %d %q %q", code, out, stderr)
	}

	legacy := []byte(`{"version":1,"models":[],"providers":[],"links":[],"retired":{"providers":[]}}`)
	if err := os.WriteFile(routerPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm"); code != ExitInput || out != "" || !strings.Contains(stderr, "version 6 or 7") {
		t.Fatalf("legacy router = %d %q %q", code, out, stderr)
	}

	tampered := deps
	tampered.readRouterSnapshot = func(string) (credentials.RouterDocument, string, error) {
		return credentials.RouterDocument{}, "", errors.New("synthetic tampered protected state")
	}
	if code, out, stderr := keysCLI(t, tampered, configPath, stateDir, "keys", "unprotect", "--confirm"); code != ExitInput || out != "" || !strings.Contains(stderr, "incomplete or invalid") {
		t.Fatalf("tampered protected state = %d %q %q", code, out, stderr)
	}
	if migrations != 0 {
		t.Fatalf("rejected states reached migration %d times", migrations)
	}
}

// TestKeysMigrationFailureIsFixedRetryableAndRedacted proves the explicit key
// command never repeats the migration error. The rename may have committed the
// new document before a durability confirmation failed, so no failure message
// may claim the previous bytes are preserved; retrying the same subcommand is
// the documented recovery, and an injected error carrying a key-like value
// must not reach stderr.
func TestKeysMigrationFailureIsFixedRetryableAndRedacted(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	want := "sluice: provider key unprotection could not be completed or confirmed; rerun sluice keys unprotect --confirm\n"
	for _, injected := range []error{
		errors.New("synthetic migration failure containing " + keysSyntheticValue),
		errors.New("router key state is committed but its directory entry is not durable; rerun the same conversion to confirm durability"),
	} {
		deps := cliDeps{
			routerKeyStageCleanup: func(string) error { return nil },
			readRouterSnapshot: func(string) (credentials.RouterDocument, string, error) {
				return keysRouterDocument(credentials.RouterVersionCurrent), strings.Repeat("0", 64), nil
			},
			routerKeyMigration: func(context.Context, string, bool) error { return injected },
		}
		code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm")
		if code != ExitUnavailable || out != "" || stderr != want {
			t.Fatalf("migration failure = %d %q %q, want exit %d and %q", code, out, stderr, ExitUnavailable, want)
		}
		if strings.Contains(stderr, keysSyntheticValue) {
			t.Fatal("migration failure echoed key material")
		}
		if strings.Contains(stderr, "preserved") {
			t.Fatal("migration failure claimed the previous bytes are preserved")
		}
	}
}

// preparePendingAllocationPublication stages a real prepared journal in a
// disposable database. It leaves the journal pending; the caller decides
// whether to settle it through the normal store recovery path.
func preparePendingAllocationPublication(t *testing.T, stateDir string) string {
	t.Helper()
	base := strings.Repeat("a", 64)
	candidate := strings.Repeat("b", 64)
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.ResolveAllocationRules(ctx, base, nil); err != nil {
		t.Fatalf("activate base publication: %v", err)
	}
	if err := st.StageAllocationRules(ctx, store.AllocationPublication{BaseDiskRevision: base, CandidateDiskRevision: candidate}); err != nil {
		t.Fatalf("stage allocation publication: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestKeysRefusesPendingAllocationPublicationAndRetriesAfterRecovery(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	base := preparePendingAllocationPublication(t, stateDir)
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}

	deps := cliDeps{
		routerKeyStageCleanup: func(string) error { t.Fatal("pending journal reached staging cleanup"); return nil },
		readRouterSnapshot: func(string) (credentials.RouterDocument, string, error) {
			t.Fatal("pending journal reached router read")
			return credentials.RouterDocument{}, "", nil
		},
		routerKeyMigration: func(context.Context, string, bool) error {
			t.Fatal("pending journal reached migration")
			return nil
		},
	}
	code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm")
	if code != ExitUnavailable || out != "" || !strings.Contains(stderr, "allocation publication is pending") || !strings.Contains(stderr, "start the current Core to recover it") {
		t.Fatalf("pending journal = %d %q %q", code, out, stderr)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("pending-journal refusal changed router.json: %v", err)
	}
	if strings.Contains(stderr, strings.Repeat("a", 64)) || strings.Contains(stderr, strings.Repeat("b", 64)) {
		t.Fatal("journal refusal printed a disk revision")
	}

	// Normal Core recovery settles the journal against the unchanged base
	// document; the explicit command can then run.
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAllocationRules(context.Background(), base, nil); err != nil {
		t.Fatalf("normal recovery: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var migrations int
	deps = cliDeps{
		routerKeyStageCleanup: func(string) error { return nil },
		readRouterSnapshot: func(string) (credentials.RouterDocument, string, error) {
			return keysRouterDocument(credentials.RouterVersionCurrent), strings.Repeat("0", 64), nil
		},
		routerKeyMigration: func(context.Context, string, bool) error {
			migrations++
			return nil
		},
	}
	if code, out, stderr := keysCLI(t, deps, configPath, stateDir, "keys", "unprotect", "--confirm"); code != ExitSuccess || out == "" || stderr != "" {
		t.Fatalf("retry after recovery = %d %q %q", code, out, stderr)
	}
	if migrations != 1 {
		t.Fatalf("retry migration calls = %d", migrations)
	}
}

func serveKeysRuntime(t *testing.T, configPath, stateDir string, cleanup func(string) error) (*serveRuntime, *bytes.Buffer) {
	t.Helper()
	var stderr bytes.Buffer
	return &serveRuntime{
		loaded:                hotConfig(t),
		configPath:            configPath,
		stateDir:              stateDir,
		stdout:                io.Discard,
		stderr:                &stderr,
		cleanupRouterKeyStage: cleanup,
		privacyAncestor:       func(string) (*os.Root, error) { return nil, nil },
		listen: func(string, string) (net.Listener, error) {
			return nil, errors.New("unexpected-listen")
		},
	}, &stderr
}

func TestServeCleansKeyStageOnlyAfterStateLock(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)

	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error {
		t.Fatal("key stage cleanup ran before the state lock was acquired")
		return nil
	})
	if code := r.run(context.Background()); code != ExitUnavailable || !strings.Contains(stderr.String(), platform.CodeLocked) {
		t.Fatalf("locked startup = %d %q", code, stderr.String())
	}
	release()

	r, stderr = serveKeysRuntime(t, configPath, stateDir, func(string) error {
		return errors.New("synthetic staged-migration cleanup failure")
	})
	r.openStore = func(string) (*store.Store, error) {
		t.Fatal("startup opened the store after a staged key-migration cleanup failure")
		return nil, nil
	}
	if code := r.run(context.Background()); code != ExitUnavailable || stderr.String() != "sluice: an interrupted encrypted-key migration could not be cleaned up; no state was changed\n" {
		t.Fatalf("cleanup failure = %d %q", code, stderr.String())
	}
}

func TestServeRejectsIncompleteKeyStateBeforeStore(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionCurrent)
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error { return nil })
	r.newPrivacyRuntime = func(context.Context, string) (*privacyRuntime, error) {
		t.Fatal("live runtime was assembled before the protected router preflight")
		return nil, nil
	}
	r.readRouterSnapshot = func(string) (credentials.RouterDocument, string, error) {
		return credentials.RouterDocument{}, "", errors.New("synthetic incomplete protected key state")
	}
	opened := false
	r.openStore = func(string) (*store.Store, error) {
		opened = true
		return nil, errors.New("unreachable")
	}
	if code := r.run(context.Background()); code != ExitInput || opened || stderr.String() != "sluice: router configuration is invalid\n" {
		t.Fatalf("incomplete key state = %d opened=%t stderr=%q", code, opened, stderr.String())
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rejected startup changed router.json: %v", err)
	}
}

// TestServeProtectsPlaintextKeysOnStartup proves the startup conversion is
// automatic for v6/v7, reports existing backup basenames once before the
// rewrite, and never touches those backups.
func TestServeProtectsPlaintextKeysOnStartup(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionInstances)
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	backupPath := routerPath + ".v7-0123456789ab.bak"
	backup := []byte("SYNTHETIC_ROUTER_BACKUP_SENTINEL")
	if err := os.WriteFile(backupPath, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	accountsPath := filepath.Join(stateDir, "accounts.json")
	accounts := []byte(`{"version":1,"accounts":[],"retired":[]}`)
	if err := os.WriteFile(accountsPath, accounts, 0o600); err != nil {
		t.Fatal(err)
	}
	accountsBackupPath := filepath.Join(stateDir, "accounts.json.v1.bak")
	accountsBackup := []byte("SYNTHETIC_ACCOUNTS_BACKUP_SENTINEL")
	if err := os.WriteFile(accountsBackupPath, accountsBackup, 0o600); err != nil {
		t.Fatal(err)
	}

	r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error { return nil })
	if code := r.run(context.Background()); code != ExitUnavailable || !strings.Contains(stderr.String(), "sluice: the data listener could not be bound") {
		t.Fatalf("startup with unavailable listener = %d %q", code, stderr.String())
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || bytes.Equal(before, after) {
		t.Fatalf("startup did not seal the plaintext router: %v", err)
	}
	if !bytes.Contains(after, []byte(`"key_protection"`)) || !bytes.Contains(after, []byte(`"key_enc"`)) || bytes.Contains(after, []byte(`"key":`)) {
		t.Fatal("startup did not produce a protected document")
	}
	if strings.Contains(string(after), keysSyntheticValue) || strings.Contains(stderr.String(), keysSyntheticValue) {
		t.Fatal("startup output or document leaked a provider key")
	}
	if _, err := os.Lstat(filepath.Join(stateDir, credentials.CredentialKeyFileName)); err != nil {
		t.Fatalf("startup did not create the credential key: %v", err)
	}
	gotBackup, err := os.ReadFile(backupPath)
	if err != nil || !bytes.Equal(gotBackup, backup) {
		t.Fatalf("startup changed an existing router backup: %v", err)
	}
	gotAccounts, err := os.ReadFile(accountsPath)
	if err != nil || !bytes.Equal(gotAccounts, accounts) {
		t.Fatalf("startup changed the existing accounts document: %v", err)
	}
	gotAccountsBackup, err := os.ReadFile(accountsBackupPath)
	if err != nil || !bytes.Equal(gotAccountsBackup, accountsBackup) {
		t.Fatalf("startup changed an existing accounts backup: %v", err)
	}

	wantNames := []string{"accounts.json", "accounts.json.v1.bak", filepath.Base(backupPath)}
	var reported [][]string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if !strings.Contains(line, `"msg":"provider_key_backups_present"`) {
			continue
		}
		if strings.Contains(line, stateDir) {
			t.Fatal("backup notice exposed a full path")
		}
		var entry struct {
			Basenames []string `json:"basenames"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode backup notice: %v", err)
		}
		reported = append(reported, entry.Basenames)
	}
	if len(reported) != 1 || !reflect.DeepEqual(reported[0], wantNames) {
		t.Fatalf("backup notices = %v, want one with %v", reported, wantNames)
	}
}

// TestServeRefusesWrongPendingAllocationDigestAfterLegacyUpgrade records the
// reviewed startup order: the legacy v1->v6 upgrade is no longer blocked by the
// allocation journal, but a journal that describes neither the post-upgrade
// bytes nor its candidate fails before any key protection write.
func TestServeRefusesWrongPendingAllocationDigestAfterLegacyUpgrade(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	routerPath := filepath.Join(stateDir, "router.json")
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	preparePendingAllocationPublication(t, stateDir)

	var listens int
	r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error { return nil })
	r.listen = func(string, string) (net.Listener, error) {
		listens++
		return nil, errors.New("unexpected-listen")
	}
	if code := r.run(context.Background()); code != ExitUnavailable ||
		!strings.Contains(stderr.String(), "allocation publication could not be reconciled; router.json was not converted") {
		t.Fatalf("wrong pending digest startup = %d stderr=%q", code, stderr.String())
	}
	if listens != 0 {
		t.Fatal("startup bound a listener before allocation reconciliation")
	}
	if _, err := os.Lstat(filepath.Join(stateDir, credentials.CredentialKeyFileName)); !os.IsNotExist(err) {
		t.Fatal("wrong pending digest still wrote key protection state")
	}
	upgraded, err := credentials.ReadRouter(routerPath)
	if err != nil || upgraded.Version != credentials.RouterVersionCurrent || upgraded.KeyProtection != nil {
		t.Fatalf("post-refusal router: version=%d protected=%t err=%v", upgraded.Version, upgraded.KeyProtection != nil, err)
	}
	if bytes.Equal(before, c5Read(t, routerPath)) {
		t.Fatal("legacy upgrade was still blocked by the journal")
	}
	if backups := upgradeBackupFiles(t, stateDir); len(backups) != 1 {
		t.Fatalf("legacy upgrade backups = %v", backups)
	}
	pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(stateDir, platform.DatabaseName))
	if err != nil || !pending {
		t.Fatalf("failed reconciliation must leave the journal pending: pending=%t err=%v", pending, err)
	}
	if strings.Contains(stderr.String(), keysSyntheticValue) {
		t.Fatal("startup refusal leaked a provider key")
	}
}

func TestMigrateResumesProtectedCommittedRouterWithoutRewrite(t *testing.T) {
	for _, name := range []string{"matching", "different credential", "different configuration", "wrong master"} {
		t.Run(name, func(t *testing.T) {
			path, state := c5Files(t)
			c5Interrupt(t, path, state)
			routerPath := filepath.Join(state, "router.json")
			if name == "different credential" || name == "different configuration" {
				doc, err := credentials.ReadRouter(routerPath)
				if err != nil {
					t.Fatal("could not read synthetic router")
				}
				if name == "different configuration" {
					doc.Models[0].OutputLimit--
				} else {
					for i := range doc.Providers {
						if doc.Providers[i].Auth.Type == credentials.AuthTypeAPI {
							doc.Providers[i].Auth.Key = keysSyntheticValue
						}
					}
				}
				if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
					t.Fatal("could not write changed synthetic router")
				}
			}
			// A serve bootstrap cannot finish before the schema-4 config exists,
			// so the committed halfway state is protected through the same
			// credentials conversion the startup path uses.
			if err := credentials.MigrateRouterKeys(context.Background(), state, true); err != nil {
				t.Fatal("could not protect synthetic router", err)
			}
			protected := c5Read(t, routerPath)
			if !bytes.Contains(protected, []byte(`"key_protection"`)) || !bytes.Contains(protected, []byte(`"key_enc"`)) || bytes.Contains(protected, []byte(`"key":`)) {
				t.Fatal("fixture does not contain protected inline credentials")
			}
			if name == "wrong master" {
				keyPath := filepath.Join(state, credentials.CredentialKeyFileName)
				wrong := c5Read(t, keyPath)
				wrong[0] ^= 1
				if err := os.WriteFile(keyPath, wrong, 0o600); err != nil {
					t.Fatal("could not replace synthetic master key")
				}
			}
			stamp := time.Unix(1234567890, 0)
			if err := os.Chtimes(routerPath, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(routerPath)
			if err != nil {
				t.Fatal(err)
			}

			code, out, stderr := c5Run(t, path, state, cliDeps{})
			c5AssertRouterUnchanged(t, routerPath, protected, before)
			if name == "matching" {
				if code != ExitSuccess || stderr != "" || out != "migration complete; backups preserved; run sluice serve\n" {
					t.Fatalf("resume did not report success: exit %d", code)
				}
				if !strings.Contains(string(c5Read(t, path)), "schema_version = 4") {
					t.Fatal("resume did not finish the schema 4 config")
				}
			} else {
				if code != ExitInput || out != "" || stderr != "sluice: router.json already exists; restore or finish the previous migration before retrying\n" {
					t.Fatalf("resume did not report a safe conflict: exit %d", code)
				}
				if string(c5Read(t, path)) != c5Legacy {
					t.Fatal("rejected resume changed the schema 3 config")
				}
			}
		})
	}
}

// protectKeysRouter runs the offline protect conversion on the disposable
// state directory so startup reads a genuinely protected document.
func protectKeysRouter(t *testing.T, stateDir string) {
	t.Helper()
	if err := credentials.MigrateRouterKeys(context.Background(), stateDir, true); err != nil {
		t.Fatalf("protect synthetic router: %v", err)
	}
}

func TestProtectStartupRouterKeysConvertsPlaintextVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"v6", credentials.RouterVersionCurrent},
		{"v7", credentials.RouterVersionInstances},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, templates, st, routerPath, stateDir := keysStartupFixture(t, tc.version)
			view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
			if err != nil || !converted || view == nil {
				t.Fatalf("plaintext %s protection: converted=%t view=%v err=%v", tc.name, converted, view != nil, err)
			}
			finalDoc, finalDigest, err := credentials.ReadRouterSnapshot(routerPath)
			if err != nil || finalDoc.Version != tc.version || finalDoc.KeyProtection == nil {
				t.Fatalf("protected %s snapshot: version=%d protected=%t err=%v", tc.name, finalDoc.Version, finalDoc.KeyProtection != nil, err)
			}
			if finalDoc.Providers[0].Auth.Key != keysSyntheticValue {
				t.Fatal("protected startup did not decrypt the credential")
			}
			raw := c5Read(t, routerPath)
			if !bytes.Contains(raw, []byte(`"key_protection"`)) || !bytes.Contains(raw, []byte(`"key_enc"`)) || bytes.Contains(raw, []byte(`"key":`)) || bytes.Contains(raw, []byte(keysSyntheticValue)) {
				t.Fatal("protected startup document is not ciphertext-only")
			}
			if _, err := os.Lstat(filepath.Join(stateDir, credentials.CredentialKeyFileName)); err != nil {
				t.Fatalf("missing credential key: %v", err)
			}
			pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(stateDir, platform.DatabaseName))
			if err != nil || pending {
				t.Fatalf("startup conversion left a pending journal: pending=%t err=%v", pending, err)
			}
			if _, err := st.ResolveAllocationRules(context.Background(), finalDigest, view.Graph().AllocationRules()); err != nil {
				t.Fatalf("startup did not activate the final disk revision: %v", err)
			}
			if backups := upgradeBackupFiles(t, stateDir); len(backups) != 0 {
				t.Fatalf("plaintext conversion created a router backup: %v", backups)
			}
		})
	}
}

// TestProtectStartupRouterKeysPreservesLoadCompatibleFallback proves the
// automatic startup conversion accepts a document the load boundary tolerates:
// a route may name a provider removed outside the Core while a later viable
// fallback remains. The crypto-only rewrite must not apply save-time reference
// validation and must preserve the route.
func TestProtectStartupRouterKeysPreservesLoadCompatibleFallback(t *testing.T) {
	cfg, templates, st, routerPath, _ := keysStartupFixture(t, credentials.RouterVersionCurrent)
	doc := keysRouterDocument(credentials.RouterVersionCurrent)
	doc.Links[0].Route = []routepolicy.Card{{Provider: "removed"}, {Provider: "a"}}
	doc.Links[0].Attempts = 2
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(routerPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.ParseRouter(raw); err == nil {
		t.Fatal("fixture must not be save-valid")
	}
	if _, err := credentials.ParseRouterForLoad(raw); err != nil {
		t.Fatalf("fixture must be load-valid: %v", err)
	}

	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
	if err != nil || !converted || view == nil {
		t.Fatalf("load-compatible startup protection: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	protected, _, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil || protected.KeyProtection == nil {
		t.Fatalf("protected load-compatible snapshot: %v", err)
	}
	if !reflect.DeepEqual(protected.Links[0].Route, doc.Links[0].Route) || protected.Providers[0].Auth.Key != keysSyntheticValue {
		t.Fatal("startup protection changed the load-compatible route or credential")
	}
	committed := c5Read(t, routerPath)
	if !bytes.Contains(committed, []byte(`"key_protection"`)) || bytes.Contains(committed, []byte(`"key":`)) || bytes.Contains(committed, []byte(keysSyntheticValue)) {
		t.Fatal("startup conversion did not produce a ciphertext-only document")
	}
}

func TestProtectStartupRouterKeysProtectedRestartOnlyConfirmsDurability(t *testing.T) {
	cfg, templates, st, routerPath, stateDir := keysStartupFixture(t, credentials.RouterVersionCurrent)
	protectKeysRouter(t, stateDir)
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	migrate := func(ctx context.Context, dir string, protect bool) error {
		calls++
		if !protect {
			t.Fatal("startup asked to unprotect")
		}
		return credentials.MigrateRouterKeys(ctx, dir, protect)
	}
	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, migrate)
	if err != nil || converted || view == nil {
		t.Fatalf("protected restart: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	if calls != 1 {
		t.Fatalf("durability confirmations = %d, want 1", calls)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("protected restart rewrote router.json: %v", err)
	}
	afterInfo, err := os.Stat(routerPath)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("protected restart replaced the router inode: %v", err)
	}
	if backups := upgradeBackupFiles(t, stateDir); len(backups) != 0 {
		t.Fatalf("protected restart created a backup: %v", backups)
	}
}

func TestProtectStartupRouterKeysInterruptedConversionRecoversOnRestart(t *testing.T) {
	cfg, templates, st, routerPath, stateDir := keysStartupFixture(t, credentials.RouterVersionCurrent)
	interrupted := func(ctx context.Context, dir string, protect bool) error {
		if err := credentials.MigrateRouterKeys(ctx, dir, protect); err != nil {
			return err
		}
		return errors.New("synthetic post-rename interruption")
	}
	if _, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, interrupted); !errors.Is(err, errStartupRouterProtection) || converted {
		t.Fatalf("interrupted conversion: converted=%t err=%v", converted, err)
	}
	committed := c5Read(t, routerPath)
	if !bytes.Contains(committed, []byte(`"key_protection"`)) || bytes.Contains(committed, []byte(keysSyntheticValue)) {
		t.Fatal("interrupted conversion did not commit only ciphertext")
	}

	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
	if err != nil || converted || view == nil {
		t.Fatalf("restart after interruption: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	if after := c5Read(t, routerPath); !bytes.Equal(committed, after) {
		t.Fatal("restart rewrote the committed protected document")
	}
	finalDoc, finalDigest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil || finalDoc.KeyProtection == nil {
		t.Fatalf("restart did not authenticate the committed document: %v", err)
	}
	if _, err := st.ResolveAllocationRules(context.Background(), finalDigest, view.Graph().AllocationRules()); err != nil {
		t.Fatalf("restart did not reconcile the committed disk revision: %v", err)
	}
	for _, name := range []string{".router-key-stage.tmp"} {
		if _, err := os.Lstat(filepath.Join(stateDir, name)); !os.IsNotExist(err) {
			t.Fatalf("restart left the reserved staging file %s", name)
		}
	}
	pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(stateDir, platform.DatabaseName))
	if err != nil || pending {
		t.Fatalf("restart left a pending journal: pending=%t err=%v", pending, err)
	}
}

func TestProtectStartupRouterKeysWithdrawsPendingBaseWithoutEpochChurn(t *testing.T) {
	cfg, templates, st, routerPath, _ := keysStartupFixture(t, credentials.RouterVersionCurrent)
	plainDoc, plainDigest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	plainRules := keysCompileRules(t, cfg, routerPath, templates, plainDoc)
	baseEpochs, err := st.ResolveAllocationRules(context.Background(), plainDigest, plainRules)
	if err != nil {
		t.Fatalf("activate plaintext base: %v", err)
	}
	candidate := strings.Repeat("b", 64)
	if candidate == plainDigest {
		t.Fatal("fixture digest collides with the candidate")
	}
	if err := st.StageAllocationRules(context.Background(), store.AllocationPublication{
		BaseDiskRevision: plainDigest, CandidateDiskRevision: candidate,
	}); err != nil {
		t.Fatalf("stage pending publication: %v", err)
	}
	pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(filepath.Dir(routerPath), platform.DatabaseName))
	if err != nil || !pending {
		t.Fatalf("fixture journal is not pending: pending=%t err=%v", pending, err)
	}

	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
	if err != nil || !converted || view == nil {
		t.Fatalf("pending-base conversion: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	finalDoc, finalDigest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil || finalDoc.KeyProtection == nil {
		t.Fatalf("pending-base final snapshot: %v", err)
	}
	epochs, err := st.ResolveAllocationRules(context.Background(), finalDigest, view.Graph().AllocationRules())
	if err != nil {
		t.Fatalf("reconcile final revision: %v", err)
	}
	if !reflect.DeepEqual(baseEpochs, epochs) {
		t.Fatalf("pending base withdrawal changed epochs: before=%v after=%v", baseEpochs, epochs)
	}
	pending, err = store.AllocationPublicationPending(context.Background(), filepath.Join(filepath.Dir(routerPath), platform.DatabaseName))
	if err != nil || pending {
		t.Fatalf("pending-base conversion left the journal pending: pending=%t err=%v", pending, err)
	}
}

func TestProtectStartupRouterKeysActivatesPendingCandidateWithoutRewrite(t *testing.T) {
	cfg, templates, st, routerPath, stateDir := keysStartupFixture(t, credentials.RouterVersionCurrent)
	plainRaw := c5Read(t, routerPath)
	plainDoc, plainDigest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	plainRules := keysCompileRules(t, cfg, routerPath, templates, plainDoc)
	baseEpochs, err := st.ResolveAllocationRules(context.Background(), plainDigest, plainRules)
	if err != nil {
		t.Fatalf("activate plaintext base: %v", err)
	}

	// Produce real protected bytes first, then restore the plaintext file. This
	// is the only way to stage an exact candidate digest: every protect run
	// uses fresh AEAD nonces.
	protectKeysRouter(t, stateDir)
	committed := c5Read(t, routerPath)
	protectedDoc, protectedDigest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil || protectedDoc.KeyProtection == nil {
		t.Fatalf("read protected candidate: %v", err)
	}
	protectedRules := keysCompileRules(t, cfg, routerPath, templates, protectedDoc)
	if err := os.WriteFile(routerPath, plainRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.StageAllocationRules(context.Background(), store.AllocationPublication{
		BaseDiskRevision: plainDigest, CandidateDiskRevision: protectedDigest, Rules: protectedRules,
	}); err != nil {
		t.Fatalf("stage candidate publication: %v", err)
	}
	// Simulate a crash after the protect rename: the candidate bytes are
	// committed, the journal is still pending, and no startup reconciliation
	// has run yet.
	if err := os.WriteFile(routerPath, committed, 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1234567890, 0)
	if err := os.Chtimes(routerPath, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(routerPath)
	if err != nil {
		t.Fatal(err)
	}

	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
	if err != nil || converted || view == nil {
		t.Fatalf("candidate recovery: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	if after := c5Read(t, routerPath); !bytes.Equal(committed, after) {
		t.Fatal("candidate recovery rewrote the committed document")
	}
	afterInfo, err := os.Stat(routerPath)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("candidate recovery replaced the committed inode: %v", err)
	}
	epochs, err := st.ResolveAllocationRules(context.Background(), protectedDigest, view.Graph().AllocationRules())
	if err != nil {
		t.Fatalf("candidate revision is not active: %v", err)
	}
	if !reflect.DeepEqual(baseEpochs, epochs) {
		t.Fatalf("candidate activation changed epochs: before=%v after=%v", baseEpochs, epochs)
	}
	pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(stateDir, platform.DatabaseName))
	if err != nil || pending {
		t.Fatalf("candidate activation left the journal pending: pending=%t err=%v", pending, err)
	}
}

func TestProtectStartupRouterKeysWrongDigestFailsBeforeWrite(t *testing.T) {
	cfg, templates, st, routerPath, stateDir := keysStartupFixture(t, credentials.RouterVersionCurrent)
	before := c5Read(t, routerPath)
	base := strings.Repeat("a", 64)
	candidate := strings.Repeat("b", 64)
	if base == digestOf(t, routerPath) || candidate == digestOf(t, routerPath) {
		t.Fatal("fixture digest collides with a pending revision")
	}
	if _, err := st.ResolveAllocationRules(context.Background(), base, nil); err != nil {
		t.Fatalf("activate base publication: %v", err)
	}
	if err := st.StageAllocationRules(context.Background(), store.AllocationPublication{
		BaseDiskRevision: base, CandidateDiskRevision: candidate,
	}); err != nil {
		t.Fatalf("stage pending publication: %v", err)
	}

	view, converted, err := protectStartupRouterKeys(context.Background(), st, cfg, routerPath, templates, nil, nil, nil)
	if !errors.Is(err, errStartupRouterAllocation) || view != nil || converted {
		t.Fatalf("wrong pending digest: converted=%t view=%v err=%v", converted, view != nil, err)
	}
	if after := c5Read(t, routerPath); !bytes.Equal(before, after) {
		t.Fatal("failed reconciliation changed router.json")
	}
	if _, err := os.Lstat(filepath.Join(stateDir, credentials.CredentialKeyFileName)); !os.IsNotExist(err) {
		t.Fatal("failed reconciliation wrote a credential key")
	}
	pending, err := store.AllocationPublicationPending(context.Background(), filepath.Join(stateDir, platform.DatabaseName))
	if err != nil || !pending {
		t.Fatalf("failed reconciliation must leave the journal pending: pending=%t err=%v", pending, err)
	}
}

func digestOf(t *testing.T, routerPath string) string {
	t.Helper()
	_, digest, err := credentials.ReadRouterSnapshot(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestUpgradeRouterNoopOnProtectedCurrentDocuments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"v6", credentials.RouterVersionCurrent},
		{"v7", credentials.RouterVersionInstances},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			routerPath := writeKeysRouter(t, dir, tc.version)
			protectKeysRouter(t, dir)
			before, err := os.ReadFile(routerPath)
			if err != nil {
				t.Fatal(err)
			}
			changed, err := upgradeRouterDocument(context.Background(), routerPath, nil, upgradeNow(), nil, func(credentials.RouterDocument) error {
				t.Fatal("protected current document reached upgrade validation")
				return nil
			})
			if err != nil || changed {
				t.Fatalf("protected %s upgrade: changed=%v err=%v", tc.name, changed, err)
			}
			after, err := os.ReadFile(routerPath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("protected %s document was rewritten: %v", tc.name, err)
			}
			if backups := upgradeBackupFiles(t, dir); len(backups) != 0 {
				t.Fatalf("protected %s created a backup: %v", tc.name, backups)
			}
			loaded, _, err := credentials.ReadRouterSnapshot(routerPath)
			if err != nil || loaded.Version != tc.version || loaded.KeyProtection == nil {
				t.Fatalf("protected %s document no longer loads: version=%d protected=%t err=%v", tc.name, loaded.Version, loaded.KeyProtection != nil, err)
			}
		})
	}
}

func TestUpgradeRouterRejectsUnreadableProtectedCurrentDocument(t *testing.T) {
	dir := t.TempDir()
	routerPath := writeKeysRouter(t, dir, credentials.RouterVersionCurrent)
	protectKeysRouter(t, dir)
	if err := os.Remove(filepath.Join(dir, credentials.CredentialKeyFileName)); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := upgradeRouterDocument(context.Background(), routerPath, nil, upgradeNow(), nil, func(credentials.RouterDocument) error {
		t.Fatal("unreadable protected document reached upgrade validation")
		return nil
	})
	if err == nil || changed {
		t.Fatalf("unreadable protected document upgrade: changed=%v err=%v", changed, err)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("unreadable protected document was rewritten: %v", err)
	}
	if backups := upgradeBackupFiles(t, dir); len(backups) != 0 {
		t.Fatalf("unreadable protected document created a backup: %v", backups)
	}
}

func TestServeResumesProtectedCurrentRouterWithoutUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"v6", credentials.RouterVersionCurrent},
		{"v7", credentials.RouterVersionInstances},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
			routerPath := writeKeysRouter(t, stateDir, tc.version)
			protectKeysRouter(t, stateDir)
			before, err := os.ReadFile(routerPath)
			if err != nil {
				t.Fatal(err)
			}

			r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error { return nil })
			if code := r.run(context.Background()); code != ExitUnavailable || !strings.Contains(stderr.String(), "sluice: the data listener could not be bound") {
				t.Fatalf("protected %s startup = %d %q", tc.name, code, stderr.String())
			}
			if strings.Contains(stderr.String(), "router configuration could not be upgraded") {
				t.Fatalf("protected %s startup was treated as an upgrade", tc.name)
			}
			if strings.Contains(stderr.String(), "provider_key_backups_present") {
				t.Fatalf("protected %s restart reported a backup conversion", tc.name)
			}
			after, err := os.ReadFile(routerPath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("protected %s startup rewrote router.json: %v", tc.name, err)
			}
			if backups := upgradeBackupFiles(t, stateDir); len(backups) != 0 {
				t.Fatalf("protected %s startup created a backup: %v", tc.name, backups)
			}
			if strings.Contains(stderr.String(), keysSyntheticValue) {
				t.Fatal("protected startup output leaked a provider key")
			}
		})
	}
}
