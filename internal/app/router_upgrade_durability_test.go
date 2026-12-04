package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
)

func TestRouterV6UpgradeReportBarrier(t *testing.T) {
	t.Run("report failure keeps original and backup", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)

		oldEnsure := routerUpgradeReport
		routerUpgradeReport = func(dir string, report credentials.ConversionReport) error {
			if err := oldEnsure(dir, report); err != nil {
				return err
			}
			return errors.New("synthetic unconfirmed report durability")
		}
		t.Cleanup(func() { routerUpgradeReport = oldEnsure })
		oldWrite := routerUpgradeWrite
		routerUpgradeWrite = func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			t.Fatal("report barrier failure reached the router commit")
			return credentials.AccountWriteResult{}, nil
		}
		t.Cleanup(func() { routerUpgradeWrite = oldWrite })

		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("report barrier failure: changed=%v err=%v", changed, err)
		}
		assertFileBytes(t, routerPath, raw)
		assertFileBytes(t, upgradeBackupName(routerPath, 4, raw), raw)
		report, reportRaw, ok, err := credentials.ReadConversionReport(dir)
		if err != nil || !ok || len(reportRaw) == 0 || report.FromVersion != 4 {
			t.Fatalf("report facts: ok=%v report=%+v err=%v", ok, report, err)
		}
	})

	t.Run("report retry preserves report identity before commit", func(t *testing.T) {
		dir := t.TempDir()
		routerPath := filepath.Join(dir, "router.json")
		raw := []byte(upgradeV4Fixture)
		upgradeWriteFixture(t, routerPath, raw)

		doc, err := credentials.ParseRouter(raw)
		if err != nil {
			t.Fatal(err)
		}
		_, report, err := credentials.ConvertRouterToV5(doc, map[string]string{}, upgradeNow())
		if err != nil {
			t.Fatal(err)
		}
		if err := credentials.WriteConversionReport(dir, report); err != nil {
			t.Fatalf("seed report: %v", err)
		}
		rawBefore := readReportRaw(t, dir)

		failEnsure := true
		oldEnsure := routerUpgradeReport
		routerUpgradeReport = func(dir string, r credentials.ConversionReport) error {
			if failEnsure {
				return errors.New("synthetic unconfirmed report")
			}
			return oldEnsure(dir, r)
		}
		t.Cleanup(func() { routerUpgradeReport = oldEnsure })

		changed, err := upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow(), nil, upgradeValidateShape)
		if err == nil || changed {
			t.Fatalf("report barrier failure: changed=%v err=%v", changed, err)
		}
		if after := readReportRaw(t, dir); !bytes.Equal(rawBefore, after) {
			t.Fatal("report barrier failure rewrote the report")
		}
		assertFileBytes(t, routerPath, raw)

		failEnsure = false
		changed, err = upgradeRouterDocument(context.Background(), routerPath,
			upgradeSelection(nil), upgradeNow().Add(time.Hour), nil, upgradeValidateShape)
		if err != nil || !changed {
			t.Fatalf("retry: changed=%v err=%v", changed, err)
		}
		if after := readReportRaw(t, dir); !bytes.Equal(rawBefore, after) {
			t.Fatal("retry rewrote the conversion report")
		}
		read, _, ok, err := credentials.ReadConversionReport(dir)
		if err != nil || !ok || !read.ConvertedAt.Equal(report.ConvertedAt) {
			t.Fatalf("retry report identity: ok=%v report=%+v err=%v", ok, read, err)
		}
	})
}

func TestServeUpgradeDurabilityWarningIsNotCleanReady(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	routerPath := filepath.Join(state, "router.json")
	doc, err := credentials.ParseRouter([]byte(upgradeV4Fixture))
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatalf("write v4 fixture: %v", err)
	}

	oldWrite := routerUpgradeWrite
	routerUpgradeWrite = func(ctx context.Context, p string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
		result, err := credentials.WriteRouterContext(ctx, p, doc)
		if err != nil {
			return result, err
		}
		result.Warnings = append(result.Warnings, "accounts_directory_sync_failed")
		return result, nil
	}
	t.Cleanup(func() { routerUpgradeWrite = oldWrite })

	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state,
		stdout: io.Discard, stderr: &stderr, grace: time.Second,
		listen: net.Listen, newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{})}
	done := make(chan int, 1)
	go func() { done <- r.run(context.Background()) }()
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("exit code = %d, want %d", code, ExitUnavailable)
		}
	case <-time.After(coreWaitBudget(5 * time.Second)):
		t.Fatal("core stayed up after an unconfirmed router commit")
	}
	if output := stderr.String(); !strings.Contains(output, "committed but its durability is unconfirmed") {
		t.Fatalf("startup did not report the committed-but-unconfirmed fact: %q", output)
	}

	upgraded, err := credentials.ReadRouter(routerPath)
	if err != nil || upgraded.Version != 6 {
		t.Fatalf("committed router not preserved: version=%d err=%v", upgraded.Version, err)
	}
}
