package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

func TestServeUpgradesV4BeforeViewCompile(t *testing.T) {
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
	st, err := store.Open(filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "build", ProviderID: "opendesign2", Generation: 1, SelectedAtMS: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state,
		stdout: os.NewFile(0, os.DevNull), stderr: os.NewFile(0, os.DevNull), grace: time.Second,
		listen: net.Listen, newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{})}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("core shutdown timed out")
		}
	})
	waitForHealth(t, cfg.Server.DataAddr)

	upgraded, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatalf("read upgraded: %v", err)
	}
	if upgraded.Version != 6 || len(upgraded.Groups) != 1 || upgraded.Links[0].Attempts != 2 || len(upgraded.Links[0].Route) != 3 {
		t.Fatalf("upgraded doc: version=%d groups=%d link=%+v", upgraded.Version, len(upgraded.Groups), upgraded.Links[0])
	}
	for i, provider := range upgraded.Providers {
		if provider.Protocol != protocol.OpenAIChat {
			t.Fatalf("provider %d protocol = %q", i, provider.Protocol)
		}
	}
	backups, err := filepath.Glob(filepath.Join(state, "router.json.v4-*.bak"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups: %v err=%v", backups, err)
	}
	report, _, ok, err := credentials.ReadConversionReport(state)
	if err != nil || !ok || report.FromVersion != 4 {
		t.Fatalf("conversion report: ok=%v report=%+v err=%v", ok, report, err)
	}
}

func TestConfigGetIncludesConversionWhenReportExists(t *testing.T) {
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	report := credentials.ConversionReport{
		FromVersion: 4,
		ConvertedAt: time.Now().UTC(),
		Routes:      map[string]credentials.ConvertedRoute{"build": {Route: nil, Attempts: 1}},
	}
	if err := credentials.WriteConversionReport(filepath.Dir(path), report); err != nil {
		t.Fatalf("write report: %v", err)
	}
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	out, err := api.Get(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if out.Conversion == nil || out.Conversion.FromVersion != 4 {
		t.Fatalf("conversion: %+v", out.Conversion)
	}
	if _, ok := out.Conversion.Routes["build"]; !ok {
		t.Fatalf("conversion routes: %+v", out.Conversion.Routes)
	}
	if !strings.Contains(out.Revision, "") || out.Schedules == nil || out.Groups == nil {
		t.Fatalf("v5 shape missing: schedules=%v groups=%v", out.Schedules, out.Groups)
	}
}
