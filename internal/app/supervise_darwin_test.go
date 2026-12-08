//go:build darwin

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// superviseRouterFixture caches one real Go executable with the current module
// and command package. Supervise execution now requires those compiled facts,
// so a generic Mach-O fixture can no longer stand in for a startable manager.
var superviseRouterFixture []byte

func buildSuperviseRouterFixture(t *testing.T) []byte {
	t.Helper()
	if superviseRouterFixture != nil {
		return append([]byte(nil), superviseRouterFixture...)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module sluice\n\ngo 1.25.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceDir := filepath.Join(dir, "cmd", "sluice")
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "router")
	command := exec.Command("go", "build", "-trimpath", "-o", binary, "./cmd/sluice")
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build supervise runtime fixture: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	superviseRouterFixture = raw
	return append([]byte(nil), raw...)
}

func superviseFixtureData(t *testing.T) ([]byte, lifecycle.FormatSet) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	base := filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle")
	router := buildSuperviseRouterFixture(t)
	var formats lifecycle.FormatSet
	raw, err := os.ReadFile(filepath.Join(base, "manifests", "formats.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &formats); err != nil {
		t.Fatal(err)
	}
	return router, formats
}

func superviseAppFixture(t *testing.T) (string, []byte) {
	t.Helper()
	return superviseAppFixtureWithCapabilities(t, []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate})
}

// superviseAppFixtureWithCapabilities stages one official fixture App with an
// explicit capability list, so a successor-manager fixture can declare the
// frozen B₀ set without any production trust bypass.
func superviseAppFixtureWithCapabilities(t *testing.T, capabilities []string) (string, []byte) {
	t.Helper()
	router, _ := superviseFixtureData(t)
	root := filepath.Join(t.TempDir(), "中文 App 空格.app")
	for _, dir := range []string{
		filepath.Join(root, "Contents", "MacOS"),
		filepath.Join(root, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	routerPath := filepath.Join(root, "Contents", "MacOS", "router")
	if err := os.WriteFile(routerPath, router, 0o755); err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(bytes.NewReader(router))
	if err != nil {
		t.Fatal(err)
	}
	_, formats := superviseFixtureData(t)
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: "0.1.0", Commit: strings.Repeat("a", 40), CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: capabilities,
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: formats,
	}
	writeSuperviseJSON(t, filepath.Join(root, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	writeSuperviseJSON(t, filepath.Join(root, "Contents", "Resources", "release-build.json"), map[string]any{
		"version": "0.1.0", "commit": strings.Repeat("a", 40), "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": strings.Repeat("a", 40), "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("b", 64)},
		"toolchains":   map[string]string{},
	}, 0o644)
	return root, router
}

func writeSuperviseJSON(t *testing.T, path string, value any, mode os.FileMode) {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), mode); err != nil {
		t.Fatal(err)
	}
}

// superviseManifestDigest hashes the manifest bytes actually on disk, so a test
// compares against the real manifest identity instead of a re-encoded value.
func superviseManifestDigest(t *testing.T, path string) string {
	t.Helper()
	raw, err := platform.ReadPrivateFile(path, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func superviseDeps(t *testing.T) (cliDeps, platform.RuntimePaths) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	paths, err := platform.ResolveRuntimePaths(home, filepath.Join(t.TempDir(), "worker runtime 中文"))
	if err != nil {
		t.Fatal(err)
	}
	deps := productionCLIDeps()
	deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
	deps.runtimeTrust = &coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	return deps, paths
}

func TestSuperviseBootstrap(t *testing.T) {
	deps, paths := superviseDeps(t)
	source, _ := superviseAppFixture(t)
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", source}, &stdout, &stderr, deps)
	if code != ExitSuccess {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	var candidate coreruntime.Candidate
	if err := json.Unmarshal([]byte(stdout.String()), &candidate); err != nil {
		t.Fatal(err)
	}
	if candidate.Build.BinarySHA256 == "" || !strings.HasPrefix(candidate.Path, paths.VersionsDir) {
		t.Fatalf("candidate %+v", candidate)
	}
	if _, err := os.Stat(filepath.Join(candidate.Path)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), source) {
		t.Fatal("error output leaked the source path")
	}
	// Bootstrap describes an already staged, reverified copy; it must not start
	// any Core process or require a config file.
	if _, err := os.Stat(filepath.Join(paths.Root, "instance.json")); err == nil {
		t.Fatal("bootstrap touched Core instance state")
	}
}

func TestSuperviseBoundRunDerivesSuccessorIdentityFromVerifiedCopy(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	paths, err := platform.ResolveRuntimePaths(home, filepath.Join(t.TempDir(), "bound runtime 中文"))
	if err != nil {
		t.Fatal(err)
	}
	source, _ := superviseAppFixtureWithCapabilities(t, []string{
		lifecycle.CapabilityIdleStop,
		lifecycle.CapabilityActivate,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	})
	trust := coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := superviseManifestDigest(t, candidate.ManifestPath)
	opts, err := boundSuperviseRunOptions(paths, candidate.Path, superviseRunHandoff{
		OperationID:      lifecycle.OperationID(testHandoffID),
		RequestDigest:    testHandoffDigest,
		AcceptedRevision: lifecycle.Revision(7),
	}, io.Discard, true)
	if err != nil {
		t.Fatal(err)
	}
	if opts.ManagerPath != candidate.Path || opts.Build != candidate.Build {
		t.Fatalf("successor identity not derived from the verified copy: %+v", opts)
	}
	if opts.ManifestSHA256 != manifestSHA {
		t.Fatalf("manifest digest = %q, want actual bytes %q", opts.ManifestSHA256, manifestSHA)
	}
	binding := opts.HandoffBinding
	if binding == nil || binding.OperationID != lifecycle.OperationID(testHandoffID) ||
		binding.RequestDigest != testHandoffDigest || binding.AcceptedRevision != lifecycle.Revision(7) ||
		binding.SuccessorBuild != candidate.Build || binding.ManifestSHA256 != manifestSHA {
		t.Fatalf("frozen binding %+v", binding)
	}
	// The CLI never names the successor build or digest; both came from
	// VerifyManagerCandidate reading this process's own private copy.
	if binding.SuccessorBuild.BuildID != candidate.Build.BuildID {
		t.Fatalf("binding build %+v, want %+v", binding.SuccessorBuild, candidate.Build)
	}
}

// TestSuperviseRunBoundFlagsReachLockedGuard proves the CLI wiring: strict
// flags become Options, Run takes the independent manager lock and the final
// guard decides. A binding with no durable record is a late binding, so the
// start exits without service, journal or Core effect.
func TestSuperviseRunBoundFlagsReachLockedGuard(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	deps, paths := superviseDeps(t)
	source, _ := superviseAppFixtureWithCapabilities(t, []string{
		lifecycle.CapabilityIdleStop,
		lifecycle.CapabilityActivate,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	})
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, *deps.runtimeTrust)
	if err != nil {
		t.Fatal(err)
	}
	deps.managerExecutable = func() (string, error) { return candidate.Path, nil }
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{
		"supervise", "run",
		"--handoff-operation-id", testHandoffID,
		"--handoff-request-digest", testHandoffDigest,
		"--handoff-accepted-revision", "7",
	}, &stdout, &stderr, deps)
	if code != ExitUnavailable || !strings.Contains(stderr.String(), "supported recovery path") {
		t.Fatalf("late bound run = exit %d stderr %q, want a refused no-effect exit", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("late bound run wrote stdout: %q", stdout.String())
	}
	if strings.Contains(stderr.String(), paths.Root) {
		t.Fatalf("late bound run leaked a runtime path: %q", stderr.String())
	}
	if _, err := os.Stat(paths.ManagerStatePath); !os.IsNotExist(err) {
		t.Fatalf("late bound run advanced the journal: %v", err)
	}
	if _, err := os.Stat(paths.ManagerSocketPath); !os.IsNotExist(err) {
		t.Fatalf("late bound run created a socket: %v", err)
	}
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("late bound run leaked the manager lock: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestSuperviseRunBoundFlagsRejectCustomSuccessor(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	deps, paths := superviseDeps(t)
	raw, _ := superviseFixtureData(t)
	router := filepath.Join(t.TempDir(), "custom successor")
	if err := os.WriteFile(router, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "snapshot.json")
	writeSuperviseJSON(t, settings, map[string]any{"schema_version": 1, "revision": "1", "router_path": router}, 0o600)
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	deps.managerExecutable = func() (string, error) { return candidate.Path, nil }
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{
		"supervise", "run",
		"--handoff-operation-id", testHandoffID,
		"--handoff-request-digest", testHandoffDigest,
		"--handoff-accepted-revision", "7",
	}, &stdout, &stderr, deps)
	if code != ExitInput || !strings.Contains(stderr.String(), "verified private version copy") {
		t.Fatalf("custom successor = exit %d stderr %q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("custom successor wrote stdout: %q", stdout.String())
	}
}

func TestSuperviseDescribe(t *testing.T) {
	deps, _ := superviseDeps(t)
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, deps)
	if code != ExitSuccess {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	var out struct {
		Build        lifecycle.Build     `json:"build"`
		Formats      lifecycle.FormatSet `json:"formats"`
		Capabilities []string            `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &out); err != nil {
		t.Fatal(err)
	}
	if out.Build.BinarySHA256 == "" || out.Formats.ConfigTOML == "" || out.Formats.MigrationLedgerSHA256 == "" ||
		!containsString(out.Capabilities, lifecycle.CapabilityForceStop) {
		t.Fatalf("describe output %+v", out)
	}
}

func TestSuperviseRegisterCustom(t *testing.T) {
	deps, paths := superviseDeps(t)
	router := filepath.Join(t.TempDir(), "custom router 中文")
	raw, _ := superviseFixtureData(t)
	if err := os.WriteFile(router, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "captured settings.json")
	writeSuperviseJSON(t, settings, map[string]any{
		"schema_version": 1,
		"revision":       "9007199254740993",
		"router_path":    router,
	}, 0o600)
	// Hold the manager lock: retirement is not a "manager busy" fallback and
	// must not attempt a direct StageCustom call when no manager is present.
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "register-custom", "--settings-file", settings}, &stdout, &stderr, deps)
	releaseErr := release()
	if releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if code != ExitUnavailable {
		t.Fatalf("exit %d, want %d; stderr %q", code, ExitUnavailable, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("retired command wrote stdout %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "unsupported") {
		t.Fatalf("retired command diagnostic = %q", stderr.String())
	}
	if strings.Contains(stderr.String(), settings) || strings.Contains(stderr.String(), router) ||
		strings.Contains(stderr.String(), paths.VersionsDir) {
		t.Fatalf("retired command leaked a path: %q", stderr.String())
	}
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("retired command staged a custom runtime: %v", entries)
	}
}

func TestDescribeFailsClosedOnDigestFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-macho")
	if err := os.WriteFile(path, []byte("payload"), 0o700); err != nil {
		t.Fatal(err)
	}
	build, err := describeBuildFor(path, "0.1.0", strings.Repeat("a", 40))
	if err == nil {
		t.Fatalf("describe returned a formal build with raw-as-code: %+v", build)
	}
	if build != (lifecycle.Build{}) {
		t.Fatalf("describe returned partial identity on failure: %+v", build)
	}
}

func TestDescribeCustomBuildStillUsesCodeDigest(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	build, err := describeBuildFor(executable, "dev", "none")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(build.BuildID, "custom-") || build.CodeSHA256 == "" || build.BinarySHA256 == "" {
		t.Fatalf("custom describe build %+v", build)
	}
	if build.CodeSHA256 == build.BinarySHA256 {
		t.Fatalf("custom describe substituted raw bytes for code identity: %+v", build)
	}
}

func TestSuperviseRunAcceptsOnlyVerifiedVersionCopy(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	root, err := os.MkdirTemp("/tmp", "mr7-app-run-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := superviseAppFixture(t)
	trust := coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	deps := cliDeps{
		resolveRuntimePaths: func() (platform.RuntimePaths, error) { return paths, nil },
		managerExecutable:   func() (string, error) { return candidate.Path, nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	var stdout, stderr strings.Builder
	go func() {
		done <- runWithDeps(ctx, []string{"supervise", "run"}, &stdout, &stderr, deps)
	}()
	waitSuperviseRunEndpoint(t, paths, done, &stderr)
	cancel()
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("verified manager exit %d stderr %q", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("verified manager did not stop")
	}
	if _, err := os.Stat(filepath.Join(paths.Root, "instance.json")); !os.IsNotExist(err) {
		t.Fatalf("manager wrote a formal instance: %v", err)
	}
}

// waitSuperviseRunEndpoint waits for the manager's own private endpoint. The
// socket exists only after the locked startup decisions, so its appearance is
// a real readiness signal. Cancelling a fixed interval after the run starts can
// instead land during startup, where a cancelled manager lock acquisition is a
// legitimate exit 3 rather than the clean stop this test asserts.
func waitSuperviseRunEndpoint(t *testing.T, paths platform.RuntimePaths, done <-chan int, stderr *strings.Builder) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(paths.ManagerSocketPath); err == nil {
			return
		}
		select {
		case code := <-done:
			// The run has returned, so its stderr writes are complete.
			t.Fatalf("verified manager exited before serving: exit %d stderr %q", code, stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("verified manager did not open its private endpoint within %s", 20*time.Second)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
