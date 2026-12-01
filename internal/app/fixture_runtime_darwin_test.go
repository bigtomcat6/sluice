//go:build darwin && lifecyclefixture

package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/platform"
)

func TestFixtureRuntimeEntriesNeverDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	e := cliEnv{deps: productionCLIDeps()}
	if _, err := e.runtimePaths(); err == nil {
		t.Error("tagged runtime selection fell through to ordinary HOME runtime")
	}
	if _, err := coreruntime.RuntimeTrustPolicy(platform.RuntimePaths{Root: filepath.Join(home, "missing")}); err == nil {
		t.Error("tagged trust fell back to production without binding")
	}
	var out, diagnostic strings.Builder
	if code := runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", filepath.Join(home, "Missing.app")}, &out, &diagnostic, productionCLIDeps()); code == ExitSuccess {
		t.Fatal("rootless bootstrap succeeded")
	}
	if _, err := os.Stat(filepath.Join(home, "Library", "Application Support", platform.AppDirNameDarwin, "runtime")); !os.IsNotExist(err) {
		t.Error("rootless bootstrap/selection created ordinary runtime directories")
	}
}

func TestFixtureDescribeNeedsNoRuntime(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	var out, diagnostic strings.Builder
	if code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &out, &diagnostic, productionCLIDeps()); code != ExitSuccess {
		t.Fatalf("describe=%d %s", code, diagnostic.String())
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(out.String()), &value); err != nil {
		t.Fatal(err)
	}
	if value["build_mode"] != "lifecyclefixture" {
		t.Fatal("describe omitted immutable fixture mode")
	}
}

func TestFixtureCoreIdentityNeverFallsBackForTaggedBytes(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	actual, err := productionCoreActualIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLifecycleSurfaceWithActualIdentity(path, actual, filepath.Join(t.TempDir(), "config"), t.TempDir(), 1, ""); err == nil {
		t.Fatal("tagged executable without valid runtime envelope fell back to custom Core identity")
	}
}
