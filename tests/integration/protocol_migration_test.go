package integration

// Real-Core migration closure for T26. All state lives in exclusive synthetic
// temp directories; the CLI is the production entrypoint and the only durable
// writes are the private fixture files. The old-baseline check builds the
// approved tracked commit in its own temp tree and runs only offline config
// check against synthetic schema-4/v6 files.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

const (
	t26BaselineCommit = "487eafe2226db4779e19e70e81788077cad784cc"
	t26Schema3        = `schema_version = 3
[server]
data_addr = "127.0.0.1:18787"
control_addr = "127.0.0.1:18788"
[endpoints.build]
model = "deepseek-v4.1-flash"
path_prefix = "/build"
body = {reasoning_effort = "low"}
`
	t26Accounts = `{"version":1,"accounts":[{"id":"go-a","provider":"opencode-go","type":"env","env":"T26_A"},{"id":"go-b","provider":"commandcode","type":"env","env":"T26_B"}],"retired":["old"]}`
)

type t26FileState struct {
	info os.FileInfo
	raw  []byte
}

func t26Snapshot(t *testing.T, path string) (t26FileState, bool) {
	t.Helper()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return t26FileState{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return t26FileState{info: info, raw: raw}, true
}

func t26AssertFile(t *testing.T, path string, before t26FileState) {
	t.Helper()
	after, ok := t26Snapshot(t, path)
	if !ok || !os.SameFile(before.info, after.info) ||
		before.info.Mode() != after.info.Mode() || !before.info.ModTime().Equal(after.info.ModTime()) ||
		!bytes.Equal(before.raw, after.raw) {
		t.Fatalf("%s changed", filepath.Base(path))
	}
}

func t26DatabaseSnapshot(t *testing.T, state string) map[string]t26FileState {
	t.Helper()
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]t26FileState{}
	for _, entry := range entries {
		name := entry.Name()
		if name != platform.DatabaseName && !strings.HasPrefix(name, platform.DatabaseName+"-") {
			continue
		}
		if snapshot, ok := t26Snapshot(t, filepath.Join(state, name)); ok {
			out[name] = snapshot
		}
	}
	return out
}

func t26AssertDatabase(t *testing.T, before map[string]t26FileState, state string) {
	t.Helper()
	after := t26DatabaseSnapshot(t, state)
	if len(after) != len(before) {
		t.Fatalf("database sidecar set changed: before=%v after=%v", t26Names(before), t26Names(after))
	}
	for name, snapshot := range before {
		got, ok := after[name]
		if !ok {
			t.Fatalf("database file %s disappeared", name)
		}
		if !os.SameFile(snapshot.info, got.info) || !snapshot.info.ModTime().Equal(got.info.ModTime()) ||
			snapshot.info.Mode() != got.info.Mode() || !bytes.Equal(snapshot.raw, got.raw) {
			t.Fatalf("database file %s changed", name)
		}
	}
}

func t26Names(states map[string]t26FileState) []string {
	out := make([]string, 0, len(states))
	for name := range states {
		out = append(out, name)
	}
	return out
}

type t26MigrationState struct {
	root     string
	config   string
	state    string
	accounts string
	router   string
	report   string
	db       *store.Store
	dbPath   string
}

func newT26MigrationFixture(t *testing.T) *t26MigrationState {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	state := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	f := &t26MigrationState{
		root: root, config: filepath.Join(root, "config.toml"), state: state,
		accounts: filepath.Join(state, "accounts.json"),
		router:   filepath.Join(state, "router.json"),
		report:   filepath.Join(state, "router-v5-conversion.json"),
		dbPath:   filepath.Join(state, platform.DatabaseName),
	}
	if err := os.WriteFile(f.config, []byte(t26Schema3), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.accounts, []byte(t26Accounts), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
		EndpointID: "build", ProviderID: "go-b", Generation: 7, SelectedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	// Keep the writable WAL pool alive so the latest committed selection is
	// genuinely a WAL fact while the CLI reads its private snapshot.
	f.db = st
	t.Cleanup(func() { _ = f.db.Close() })
	return f
}

func (f *t26MigrationState) runMigrate(t *testing.T) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
	defer cancel()
	var out, stderr bytes.Buffer
	code := runInPrivacyContainer(ctx, []string{"--config", f.config, "--state-dir", f.state, "migrate"}, &out, &stderr, f.root)
	return code, out.String(), stderr.String()
}

func (f *t26MigrationState) sourceSnapshot(t *testing.T) (configState, accountsState t26FileState, dbState map[string]t26FileState) {
	t.Helper()
	configState, _ = t26Snapshot(t, f.config)
	accountsState, _ = t26Snapshot(t, f.accounts)
	dbState = t26DatabaseSnapshot(t, f.state)
	return
}

func (f *t26MigrationState) assertSources(t *testing.T, _ t26FileState, accountsState t26FileState, dbState map[string]t26FileState) {
	t.Helper()
	// The config TOML is the migration's intentionally replaced final step;
	// the source database, accounts document and its sidecar set are not.
	t26AssertFile(t, f.accounts, accountsState)
	t26AssertDatabase(t, dbState, f.state)
}

func t26BackupNames(t *testing.T, router string) []string {
	t.Helper()
	matches, err := filepath.Glob(router + ".*.bak")
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

func t26RouterBackupName(router string, version int, raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s.v%d-%s.bak", router, version, hex.EncodeToString(sum[:])[:12])
}

func t26AssertMode(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("%s mode=%o want 0600", filepath.Base(path), info.Mode().Perm())
	}
}

func t26AssertPrivate(t *testing.T, path string, want []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("%s mode=%o want 0600", filepath.Base(path), info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, want) {
		t.Fatalf("%s contents changed", filepath.Base(path))
	}
}

// t26LegacyRouter reconstructs the exact version-1 input the real migration
// creates from schema 3 and accounts. It is fixture setup, not an oracle for
// the migration output; the test separately asserts the visible v6 facts.
func t26LegacyRouter(t *testing.T, f *t26MigrationState) credentials.RouterDocument {
	t.Helper()
	raw, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSchema3(raw)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := credentials.ReadAccounts(f.accounts)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]catalog.Template{}
	for _, template := range templates {
		byID[template.ID] = template
	}
	doc := credentials.RouterDocument{
		Version: 1,
		Models: []credentials.RouterModel{{
			ID: catalog.PublicModel, Name: "DeepSeek V4.1 Flash", ContextLimit: 1_000_000, OutputLimit: 384_000,
		}},
		Providers: []credentials.RouterProvider{},
		Links:     []credentials.RouterLink{},
		Retired:   credentials.RouterRetired{Providers: append([]string{}, accounts.Retired...)},
	}
	providerIDs := []string{}
	for _, account := range accounts.Accounts {
		template := byID[account.Provider]
		preset := template.ID
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID: account.ID, Name: template.Name, Preset: &preset, Auth: credentials.RouterAuth{Type: account.Auth.Type, Key: account.Auth.Key, Ref: account.Auth.Ref, Env: account.Auth.Env},
			Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: template.WireModel}},
		})
		providerIDs = append(providerIDs, account.ID)
	}
	for _, endpoint := range cfg.Graph.Endpoints() {
		doc.Links = append(doc.Links, credentials.RouterLink{
			ID: endpoint.ID, Models: []string{catalog.PublicModel}, Model: catalog.PublicModel,
			Providers: append([]string{}, providerIDs...), Body: endpoint.Body,
		})
	}
	return doc
}

func t26WriteRouter(t *testing.T, path string, doc credentials.RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.ParseRouterForLoad(raw); err != nil {
		t.Fatalf("fixture router: %v", err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func t26ReadRouter(t *testing.T, path string) (credentials.RouterDocument, []byte) {
	t.Helper()
	// Startup may have sealed this document, so read through the same
	// state-directory-aware path as Core; ParseRouterForLoad cannot resolve the
	// protection marker.
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return doc, raw
}

// t26PlaintextRouter drops protection metadata so a path-aware read can be
// compared with the plaintext fixture shape. The decrypted Key stays in place.
func t26PlaintextRouter(doc credentials.RouterDocument) credentials.RouterDocument {
	doc.KeyProtection = nil
	doc.Providers = append([]credentials.RouterProvider(nil), doc.Providers...)
	for i := range doc.Providers {
		doc.Providers[i].Auth.KeyEnc = ""
	}
	return doc
}

func t26ReadReport(t *testing.T, path string) (credentials.ConversionReport, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report credentials.ConversionReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("report: %v", err)
	}
	return report, raw
}

func t26WritePrivate(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProtocolCoreMigration(t *testing.T) {
	t.Run("old_writer_empty_providers_conflict", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		status, beforeRaw := f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config GET status=%d body=%s", status, beforeRaw)
		}
		var before control.ConfigDocument
		if err := json.Unmarshal(beforeRaw, &before); err != nil {
			t.Fatal(err)
		}
		status, raw := f.Control(t, "PUT", "/api/v3/config", []byte(`{"models":[],"providers":[],"links":[]}`))
		if status != http.StatusConflict || !bytes.Contains(raw, []byte("config_upgrade_required")) {
			t.Fatalf("old writer status=%d body=%s", status, raw)
		}
		status, afterRaw := f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config re-read status=%d body=%s", status, afterRaw)
		}
		var after control.ConfigDocument
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			t.Fatal(err)
		}
		if after.Revision != before.Revision || !bytes.Equal(afterRaw, beforeRaw) {
			t.Fatalf("old writer changed configuration: %q -> %q", before.Revision, after.Revision)
		}
	})

	t.Run("schema3_absent_router_uses_wal_selection", func(t *testing.T) {
		f := newT26MigrationFixture(t)
		configState, accountsState, dbState := f.sourceSnapshot(t)
		if _, ok := dbState[platform.DatabaseName+"-wal"]; !ok {
			t.Fatalf("fixture did not leave the latest selection in WAL: %v", t26Names(dbState))
		}
		code, out, stderr := f.runMigrate(t)
		if code != 0 {
			t.Fatalf("migrate exit=%d out=%s stderr=%s", code, out, stderr)
		}
		f.assertSources(t, configState, accountsState, dbState)
		t26AssertPrivate(t, f.config+".schema3.bak", []byte(t26Schema3))
		t26AssertPrivate(t, f.accounts+".v1.bak", []byte(t26Accounts))
		t26AssertMode(t, f.report)

		loaded, err := config.ParseLoaded(mustReadFile(t, f.config))
		if err != nil || loaded.SchemaVersion != 4 {
			t.Fatalf("schema4 config: %v %+v", err, loaded.SchemaVersion)
		}
		router, _ := t26ReadRouter(t, f.router)
		if router.Version != credentials.RouterVersionCurrent || len(router.Providers) != 2 ||
			router.Providers[0].ID != "go-a" || router.Providers[1].ID != "go-b" {
			t.Fatalf("provider order/version: %+v", router)
		}
		for _, provider := range router.Providers {
			if provider.Protocol != protocol.OpenAIChat {
				t.Fatalf("migrated protocol: %+v", provider)
			}
		}
		if len(router.Links) != 1 || router.Links[0].ID != "build" || router.Links[0].Model != catalog.PublicModel ||
			router.Links[0].Attempts != 1 || len(router.Links[0].Route) != 1 ||
			router.Links[0].Route[0].Provider != "go-b" {
			t.Fatalf("selection/model/attempts lost: %+v", router.Links)
		}
		if len(t26BackupNames(t, f.router)) != 0 {
			t.Fatal("absent router produced a legacy router backup")
		}
		report, _ := t26ReadReport(t, f.report)
		if report.FromVersion != 1 || report.Routes["build"].Attempts != 1 ||
			len(report.Routes["build"].Route) != 1 || report.Routes["build"].Route[0].Provider != "go-b" {
			t.Fatalf("from-1 report: %+v", report)
		}

		// A second real invocation observes schema 4 and rewrites nothing.
		configState, _ = t26Snapshot(t, f.config)
		routerState, _ := t26Snapshot(t, f.router)
		reportState, _ := t26Snapshot(t, f.report)
		code, out, stderr = f.runMigrate(t)
		if code != 0 || !strings.Contains(out, "configuration already migrated") {
			t.Fatalf("idempotent migrate exit=%d out=%s stderr=%s", code, out, stderr)
		}
		t26AssertFile(t, f.config, configState)
		t26AssertFile(t, f.router, routerState)
		t26AssertFile(t, f.report, reportState)
	})

	t.Run("schema3_exact_c1_backup_and_c6_resume", func(t *testing.T) {
		f := newT26MigrationFixture(t)
		configState, accountsState, dbState := f.sourceSnapshot(t)
		legacy := t26LegacyRouter(t, f)
		legacyRaw := t26WriteRouter(t, f.router, legacy)
		code, out, stderr := f.runMigrate(t)
		if code != 0 {
			t.Fatalf("migrate exit=%d out=%s stderr=%s", code, out, stderr)
		}
		f.assertSources(t, configState, accountsState, dbState)
		t26AssertPrivate(t, t26RouterBackupName(f.router, 1, legacyRaw), legacyRaw)
		report, reportRaw := t26ReadReport(t, f.report)
		if report.FromVersion != 1 {
			t.Fatalf("report from_version=%d", report.FromVersion)
		}
		t26AssertMode(t, f.report)
		router, routerRaw := t26ReadRouter(t, f.router)
		if router.Version != credentials.RouterVersionCurrent || router.Links[0].Route[0].Provider != "go-b" {
			t.Fatalf("C1->C6 candidate: %+v", router)
		}

		// Rewind only the final TOML to the strict schema-3 source. The v6
		// router, backups and report are now an interrupted migration that must
		// resume without rewriting router or report bytes/timestamps.
		t26WritePrivate(t, f.config, configState.raw)
		routerState, _ := t26Snapshot(t, f.router)
		reportState, _ := t26Snapshot(t, f.report)
		legacyStateAfter, _ := t26Snapshot(t, t26RouterBackupName(f.router, 1, legacyRaw))
		if !bytes.Equal(routerRaw, routerState.raw) {
			t.Fatal("router fixture mismatch")
		}
		code, out, stderr = f.runMigrate(t)
		if code != 0 {
			t.Fatalf("resume exit=%d out=%s stderr=%s", code, out, stderr)
		}
		t26AssertFile(t, f.router, routerState)
		t26AssertFile(t, f.report, reportState)
		t26AssertFile(t, t26RouterBackupName(f.router, 1, legacyRaw), legacyStateAfter)
		loaded, err := config.ParseLoaded(mustReadFile(t, f.config))
		if err != nil || loaded.SchemaVersion != 4 {
			t.Fatalf("resume did not finish schema4: %v %+v", err, loaded.SchemaVersion)
		}
		if !bytes.Equal(reportRaw, mustReadFile(t, f.report)) {
			t.Fatal("resume rewrote the conversion report")
		}
	})

	t.Run("schema3_c6_report_conflict_preserves_schema3", func(t *testing.T) {
		f := newT26MigrationFixture(t)
		configState, accountsState, dbState := f.sourceSnapshot(t)
		code, out, stderr := f.runMigrate(t)
		if code != 0 {
			t.Fatalf("seed migrate exit=%d out=%s stderr=%s", code, out, stderr)
		}
		t26WritePrivate(t, f.config, configState.raw)
		interruptedConfig, _ := t26Snapshot(t, f.config)
		routerState, _ := t26Snapshot(t, f.router)
		backups := t26BackupNames(t, f.router)
		t26WritePrivate(t, f.report, []byte(`{"from_version":1,"converted_at":"2026-01-01T00:00:00Z","dropped_members":{},"unused_failover":{},"merged_schedules":{},"routes":{}}`))
		code, out, stderr = f.runMigrate(t)
		if code == 0 {
			t.Fatalf("conflicting report was accepted: out=%s", out)
		}
		if !strings.Contains(stderr, "report") {
			t.Fatalf("report conflict diagnostic: %s", stderr)
		}
		t26AssertFile(t, f.config, interruptedConfig)
		t26AssertFile(t, f.router, routerState)
		if got := t26BackupNames(t, f.router); !reflect.DeepEqual(got, backups) {
			t.Fatalf("report conflict changed backups: before=%v after=%v", backups, got)
		}
		f.assertSources(t, configState, accountsState, dbState)
	})

	t.Run("schema3_state_lock_stops_before_writes", func(t *testing.T) {
		f := newT26MigrationFixture(t)
		configState, accountsState, dbState := f.sourceSnapshot(t)
		release, err := platform.AcquireLock(f.state)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = release() }()
		code, out, stderr := f.runMigrate(t)
		if code == 0 || !strings.Contains(stderr, "stop Core before running sluice migrate") {
			t.Fatalf("locked migrate exit=%d out=%s stderr=%s", code, out, stderr)
		}
		t26AssertFile(t, f.config, configState)
		f.assertSources(t, configState, accountsState, dbState)
		for _, path := range []string{f.router, f.report, f.config + ".schema3.bak", f.accounts + ".v1.bak"} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("locked migration wrote %s", filepath.Base(path))
			}
		}
	})

	t.Run("startup_v1_through_v4_converts_once", func(t *testing.T) {
		for version := 1; version <= 4; version++ {
			version := version
			t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
				f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
				f.Stop()
				legacy := t26StartupLegacy(t, f, version)
				legacyRaw := t26WriteRouter(t, f.routerPath(), legacy)
				t26SeedSelection(t, f)
				t26RemoveUpgradeEvidence(t, f.routerPath(), filepath.Join(f.StateDir, "router-v5-conversion.json"))
				f.Restart(t)

				router, routerRaw := t26ReadRouter(t, f.routerPath())
				if router.KeyProtection == nil || !bytes.Contains(routerRaw, []byte(`"key_protection"`)) {
					t.Fatal("startup upgrade did not protect the router document")
				}
				if router.Version != credentials.RouterVersionCurrent || len(router.Providers) != 2 ||
					router.Providers[0].ID != "target" || router.Providers[1].ID != "backup" {
					t.Fatalf("startup upgrade providers: %+v", router)
				}
				for _, provider := range router.Providers {
					if provider.Protocol != protocol.OpenAIChat {
						t.Fatalf("startup upgrade protocol: %+v", provider)
					}
				}
				wantAttempts, wantRoute := 2, []string{"backup", "target"}
				if version <= 2 {
					wantAttempts, wantRoute = 1, []string{"backup"}
				}
				if len(router.Links) != 1 || router.Links[0].Model != protocolPublicModel || router.Links[0].Attempts != wantAttempts ||
					len(router.Links[0].Route) != len(wantRoute) {
					t.Fatalf("startup upgrade route/model/attempts: %+v", router.Links)
				}
				for i, provider := range wantRoute {
					if router.Links[0].Route[i].Provider != provider {
						t.Fatalf("startup upgrade route[%d]: %+v", i, router.Links[0].Route)
					}
				}
				t26AssertPrivate(t, t26RouterBackupName(f.routerPath(), version, legacyRaw), legacyRaw)
				reportPath := filepath.Join(f.StateDir, "router-v5-conversion.json")
				report, _ := t26ReadReport(t, reportPath)
				if report.FromVersion != version || report.Routes["build"].Attempts != wantAttempts {
					t.Fatalf("startup report v%d: %+v", version, report)
				}
				t26AssertMode(t, reportPath)
			})
		}
	})

	t.Run("startup_v5_preserves_fields_and_v6_idempotent", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Stop()
		ttl := 900
		v5 := t26V5Document(t, f, func(doc *credentials.RouterDocument) {
			doc.Providers[0].CacheTTLSeconds = &ttl
			doc.Links[0].Attempts = 2
		})
		expected := t26V6Expected(t, v5)
		v5Raw := t26WriteRouter(t, f.routerPath(), v5)
		t26RemoveUpgradeEvidence(t, f.routerPath(), filepath.Join(f.StateDir, "router-v5-conversion.json"))
		f.Restart(t)

		router, routerRaw := t26ReadRouter(t, f.routerPath())
		if router.KeyProtection == nil || !bytes.Contains(routerRaw, []byte(`"key_protection"`)) {
			t.Fatal("v5->v6 startup did not protect the router document")
		}
		if plain := t26PlaintextRouter(router); !reflect.DeepEqual(plain, expected) {
			t.Fatalf("v5->v6 lost fields:\n got=%+v\nwant=%+v", plain, expected)
		}
		backup := t26RouterBackupName(f.routerPath(), 5, v5Raw)
		t26AssertPrivate(t, backup, v5Raw)
		if _, err := os.Lstat(filepath.Join(f.StateDir, "router-v5-conversion.json")); !os.IsNotExist(err) {
			t.Fatal("v5 upgrade manufactured a legacy conversion report")
		}
		routerState, _ := t26Snapshot(t, f.routerPath())
		reportCount := len(t26BackupNames(t, f.routerPath()))

		f.Restart(t)
		t26AssertFile(t, f.routerPath(), routerState)
		if raw := mustReadFile(t, f.routerPath()); !bytes.Equal(raw, routerRaw) {
			t.Fatal("v6 restart rewrote router bytes")
		}
		if got := len(t26BackupNames(t, f.routerPath())); got != reportCount {
			t.Fatalf("v6 restart created a backup: %d -> %d", reportCount, got)
		}
		if _, err := os.Lstat(filepath.Join(f.StateDir, "router-v5-conversion.json")); !os.IsNotExist(err) {
			t.Fatal("v6 restart created a legacy conversion report")
		}
	})

	t.Run("v6_restart_is_idempotent", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Stop()
		before, _ := t26Snapshot(t, f.routerPath())
		f.Restart(t)
		t26AssertFile(t, f.routerPath(), before)
		if backups := t26BackupNames(t, f.routerPath()); len(backups) != 0 {
			t.Fatalf("legal v6 restart created backups: %v", backups)
		}
		if _, err := os.Lstat(filepath.Join(f.StateDir, "router-v5-conversion.json")); !os.IsNotExist(err) {
			t.Fatal("legal v6 restart created a legacy report")
		}
	})

	t.Run("corrupt_v6_does_not_fall_back_to_backup", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Stop()
		raw := mustReadFile(t, f.routerPath())
		backups := t26BackupNames(t, f.routerPath())
		corrupt := bytes.Replace(raw, []byte(`"version":6`), []byte(`"version":8`), 1)
		if bytes.Equal(corrupt, raw) {
			t.Fatal("corrupt fixture did not change the router")
		}
		t26WritePrivate(t, f.routerPath(), corrupt)
		routerState, _ := t26Snapshot(t, f.routerPath())
		ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
		defer cancel()
		var out, stderr bytes.Buffer
		code := runInPrivacyContainer(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "serve"}, &out, &stderr, f.root)
		if code == 0 {
			t.Fatalf("corrupt v6 started serve: out=%s", out.String())
		}
		t26AssertFile(t, f.routerPath(), routerState)
		if got := t26BackupNames(t, f.routerPath()); !reflect.DeepEqual(got, backups) {
			t.Fatalf("corrupt v6 created/replaced backups: before=%v after=%v", backups, got)
		}
	})
}

func t26StartupLegacy(t *testing.T, f *protocolCoreFixture, version int) credentials.RouterDocument {
	t.Helper()
	var doc credentials.RouterDocument
	blob, err := json.Marshal(f.doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(blob, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Version = version
	for i := range doc.Providers {
		doc.Providers[i].Protocol = ""
	}
	groups := []targetgroup.Group{}
	doc.TargetGroups = &groups
	if version == 1 {
		doc.TargetGroups = nil
	}
	for i := range doc.Links {
		doc.Links[i].Route = nil
		doc.Links[i].Attempts = 0
		if version <= 2 {
			doc.Links[i].Failover = nil
			doc.Links[i].Providers = []string{"target", "backup"}
		} else {
			doc.Links[i].Failover = &credentials.RouterFailover{Enabled: true, Providers: []string{"target", "backup"}}
			doc.Links[i].Providers = nil
		}
	}
	return doc
}

func t26V5Document(t *testing.T, f *protocolCoreFixture, mutate func(*credentials.RouterDocument)) credentials.RouterDocument {
	t.Helper()
	var doc credentials.RouterDocument
	blob, err := json.Marshal(f.doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(blob, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Version = 5
	for i := range doc.Providers {
		doc.Providers[i].Protocol = ""
	}
	mutate(&doc)
	return doc
}

func t26V6Expected(t *testing.T, v5 credentials.RouterDocument) credentials.RouterDocument {
	t.Helper()
	expected := v5
	expected.Version = credentials.RouterVersionCurrent
	for i := range expected.Providers {
		expected.Providers[i].Protocol = protocol.OpenAIChat
	}
	return expected
}

func t26SeedSelection(t *testing.T, f *protocolCoreFixture) {
	t.Helper()
	st, err := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
		EndpointID: "build", ProviderID: "backup", Generation: 3, SelectedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
}

func t26RemoveUpgradeEvidence(t *testing.T, router, report string) {
	t.Helper()
	matches, err := filepath.Glob(router + ".*.bak")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range matches {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(report); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func (f *protocolCoreFixture) routerPath() string {
	return filepath.Join(f.StateDir, "router.json")
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestProtocolOldCoreRejectsV6 builds only the approved baseline commit from
// its own git objects and runs the offline config check against a synthetic
// schema-4/v6 state. It never serves, migrates, opens user state or reuses a
// sibling binary.
func TestProtocolOldCoreRejectsV6(t *testing.T) {
	root := t26RepoRoot(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("NOT_RUN: git unavailable: %v", err)
	}
	object := exec.Command("git", "-C", root, "cat-file", "-t", t26BaselineCommit)
	if out, err := object.Output(); err != nil || strings.TrimSpace(string(out)) != "commit" {
		t.Skipf("NOT_RUN: approved baseline %s is unavailable: %v", t26BaselineCommit, err)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("NOT_RUN: Go toolchain unavailable: %v", err)
	}
	source := filepath.Join(t.TempDir(), "baseline-source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	archive := exec.Command("git", "-C", root, "archive", "--format=tar", t26BaselineCommit)
	payload, err := archive.Output()
	if err != nil {
		t.Fatalf("baseline archive: %v", err)
	}
	tar := exec.Command("tar", "-x", "-C", source)
	tar.Stdin = bytes.NewReader(payload)
	if out, err := tar.CombinedOutput(); err != nil {
		t.Fatalf("baseline extract: %v %s", err, out)
	}
	binary := filepath.Join(t.TempDir(), "router-baseline")
	build := exec.Command("go", "build", "-trimpath", "-o", binary, "./cmd/router")
	build.Dir = source
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("baseline build: %v\n%s", err, out)
	}
	binRaw := mustReadFile(t, binary)
	sum := sha256.Sum256(binRaw)
	t.Logf("baseline source=%s binary_sha256=%s", t26BaselineCommit, hex.EncodeToString(sum[:]))

	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(fixture, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	state := filepath.Join(fixture, "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(fixture, "config.toml")
	routerPath := filepath.Join(state, "router.json")
	accountsPath := filepath.Join(state, "accounts.json")
	t26WritePrivate(t, configPath, []byte(`schema_version = 4
[server]
data_addr = "127.0.0.1:28787"
control_addr = "127.0.0.1:28788"
`))
	t26WritePrivate(t, routerPath, mustJSON(t, credentials.EmptyRouter()))
	t26WritePrivate(t, accountsPath, []byte(`{"version":1,"accounts":[],"retired":[]}`))
	st, err := store.Open(filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	configState, _ := t26Snapshot(t, configPath)
	routerState, _ := t26Snapshot(t, routerPath)
	accountsState, _ := t26Snapshot(t, accountsPath)
	dbState := t26DatabaseSnapshot(t, state)
	directoryBefore, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(binary, "--config", configPath, "--state-dir", state, "config", "check")
	cmd.Env = append(os.Environ(), "HOME="+fixture, "USERPROFILE="+fixture,
		"XDG_DATA_HOME="+filepath.Join(fixture, "data-home"),
		"XDG_CONFIG_HOME="+filepath.Join(fixture, "config-home"),
		"XDG_STATE_HOME="+filepath.Join(fixture, "state-home"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("baseline accepted v6: stdout=%s", stdout.String())
	}
	exit := cmd.ProcessState.ExitCode()
	if exit != 2 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), "router configuration invalid") ||
		!strings.Contains(stderr.String(), "unsupported version") {
		t.Fatalf("baseline v6 rejection: exit=%d stdout=%s stderr=%s", exit, stdout.String(), stderr.String())
	}
	t26AssertFile(t, configPath, configState)
	t26AssertFile(t, routerPath, routerState)
	t26AssertFile(t, accountsPath, accountsState)
	t26AssertDatabase(t, dbState, state)
	directoryAfter, err := os.ReadDir(state)
	if err != nil || len(directoryAfter) != len(directoryBefore) {
		t.Fatalf("baseline changed state directory entries: %v %d -> %d", err, len(directoryBefore), len(directoryAfter))
	}
	for i := range directoryBefore {
		if directoryBefore[i].Name() != directoryAfter[i].Name() {
			t.Fatalf("baseline changed state directory: %s -> %s", directoryBefore[i].Name(), directoryAfter[i].Name())
		}
	}
}

func t26RepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("repository root not found")
		}
		dir = parent
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
