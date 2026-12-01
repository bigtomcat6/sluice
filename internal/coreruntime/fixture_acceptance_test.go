//go:build darwin && lifecyclefixture

package coreruntime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/supervisor"
)

func fixtureHash(raw []byte) string { s := sha256.Sum256(raw); return hex.EncodeToString(s[:]) }

func TestFixtureEnvelope(t *testing.T) {
	artifact := actualFixtureArtifact(t)
	raw, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	version, commit, sourceSHA, dirty := fixtureArtifactFacts(t, artifact)
	if version == "" || len(commit) != 40 || len(sourceSHA) != 64 {
		t.Fatal("actual fixture compile provenance missing")
	}
	f, err := os.Open(artifact)
	if err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"stage-load-cache-manager", "stripped-envelope", "wrong-nonce", "lying-source", "wrong-config", "missing-pair-proof", "outside-app", "production-bytes", "sidecar-hardlink", "sidecar-unknown-field", "sidecar-missing-dirty"} {
		t.Run(scenario, func(t *testing.T) {
			trial, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(trial, 0700); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(trial, "home")
			state := filepath.Join(home, "state")
			if err := os.MkdirAll(state, 0700); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(home, "config.toml")
			if err := os.WriteFile(config, []byte("# synthetic; not served\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("ROUTER_TEST_INSTANCE", "1")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", filepath.Join(home, "runtime"))
			paths, err := platform.ResolveRuntimePaths(home, filepath.Join(home, "runtime"))
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(paths.Root)
			if err != nil {
				t.Fatal(err)
			}
			st := info.Sys().(*syscall.Stat_t)
			marker := map[string]any{"schema_version": 1, "test": true, "build_mode": "lifecyclefixture", "nonce": strings.Repeat("1", 32), "trial_root": trial, "home": home, "runtime_root": paths.Root, "config_path": config, "state_dir": state, "device": uint64(st.Dev), "inode": st.Ino, "uid": uint32(os.Getuid())}
			markerPath := filepath.Join(paths.Root, ".lifecycle-fixture.json")
			writeJSON(t, markerPath, marker, 0600)
			markerRaw, _ := os.ReadFile(markerPath)
			app := appFixture(t, raw, code)
			inside := filepath.Join(trial, "升级 Sluice.app")
			if err := os.Rename(app, inside); err != nil {
				t.Fatal(err)
			}
			app = inside
			resources := filepath.Join(app, "Contents", "Resources")
			contractPath := filepath.Join(resources, "core-runtime-contract.json")
			var contract map[string]any
			contractRaw, _ := os.ReadFile(contractPath)
			if err := json.Unmarshal(contractRaw, &contract); err != nil {
				t.Fatal(err)
			}
			contract["capabilities"] = lifecycle.RuntimeCapabilities()
			contract["version"] = version
			contract["commit"] = commit
			if scenario == "missing-pair-proof" {
				contract["pairing"] = map[string]any{"source_build_id": "missing-source", "evidence": strings.Repeat("d", 64)}
			}
			writeJSON(t, contractPath, contract, 0600)
			contractRaw, _ = os.ReadFile(contractPath)
			if err := os.Remove(filepath.Join(resources, "release-build.json")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "sluice-gui"), raw, 0700); err != nil {
				t.Fatal(err)
			}
			meta := map[string]any{"schema_version": 1, "kind": "lifecycle_fixture_app", "test": true, "build_mode": "lifecyclefixture", "binding_sha256": fixtureHash(markerRaw), "version": version, "source_commit": commit, "source_tree_sha256": sourceSHA, "source_dirty": dirty, "build_stamp": "actual-static-test", "router_sha256": fixtureHash(raw), "router_code_sha256": code, "gui_sha256": fixtureHash(raw), "contract_sha256": fixtureHash(contractRaw), "pairing_sha256": ""}
			if scenario == "lying-source" {
				meta["source_tree_sha256"] = strings.Repeat("0", 64)
			}
			if scenario == "missing-pair-proof" {
				meta["pairing_sha256"] = strings.Repeat("d", 64)
			}
			if scenario == "sidecar-unknown-field" {
				meta["verification"] = "passed"
			}
			if scenario == "sidecar-missing-dirty" {
				delete(meta, "source_dirty")
			}
			writeJSON(t, filepath.Join(resources, "lifecycle-fixture-build.json"), meta, 0600)
			if scenario == "sidecar-hardlink" {
				if err := os.Link(filepath.Join(resources, "lifecycle-fixture-build.json"), filepath.Join(resources, "metadata-alias")); err != nil {
					t.Fatal(err)
				}
			}

			for label, path := range map[string]string{"trial": trial, "home": home, "runtime": paths.Root, "state": state} {
				if err := platform.VerifyRuntimeDir(path); err != nil {
					info, _ := os.Stat(path)
					t.Fatalf("fixture setup %s mode=%v: %v", label, info.Mode(), err)
				}
			}
			trust, err := coreruntime.RuntimeTrustPolicy(paths)
			if err != nil {
				t.Fatalf("trust: %v (%v)", err, errors.Unwrap(err))
			}
			if scenario == "outside-app" {
				outside := filepath.Join(t.TempDir(), "Outside.app")
				if err := os.Rename(app, outside); err != nil {
					t.Fatal(err)
				}
				app = outside
			}
			if scenario == "production-bytes" {
				if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), machoFixture(t, "router-signed"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, trust)
			if scenario == "lying-source" || scenario == "missing-pair-proof" || scenario == "outside-app" || scenario == "production-bytes" || strings.HasPrefix(scenario, "sidecar-") {
				if err == nil {
					t.Fatal("invalid fixture provenance accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			loaded, manifest, err := coreruntime.LoadCandidate(candidate.Path)
			if err != nil || loaded.Build != candidate.Build {
				t.Fatalf("load: %v", err)
			}
			envelope, err := os.ReadFile(candidate.ManifestPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := coreruntime.DecodeManifest(envelope); err == nil {
				t.Fatal("ordinary decoder accepted fixture envelope")
			}
			if _, _, _, err := supervisor.VerifyManagerCandidate(paths, candidate.Path); err != nil {
				t.Fatalf("manager verification lost fixture context: %v", err)
			}
			if scenario == "stripped-envelope" {
				writeJSON(t, candidate.ManifestPath, manifest, 0600)
			}
			if scenario == "wrong-nonce" {
				marker["nonce"] = strings.Repeat("2", 32)
				writeJSON(t, markerPath, marker, 0600)
			}
			if scenario == "wrong-config" {
				t.Setenv("ROUTER_TEST_RUNTIME_ROOT", filepath.Join(home, "other"))
			}
			if scenario != "stage-load-cache-manager" {
				if _, _, err := coreruntime.LoadCandidate(candidate.Path); err == nil {
					t.Fatal("lost context/stripped envelope accepted")
				}
				if err := coreruntime.VerifyCandidate(candidate); err == nil {
					t.Fatal("VerifyCandidate bypassed context")
				}
				return
			}
			srv, err := supervisor.NewServer(supervisor.Options{Paths: paths, Build: candidate.Build, ManagerIPC: manifest.ManagerIPC, Capabilities: manifest.Capabilities, Test: true})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			revision := lifecycle.Revision(0)
			request := lifecycle.Request{V: 1, ID: lifecycle.OperationID(strings.Repeat("a", 32)), Method: lifecycle.MethodPrepareCandidate, ExpectedRevision: &revision, Payload: &lifecycle.PrepareCandidatePayload{SourceApp: app}}
			response := srv.Handle(context.Background(), request)
			if response.Error != nil {
				t.Fatalf("prepare accepted: %+v", response.Error)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.WaitWorkers(ctx); err != nil {
				t.Fatal(err)
			}
			statusReply := srv.Handle(ctx, lifecycle.Request{V: 1, ID: lifecycle.OperationID(strings.Repeat("b", 32)), Method: lifecycle.MethodStatus, Payload: &lifecycle.StatusPayload{}})
			status, ok := statusReply.Result.(*lifecycle.StatusResult)
			if !ok || status.Status.Candidate == nil || status.Status.Candidate.Build != candidate.Build {
				t.Fatalf("manager prepare lost fixture trust: %+v", statusReply)
			}
			again, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, trust)
			if err != nil || again.Build != candidate.Build {
				t.Fatalf("reuse: %v", err)
			}
			if err := coreruntime.ValidateFixtureCorePaths(config, state); err != nil {
				t.Fatal(err)
			}
			if err := coreruntime.ValidateFixtureCorePaths(config, home); err == nil {
				t.Fatal("wrong Core state accepted")
			}
			selected, active, err := coreruntime.FixtureRuntimePaths()
			if err != nil || !active || selected.Root != paths.Root {
				t.Fatalf("runtime selection: %v", err)
			}
		})
	}
}
