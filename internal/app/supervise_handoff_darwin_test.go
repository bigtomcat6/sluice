//go:build darwin

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/supervisor"
)

const boundChildCommit = "dddddddddddddddddddddddddddddddddddddddd"

// buildBoundChildRouter builds this checkout's real CLI into the calling test's
// own temporary directory so the child proof runs the actual
// parser→Options→Run→lock→guard path rather than an injected spawner or a stub.
// The build lives exactly as long as that one top-level test: testing removes
// the directory afterwards, so a repeated run (-count=2) builds again rather
// than reusing a previous, already-deleted binary.
func buildBoundChildRouter(t *testing.T) string {
	t.Helper()
	return buildBoundChildRouterVersion(t, "0.1.0", boundChildCommit)
}

// buildBoundChildRouterVersion builds this checkout's real CLI with an explicit
// version/commit so a test can stage a differently built (but genuinely
// verified) private copy. The build lives only as long as the calling test.
func buildBoundChildRouterVersion(t *testing.T, version, commit string) string {
	t.Helper()
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	moduleRoot := filepath.Dir(strings.TrimSpace(string(gomod)))
	dir := t.TempDir()
	bin := filepath.Join(dir, "router")
	ldflags := "-X sluice/internal/app.Version=" + version + " -X sluice/internal/app.Commit=" + commit
	cmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", bin, "./cmd/sluice")
	cmd.Dir = moduleRoot
	cmd.Env = coordCLIAllowlistEnv(map[string]string{
		"GOTOOLCHAIN": "local",
		"GOPROXY":     "off",
		"GOSUMDB":     "off",
		"HOME":        coordBuildHome,
	}, []string{"PATH", "TMPDIR", "GOCACHE", "GOMODCACHE"})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build bound child: %v\n%s", err, out)
	}
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("bound child is not executable: %v", info.Mode())
	}
	return bin
}

// stageBoundChildCopy publishes the freshly built CLI as an official successor
// version copy. The fixture TrustPolicy is test preparation only: no production
// environment trust switch is added.
func stageBoundChildCopy(t *testing.T, router string, paths platform.RuntimePaths) coreruntime.Candidate {
	t.Helper()
	return stageBoundChildCopyVersion(t, router, paths, "0.1.0", boundChildCommit)
}

func stageBoundChildCopyVersion(t *testing.T, router string, paths platform.RuntimePaths, version, commit string) coreruntime.Candidate {
	t.Helper()
	return stageBoundChildApp(t, router, paths, version, commit, filepath.Join(t.TempDir(), "Bound Child 中文.app"))
}

// stageBoundChildApp publishes one real build as an official private copy under
// an explicit App directory. The fixture TrustPolicy is test preparation only;
// the staging, manifest and verification owners are the production ones.
func stageBoundChildApp(t *testing.T, router string, paths platform.RuntimePaths, version, commit, app string) coreruntime.Candidate {
	t.Helper()
	raw, err := os.ReadFile(router)
	if err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(app, "Contents", "MacOS"),
		filepath.Join(app, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	formats, err := lifecycleFormatSet()
	if err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: version, Commit: commit, CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC: lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: []string{
			lifecycle.CapabilityIdleStop,
			lifecycle.CapabilityActivate,
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerHandoffClaimV1,
			lifecycle.CapabilityManagerOperationResultV1,
		},
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: formats,
	}
	writeSuperviseJSON(t, filepath.Join(app, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	writeSuperviseJSON(t, filepath.Join(app, "Contents", "Resources", "release-build.json"), map[string]any{
		"version": version, "commit": commit, "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": commit, "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("c", 64)},
		"toolchains":   map[string]string{},
	}, 0o644)
	trust := coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

// seedAcceptedChildHandoff writes one durable accepted v2 handoff exactly as a
// predecessor would have, and returns the frozen binding plus the accepted
// revision.
func seedAcceptedChildHandoff(t *testing.T, paths platform.RuntimePaths, build lifecycle.Build, manifestSHA string, id lifecycle.OperationID, digest string) (supervisor.HandoffBinding, lifecycle.Revision) {
	t.Helper()
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base, err := store.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	if digest == "" {
		// An empty digest asks for the true canonical digest of the original
		// request, so a native reader can rebuild that request from the record
		// and compare the frozen value instead of trusting an arbitrary hash.
		digest = canonicalHandoffDigest(t, id, base.Revision, build)
		if err != nil {
			t.Fatal(err)
		}
	}
	binding := &lifecycle.HandoffOperationBinding{
		Kind: "handoff", CandidateID: build.BuildID, SuccessorBuild: build, ManifestSHA256: manifestSHA,
	}
	accepted, _, err := supervisor.Reduce(base, supervisor.AcceptCoordinationEvent{
		ExpectedRevision: base.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: id, RequestDigest: digest, State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding:          binding,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(base.Revision, accepted); err != nil {
		t.Fatal(err)
	}
	return supervisor.HandoffBinding{
		OperationID: id, RequestDigest: digest, AcceptedRevision: accepted.Revision,
		SuccessorBuild: build, ManifestSHA256: manifestSHA,
	}, accepted.Revision
}

// childArgv derives the child argv from the same exported fixed-argv builder the
// predecessor's spawnSuccessor uses, so this test cannot pass with an argv the
// real spawn would never produce.
// canonicalHandoffDigest is the true digest of the original v2 handoff request
// for one verified successor: the typed request the predecessor would have sent,
// hashed with the same rule the supervisor stores in its receipts.
func canonicalHandoffDigest(t *testing.T, id lifecycle.OperationID, expected lifecycle.Revision, build lifecycle.Build) string {
	t.Helper()
	digest, err := lifecycle.CanonicalRequestDigest(lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodHandoffManagerV2,
		ExpectedRevision: &expected,
		Payload: &lifecycle.HandoffManagerV2Payload{
			CandidateID: build.BuildID, SuccessorBuild: build,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func childArgv(t *testing.T, paths platform.RuntimePaths, binding supervisor.HandoffBinding) []string {
	t.Helper()
	argv, err := supervisor.SuccessorArgv(paths, binding, true)
	if err != nil {
		t.Fatalf("successor argv: %v", err)
	}
	return argv
}

func startBoundChild(t *testing.T, argv []string) (*exec.Cmd, func() error) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
	logPath := filepath.Join(t.TempDir(), "bound-child.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		logFile.Close()
		if !waited && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd, func() error {
		waited = true
		return cmd.Wait()
	}
}

func boundChildJournal(t *testing.T, paths platform.RuntimePaths) supervisor.Journal {
	t.Helper()
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

// tryBoundChildJournal reads one journal snapshot, tolerating the transient
// recovery/fence markers a publication leaves for an instant.
func tryBoundChildJournal(paths platform.RuntimePaths) (supervisor.Journal, error) {
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		return supervisor.Journal{}, err
	}
	return store.Load()
}

func waitBoundChildReady(t *testing.T, paths platform.RuntimePaths, id lifecycle.OperationID, accepted lifecycle.Revision) supervisor.Journal {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		journal, loadErr := tryBoundChildJournal(paths)
		if loadErr == nil && journal.Execution == nil {
			if result, ok := journal.CoordinationResults[id]; ok && result.State == lifecycle.CoordinationStateCompleted {
				if _, err := os.Stat(paths.ManagerSocketPath); err == nil {
					return journal
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	journal, loadErr := tryBoundChildJournal(paths)
	t.Fatalf("bound child did not complete: revision=%d err=%v execution=%+v result=%+v",
		journal.Revision, loadErr, journal.Execution, journal.CoordinationResults[id])
	return journal
}

// TestSuperviseRunBoundChild is the actual process-level handoff proof. It runs
// this checkout's built CLI from an isolated private version copy through the
// real parser, Options construction, manager lock and startup guard.
func TestSuperviseRunBoundChild(t *testing.T) {
	router := buildBoundChildRouter(t)
	// Lifetime proof: the binary must live inside *this* run's own test
	// temporary directory. A package-global cache would hand a repeated
	// (-count=2) run the previous, already-deleted path and this assertion
	// would fail, so the build cannot outlive the one top-level test.
	buildDir := filepath.Dir(filepath.Dir(router))
	if !strings.HasPrefix(filepath.Base(buildDir), "TestSuperviseRunBoundChild") ||
		filepath.Dir(buildDir) != filepath.Clean(os.TempDir()) {
		t.Fatalf("bound child outside this run's own temp dir: %s", router)
	}
	if info, err := os.Stat(router); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("bound child binary = %+v, %v", info, err)
	}
	t.Run("accepted binding claims endpoint and completes", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-bound-child-ok-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		verified, _, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		digest := strings.Repeat("ab", 32)
		binding, accepted := seedAcceptedChildHandoff(t, paths, verified.Build, manifestSHA, lifecycle.OperationID(testHandoffID), digest)

		argv := childArgv(t, paths, binding)
		// The child argv is exactly spawnSuccessor's product: private copy,
		// supervise run, three canonical flags and the isolated test root.
		if len(argv) != 11 {
			t.Fatalf("child argv has %d entries: %q", len(argv), argv)
		}
		if argv[0] != candidate.Path || argv[1] != "supervise" || argv[2] != "run" ||
			argv[3] != "--handoff-operation-id" || argv[4] != binding.OperationID.String() ||
			argv[5] != "--handoff-request-digest" || argv[6] != digest ||
			argv[7] != "--handoff-accepted-revision" || argv[8] != accepted.String() ||
			argv[9] != "--test-runtime-root" || argv[10] != paths.Root {
			t.Fatalf("child argv = %q", argv)
		}

		cmd, wait := startBoundChild(t, argv)
		journal := waitBoundChildReady(t, paths, binding.OperationID, accepted)
		result, ok := journal.CoordinationResults[binding.OperationID]
		if !ok || result.State != lifecycle.CoordinationStateCompleted ||
			result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			result.CompletedRevision == nil || *result.CompletedRevision != accepted+2 {
			t.Fatalf("bound child result = %+v", result)
		}
		if journal.Revision != accepted+2 {
			t.Fatalf("bound child revision = %d, want %d (claim then complete)", journal.Revision, accepted+2)
		}
		if journal.Execution != nil {
			t.Fatalf("bound child left an execution: %+v", journal.Execution)
		}
		// The original operation's receipt keeps the accepted projection and
		// the terminal state; nothing rewrote the frozen binding.
		var receipt lifecycle.CommandReceipt
		found := false
		for _, row := range journal.RecentCommands {
			if row.ID == binding.OperationID {
				receipt, found = row, true
			}
		}
		if !found || receipt.State != lifecycle.CommandCompleted ||
			receipt.AcceptedRevision != accepted {
			t.Fatalf("bound child receipt = %+v found=%t", receipt, found)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != verified.Build || stored.ManifestSHA256 != manifestSHA {
			t.Fatalf("frozen binding was rewritten: %+v", result.Binding)
		}
		// The successor established its own private endpoint.
		info, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("bound child endpoint = %+v, %v", info, err)
		}
		// No Core effect: the handoff never starts, signals or adopts a Core.
		for _, name := range []string{platform.TestInstanceName, "instance.json"} {
			if _, err := os.Stat(filepath.Join(paths.Root, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("handoff produced a Core registry %s: %v", name, err)
			}
		}

		beforeStop, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		if err := wait(); err != nil {
			t.Fatalf("bound child exit = %v", err)
		}
		afterStop, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(beforeStop, afterStop) {
			t.Fatal("the successor wrote the journal during its own exit")
		}
	})

	t.Run("wrong binding has no effect", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-bound-child-wrong-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		verified, _, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding, _ := seedAcceptedChildHandoff(t, paths, verified.Build, manifestSHA,
			lifecycle.OperationID(testHandoffID), strings.Repeat("ab", 32))
		before, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		// A different arbitration round is a wrong binding for this record.
		wrong := binding
		wrong.AcceptedRevision++
		argv := childArgv(t, paths, wrong)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != ExitUnavailable {
			t.Fatalf("wrong binding child = %v stderr %q", runErr, stderr.String())
		}
		after, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("a wrong binding advanced the journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a wrong binding opened an endpoint: %v", err)
		}
		if strings.Contains(stderr.String(), paths.Root) {
			t.Fatalf("wrong binding child leaked a path: %q", stderr.String())
		}
	})

	t.Run("late binding has no effect", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-bound-child-late-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		verified, _, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := supervisor.HandoffBinding{
			OperationID: lifecycle.OperationID(testHandoffID), RequestDigest: strings.Repeat("cd", 32),
			AcceptedRevision: 5, SuccessorBuild: verified.Build, ManifestSHA256: manifestSHA,
		}
		argv := childArgv(t, paths, binding)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != ExitUnavailable {
			t.Fatalf("late binding child = %v stderr %q", runErr, stderr.String())
		}
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("late binding created a journal: %v", err)
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("late binding created an endpoint: %v", err)
		}
	})

	t.Run("existing handoff without a binding has no effect", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-bound-child-unbound-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		verified, _, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		seedAcceptedChildHandoff(t, paths, verified.Build, manifestSHA,
			lifecycle.OperationID(testHandoffID), strings.Repeat("ab", 32))
		before, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		// Ordinary fixed run entry: no binding flags at all.
		cmd := exec.Command(candidate.Path, "supervise", "run", "--test-runtime-root", root)
		cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != ExitUnavailable {
			t.Fatalf("unbound child = %v stderr %q", runErr, stderr.String())
		}
		after, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("an unbound start advanced a pending handoff")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("an unbound start opened an endpoint: %v", err)
		}
	})
}
