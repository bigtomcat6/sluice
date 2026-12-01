package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/platform"
)

func TestC1ReviewInitPreservesPopulatedRouterWithoutTOML(t *testing.T) {
	path, state := c1Files(t, c1Document)
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	for _, name := range []string{"router.json", platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey} {
		p := filepath.Join(state, name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[p] = b
	}
	// Fake opaque state must not be opened, reset or removed by init.
	db := filepath.Join(state, platform.DatabaseName)
	before[db] = []byte("FAKE_OPAQUE_STATE")
	if err := os.WriteFile(db, before[db], 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init"); code != 0 {
		t.Fatalf("init=%d %s", code, stderr)
	}
	for p, want := range before {
		got, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("init changed %s: %v", filepath.Base(p), err)
		}
	}
}

func TestC1ReviewInitRefusesOwningLock(t *testing.T) {
	path, state := c1Files(t, c1Document)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if code, _, _ := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init"); code != ExitUnavailable {
		t.Fatalf("locked init=%d", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("locked init wrote TOML")
	}
	got, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil || string(got) != c1Document {
		t.Fatal("locked init changed router")
	}
	if _, err := os.Stat(filepath.Join(state, platform.SecretDataToken)); !os.IsNotExist(err) {
		t.Fatal("locked init provisioned secrets")
	}
}

func TestC1ReviewInitRetriesRouterIndependently(t *testing.T) {
	path, state := c1Files(t, c1Document)
	router := filepath.Join(state, "router.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(router); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(router, 0700); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init"); code != ExitUnavailable {
		t.Fatalf("failed initial router write=%d", code)
	}
	configBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(router); err != nil {
		t.Fatal(err)
	} // only our empty fault fixture
	if code, _, stderr := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init"); code != 0 {
		t.Fatalf("retry=%d %s", code, stderr)
	}
	if doc, err := credentials.ReadRouter(router); err != nil || len(doc.Links) != 0 {
		t.Fatal("retry did not repair missing router", err)
	}
	configAfter, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(configAfter, configBefore) {
		t.Fatal("retry changed TOML")
	}
}

func TestC1ReviewInitSchema3RequiresMigrationWithoutProvisioning(t *testing.T) {
	for _, secretsExist := range []bool{false, true} {
		name := "missing secrets"
		if secretsExist {
			name = "existing secrets"
		}
		t.Run(name, func(t *testing.T) {
			path, state := c1Files(t, c1Document)
			router := filepath.Join(state, "router.json")
			if err := os.Remove(router); err != nil {
				t.Fatal(err)
			}
			accounts := filepath.Join(state, "accounts.json")
			db := filepath.Join(state, platform.DatabaseName)
			before := map[string][]byte{path: []byte(c1Legacy), accounts: []byte(c1LegacyAccounts)}
			if secretsExist {
				if err := platform.EnsureState(state); err != nil {
					t.Fatal(err)
				}
				before[db] = []byte("FAKE_OPAQUE_STATE")
			}
			for p, raw := range before {
				if err := os.WriteFile(p, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			secrets := []string{platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey}
			if secretsExist {
				for _, secret := range secrets {
					p := filepath.Join(state, secret)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					before[p] = raw
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				if code, out, stderr := c1CLI(path, state, "init"); code != ExitInput || !strings.Contains(stderr, "router migrate") || strings.Contains(out+stderr, "C1_MIGRATION_FAKE") {
					t.Errorf("init must require explicit migration: code=%d %s%s", code, out, stderr)
				}
				absent := []string{router, path + ".schema3.bak", accounts + ".v1.bak"}
				if !secretsExist {
					for _, secret := range secrets {
						absent = append(absent, filepath.Join(state, secret))
					}
				}
				for _, p := range absent {
					if _, err := os.Lstat(p); !os.IsNotExist(err) {
						t.Errorf("init provisioned %s: %v", filepath.Base(p), err)
					}
				}
				for p, want := range before {
					got, err := os.ReadFile(p)
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("init changed %s: %v", filepath.Base(p), err)
					}
				}
			}
			if secretsExist {
				// The opaque bytes only prove init never opens state. Migration
				// now reads selections and must fail closed on a corrupt database,
				// so retire this disposable fixture before the successful run.
				if err := os.Remove(db); err != nil {
					t.Fatal(err)
				}
				delete(before, db)
			}
			if code, _, stderr := c1CLI(path, state, "migrate"); code != ExitSuccess {
				t.Fatalf("init blocked subsequent migration: code=%d %s", code, stderr)
			}
			if cfg, err := loadRoutingConfig(path); err != nil || cfg.SchemaVersion != 4 {
				t.Fatal("migration did not produce schema 4", err)
			}
			doc, err := credentials.ReadRouter(router)
			if err != nil || doc.Version != credentials.RouterVersionCurrent || len(doc.Models) != 1 || len(doc.Providers) != 2 || len(doc.Links) != 1 || doc.Links[0].ID != "build" || doc.Links[0].Providers != nil {
				t.Fatal("migration lost legacy routing", err)
			}
			before[path+".schema3.bak"] = before[path]
			delete(before, path)
			before[accounts+".v1.bak"] = before[accounts]
			for p, want := range before {
				got, err := os.ReadFile(p)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("migration changed source/state or backup %s: %v", filepath.Base(p), err)
				}
			}
		})
	}
}
