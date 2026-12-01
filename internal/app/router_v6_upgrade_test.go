package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

func upgradeValidateShape(doc credentials.RouterDocument) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = credentials.ParseRouter(raw)
	return err
}

func upgradeV5Document(t *testing.T) credentials.RouterDocument {
	t.Helper()
	doc, err := credentials.ParseRouter([]byte(upgradeV4Fixture))
	if err != nil {
		t.Fatalf("parse v4 fixture: %v", err)
	}
	converted, _, err := credentials.ConvertRouterToV5(doc, map[string]string{}, upgradeNow())
	if err != nil {
		t.Fatalf("convert fixture to v5: %v", err)
	}
	return converted
}

func upgradeMarshal(t *testing.T, doc credentials.RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func upgradeBackupName(routerPath string, version int, raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s.v%d-%s.bak", routerPath, version, hex.EncodeToString(sum[:])[:12])
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := platform.ReadPrivateFile(path, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed", filepath.Base(path))
	}
}

func TestRouterV6UpgradeConvertsLegacyThroughV5(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))

	validateCalls := 0
	validate := func(doc credentials.RouterDocument) error {
		validateCalls++
		if doc.Version != 6 {
			t.Fatalf("validator saw version %d", doc.Version)
		}
		return upgradeValidateShape(doc)
	}
	changed, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(map[string]string{"build": "opendesign2"}), upgradeNow(), nil, validate)
	if err != nil || !changed {
		t.Fatalf("upgrade: changed=%v err=%v", changed, err)
	}
	if validateCalls != 1 {
		t.Fatalf("validate calls = %d", validateCalls)
	}

	doc, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatalf("read upgraded: %v", err)
	}
	if doc.Version != 6 || len(doc.Schedules) != 1 || len(doc.Groups) != 1 {
		t.Fatalf("upgraded doc: version=%d schedules=%d groups=%d", doc.Version, len(doc.Schedules), len(doc.Groups))
	}
	for i, provider := range doc.Providers {
		if provider.Protocol != protocol.OpenAIChat {
			t.Fatalf("provider %d protocol = %q", i, provider.Protocol)
		}
	}
	if len(doc.Links) != 1 || doc.Links[0].Attempts != 2 || len(doc.Links[0].Route) != 3 || doc.Links[0].Model != "deepseek-v4.1-flash" {
		t.Fatalf("upgraded link: %+v", doc.Links[0])
	}

	backupPath := upgradeBackupName(routerPath, 4, []byte(upgradeV4Fixture))
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v", info.Mode().Perm())
	}
	assertFileBytes(t, backupPath, []byte(upgradeV4Fixture))
	if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}

	report, raw, ok, err := credentials.ReadConversionReport(dir)
	if err != nil || !ok || len(raw) == 0 {
		t.Fatalf("report: ok=%v err=%v", ok, err)
	}
	if report.FromVersion != 4 || !report.ConvertedAt.Equal(upgradeNow()) {
		t.Fatalf("report identity: %+v", report)
	}
	if route, ok := report.Routes["build"]; !ok || route.Attempts != 2 || len(route.Route) != 3 {
		t.Fatalf("report route: %+v", report.Routes["build"])
	}
}

func TestRouterV6UpgradeKeepsVerifiedSelection(t *testing.T) {
	legacy := func(t *testing.T) []byte {
		t.Helper()
		doc, err := credentials.ParseRouter([]byte(upgradeV4Fixture))
		if err != nil {
			t.Fatal(err)
		}
		doc.Version = 1
		doc.TargetGroups = nil
		doc.Links[0].TargetGroup = nil
		doc.Links[0].Failover = nil
		doc.Links[0].Providers = []string{"opendesign2", "commandcode"}
		return upgradeMarshal(t, doc)
	}

	t.Run("active selection becomes the first route card", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		upgradeWriteFixture(t, routerPath, legacy(t))
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(map[string]string{"build": "opendesign2"}), upgradeNow(), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("upgrade: changed=%v err=%v", changed, err)
		}
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Links) != 1 || doc.Links[0].Attempts != 1 ||
			len(doc.Links[0].Route) != 1 || doc.Links[0].Route[0].Provider != "opendesign2" {
			t.Fatalf("selection route: %+v", doc.Links[0])
		}
		report, _, ok, err := credentials.ReadConversionReport(dir)
		if err != nil || !ok {
			t.Fatalf("report: ok=%v err=%v", ok, err)
		}
		if route := report.Routes["build"]; route.Attempts != 1 || len(route.Route) != 1 || route.Route[0].Provider != "opendesign2" {
			t.Fatalf("report selection route: %+v", route)
		}
	})

	t.Run("selection without the model is ignored", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		upgradeWriteFixture(t, routerPath, legacy(t))
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(map[string]string{"build": "ghost"}), upgradeNow(), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("upgrade: changed=%v err=%v", changed, err)
		}
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Links) != 1 || doc.Links[0].Attempts != 1 || len(doc.Links[0].Route) != 0 {
			t.Fatalf("invalid selection route: %+v", doc.Links[0])
		}
	})
}

func TestRouterV6UpgradeV5Contract(t *testing.T) {
	t.Run("existing report stays byte identical", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		v5 := upgradeV5Document(t)
		ttl := 42
		v5.Providers[0].CacheTTLSeconds = &ttl
		raw := upgradeMarshal(t, v5)
		if bytes.Contains(raw, []byte(`"protocol"`)) {
			t.Fatalf("v5 fixture gained protocol: %s", raw)
		}
		upgradeWriteFixture(t, routerPath, raw)

		report := credentials.ConversionReport{
			FromVersion: 4,
			ConvertedAt: upgradeNow().Add(-time.Hour),
			Routes:      map[string]credentials.ConvertedRoute{"build": {Attempts: 2}},
		}
		if err := credentials.WriteConversionReport(dir, report); err != nil {
			t.Fatalf("write report: %v", err)
		}
		reportBefore := readReportRaw(t, dir)

		selectionCalls := 0
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			func(context.Context, string) (store.EndpointSelection, error) {
				selectionCalls++
				return store.EndpointSelection{}, errors.New("selection must not be read for v5")
			}, upgradeNow(), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("upgrade: changed=%v err=%v", changed, err)
		}
		if selectionCalls != 0 {
			t.Fatalf("v5 upgrade read selection %d times", selectionCalls)
		}
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil {
			t.Fatalf("read upgraded: %v", err)
		}
		if doc.Version != 6 || doc.Providers[0].Protocol != protocol.OpenAIChat || doc.Providers[0].CacheTTLSeconds == nil || *doc.Providers[0].CacheTTLSeconds != 42 {
			t.Fatalf("v5 conversion lost facts: %+v", doc.Providers[0])
		}
		if len(doc.Links) != 1 || doc.Links[0].Attempts != 2 || len(doc.Links[0].Route) != 3 || doc.Links[0].Model != "deepseek-v4.1-flash" {
			t.Fatalf("v5 conversion lost route: %+v", doc.Links[0])
		}
		if after := readReportRaw(t, dir); !bytes.Equal(reportBefore, after) {
			t.Fatal("v5 upgrade rewrote the existing conversion report")
		}
	})

	t.Run("missing report is not created", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := upgradeMarshal(t, upgradeV5Document(t))
		upgradeWriteFixture(t, routerPath, raw)
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("upgrade: changed=%v err=%v", changed, err)
		}
		if _, err := os.Stat(filepath.Join(dir, credentials.ConversionReportName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("v5 upgrade created a report: %v", err)
		}
		if backup := upgradeBackupName(routerPath, 5, raw); len(upgradeBackupFiles(t, dir)) != 1 {
			t.Fatalf("missing v5 backup %s", backup)
		}
	})

	t.Run("empty provider library stays an array", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		empty := credentials.RouterDocument{
			Version:   5,
			Models:    []credentials.RouterModel{},
			Providers: []credentials.RouterProvider{},
			Links:     []credentials.RouterLink{},
			Retired:   credentials.RouterRetired{Providers: []string{}},
		}
		raw := upgradeMarshal(t, empty)
		upgradeWriteFixture(t, routerPath, raw)
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("empty upgrade: changed=%v err=%v", changed, err)
		}
		written, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(written, []byte(`"providers":[]`)) {
			t.Fatalf("empty provider list became null: %s", written)
		}
	})
}

func TestRouterV6UpgradeBackupFence(t *testing.T) {
	t.Run("matching backup is reused and synced", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		backupPath := upgradeBackupName(routerPath, 4, raw)
		if err := platform.WritePrivateFile(backupPath, raw); err != nil {
			t.Fatalf("prewrite backup: %v", err)
		}
		syncCalls := 0
		syncBackup := func(path string) error {
			syncCalls++
			return syncMigrationBackup(path)
		}
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), syncBackup, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("upgrade: changed=%v err=%v", changed, err)
		}
		if syncCalls != 1 {
			t.Fatalf("backup sync calls = %d", syncCalls)
		}
		assertFileBytes(t, backupPath, raw)
	})

	t.Run("different backup stops", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		if err := platform.WritePrivateFile(upgradeBackupName(routerPath, 4, raw), []byte("different")); err != nil {
			t.Fatal(err)
		}
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("conflicting backup accepted: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
	})

	t.Run("symlink backup stops", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink permissions are not portable")
		}
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		target := filepath.Join(t.TempDir(), "decoy")
		if err := platform.WritePrivateFile(target, raw); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, upgradeBackupName(routerPath, 4, raw)); err != nil {
			t.Fatal(err)
		}
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("symlink backup accepted: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
	})

	t.Run("insecure backup stops", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("permission bits are not portable")
		}
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		backupPath := upgradeBackupName(routerPath, 4, raw)
		if err := platform.WritePrivateFile(backupPath, raw); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(backupPath, 0o644); err != nil {
			t.Fatal(err)
		}
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("insecure backup accepted: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
	})
}

func TestRouterV6UpgradeInterruptions(t *testing.T) {
	t.Run("backup sync failure keeps original and writes no report", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), func(string) error {
				return errors.New("backup sync cut")
			}, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("backup sync failure accepted: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
		if _, err := os.Stat(filepath.Join(dir, credentials.ConversionReportName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup sync failure wrote a report: %v", err)
		}
	})

	t.Run("pre-commit cancel keeps original and reuses backup and report", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		changed, err := upgradeRouterDocument(ctx, routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("cancelled upgrade: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
		backupPath := upgradeBackupName(routerPath, 4, raw)
		assertFileBytes(t, backupPath, raw)
		if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
			t.Fatalf("backups: %v", backups)
		}
		report, reportRaw, ok, err := credentials.ReadConversionReport(dir)
		if err != nil || !ok {
			t.Fatalf("report after cancel: ok=%v err=%v", ok, err)
		}
		if report.FromVersion != 4 || !report.ConvertedAt.Equal(upgradeNow()) {
			t.Fatalf("report identity: %+v", report)
		}

		changed, err = upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow().Add(time.Hour), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("retry: changed=%v err=%v", changed, err)
		}
		if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
			t.Fatalf("retry backups: %v", backups)
		}
		after, afterRaw, ok, err := credentials.ReadConversionReport(dir)
		if err != nil || !ok || !bytes.Equal(reportRaw, afterRaw) {
			t.Fatalf("retry report bytes changed: ok=%v err=%v", ok, err)
		}
		if !after.ConvertedAt.Equal(upgradeNow()) {
			t.Fatalf("retry report time = %v", after.ConvertedAt)
		}
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil || doc.Version != 6 {
			t.Fatalf("retry version: %d err=%v", doc.Version, err)
		}
	})

	t.Run("validation failure keeps original and writes no report", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)
		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, func(credentials.RouterDocument) error {
				return errors.New("candidate does not compile")
			})
		if err == nil || changed {
			t.Fatalf("invalid candidate accepted: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
		if _, err := os.Stat(filepath.Join(dir, credentials.ConversionReportName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("validation failure wrote a report: %v", err)
		}
	})

	t.Run("post-commit sync warning reports committed with unconfirmed durability", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
		oldWrite := routerUpgradeWrite
		routerUpgradeWrite = func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			result, err := credentials.WriteRouterContext(ctx, path, doc)
			if err != nil {
				return result, err
			}
			result.Warnings = append(result.Warnings, "accounts_directory_sync_failed")
			return result, nil
		}
		t.Cleanup(func() { routerUpgradeWrite = oldWrite })

		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if !changed || !errors.Is(err, errRouterUpgradeDurabilityUnconfirmed) {
			t.Fatalf("post-commit warning facts: changed=%v err=%v", changed, err)
		}
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil || doc.Version != 6 {
			t.Fatalf("committed document: version=%d err=%v", doc.Version, err)
		}
		routerBefore, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
		if err != nil {
			t.Fatal(err)
		}
		reportBefore := readReportRaw(t, dir)
		changed, err = upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow().Add(time.Hour), nil, upgradeValidateShape)
		if err != nil || changed {
			t.Fatalf("retry after unconfirmed warning: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, routerBefore)
		if after := readReportRaw(t, dir); !bytes.Equal(reportBefore, after) {
			t.Fatal("retry rewrote the conversion report")
		}
	})
}

func TestRouterV6UpgradeV6NoopAndCorruptFence(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
	if changed, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape); err != nil || !changed {
		t.Fatalf("initial upgrade: changed=%v err=%v", changed, err)
	}
	rawBefore := readReportRaw(t, dir)
	routerBefore, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatal(err)
	}
	backupsBefore := upgradeBackupFiles(t, dir)

	selectionCalls, validateCalls := 0, 0
	changed, err := upgradeRouterDocument(context.Background(), routerPath,
		func(context.Context, string) (store.EndpointSelection, error) {
			selectionCalls++
			return store.EndpointSelection{}, errors.New("v6 must not read selection")
		}, upgradeNow().Add(time.Hour), nil, func(credentials.RouterDocument) error {
			validateCalls++
			return nil
		})
	if err != nil || changed {
		t.Fatalf("v6 upgrade: changed=%v err=%v", changed, err)
	}
	if selectionCalls != 0 || validateCalls != 0 {
		t.Fatalf("v6 upgrade touched selection=%d validate=%d", selectionCalls, validateCalls)
	}
	assertFileBytes(t, routerPath, routerBefore)
	if after := readReportRaw(t, dir); !bytes.Equal(rawBefore, after) {
		t.Fatal("v6 restart rewrote report")
	}
	if after := upgradeBackupFiles(t, dir); len(after) != len(backupsBefore) {
		t.Fatalf("v6 restart backups: %v", after)
	}

	corrupt := []byte(`{"version":6,"models":[],"providers":[{"id":"p","preset":null,"auth":{"type":"api","key":"FAKE_ONLY"},"models":[]}],"links":[],"retired":{"providers":[]}}`)
	corruptDir := t.TempDir()
	corruptPath := filepath.Join(corruptDir, "router.json")
	upgradeWriteFixture(t, corruptPath, corrupt)
	changed, err = upgradeRouterDocument(context.Background(), corruptPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
	if err == nil || changed {
		t.Fatalf("corrupt v6 accepted: changed=%v err=%v", changed, err)
	}
	assertFileBytes(t, corruptPath, corrupt)
	if backups := upgradeBackupFiles(t, corruptDir); len(backups) != 0 {
		t.Fatalf("corrupt v6 backups: %v", backups)
	}
}

func readReportRaw(t *testing.T, dir string) []byte {
	t.Helper()
	_, raw, ok, err := credentials.ReadConversionReport(dir)
	if err != nil || !ok {
		t.Fatalf("read report: ok=%v err=%v", ok, err)
	}
	return raw
}
