//go:build darwin

package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func describeCapabilities(t *testing.T) []string {
	t.Helper()
	deps, _ := superviseDeps(t)
	var stdout, stderr strings.Builder
	if code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, deps); code != ExitSuccess {
		t.Fatalf("describe = exit %d stderr %q", code, stderr.String())
	}
	var out struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &out); err != nil {
		t.Fatal(err)
	}
	return out.Capabilities
}

// TestSuperviseDescribeCoordination pins the release declaration seam: describe
// keeps the capability shape plus the approved compiled-mode field, from the
// single lifecycle source of truth.
func TestSuperviseDescribeCoordination(t *testing.T) {
	deps, _ := superviseDeps(t)
	var stdout, stderr strings.Builder
	if code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, deps); code != ExitSuccess {
		t.Fatalf("describe = exit %d stderr %q", code, stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &doc); err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{
		"build_mode", "build", "os", "arch", "min_system", "manager_ipc", "capabilities",
		"control_contract", "formats",
	}
	if len(doc) != len(wantKeys) {
		t.Fatalf("describe added or removed fields: %v", doc)
	}
	for _, key := range wantKeys {
		if _, ok := doc[key]; !ok {
			t.Fatalf("describe lost %q: %v", key, doc)
		}
	}
	if doc["build_mode"] != "production" && doc["build_mode"] != "lifecyclefixture" {
		t.Fatal("invalid compiled mode")
	}
	raw, err := json.Marshal(doc["capabilities"])
	if err != nil {
		t.Fatal(err)
	}
	var capabilities []string
	if err := json.Unmarshal(raw, &capabilities); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(capabilities, lifecycle.RuntimeCapabilities()) {
		t.Fatalf("describe capabilities = %v, want %v", capabilities, lifecycle.RuntimeCapabilities())
	}
}

// TestRuntimeCapabilityProducerReachesCore follows one declared set through the
// producer, signed App contract, Stage, private manifest and Core projection. A
// verified full manifest keeps formal identity while the HTTP lifecycle surface
// carries only the maintenance domain.
func TestRuntimeCapabilityProducerReachesCore(t *testing.T) {
	declared := describeCapabilities(t)
	source, _ := superviseAppFixtureWithCapabilities(t, declared)
	deps, paths := superviseDeps(t)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, *deps.runtimeTrust)
	if err != nil {
		t.Fatal(err)
	}
	manifestRaw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := coreruntime.DecodeManifest(manifestRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(manifest.Capabilities, declared) {
		t.Fatalf("staged manifest capabilities = %v, want declared %v", manifest.Capabilities, declared)
	}
	actual := actualIdentityForCandidate(t, candidate)
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	core := surface.core()
	if !core.Build.Official() {
		t.Fatalf("verified full manifest lost formal identity: %+v", core.Build)
	}
	if !reflect.DeepEqual(core.Capabilities, []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate}) {
		t.Fatalf("Core HTTP capabilities = %v, want maintenance only", core.Capabilities)
	}
}

// TestCoreRejectsFalseRuntimeCapabilities pins exact provenance: a manifest must
// declare the complete actually-implemented combination. Missing, unknown,
// substituted or duplicated tokens fall back to the conservative custom
// identity instead of being filtered into a formal one.
func TestCoreRejectsFalseRuntimeCapabilities(t *testing.T) {
	candidate, _, _ := stagedCandidate(t)
	actual := actualIdentityForCandidate(t, candidate)
	surface, err := newLifecycleSurfaceWithActualIdentity(candidate.Path, actual, "/tmp/cfg.toml", "/tmp/state", 123, "")
	if err != nil {
		t.Fatal(err)
	}
	core := surface.core()
	if !core.Build.Official() {
		t.Fatalf("complete manifest was not accepted: %+v", core.Build)
	}
	if !reflect.DeepEqual(core.Capabilities, lifecycle.CoreMaintenanceCapabilities()) {
		t.Fatalf("Core capabilities = %v, want %v", core.Capabilities, lifecycle.CoreMaintenanceCapabilities())
	}

	cases := map[string]func(map[string]any){
		"missing manager token": func(doc map[string]any) {
			caps := doc["capabilities"].([]any)
			kept := make([]any, 0, len(caps)-1)
			for _, value := range caps {
				if value != lifecycle.CapabilityManagerOperationResultV1 {
					kept = append(kept, value)
				}
			}
			doc["capabilities"] = kept
		},
		"unknown token": func(doc map[string]any) {
			doc["capabilities"] = append(doc["capabilities"].([]any), "manager_future_v9")
		},
		"false declaration": func(doc map[string]any) {
			caps := doc["capabilities"].([]any)
			for i, value := range caps {
				if value == lifecycle.CapabilityManagerOwnedCustomV1 {
					caps[i] = "manager_owned_custom_v999"
				}
			}
		},
		"maintenance only": func(doc map[string]any) {
			doc["capabilities"] = []any{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate}
		},
		"duplicate token": func(doc map[string]any) {
			doc["capabilities"] = append(doc["capabilities"].([]any), lifecycle.CapabilityForceStop)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changed := changedManifestCore(t, mutate).core()
			if changed.Build.Official() || !strings.HasPrefix(changed.Build.BuildID, "custom-") {
				t.Fatalf("false manifest produced formal identity: %+v", changed.Build)
			}
			if !reflect.DeepEqual(changed.Capabilities, lifecycle.CoreMaintenanceCapabilities()) {
				t.Fatalf("fallback capabilities = %v, want maintenance only", changed.Capabilities)
			}
		})
	}
}

// TestSuperviseRunOptionsUseVerifiedManifestCapabilities proves the manager run
// does not infer or inject a token: Options carry exactly the verified manifest
// declaration and the Server decides implementation and journal scope.
func TestSuperviseRunOptionsUseVerifiedManifestCapabilities(t *testing.T) {
	declared := []string{
		lifecycle.CapabilityIdleStop,
		lifecycle.CapabilityActivate,
		lifecycle.CapabilityManagerOwnedCustomV1,
	}
	candidate := coreruntime.Candidate{Build: lifecycle.Build{}}
	manifest := coreruntime.Manifest{Capabilities: declared}
	opts := superviseRunOptions(platform.RuntimePaths{}, candidate, manifest, "", nil, io.Discard, true)
	if !reflect.DeepEqual(opts.Capabilities, declared) {
		t.Fatalf("run capabilities = %v, want verified manifest %v", opts.Capabilities, declared)
	}
}
