package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

// t09Catalog is a synthetic key-free template set. The migration only uses the
// preset ID, display name and wire model; the base URL still has to compile.
func t09Catalog() []catalog.Template {
	return []catalog.Template{
		{ID: "opencode-go", Name: "Alpha", BaseURL: "https://a.example.invalid/v1", WireModel: "fake/a"},
		{ID: "commandcode", Name: "Beta", BaseURL: "https://b.example.invalid/v1", WireModel: "fake/b"},
	}
}

// t09Files builds the legacy schema-3/config + accounts input with no router.
func t09Files(t *testing.T) (path, state string) {
	t.Helper()
	path, state = c1Files(t, c1Document)
	if err := os.Remove(filepath.Join(state, "router.json")); err != nil {
		t.Fatal(err)
	}
	for p, raw := range map[string]string{path: c1Legacy, filepath.Join(state, "accounts.json"): c1LegacyAccounts} {
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path, state
}

func t09Run(t *testing.T, deps cliDeps, path, state string) (int, string, string) {
	t.Helper()
	if deps.loadCatalog == nil {
		deps.loadCatalog = func() ([]catalog.Template, error) { return t09Catalog(), nil }
	}
	return runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "migrate")
}

func t09LegacyRouter(t *testing.T, path, state string) credentials.RouterDocument {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSchema3(raw)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := credentials.ReadAccounts(filepath.Join(state, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	return migrationLegacyRouter(cfg, accounts, t09Catalog())
}

func t09Convert(t *testing.T, legacy credentials.RouterDocument, current map[string]string) (credentials.RouterDocument, credentials.ConversionReport) {
	t.Helper()
	v5, report, err := credentials.ConvertRouterToV5(legacy, current, time.Unix(1_700_000_000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	v6, err := credentials.ConvertRouterToV6(v5)
	if err != nil {
		t.Fatal(err)
	}
	return v6, report
}

func t09SeedSelection(t *testing.T, state, provider string) {
	t.Helper()
	st, err := store.Open(filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
		EndpointID: "build", ProviderID: provider, Generation: 3, SelectedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
}

func t09NoLegacyRouterBackups(t *testing.T, routerPath string) {
	t.Helper()
	matches, err := filepath.Glob(routerPath + ".v1-*.bak")
	if err != nil || len(matches) != 0 {
		t.Fatalf("unexpected legacy router backup: %v %v", matches, err)
	}
}

func migrationReportsEqual(a, b credentials.ConversionReport) bool {
	return a.FromVersion == b.FromVersion &&
		reflect.DeepEqual(a.DroppedMembers, b.DroppedMembers) &&
		reflect.DeepEqual(a.UnusedFailover, b.UnusedFailover) &&
		reflect.DeepEqual(a.MergedSchedules, b.MergedSchedules) &&
		reflect.DeepEqual(a.Routes, b.Routes)
}

func TestRouterV6NewWriters(t *testing.T) {
	t.Run("init writes only a strict empty v6 router", func(t *testing.T) {
		path, state := c1Files(t, c1Document)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(state, "router.json")); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init")
		if code != ExitSuccess {
			t.Fatalf("init: %d %s", code, stderr)
		}
		routerPath := filepath.Join(state, "router.json")
		raw, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"version":6`) || !strings.Contains(string(raw), `"providers":[]`) {
			t.Fatalf("init router is not strict empty v6: %s", raw)
		}
		doc, err := credentials.ParseRouter(raw)
		if err != nil {
			t.Fatalf("init router rejected: %v", err)
		}
		if doc.Version != credentials.RouterVersionCurrent || doc.Providers == nil || len(doc.Providers) != 0 {
			t.Fatalf("init document: version=%d providers=%#v", doc.Version, doc.Providers)
		}
		cfg, err := loadRoutingConfig(path)
		if err != nil || cfg.SchemaVersion != 4 {
			t.Fatalf("init config: schema=%d err=%v", cfg.SchemaVersion, err)
		}
	})

	t.Run("legacy C1 converts to committed C6 with selected provider", func(t *testing.T) {
		path, state := t09Files(t)
		t09SeedSelection(t, state, "go-b")

		legacy := t09LegacyRouter(t, path, state)
		if legacy.Version != 1 {
			t.Fatalf("legacy candidate version = %d", legacy.Version)
		}
		if len(legacy.Providers) != 2 || legacy.Providers[0].Protocol != "" || legacy.Providers[1].Protocol != "" {
			t.Fatalf("legacy providers gained protocol: %+v", legacy.Providers)
		}
		if len(legacy.Links) != 1 || !slices.Equal(legacy.Links[0].Providers, []string{"go-a", "go-b"}) {
			t.Fatalf("legacy link semantics: %+v", legacy.Links)
		}
		rawLegacy, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := credentials.ParseRouter(rawLegacy); err != nil {
			t.Fatalf("legacy C1 rejected: %v", err)
		}

		var written credentials.RouterDocument
		deps := cliDeps{
			migrationRouterWrite: func(ctx context.Context, p string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				written = doc
				return credentials.WriteRouterContext(ctx, p, doc)
			},
		}
		if code, _, stderr := t09Run(t, deps, path, state); code != ExitSuccess {
			t.Fatalf("migrate: %d %s", code, stderr)
		}
		expected, report := t09Convert(t, legacy, map[string]string{"build": "go-b"})
		if !migrationRoutersEqual(written, expected) {
			t.Fatalf("committed document differs from C1->5->6\n got: %+v\nwant: %+v", written, expected)
		}
		if written.Version != credentials.RouterVersionCurrent {
			t.Fatalf("committed version = %d", written.Version)
		}
		for i := range written.Providers {
			if written.Providers[i].Protocol != protocol.OpenAIChat {
				t.Fatalf("provider %d protocol = %q", i, written.Providers[i].Protocol)
			}
		}
		if len(written.Links) != 1 || written.Links[0].Attempts != 1 ||
			len(written.Links[0].Route) != 1 || written.Links[0].Route[0].Provider != "go-b" {
			t.Fatalf("selected route: %+v", written.Links)
		}
		gotReport, _, ok, err := credentials.ReadConversionReport(state)
		if err != nil || !ok {
			t.Fatalf("report: ok=%v err=%v", ok, err)
		}
		if !migrationReportsEqual(gotReport, report) {
			t.Fatalf("report does not explain the committed conversion: %+v", gotReport)
		}
		if _, err := loadRoutingConfig(path); err != nil {
			t.Fatalf("schema 4 config invalid: %v", err)
		}
		t09NoLegacyRouterBackups(t, filepath.Join(state, "router.json"))
	})

	t.Run("empty provider library stays an explicit v6 array", func(t *testing.T) {
		path, state := t09Files(t)
		if err := os.Remove(filepath.Join(state, "accounts.json")); err != nil {
			t.Fatal(err)
		}
		var written credentials.RouterDocument
		deps := cliDeps{
			migrationRouterWrite: func(ctx context.Context, p string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				written = doc
				return credentials.WriteRouterContext(ctx, p, doc)
			},
		}
		if code, _, stderr := t09Run(t, deps, path, state); code != ExitSuccess {
			t.Fatalf("empty migrate: %d %s", code, stderr)
		}
		if written.Providers == nil || len(written.Providers) != 0 {
			t.Fatalf("empty provider library became %#v", written.Providers)
		}
		raw, err := platform.ReadPrivateFile(filepath.Join(state, "router.json"), maxConfigReadBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"providers":[]`) {
			t.Fatalf("empty provider library is not an array: %s", raw)
		}
	})

	t.Run("invalid current is filtered without a pin", func(t *testing.T) {
		path, state := t09Files(t)
		legacy := t09LegacyRouter(t, path, state)
		t09SeedSelection(t, state, "not-a-provider")

		var written credentials.RouterDocument
		deps := cliDeps{
			migrationRouterWrite: func(ctx context.Context, p string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				written = doc
				return credentials.WriteRouterContext(ctx, p, doc)
			},
		}
		if code, _, stderr := t09Run(t, deps, path, state); code != ExitSuccess {
			t.Fatalf("migrate: %d %s", code, stderr)
		}
		if len(written.Links) != 1 || written.Links[0].Attempts != 1 || len(written.Links[0].Route) != 0 {
			t.Fatalf("invalid selection became a route: %+v", written.Links)
		}
		expected, _ := t09Convert(t, legacy, nil)
		if !migrationRoutersEqual(written, expected) {
			t.Fatal("invalid selection changed more than the route")
		}
	})

	t.Run("selection read failure refuses before backups", func(t *testing.T) {
		path, state := t09Files(t)
		if err := os.WriteFile(filepath.Join(state, platform.DatabaseName), []byte(strings.Repeat("x", 512)), 0o600); err != nil {
			t.Fatal(err)
		}
		deps := cliDeps{
			migrationBackupSync: func(string) error { t.Fatal("selection failure reached backups"); return nil },
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("selection failure reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
			migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
				t.Fatal("selection failure reached config writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		if code, out, stderr := t09Run(t, deps, path, state); code == ExitSuccess || strings.Contains(out+stderr, "x") {
			t.Fatalf("corrupt selection accepted: %d %q %q", code, out, stderr)
		}
		for _, p := range []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("selection failure wrote %s", filepath.Base(p))
			}
		}
		if got, _ := os.ReadFile(path); string(got) != c1Legacy {
			t.Fatal("selection failure changed schema 3 config")
		}
	})

	t.Run("compile validation runs before any backup", func(t *testing.T) {
		path, state := t09Files(t)
		deps := cliDeps{
			loadCatalog: func() ([]catalog.Template, error) {
				return []catalog.Template{
					{ID: "opencode-go", Name: "Alpha", WireModel: "fake/a"},
					{ID: "commandcode", Name: "Beta", WireModel: "fake/b"},
				}, nil
			},
			migrationBackupSync: func(string) error { t.Fatal("invalid candidate reached backups"); return nil },
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("invalid candidate reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
			migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
				t.Fatal("invalid candidate reached config writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		code, _, stderr := t09Run(t, deps, path, state)
		if code != ExitInput || !strings.Contains(stderr, "invalid") {
			t.Fatalf("uncompilable candidate: %d %s", code, stderr)
		}
		if _, err := os.Lstat(path + ".schema3.bak"); !os.IsNotExist(err) {
			t.Fatal("uncompilable candidate created a backup")
		}
	})

	t.Run("migration config context returns committed result", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		raw := []byte("schema_version = 4\n")
		result, err := credentials.WriteMigrationConfigContext(context.Background(), path, raw)
		if err != nil || !result.Committed {
			t.Fatalf("write migration config: committed=%v err=%v", result.Committed, err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(raw) {
			t.Fatalf("committed config bytes: %q %v", got, err)
		}
	})
}
