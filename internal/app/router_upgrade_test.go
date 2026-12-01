package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/store"
)

const upgradeV4Fixture = `{"version":4,
  "models":[{"id":"deepseek-v4.1-flash","context_limit":128000,"output_limit":8192}],
  "providers":[
    {"id":"opendesign2","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"},
     "models":[{"model":"deepseek-v4.1-flash"}]},
    {"id":"commandcode","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"},
     "models":[{"model":"deepseek-v4.1-flash"}]}
  ],
  "target_groups":[{"id":"tg1","name":"TG","timezone":"Asia/Shanghai",
    "members":["opendesign2","commandcode"],
    "rules":[{"id":"r1","name":"高峰","when":{"weekday":[1,2,3,4,5]},"target":"opendesign2"}],
    "default_target":"commandcode"}],
  "links":[{"id":"build","models":["deepseek-v4.1-flash"],"model":"deepseek-v4.1-flash",
    "target_group":"tg1",
    "failover":{"enabled":true,"providers":["opendesign2","commandcode"]}}],
  "retired":{"providers":[]}}`

func upgradeSelection(rows map[string]string) func(context.Context, string) (store.EndpointSelection, error) {
	return func(_ context.Context, endpoint string) (store.EndpointSelection, error) {
		if provider, ok := rows[endpoint]; ok {
			return store.EndpointSelection{EndpointID: endpoint, ProviderID: provider, Generation: 1}, nil
		}
		return store.EndpointSelection{}, errors.New("no saved endpoint selection")
	}
}

func upgradeNow() time.Time {
	now, err := time.Parse(time.RFC3339, "2026-11-05T10:00:00+08:00")
	if err != nil {
		panic(err)
	}
	return now
}

func upgradeWriteFixture(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := platform.WritePrivateFile(path, raw); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func upgradeBackupFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "router.json.v*.bak"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	return matches
}

func TestUpgradeRouterWritesBackupThenV6(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))

	changed, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(map[string]string{"build": "opendesign2"}), upgradeNow(), nil, upgradeValidateShape)
	if err != nil || !changed {
		t.Fatalf("upgrade: changed=%v err=%v", changed, err)
	}
	doc, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatalf("read upgraded: %v", err)
	}
	if doc.Version != 6 || len(doc.Schedules) != 1 || len(doc.Groups) != 1 {
		t.Fatalf("upgraded doc: version=%d schedules=%d groups=%d", doc.Version, len(doc.Schedules), len(doc.Groups))
	}
	if len(doc.Links) != 1 || doc.Links[0].Attempts != 2 || len(doc.Links[0].Route) != 3 {
		t.Fatalf("upgraded link: %+v", doc.Links[0])
	}
	if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	if _, raw, ok, err := credentials.ReadConversionReport(dir); err != nil || !ok || len(raw) == 0 {
		t.Fatalf("conversion report: ok=%v err=%v", ok, err)
	}
}

func TestUpgradeRouterNoopOnV6(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
	if _, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape); err != nil {
		t.Fatalf("first upgrade: %v", err)
	}
	before, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	changed, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
	if err != nil || changed {
		t.Fatalf("second upgrade must be a noop: changed=%v err=%v", changed, err)
	}
	after, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("v6 document changed during noop upgrade")
	}
}

func TestUpgradeRouterBackupNameHasDigest(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
	if _, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape); err != nil {
		t.Fatalf("first upgrade: %v", err)
	}
	first := upgradeBackupFiles(t, dir)
	if len(first) != 1 {
		t.Fatalf("first backups: %v", first)
	}

	variant := bytes.ReplaceAll([]byte(upgradeV4Fixture), []byte(`"name":"TG"`), []byte(`"name":"TG2"`))
	if bytes.Equal(variant, []byte(upgradeV4Fixture)) {
		t.Fatal("fixture variant must differ")
	}
	if err := os.Remove(routerPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	upgradeWriteFixture(t, routerPath, variant)
	if _, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape); err != nil {
		t.Fatalf("second upgrade must not fail on a different backup: %v", err)
	}
	second := upgradeBackupFiles(t, dir)
	if len(second) != 2 {
		t.Fatalf("second backups: %v", second)
	}
}

func TestUpgradeRouterWriteFailureKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
	before, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	changed, err := upgradeRouterDocument(ctx, routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
	if err == nil || changed {
		t.Fatalf("upgrade must fail on canceled context: changed=%v err=%v", changed, err)
	}
	after, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("original document changed despite write failure")
	}
	if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
		t.Fatalf("backups after failure: %v", backups)
	}
}
