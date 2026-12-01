//go:build darwin

package coreruntime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/platform"
)

// The acceptance runner builds these exact real tagged bytes offline. No
// fixture executable is launched by this test, nor is metadata a mode oracle.
func TestOrdinaryRejectsFixtureCompiledAppAndCustom(t *testing.T) {
	artifact := actualFixtureArtifact(t)
	raw, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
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
	t.Run("official shaped app cannot erase compiled fixture mode", func(t *testing.T) {
		app := appFixture(t, raw, code)
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, runtimePaths(t), testTrust()); err == nil {
			t.Fatal("ordinary Stage accepted actual lifecyclefixture bytes with ordinary release metadata")
		}
	})
	t.Run("ordinary cached manifest cannot erase compiled fixture mode", func(t *testing.T) {
		paths := runtimePaths(t)
		ordinary, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: appFixture(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256)}, paths, testTrust())
		if err != nil {
			t.Fatal(err)
		}
		metaRaw, err := os.ReadFile(ordinary.ManifestPath)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := coreruntime.DecodeManifest(metaRaw)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(raw)
		manifest.Build.BinarySHA256 = hex.EncodeToString(hash[:])
		manifest.Build.CodeSHA256 = code
		manifest.Build.BuildID = manifest.Build.Commit + "-" + manifest.Build.BinarySHA256
		dir := filepath.Join(paths.VersionsDir, manifest.Build.BuildID)
		if err := os.Rename(filepath.Dir(ordinary.Path), dir); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, platform.CoreExecutableName)
		if err := os.WriteFile(path, raw, 0700); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "runtime-manifest.json")
		writeJSON(t, manifestPath, manifest, 0600)
		candidate := ordinary
		candidate.Path = path
		candidate.ManifestPath = manifestPath
		candidate.CandidateID = manifest.Build.BuildID
		candidate.Build = manifest.Build
		if _, _, err := coreruntime.LoadCandidate(path); err == nil {
			t.Fatal("ordinary LoadCandidate accepted stripped fixture runtime")
		}
		if err := coreruntime.VerifyCandidate(candidate); err == nil {
			t.Fatal("ordinary VerifyCandidate accepted stripped fixture runtime")
		}
		inner, _ := json.Marshal(manifest)
		writeJSON(t, manifestPath, map[string]any{"schema_version": 1, "kind": "lifecycle_fixture_runtime", "test": true, "build_mode": "lifecyclefixture", "manifest": json.RawMessage(inner)}, 0600)
		if _, _, err := coreruntime.LoadCandidate(path); err == nil {
			t.Fatal("ordinary runtime accepted fixture envelope")
		}
	})
	t.Run("custom cannot erase compiled fixture mode", func(t *testing.T) {
		settings := filepath.Join(t.TempDir(), "settings.json")
		writeJSON(t, settings, map[string]any{"schema_version": 1, "revision": "1", "router_path": artifact}, 0600)
		if _, err := coreruntime.StageCustom(context.Background(), settings, runtimePaths(t)); err == nil {
			t.Fatal("ordinary custom staging accepted actual lifecyclefixture bytes")
		}
	})
}
