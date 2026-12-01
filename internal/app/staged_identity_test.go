//go:build darwin

package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func stagedCandidate(t *testing.T) (coreruntime.Candidate, platform.RuntimePaths, string) {
	t.Helper()
	deps, paths := superviseDeps(t)
	source, _ := superviseAppFixtureWithCapabilities(t, lifecycle.RuntimeCapabilities())
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, *deps.runtimeTrust)
	if err != nil {
		t.Fatal(err)
	}
	return candidate, paths, source
}

func actualIdentityForCandidate(t *testing.T, candidate coreruntime.Candidate) coreActualIdentity {
	t.Helper()
	raw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := coreruntime.DecodeManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	return coreActualIdentity{
		version:             manifest.Build.Version,
		commit:              manifest.Build.Commit,
		managerIPC:          manifest.ManagerIPC,
		control:             manifest.ControlContract,
		formats:             manifest.Formats,
		capabilities:        lifecycle.CoreMaintenanceCapabilities(),
		managerCapabilities: lifecycle.ManagerBuildCapabilities(),
	}
}

func TestCoreUsesVerifiedStagedRuntimeIdentity(t *testing.T) {
	candidate, paths, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	core := surface.core()
	if core.Build != candidate.Build || !core.Build.Official() {
		t.Fatalf("staged build identity not used: %+v", core.Build)
	}
	if core.Formats != candidate.Formats {
		t.Fatalf("staged formats not used: %+v", core.Formats)
	}
	manifestRaw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := coreruntime.DecodeManifest(manifestRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !sameStrings(core.Capabilities, lifecycle.CoreMaintenanceCapabilities()) {
		t.Fatalf("staged capabilities leaked the manager domain: %v", core.Capabilities)
	}
	if core.ControlContract != manifest.ControlContract {
		t.Fatalf("staged control contract not used: %+v", core.ControlContract)
	}
	if surface.launchFingerprint == "" {
		t.Fatal("staged identity has no launch fingerprint")
	}
	_ = paths
}

func TestCoreFallsBackOnChangedStagedManifest(t *testing.T) {
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	raw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["build"].(map[string]any)["binary_sha256"] = strings.Repeat("0", 64)
	changed, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate.ManifestPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	core := surface.core()
	if core.Build.Official() || !strings.HasPrefix(core.Build.BuildID, "custom-") {
		t.Fatalf("changed manifest produced formal build: %+v", core.Build)
	}
}

func TestCoreFallsBackOnChangedStagedBinary(t *testing.T) {
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	if err := os.WriteFile(candidate.Path, []byte("corrupt"), 0o700); err != nil {
		t.Fatal(err)
	}
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	if core := surface.core(); core.Build.Official() {
		t.Fatalf("changed staged binary produced formal build: %+v", core.Build)
	}
}

func TestCoreFallsBackOnUnsafeStagedPermissions(t *testing.T) {
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	if err := os.Chmod(candidate.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	if core := surface.core(); core.Build.Official() {
		t.Fatalf("unsafe staged permissions produced formal build: %+v", core.Build)
	}
}

func TestCoreKeepsCustomStagedBuildIneligible(t *testing.T) {
	deps, paths := superviseDeps(t)
	router := filepath.Join(t.TempDir(), "custom-router")
	raw, _ := superviseFixtureData(t)
	if err := os.WriteFile(router, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "settings.json")
	writeSuperviseJSON(t, settings, map[string]any{"schema_version": 1, "revision": "1", "router_path": router}, 0o600)
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	actual := actualIdentityForCandidate(t, candidate)
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	core := surface.core()
	if core.Build.Official() || core.Build.BuildID != candidate.Build.BuildID {
		t.Fatalf("custom staged build was treated as formal: %+v", core.Build)
	}
	_ = deps
}

func sameStrings(a, b []string) bool {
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

func changedManifestCore(t *testing.T, mutate func(map[string]any)) *lifecycleSurface {
	t.Helper()
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	raw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	changed, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate.ManifestPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	return surface
}

func TestCoreRejectsSemanticallyChangedManifestFields(t *testing.T) {
	cases := map[string]func(map[string]any){
		"version": func(doc map[string]any) {
			doc["build"].(map[string]any)["version"] = "9.9.9"
		},
		"format": func(doc map[string]any) {
			doc["formats"].(map[string]any)["router_json"] = "router-json-v999"
		},
		"migration ledger": func(doc map[string]any) {
			doc["formats"].(map[string]any)["migration_ledger_sha256"] = strings.Repeat("0", 64)
		},
		"manager IPC": func(doc map[string]any) {
			doc["manager_ipc"].(map[string]any)["minor"] = float64(1)
		},
		"extra capability": func(doc map[string]any) {
			doc["capabilities"] = append(doc["capabilities"].([]any), "manager_future_v9")
		},
		"missing capability": func(doc map[string]any) {
			caps := doc["capabilities"].([]any)
			doc["capabilities"] = caps[:len(caps)-1]
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			surface := changedManifestCore(t, mutate)
			core := surface.core()
			if core.Build.Official() || !strings.HasPrefix(core.Build.BuildID, "custom-") {
				t.Fatalf("semantic manifest change produced formal identity: %+v", core.Build)
			}
		})
	}
}

func TestCoreRejectsActualEmbeddedIdentityMismatch(t *testing.T) {
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	for name, mutate := range map[string]func(*coreActualIdentity){
		"version": func(a *coreActualIdentity) { a.version = "9.9.9" },
		"commit":  func(a *coreActualIdentity) { a.commit = strings.Repeat("b", 40) },
		"formats": func(a *coreActualIdentity) { a.formats.RouterJSON = "router-json-v999" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := actual
			mutate(&changed)
			surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, changed, "/tmp/cfg.toml", "/tmp/state", 123, "")
			if err != nil {
				t.Fatal(err)
			}
			if core := surface.core(); core.Build.Official() {
				t.Fatalf("actual identity mismatch produced formal build: %+v", core.Build)
			}
		})
	}
}
