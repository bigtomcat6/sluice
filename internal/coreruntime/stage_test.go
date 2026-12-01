//go:build darwin

package coreruntime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/privacy/pii/guardort"
)

func TestStageCandidateGuardMetadataFromSignedSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pair               byte
		badSeal, malformed bool
	}{
		{name: "old-to-new", pair: 1},
		{name: "new-to-different-new", pair: 2},
		{name: "new-to-legacy"},
		{name: "tampered-seal", pair: 2, badSeal: true},
		{name: "malformed-optional", pair: 2, malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := runtimePaths(t)
			source := guardStageAppFixture(t)
			var resource []byte
			if tc.pair != 0 {
				resource = addGuardPair(t, source, tc.pair)
				if tc.malformed {
					if err := os.Remove(filepath.Join(source, "Contents", "MacOS", guardort.RuntimeFileName)); err != nil {
						t.Fatal(err)
					}
				}
			}
			trust := testTrust()
			verify := trust.Verify
			trust.Verify = func(ctx context.Context, snapshot string) (coreruntime.SignatureIdentity, error) {
				if tc.badSeal {
					return coreruntime.SignatureIdentity{}, &coreruntime.StageError{Code: coreruntime.CodeSignatureInvalid}
				}
				if tc.pair != 0 {
					// The attachment must come from the authenticated copy, not this changed delivery path.
					if err := os.WriteFile(filepath.Join(source, "Contents", "Resources", guardort.ResourceName), []byte("changed"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				return verify(ctx, snapshot)
			}
			candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust)
			if tc.badSeal {
				var stage *coreruntime.StageError
				if !errors.As(err, &stage) || stage.Code != coreruntime.CodeSignatureInvalid {
					t.Fatalf("Stage: %v", err)
				}
				assertNoPublishedVersions(t, paths)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			attachment := filepath.Join(filepath.Dir(candidate.Path), guardort.AttachmentDirName)
			if tc.pair != 0 && !tc.malformed {
				got, err := os.ReadFile(filepath.Join(attachment, guardort.PinsName))
				if err != nil || string(got) != string(resource) {
					t.Fatalf("staged candidate resource missing or changed: %v", err)
				}
				if err := os.Remove(filepath.Join(attachment, guardort.RuntimeFileName)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Lstat(attachment); !os.IsNotExist(err) {
				t.Fatalf("unexpected attachment: %v", err)
			}
			if err := coreruntime.VerifyCandidate(candidate); err != nil {
				t.Fatalf("ORT damage revoked Core: %v", err)
			}
		})
	}
}

func guardStageAppFixture(t *testing.T) string {
	t.Helper()
	core := guardTestMachO(2, 0)
	return appFixture(t, core, fmt.Sprintf("%x", sha256.Sum256(core)))
}

func guardTestMachO(typ, variant byte) []byte {
	// Thin unsigned arm64 header, intentionally not runnable.
	raw := make([]byte, 33)
	copy(raw, []byte{0xcf, 0xfa, 0xed, 0xfe, 12, 0, 0, 1})
	raw[12], raw[32] = typ, variant
	return raw
}

func addGuardPair(t *testing.T, app string, variant byte) []byte {
	t.Helper()
	member := func(name string, typ byte, mode os.FileMode) map[string]any {
		raw := guardTestMachO(typ, variant)
		if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", name), raw, mode); err != nil {
			t.Fatal(err)
		}
		return map[string]any{"name": name, "size": len(raw), "code_sha256": fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	resource := map[string]any{"schema": "model-router/guard-ort/artifact/v1", "target": "darwin-arm64", "protocol": guardort.ProtocolVersion,
		"helper": member(guardort.HelperFileName, 2, 0o755), "dylib": member(guardort.RuntimeFileName, 6, 0o644)}
	path := filepath.Join(app, "Contents", "Resources", guardort.ResourceName)
	writeJSON(t, path, resource, 0o644)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestEnsureGuardAttachmentAuthenticatesSnapshotAndNeverOverwrites(t *testing.T) {
	paths := runtimePaths(t)
	source := guardStageAppFixture(t)
	ctx := context.Background()
	// An old updater staged only the Core, even though the supplying App has a pair.
	candidate, err := coreruntime.Stage(ctx, coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	resource := addGuardPair(t, source, 2)
	versionDir := filepath.Dir(candidate.Path)
	installed := filepath.Join(versionDir, guardort.AttachmentDirName, guardort.PinsName)
	trust := testTrust()
	verify := trust.Verify
	denied := true
	checks := 0
	trust.Verify = func(ctx context.Context, snapshot string) (coreruntime.SignatureIdentity, error) {
		checks++
		if snapshot == source || filepath.Dir(filepath.Dir(snapshot)) != paths.Root {
			t.Fatalf("verifier did not use private snapshot: %s", snapshot)
		}
		if denied {
			return coreruntime.SignatureIdentity{}, &coreruntime.StageError{Code: coreruntime.CodeSignatureInvalid}
		}
		return verify(ctx, snapshot)
	}
	repair := func() (bool, error) {
		return coreruntime.EnsureGuardAttachmentForTest(ctx, source, versionDir, candidate.Path, paths, trust)
	}
	if ok, err := repair(); ok || stageErrorCode(t, err) != coreruntime.CodeSignatureInvalid || checks != 1 {
		t.Fatalf("untrusted supplier: %v %v; verification calls: %d", ok, err, checks)
	}
	if _, err := os.Lstat(installed); !os.IsNotExist(err) {
		t.Fatalf("untrusted repair wrote pins: %v", err)
	}
	denied = false
	if ok, err := repair(); err != nil || !ok {
		t.Fatalf("trusted repair: %v %v", ok, err)
	}
	if got, err := os.ReadFile(installed); err != nil || string(got) != string(resource) {
		t.Fatalf("repair did not install sealed pins: %v", err)
	}
	if err := os.WriteFile(installed, []byte("invalid pins"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := repair(); ok || stageErrorCode(t, err) != coreruntime.CodeCandidateInvalid {
		t.Fatalf("corrupt repair: %v %v", ok, err)
	}
	if got, err := os.ReadFile(installed); err != nil || string(got) != "invalid pins" {
		t.Fatal("repair modified an existing attachment")
	}
	if err := coreruntime.VerifyCandidate(candidate); err != nil {
		t.Fatalf("Go-only candidate rejected: %v", err)
	}
}

func machoFixture(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "macho", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func formatsFixture(t *testing.T) lifecycle.FormatSet {
	t.Helper()
	var formats lifecycle.FormatSet
	if err := json.Unmarshal(manifestFixture(t, "formats.json"), &formats); err != nil {
		t.Fatal(err)
	}
	return formats
}

func testTrust() coreruntime.TrustPolicy {
	return coreruntime.TrustPolicy{
		BundleID: "local.sluice.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.sluice.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
}

// appFixture builds a private temporary signed-App-shaped source. Only files
// Stage reads are present; the verifier boundary stands in for a real
// Developer ID signature in non-signing tests.
func appFixture(t *testing.T, router []byte, codeHash string) string {
	t.Helper()
	return appFixtureWithCapabilities(t, router, codeHash, lifecycle.CoreMaintenanceCapabilities())
}

// appFixtureWithCapabilities lets a fixture declare the exact App contract
// capabilities it carries. Stage must copy that declaration byte-for-byte into
// the private manifest; it never adds or filters tokens.
func appFixtureWithCapabilities(t *testing.T, router []byte, codeHash string, capabilities []string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "中文 目录", "Sluice 应用.app")
	dirs := []string{
		filepath.Join(root, "Contents", "MacOS"),
		filepath.Join(root, "Contents", "Resources"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	routerPath := filepath.Join(root, "Contents", "MacOS", "router")
	if err := os.WriteFile(routerPath, router, 0o755); err != nil {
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
		Capabilities:  capabilities,
		ControlContract: lifecycle.ControlContract{
			Snapshot:      lifecycle.ControlSnapshotV1,
			Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: formatsFixture(t),
	}
	writeJSON(t, filepath.Join(root, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	release := map[string]any{
		"version":            "0.1.0",
		"commit":             testCommit,
		"binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{
			"status":       "passed",
			"commit":       testCommit,
			"source_clean": true,
		},
		"binaries": map[string]string{
			"router":     codeHash,
			"sluice-gui": strings.Repeat("b", 64),
		},
		"toolchains": map[string]string{},
	}
	writeJSON(t, filepath.Join(root, "Contents", "Resources", "release-build.json"), release, 0o644)
	return root
}

func writeJSON(t *testing.T, path string, value any, mode os.FileMode) {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), mode); err != nil {
		t.Fatal(err)
	}
}

func runtimePaths(t *testing.T) platform.RuntimePaths {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	paths, err := platform.ResolveRuntimePaths(t.TempDir(), filepath.Join(t.TempDir(), "私有 runtime 中文"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestStageExternalRegressionProof(t *testing.T) {
	for _, signatureValid := range []bool{true, false} {
		t.Run(fmt.Sprint(signatureValid), func(t *testing.T) {
			paths := runtimePaths(t)
			source := appFixture(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
			path := filepath.Join(source, "Contents", "Resources", "release-build.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var release map[string]any
			if err := json.Unmarshal(raw, &release); err != nil {
				t.Fatal(err)
			}
			release["verification"] = map[string]any{
				"status": "not_run", "scope": "external", "commit": testCommit,
				"source_clean": true, "gates": []any{},
			}
			writeJSON(t, path, release, 0o644)
			trust := testTrust()
			verified := false
			verify := trust.Verify
			trust.Verify = func(ctx context.Context, path string) (coreruntime.SignatureIdentity, error) {
				verified = true
				if !signatureValid {
					return coreruntime.SignatureIdentity{}, errors.New("refused")
				}
				return verify(ctx, path)
			}
			candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust)
			if !verified || (err == nil) != signatureValid {
				t.Fatalf("signature verified=%v, valid=%v, error=%v", verified, signatureValid, err)
			}
			if signatureValid && (!candidate.AutoEligible || candidate.Build.Commit != testCommit) {
				t.Fatalf("candidate identity changed: %+v", candidate)
			}
		})
	}
}

func TestStageImmutableSignedBytes(t *testing.T) {
	paths := runtimePaths(t)
	source := appFixture(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
	expectedRaw := fileSHA256(t, filepath.Join(source, "Contents", "MacOS", "router"))

	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Build.BinarySHA256 != expectedRaw || candidate.Build.CodeSHA256 != goldenSignedCodeSHA256 {
		t.Fatalf("digest identity mixed: %+v", candidate.Build)
	}
	if candidate.Build.BuildID != testCommit+"-"+expectedRaw {
		t.Fatalf("build id %q", candidate.Build.BuildID)
	}
	if candidate.CandidateID != candidate.Build.BuildID {
		t.Fatalf("candidate id %q", candidate.CandidateID)
	}
	if strings.HasPrefix(candidate.Path, source) || strings.HasPrefix(candidate.Path, filepath.Dir(source)) {
		t.Fatalf("runtime copy stayed inside the source app: %s", candidate.Path)
	}
	if filepath.Base(candidate.Path) != platform.CoreExecutableName || filepath.Dir(filepath.Dir(candidate.Path)) != paths.VersionsDir {
		t.Fatalf("candidate path %q not in a version directory", candidate.Path)
	}
	if info, err := os.Lstat(candidate.Path); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("candidate executable mode: %v %v", info, err)
	}
	if info, err := os.Lstat(candidate.ManifestPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("manifest mode: %v %v", info, err)
	}
	if got := fileSHA256(t, candidate.Path); got != expectedRaw {
		t.Fatalf("staged raw digest %s", got)
	}
	staged, err := os.ReadFile(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(staged) != string(machoFixture(t, "router-signed")) {
		t.Fatal("staged bytes differ from source bytes")
	}
	if err := coreruntime.VerifyCandidate(candidate); err != nil {
		t.Fatalf("verify candidate: %v", err)
	}

	// A fully matching existing version is reused after manager exit/reboot;
	// it is never rewritten.
	before := fileSHA256(t, candidate.Path)
	reused, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatalf("repeat stage did not reuse a matching version: %v", err)
	}
	if reused.Path != candidate.Path || reused.Build != candidate.Build || reused.ManifestPath != candidate.ManifestPath {
		t.Fatalf("repeat stage returned a different candidate: %+v", reused)
	}
	if after := fileSHA256(t, candidate.Path); after != before {
		t.Fatalf("existing version overwritten: %s -> %s", before, after)
	}
}

func TestStageCopiesDeclaredCapabilitiesUnchanged(t *testing.T) {
	paths := runtimePaths(t)
	declared := lifecycle.RuntimeCapabilities()
	source := appFixtureWithCapabilities(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256, declared)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := coreruntime.DecodeManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(manifest.Capabilities, declared) {
		t.Fatalf("staged capabilities = %v, want declared %v", manifest.Capabilities, declared)
	}
	if !manifest.AutoEligible {
		t.Fatal("official App staging lost auto eligibility")
	}

	customRouter := filepath.Join(t.TempDir(), "custom router")
	if err := os.WriteFile(customRouter, machoFixture(t, "router-unsigned"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "settings.json")
	writeJSON(t, settings, map[string]any{"schema_version": 1, "revision": "1", "router_path": customRouter}, 0o600)
	custom, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	customRaw, err := os.ReadFile(custom.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	customManifest, err := coreruntime.DecodeManifest(customRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(customManifest.Capabilities, []string{"custom"}) || customManifest.AutoEligible {
		t.Fatalf("custom staging declared coordination capabilities: %+v", customManifest)
	}
}

func TestStageReusesOnlyFullyMatchingExistingVersion(t *testing.T) {
	fresh := func(t *testing.T) (platform.RuntimePaths, string, coreruntime.Candidate) {
		t.Helper()
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
		candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
		if err != nil {
			t.Fatal(err)
		}
		return paths, source, candidate
	}

	t.Run("changed permissions", func(t *testing.T) {
		paths, source, candidate := fresh(t)
		if err := os.Chmod(candidate.Path, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("reused a version with unsafe executable permissions")
		}
		info, err := os.Lstat(candidate.Path)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("existing unsafe version was silently repaired: %v %v", info, err)
		}
	})

	t.Run("changed complete manifest", func(t *testing.T) {
		paths, source, candidate := fresh(t)
		raw, err := os.ReadFile(candidate.ManifestPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		capabilities := doc["capabilities"].([]any)
		doc["capabilities"] = append(capabilities, "custom")
		changed, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(candidate.ManifestPath, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("reused a version whose complete manifest changed")
		}
		stored, err := os.ReadFile(candidate.ManifestPath)
		if err != nil || string(stored) != string(changed) {
			t.Fatal("existing changed manifest was overwritten")
		}
	})

	t.Run("corrupt executable", func(t *testing.T) {
		paths, source, candidate := fresh(t)
		if err := os.WriteFile(candidate.Path, []byte("corrupt"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("reused a corrupted version")
		}
		stored, err := os.ReadFile(candidate.Path)
		if err != nil || string(stored) != "corrupt" {
			t.Fatal("existing corrupt version was overwritten")
		}
	})
}

func TestStageVerifiesPrivateSnapshotNotMutableSource(t *testing.T) {
	paths := runtimePaths(t)
	source := appFixture(t, machoFixture(t, "router-signed"), goldenSignedCodeSHA256)
	routerPath := filepath.Join(source, "Contents", "MacOS", "router")
	trust := testTrust()
	var verifierPath string
	trust.Verify = func(_ context.Context, path string) (coreruntime.SignatureIdentity, error) {
		verifierPath = path
		sourceInfo, err := os.Stat(source)
		if err != nil {
			t.Fatal(err)
		}
		verifiedInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(sourceInfo, verifiedInfo) {
			return coreruntime.SignatureIdentity{}, errors.New("verified the mutable source app")
		}
		snapshotRouter := filepath.Join(path, "Contents", "MacOS", "router")
		snapshotBytes, err := os.ReadFile(snapshotRouter)
		if err != nil || string(snapshotBytes) != string(machoFixture(t, "router-signed")) {
			t.Fatal("snapshot did not contain the signed source bytes")
		}
		// Replace the source during verification, then restore it, proving the
		// verified bytes and published bytes come from the same private snapshot.
		if err := os.WriteFile(routerPath, machoFixture(t, "router-unsigned"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(routerPath, machoFixture(t, "router-signed"), 0o755); err != nil {
			t.Fatal(err)
		}
		return coreruntime.SignatureIdentity{Identifier: "local.sluice.gui", TeamID: "TESTTEAM01"}, nil
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	if verifierPath == "" || strings.HasPrefix(verifierPath, source) {
		t.Fatalf("verifier path %q", verifierPath)
	}
	staged, err := os.ReadFile(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(staged) != string(machoFixture(t, "router-signed")) {
		t.Fatal("published bytes were not the verified signed bytes")
	}
	restored, err := os.ReadFile(routerPath)
	if err != nil || string(restored) != string(machoFixture(t, "router-signed")) {
		t.Fatal("source restore fixture drifted")
	}
}

func TestStageRejectsChangedSourceAndUnsafePaths(t *testing.T) {
	t.Run("escaping internal symlink", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		if err := os.Symlink("../../../../outside", filepath.Join(source, "Contents", "Resources", "escape")); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("accepted an escaping internal App symlink")
		}
		assertNoPublishedVersions(t, paths)
	})

	t.Run("internal relative symlink is snapshotted", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		if err := os.Symlink("../MacOS/router", filepath.Join(source, "Contents", "Resources", "router-link")); err != nil {
			t.Fatal(err)
		}
		trust := testTrust()
		trust.Verify = func(_ context.Context, path string) (coreruntime.SignatureIdentity, error) {
			link, err := os.Readlink(filepath.Join(path, "Contents", "Resources", "router-link"))
			if err != nil || link != "../MacOS/router" {
				t.Fatalf("internal symlink was not preserved: %q %v", link, err)
			}
			return coreruntime.SignatureIdentity{Identifier: "local.sluice.gui", TeamID: "TESTTEAM01"}, nil
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("source app symlink", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		link := filepath.Join(t.TempDir(), "linked.app")
		if err := os.Symlink(source, link); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: link}, paths, testTrust()); err == nil {
			t.Fatal("accepted a symlinked source app")
		}
		assertNoPublishedVersions(t, paths)
	})

	t.Run("unsafe source mode", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		if err := os.Chmod(filepath.Join(source, "Contents", "MacOS", "router"), 0o677); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("accepted a group/other-writable source executable")
		}
		assertNoPublishedVersions(t, paths)
	})

	t.Run("unsafe destination mode", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		if err := os.Chmod(paths.VersionsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust()); err == nil {
			t.Fatal("accepted a non-private versions directory")
		}
		if err := os.Chmod(paths.VersionsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		assertNoPublishedVersions(t, paths)
	})

	t.Run("disk failure publishes nothing", func(t *testing.T) {
		paths := runtimePaths(t)
		source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
		if err := os.Chmod(paths.VersionsDir, 0o500); err != nil {
			t.Fatal(err)
		}
		_, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
		if err := os.Chmod(paths.VersionsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil {
			t.Fatal("staged into a non-writable versions directory")
		}
		assertNoPublishedVersions(t, paths)
	})
}

func TestStageRejectsBundleTeamAndReleaseMismatch(t *testing.T) {
	paths := runtimePaths(t)
	source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
	trust := testTrust()
	trust.Verify = func(context.Context, string) (coreruntime.SignatureIdentity, error) {
		return coreruntime.SignatureIdentity{Identifier: "other.bundle", TeamID: "TESTTEAM01"}, nil
	}
	if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust); err == nil {
		t.Fatal("accepted a different bundle identifier")
	}
	trust = testTrust()
	trust.Verify = func(context.Context, string) (coreruntime.SignatureIdentity, error) {
		return coreruntime.SignatureIdentity{Identifier: "local.sluice.gui", TeamID: "OTHERTEAM1"}, nil
	}
	if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust); err == nil {
		t.Fatal("accepted a different team identifier")
	}
	assertNoPublishedVersions(t, paths)
}

func TestStageRejectsAdHocSameIdentityFixtureUnderSystemVerifier(t *testing.T) {
	paths := runtimePaths(t)
	source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
	plist := `<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>local.sluice.gui</string><key>CFBundleExecutable</key><string>router</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(source, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	// The system verifier is exercised against a fixture copy only. An ad-hoc
	// signature is real codesign verification, but it must never acquire
	// Developer ID or team trust from a development fixture.
	if out, err := exec.Command("/usr/bin/codesign", "--sign", "-", "--timestamp=none", source).CombinedOutput(); err != nil {
		t.Fatalf("ad-hoc fixture signing failed: %v %s", err, out)
	}
	trust := coreruntime.TrustPolicy{BundleID: "local.sluice.gui", TeamID: "TESTTEAM01"}
	if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust); err == nil {
		t.Fatal("system verifier trusted an unsigned fixture")
	}
	assertNoPublishedVersions(t, paths)
}

func TestStageCustomUsesPrivateCapturedSettings(t *testing.T) {
	paths := runtimePaths(t)
	router := filepath.Join(t.TempDir(), "自定义 router")
	if err := os.WriteFile(router, machoFixture(t, "router-unsigned"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := fileSHA256(t, router)
	settings := filepath.Join(t.TempDir(), "captured-settings.json")
	writeJSON(t, settings, map[string]any{
		"schema_version": 1,
		"revision":       "9007199254740993",
		"router_path":    router,
	}, 0o600)

	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.AutoEligible || !strings.HasPrefix(candidate.Build.BuildID, "custom-") ||
		candidate.Build.BinarySHA256 != raw || candidate.SettingsRevision != "9007199254740993" {
		t.Fatalf("custom candidate %+v", candidate)
	}
	if err := coreruntime.VerifyCandidate(candidate); err != nil {
		t.Fatalf("verify custom candidate: %v", err)
	}
	reused, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil || reused.Path != candidate.Path || reused.Build != candidate.Build {
		t.Fatalf("repeat custom registration did not reuse matching version: %+v %v", reused, err)
	}

	t.Run("settings must be private", func(t *testing.T) {
		if err := os.Chmod(settings, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := coreruntime.StageCustom(context.Background(), settings, runtimePaths(t)); err == nil {
			t.Fatal("accepted non-private captured settings")
		}
	})

	t.Run("unknown settings field", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "settings.json")
		writeJSON(t, bad, map[string]any{
			"schema_version": 1,
			"revision":       "1",
			"router_path":    router,
			"argv":           []string{"/bin/sh"},
		}, 0o600)
		if _, err := coreruntime.StageCustom(context.Background(), bad, runtimePaths(t)); err == nil {
			t.Fatal("accepted an arbitrary argv settings field")
		}
	})

	t.Run("custom source symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "linked-router")
		if err := os.Symlink(router, link); err != nil {
			t.Fatal(err)
		}
		settings := filepath.Join(t.TempDir(), "settings.json")
		writeJSON(t, settings, map[string]any{
			"schema_version": 1,
			"revision":       "1",
			"router_path":    link,
		}, 0o600)
		if _, err := coreruntime.StageCustom(context.Background(), settings, runtimePaths(t)); err == nil {
			t.Fatal("accepted a symlinked custom router")
		}
	})
}

func TestVerifyCandidateRejectsTamperingAndUnsafePath(t *testing.T) {
	paths := runtimePaths(t)
	source := appFixture(t, machoFixture(t, "router-unsigned"), goldenUnsignedCodeSHA256)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, testTrust())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate.Path, []byte("tampered"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := coreruntime.VerifyCandidate(candidate); err == nil {
		t.Fatal("verified a tampered candidate")
	}

	outside := candidate
	outside.Path = filepath.Join(t.TempDir(), candidate.Build.BuildID)
	outside.ManifestPath = filepath.Join(filepath.Dir(outside.Path), "runtime-manifest.json")
	if err := coreruntime.VerifyCandidate(outside); err == nil {
		t.Fatal("verified an out-of-layout candidate path")
	}
}

func assertNoPublishedVersions(t *testing.T, paths platform.RuntimePaths) {
	t.Helper()
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging left %d entries in versions", len(entries))
	}
}
