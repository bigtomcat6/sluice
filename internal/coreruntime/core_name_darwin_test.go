//go:build darwin

package coreruntime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// coreAppFixture builds the signed-App shape Stage reads around one Core
// payload named exactly coreName. The release manifest uses releaseKey so a
// historical bundle can be tested without changing the payload identity.
func coreAppFixture(t *testing.T, coreName, releaseKey string, router []byte, codeHash string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "Core Name.app")
	for _, dir := range []string{
		filepath.Join(root, "Contents", "MacOS"),
		filepath.Join(root, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Contents", "MacOS", coreName), router, 0o755); err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1,
		Version:       "0.1.0",
		Commit:        testCommit,
		CodeSHA256:    codeHash,
		OS:            "darwin",
		Arch:          "arm64",
		MinSystem:     "26.0",
		ManagerIPC:    lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities:  lifecycle.CoreMaintenanceCapabilities(),
		ControlContract: lifecycle.ControlContract{
			Snapshot:      lifecycle.ControlSnapshotV1,
			Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: formatsFixture(t),
	}
	writeJSON(t, filepath.Join(root, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	writeJSON(t, filepath.Join(root, "Contents", "Resources", "release-build.json"), map[string]any{
		"version":            "0.1.0",
		"commit":             testCommit,
		"binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{
			"status":       "passed",
			"commit":       testCommit,
			"source_clean": true,
		},
		"binaries": map[string]string{
			releaseKey:         codeHash,
			"sluice-gui": strings.Repeat("b", 64),
		},
		"toolchains": map[string]string{},
	}, 0o644)
	return root
}

func stageErrorCode(t *testing.T, err error) string {
	t.Helper()
	var stage *coreruntime.StageError
	if !errors.As(err, &stage) || stage == nil {
		t.Fatalf("error %v is not a StageError", err)
	}
	return stage.Code
}

// TestStagePublishesCurrentCoreExecutableName pins that a current bundle is
// read by its new name and every new published copy uses that same name.
func TestStagePublishesCurrentCoreExecutableName(t *testing.T) {
	paths := runtimePaths(t)
	source := coreAppFixture(t, platform.CoreExecutableName, platform.CoreExecutableName,
		machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(candidate.Path) != platform.CoreExecutableName {
		t.Fatalf("published core name = %q, want %q", filepath.Base(candidate.Path), platform.CoreExecutableName)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new version carried a legacy payload: %v", err)
	}
	if _, _, err := coreruntime.LoadCandidate(candidate.Path); err != nil {
		t.Fatalf("load current copy: %v", err)
	}
}

// TestStageAcceptsHistoricalBundleName pins old-bundle cold start: the legacy
// bundle is readable, while the private copy still uses the current name.
func TestStageAcceptsHistoricalBundleName(t *testing.T) {
	paths := runtimePaths(t)
	source := coreAppFixture(t, platform.LegacyCoreExecutableName, platform.LegacyCoreExecutableName,
		machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatalf("legacy bundle refused: %v", err)
	}
	if filepath.Base(candidate.Path) != platform.CoreExecutableName {
		t.Fatalf("legacy bundle published %q, want %q", filepath.Base(candidate.Path), platform.CoreExecutableName)
	}
	if _, _, err := coreruntime.LoadCandidate(candidate.Path); err != nil {
		t.Fatalf("load copy published from a legacy bundle: %v", err)
	}
}

// TestStageRejectsAmbiguousCoreExecutables pins that one directory never holds
// both payload names, for either the source App or a published version.
func TestStageRejectsAmbiguousCoreExecutables(t *testing.T) {
	t.Run("source App", func(t *testing.T) {
		paths := runtimePaths(t)
		source := coreAppFixture(t, platform.CoreExecutableName, platform.CoreExecutableName,
			machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
		if err := os.WriteFile(filepath.Join(source, "Contents", "MacOS", platform.LegacyCoreExecutableName),
			machoFixture(t, "router-signed"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
		if code := stageErrorCode(t, err); code != coreruntime.CodeSourceInvalid {
			t.Fatalf("ambiguous source code = %q", code)
		}
	})

	t.Run("published version", func(t *testing.T) {
		paths := runtimePaths(t)
		source := coreAppFixture(t, platform.CoreExecutableName, platform.CoreExecutableName,
			machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
		candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
		if err != nil {
			t.Fatal(err)
		}
		legacy := filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)
		if err := os.WriteFile(legacy, machoFixture(t, "router-signed"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := coreruntime.LoadCandidate(candidate.Path); err == nil {
			t.Fatal("loaded a version that carries both core names")
		}
		if _, _, err := coreruntime.LoadCandidate(legacy); err == nil {
			t.Fatal("loaded the legacy sibling while the current payload is also present")
		}
		if err := coreruntime.VerifyCandidate(candidate); err == nil {
			t.Fatal("verified a version that carries both core names")
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("reused a version that carries both core names")
		}
	})
}

// TestLoadCandidateAcceptsHistoricalCopy pins that a private copy published by
// an older installation remains loadable and verifiable under the old name.
func TestLoadCandidateAcceptsHistoricalCopy(t *testing.T) {
	paths := runtimePaths(t)
	source := coreAppFixture(t, platform.LegacyCoreExecutableName, platform.LegacyCoreExecutableName,
		machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)
	if err := os.Rename(candidate.Path, legacy); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := coreruntime.LoadCandidate(legacy)
	if err != nil {
		t.Fatalf("load historical copy: %v", err)
	}
	if loaded.Path != legacy || filepath.Base(loaded.Path) != platform.LegacyCoreExecutableName {
		t.Fatalf("historical candidate path = %q", loaded.Path)
	}
	if err := coreruntime.VerifyCandidate(loaded); err != nil {
		t.Fatalf("verify historical copy: %v", err)
	}
	if _, _, err := coreruntime.LoadCandidate(candidate.Path); err == nil {
		t.Fatal("loaded the current name while only the historical copy exists")
	}
}
