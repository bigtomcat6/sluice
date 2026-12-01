package app

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/platform"
)

func TestUpgradeRouterNoopOnV7(t *testing.T) {
	dir := t.TempDir()
	routerPath := filepath.Join(dir, "router.json")
	upgradeWriteFixture(t, routerPath, []byte(upgradeV4Fixture))
	if _, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape); err != nil {
		t.Fatalf("first upgrade: %v", err)
	}
	doc, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatalf("read v6: %v", err)
	}
	spec := credentials.RouterInstanceSpec{ContextLimit: 128000, OutputLimit: 8192, Tools: true}
	doc.Version = credentials.RouterVersionInstances
	doc.Providers[0].Models[0].Spec = &spec
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatalf("write v7: %v", err)
	}
	before, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	changed, err := upgradeRouterDocument(context.Background(), routerPath,
		upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
	if err != nil || changed {
		t.Fatalf("v7 upgrade must be a noop: changed=%v err=%v", changed, err)
	}
	after, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("v7 document changed during noop upgrade")
	}
	if backups := upgradeBackupFiles(t, dir); len(backups) != 1 {
		t.Fatalf("v7 noop wrote a backup: %v", backups)
	}
}
