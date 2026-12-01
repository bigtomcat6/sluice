package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

const c1Legacy = `schema_version = 3
[server]
data_addr = "127.0.0.1:18787"
control_addr = "127.0.0.1:18788"
[endpoints.build]
model = "deepseek-v4.1-flash"
path_prefix = "/build"
body = {reasoning_effort = "low"}
`
const c1LegacyAccounts = `{"version":1,"accounts":[{"id":"go-a","provider":"opencode-go","type":"api","key":"C1_MIGRATION_FAKE"},{"id":"go-b","provider":"commandcode","type":"env","env":"C1_ENV"}],"retired":["old"]}`

func TestC1ReviewMigrationDiagnosticsNeverEchoSource(t *testing.T) {
	const secret = "MIGRATION_SECRET_SENTINEL"
	for name, raw := range map[string]string{
		"unknown root":            secret + " = true\n" + c1Legacy,
		"quoted root":             "\"" + secret + ".private\" = true\n" + c1Legacy,
		"unknown nested":          c1Legacy + secret + " = true\n",
		"unknown server":          strings.Replace(c1Legacy, "[server]", "[server]\n"+secret+" = true", 1),
		"invalid identifier":      strings.Replace(c1Legacy, "endpoints.build", "endpoints."+secret, 1),
		"invalid link identifier": strings.Replace(c1Legacy, "endpoints.build", "endpoints.\"a."+secret+"\"", 1),
		"body nested value":       strings.Replace(c1Legacy, "body = {reasoning_effort = \"low\"}", "[endpoints.build.body.private]\n"+secret+" = 1979-05-27", 1),
	} {
		t.Run(name, func(t *testing.T) {
			path, state := c1Files(t, c1Document)
			router := filepath.Join(state, "router.json")
			if err := os.Remove(router); err != nil {
				t.Fatal(err)
			}
			accounts := filepath.Join(state, "accounts.json")
			for p, b := range map[string]string{path: raw, accounts: c1LegacyAccounts} {
				if err := os.WriteFile(p, []byte(b), 0600); err != nil {
					t.Fatal(err)
				}
			}
			code, out, stderr := c1CLI(path, state, "migrate")
			if code != ExitInput || strings.Contains(out+stderr, secret) {
				t.Fatalf("unsafe diagnostic: %d %s%s", code, out, stderr)
			}
			for p, want := range map[string]string{path: raw, accounts: c1LegacyAccounts} {
				got, err := os.ReadFile(p)
				if err != nil || string(got) != want {
					t.Fatal("invalid source changed", err)
				}
			}
			for _, p := range []string{router, path + ".schema3.bak", accounts + ".v1.bak"} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatal("invalid source wrote migration file")
				}
			}
		})
	}
}

func TestC1MigrateBackupsAndIdempotency(t *testing.T) {
	path, state := c1Files(t, c1Document)
	if err := os.Remove(filepath.Join(state, "router.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(c1Legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "accounts.json"), []byte(c1LegacyAccounts), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c1CLI(path, state, "serve"); code != 2 || !strings.Contains(stderr, "sluice migrate") {
		t.Fatalf("schema3 serve=%d %s", code, stderr)
	}
	if code, _, stderr := c1CLI(path, state, "migrate"); code != 0 {
		t.Fatalf("migrate=%d %s", code, stderr)
	}
	for file, want := range map[string]string{path + ".schema3.bak": c1Legacy, filepath.Join(state, "accounts.json.v1.bak"): c1LegacyAccounts} {
		raw, err := os.ReadFile(file)
		if err != nil || string(raw) != want {
			t.Fatalf("backup mismatch %s %v", filepath.Base(file), err)
		}
	}
	router := filepath.Join(state, "router.json")
	raw, err := os.ReadFile(router)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"version":6`, `"id":"go-a"`, `"id":"go-b"`, `"preset":"commandcode"`, `"upstream":"deepseek/deepseek-v4.1-flash"`, `"protocol":"openai-chat"`, `"reasoning_effort":"low"`, `"old"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("migration missing %s", want)
		}
	}
	if st, err := os.Stat(router); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("router permissions")
	}
	before := map[string]string{}
	for _, f := range []string{path, router, path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
		b, _ := os.ReadFile(f)
		before[f] = string(b)
	}
	if code, _, stderr := c1CLI(path, state, "migrate"); code != 0 {
		t.Fatalf("repeat=%d %s", code, stderr)
	}
	for f, want := range before {
		got, _ := os.ReadFile(f)
		if string(got) != want {
			t.Fatal("repeat changed files")
		}
	}
}

func TestC1MigrateRefusesLockAndPathMismatchWithoutWrites(t *testing.T) {
	for _, mode := range []string{"locked", "path", "id"} {
		t.Run(mode, func(t *testing.T) {
			path, state := c1Files(t, c1Document)
			_ = os.Remove(filepath.Join(state, "router.json"))
			raw := c1Legacy
			if mode == "path" {
				raw = strings.Replace(raw, `path_prefix = "/build"`, `path_prefix = "/other"`, 1)
			}
			if mode == "id" {
				raw = strings.Replace(raw, "endpoints.build", "endpoints.Bad", 1)
			}
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "accounts.json"), []byte(c1LegacyAccounts), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "locked" {
				release, err := platform.AcquireLock(state)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			if code, _, stderr := c1CLI(path, state, "migrate"); code == 0 || mode != "locked" && !strings.Contains(stderr, "endpoint") {
				t.Fatalf("unsafe migrate=%d %s", code, stderr)
			}
			for _, f := range []string{path + ".schema3.bak", filepath.Join(state, "router.json"), filepath.Join(state, "accounts.json.v1.bak")} {
				if _, err := os.Stat(f); !os.IsNotExist(err) {
					t.Fatal("rejected migration wrote file")
				}
			}
		})
	}
}

func TestC1MigrationPreservesOptionalAuthPath(t *testing.T) {
	path, state := c1Files(t, c1Document)
	_ = os.Remove(filepath.Join(state, "router.json"))
	authPath := filepath.Join(filepath.Dir(path), "fake-auth.json")
	legacy := "opencode_auth_file = \"" + authPath + "\"\n" + c1Legacy
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "accounts.json"), []byte(c1LegacyAccounts), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c1CLI(path, state, "migrate"); code != 0 {
		t.Fatalf("migration: %d %s", code, stderr)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), authPath) {
		t.Fatal("optional auth path lost", err)
	}
}

func TestC1MigrationPrecommitFailuresPreserveSources(t *testing.T) {
	for _, mode := range []string{"config backup conflict", "accounts backup conflict", "router target exists"} {
		t.Run(mode, func(t *testing.T) {
			path, state := c1Files(t, c1Document)
			routerPath := filepath.Join(state, "router.json")
			_ = os.Remove(routerPath)
			if err := os.WriteFile(path, []byte(c1Legacy), 0600); err != nil {
				t.Fatal(err)
			}
			accountsPath := filepath.Join(state, "accounts.json")
			if err := os.WriteFile(accountsPath, []byte(c1LegacyAccounts), 0600); err != nil {
				t.Fatal(err)
			}
			target := routerPath
			if mode == "config backup conflict" {
				target = path + ".schema3.bak"
			}
			if mode == "accounts backup conflict" {
				target = accountsPath + ".v1.bak"
			}
			if err := os.WriteFile(target, []byte("FAKE_EXISTING_DO_NOT_OVERWRITE"), 0600); err != nil {
				t.Fatal(err)
			}
			if code, _, _ := c1CLI(path, state, "migrate"); code == 0 {
				t.Fatal("unsafe migration succeeded")
			}
			for file, want := range map[string]string{path: c1Legacy, accountsPath: c1LegacyAccounts, target: "FAKE_EXISTING_DO_NOT_OVERWRITE"} {
				raw, err := os.ReadFile(file)
				if err != nil || string(raw) != want {
					t.Fatal("source/target modified", filepath.Base(file), err)
				}
			}
			if target != routerPath {
				if _, err := os.Stat(routerPath); !os.IsNotExist(err) {
					t.Fatal("router written before successful backups")
				}
			}
		})
	}
}

func TestC1MigrationWriteStagesPreserveSources(t *testing.T) {
	for _, stage := range []string{"router", "config", "directory sync warning"} {
		t.Run(stage, func(t *testing.T) {
			path, state := c1Files(t, c1Document)
			routerPath := filepath.Join(state, "router.json")
			if err := os.Remove(routerPath); err != nil {
				t.Fatal(err)
			}
			accountsPath := filepath.Join(state, "accounts.json")
			for p, raw := range map[string]string{path: c1Legacy, accountsPath: c1LegacyAccounts} {
				if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			configCalls := 0
			deps := cliDeps{
				migrationRouterWrite: func(_ context.Context, p string, d credentials.RouterDocument) (credentials.AccountWriteResult, error) {
					// A write must never be attempted until BOTH byte-exact backups exist.
					for backup, want := range map[string]string{path + ".schema3.bak": c1Legacy, accountsPath + ".v1.bak": c1LegacyAccounts} {
						got, err := os.ReadFile(backup)
						if err != nil || string(got) != want {
							t.Fatal("missing precommit backup", err)
						}
					}
					if stage == "router" {
						return credentials.AccountWriteResult{}, errors.New("PRIVATE_WRITE_ERROR")
					}
					result, err := credentials.WriteRouter(p, d)
					if stage == "directory sync warning" {
						result.Warnings = []string{"accounts_directory_sync_failed"}
					}
					return result, err
				},
				migrationConfigWrite: func(ctx context.Context, p string, b []byte) (credentials.AccountWriteResult, error) {
					configCalls++
					if _, err := credentials.ReadRouter(routerPath); err != nil {
						t.Fatal("config written before complete router", err)
					}
					if stage == "config" {
						return credentials.AccountWriteResult{}, errors.New("PRIVATE_COMMIT_ERROR")
					}
					return credentials.WriteMigrationConfigContext(ctx, p, b)
				},
			}
			var out, stderr bytes.Buffer
			code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "migrate"}, &out, &stderr, deps)
			if strings.Contains(stderr.String(), "PRIVATE_") {
				t.Fatal("raw filesystem error escaped")
			}
			if stage == "directory sync warning" {
				if code != ExitUnavailable || !strings.Contains(stderr.String(), "durability") || !strings.Contains(stderr.String(), "accounts_directory_sync_failed") {
					t.Fatal("committed warning lost", code, stderr.String())
				}
				if configCalls != 0 {
					t.Fatal("durability warning still wrote schema 4 config")
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != c1Legacy {
					t.Fatal("durability warning changed schema 3 config", err)
				}
			} else {
				if code != ExitUnavailable {
					t.Fatal("failed migration succeeded", code)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != c1Legacy {
					t.Fatal("source config changed", err)
				}
				if stage == "router" && configCalls != 0 {
					t.Fatal("config committed after router failure")
				}
				if stage == "config" {
					// C5 resumes a matching partial commit, but must never overwrite router.json.
					before, _ := os.ReadFile(routerPath)
					if code, _, stderr := c1CLI(path, state, "migrate"); code != ExitSuccess {
						t.Fatal("matching partial migration did not resume", code, stderr)
					}
					after, _ := os.ReadFile(routerPath)
					if !bytes.Equal(before, after) {
						t.Fatal("retry changed committed router")
					}
				}
			}
			got, err := os.ReadFile(accountsPath)
			if err != nil || string(got) != c1LegacyAccounts {
				t.Fatal("source accounts changed", err)
			}
		})
	}
}

func TestC1ReviewBackupSyncFailurePreventsAllCommits(t *testing.T) {
	for _, cut := range []string{"config", "accounts"} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/existing=%t", cut, existing), func(t *testing.T) {
				path, state := c1Files(t, c1Document)
				router := filepath.Join(state, "router.json")
				if err := os.Remove(router); err != nil {
					t.Fatal(err)
				}
				accounts := filepath.Join(state, "accounts.json")
				for p, raw := range map[string]string{path: c1Legacy, accounts: c1LegacyAccounts} {
					if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if existing {
					for p, raw := range map[string]string{path + ".schema3.bak": c1Legacy, accounts + ".v1.bak": c1LegacyAccounts} {
						if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				commits, syncs := 0, []string{}
				deps := cliDeps{
					loadCatalog: catalog.Load,
					migrationBackupSync: func(p string) error {
						syncs = append(syncs, p)
						if cut == "config" || p == accounts+".v1.bak" {
							return errors.New("PRIVATE_BACKUP_SYNC_FAILURE")
						}
						return nil
					},
					migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
						commits++
						return credentials.AccountWriteResult{Committed: true}, nil
					},
					migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
						commits++
						return credentials.AccountWriteResult{Committed: true}, nil
					},
				}
				code, out, stderr := runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "migrate")
				if code != ExitUnavailable || commits != 0 || len(syncs) != map[string]int{"config": 1, "accounts": 2}[cut] {
					t.Fatalf("sync cut allowed commits: code=%d commits=%d syncs=%d", code, commits, len(syncs))
				}
				if strings.Contains(out+stderr, "PRIVATE_") {
					t.Fatal("sync error leaked")
				}
				for p, want := range map[string]string{path: c1Legacy, accounts: c1LegacyAccounts} {
					got, err := os.ReadFile(p)
					if err != nil || string(got) != want {
						t.Fatal("sync failure changed source", err)
					}
				}
				if _, err := os.Lstat(router); !os.IsNotExist(err) {
					t.Fatal("sync failure committed router")
				}
			})
		}
	}
}

func TestC1MigrationPreservesSQLiteSelectionOnRestart(t *testing.T) {
	path, state := c1Files(t, c1Document)
	_ = os.Remove(filepath.Join(state, "router.json"))
	if err := os.WriteFile(path, []byte(c1Legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "accounts.json"), []byte(c1LegacyAccounts), 0600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(state, platform.DatabaseName)
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	want := store.EndpointSelection{EndpointID: "build", ProviderID: "go-b", Generation: 7, SelectedAtMS: time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC).UnixMilli()}
	if err := st.PutEndpointSelection(context.Background(), want); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c1CLI(path, state, "migrate"); code != 0 {
		t.Fatalf("migration: %d %s", code, stderr)
	}
	// Once migrated, even absence of the legacy store must not affect restart.
	if err := os.Remove(filepath.Join(state, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		cfg, err := loadRoutingConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		templates, err := catalog.Load()
		if err != nil {
			t.Fatal(err)
		}
		view, err := routerView(cfg, state, templates)
		if err != nil {
			t.Fatal(err)
		}
		st, err = store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		q := store.NewCompletionQueue(st)
		d, err := NewRoutingDispatcher(config.Loaded{SchemaVersion: 4, Server: cfg.Server, Graph: cfg.Graph}, st, q, bytes.Repeat([]byte("x"), 32), session.NewRuntime(view))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := d.router.CurrentSelection("build")
		if !ok || got != want {
			t.Fatalf("selection reset on restart: %+v", got)
		}
		_ = q.Shutdown(context.Background())
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
