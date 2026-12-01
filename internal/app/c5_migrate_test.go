package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
)

const c5Legacy = `schema_version = 3
[server]
data_addr = "127.0.0.1:18787"
control_addr = "127.0.0.1:18788"
[endpoints.build]
model = "deepseek-v4.1-flash"
path_prefix = "/build"
body = {opaque = {a = [{a = 1, z = 2}], z = 9223372036854775806}, decimal = 0.12345678901234568, sequence = [1, 2]}
[endpoints.test]
model = "deepseek-v4.1-flash"
path_prefix = "/test"
`

func c5Files(t *testing.T) (string, string) {
	t.Helper()
	path, state := c1Files(t, c1Document)
	if err := os.Remove(filepath.Join(state, "router.json")); err != nil {
		t.Fatal(err)
	}
	for p, raw := range map[string]string{path: c5Legacy, filepath.Join(state, "accounts.json"): c1LegacyAccounts} {
		if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path, state
}

func c5Run(t *testing.T, path, state string, deps cliDeps) (int, string, string) {
	t.Helper()
	deps.loadCatalog = func() ([]catalog.Template, error) {
		return []catalog.Template{
			{ID: "opencode-go", Name: "Alpha", BaseURL: "https://a.example.invalid/v1", WireModel: "fake/a"},
			{ID: "commandcode", Name: "Beta", BaseURL: "https://b.example.invalid/v1", WireModel: "fake/b"},
		}, nil
	}
	return runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "migrate")
}

// The real router writer commits; the existing config seam interrupts exactly
// before config-last, without a process race or a new production hook.
func c5Interrupt(t *testing.T, path, state string) {
	t.Helper()
	code, out, stderr := c5Run(t, path, state, cliDeps{
		migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
			if _, err := credentials.ReadRouter(filepath.Join(state, "router.json")); err != nil {
				t.Fatal("interruption preceded router commit", err)
			}
			return credentials.AccountWriteResult{}, errors.New("C5_PRIVATE_FS_ERROR")
		},
	})
	if code != ExitUnavailable || stderr != "sluice: schema 4 config could not be committed; backups preserved\n" || out != "" {
		t.Fatalf("wrong failure cut: %d %q %q", code, out, stderr)
	}
	if got := c5Read(t, path); string(got) != c5Legacy {
		t.Fatal("interruption changed schema 3 source")
	}
}

func c5Read(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func c5Image(t *testing.T, path, state string) map[string][]byte {
	t.Helper()
	return map[string][]byte{
		"config": c5Read(t, path), "router": c5Read(t, filepath.Join(state, "router.json")),
		"config backup":   c5Read(t, path+".schema3.bak"),
		"accounts":        c5Read(t, filepath.Join(state, "accounts.json")),
		"accounts backup": c5Read(t, filepath.Join(state, "accounts.json.v1.bak")),
	}
}

func c5AssertRouterUnchanged(t *testing.T, path string, raw []byte, before os.FileInfo) {
	t.Helper()
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() || !bytes.Equal(raw, c5Read(t, path)) {
		t.Fatal("existing router bytes/inode/mtime/mode changed", err)
	}
}

func TestC5MigrateResumesCommittedRouterWithoutRewrite(t *testing.T) {
	onePath, oneState := c5Files(t)
	if code, _, stderr := c5Run(t, onePath, oneState, cliDeps{}); code != ExitSuccess {
		t.Fatal(code, stderr)
	}
	want := c5Image(t, onePath, oneState)
	for _, formatted := range []bool{false, true} {
		t.Run(map[bool]string{false: "exact", true: "format_and_nested_key_order"}[formatted], func(t *testing.T) {
			path, state := c5Files(t)
			c5Interrupt(t, path, state)
			router := filepath.Join(state, "router.json")
			raw := c5Read(t, router)
			if !bytes.Equal(raw, want["router"]) {
				t.Fatal("candidate generation was not deterministic")
			}
			if formatted {
				text := strings.Replace(string(raw), `"opaque":{"a":[{"a":1,"z":2}],"z":9223372036854775806}`, `"opaque":{"z":9223372036854775806,"a":[{"z":2,"a":1}]}`, 1)
				if text == string(raw) {
					t.Fatal("nested format fixture did not change")
				}
				text = strings.TrimSuffix(strings.TrimPrefix(text, `{"version":6,`), "}") + `,"version":6}`
				var pretty bytes.Buffer
				if err := json.Indent(&pretty, []byte("{"+text), "", "  "); err != nil {
					t.Fatal(err)
				}
				raw = append(pretty.Bytes(), '\n')
				if err := os.WriteFile(router, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// A pinned old mtime catches rewrites even on coarse timestamp filesystems.
			stamp := time.Unix(1234567890, 0)
			if err := os.Chtimes(router, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(router)
			if err != nil {
				t.Fatal(err)
			}
			syncs := []string{}
			deps := cliDeps{
				migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
					t.Fatal("matching router reached writer seam")
					return credentials.AccountWriteResult{}, nil
				},
				migrationBackupSync: func(p string) error {
					syncs = append(syncs, p)
					return syncMigrationBackup(p)
				},
				migrationConfigWrite: func(ctx context.Context, p string, b []byte) (credentials.AccountWriteResult, error) {
					if !reflect.DeepEqual(syncs, []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak"), router}) {
						t.Fatal("config committed before both backups and the resumed router were verified and synced")
					}
					return credentials.WriteMigrationConfigContext(ctx, p, b)
				},
			}
			if code, _, stderr := c5Run(t, path, state, deps); code != ExitSuccess {
				t.Fatalf("retry must resume: %d %s", code, stderr)
			}
			c5AssertRouterUnchanged(t, router, raw, before)
			got := c5Image(t, path, state)
			if formatted {
				// Formatting is intentionally retained, not normalized to one-shot bytes.
				got["router"] = want["router"]
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("resumed result/backups differ from one-shot migration")
			}
			if _, err := config.ParseLoaded(got["config"]); err != nil {
				t.Fatal("retry did not finish schema 4", err)
			}
			completed := c5Image(t, path, state)
			if code, _, stderr := c5Run(t, path, state, deps); code != ExitSuccess {
				t.Fatal("repeat migration failed", code, stderr)
			}
			if !reflect.DeepEqual(c5Image(t, path, state), completed) {
				t.Fatal("repeat migration changed files")
			}
			c5AssertRouterUnchanged(t, router, raw, before)
		})
	}
}

func TestC5MatchingRouterStillRequiresMatchingBackups(t *testing.T) {
	for _, cut := range []string{"config conflict", "accounts conflict", "config sync", "accounts sync"} {
		t.Run(cut, func(t *testing.T) {
			path, state := c5Files(t)
			c5Interrupt(t, path, state)
			target := path + ".schema3.bak"
			if strings.HasPrefix(cut, "accounts") {
				target = filepath.Join(state, "accounts.json.v1.bak")
			}
			if strings.HasSuffix(cut, "conflict") {
				if err := os.WriteFile(target, []byte("C5_PRIVATE_BACKUP_CONFLICT"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := c5Image(t, path, state)
			code, out, stderr := c5Run(t, path, state, cliDeps{
				migrationBackupSync: func(p string) error {
					if p == target && strings.HasSuffix(cut, "sync") {
						return errors.New("C5_PRIVATE_BACKUP_SYNC_ERROR")
					}
					return syncMigrationBackup(p)
				},
				migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
					t.Fatal("backup failure reached router writer")
					return credentials.AccountWriteResult{}, nil
				},
				migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
					t.Fatal("backup failure reached config writer")
					return credentials.AccountWriteResult{}, nil
				},
			})
			if code != ExitUnavailable || strings.Contains(out+stderr, "C5_PRIVATE") || !strings.Contains(stderr, "migration backup could not be created") {
				t.Fatalf("wrong backup failure: %d %q %q", code, out, stderr)
			}
			if !reflect.DeepEqual(before, c5Image(t, path, state)) {
				t.Fatal("backup failure changed migration files")
			}
		})
	}
}

func TestC5MigrateRejectsDifferentOrInvalidRouterBeforeBackups(t *testing.T) {
	cases := []struct{ name, from, to string }{
		{"large integer", `9223372036854775806`, `9223372036854775807`},
		{"decimal precision", `0.12345678901234568`, `0.1234567890123456801`},
		{"payload", `"z":2`, `"z":3`},
		{"key", `C1_MIGRATION_FAKE`, `C5_PRIVATE_DIFFERENT_KEY`},
		{"auth reference", `"type":"env","env":"C1_ENV"`, `"type":"opencode","ref":"C5_PRIVATE_REF"`},
		{"upstream", `fake/a`, `fake/changed`},
		{"explicit default is an edit", `"auth":{"type":"api"`, `"cache_ttl_seconds":300,"auth":{"type":"api"`},
		{"body array order", `"sequence":[1,2]`, `"sequence":[2,1]`},
		{"unknown field", `"version":6`, `"version":6,"C5_PRIVATE_UNKNOWN":true`},
		{"case alias", `"version":6`, `"Version":6`},
		{"duplicate nested field", `"z":2`, `"z":2,"z":2`},
		{"retired active provider", `"retired":{"providers":["old"]}`, `"retired":{"providers":["go-a"]}`},
		{"null", `"retired":{"providers":["old"]}`, `"retired":null`},
		{"trailing JSON", `"version":6`, `"version":6`},
		{"provider document order", "", ""},
		{"link document order", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, state := c5Files(t)
			c5Interrupt(t, path, state)
			router := filepath.Join(state, "router.json")
			original := c5Read(t, router)
			raw := strings.Replace(string(original), tc.from, tc.to, 1)
			if tc.name == "trailing JSON" {
				raw += `{}`
			}
			if tc.from == "" {
				doc, err := credentials.ParseRouter(original)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "provider document order" {
					doc.Providers[0], doc.Providers[1] = doc.Providers[1], doc.Providers[0]
				} else {
					doc.Links[0], doc.Links[1] = doc.Links[1], doc.Links[0]
				}
				encoded, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				raw = string(encoded)
			}
			if raw == string(original) {
				t.Fatal("conflict fixture did not change")
			}
			if err := os.WriteFile(router, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(router)
			if err != nil {
				t.Fatal(err)
			}
			// Remove both backups to prove rejection happens before creating either.
			for _, p := range []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			c5AssertRefusedBeforeWrites(t, path, state)
			c5AssertRouterUnchanged(t, router, []byte(raw), before)
		})
	}
}

func c5AssertRefusedBeforeWrites(t *testing.T, path, state string) {
	t.Helper()
	code, out, stderr := c5Run(t, path, state, cliDeps{
		migrationBackupSync: func(string) error { t.Fatal("conflict reached backup sync"); return nil },
		migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			t.Fatal("conflict reached router writer")
			return credentials.AccountWriteResult{}, nil
		},
		migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
			t.Fatal("conflict reached config writer")
			return credentials.AccountWriteResult{}, nil
		},
	})
	if code != ExitInput || out != "" || stderr != "sluice: router.json already exists; restore or finish the previous migration before retrying\n" {
		t.Fatalf("conflict lost fixed safe refusal: %d %q %q", code, out, stderr)
	}
	if string(c5Read(t, path)) != c5Legacy || string(c5Read(t, filepath.Join(state, "accounts.json"))) != c1LegacyAccounts {
		t.Fatal("refusal changed source")
	}
	for _, p := range []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatal("refusal created backup", err)
		}
	}
}

func TestC5MigrateRejectsUnsafeExistingRouter(t *testing.T) {
	for _, kind := range []string{"unreadable", "directory", "symlink", "dangling symlink"} {
		t.Run(kind, func(t *testing.T) {
			path, state := c5Files(t)
			c5Interrupt(t, path, state)
			router := filepath.Join(state, "router.json")
			raw := c5Read(t, router)
			privateTarget := filepath.Join(state, "C5_PRIVATE_TARGET")
			if kind == "unreadable" {
				if err := os.Chmod(router, 0000); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(router); err != nil {
					t.Fatal(err)
				}
				if kind == "directory" {
					if err := os.Mkdir(router, 0700); err != nil {
						t.Fatal(err)
					}
				} else {
					if kind == "symlink" {
						if err := os.WriteFile(privateTarget, raw, 0600); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink(privateTarget, router); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, err := os.Lstat(router)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			c5AssertRefusedBeforeWrites(t, path, state)
			after, err := os.Lstat(router)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
				t.Fatal("unsafe target was modified", err)
			}
			if strings.Contains(kind, "symlink") {
				if target, err := os.Readlink(router); err != nil || target != privateTarget {
					t.Fatal("symlink changed", err)
				}
			}
			if kind == "symlink" && !bytes.Equal(raw, c5Read(t, privateTarget)) {
				t.Fatal("symlink destination changed")
			}
		})
	}
}

func TestC5MigrationComparisonPreservesModelOrder(t *testing.T) {
	// Migration currently generates one model. Exercise the shared comparison
	// with a strict multi-model fixture so no array gains set-like semantics.
	for _, field := range []string{"models", "provider models", "link models"} {
		t.Run(field, func(t *testing.T) {
			candidate, err := credentials.ParseRouter([]byte(c1Document))
			if err != nil {
				t.Fatal(err)
			}
			existing, err := credentials.ParseRouter([]byte(c1Document))
			if err != nil {
				t.Fatal(err)
			}
			switch field {
			case "models":
				existing.Models[0], existing.Models[1] = existing.Models[1], existing.Models[0]
			case "provider models":
				existing.Providers[0].Models[0], existing.Providers[0].Models[1] = existing.Providers[0].Models[1], existing.Providers[0].Models[0]
			case "link models":
				existing.Links[0].Models[0], existing.Links[0].Models[1] = existing.Links[0].Models[1], existing.Links[0].Models[0]
			}
			if migrationRoutersEqual(existing, candidate) {
				t.Fatal("model array order was ignored")
			}
		})
	}
}
