//go:build darwin

package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// fixtureErrorCode is the stable failure token of an error produced by the
// existing coreruntime vocabulary. An untyped error is reported as "<opaque>"
// so a leaky message cannot masquerade as an approved code.
func fixtureErrorCode(err error) string {
	var stage *coreruntime.StageError
	if errors.As(err, &stage) {
		return stage.Code
	}
	var compat *coreruntime.CompatibilityError
	if errors.As(err, &compat) {
		return compat.Code
	}
	return "<opaque>"
}

func managerFixtureRouter(t *testing.T) []byte {
	t.Helper()
	return currentRouterSignedFixture(t)
}

// managerFixtureTrust is an explicit fixture-only signed-App identity. It
// prepares official fixtures without adding any production trust bypass.
func managerFixtureTrust() coreruntime.TrustPolicy {
	return coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
}

// managerFixtureCapabilities is the frozen three-token B₀ successor set.
func managerFixtureCapabilities() []string {
	return []string{
		lifecycle.CapabilityIdleStop,
		lifecycle.CapabilityActivate,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	}
}

// stageManagerFixture publishes one official manager candidate with explicit
// capabilities, reusing the existing staging owner rather than a second copy
// or hash implementation.
func stageManagerFixture(t *testing.T, paths platform.RuntimePaths, capabilities []string) coreruntime.Candidate {
	t.Helper()
	return stageManagerFixtureRouter(t, paths, capabilities, managerFixtureRouter(t))
}

// stageManagerFixtureRouter stages the supplied Core bytes as one verified
// manager copy. Callers that need a specific executable (the real argv
// launcher recorder) still go through the production staging and manifest
// policy instead of synthesising a manifest.
func stageManagerFixtureRouter(t *testing.T, paths platform.RuntimePaths, capabilities []string, router []byte) coreruntime.Candidate {
	t.Helper()
	code, err := coreruntime.CodeSHA256(strings.NewReader(string(router)))
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Manager Fixture 中文.app")
	for _, dir := range []string{
		filepath.Join(app, "Contents", "MacOS"),
		filepath.Join(app, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), router, 0o755); err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: "0.1.0", Commit: actualCommit, CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:      lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities:    capabilities,
		ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		Formats:         actualFormats(),
	}
	writeFixtureJSON(t, filepath.Join(app, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	writeFixtureJSON(t, filepath.Join(app, "Contents", "Resources", "release-build.json"), map[string]any{
		"version": "0.1.0", "commit": actualCommit, "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": actualCommit, "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("e", 64)},
		"toolchains":   map[string]string{},
	}, 0o644)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, managerFixtureTrust())
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func writeFixtureJSON(t *testing.T, path string, value any, mode os.FileMode) {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), mode); err != nil {
		t.Fatal(err)
	}
}

func readManifestBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := platform.ReadPrivateFile(path, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestVerifyManagerCandidateAcceptsVerifiedOfficialCopy(t *testing.T) {
	paths := testRuntime(t)
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	got, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatalf("verified official candidate rejected: %v", err)
	}
	if got != candidate {
		t.Fatalf("candidate drifted: %+v", got)
	}
	if manifest.Build != candidate.Build || !manifest.Build.Official() {
		t.Fatalf("manifest identity drifted: %+v", manifest.Build)
	}
	actual := digestOf(readManifestBytes(t, candidate.ManifestPath))
	if manifestSHA != actual {
		t.Fatalf("manifest digest %s, want actual bytes %s", manifestSHA, actual)
	}
	if manifestSHA == candidate.Build.BinarySHA256 {
		t.Fatal("manifest digest must not be the binary digest")
	}
	// The manifest digest is stable across an immediate re-read, so the value
	// used for a handoff binding is the bytes a peer can re-check.
	again, _, secondSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil || again != candidate || secondSHA != manifestSHA {
		t.Fatalf("second verification drifted: %v", err)
	}
}

func TestVerifyManagerCandidateRejectsCustomManager(t *testing.T) {
	paths := testRuntime(t)
	routerDir := filepath.Join(t.TempDir(), "custom source")
	if err := os.MkdirAll(routerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	routerPath := filepath.Join(routerDir, "router")
	if err := os.WriteFile(routerPath, managerFixtureRouter(t), 0o700); err != nil {
		t.Fatal(err)
	}
	settings, err := platform.CreatePrivateTemp(paths.Root, ".fixture-settings-*")
	if err != nil {
		t.Fatal(err)
	}
	settingsPath := settings.Name()
	t.Cleanup(func() { _ = os.Remove(settingsPath) })
	payload, err := json.Marshal(map[string]any{"schema_version": 1, "revision": "1", "router_path": routerPath})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := settings.Close(); err != nil {
		t.Fatal(err)
	}
	custom, err := coreruntime.StageCustom(context.Background(), settingsPath, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := VerifyManagerCandidate(paths, custom.Path); err == nil {
		t.Fatal("a custom candidate was accepted as a manager")
	} else if code := fixtureErrorCode(err); code != coreruntime.CodeCandidateInvalid {
		t.Fatalf("custom manager error = %v (%s)", err, code)
	}
}

func TestVerifyManagerCandidateRejectsCorruption(t *testing.T) {
	t.Run("binary bytes replaced", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		if err := os.WriteFile(candidate.Path, []byte("not the verified router"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
			t.Fatal("verified a candidate whose bytes changed")
		}
	})

	t.Run("manifest digest tampered", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		raw := readManifestBytes(t, candidate.ManifestPath)
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatal(err)
		}
		// Declaring different binary bytes than the file on disk is an internal
		// contradiction the existing digest re-verification must reject.
		build := manifest["build"].(map[string]any)
		build["binary_sha256"] = strings.Repeat("a", 64)
		replaced, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := platform.WritePrivateFile(candidate.ManifestPath+".new", replaced); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(candidate.ManifestPath+".new", candidate.ManifestPath); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
			t.Fatal("verified a manifest whose declared binary digest contradicts the file")
		}
	})

	t.Run("manifest bytes are hashed verbatim", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		_, _, before, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		raw := readManifestBytes(t, candidate.ManifestPath)
		// Re-encoding the same manifest keeps every decoded field identical but
		// changes the actual bytes. The primitive must report the new raw digest
		// so a handoff binding freezes the real file, never a canonical rewrite.
		var object map[string]any
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		reformatted, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if digestOf(reformatted) == digestOf(raw) {
			t.Fatal("fixture did not change the manifest bytes")
		}
		if err := platform.WritePrivateFile(candidate.ManifestPath+".new", reformatted); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(candidate.ManifestPath+".new", candidate.ManifestPath); err != nil {
			t.Fatal(err)
		}
		_, _, after, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatalf("reformatted but equivalent manifest rejected: %v", err)
		}
		if after != digestOf(reformatted) || after == before {
			t.Fatalf("manifest digest %s did not follow the actual bytes", after)
		}
	})

	t.Run("manifest unknown field", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		raw := readManifestBytes(t, candidate.ManifestPath)
		var object map[string]any
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		object["manifest_sha256"] = digestOf(raw)
		tampered, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if err := platform.WritePrivateFile(candidate.ManifestPath+".new", tampered); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(candidate.ManifestPath+".new", candidate.ManifestPath); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
			t.Fatal("accepted a manifest with an unknown field")
		}
	})
}

func TestVerifyManagerCandidateRejectsMissingSuccessorCapabilities(t *testing.T) {
	cases := map[string][]string{
		"missing handoff claim": {
			lifecycle.CapabilityIdleStop,
			lifecycle.CapabilityActivate,
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerOperationResultV1,
		},
		"missing result query": {
			lifecycle.CapabilityIdleStop,
			lifecycle.CapabilityActivate,
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerHandoffClaimV1,
		},
		"missing manager-owned custom": {
			lifecycle.CapabilityIdleStop,
			lifecycle.CapabilityActivate,
			lifecycle.CapabilityManagerHandoffClaimV1,
			lifecycle.CapabilityManagerOperationResultV1,
		},
		"only major one activate": {
			lifecycle.CapabilityIdleStop,
			lifecycle.CapabilityActivate,
		},
	}
	for name, capabilities := range cases {
		t.Run(name, func(t *testing.T) {
			paths := testRuntime(t)
			candidate := stageManagerFixture(t, paths, capabilities)
			_, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
			if err == nil {
				t.Fatal("accepted a successor without the frozen B₀ capabilities")
			}
			if code := fixtureErrorCode(err); code != coreruntime.CodeCapabilityMissing {
				t.Fatalf("capability error = %v (%s)", err, code)
			}
		})
	}
}

func TestVerifyManagerCandidateRejectsForeignLayout(t *testing.T) {
	t.Run("outside the selected versions directory", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		foreignRoot := filepath.Join(t.TempDir(), "other runtime")
		for _, dir := range []string{filepath.Join(foreignRoot, "versions", candidate.Build.BuildID), filepath.Join(foreignRoot, "logs")} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		foreignRouter := filepath.Join(foreignRoot, "versions", candidate.Build.BuildID, "router")
		if err := os.WriteFile(foreignRouter, managerFixtureRouter(t), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := platform.WritePrivateFile(filepath.Join(foreignRoot, "versions", candidate.Build.BuildID, "runtime-manifest.json"),
			readManifestBytes(t, candidate.ManifestPath)); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := VerifyManagerCandidate(paths, foreignRouter); err == nil {
			t.Fatal("verified a manager copy outside the selected runtime")
		}
	})

	t.Run("not a router executable", func(t *testing.T) {
		paths := testRuntime(t)
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		if _, _, _, err := VerifyManagerCandidate(paths, filepath.Dir(candidate.Path)); err == nil {
			t.Fatal("accepted a directory as the manager copy")
		}
	})

	t.Run("missing candidate", func(t *testing.T) {
		paths := testRuntime(t)
		missing := filepath.Join(paths.VersionsDir, strings.Repeat("d", 64), platform.CoreExecutableName)
		if _, _, _, err := VerifyManagerCandidate(paths, missing); err == nil {
			t.Fatal("accepted a missing manager copy")
		}
	})
}

func TestVerifyManagerCandidateRejectsUnsafeManifestPermissions(t *testing.T) {
	paths := testRuntime(t)
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	if err := os.Chmod(candidate.ManifestPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
		t.Fatal("accepted a manifest that is not private")
	}
}

// TestRunBoundStartRequiresVerifiedSuccessorCopy replaces the temporary
// "guard unavailable" placeholder. A bound run is now the real locked path, so
// the refusal it must demonstrate is identity: a copy that is not this runtime's
// verified private version of the frozen successor exits with zero effects.
func TestRunBoundStartRequiresVerifiedSuccessorCopy(t *testing.T) {
	opts := testOptions(t, nil)
	candidate := stageManagerFixture(t, opts.Paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(opts.Paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.HandoffBinding = &HandoffBinding{
		OperationID:      lifecycle.OperationID("0123456789abcdef0123456789abcdef"),
		RequestDigest:    strings.Repeat("ab", 32),
		AcceptedRevision: lifecycle.Revision(7),
		// Not the successor this process actually runs from.
		SuccessorBuild: testBuild(1),
		ManifestSHA256: manifestSHA,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Run(ctx, opts); !errors.Is(err, ErrHandoffStartupRefused) {
		t.Fatalf("bound run error = %v, want ErrHandoffStartupRefused", err)
	}
	for _, path := range []string{opts.Paths.ManagerStatePath, opts.Paths.ManagerSocketPath} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("refused bound run touched %s: %v", filepath.Base(path), statErr)
		}
	}
	// The manager lock was taken and released, never leaked.
	release, lockErr := platform.AcquireManagerLock(opts.Paths)
	if lockErr != nil {
		t.Fatalf("manager lock not released after refusal: %v", lockErr)
	}
	_ = release()
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatal("refused bound run produced a Core effect")
	}
}

// TestRunOrdinaryOptionsCarryVerifiedIdentity proves the new fields are inert
// for an unbound start: an ordinary run still takes the lock and serves.
func TestRunOrdinaryOptionsCarryVerifiedIdentity(t *testing.T) {
	opts := testOptions(t, nil)
	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	opts.ManagerPath = filepath.Join(opts.Paths.VersionsDir, "build", platform.CoreExecutableName)
	opts.ManifestSHA256 = strings.Repeat("ab", 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 1)
	go func() { errs <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-errs:
		t.Fatalf("ordinary run exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary run did not become ready")
	}
	cancel()
	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("ordinary run exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary run did not stop")
	}
}
