//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
)

// buildRouterFile builds one real Go executable whose recorded main module and
// command package are the supplied paths. The execution gate reads those
// compiled facts; no manifest, file name or version string is accepted as
// evidence.
func buildRouterFile(t *testing.T, module, commandDir string) string {
	t.Helper()
	return buildRouterSourceFile(t, module, commandDir, "package main\n\nfunc main() {}\n")
}

func buildRouterSourceFile(t *testing.T, module, commandDir, source string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.25.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceDir := filepath.Join(dir, filepath.FromSlash(commandDir))
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "router")
	command := exec.Command("go", "build", "-trimpath", "-o", binary, "./"+commandDir)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build %s/%s runtime fixture: %v\n%s", module, commandDir, err, out)
	}
	return binary
}

// routerFixtureCache keeps the repeated manager/selection fixtures from
// rebuilding or re-signing the same tiny executable in every test.
var routerFixtureCache = map[string][]byte{}

func cachedRouterFixture(t *testing.T, key, module, commandDir string) []byte {
	t.Helper()
	if raw, ok := routerFixtureCache[key]; ok {
		return append([]byte(nil), raw...)
	}
	raw, err := os.ReadFile(buildRouterFile(t, module, commandDir))
	if err != nil {
		t.Fatal(err)
	}
	routerFixtureCache[key] = raw
	return append([]byte(nil), raw...)
}

func currentRouterSignedFixture(t *testing.T) []byte {
	t.Helper()
	return cachedRouterFixture(t, "current-signed", coreruntime.CoreModulePath, "cmd/sluice")
}

// currentRouterUnsignedFixture strips the linker's ad-hoc signature from the
// same build. The code digest is signature-normalized, so the pair keeps one
// code identity with different raw bytes, exactly like the release fixtures.
func currentRouterUnsignedFixture(t *testing.T) []byte {
	t.Helper()
	const key = "current-unsigned"
	if raw, ok := routerFixtureCache[key]; ok {
		return append([]byte(nil), raw...)
	}
	path := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(path, currentRouterSignedFixture(t), 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/usr/bin/codesign", "--remove-signature", path)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("strip runtime fixture signature: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	routerFixtureCache[key] = raw
	return append([]byte(nil), raw...)
}

func buildCurrentRouterFile(t *testing.T) string {
	t.Helper()
	return buildRouterFile(t, coreruntime.CoreModulePath, "cmd/sluice")
}

func buildLegacyRouterFile(t *testing.T) string {
	t.Helper()
	return buildRouterFile(t, coreruntime.LegacyCoreModulePath, "cmd/router")
}

func buildInterimRouterFile(t *testing.T) string {
	t.Helper()
	return buildRouterFile(t, coreruntime.CoreModulePath, "cmd/router")
}

// Long isolated CI TMPDIRs do not fit in a Darwin sockaddr_un. Only these
// synthetic fixtures need a short, separately owned temporary root.
func shortLayoutFixtureTMP(t *testing.T) {
	t.Helper()
	root, err := os.MkdirTemp("/private/tmp", "mr-layout-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("TMPDIR", root)
}

func TestExecutableLayoutRequiresFrozenDigest(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	candidate := stagePolicyCandidate(t, buildCurrentRouterFile(t), paths, strings.Repeat("8", 40), lifecycle.Pairing{})
	if err := coreruntime.VerifyExecutableLayout(candidate); err != nil {
		t.Fatal(err)
	}
	candidate.Build.BinarySHA256 = strings.Repeat("a", 64)
	if err := coreruntime.VerifyExecutableLayout(candidate); err == nil {
		t.Fatal("compiled layout accepted bytes that do not match the frozen build")
	}
}

// TestBuiltInToolRefusesUnverifiedCandidate keeps the visible failure for a
// candidate the private layout cannot prove. The successor of a verified copy
// is exercised by the launch tests below.
func TestBuiltInToolRefusesUnverifiedCandidate(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	if err := server.runToolEffect(ToolSpec{
		Kind: "init", CandidateID: "missing-candidate",
		ConfigPath: filepath.Join(t.TempDir(), "config.toml"), StateDir: t.TempDir(),
	}); !errors.Is(err, ErrProcessNotVerified) {
		t.Fatalf("tool must refuse an unverified candidate, got %v", err)
	}
}

func TestHandoffSuccessorRefusesUnverifiedCandidate(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, manifestDigest, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t, nil)
	opts.Paths = paths
	opts.Capabilities = managerFixtureCapabilities()
	server, _ := newTestServer(t, opts)
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("descriptor-exec"), AcceptedRevision: 7,
		SuccessorBuild: verified.Build, ManifestSHA256: manifestDigest,
	}
	if err := os.RemoveAll(filepath.Join(paths.VersionsDir, verified.Build.BuildID)); err != nil {
		t.Fatal(err)
	}
	if outcome, err := server.spawnSuccessor(binding); outcome != spawnOutcomeNotCreated || err == nil {
		t.Fatalf("successor must refuse a missing verified copy; got %v, %v", outcome, err)
	}
}

// TestHandoffSuccessorRefusesMismatchedBinding proves the frozen manifest/build
// binding is still the launch authority: a different build or manifest digest
// is refused before any process exists.
func TestHandoffSuccessorRefusesMismatchedBinding(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, manifestDigest, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	cases := map[string]HandoffBinding{
		"other build": {
			OperationID: opA, RequestDigest: digestFor("binding"), AcceptedRevision: 3,
			SuccessorBuild: testBuild(9), ManifestSHA256: manifestDigest,
		},
		"other manifest": {
			OperationID: opA, RequestDigest: digestFor("binding"), AcceptedRevision: 3,
			SuccessorBuild: verified.Build, ManifestSHA256: digestFor("other-manifest"),
		},
	}
	for name, binding := range cases {
		t.Run(name, func(t *testing.T) {
			if outcome, err := server.spawnSuccessor(binding); outcome != spawnOutcomeNotCreated || err == nil {
				t.Fatalf("spawn = %v, %v; want not_created", outcome, err)
			}
		})
	}
}

// TestMigratedHistoricalCandidateRemainsReadableButCannotStart pins the
// reviewer finding: a candidate retained by migration stays selectable and
// digest-verified, but neither the journal nor the published bytes change when
// its execution is refused.
func TestMigratedHistoricalCandidateRemainsReadableButCannotStart(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	legacy := stagePolicyCandidate(t, buildLegacyRouterFile(t), paths, strings.Repeat("3", 40), lifecycle.Pairing{})
	interim := stagePolicyCandidate(t, buildInterimRouterFile(t), paths, strings.Repeat("6", 40), lifecycle.Pairing{})
	current := stagePolicyCandidate(t, buildCurrentRouterFile(t), paths, strings.Repeat("4", 40), lifecycle.Pairing{})

	if _, _, err := coreruntime.LoadCandidate(legacy.Path); err != nil {
		t.Fatalf("cold read refused the retained candidate: %v", err)
	}
	if _, _, err := coreruntime.LoadCandidate(interim.Path); err != nil {
		t.Fatalf("cold read refused the transitional candidate: %v", err)
	}
	if _, _, err := coreruntime.LoadExecutableCandidate(current.Path); err != nil {
		t.Fatalf("current-module candidate refused execution: %v", err)
	}

	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("schema_version = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	seedServerJournal(t, server, func(j *Journal) {
		j.LaunchTarget = &lifecycle.LaunchTarget{
			ConfigPath: configPath, StateDir: stateDir,
			Source: "verified-app", CandidateID: legacy.CandidateID,
		}
	})
	beforeJournal, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	beforeManifest, err := os.ReadFile(legacy.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeBinary, err := os.ReadFile(legacy.Path)
	if err != nil {
		t.Fatal(err)
	}

	if err := server.startCandidateEffect(context.Background(), legacy.CandidateID); !errors.Is(err, ErrProcessNotVerified) {
		t.Fatalf("historical candidate start = %v, want refusal", err)
	}
	if opts.Host.StartCount() != 0 {
		t.Fatal("historical candidate reached the process host")
	}
	afterJournal, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil || !bytes.Equal(beforeJournal, afterJournal) {
		t.Fatalf("refusal changed the journal: %v", err)
	}
	afterManifest, err := os.ReadFile(legacy.ManifestPath)
	if err != nil || !bytes.Equal(beforeManifest, afterManifest) {
		t.Fatalf("refusal changed the manifest: %v", err)
	}
	afterBinary, err := os.ReadFile(legacy.Path)
	if err != nil || !bytes.Equal(beforeBinary, afterBinary) {
		t.Fatalf("refusal changed the candidate bytes: %v", err)
	}
	if _, _, err := coreruntime.LoadCandidate(legacy.Path); err != nil {
		t.Fatalf("refused candidate is no longer readable: %v", err)
	}
	raw, err := os.ReadFile(paths.ManagerLogPath)
	if err != nil || !strings.Contains(string(raw), "core_executable_layout_unsupported") {
		t.Fatalf("manager log lacks the layout refusal: %q %v", raw, err)
	}
}

// TestMigratedHistoricalCandidateExecutionPathsRefuse covers the other effects
// that would touch the renamed default layout: the built-in tool, the engine
// target loader and the manager successor spawn.
func TestMigratedHistoricalCandidateExecutionPathsRefuse(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	legacy := stagePolicyCandidate(t, buildLegacyRouterFile(t), paths, strings.Repeat("5", 40), lifecycle.Pairing{})
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("schema_version = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := server.runToolEffect(ToolSpec{
		Kind: "migrate", CandidateID: legacy.CandidateID,
		ConfigPath: configPath, StateDir: stateDir,
	}); !errors.Is(err, ErrProcessNotVerified) {
		t.Fatalf("built-in tool on historical candidate = %v, want refusal", err)
	}
	if _, err := loadVerifiedTarget(TargetRecord{
		CandidateID: legacy.CandidateID, Path: legacy.Path, ManifestPath: legacy.ManifestPath,
		Build: legacy.Build, Formats: legacy.Formats, AutoEligible: legacy.AutoEligible,
	}); err == nil {
		t.Fatal("engine target loader accepted a historical candidate")
	}

	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("layout-gate"), AcceptedRevision: 7,
		SuccessorBuild: legacy.Build, ManifestSHA256: digestFor("layout-manifest"),
	}
	outcome, err := server.spawnSuccessor(binding)
	if err == nil || outcome != spawnOutcomeNotCreated {
		t.Fatalf("successor spawn = %v, %v; want not_created refusal", outcome, err)
	}
}

// TestMigratedHistoricalCustomCandidateCannotExecute pins the custom rule at
// the execution boundary: the registration stays readable, but pre-rename
// Sluice bytes would still take the legacy default user lock, so they may
// not run.
func TestMigratedHistoricalCustomCandidateCannotExecute(t *testing.T) {
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	legacy := stageCustomRestartProof(t, buildLegacyRouterFile(t), paths)
	if _, _, err := coreruntime.LoadCandidate(legacy.Path); err != nil {
		t.Fatalf("custom registration is no longer readable: %v", err)
	}

	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("schema_version = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	seedServerJournal(t, server, func(j *Journal) {
		j.LaunchTarget = &lifecycle.LaunchTarget{
			ConfigPath: configPath, StateDir: stateDir,
			Source: "custom", CandidateID: legacy.CandidateID,
		}
	})
	if err := server.startCandidateEffect(context.Background(), legacy.CandidateID); !errors.Is(err, ErrProcessNotVerified) {
		t.Fatalf("historical custom start = %v, want refusal", err)
	}
	if opts.Host.StartCount() != 0 {
		t.Fatal("historical custom candidate reached the process host")
	}
}
