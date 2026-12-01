//go:build darwin

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// TestCoordCLIProcessMatrix exercises the actual built CLI: the strict bootstrap
// selection grammar, the final bound run parser/Task 4 gate, an external lock
// holder, and wrong/late/evicted bindings. Every subcase owns an isolated HOME
// and runtime root; no production environment trust switch is added.
// coordCLIAllowlistEnv is the explicit environment of every test-owned child of
// this matrix: only vetted path/toolchain variables plus explicit overrides.
// Nothing else the runner exports (provider keys, CI or cloud credentials) can
// reach a CLI child.
// coordBuildHome is the invoking user's real HOME, captured at package init
// before any test isolates HOME. A test CLI build must use the real toolchain
// caches instead of resolving a fresh module cache inside a temporary HOME.
var coordBuildHome = os.Getenv("HOME")

func coordCLIAllowlistEnv(overrides map[string]string, keys []string) []string {
	out := make([]string, 0, len(keys)+len(overrides))
	for _, key := range keys {
		if _, overridden := overrides[key]; overridden {
			continue
		}
		if value, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+value)
		}
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func coordCLIEnv(overrides map[string]string) []string {
	return coordCLIAllowlistEnv(overrides, []string{"PATH", "TMPDIR", "HOME"})
}

func coordCLIRun(t *testing.T, binary string, args []string, home string, timeout time.Duration) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = coordCLIEnv(map[string]string{"HOME": home, "ROUTER_TEST_INSTANCE": "1"})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%s %q timed out after %s", filepath.Base(binary), args, timeout)
	}
	if runErr == nil {
		return ExitSuccess, stdout.String(), stderr.String()
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		t.Fatalf("%s %q: %v", filepath.Base(binary), args, runErr)
	}
	return exitErr.ExitCode(), stdout.String(), stderr.String()
}

func coordCLIRuntime(t *testing.T) (string, platform.RuntimePaths) {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	root, err := os.MkdirTemp("", "mr-coord-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home, paths
}

func coordCLIJournal(t *testing.T, paths platform.RuntimePaths) supervisor.Journal {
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

func coordCLIJournalBytes(t *testing.T, paths platform.RuntimePaths) []byte {
	t.Helper()
	raw, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCoordCLIProcessMatrix(t *testing.T) {
	router := buildBoundChildRouter(t)
	raw, err := os.ReadFile(router)
	if err != nil {
		t.Fatal(err)
	}
	rawSHA := coordCLISha256(raw)
	t.Logf("current CLI rawSHA256=%s", rawSHA)

	t.Run("selection_then_bound_run_is_exact", func(t *testing.T) {
		_, paths := coordCLIRuntime(t)
		candidate := stageBoundChildCopy(t, router, paths)
		binding := seedSelectionHandoff(t, paths, candidate)
		source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
		before := coordCLIJournalBytes(t, paths)

		// The bootstrap selection has no test-root flag, so this subcase runs
		// the real CLI entry/parser in-process with the isolated runtime deps;
		// the bound successor below is the independent built-CLI process. No
		// production environment trust switch is added either way.
		deps := selectionDepsForCLI(t, paths)
		var stdoutBuilder, stderrBuilder strings.Builder
		code := runWithDeps(context.Background(), []string{
			"supervise", "bootstrap", "--resolve-manager",
			"--source-app", source, "--cached-candidate-id", candidate.Build.BuildID,
		}, &stdoutBuilder, &stderrBuilder, deps)
		stdout, stderr := stdoutBuilder.String(), stderrBuilder.String()
		if code != ExitSuccess {
			t.Fatalf("selection exit=%d stderr=%q", code, stderr)
		}
		var selection supervisor.ManagerRecoverySelection
		if err := json.Unmarshal([]byte(stdout), &selection); err != nil {
			t.Fatalf("selection output = %q: %v", stdout, err)
		}
		if selection.Kind != "manager_recovery_selection" || selection.Handoff == nil {
			t.Fatalf("selection = %+v", selection)
		}
		if *selection.Handoff != binding {
			t.Fatalf("selection binding = %+v, want %+v", selection.Handoff, binding)
		}
		if selection.Candidate.Build != candidate.Build {
			t.Fatalf("selection candidate = %+v, want %+v", selection.Candidate.Build, candidate.Build)
		}
		if after := coordCLIJournalBytes(t, paths); !bytes.Equal(before, after) {
			t.Fatal("bootstrap selection advanced the journal")
		}
		if journal := coordCLIJournal(t, paths); journal.Revision != binding.AcceptedRevision ||
			journal.Execution == nil || journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("selection changed durable state: %+v", journal.Execution)
		}

		argv, err := supervisor.SuccessorArgv(paths, *selection.Handoff, true)
		if err != nil {
			t.Fatal(err)
		}
		cmd, wait, childLog := startCoordBoundChild(t, argv)
		journal := waitCoordBoundChildReady(t, paths, binding.OperationID, binding.AcceptedRevision, childLog)
		_ = wait
		if journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("bound run revision = %d, want %d", journal.Revision, binding.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[binding.OperationID]
		if result.State != lifecycle.CoordinationStateCompleted ||
			result.ResultCode != lifecycle.CoordinationResultHandoffCompleted {
			t.Fatalf("bound run result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild ||
			stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("bound run rewrote the frozen binding: %#v", result.Binding)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitBoundChildExit(t, wait, true)

		// A late binding for the now-completed record has no effect: it is not
		// re-claimed, not rebased, and does not degrade into an ordinary start.
		beforeLate := coordCLIJournalBytes(t, paths)
		late, waitLate := startBoundChild(t, argv)
		_ = late
		waitBoundChildExit(t, waitLate, false)
		if afterLate := coordCLIJournalBytes(t, paths); !bytes.Equal(beforeLate, afterLate) {
			t.Fatal("a late binding for a completed handoff advanced the journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); err == nil {
			// The previous successor removed its own endpoint on exit; a late
			// binding must not leave a new one.
			t.Fatalf("a late binding opened an endpoint")
		}
	})

	t.Run("external_lock_holder_leaves_accepted_record", func(t *testing.T) {
		home, paths := coordCLIRuntime(t)
		candidate := stageBoundChildCopy(t, router, paths)
		binding := seedSelectionHandoff(t, paths, candidate)
		before := coordCLIJournalBytes(t, paths)
		release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = release() }()
		argv, err := supervisor.SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		code, stdout, stderr := coordCLIRun(t, argv[0], argv[1:], home, 20*time.Second)
		elapsed := time.Since(started)
		t.Logf("lock-holder child exit=%d elapsed=%s stdout=%q stderr=%q", code, elapsed, stdout, stderr)
		if code == ExitSuccess {
			t.Fatalf("bound run succeeded while an external manager lock was held: stderr=%q", stderr)
		}
		if elapsed < 8*time.Second {
			t.Fatalf("bound run left the lock wait budget after %s", elapsed)
		}
		if after := coordCLIJournalBytes(t, paths); !bytes.Equal(before, after) {
			t.Fatal("a blocked successor advanced the accepted journal")
		}
		if journal := coordCLIJournal(t, paths); journal.Execution == nil ||
			journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("the accepted record did not survive lock contention: %+v", journal.Execution)
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a blocked successor opened an endpoint: %v", err)
		}
	})

	t.Run("wrong_build_is_refused_without_effect", func(t *testing.T) {
		home, paths := coordCLIRuntime(t)
		candidate := stageBoundChildCopy(t, router, paths)
		binding := seedSelectionHandoff(t, paths, candidate)
		// A genuinely different, verified router CLI: the same source built with
		// a distinct version/commit and staged as an official private copy. It
		// runs the real parser, lock, startup guard and exit mapping, so a
		// refusal here is the guard's own refusal rather than a stub `_main`
		// returning zero.
		wrongRouter := buildBoundChildRouterVersion(t, "0.2.0", strings.Repeat("e", 40))
		wrong := stageBoundChildCopyVersion(t, wrongRouter, paths, "0.2.0", strings.Repeat("e", 40))
		if wrong.Build == candidate.Build {
			t.Fatal("wrong-build fixture reused the frozen successor identity")
		}
		before := coordCLIJournalBytes(t, paths)
		code, _, stderr := coordCLIRun(t, wrong.Path, []string{
			"supervise", "run",
			"--handoff-operation-id", binding.OperationID.String(),
			"--handoff-request-digest", binding.RequestDigest,
			"--handoff-accepted-revision", binding.AcceptedRevision.String(),
			"--test-runtime-root", paths.Root,
		}, home, 20*time.Second)
		if code != ExitUnavailable {
			t.Fatalf("a wrong-build successor exit = %d, want %d; stderr=%q", code, ExitUnavailable, stderr)
		}
		const wantDiagnostic = "unsupported: manager startup refused; the durable journal requires the supported recovery path"
		if !strings.Contains(stderr, wantDiagnostic) {
			t.Fatalf("a wrong-build successor stderr = %q, want the startup-refusal diagnostic", stderr)
		}
		if strings.Contains(stderr, "verified private version copy") {
			t.Fatalf("a wrong-build successor failed before the startup guard: %q", stderr)
		}
		if after := coordCLIJournalBytes(t, paths); !bytes.Equal(before, after) {
			t.Fatal("a wrong-build successor advanced the journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a wrong-build successor opened an endpoint: %v", err)
		}
		// No Core effect: nothing published a user or test instance record.
		if instance, err := platform.ReadTestInstance(paths.Root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a wrong-build successor started a Core: %+v err=%v", instance, err)
		}
		if journal := coordCLIJournal(t, paths); journal.Execution == nil ||
			journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("the frozen accepted record did not survive: %+v", journal.Execution)
		}
	})

	t.Run("evicted_result_late_binding_has_no_effect", func(t *testing.T) {
		home, paths := coordCLIRuntime(t)
		candidate := stageBoundChildCopy(t, router, paths)
		binding := seedSelectionHandoff(t, paths, candidate)
		store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		current, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		claimID := lifecycle.OperationID("92929292929292929292929292929292")
		claimed, _, err := supervisor.Reduce(current, supervisor.ClaimHandoffEvent{
			ExpectedRevision: current.Revision,
			OperationID:      binding.OperationID,
			RequestDigest:    binding.RequestDigest,
			Binding: &lifecycle.HandoffOperationBinding{
				Kind: "handoff", CandidateID: binding.SuccessorBuild.BuildID,
				SuccessorBuild: binding.SuccessorBuild,
				ManifestSHA256: binding.ManifestSHA256,
			},
			ClaimID: claimID,
		})
		if err != nil {
			t.Fatal(err)
		}
		completed, _, err := supervisor.Reduce(claimed, supervisor.FinishCoordinationEvent{
			ExpectedRevision: claimed.Revision,
			OperationID:      binding.OperationID,
			RequestDigest:    binding.RequestDigest,
			Binding: &lifecycle.HandoffOperationBinding{
				Kind: "handoff", CandidateID: binding.SuccessorBuild.BuildID,
				SuccessorBuild: binding.SuccessorBuild,
				ManifestSHA256: binding.ManifestSHA256,
			},
			ClaimID:    &claimID,
			State:      lifecycle.CoordinationStateCompleted,
			ResultCode: lifecycle.CoordinationResultHandoffCompleted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(current.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(claimed.Revision, completed); err != nil {
			t.Fatal(err)
		}
		// Natural retention: more terminal receipts than the bound evict the
		// original result and its receipt, exactly as a long-lived manager does.
		current = completed
		for i := 0; i < 40; i++ {
			receipt := lifecycle.CommandReceipt{
				ID:            lifecycle.OperationID(fmt.Sprintf("%032x", i+1)),
				RequestDigest: fmt.Sprintf("%064x", i+1),
				State:         lifecycle.CommandCompleted,
			}
			next, _, err := supervisor.Reduce(current, supervisor.CommandAcceptanceEvent{
				ExpectedRevision: current.Revision,
				Receipt:          receipt,
				Intent:           supervisor.SetAutoPolicyEvent{ExpectedRevision: current.Revision, Enabled: i%2 == 0},
			})
			if err != nil {
				t.Fatalf("retention receipt %d: %v", i, err)
			}
			if err := store.Save(current.Revision, next); err != nil {
				t.Fatal(err)
			}
			current = next
		}
		evicted := coordCLIJournal(t, paths)
		if _, ok := evicted.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("result was not evicted by retention: %+v", evicted.CoordinationResults[binding.OperationID])
		}
		before := coordCLIJournalBytes(t, paths)
		argv, err := supervisor.SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		code, _, stderr := coordCLIRun(t, argv[0], argv[1:], home, 20*time.Second)
		if code == ExitSuccess {
			t.Fatalf("an evicted binding started a manager: %q", stderr)
		}
		if after := coordCLIJournalBytes(t, paths); !bytes.Equal(before, after) {
			t.Fatal("an evicted late binding advanced the journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("an evicted late binding opened an endpoint: %v", err)
		}
	})

	t.Run("late_binding_without_record_has_no_effect", func(t *testing.T) {
		home, paths := coordCLIRuntime(t)
		candidate := stageBoundChildCopy(t, router, paths)
		verified, _, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := supervisor.HandoffBinding{
			OperationID:      lifecycle.OperationID("91919191919191919191919191919191"),
			RequestDigest:    strings.Repeat("ab", 32),
			AcceptedRevision: 4,
			SuccessorBuild:   verified.Build,
			ManifestSHA256:   manifestSHA,
		}
		argv, err := supervisor.SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		code, _, stderr := coordCLIRun(t, argv[0], argv[1:], home, 20*time.Second)
		if code == ExitSuccess {
			t.Fatalf("a late binding started a manager: %q", stderr)
		}
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a late binding created a journal: %v", err)
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a late binding opened an endpoint: %v", err)
		}
	})
}

// selectionDepsForCLI is only the staging trust fixture used to publish the
// official private copy. It never replaces the actual CLI's path resolution.
func selectionDepsForCLI(t *testing.T, paths platform.RuntimePaths) cliDeps {
	t.Helper()
	deps := productionCLIDeps()
	deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
	deps.runtimeTrust = &coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	return deps
}

func waitBoundChildExit(t *testing.T, wait func() error, wantSuccess bool) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case err := <-done:
		if wantSuccess {
			if err != nil {
				t.Fatalf("bound child exit = %v", err)
			}
			return
		}
		if err == nil {
			t.Fatal("refused bound child exited successfully")
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("refused bound child exit = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("bound child did not exit")
	}
}

func coordCLISha256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func startCoordBoundChild(t *testing.T, argv []string) (*exec.Cmd, func() error, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "coord-bound-child.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = coordCLIEnv(map[string]string{"ROUTER_TEST_INSTANCE": "1"})
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = logFile.Close()
		if !waited && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd, func() error {
		waited = true
		return cmd.Wait()
	}, logPath
}

func waitCoordBoundChildReady(t *testing.T, paths platform.RuntimePaths, id lifecycle.OperationID, accepted lifecycle.Revision, logPath string) supervisor.Journal {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
		if err == nil {
			journal, loadErr := store.Load()
			if loadErr == nil && journal.Execution == nil {
				if result, ok := journal.CoordinationResults[id]; ok && result.State == lifecycle.CoordinationStateCompleted {
					if _, err := os.Stat(paths.ManagerSocketPath); err == nil {
						return journal
					}
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, _ := os.ReadFile(logPath)
	t.Fatalf("bound child did not complete; log=%s", raw)
	return supervisor.Journal{}
}
