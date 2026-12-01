package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

const t09RouterConflict = "sluice: router.json already exists; restore or finish the previous migration before retrying\n"

type t09FileState struct {
	info os.FileInfo
	raw  []byte
}

func t09SnapshotFile(t *testing.T, path string) (t09FileState, bool) {
	t.Helper()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return t09FileState{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return t09FileState{info: info, raw: raw}, true
}

func t09AssertFileUnchanged(t *testing.T, path string, before t09FileState) {
	t.Helper()
	after, ok := t09SnapshotFile(t, path)
	if !ok || !os.SameFile(before.info, after.info) ||
		before.info.Mode() != after.info.Mode() || !before.info.ModTime().Equal(after.info.ModTime()) ||
		!bytes.Equal(before.raw, after.raw) {
		t.Fatalf("%s changed", filepath.Base(path))
	}
}

func t09DatabaseSnapshot(t *testing.T, state string) map[string]t09FileState {
	t.Helper()
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]t09FileState{}
	for _, entry := range entries {
		name := entry.Name()
		if name != platform.DatabaseName && !strings.HasPrefix(name, platform.DatabaseName+"-") {
			continue
		}
		if snapshot, ok := t09SnapshotFile(t, filepath.Join(state, name)); ok {
			out[name] = snapshot
		}
	}
	return out
}

func t09AssertDatabaseUnchanged(t *testing.T, before map[string]t09FileState, state string) {
	t.Helper()
	after := t09DatabaseSnapshot(t, state)
	if len(after) != len(before) {
		t.Fatalf("database file set changed: got %d files, want %d", len(after), len(before))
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

func t09RouterBackupName(routerPath string, version int, raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s.v%d-%s.bak", routerPath, version, hex.EncodeToString(sum[:])[:12])
}

func t09WritePrivate(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := platform.WritePrivateFile(path, raw); err != nil {
		t.Fatal(err)
	}
}

func t09WriteRouter(t *testing.T, routerPath string, doc credentials.RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	t09WritePrivate(t, routerPath, raw)
	return raw
}

func t09PrecisionFiles(t *testing.T) (path, state string) {
	t.Helper()
	path, state = t09Files(t)
	legacy := strings.Replace(c1Legacy,
		`body = {reasoning_effort = "low"}`,
		`body = {decimal = 0.12345678901234568, sequence = [1, 2]}`, 1)
	if legacy == c1Legacy {
		t.Fatal("precision fixture did not change")
	}
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, state
}

func t09RefusalDeps(t *testing.T) cliDeps {
	t.Helper()
	return cliDeps{
		migrationBackupSync: func(string) error { t.Fatal("refused router reached backup sync"); return nil },
		migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			t.Fatal("refused router reached writer")
			return credentials.AccountWriteResult{}, nil
		},
		migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
			t.Fatal("refused router reached config writer")
			return credentials.AccountWriteResult{}, nil
		},
		migrationReportEnsure: func(string, credentials.ConversionReport) error {
			t.Fatal("refused router reached report writer")
			return nil
		},
	}
}

func t09ResumeFailDeps(t *testing.T) cliDeps {
	t.Helper()
	return cliDeps{
		migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			t.Fatal("resume refusal reached router writer")
			return credentials.AccountWriteResult{}, nil
		},
		migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
			t.Fatal("resume refusal reached config writer")
			return credentials.AccountWriteResult{}, nil
		},
	}
}

func t09AssertRefused(t *testing.T, path, state, routerPath string, before t09FileState) {
	t.Helper()
	configBefore := t09ReadOrFail(t, path)
	code, out, stderr := t09Run(t, t09RefusalDeps(t), path, state)
	if code != ExitInput || out != "" || stderr != t09RouterConflict {
		t.Fatalf("router admission: code=%d out=%q stderr=%q", code, out, stderr)
	}
	t09AssertFileUnchanged(t, routerPath, before)
	if got := t09ReadOrFail(t, path); !bytes.Equal(got, configBefore) {
		t.Fatal("refusal changed config")
	}
	for _, backup := range []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak")} {
		if _, err := os.Lstat(backup); !os.IsNotExist(err) {
			t.Fatalf("refusal created %s", filepath.Base(backup))
		}
	}
}

func t09ReadOrFail(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func t09V6ResumeFiles(t *testing.T, withBackups bool) (path, state string, legacy, c6 credentials.RouterDocument, report credentials.ConversionReport, raw []byte) {
	t.Helper()
	path, state = t09Files(t)
	legacy = t09LegacyRouter(t, path, state)
	c6, report = t09Convert(t, legacy, nil)
	raw = t09WriteRouter(t, filepath.Join(state, "router.json"), c6)
	if withBackups {
		t09WritePrivate(t, path+".schema3.bak", []byte(c1Legacy))
		t09WritePrivate(t, filepath.Join(state, "accounts.json.v1.bak"), []byte(c1LegacyAccounts))
	}
	if err := credentials.EnsureConversionReport(state, report); err != nil {
		t.Fatal(err)
	}
	return path, state, legacy, c6, report, raw
}

func TestRouterV6MigrateAdmission(t *testing.T) {
	t.Run("absent router migrates", func(t *testing.T) {
		path, state := t09Files(t)
		if code, _, stderr := t09Run(t, cliDeps{}, path, state); code != ExitSuccess {
			t.Fatalf("migrate: %d %s", code, stderr)
		}
		if _, err := loadRoutingConfig(path); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("exact v1 keeps original bytes as the digest backup", func(t *testing.T) {
		path, state := t09Files(t)
		legacy := t09LegacyRouter(t, path, state)
		pretty, err := json.MarshalIndent(legacy, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		t09WritePrivate(t, filepath.Join(state, "router.json"), pretty)
		if code, _, stderr := t09Run(t, cliDeps{}, path, state); code != ExitSuccess {
			t.Fatalf("migrate v1: %d %s", code, stderr)
		}
		backup := t09RouterBackupName(filepath.Join(state, "router.json"), 1, pretty)
		if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, pretty) {
			t.Fatalf("v1 backup is not the original bytes: %v", err)
		}
		if doc, err := credentials.ReadRouter(filepath.Join(state, "router.json")); err != nil || doc.Version != 6 {
			t.Fatalf("v1 did not commit v6: %v", err)
		}
	})

	t.Run("exact v6 resumes without rewriting the router", func(t *testing.T) {
		path, state, _, _, _, raw := t09V6ResumeFiles(t, true)
		routerPath := filepath.Join(state, "router.json")
		stamp := time.Unix(1_234_567_890, 0)
		if err := os.Chtimes(routerPath, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		before, ok := t09SnapshotFile(t, routerPath)
		if !ok {
			t.Fatal("missing resume router")
		}
		deps := cliDeps{
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("v6 resume reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		if code, _, stderr := t09Run(t, deps, path, state); code != ExitSuccess {
			t.Fatalf("v6 resume: %d %s", code, stderr)
		}
		after, _ := t09SnapshotFile(t, routerPath)
		t09AssertFileUnchanged(t, routerPath, before)
		if !bytes.Equal(before.raw, after.raw) || !bytes.Equal(raw, after.raw) {
			t.Fatal("v6 resume changed router bytes")
		}
		if _, err := loadRoutingConfig(path); err != nil {
			t.Fatal(err)
		}
	})

	rejectionCases := []struct {
		name  string
		setup func(t *testing.T, path, state string) (routerPath string, before t09FileState)
	}{
		{
			name: "version 5",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				v5, _, err := credentials.ConvertRouterToV5(legacy, nil, time.Unix(1, 0))
				if err != nil {
					t.Fatal(err)
				}
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, v5)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 provider order",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				legacy.Providers[0], legacy.Providers[1] = legacy.Providers[1], legacy.Providers[0]
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, legacy)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 link provider order",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				legacy.Links[0].Providers[0], legacy.Links[0].Providers[1] = legacy.Links[0].Providers[1], legacy.Links[0].Providers[0]
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, legacy)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 numeric precision",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				raw, err := json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				changed := bytes.Replace(raw, []byte("0.12345678901234568"), []byte("0.1234567890123456801"), 1)
				if bytes.Equal(raw, changed) {
					t.Fatal("precision fixture missed the body")
				}
				routerPath := filepath.Join(state, "router.json")
				t09WritePrivate(t, routerPath, changed)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 body array order",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				raw, err := json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				changed := bytes.Replace(raw, []byte(`"sequence":[1,2]`), []byte(`"sequence":[2,1]`), 1)
				if bytes.Equal(raw, changed) {
					t.Fatal("array fixture missed the body")
				}
				routerPath := filepath.Join(state, "router.json")
				t09WritePrivate(t, routerPath, changed)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 changed credential",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				raw, err := json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				changed := bytes.Replace(raw, []byte(`"type":"env","env":"C1_ENV"`), []byte(`"type":"api","key":"FAKE_CHANGED"`), 1)
				if bytes.Equal(raw, changed) {
					t.Fatal("credential fixture missed")
				}
				routerPath := filepath.Join(state, "router.json")
				t09WritePrivate(t, routerPath, changed)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 failover is not the generated candidate",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				legacy.Links[0].Failover = &credentials.RouterFailover{Enabled: true, Providers: []string{"go-a", "go-b"}}
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, legacy)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v1 protocol smuggle",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				raw, err := json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				raw = bytes.Replace(raw, []byte(`{"id":"go-a"`), []byte(`{"protocol":"openai-chat","id":"go-a"`), 1)
				routerPath := filepath.Join(state, "router.json")
				t09WritePrivate(t, routerPath, raw)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v6 provider order",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				c6, _ := t09Convert(t, legacy, nil)
				c6.Providers[0], c6.Providers[1] = c6.Providers[1], c6.Providers[0]
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, c6)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v6 additional route card",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				c6, _ := t09Convert(t, legacy, nil)
				c6.Links[0].Route = []routepolicy.Card{{Provider: "go-a"}}
				c6.Links[0].Attempts = 1
				routerPath := filepath.Join(state, "router.json")
				t09WriteRouter(t, routerPath, c6)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
		{
			name: "v6 numeric precision",
			setup: func(t *testing.T, path, state string) (string, t09FileState) {
				legacy := t09LegacyRouter(t, path, state)
				c6, _ := t09Convert(t, legacy, nil)
				raw, err := json.Marshal(c6)
				if err != nil {
					t.Fatal(err)
				}
				changed := bytes.Replace(raw, []byte("0.12345678901234568"), []byte("0.1234567890123456801"), 1)
				if bytes.Equal(raw, changed) {
					t.Fatal("precision fixture missed the v6 body")
				}
				routerPath := filepath.Join(state, "router.json")
				t09WritePrivate(t, routerPath, changed)
				before, _ := t09SnapshotFile(t, routerPath)
				return routerPath, before
			},
		},
	}
	for _, tc := range rejectionCases {
		t.Run(tc.name, func(t *testing.T) {
			path, state := t09PrecisionFiles(t)
			routerPath, before := tc.setup(t, path, state)
			configBefore := t09ReadOrFail(t, path)
			t09AssertRefused(t, path, state, routerPath, before)
			if got := t09ReadOrFail(t, path); !bytes.Equal(got, configBefore) {
				t.Fatal("refusal changed schema 3 config")
			}
		})
	}
}

func TestRouterV6MigrateRecovery(t *testing.T) {
	t.Run("success preserves source database and accounts", func(t *testing.T) {
		path, state := t09Files(t)
		st, err := store.Open(filepath.Join(state, platform.DatabaseName))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
			EndpointID: "build", ProviderID: "go-b", Generation: 7, SelectedAtMS: 1_700_000_000_000,
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		wal, err := os.ReadFile(filepath.Join(state, platform.DatabaseName+"-wal"))
		if err != nil || !bytes.Contains(wal, []byte("go-b")) {
			t.Fatalf("fixture did not keep the latest selection in WAL: %v", err)
		}
		dbBefore := t09DatabaseSnapshot(t, state)
		accountsBefore, _ := t09SnapshotFile(t, filepath.Join(state, "accounts.json"))

		syncs := []string{}
		deps := cliDeps{migrationBackupSync: func(p string) error {
			syncs = append(syncs, p)
			return syncMigrationBackup(p)
		}}
		if code, _, stderr := t09Run(t, deps, path, state); code != ExitSuccess {
			t.Fatalf("migrate: %d %s", code, stderr)
		}
		doc, err := credentials.ReadRouter(filepath.Join(state, "router.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Links) != 1 || doc.Links[0].Attempts != 1 ||
			len(doc.Links[0].Route) != 1 || doc.Links[0].Route[0].Provider != "go-b" {
			t.Fatalf("WAL selection not used: %+v", doc.Links)
		}
		report, _, ok, err := credentials.ReadConversionReport(state)
		if err != nil || !ok || report.FromVersion != 1 {
			t.Fatalf("report: %+v ok=%v err=%v", report, ok, err)
		}
		if !slicesEqual(syncs, []string{path + ".schema3.bak", filepath.Join(state, "accounts.json.v1.bak"), filepath.Join(state, credentials.ConversionReportName)}) {
			t.Fatalf("backup/report sync order: %v", syncs)
		}
		t09AssertDatabaseUnchanged(t, dbBefore, state)
		if accountsAfter, ok := t09SnapshotFile(t, filepath.Join(state, "accounts.json")); !ok {
			t.Fatal("accounts disappeared")
		} else {
			t09AssertFileUnchanged(t, filepath.Join(state, "accounts.json"), accountsBefore)
			if !bytes.Equal(accountsBefore.raw, accountsAfter.raw) {
				t.Fatal("accounts changed")
			}
		}
	})

	t.Run("config backup sync failure prevents every commit", func(t *testing.T) {
		path, state := t09Files(t)
		dbBefore := t09DatabaseSnapshot(t, state)
		accountsBefore, _ := t09SnapshotFile(t, filepath.Join(state, "accounts.json"))
		deps := cliDeps{
			migrationBackupSync: func(p string) error {
				if p == path+".schema3.bak" {
					return errT09("synthetic config backup sync failure")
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
			migrationReportEnsure: func(string, credentials.ConversionReport) error {
				t.Fatal("backup failure reached report writer")
				return nil
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "migration backup could not be created") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("config backup sync: %d %q %q", code, out, stderr)
		}
		if _, err := os.Lstat(filepath.Join(state, "router.json")); !os.IsNotExist(err) {
			t.Fatal("backup failure committed router")
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("backup failure changed config")
		}
		t09AssertDatabaseUnchanged(t, dbBefore, state)
		t09AssertFileUnchanged(t, filepath.Join(state, "accounts.json"), accountsBefore)
	})

	t.Run("v1 backup sync failure keeps the original", func(t *testing.T) {
		path, state := t09Files(t)
		legacy := t09LegacyRouter(t, path, state)
		raw := t09WriteRouter(t, filepath.Join(state, "router.json"), legacy)
		before, _ := t09SnapshotFile(t, filepath.Join(state, "router.json"))
		deps := cliDeps{
			migrationBackupSync: func(p string) error {
				if strings.Contains(filepath.Base(p), ".v1-") {
					return errT09("synthetic v1 backup sync failure")
				}
				return syncMigrationBackup(p)
			},
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("v1 backup failure reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
			migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
				t.Fatal("v1 backup failure reached config writer")
				return credentials.AccountWriteResult{}, nil
			},
			migrationReportEnsure: func(string, credentials.ConversionReport) error {
				t.Fatal("v1 backup failure reached report writer")
				return nil
			},
		}
		if code, out, stderr := t09Run(t, deps, path, state); code != ExitUnavailable || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("v1 backup sync: %d %q %q", code, out, stderr)
		}
		t09AssertFileUnchanged(t, filepath.Join(state, "router.json"), before)
		if !bytes.Equal(raw, before.raw) {
			t.Fatal("v1 source bytes changed")
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("v1 backup failure changed config")
		}
	})

	t.Run("report sync failure keeps the router uncommitted", func(t *testing.T) {
		path, state := t09Files(t)
		deps := cliDeps{
			migrationBackupSync: func(p string) error {
				if filepath.Base(p) == credentials.ConversionReportName {
					return errT09("synthetic report sync failure")
				}
				return syncMigrationBackup(p)
			},
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("report sync failure reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
			migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
				t.Fatal("report sync failure reached config writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "conversion report") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("report sync failure: %d %q %q", code, out, stderr)
		}
		if _, err := os.Lstat(filepath.Join(state, "router.json")); !os.IsNotExist(err) {
			t.Fatal("report sync failure committed router")
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("report sync failure changed config")
		}
	})

	t.Run("report failure keeps the router uncommitted and retries", func(t *testing.T) {
		path, state := t09Files(t)
		deps := cliDeps{
			migrationReportEnsure: func(string, credentials.ConversionReport) error {
				return errT09("synthetic report failure")
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "conversion report") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("report failure: %d %q %q", code, out, stderr)
		}
		if _, err := os.Lstat(filepath.Join(state, "router.json")); !os.IsNotExist(err) {
			t.Fatal("report failure committed router")
		}
		if _, err := os.Lstat(filepath.Join(state, credentials.ConversionReportName)); !os.IsNotExist(err) {
			t.Fatal("report failure wrote a report")
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("report failure changed config")
		}
		if code, _, stderr := t09Run(t, cliDeps{}, path, state); code != ExitSuccess {
			t.Fatalf("retry after report failure: %d %s", code, stderr)
		}
	})

	t.Run("router commit with unconfirmed durability keeps schema 3 and resumes", func(t *testing.T) {
		path, state := t09Files(t)
		legacy := t09LegacyRouter(t, path, state)
		c6, _ := t09Convert(t, legacy, nil)
		var committed credentials.RouterDocument
		deps := cliDeps{
			migrationRouterWrite: func(ctx context.Context, p string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				result, err := credentials.WriteRouterContext(ctx, p, doc)
				if err != nil {
					return result, err
				}
				committed = doc
				result.Warnings = append(result.Warnings, "accounts_directory_sync_failed")
				return result, nil
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "durability") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("router durability warning: %d %q %q", code, out, stderr)
		}
		if !migrationRoutersEqual(committed, c6) {
			t.Fatal("router committed a different candidate")
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("durability warning did not preserve schema 3 config")
		}
		routerPath := filepath.Join(state, "router.json")
		before, _ := t09SnapshotFile(t, routerPath)
		reportRaw := t09ReadOrFail(t, filepath.Join(state, credentials.ConversionReportName))
		syncs := []string{}
		retry := cliDeps{
			migrationBackupSync: func(p string) error {
				syncs = append(syncs, p)
				return syncMigrationBackup(p)
			},
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("durability retry reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		if code, _, stderr := t09Run(t, retry, path, state); code != ExitSuccess {
			t.Fatalf("durability retry: %d %s", code, stderr)
		}
		t09AssertFileUnchanged(t, routerPath, before)
		if !slicesContain(syncs, routerPath) {
			t.Fatalf("retry did not sync the resumed router: %v", syncs)
		}
		if got := t09ReadOrFail(t, filepath.Join(state, credentials.ConversionReportName)); !bytes.Equal(got, reportRaw) {
			t.Fatal("resume rewrote the conversion report")
		}
	})

	t.Run("config failure resumes a committed v6 router without rewrite", func(t *testing.T) {
		path, state := t09Files(t)
		deps := cliDeps{
			migrationConfigWrite: func(context.Context, string, []byte) (credentials.AccountWriteResult, error) {
				return credentials.AccountWriteResult{}, errT09("synthetic config commit failure")
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "schema 4 config") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("config failure: %d %q %q", code, out, stderr)
		}
		routerPath := filepath.Join(state, "router.json")
		if doc, err := credentials.ReadRouter(routerPath); err != nil || doc.Version != 6 {
			t.Fatalf("config failure router: %v", err)
		}
		before, _ := t09SnapshotFile(t, routerPath)
		retry := cliDeps{
			migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				t.Fatal("config retry reached router writer")
				return credentials.AccountWriteResult{}, nil
			},
		}
		if code, _, stderr := t09Run(t, retry, path, state); code != ExitSuccess {
			t.Fatalf("config retry: %d %s", code, stderr)
		}
		t09AssertFileUnchanged(t, routerPath, before)
		if _, err := loadRoutingConfig(path); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("config committed with a warning is reported accurately", func(t *testing.T) {
		path, state := t09Files(t)
		deps := cliDeps{
			migrationConfigWrite: func(ctx context.Context, p string, raw []byte) (credentials.AccountWriteResult, error) {
				result, err := credentials.WriteMigrationConfigContext(ctx, p, raw)
				if err != nil {
					return result, err
				}
				result.Warnings = append(result.Warnings, "accounts_directory_sync_failed")
				return result, nil
			},
		}
		code, out, stderr := t09Run(t, deps, path, state)
		if code != ExitSuccess || !strings.Contains(stderr, "durability") || !strings.Contains(stderr, "accounts_directory_sync_failed") {
			t.Fatalf("config warning: %d %q %q", code, out, stderr)
		}
		if strings.Contains(out, "migration complete") {
			t.Fatalf("warning path claimed durable completion: %q", out)
		}
		if _, err := loadRoutingConfig(path); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("v6 resume requires the original backups", func(t *testing.T) {
		path, state, _, _, _, _ := t09V6ResumeFiles(t, false)
		routerPath := filepath.Join(state, "router.json")
		before, _ := t09SnapshotFile(t, routerPath)
		code, out, stderr := t09Run(t, t09RefusalDeps(t), path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "backup could not be created") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("missing resume backups: %d %q %q", code, out, stderr)
		}
		t09AssertFileUnchanged(t, routerPath, before)
		if _, err := os.Lstat(path + ".schema3.bak"); !os.IsNotExist(err) {
			t.Fatal("v6 resume created a missing backup")
		}
	})

	t.Run("v6 resume rejects a leftover accounts backup without its source", func(t *testing.T) {
		path, state := t09Files(t)
		accountsPath := filepath.Join(state, "accounts.json")
		if err := os.WriteFile(accountsPath, []byte(`{"version":1,"accounts":[],"retired":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		legacy := t09LegacyRouter(t, path, state)
		c6, report := t09Convert(t, legacy, nil)
		routerPath := filepath.Join(state, "router.json")
		t09WriteRouter(t, routerPath, c6)
		t09WritePrivate(t, path+".schema3.bak", []byte(c1Legacy))
		if err := credentials.EnsureConversionReport(state, report); err != nil {
			t.Fatal(err)
		}
		t09WritePrivate(t, accountsPath+".v1.bak", []byte(c1LegacyAccounts))
		if err := os.Remove(accountsPath); err != nil {
			t.Fatal(err)
		}
		before, _ := t09SnapshotFile(t, routerPath)
		code, out, stderr := t09Run(t, t09ResumeFailDeps(t), path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "accounts migration backup") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("accounts source/backup mismatch: %d %q %q", code, out, stderr)
		}
		t09AssertFileUnchanged(t, routerPath, before)
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("accounts mismatch changed config")
		}
	})

	t.Run("v6 resume requires a matching report", func(t *testing.T) {
		for _, mode := range []string{"missing", "corrupt", "conflict"} {
			t.Run(mode, func(t *testing.T) {
				path, state := t09Files(t)
				legacy := t09LegacyRouter(t, path, state)
				c6, report := t09Convert(t, legacy, nil)
				t09WriteRouter(t, filepath.Join(state, "router.json"), c6)
				t09WritePrivate(t, path+".schema3.bak", []byte(c1Legacy))
				t09WritePrivate(t, filepath.Join(state, "accounts.json.v1.bak"), []byte(c1LegacyAccounts))
				reportPath := filepath.Join(state, credentials.ConversionReportName)
				if mode == "corrupt" {
					t09WritePrivate(t, reportPath, []byte("{"))
				}
				if mode == "conflict" {
					conflict := report
					conflict.Routes = map[string]credentials.ConvertedRoute{"build": {Attempts: 2}}
					if err := credentials.WriteConversionReport(state, conflict); err != nil {
						t.Fatal(err)
					}
				}
				beforeReport, reportExists := t09SnapshotFile(t, reportPath)
				routerPath := filepath.Join(state, "router.json")
				routerBefore, _ := t09SnapshotFile(t, routerPath)
				code, out, stderr := t09Run(t, t09ResumeFailDeps(t), path, state)
				if code == ExitSuccess || !strings.Contains(stderr, "report") || strings.Contains(out+stderr, "synthetic") {
					t.Fatalf("%s report: %d %q %q", mode, code, out, stderr)
				}
				t09AssertFileUnchanged(t, routerPath, routerBefore)
				if got, ok := t09SnapshotFile(t, reportPath); ok != reportExists || ok && !bytes.Equal(got.raw, beforeReport.raw) {
					t.Fatal("report check changed the report")
				}
				if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
					t.Fatal("report check changed config")
				}
			})
		}
	})

	t.Run("v6 resume validates any v1 backup", func(t *testing.T) {
		for _, mode := range []string{"valid", "wrong content", "wrong digest"} {
			t.Run(mode, func(t *testing.T) {
				path, state, legacy, _, _, _ := t09V6ResumeFiles(t, true)
				raw, err := json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				backup := t09RouterBackupName(filepath.Join(state, "router.json"), 1, raw)
				switch mode {
				case "valid":
					t09WritePrivate(t, backup, raw)
				case "wrong content":
					changed := bytes.Replace(raw, []byte(`"name":"Alpha"`), []byte(`"name":"Changed"`), 1)
					if bytes.Equal(raw, changed) {
						t.Fatal("backup fixture did not change")
					}
					t09WritePrivate(t, t09RouterBackupName(filepath.Join(state, "router.json"), 1, changed), changed)
				case "wrong digest":
					backup = strings.TrimSuffix(backup, ".bak")
					backup = backup[:len(backup)-12] + "000000000000.bak"
					t09WritePrivate(t, backup, raw)
				}
				deps := t09ResumeFailDeps(t)
				if mode == "valid" {
					deps = cliDeps{
						migrationRouterWrite: func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
							t.Fatal("valid v1 backup resume reached router writer")
							return credentials.AccountWriteResult{}, nil
						},
					}
				}
				code, out, stderr := t09Run(t, deps, path, state)
				if mode == "valid" {
					if code != ExitSuccess {
						t.Fatalf("valid v1 backup refused: %d %q %q", code, out, stderr)
					}
					if got := t09ReadOrFail(t, backup); !bytes.Equal(got, raw) {
						t.Fatal("valid backup bytes changed")
					}
					return
				}
				if code == ExitSuccess || strings.Contains(out+stderr, "synthetic") {
					t.Fatalf("%s v1 backup accepted: %d %q %q", mode, code, out, stderr)
				}
				if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
					t.Fatal("bad v1 backup changed config")
				}
			})
		}
	})

	t.Run("state lock failure writes nothing", func(t *testing.T) {
		path, state := t09Files(t)
		release, err := platform.AcquireLock(state)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		code, out, stderr := t09Run(t, t09RefusalDeps(t), path, state)
		if code != ExitUnavailable || !strings.Contains(stderr, "stop Core") || strings.Contains(out+stderr, "synthetic") {
			t.Fatalf("locked migrate: %d %q %q", code, out, stderr)
		}
		if got := t09ReadOrFail(t, path); string(got) != c1Legacy {
			t.Fatal("locked migrate changed config")
		}
		if _, err := os.Lstat(filepath.Join(state, "router.json")); !os.IsNotExist(err) {
			t.Fatal("locked migrate wrote router")
		}
	})
}

// Small local helpers keep the assertions independent of the production
// comparison under test.
type errT09 string

func (e errT09) Error() string { return string(e) }

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func slicesContain(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
