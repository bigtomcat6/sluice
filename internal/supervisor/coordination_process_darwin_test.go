//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// This file is the Task 8 Go real-process matrix. Every subcase owns one
// isolated runtime root and every child is one of:
//
//   - the current checkout's built CLI, running the real parser, supervisor.Run
//     and manager lock path;
//   - this test binary re-executed as a helper process (the only way a Go test
//     can own a process at a production-internal barrier without adding a
//     production environment switch), driving the real NewServer,
//     prepareStartup/completeHandoff and custom-registration functions.
//
// No production CLI, environment trust, spawn or journal rule is changed here.

const (
	coordHandoffID = lifecycle.OperationID("4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d")
	coordQueryID   = lifecycle.OperationID("5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e")
	coordForceID   = lifecycle.OperationID("6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f")
	coordStopID    = lifecycle.OperationID("70707070707070707070707070707070")

	coordHelperModeEnv      = "COORD_PROCESS_MODE"
	coordHelperRootEnv      = "COORD_PROCESS_ROOT"
	coordHelperHomeEnv      = "COORD_PROCESS_HOME"
	coordHelperCandidateEnv = "COORD_PROCESS_CANDIDATE"
	coordHelperMarkerEnv    = "COORD_PROCESS_MARKER"
	coordHelperOperationEnv = "COORD_PROCESS_OPERATION"
	coordHelperSnapshotEnv  = "COORD_PROCESS_SNAPSHOT_SHA"
	coordHelperSettingsEnv  = "COORD_PROCESS_SETTINGS_REVISION"
	coordHelperReleaseEnv   = "COORD_PROCESS_RELEASE"

	coordOldCommit = "2d522a8e50e22547581df2ae3d978e9050bce474"
)

func coordSha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func coordWriteMarker(path, text string) {
	_ = os.WriteFile(path, []byte(text), 0o600)
}

func coordHelperPaths(t *testing.T) platform.RuntimePaths {
	t.Helper()
	paths, err := platform.ResolveRuntimePaths(os.Getenv(coordHelperHomeEnv), os.Getenv(coordHelperRootEnv))
	if err != nil {
		t.Fatalf("helper paths: %v", err)
	}
	return paths
}

func coordHelperCandidate(t *testing.T, paths platform.RuntimePaths) (coreruntime.Candidate, coreruntime.Manifest, string) {
	t.Helper()
	candidate, manifest, manifestSHA, err := VerifyManagerCandidate(paths, os.Getenv(coordHelperCandidateEnv))
	if err != nil {
		t.Fatalf("helper candidate: %v", err)
	}
	return candidate, manifest, manifestSHA
}

func coordHelperJournal(t *testing.T, paths platform.RuntimePaths) (Journal, *JournalStore) {
	t.Helper()
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatalf("helper journal store: %v", err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatalf("helper journal load: %v", err)
	}
	return journal, store
}

func coordHelperBinding(t *testing.T, journal Journal, candidate coreruntime.Candidate, manifestSHA string) HandoffBinding {
	t.Helper()
	execution := journal.Execution
	if execution == nil || execution.Kind != lifecycle.MethodHandoffManagerV2 || execution.Coordination == nil {
		t.Fatalf("helper has no pending handoff: %+v", execution)
	}
	stored, ok := execution.Coordination.Binding.(*lifecycle.HandoffOperationBinding)
	if !ok || stored == nil || stored.Validate(lifecycle.MethodHandoffManagerV2) != nil {
		t.Fatalf("helper binding is invalid: %#v", execution.Coordination.Binding)
	}
	if stored.SuccessorBuild != candidate.Build || stored.ManifestSHA256 != manifestSHA ||
		stored.CandidateID != candidate.Build.BuildID {
		t.Fatalf("helper copy is not the frozen successor: stored=%+v candidate=%+v manifest=%s",
			stored, candidate.Build, manifestSHA[:8])
	}
	return HandoffBinding{
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: execution.Coordination.AcceptedRevision,
		SuccessorBuild:   stored.SuccessorBuild,
		ManifestSHA256:   stored.ManifestSHA256,
	}
}

func coordHelperBoundOptions(paths platform.RuntimePaths, candidate coreruntime.Candidate, manifest coreruntime.Manifest, manifestSHA string, binding *HandoffBinding) Options {
	return Options{
		Paths:          paths,
		Build:          candidate.Build,
		ManagerIPC:     manifest.ManagerIPC,
		Capabilities:   append([]string(nil), manifest.Capabilities...),
		ManagerPath:    candidate.Path,
		ManifestSHA256: manifestSHA,
		HandoffBinding: binding,
		Now:            time.Now,
		Log:            io.Discard,
		Test:           true,
	}
}

// coordHelperV2RunOptions builds the predecessor shape for a helper process:
// the frozen coordination capabilities on an already-v2 journal. The build is
// synthetic because the predecessor identity is not the successor binding; the
// real staged copy is still what the v2 accept step re-verifies.
func coordHelperV2RunOptions(paths platform.RuntimePaths) Options {
	return Options{
		Paths:        paths,
		Build:        testBuild(9),
		ManagerIPC:   managerCandidateIPC(),
		Capabilities: managerSuccessorCapabilities(),
		Now:          time.Now,
		Log:          io.Discard,
		Test:         true,
	}
}

func coordHelperTakeLock(t *testing.T, paths platform.RuntimePaths) func() error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), platform.ManagerLockMaxWait+5*time.Second)
	defer cancel()
	release, err := platform.AcquireManagerLockUntil(ctx, paths, platform.ManagerLockMaxWait)
	if err != nil {
		t.Fatalf("helper manager lock: %v", err)
	}
	return release
}

// TestCoordinationProcessHelper is the test binary's process-owned barrier
// entry. It only runs when COORD_PROCESS_MODE is set by this matrix; a normal
// test invocation returns immediately.
func TestCoordinationProcessHelper(t *testing.T) {
	mode := os.Getenv(coordHelperModeEnv)
	if mode == "" {
		return
	}
	runCoordinationProcessCase(t, mode)
}

// runCoordinationProcessCase is the test-only process entry used for every
// helper-owned barrier. It never exists in a production binary and never adds
// an environment trust path.
func runCoordinationProcessCase(t *testing.T, scenario string) {
	paths := coordHelperPaths(t)
	marker := os.Getenv(coordHelperMarkerEnv)

	switch scenario {
	case "claim_then_exit", "claim_socket_then_exit":
		candidate, manifest, manifestSHA := coordHelperCandidate(t, paths)
		journal, _ := coordHelperJournal(t, paths)
		binding := coordHelperBinding(t, journal, candidate, manifestSHA)
		opts := coordHelperBoundOptions(paths, candidate, manifest, manifestSHA, &binding)
		release := coordHelperTakeLock(t, paths)
		defer release()
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		decision, err := server.prepareStartup(&binding)
		if err != nil || decision.Mode != startupModeClaimed || decision.ClaimID == nil {
			t.Fatalf("helper claim decision = %+v err=%v", decision, err)
		}
		if scenario == "claim_socket_then_exit" {
			listener, info, err := listenManagerSocket(paths, opts.PeerUID)
			if err != nil {
				t.Fatalf("helper endpoint: %v", err)
			}
			server.mu.Lock()
			server.listener = listener
			server.socketInfo = info
			server.mu.Unlock()
			if err := verifyOwnedEndpoint(paths.ManagerSocketPath, info); err != nil {
				t.Fatalf("helper endpoint verify: %v", err)
			}
			coordWriteMarker(marker, "socket:"+decision.ClaimID.String())
			os.Exit(0)
		}
		coordWriteMarker(marker, "claimed:"+decision.ClaimID.String())
		os.Exit(0)
	case "accept_then_exit":
		candidate, _, _ := coordHelperCandidate(t, paths)
		journal, store := coordHelperJournal(t, paths)
		release := coordHelperTakeLock(t, paths)
		defer release()
		opts := Options{
			Paths:        paths,
			Build:        testBuild(9),
			ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
			Capabilities: append(lifecycle.ManagerBuildCapabilities(), lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate),
			Store:        store,
			Now:          time.Now,
			Log:          io.Discard,
			Test:         true,
		}
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		reply := server.Handle(context.Background(), v2HandoffRequest(coordHandoffID, journal.Revision, candidate.Build))
		accepted, ok := reply.Result.(*lifecycle.CommandAccepted)
		if reply.Error != nil || !ok {
			t.Fatalf("helper handoff reply = %+v %#v", reply.Error, reply.Result)
		}
		coordWriteMarker(marker, fmt.Sprintf("accepted:%s:%d", accepted.OperationID, accepted.AcceptedRevision))
		os.Exit(0)
	case "abandon_then_exit":
		candidate, manifest, manifestSHA := coordHelperCandidate(t, paths)
		journal, _ := coordHelperJournal(t, paths)
		binding := coordHelperBinding(t, journal, candidate, manifestSHA)
		opts := coordHelperBoundOptions(paths, candidate, manifest, manifestSHA, &binding)
		release := coordHelperTakeLock(t, paths)
		defer release()
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		decision, err := server.prepareStartup(&binding)
		if err != nil || decision.Mode != startupModeExit {
			t.Fatalf("helper abandon decision = %+v err=%v", decision, err)
		}
		after, _ := coordHelperJournal(t, paths)
		result := after.CoordinationResults[binding.OperationID]
		coordWriteMarker(marker, fmt.Sprintf("abandoned phase=%s result=%s revision=%d", coordinationPhase(after), result.ResultCode, after.Revision))
		os.Exit(0)
	case "ordinary_abandon_custom":
		opID := lifecycle.OperationID(os.Getenv(coordHelperOperationEnv))
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatalf("helper journal store: %v", err)
		}
		release := coordHelperTakeLock(t, paths)
		defer release()
		opts := Options{
			Paths:        paths,
			Build:        testBuild(7),
			ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
			Capabilities: append(lifecycle.ManagerBuildCapabilities(), lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate),
			Store:        store,
			Now:          time.Now,
			Log:          io.Discard,
			Test:         true,
		}
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		decision, err := server.prepareStartup(nil)
		if err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("helper ordinary startup = %+v err=%v", decision, err)
		}
		after, _ := coordHelperJournal(t, paths)
		result := after.CoordinationResults[opID]
		coordWriteMarker(marker, fmt.Sprintf("abandoned phase=%s result=%s revision=%d candidate=%t", coordinationPhase(after), result.ResultCode, after.Revision, result.Candidate != nil))
		os.Exit(0)
	case "registration_capture_block", "registration_finish_block":
		id := lifecycle.OperationID(os.Getenv(coordHelperOperationEnv))
		settings, err := strconv.ParseUint(os.Getenv(coordHelperSettingsEnv), 10, 64)
		if err != nil {
			t.Fatalf("helper settings revision: %v", err)
		}
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatalf("helper journal store: %v", err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatalf("helper journal load: %v", err)
		}
		if journal.Version != JournalVersionV2 {
			t.Fatalf("helper registration needs a v2 journal, got %d", journal.Version)
		}
		release := coordHelperTakeLock(t, paths)
		defer release()
		opts := Options{
			Paths:        paths,
			Build:        testBuild(8),
			ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
			Capabilities: append(lifecycle.ManagerBuildCapabilities(), lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate),
			Store:        store,
			Now:          time.Now,
			Log:          io.Discard,
			Test:         true,
		}
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("helper registration startup = %+v err=%v", decision, err)
		}
		if scenario == "registration_capture_block" {
			customSnapshotAfterCapture = func(lifecycle.OperationID) {
				coordWriteMarker(marker, "captured")
				select {}
			}
		} else {
			customBeforeFinishCommit = func() {
				coordWriteMarker(marker+".barrier", "finishing")
				select {}
			}
		}
		request := customRegisterRequest(id, journal.Revision, lifecycle.Revision(settings), os.Getenv(coordHelperSnapshotEnv))
		reply := server.Handle(context.Background(), request)
		if reply.Error != nil {
			t.Fatalf("helper registration reply = %+v", reply.Error)
		}
		if _, ok := reply.Result.(*lifecycle.CommandAccepted); !ok {
			t.Fatalf("helper registration result = %#v", reply.Result)
		}
		coordWriteMarker(marker, "accepted")
		select {}
	case "run_cleanup_order":
		var orderMu sync.Mutex
		var order []string
		record := func(text string) {
			orderMu.Lock()
			order = append(order, text)
			orderMu.Unlock()
			coordWriteMarker(marker, strings.Join(order, "\n"))
		}
		managerAfterSocketCleanup = func() {
			managerBusy := true
			if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
				managerBusy = false
				_ = release()
			}
			auxBusy := true
			if release, err := platform.AcquireTestManagerLock(paths); err == nil {
				auxBusy = false
				_ = release()
			}
			record(fmt.Sprintf("socket managerBusy=%t auxBusy=%t", managerBusy, auxBusy))
		}
		managerAfterAuxiliaryUnlock = func() {
			managerBusy := true
			if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
				managerBusy = false
				_ = release()
			}
			auxBusy := true
			if release, err := platform.AcquireTestManagerLock(paths); err == nil {
				auxBusy = false
				_ = release()
			}
			record(fmt.Sprintf("aux managerBusy=%t auxBusy=%t", managerBusy, auxBusy))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		opts := Options{Paths: paths, Now: time.Now, Log: io.Discard, Test: true}
		decision := make(chan struct{}, 1)
		opts.Ready = func() { decision <- struct{}{} }
		errCh := make(chan error, 1)
		go func() { errCh <- Run(ctx, opts) }()
		select {
		case <-decision:
			coordWriteMarker(marker, "ready")
		case err := <-errCh:
			t.Fatalf("helper run exited before ready: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("helper run did not become ready")
		}
		err := <-errCh
		if err != nil {
			t.Fatalf("helper run exit: %v", err)
		}
		os.Exit(0)
	case "hold_manager_locks":
		// An independent process holds the real manager and auxiliary locks so
		// the exact successor can be started and paused before it may claim.
		release := coordHelperTakeLock(t, paths)
		defer release()
		auxRelease, err := platform.AcquireTestManagerLock(paths)
		if err != nil {
			t.Fatalf("helper hold aux lock: %v", err)
		}
		defer auxRelease()
		coordWriteMarker(marker, "locked")
		select {}
	case "predecessor_spawn_block":
		// This process is a real serving predecessor: it owns manager.lock, the
		// auxiliary test lock and its private endpoint, accepts a real v2
		// handoff over IPC, and runs the production exit path. The wrapper adds
		// no state of its own: it calls the same spawnSuccessor once (the
		// override is cleared only for that call) and pauses after the real
		// cmd.Start while the predecessor still owns both locks.
		releasePath := os.Getenv(coordHelperReleaseEnv)
		if releasePath == "" {
			t.Fatal("helper spawn release path missing")
		}
		if journal, _ := coordHelperJournal(t, paths); journal.Version != JournalVersionV2 || journal.Execution != nil {
			t.Fatalf("helper spawn predecessor journal = %+v version=%d", journal.Execution, journal.Version)
		}
		spawnSuccessorOverride = func(s *Server, binding HandoffBinding) (spawnOutcome, error) {
			restore := spawnSuccessorOverride
			spawnSuccessorOverride = nil
			outcome, err := s.spawnSuccessor(binding)
			spawnSuccessorOverride = restore
			coordWriteMarker(marker, fmt.Sprintf("spawned outcome=%s err=%v", outcome, err))
			coordWaitReleaseFile(t, releasePath)
			return outcome, err
		}
		defer func() { spawnSuccessorOverride = nil }()
		opts := coordHelperV2RunOptions(paths)
		opts.Ready = func() { coordWriteMarker(marker+".ready", "ready") }
		if err := Run(context.Background(), opts); err != nil {
			t.Fatalf("helper predecessor run: %v", err)
		}
		os.Exit(0)
	case "predecessor_accept_block":
		// The accepted predecessor is paused inside the real acceptance
		// boundary, after the durable ACK commit and before its reply. It keeps
		// manager.lock and its endpoint: no successor is spawned from here.
		if journal, _ := coordHelperJournal(t, paths); journal.Version != JournalVersionV2 || journal.Execution != nil {
			t.Fatalf("helper accept predecessor journal = %+v version=%d", journal.Execution, journal.Version)
		}
		managerAfterHandoffAccept = func(*Server) {
			coordWriteMarker(marker, "accepted")
			select {}
		}
		defer func() { managerAfterHandoffAccept = nil }()
		opts := coordHelperV2RunOptions(paths)
		opts.Ready = func() { coordWriteMarker(marker+".ready", "ready") }
		if err := Run(context.Background(), opts); err != nil {
			t.Fatalf("helper predecessor run: %v", err)
		}
		os.Exit(0)
	case "claim_pause":
		// The claimed owner is paused after the durable claim and before any
		// endpoint or completion work, while still holding manager.lock.
		candidate, manifest, manifestSHA := coordHelperCandidate(t, paths)
		journal, _ := coordHelperJournal(t, paths)
		binding := coordHelperBinding(t, journal, candidate, manifestSHA)
		opts := coordHelperBoundOptions(paths, candidate, manifest, manifestSHA, &binding)
		release := coordHelperTakeLock(t, paths)
		defer release()
		auxRelease, err := platform.AcquireTestManagerLock(paths)
		if err != nil {
			t.Fatalf("helper claim aux lock: %v", err)
		}
		defer auxRelease()
		server, err := NewServer(opts)
		if err != nil {
			t.Fatalf("helper NewServer: %v", err)
		}
		server.markManagerLockHeld()
		decision, err := server.prepareStartup(&binding)
		if err != nil || decision.Mode != startupModeClaimed || decision.ClaimID == nil {
			t.Fatalf("helper claim decision = %+v err=%v", decision, err)
		}
		coordWriteMarker(marker, "claimed:"+decision.ClaimID.String())
		select {}
	case "claim_socket_live_pause":
		// The real Run owner reaches its verified private endpoint with a durable
		// claim and pauses before any completion commit. The parent pauses the
		// live process (SIGSTOP) and then kills it; nothing is completed here.
		candidate, manifest, manifestSHA := coordHelperCandidate(t, paths)
		journal, _ := coordHelperJournal(t, paths)
		binding := coordHelperBinding(t, journal, candidate, manifestSHA)
		opts := coordHelperBoundOptions(paths, candidate, manifest, manifestSHA, &binding)
		managerAfterClaimEndpointReady = func() {
			coordWriteMarker(marker, "endpoint:"+binding.OperationID.String())
			select {}
		}
		defer func() { managerAfterClaimEndpointReady = nil }()
		if err := Run(context.Background(), opts); err != nil {
			t.Fatalf("helper claimed run: %v", err)
		}
		os.Exit(0)
	case "recovered_stop_force_probe":
		// This process is a real ordinary recovery owner (production Run) for a
		// durable manual stop that its own recovery marks recovered. Its actual
		// ProcessHost is observable through Options.Host, so the matrix can prove
		// directly that no Child or force origin was inherited. No production
		// endpoint or test-copied ownership is added.
		host, err := NewProcessHost(ProcessHostOptions{})
		if err != nil {
			t.Fatalf("helper process host: %v", err)
		}
		opts := coordHelperV2RunOptions(paths)
		opts.Host = host
		opts.Ready = func() {
			journal, _ := coordHelperJournal(t, paths)
			manual := journal.ManualStop
			if manual == nil || !manual.Recovered {
				t.Fatalf("helper did not recover the durable manual stop: %+v", manual)
			}
			live, liveOK := host.LiveIdentity()
			ownership, ownershipOK := host.OwnershipIdentity()
			elapsed, stopOwned := host.StopElapsed(manual.OperationID, manual.Core)
			_, forceOwned, forceErr := host.ForceEligibility(manual.OperationID, manual.Core)
			coordWriteMarker(marker, fmt.Sprintf(
				"stop=%s recovered=%t live=%t live_pid=%d ownership=%t ownership_pid=%d stop_owned=%t elapsed=%s force_owned=%t force_err=%v starts=%d force_signals=%d",
				manual.OperationID, manual.Recovered, liveOK, live.PID, ownershipOK, ownership.PID,
				stopOwned, elapsed, forceOwned, forceErr, host.StartCount(), host.ForceSignalCount()))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := Run(ctx, opts); err != nil {
			t.Fatalf("helper recovered run: %v", err)
		}
		os.Exit(0)
	case "complete_query_block":
		// The exact bound successor completes the original operation, then
		// pauses one operation_result query before the read-only projection and
		// before any reply can leave the process.
		candidate, manifest, manifestSHA := coordHelperCandidate(t, paths)
		journal, _ := coordHelperJournal(t, paths)
		binding := coordHelperBinding(t, journal, candidate, manifestSHA)
		opts := coordHelperBoundOptions(paths, candidate, manifest, manifestSHA, &binding)
		managerHandleGate = func(req lifecycle.Request) {
			if req.Method != lifecycle.MethodOperationResult {
				return
			}
			payload, ok := req.Payload.(*lifecycle.OperationResultPayload)
			if !ok {
				return
			}
			coordWriteMarker(marker, "query:"+payload.OperationID.String())
			select {}
		}
		defer func() { managerHandleGate = nil }()
		opts.Ready = func() { coordWriteMarker(marker+".ready", "ready") }
		if err := Run(context.Background(), opts); err != nil {
			t.Fatalf("helper successor run: %v", err)
		}
		os.Exit(0)
	default:
		t.Fatalf("unknown coordination helper scenario %q", scenario)
	}
}

func coordinationPhase(journal Journal) string {
	if journal.Execution == nil || journal.Execution.Coordination == nil {
		return "none"
	}
	return journal.Execution.Coordination.Phase
}

// startCoordHelperProcess re-executes this test binary in one exclusive helper
// process. The returned wait function must be called once; cleanup kills only
// this test's own PID.
func startCoordHelperProcess(t *testing.T, mode string, overrides map[string]string) (*exec.Cmd, string, func() error) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "helper-"+mode+".marker")
	env := map[string]string{
		coordHelperModeEnv:   mode,
		coordHelperMarkerEnv: marker,
	}
	for key, value := range overrides {
		env[key] = value
	}
	// The helper's own HOME is the explicit private home of this case, so any
	// manager/successor it starts can never fall back to the runner's HOME.
	if home, ok := env[coordHelperHomeEnv]; ok {
		if _, exists := env["HOME"]; !exists {
			env["HOME"] = home
		}
	}
	logPath := marker + ".log"
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	commandRoot := env[coordHelperRootEnv]
	if commandRoot == "" {
		if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
			commandRoot = filepath.Dir(dir)
		} else {
			commandRoot = ownedTestRoot(t, "coord-helper-")
		}
	}
	if _, err := testRoot(commandRoot); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCoordinationProcessHelper$")
	cmd.Env = coordIsolatedEnv(env)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	registerTestCommand(t, cmd, commandRoot)
	waited := false
	t.Cleanup(func() {
		_ = logFile.Close()
		if !waited && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd, marker, func() error {
		waited = true
		return cmd.Wait()
	}
}

// coordIsolatedEnv is the explicit allowlist environment for this matrix's
// test-owned child processes. It drops everything the test runner exports
// (provider, CI or cloud credentials) before a test-owned manager or CLI child
// can inherit it, while keeping only the vetted path/toolchain variables and
// the explicit overrides (private HOME, test root, synthetic marker).
func coordIsolatedEnv(overrides map[string]string) []string {
	return coordAllowlistEnv(overrides, []string{"PATH", "TMPDIR", "HOME", "SUPERVISOR_TEST_OWNERSHIP_DIR"})
}

// coordIsolatedToolEnv additionally keeps the Go build-cache variables (vetted
// paths, not the rest of the environment) for the offline toolchain children.
func coordIsolatedToolEnv(overrides map[string]string) []string {
	return coordAllowlistEnv(overrides, []string{"PATH", "TMPDIR", "HOME", "GOCACHE", "GOMODCACHE"})
}

func coordAllowlistEnv(overrides map[string]string, keys []string) []string {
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

func waitCoordFile(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && len(raw) > 0 {
			return string(raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	logRaw, _ := os.ReadFile(path + ".log")
	t.Fatalf("marker %s was not published; helper log=%s", filepath.Base(path), logRaw)
	return ""
}

// coordWaitReleaseFile is the deterministic release for a paused helper
// barrier. The parent writes the file only after its observations; the helper
// never guesses a timeout.
func coordWaitReleaseFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("release file %s was not published", filepath.Base(path))
}

func coordProcessCommand(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func coordProcessState(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// coordSignalOwned signals only a process whose command is exactly this test's
// private staged copy. PIDs come from the observed process table, never from a
// counter or a guessed value.
func coordSignalOwned(t *testing.T, pid int, executable string, sig syscall.Signal) {
	t.Helper()
	record, err := testValidatedOwnedRecord(pid, executable)
	if err != nil {
		t.Fatal(err)
	}
	if record.process == nil {
		record.process, _ = os.FindProcess(pid)
	}
	if err := record.process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}
func coordKillIfOwned(executable string, pid int) {
	record, err := testValidatedOwnedRecord(pid, executable)
	if err == nil {
		_ = stopTestChild(record)
	}
}

func waitCoordState(t *testing.T, pid int, prefix string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = coordProcessState(t, pid)
		if strings.HasPrefix(last, prefix) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d state = %q, want prefix %q", pid, last, prefix)
}

func coordOperationQueryRequest(queryID, operationID lifecycle.OperationID) lifecycle.Request {
	return lifecycle.Request{
		V:      1,
		ID:     queryID,
		Method: lifecycle.MethodOperationResult,
		Payload: &lifecycle.OperationResultPayload{
			OperationID: operationID,
		},
	}
}

// coordAssertNoCoreInstance proves a paused coordination owner has no Core
// effect: no test Core instance was published under this exclusive root.
func coordAssertNoCoreInstance(t *testing.T, root string) {
	t.Helper()
	if instance, err := platform.ReadTestInstance(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("coordination pause started a Core instance: %+v err=%v", instance, err)
	}
}

// coordPublishedCustom is the publication check used before the live process
// barriers signal a staging writer. It loads the actual published private
// candidate from the versions directory through the production
// coreruntime.LoadCandidate owner (private layout, manifest identity and both
// file digests) and requires exactly one candidate whose executable bytes are
// the expected source. A forced staging failure publishes nothing, so the same
// check fails instead of passing vacuously.
func coordPublishedCustom(paths platform.RuntimePaths, expectedSourceSHA string) (coreruntime.Candidate, error) {
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		return coreruntime.Candidate{}, err
	}
	var found []coreruntime.Candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		executable, err := coreruntime.CoreExecutablePath(filepath.Join(paths.VersionsDir, entry.Name()))
		if err != nil {
			continue
		}
		candidate, manifest, err := coreruntime.LoadCandidate(executable)
		if err != nil || manifest.Build != candidate.Build {
			continue
		}
		raw, err := os.ReadFile(executable)
		if err != nil || coordSha256Hex(raw) != expectedSourceSHA {
			continue
		}
		found = append(found, candidate)
	}
	if len(found) != 1 {
		return coreruntime.Candidate{}, fmt.Errorf("published candidates for source %s: %d, want 1",
			expectedSourceSHA[:8], len(found))
	}
	return found[0], nil
}

// coordAssertCustomPublication is the shared publication assertion: the real
// settings snapshot was published as exactly one verified candidate bound to
// the accepted custom operation, and that operation still has no terminal
// result or completed/failed receipt.
func coordAssertCustomPublication(t *testing.T, paths platform.RuntimePaths, id lifecycle.OperationID, settings lifecycle.Revision, sourceRaw []byte) coreruntime.Candidate {
	t.Helper()
	journal := coordJournalLoad(t, paths)
	execution := journal.Execution
	if execution == nil || execution.OperationID != id || execution.Coordination == nil ||
		execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("published writer lost its accepted record: %+v", execution)
	}
	binding, ok := execution.Coordination.Binding.(*lifecycle.CustomOperationBinding)
	if !ok || binding == nil || binding.SettingsRevision != settings {
		t.Fatalf("custom settings binding = %#v", execution.Coordination.Binding)
	}
	if result, ok := journal.CoordinationResults[id]; ok {
		t.Fatalf("a terminal result exists before the finish commit: %+v", result)
	}
	receipt, found, err := lookupRetained(journal, id)
	if err != nil || !found || receipt.State != lifecycle.CommandStateAccepted {
		t.Fatalf("custom receipt before finish = %+v found=%t err=%v", receipt, found, err)
	}
	published, err := coordPublishedCustom(paths, coordSha256Hex(sourceRaw))
	if err != nil {
		t.Fatalf("no actual published candidate exists: %v", err)
	}
	if published.Build.BinarySHA256 != coordSha256Hex(sourceRaw) ||
		published.Build.CodeSHA256 != coordSha256Hex(sourceRaw) {
		t.Fatalf("published candidate build = %+v", published.Build)
	}
	return published
}

func waitCoordExit(t *testing.T, wait func() error, wantExit int, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case err := <-done:
		if wantExit == 0 {
			if err != nil {
				t.Fatalf("helper exit = %v", err)
			}
			return
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantExit {
			t.Fatalf("helper exit = %v, want %d", err, wantExit)
		}
	case <-time.After(timeout):
		t.Fatal("helper process did not exit")
	}
}

func waitCoordTerminated(t *testing.T, wait func() error, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("process did not exit")
	}
}

// waitCoordRefused requires a non-zero exit without pinning the exact code: the
// final guard's refusal mapping is not the subject of these checks.
func waitCoordRefused(t *testing.T, wait func() error, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a refused instance exited successfully")
		}
	case <-time.After(timeout):
		t.Fatal("refused instance did not exit")
	}
}

func coordJournalLoad(t *testing.T, paths platform.RuntimePaths) Journal {
	t.Helper()
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

func waitCoordJournal(t *testing.T, paths platform.RuntimePaths, timeout time.Duration, ready func(Journal) bool) Journal {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last Journal
	var lastErr error
	for time.Now().Before(deadline) {
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err == nil {
			last, lastErr = store.Load()
			if lastErr == nil && ready(last) {
				return last
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("journal condition not reached: revision=%d execution=%+v err=%v", last.Revision, last.Execution, lastErr)
	return Journal{}
}

func coordSocketReachable(path string) bool {
	conn, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func waitCoordSocket(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if coordSocketReachable(path) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("manager endpoint %s never accepted a connection", filepath.Base(path))
}

// seedCoordAcceptedHandoff is test preparation of the durable accepted record
// a predecessor would have written. It uses the production reducer and the
// actual manifest digest of the staged successor.
func seedCoordAcceptedHandoff(t *testing.T, paths platform.RuntimePaths, candidate coreruntime.Candidate, manifestSHA string) HandoffBinding {
	t.Helper()
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base, err := store.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	digest := coordSha256Hex([]byte("coordination-process-fixture:" + candidate.Build.BuildID))
	accepted, _, err := Reduce(base, AcceptCoordinationEvent{
		ExpectedRevision: base.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: coordHandoffID, RequestDigest: digest, State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding: &lifecycle.HandoffOperationBinding{
			Kind: "handoff", CandidateID: candidate.Build.BuildID,
			SuccessorBuild: candidate.Build, ManifestSHA256: manifestSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(base.Revision, accepted); err != nil {
		t.Fatal(err)
	}
	return HandoffBinding{
		OperationID: coordHandoffID, RequestDigest: digest, AcceptedRevision: accepted.Revision,
		SuccessorBuild: candidate.Build, ManifestSHA256: manifestSHA,
	}
}

// startCoordSpawnPredecessor starts one real helper-owned predecessor that owns
// the manager and auxiliary locks, serves a real v2 handoff accept, then pauses
// its production exit path after the real successor cmd.Start while both locks
// are still held. The returned function waits for that helper process.
func startCoordSpawnPredecessor(t *testing.T, routerB string) (platform.RuntimePaths, coreruntime.Candidate, HandoffBinding, string, *exec.Cmd, string, func() error) {
	t.Helper()
	paths, _ := actualRuntimeRoot(t)
	candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
	verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigrateV2(0); err != nil {
		t.Fatal(err)
	}
	releasePath := filepath.Join(t.TempDir(), "spawn-release")
	env := map[string]string{
		coordHelperRootEnv:      paths.Root,
		coordHelperHomeEnv:      os.Getenv("HOME"),
		coordHelperCandidateEnv: candidate.Path,
		coordHelperReleaseEnv:   releasePath,
		"ROUTER_TEST_INSTANCE":  "1",
	}
	helper, marker, waitHelper := startCoordHelperProcess(t, "predecessor_spawn_block", env)
	waitManagerSocket(t, paths.ManagerSocketPath)
	status := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
	accepted := replyAccepted(t, managerRequest(t, paths.ManagerSocketPath,
		v2HandoffRequest(coordHandoffID, status.Revision, candidate.Build)))
	journal := coordJournalLoad(t, paths)
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("predecessor did not durably accept: %+v", journal.Execution)
	}
	binding := HandoffBinding{
		OperationID:      journal.Execution.OperationID,
		RequestDigest:    journal.Execution.RequestDigest,
		AcceptedRevision: journal.Execution.Coordination.AcceptedRevision,
		SuccessorBuild:   verified.Build,
		ManifestSHA256:   manifestSHA,
	}
	if binding.OperationID != accepted.OperationID || binding.AcceptedRevision != accepted.AcceptedRevision {
		t.Fatalf("accepted binding = %+v ack=%+v", binding, accepted)
	}
	if text := waitCoordFile(t, marker, 20*time.Second); !strings.Contains(text, "outcome=started") {
		t.Fatalf("real spawn barrier marker = %q", text)
	}
	return paths, candidate, binding, releasePath, helper, marker, waitHelper
}

func findCoordProcesses(t *testing.T, executable string) []int {
	t.Helper()
	records, err := testKnownExecutableRecords(executable)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, record := range records {
		current, live, err := testProcessIdentity(record.PID)
		if err != nil {
			t.Fatal(err)
		}
		if live && !strings.HasPrefix(current.State, "Z") && sameTestProcess(*record, current) {
			pids = append(pids, record.PID)
		}
	}
	return pids
}
func killCoordExecutable(t *testing.T, executable string) {
	t.Helper()
	records, err := testKnownExecutableRecords(executable)
	if err != nil {
		t.Error(err)
		return
	}
	for _, record := range records {
		if err := stopTestChild(record); err != nil {
			t.Error(err)
		}
	}
}

func waitCoordProcessCount(t *testing.T, executable string, want int, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last []int
	for time.Now().Before(deadline) {
		last = findCoordProcesses(t, executable)
		if len(last) == want {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s processes = %v, want %d", filepath.Base(executable), last, want)
	return nil
}

// coordCLIExit runs one short-lived CLI and returns its exit code, tolerating
// the intentional non-zero refusal paths.
func coordCLIExit(t *testing.T, binary string, args []string, home string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = coordIsolatedEnv(map[string]string{
		"HOME":                 home,
		"ROUTER_TEST_INSTANCE": "1",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return 0, stdout.String(), stderr.String()
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		t.Fatalf("%s %q: %v", filepath.Base(binary), args, runErr)
	}
	return exitErr.ExitCode(), stdout.String(), stderr.String()
}

func startCoordCLI(t *testing.T, args []string, home string) (*exec.Cmd, func() error) {
	t.Helper()
	commandRoot := ""
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "--test-runtime-root" {
			commandRoot = args[i+1]
			break
		}
	}
	if commandRoot == "" {
		t.Fatal("owned manager command missing explicit test runtime root")
	}
	if _, err := testRoot(commandRoot); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "manager.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = coordIsolatedEnv(map[string]string{
		"HOME":                 home,
		"ROUTER_TEST_INSTANCE": "1",
	})
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	registerTestCommand(t, cmd, commandRoot)
	waited := false
	t.Cleanup(func() {
		_ = logFile.Close()
		if !waited && cmd.Process != nil {
			if cleanupTestOwnedPID(t, cmd.Process.Pid) {
				_, _ = cmd.Process.Wait()
			}
		}
	})
	return cmd, func() error {
		waited = true
		err := cmd.Wait()
		if err != nil {
			raw, _ := os.ReadFile(logPath)
			t.Logf("manager %s exit=%v log=%s", filepath.Base(args[0]), err, raw)
		}
		return err
	}
}

func coordConfigureActualCore(t *testing.T, socket string, candidate coreruntime.Candidate, core actualCoreState, managerPID int) lifecycle.ManagerStatus {
	t.Helper()
	status := replyStatus(t, managerRequest(t, socket, statusRequest()))
	configured := replyAccepted(t, managerRequest(t, socket, lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "coordination-process-matrix", CandidateID: candidate.CandidateID,
		},
	}))
	replyAccepted(t, managerRequest(t, socket, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.AcceptedRevision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	}))
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		status = replyStatus(t, managerRequest(t, socket, statusRequest()))
		completed := false
		for _, receipt := range status.RecentCommands {
			if receipt.ID == opB && receipt.State == lifecycle.CommandCompleted {
				completed = true
			}
		}
		if status.Core.State == lifecycle.CoreVerified && status.Core.Identity != nil && completed {
			registerTestExternalChild(t, int(status.Core.Identity.PID), managerPID, candidate.Path, filepath.Dir(filepath.Dir(filepath.Dir(candidate.Path))))
			return status
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("actual Core did not become verified: %+v", status.Core)
	return lifecycle.ManagerStatus{}
}

// buildCoordOldCLI unpacks the fixed pre-amendment commit from git archive into
// this test's exclusive private directory and builds it there. It never
// checks out, resets or borrows a sibling/current binary.
func buildCoordOldCLI(t *testing.T) (string, string, bool) {
	t.Helper()
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatalf("go env GOMOD: %v", err)
	}
	moduleRoot := filepath.Dir(strings.TrimSpace(string(gomod)))
	dir := filepath.Join(t.TempDir(), "old-router-"+coordOldCommit[:8])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := exec.Command("git", "-C", moduleRoot, "archive", coordOldCommit)
	tar := exec.Command("tar", "-x", "-C", dir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	tar.Stdin = pipe
	var archiveErr, tarErr bytes.Buffer
	archive.Stderr = &archiveErr
	tar.Stderr = &tarErr
	if err := tar.Start(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Run(); err != nil {
		_ = tar.Wait()
		t.Logf("NOT_RUN: git archive %s unavailable: %v %s", coordOldCommit[:8], err, archiveErr.String())
		return "", "", false
	}
	if err := tar.Wait(); err != nil {
		t.Logf("NOT_RUN: git archive extraction unavailable: %v %s", err, tarErr.String())
		return "", "", false
	}
	bin := filepath.Join(dir, "router-old")
	// coordOldCommit predates the rename, so its archived tree only has
	// ./cmd/router. This deliberately builds that frozen old CLI.
	build := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/router")
	build.Dir = dir
	build.Env = coordIsolatedToolEnv(map[string]string{
		"GOTOOLCHAIN": "local",
		"GOPROXY":     "off",
		"GOSUMDB":     "off",
	})
	var buildOut bytes.Buffer
	build.Stdout = &buildOut
	build.Stderr = &buildOut
	if err := build.Run(); err != nil {
		t.Logf("NOT_RUN: old CLI build %s unavailable offline: %v %s", coordOldCommit[:8], err, buildOut.String())
		return "", "", false
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	sha := coordSha256Hex(raw)
	t.Logf("old CLI commit=%s builtSHA256=%s", coordOldCommit, sha)
	return bin, sha, true
}

// TestCoordRegistrationPublicationCheckIsNotVacuous proves the publication
// assertion used before the live SIGSTOP/SIGKILL barriers is not satisfied by
// the customBeforeFinishCommit seam alone: when the real staging owner is
// forced to fail, nothing is published and that same check must fail. No
// production state outside this test's private runtime root is touched.
func TestCoordRegistrationPublicationCheckIsNotVacuous(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, store := customRegistrationServer(t)
	paths := server.opts.Paths
	id := lifecycle.OperationID("89898989898989898989898989898989")
	routerPath, raw := writeCustomRouter(t, "")
	snapshot := writeCustomSnapshot(t, paths, id, 5, routerPath)
	forced := false
	customStage = func(context.Context, string, platform.RuntimePaths) (coreruntime.Candidate, error) {
		forced = true
		return coreruntime.Candidate{}, &coreruntime.StageError{Code: coreruntime.CodeRuntimeIO}
	}
	finished := make(chan struct{}, 1)
	customAfterFinishAttempt = func(error) { finished <- struct{}{} }
	base, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	reply := server.Handle(context.Background(), customRegisterRequest(id, base.Revision, 5, coordSha256Hex(snapshot)))
	if reply.Error != nil {
		t.Fatalf("register reply = %+v", reply.Error)
	}
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("the forced staging failure never reached the finish attempt")
	}
	if !forced {
		t.Fatal("the real staging owner was not exercised")
	}
	if _, err := coordPublishedCustom(paths, coordSha256Hex(raw)); err == nil {
		t.Fatal("the publication assertion passed although staging was forced to fail")
	}
	after := coordJournalLoad(t, paths)
	result, ok := after.CoordinationResults[id]
	if !ok || result.State != lifecycle.CoordinationStateFailed || result.Candidate != nil {
		t.Fatalf("forced staging failure result = %+v", result)
	}
	if after.Execution != nil {
		t.Fatalf("forced staging failure left an execution: %+v", after.Execution)
	}
}

func TestCoordRealProcessMatrix(t *testing.T) {
	routerA := buildActualRouterVersion(t, "0.3.0")
	routerB := buildActualRouterVersion(t, "0.4.0")

	t.Run("handoff_accepted_spawn_claim_socket_complete_core_stream", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		upstream, streamCalls, releaseChunks := startFakeStreamUpstream(t)
		t.Cleanup(func() { releaseChunks(); upstream.Close() })
		paths, root := actualRuntimeRoot(t)
		candidateA := stageActualCandidateVersion(t, routerA, paths, "0.3.0", lifecycle.Pairing{})
		candidateB := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verifiedB, manifestB, manifestBSHA, err := VerifyManagerCandidate(paths, candidateB.Path)
		if err != nil {
			t.Fatal(err)
		}
		if verifiedB.Build != candidateB.Build || manifestB.Build != candidateB.Build {
			t.Fatalf("successor identity = %+v manifest=%+v", verifiedB.Build, manifestB.Build)
		}
		t.Logf("A build=%s code=%s binary=%s", candidateA.Build.BuildID, candidateA.Build.CodeSHA256, candidateA.Build.BinarySHA256)
		t.Logf("B build=%s code=%s binary=%s manifestSHA256=%s endpoint=%s", candidateB.Build.BuildID,
			candidateB.Build.CodeSHA256, candidateB.Build.BinarySHA256, manifestBSHA, paths.ManagerSocketPath)
		t.Cleanup(func() {
			killCoordExecutable(t, candidateA.Path)
			killCoordExecutable(t, candidateB.Path)
		})
		core := prepareActualCoreState(t, routerA, paths, upstream.URL+"/v1")

		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		predecessor, waitPredecessor := startCoordCLI(t, []string{
			candidateA.Path, "supervise", "run", "--test-runtime-root", root,
		}, os.Getenv("HOME"))
		waitManagerSocket(t, paths.ManagerSocketPath)
		status := coordConfigureActualCore(t, paths.ManagerSocketPath, candidateA, core, predecessor.Process.Pid)
		corePID := int(status.Core.Identity.PID)
		coreIdentity := *status.Core.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, corePID) })
		// Prove the source observer while A still owns its direct child; a late
		// external identity snapshot cannot replace A's creation receipt.
		requireTestSourceCoreCreation(t, predecessor, root, candidateA.Path, corePID)

		// One continuous stream is open before the handoff and must survive both
		// managers. The upstream holds the final chunk until after completion.
		resp, reader := openActualStream(t, core)
		defer resp.Body.Close()
		var lines []string
		readActualStreamUntil(t, reader, &lines, "one")

		accepted := replyAccepted(t, managerRequest(t, paths.ManagerSocketPath,
			v2HandoffRequest(coordHandoffID, status.Revision, candidateB.Build)))
		if accepted.OperationID != coordHandoffID || accepted.AcceptedRevision != status.Revision+1 {
			t.Fatalf("handoff accepted = %+v", accepted)
		}
		// The predecessor's real exit path spawns the frozen successor; the
		// accepted revision and binding are the only inputs.
		predecessorDone := make(chan error, 1)
		go func() { predecessorDone <- waitPredecessor() }()
		select {
		case err := <-predecessorDone:
			if err != nil {
				_ = predecessor.Process.Kill()
				t.Fatalf("predecessor exit = %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("predecessor did not exit after accepting the handoff")
		}
		// Exactly one successor process exists, and it is the exact staged B
		// copy. This is the observed at-most-once spawn, not a counter.
		successorPIDs := waitCoordProcessCount(t, candidateB.Path, 1, 20*time.Second)
		successorPID := successorPIDs[0]
		t.Cleanup(func() { cleanupTestOwnedPID(t, successorPID) })
		journal := waitCoordJournal(t, paths, 25*time.Second, func(j Journal) bool {
			if j.Execution != nil || !coordSocketReachable(paths.ManagerSocketPath) {
				return false
			}
			result, ok := j.CoordinationResults[coordHandoffID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		if journal.Revision != accepted.AcceptedRevision+2 {
			t.Fatalf("completed revision = %d, want %d (claim then complete)", journal.Revision, accepted.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[coordHandoffID]
		if result.ResultCode != lifecycle.CoordinationResultHandoffCompleted || result.CompletedRevision == nil ||
			*result.CompletedRevision != journal.Revision {
			t.Fatalf("handoff result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != candidateB.Build || stored.ManifestSHA256 == "" {
			t.Fatalf("frozen binding rewritten: %#v", result.Binding)
		}
		// The successor endpoint is its own private socket, not the
		// predecessor's stale path.
		info, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("successor endpoint = %+v, %v", info, err)
		}

		// The second manager did not start, signal or adopt the Core: the same
		// PID/identity still serves the already-open stream.
		successorStatus := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
		if successorStatus.ManagerBuild != candidateB.Build {
			t.Fatalf("successor build = %+v, want %+v", successorStatus.ManagerBuild, candidateB.Build)
		}
		if successorStatus.Core.Identity == nil || *successorStatus.Core.Identity != coreIdentity {
			t.Fatalf("successor Core projection = %+v, want identity %+v", successorStatus.Core, coreIdentity)
		}
		if successorStatus.Core.State == lifecycle.CoreAbsent {
			t.Fatalf("successor reported the live Core absent: %+v", successorStatus.Core)
		}
		instance, err := platform.ReadTestInstance(root)
		if err != nil || int(instance.PID) != corePID || instance.StartedAt != coreIdentity.StartedAt {
			t.Fatalf("Core instance changed across handoff: %+v, %v", instance, err)
		}
		releaseChunks()
		readActualStreamUntil(t, reader, &lines, "two")
		readActualStreamDone(t, reader, &lines)
		if streamCalls.Load() != 1 {
			t.Fatalf("handoff dispatched the upstream again: calls=%d", streamCalls.Load())
		}
		if err := syscall.Kill(corePID, 0); err != nil {
			t.Fatalf("Core died during handoff: %v", err)
		}

		// LABEL: invalid stop id only. `coordStopID` was never accepted by any
		// manager, so this refusal is the manual-stop lookup (server.go
		// handleForce: manual == nil || manual.OperationID != StopOperationID)
		// and it happens before any ProcessHost Child check. It is retained as
		// the invalid-id case only; it is NOT evidence that the successor lost
		// Child/force authority. The dedicated
		// recovered_stop_force_is_refused_without_child_authority case supplies
		// that proof with a genuine accepted/recovered stop ID and direct
		// ProcessHost observation.
		beforeForce := readJournalBytes(t, paths.ManagerStatePath)
		force := managerRequest(t, paths.ManagerSocketPath, lifecycle.Request{
			V: 1, ID: coordForceID, Method: lifecycle.MethodForceStop,
			ExpectedRevision: revision(successorStatus.Revision), ExpectedCore: identityPtr(coreIdentity),
			Payload: &lifecycle.ForceStopPayload{StopOperationID: coordStopID},
		})
		if force.Error == nil || force.Error.Code != lifecycle.CodeCoreStopNotCurrent {
			t.Fatalf("successor force reply = %+v", force)
		}
		if !bytes.Equal(beforeForce, readJournalBytes(t, paths.ManagerStatePath)) {
			t.Fatal("a refused force wrote the journal")
		}
		if err := syscall.Kill(corePID, 0); err != nil {
			t.Fatalf("Core was signalled by a foreign force request: %v", err)
		}

		// Both managers gone: the Core keeps serving and its identity is
		// unchanged. This is the "both GUIs disappeared" boundary.
		coordSignalOwned(t, successorPID, candidateB.Path, syscall.SIGKILL)
		waitCoordProcessCount(t, candidateB.Path, 0, 15*time.Second)
		if err := syscall.Kill(corePID, 0); err != nil {
			t.Fatalf("Core died with both managers: %v", err)
		}
		facts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
		if err != nil || facts.Identity != coreIdentity {
			t.Fatalf("Core identity changed after both managers exited: %+v err=%v", facts.Identity, err)
		}
		afterResp, afterReader := openActualStream(t, core)
		defer afterResp.Body.Close()
		var afterLines []string
		readActualStreamDone(t, afterReader, &afterLines)
		if streamCalls.Load() != 2 {
			t.Fatalf("Core was restarted to serve the post-manager stream: calls=%d", streamCalls.Load())
		}
	})

	t.Run("accepted_writer_crash_before_spawn_helps_exact_successor", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidateB := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidateB.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		_, marker, wait := startCoordHelperProcess(t, "accept_then_exit", env)
		text := waitCoordFile(t, marker, 20*time.Second)
		if !strings.HasPrefix(text, "accepted:"+coordHandoffID.String()+":") {
			t.Fatalf("accept marker = %q", text)
		}
		waitCoordExit(t, wait, 0, 20*time.Second)
		journal := coordJournalLoad(t, paths)
		if journal.Revision != base.Revision+1 || coordinationPhase(journal) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("accepted crash journal = %+v", journal.Execution)
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("accepted crash opened an endpoint: %v", err)
		}
		binding := HandoffBinding{
			OperationID:      journal.Execution.OperationID,
			RequestDigest:    journal.Execution.RequestDigest,
			AcceptedRevision: journal.Execution.Coordination.AcceptedRevision,
			SuccessorBuild:   candidateB.Build,
			ManifestSHA256:   journal.Execution.Coordination.Binding.(*lifecycle.HandoffOperationBinding).ManifestSHA256,
		}
		if binding.SuccessorBuild != candidateB.Build {
			t.Fatalf("accepted binding build = %+v", binding.SuccessorBuild)
		}
		// A fresh exact lock holder helps the accepted operation instead of
		// declaring it abandoned or rebasing its expected revision.
		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		successor, waitSuccessor := startCoordCLI(t, argv, os.Getenv("HOME"))
		_ = successor
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		completed := waitCoordJournal(t, paths, 20*time.Second, func(j Journal) bool {
			if j.Execution != nil {
				return false
			}
			result, ok := j.CoordinationResults[binding.OperationID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		if completed.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("accepted help revision = %d, want %d", completed.Revision, binding.AcceptedRevision+2)
		}
		result := completed.CoordinationResults[binding.OperationID]
		if result.ResultCode != lifecycle.CoordinationResultHandoffCompleted {
			t.Fatalf("accepted help result = %+v", result)
		}
		if err := successor.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitSuccessor, 0, 20*time.Second)
	})

	t.Run("claim_crash_then_exact_owner_abandons", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)

		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		_, marker, wait := startCoordHelperProcess(t, "claim_then_exit", env)
		markerText := waitCoordFile(t, marker, 20*time.Second)
		waitCoordExit(t, wait, 0, 20*time.Second)
		if !strings.HasPrefix(markerText, "claimed:") {
			t.Fatalf("claim marker = %q", markerText)
		}
		journal := coordJournalLoad(t, paths)
		if coordinationPhase(journal) != lifecycle.CoordinationStateClaimed ||
			journal.Execution.Coordination.ClaimID == nil || journal.Revision != binding.AcceptedRevision+1 {
			t.Fatalf("claimed journal = %+v", journal.Execution)
		}
		claimID := *journal.Execution.Coordination.ClaimID
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a crash at claim opened an endpoint: %v", err)
		}

		// A new exact-bound process really takes the lock, proves the old
		// claimant lost it, records the same-ID abandoned result and exits. It
		// never completes or replays the original operation.
		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "abandon_then_exit", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultHandoffAbandoned) ||
			!strings.Contains(text, "phase=none") {
			t.Fatalf("abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		journal = coordJournalLoad(t, paths)
		if journal.Execution != nil || journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("abandoned journal = %+v revision=%d", journal.Execution, journal.Revision)
		}
		abandoned := journal.CoordinationResults[binding.OperationID]
		if abandoned.State != lifecycle.CoordinationStateFailed ||
			abandoned.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("abandoned result = %+v", abandoned)
		}
		stored, ok := abandoned.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild ||
			stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("abandon rebased the binding: %#v", abandoned.Binding)
		}
		if journal.Execution != nil && journal.Execution.Coordination != nil &&
			journal.Execution.Coordination.ClaimID != nil && *journal.Execution.Coordination.ClaimID != claimID {
			t.Fatal("abandon replaced the recorded claim identity")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("abandon opened an endpoint: %v", err)
		}

		// Ordinary recovery is allowed only after the dedicated abandoned
		// terminal commit, and it serves without any handoff result.
		manager, waitManager := startCoordCLI(t, []string{
			verified.Path, "supervise", "run", "--test-runtime-root", paths.Root,
		}, os.Getenv("HOME"))
		_ = manager
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		ordinary := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
		if ordinary.ManagerBuild != verified.Build {
			t.Fatalf("ordinary manager build = %+v", ordinary.ManagerBuild)
		}
		if err := manager.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitManager, 0, 20*time.Second)
	})

	t.Run("socket_before_complete_crash_is_not_success", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		_, marker, wait := startCoordHelperProcess(t, "claim_socket_then_exit", env)
		if text := waitCoordFile(t, marker, 20*time.Second); !strings.HasPrefix(text, "socket:") {
			t.Fatalf("socket marker = %q", text)
		}
		waitCoordExit(t, wait, 0, 20*time.Second)
		journal := coordJournalLoad(t, paths)
		if coordinationPhase(journal) != lifecycle.CoordinationStateClaimed {
			t.Fatalf("socket crash journal = %+v", journal.Execution)
		}
		if _, ok := journal.CoordinationResults[coordHandoffID]; ok {
			t.Fatalf("a socket before complete fabricated a result: %+v", journal.CoordinationResults[coordHandoffID])
		}
		info, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("socket crash left no endpoint evidence: %+v, %v", info, err)
		}
		if coordSocketReachable(paths.ManagerSocketPath) {
			t.Fatal("the crashed claimant endpoint still accepts connections")
		}

		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "abandon_then_exit", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultHandoffAbandoned) {
			t.Fatalf("abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		journal = coordJournalLoad(t, paths)
		result := journal.CoordinationResults[binding.OperationID]
		if result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("socket crash result = %+v", result)
		}
		// The stale socket was not reused as a completion. A later ordinary
		// start may replace it only through the real stale-endpoint path.
		manager, waitManager := startCoordCLI(t, []string{
			verified.Path, "supervise", "run", "--test-runtime-root", paths.Root,
		}, os.Getenv("HOME"))
		_ = manager
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		if err := manager.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitManager, 0, 20*time.Second)
	})

	t.Run("registration_capture_crash_before_ack", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		journal, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		id := lifecycle.OperationID("81818181818181818181818181818181")
		snapshotDir := filepath.Join(paths.Root, "custom-snapshots")
		if err := platform.EnsurePrivateDir(snapshotDir); err != nil {
			t.Fatal(err)
		}
		routerPath := filepath.Join(t.TempDir(), "custom-router")
		if err := os.WriteFile(routerPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		snapshot := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"7","router_path":%q}`, routerPath))
		if err := os.WriteFile(filepath.Join(snapshotDir, id.String()+".json"), snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperOperationEnv: id.String(),
			coordHelperSnapshotEnv:  coordSha256Hex(snapshot),
			coordHelperSettingsEnv:  "7",
			"ROUTER_TEST_INSTANCE":  "1",
		}
		cmd, marker, wait := startCoordHelperProcess(t, "registration_capture_block", env)
		if text := waitCoordFile(t, marker, 20*time.Second); text != "captured" {
			t.Fatalf("capture marker = %q", text)
		}
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = wait()
		after := coordJournalLoad(t, paths)
		if after.Revision != journal.Revision || after.Execution != nil {
			t.Fatalf("capture crash advanced the journal: %+v", after)
		}
		if _, ok := after.CoordinationResults[id]; ok {
			t.Fatalf("capture crash fabricated a result: %+v", after.CoordinationResults[id])
		}
		if _, ok := after.CoordinationResults[id]; ok {
			t.Fatal("capture crash published an operation result")
		}
	})

	t.Run("registration_dead_writer_is_abandoned_by_new_lock_owner", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		id := lifecycle.OperationID("82828282828282828282828282828282")
		snapshotDir := filepath.Join(paths.Root, "custom-snapshots")
		if err := platform.EnsurePrivateDir(snapshotDir); err != nil {
			t.Fatal(err)
		}
		routerPath := filepath.Join(t.TempDir(), "custom-router")
		routerRaw := []byte("#!/bin/sh\nexit 0\n")
		if err := os.WriteFile(routerPath, routerRaw, 0o700); err != nil {
			t.Fatal(err)
		}
		snapshot := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"9","router_path":%q}`, routerPath))
		if err := os.WriteFile(filepath.Join(snapshotDir, id.String()+".json"), snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperOperationEnv: id.String(),
			coordHelperSnapshotEnv:  coordSha256Hex(snapshot),
			coordHelperSettingsEnv:  "9",
			"ROUTER_TEST_INSTANCE":  "1",
		}
		cmd, marker, wait := startCoordHelperProcess(t, "registration_finish_block", env)
		if text := waitCoordFile(t, marker+".barrier", 30*time.Second); text != "finishing" {
			t.Fatalf("finish marker = %q", text)
		}
		acceptedJournal := coordJournalLoad(t, paths)
		if coordinationPhase(acceptedJournal) != lifecycle.CoordinationStateAccepted ||
			acceptedJournal.Execution == nil || acceptedJournal.Execution.OperationID != id {
			t.Fatalf("accepted registration journal = %+v", acceptedJournal.Execution)
		}
		// The customBeforeFinishCommit seam also fires on a staging failure, so
		// the barrier alone proves nothing about publication. Independently load
		// the actual published binary and manifest, and require the expected
		// source hash plus settings binding with no terminal receipt/result yet.
		coordAssertCustomPublication(t, paths, id, lifecycle.Revision(9), routerRaw)
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = wait()
		afterCrash := coordJournalLoad(t, paths)
		if afterCrash.Revision != acceptedJournal.Revision ||
			coordinationPhase(afterCrash) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("dead writer changed its accepted record: %+v", afterCrash.Execution)
		}
		if _, ok := afterCrash.CoordinationResults[id]; ok {
			t.Fatalf("dead writer fabricated a result: %+v", afterCrash.CoordinationResults[id])
		}

		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "ordinary_abandon_custom", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultCustomRegistrationAbandon) ||
			!strings.Contains(text, "candidate=false") {
			t.Fatalf("custom abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		abandoned := coordJournalLoad(t, paths)
		result := abandoned.CoordinationResults[id]
		if result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon || result.Candidate != nil {
			t.Fatalf("custom abandonment = %+v", result)
		}
		if abandoned.Execution != nil {
			t.Fatalf("custom abandonment left an execution: %+v", abandoned.Execution)
		}
	})

	t.Run("registration_live_paused_writer_keeps_busy", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		id := lifecycle.OperationID("83838383838383838383838383838383")
		snapshotDir := filepath.Join(paths.Root, "custom-snapshots")
		if err := platform.EnsurePrivateDir(snapshotDir); err != nil {
			t.Fatal(err)
		}
		routerPath := filepath.Join(t.TempDir(), "custom-router")
		routerRaw := []byte("#!/bin/sh\nexit 0\n")
		if err := os.WriteFile(routerPath, routerRaw, 0o700); err != nil {
			t.Fatal(err)
		}
		snapshot := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"11","router_path":%q}`, routerPath))
		if err := os.WriteFile(filepath.Join(snapshotDir, id.String()+".json"), snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperOperationEnv: id.String(),
			coordHelperSnapshotEnv:  coordSha256Hex(snapshot),
			coordHelperSettingsEnv:  "11",
			"ROUTER_TEST_INSTANCE":  "1",
		}
		cmd, marker, wait := startCoordHelperProcess(t, "registration_finish_block", env)
		if text := waitCoordFile(t, marker+".barrier", 30*time.Second); text != "finishing" {
			t.Fatalf("finish marker = %q", text)
		}
		accepted := coordJournalLoad(t, paths)
		if coordinationPhase(accepted) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("paused writer journal = %+v", accepted.Execution)
		}
		// Before the live pause, independently prove the writer really published
		// the expected source and manifest and has no terminal result yet.
		coordAssertCustomPublication(t, paths, id, lifecycle.Revision(11), routerRaw)
		if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		// A live but paused writer still owns the actual manager lock. No second
		// writer may steal it, and the durable accepted record does not expire.
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("a live paused writer lost manager.lock")
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		time.Sleep(300 * time.Millisecond)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a live paused writer's accepted record changed")
		}
		if _, ok := accepted.CoordinationResults[id]; ok {
			t.Fatalf("paused writer fabricated a result: %+v", accepted.CoordinationResults[id])
		}
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = wait()
		// After the writer is really gone, the new lock owner performs only the
		// dedicated same-ID abandonment.
		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "ordinary_abandon_custom", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultCustomRegistrationAbandon) {
			t.Fatalf("custom abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		after := coordJournalLoad(t, paths)
		if result := after.CoordinationResults[id]; result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon {
			t.Fatalf("post-pause abandonment = %+v", result)
		}
	})

	t.Run("cleanup_order_keeps_manager_lock_last", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		env := map[string]string{
			coordHelperRootEnv:     paths.Root,
			coordHelperHomeEnv:     os.Getenv("HOME"),
			"ROUTER_TEST_INSTANCE": "1",
		}
		cmd, marker, wait := startCoordHelperProcess(t, "run_cleanup_order", env)
		if text := waitCoordFile(t, marker, 20*time.Second); text != "ready" {
			t.Fatalf("order helper ready marker = %q", text)
		}
		waitCoordSocket(t, paths.ManagerSocketPath, 15*time.Second)
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, wait, 0, 20*time.Second)
		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		foundSocket, foundAux := false, false
		for _, line := range lines {
			switch {
			case strings.HasPrefix(line, "socket "):
				foundSocket = true
				if line != "socket managerBusy=true auxBusy=true" {
					t.Fatalf("socket cleanup order = %q", line)
				}
			case strings.HasPrefix(line, "aux "):
				foundAux = true
				if line != "aux managerBusy=true auxBusy=false" {
					t.Fatalf("auxiliary unlock order = %q", line)
				}
			}
		}
		if !foundSocket || !foundAux {
			t.Fatalf("cleanup observations missing: %q", raw)
		}
		// Both locks are free only after the real process exit.
		release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0)
		if err != nil {
			t.Fatalf("manager.lock not released last: %v", err)
		}
		_ = release()
		aux, err := platform.AcquireTestManagerLock(paths)
		if err != nil {
			t.Fatalf("auxiliary lock not released: %v", err)
		}
		_ = aux()
	})

	t.Run("ordinary_manager_crash_preserves_core_stream", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		upstream, streamCalls, releaseChunks := startFakeStreamUpstream(t)
		t.Cleanup(func() { releaseChunks(); upstream.Close() })
		paths, root := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerA, paths, "0.3.0", lifecycle.Pairing{})
		core := prepareActualCoreState(t, routerA, paths, upstream.URL+"/v1")
		manager, waitManager := startCoordCLI(t, []string{
			candidate.Path, "supervise", "run", "--test-runtime-root", root,
		}, os.Getenv("HOME"))
		waitManagerSocket(t, paths.ManagerSocketPath)
		status := coordConfigureActualCore(t, paths.ManagerSocketPath, candidate, core, manager.Process.Pid)
		corePID := int(status.Core.Identity.PID)
		coreIdentity := *status.Core.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, corePID) })
		resp, reader := openActualStream(t, core)
		defer resp.Body.Close()
		var lines []string
		readActualStreamUntil(t, reader, &lines, "one")
		if err := manager.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitManager, 15*time.Second)
		if err := syscall.Kill(corePID, 0); err != nil {
			t.Fatalf("ordinary manager crash killed the Core: %v", err)
		}
		releaseChunks()
		readActualStreamUntil(t, reader, &lines, "two")
		readActualStreamDone(t, reader, &lines)
		if streamCalls.Load() != 1 {
			t.Fatalf("ordinary manager crash restarted the upstream: calls=%d", streamCalls.Load())
		}
		facts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
		if err != nil || facts.Identity != coreIdentity {
			t.Fatalf("ordinary crash changed the Core identity: %+v err=%v", facts.Identity, err)
		}
	})

	t.Run("spawn_after_real_start_paused_preclaim_then_completes", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)
		env := map[string]string{
			coordHelperRootEnv:     paths.Root,
			coordHelperHomeEnv:     os.Getenv("HOME"),
			"ROUTER_TEST_INSTANCE": "1",
		}
		// An independent process really owns manager.lock and the auxiliary
		// lock while the exact product successor argv is started.
		holder, holderMarker, waitHolder := startCoordHelperProcess(t, "hold_manager_locks", env)
		t.Cleanup(func() { _ = holder.Process.Kill() })
		if text := waitCoordFile(t, holderMarker, 20*time.Second); text != "locked" {
			t.Fatalf("lock holder marker = %q", text)
		}
		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		_, waitSuccessor := startCoordCLI(t, argv, os.Getenv("HOME"))
		pids := waitCoordProcessCount(t, candidate.Path, 1, 20*time.Second)
		successorPID := pids[0]
		t.Cleanup(func() { coordKillIfOwned(candidate.Path, successorPID) })
		if successorPID == holder.Process.Pid {
			t.Fatal("the lock holder and the successor are the same process")
		}
		// The real bound process waits preclaim because the independent old
		// owner still holds manager.lock. It is paused there (its parent is this
		// long-lived test process, so the stopped process group is not orphaned).
		coordSignalOwned(t, successorPID, candidate.Path, syscall.SIGSTOP)
		waitCoordState(t, successorPID, "T", 10*time.Second)
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("the old owner lost manager.lock at the preclaim barrier")
		}
		if release, err := platform.AcquireTestManagerLock(paths); err == nil {
			_ = release()
			t.Fatal("the old owner lost the auxiliary lock at the preclaim barrier")
		}
		paused := coordJournalLoad(t, paths)
		if paused.Revision != binding.AcceptedRevision || coordinationPhase(paused) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("paused preclaim journal = %+v revision=%d", paused.Execution, paused.Revision)
		}
		if _, ok := paused.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("a paused preclaim successor fabricated a result: %+v", paused.CoordinationResults[binding.OperationID])
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the paused successor opened an endpoint while blocked: %v", err)
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		time.Sleep(250 * time.Millisecond)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a paused preclaim successor changed the accepted record")
		}
		coordAssertNoCoreInstance(t, paths.Root)

		// Release the old owner only after the observations. The exact successor
		// then continues the original accepted operation.
		if err := holder.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitHolder, 20*time.Second)
		coordSignalOwned(t, successorPID, candidate.Path, syscall.SIGCONT)
		journal := waitCoordJournal(t, paths, 25*time.Second, func(j Journal) bool {
			if j.Execution != nil || !coordSocketReachable(paths.ManagerSocketPath) {
				return false
			}
			result, ok := j.CoordinationResults[binding.OperationID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		if journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("preclaim-resume revision = %d, want %d", journal.Revision, binding.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[binding.OperationID]
		if result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			result.CompletedRevision == nil || *result.CompletedRevision != journal.Revision {
			t.Fatalf("preclaim-resume result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild || stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("preclaim-resume rebound the handoff: %#v", result.Binding)
		}
		if len(journal.CoordinationResults) != 1 {
			t.Fatalf("preclaim-resume created another coordination ID: %+v", journal.CoordinationResults)
		}
		if resumed := findCoordProcesses(t, candidate.Path); len(resumed) != 1 || resumed[0] != successorPID {
			t.Fatalf("preclaim-resume processes = %v, want the paused exact pid %d", resumed, successorPID)
		}
		status := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
		if status.ManagerBuild != candidate.Build {
			t.Fatalf("resumed successor build = %+v, want %+v", status.ManagerBuild, candidate.Build)
		}
		coordAssertNoCoreInstance(t, paths.Root)

		coordSignalOwned(t, successorPID, candidate.Path, syscall.SIGINT)
		waitCoordProcessCount(t, candidate.Path, 0, 20*time.Second)
		waitCoordExit(t, waitSuccessor, 0, 20*time.Second)
	})

	t.Run("spawn_after_real_start_killed_preclaim_helps_exact_successor", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, candidate, binding, releasePath, helper, _, waitHelper := startCoordSpawnPredecessor(t, routerB)
		pids := waitCoordProcessCount(t, candidate.Path, 1, 20*time.Second)
		killedPID := pids[0]
		t.Cleanup(func() { coordKillIfOwned(candidate.Path, killedPID) })
		coordSignalOwned(t, killedPID, candidate.Path, syscall.SIGSTOP)
		waitCoordState(t, killedPID, "T", 10*time.Second)
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("the predecessor released manager.lock before the observed spawn barrier")
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		// The spawned successor dies before it can take the lock or claim. This
		// is the exact post-cmd.Start, pre-claim crash the old matrix could not
		// drive: the old owner still holds the lock at this instant.
		coordSignalOwned(t, killedPID, candidate.Path, syscall.SIGKILL)
		waitCoordState(t, killedPID, "Z", 10*time.Second)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a preclaim successor crash wrote the accepted record")
		}
		paused := coordJournalLoad(t, paths)
		if paused.Revision != binding.AcceptedRevision || coordinationPhase(paused) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("preclaim crash journal = %+v revision=%d", paused.Execution, paused.Revision)
		}
		if result, ok := paused.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("a preclaim crash fabricated a result: %+v", result)
		}
		coordAssertNoCoreInstance(t, paths.Root)

		// The old owner now dies too. The accepted record must survive without
		// a spawn_failed terminal commit.
		if err := helper.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitHelper, 20*time.Second)
		waitCoordProcessCount(t, candidate.Path, 0, 10*time.Second)
		if _, err := os.Stat(releasePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the preclaim crash path released the spawn barrier")
		}
		afterCrash := coordJournalLoad(t, paths)
		if afterCrash.Execution == nil || afterCrash.Execution.Coordination == nil ||
			afterCrash.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted ||
			afterCrash.Revision != binding.AcceptedRevision {
			t.Fatalf("post-crash accepted record = %+v revision=%d", afterCrash.Execution, afterCrash.Revision)
		}
		if result, ok := afterCrash.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("a preclaim crash terminalized the operation: %+v", result)
		}

		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		successor, waitSuccessor := startCoordCLI(t, argv, os.Getenv("HOME"))
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		journal := waitCoordJournal(t, paths, 25*time.Second, func(j Journal) bool {
			if j.Execution != nil {
				return false
			}
			result, ok := j.CoordinationResults[binding.OperationID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		if journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("exact help revision = %d, want %d", journal.Revision, binding.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[binding.OperationID]
		if result.ResultCode != lifecycle.CoordinationResultHandoffCompleted {
			t.Fatalf("exact help result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild || stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("exact help rebound the handoff: %#v", result.Binding)
		}
		freshPIDs := findCoordProcesses(t, candidate.Path)
		if len(freshPIDs) != 1 || freshPIDs[0] == killedPID {
			t.Fatalf("exact help processes = %v, killed predecessor pid=%d", freshPIDs, killedPID)
		}
		coordAssertNoCoreInstance(t, paths.Root)
		if err := successor.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitSuccessor, 0, 20*time.Second)

		// A stale/late instance with the same frozen argv is refused by the
		// final guard with zero journal/endpoint effect.
		lateBytes := readJournalBytes(t, paths.ManagerStatePath)
		late, waitLate := startCoordCLI(t, argv, os.Getenv("HOME"))
		_ = late
		waitCoordRefused(t, waitLate, 20*time.Second)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(lateBytes, after) {
			t.Fatal("a stale completed-handoff instance changed the journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a stale completed-handoff instance opened an endpoint: %v", err)
		}
	})

	t.Run("accepted_predecessor_live_pause_holds_ownership", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		helper, marker, waitHelper := startCoordHelperProcess(t, "predecessor_accept_block", env)
		t.Cleanup(func() { _ = helper.Process.Kill() })
		waitManagerSocket(t, paths.ManagerSocketPath)
		status := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
		conn, err := net.DialTimeout("unix", paths.ManagerSocketPath, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		writeFrame(t, conn, v2HandoffRequest(coordHandoffID, status.Revision, candidate.Build))
		if text := waitCoordFile(t, marker, 20*time.Second); text != "accepted" {
			t.Fatalf("accepted predecessor marker = %q", text)
		}
		accepted := coordJournalLoad(t, paths)
		if accepted.Execution == nil || accepted.Execution.Coordination == nil ||
			accepted.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("predecessor did not durably accept: %+v", accepted.Execution)
		}
		binding := HandoffBinding{
			OperationID:      accepted.Execution.OperationID,
			RequestDigest:    accepted.Execution.RequestDigest,
			AcceptedRevision: accepted.Execution.Coordination.AcceptedRevision,
			SuccessorBuild:   verified.Build,
			ManifestSHA256:   manifestSHA,
		}
		acceptedRevision := accepted.Revision
		// The live predecessor is paused after its durable ACK commit, before
		// it can spawn or abandon; only its real exit path may act.
		if err := helper.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		waitCoordState(t, helper.Process.Pid, "T", 10*time.Second)
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("a live paused accepted predecessor lost manager.lock")
		}
		if release, err := platform.AcquireTestManagerLock(paths); err == nil {
			_ = release()
			t.Fatal("a live paused accepted predecessor lost the auxiliary lock")
		}
		if pids := findCoordProcesses(t, candidate.Path); len(pids) != 0 {
			t.Fatalf("a paused accepted predecessor spawned a successor: %v", pids)
		}
		paused := coordJournalLoad(t, paths)
		if paused.Revision != acceptedRevision || coordinationPhase(paused) != lifecycle.CoordinationStateAccepted {
			t.Fatalf("paused accepted journal changed: %+v revision=%d", paused.Execution, paused.Revision)
		}
		if result, ok := paused.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("a paused accepted predecessor fabricated a result: %+v", result)
		}
		info, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("paused accepted predecessor endpoint = %+v, %v", info, err)
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		time.Sleep(250 * time.Millisecond)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a paused accepted predecessor changed its accepted record")
		}
		coordAssertNoCoreInstance(t, paths.Root)

		if err := helper.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitHelper, 20*time.Second)
		if coordSocketReachable(paths.ManagerSocketPath) {
			t.Fatal("a killed accepted predecessor still serves its endpoint")
		}
		afterCrash := coordJournalLoad(t, paths)
		if afterCrash.Execution == nil || afterCrash.Execution.Coordination == nil ||
			afterCrash.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted ||
			afterCrash.Revision != acceptedRevision {
			t.Fatalf("accepted record did not survive the predecessor crash: %+v revision=%d", afterCrash.Execution, afterCrash.Revision)
		}
		if result, ok := afterCrash.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("the predecessor crash abandoned or completed the operation: %+v", result)
		}

		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		successor, waitSuccessor := startCoordCLI(t, argv, os.Getenv("HOME"))
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		journal := waitCoordJournal(t, paths, 25*time.Second, func(j Journal) bool {
			if j.Execution != nil {
				return false
			}
			result, ok := j.CoordinationResults[binding.OperationID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		if journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("accepted-help revision = %d, want %d", journal.Revision, binding.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[binding.OperationID]
		if result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			result.CompletedRevision == nil || *result.CompletedRevision != journal.Revision {
			t.Fatalf("accepted-help result = %+v", result)
		}
		coordAssertNoCoreInstance(t, paths.Root)
		if err := successor.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitSuccessor, 0, 20*time.Second)
	})

	t.Run("claimed_owner_live_pause_before_endpoint_then_abandons", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		helper, marker, waitHelper := startCoordHelperProcess(t, "claim_pause", env)
		text := waitCoordFile(t, marker, 20*time.Second)
		if !strings.HasPrefix(text, "claimed:") {
			t.Fatalf("claim pause marker = %q", text)
		}
		claimedJournal := coordJournalLoad(t, paths)
		if coordinationPhase(claimedJournal) != lifecycle.CoordinationStateClaimed ||
			claimedJournal.Execution == nil || claimedJournal.Execution.Coordination.ClaimID == nil ||
			claimedJournal.Revision != binding.AcceptedRevision+1 {
			t.Fatalf("claim pause journal = %+v revision=%d", claimedJournal.Execution, claimedJournal.Revision)
		}
		claimID := *claimedJournal.Execution.Coordination.ClaimID
		if err := helper.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		waitCoordState(t, helper.Process.Pid, "T", 10*time.Second)
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("a live paused claimant lost manager.lock")
		}
		if release, err := platform.AcquireTestManagerLock(paths); err == nil {
			_ = release()
			t.Fatal("a live paused claimant lost the auxiliary lock")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a paused pre-endpoint claimant opened an endpoint: %v", err)
		}
		if result, ok := claimedJournal.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("a paused claimant fabricated a result: %+v", result)
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		time.Sleep(250 * time.Millisecond)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a paused claimant changed its claimed record")
		}
		coordAssertNoCoreInstance(t, paths.Root)

		if err := helper.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitHelper, 20*time.Second)
		afterCrash := coordJournalLoad(t, paths)
		if coordinationPhase(afterCrash) != lifecycle.CoordinationStateClaimed ||
			afterCrash.Execution.Coordination.ClaimID == nil || *afterCrash.Execution.Coordination.ClaimID != claimID ||
			afterCrash.Revision != binding.AcceptedRevision+1 {
			t.Fatalf("claim did not survive its owner: %+v revision=%d", afterCrash.Execution, afterCrash.Revision)
		}
		if result, ok := afterCrash.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("the claimed crash completed or abandoned early: %+v", result)
		}

		// A fresh exact lock owner performs only the dedicated same-ID abandon
		// and exits; it never continues the dead claimant's work.
		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "abandon_then_exit", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultHandoffAbandoned) ||
			!strings.Contains(text, "phase=none") {
			t.Fatalf("abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		abandoned := coordJournalLoad(t, paths)
		if abandoned.Execution != nil || abandoned.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("abandoned journal = %+v revision=%d", abandoned.Execution, abandoned.Revision)
		}
		result := abandoned.CoordinationResults[binding.OperationID]
		if result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("abandoned result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild || stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("abandon rebased the binding: %#v", result.Binding)
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the abandoning owner opened an endpoint: %v", err)
		}

		// A stale instance with the original frozen argv is refused by the
		// final guard after the abandonment: zero journal/endpoint effect.
		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		lateBytes := readJournalBytes(t, paths.ManagerStatePath)
		late, waitLate := startCoordCLI(t, argv, os.Getenv("HOME"))
		_ = late
		waitCoordRefused(t, waitLate, 20*time.Second)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(lateBytes, after) {
			t.Fatal("a stale abandoned-handoff instance changed the journal")
		}
	})

	t.Run("claim_socket_live_pause_before_complete_then_abandons", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		helper, marker, waitHelper := startCoordHelperProcess(t, "claim_socket_live_pause", env)
		if text := waitCoordFile(t, marker, 25*time.Second); text != "endpoint:"+binding.OperationID.String() {
			t.Fatalf("claim endpoint marker = %q", text)
		}
		claimed := coordJournalLoad(t, paths)
		if coordinationPhase(claimed) != lifecycle.CoordinationStateClaimed ||
			claimed.Execution == nil || claimed.Execution.Coordination.ClaimID == nil ||
			claimed.Revision != binding.AcceptedRevision+1 {
			t.Fatalf("claimed endpoint journal = %+v revision=%d", claimed.Execution, claimed.Revision)
		}
		claimID := *claimed.Execution.Coordination.ClaimID
		info, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("claimed successor endpoint = %+v err=%v", info, err)
		}
		if result, ok := claimed.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("the claimed successor completed before its endpoint barrier: %+v", result)
		}
		// The owner is LIVE-paused at the exact socket-established-before-complete
		// boundary. The endpoint, the claim and both locks must stay owned.
		if err := helper.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		waitCoordState(t, helper.Process.Pid, "T", 10*time.Second)
		pausedInfo, err := os.Lstat(paths.ManagerSocketPath)
		if err != nil || !os.SameFile(info, pausedInfo) {
			t.Fatalf("the claimed endpoint changed during the live pause: %+v err=%v", pausedInfo, err)
		}
		if !coordSocketReachable(paths.ManagerSocketPath) {
			t.Fatal("the claimed endpoint was not bound during the live pause")
		}
		if release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 0); err == nil {
			_ = release()
			t.Fatal("a live paused claimed owner lost manager.lock")
		}
		if release, err := platform.AcquireTestManagerLock(paths); err == nil {
			_ = release()
			t.Fatal("a live paused claimed owner lost the auxiliary lock")
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		time.Sleep(300 * time.Millisecond)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a live paused claimed owner changed its durable claim")
		}
		coordAssertNoCoreInstance(t, paths.Root)

		if err := helper.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitCoordTerminated(t, waitHelper, 20*time.Second)
		afterCrash := coordJournalLoad(t, paths)
		if coordinationPhase(afterCrash) != lifecycle.CoordinationStateClaimed ||
			afterCrash.Execution.Coordination.ClaimID == nil || *afterCrash.Execution.Coordination.ClaimID != claimID ||
			afterCrash.Revision != binding.AcceptedRevision+1 {
			t.Fatalf("the claim did not survive the killed endpoint owner: %+v revision=%d", afterCrash.Execution, afterCrash.Revision)
		}
		if result, ok := afterCrash.CoordinationResults[binding.OperationID]; ok {
			t.Fatalf("the stale endpoint was treated as completion: %+v", result)
		}
		// The fresh exact lock owner performs only the same-ID abandonment; it
		// never continues or completes the dead claimant's operation.
		_, abandonMarker, waitAbandon := startCoordHelperProcess(t, "abandon_then_exit", env)
		if text := waitCoordFile(t, abandonMarker, 20*time.Second); !strings.Contains(text, lifecycle.CoordinationResultHandoffAbandoned) {
			t.Fatalf("endpoint abandon marker = %q", text)
		}
		waitCoordExit(t, waitAbandon, 0, 20*time.Second)
		abandoned := coordJournalLoad(t, paths)
		result := abandoned.CoordinationResults[binding.OperationID]
		if result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned ||
			abandoned.Execution != nil {
			t.Fatalf("endpoint abandonment = %+v execution=%+v", result, abandoned.Execution)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild {
			t.Fatalf("endpoint abandonment rebased the binding: %#v", result.Binding)
		}
	})

	t.Run("recovered_stop_force_is_refused_without_child_authority", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		// A real live process is the identity target this manager must never be
		// able to signal. Its PID/state are observed directly, not counted.
		coreCmd := exec.Command("/bin/sleep", "300")
		if err := coreCmd.Start(); err != nil {
			t.Fatal(err)
		}
		corePID := coreCmd.Process.Pid
		t.Cleanup(func() {
			_ = coreCmd.Process.Kill()
			_, _ = coreCmd.Process.Wait()
		})
		core := lifecycle.Identity{PID: uint32(corePID), StartedAt: time.Now().UnixNano()}
		if core.Validate() != nil {
			t.Fatalf("invalid fixture identity: %+v", core)
		}

		// Test preparation of the durable manual stop a predecessor accepted
		// before it died. The production reducer owns the record and the real
		// recovery owner below marks it recovered.
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		digest := coordSha256Hex([]byte("coordination-recovered-stop-fixture"))
		receipt := lifecycle.CommandReceipt{
			ID: coordStopID, RequestDigest: digest, State: lifecycle.CommandStateAccepted,
		}
		seeded, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: base.Revision,
			Receipt:          receipt,
			Intent: ManualStopEvent{
				OperationID:      coordStopID,
				ExpectedRevision: base.Revision,
				Kind:             lifecycle.MethodStop,
				Identity:         core,
				ConfigPath:       filepath.Join(paths.Root, "core-config.toml"),
				StateDir:         filepath.Join(paths.Root, "core-state"),
				Command:          receipt,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(base.Revision, seeded); err != nil {
			t.Fatal(err)
		}
		if seeded.ManualStop == nil || seeded.ManualStop.OperationID != coordStopID || seeded.ManualStop.Recovered {
			t.Fatalf("seeded manual stop = %+v", seeded.ManualStop)
		}

		env := map[string]string{
			coordHelperRootEnv:     paths.Root,
			coordHelperHomeEnv:     os.Getenv("HOME"),
			"ROUTER_TEST_INSTANCE": "1",
		}
		helper, marker, waitHelper := startCoordHelperProcess(t, "recovered_stop_force_probe", env)
		waitCoordSocket(t, paths.ManagerSocketPath, 25*time.Second)
		facts := waitCoordFile(t, marker, 25*time.Second)
		// The real recovery owner's own ProcessHost must hold no Child, no stop
		// origin and no force signal path for the recovered stop.
		for _, want := range []string{
			"stop=" + coordStopID.String(),
			"recovered=true",
			"live=false",
			"ownership=false",
			"stop_owned=false",
			"force_owned=false",
			"force_err=<nil>",
			"starts=0",
			"force_signals=0",
		} {
			if !strings.Contains(facts, want) {
				t.Fatalf("successor ProcessHost observation %q missing from %q", want, facts)
			}
		}

		recovered := coordJournalLoad(t, paths)
		if recovered.ManualStop == nil || !recovered.ManualStop.Recovered ||
			recovered.ManualStop.OperationID != coordStopID || recovered.ManualStop.Core != core {
			t.Fatalf("recovery did not mark the durable stop: %+v", recovered.ManualStop)
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		// The stop ID and identity are the genuine accepted/recovered values, so
		// a refusal cannot come from an unknown ID. The successor must still be
		// refused because it has no Child or force origin.
		force := managerRequest(t, paths.ManagerSocketPath, lifecycle.Request{
			V:                1,
			ID:               coordForceID,
			Method:           lifecycle.MethodForceStop,
			ExpectedRevision: revision(recovered.Revision),
			ExpectedCore:     identityPtr(core),
			Payload:          &lifecycle.ForceStopPayload{StopOperationID: coordStopID},
		})
		if force.Error == nil || force.Error.Code != lifecycle.CodeCoreNotOwned {
			t.Fatalf("a recovered stop authorized force in a childless successor: %+v", force)
		}
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a refused recovered-stop force wrote the journal")
		}
		if err := syscall.Kill(corePID, 0); err != nil {
			t.Fatalf("the live identity target was signalled: %v", err)
		}
		after := coordJournalLoad(t, paths)
		if after.ManualStop == nil || after.ManualStop.ForceAttempt != nil {
			t.Fatalf("a refused force recorded an attempt: %+v", after.ManualStop)
		}
		if err := helper.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitHelper, 0, 20*time.Second)
	})

	t.Run("complete_query_reply_lost_returns_same_result", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		binding := seedCoordAcceptedHandoff(t, paths, verified, manifestSHA)
		env := map[string]string{
			coordHelperRootEnv:      paths.Root,
			coordHelperHomeEnv:      os.Getenv("HOME"),
			coordHelperCandidateEnv: candidate.Path,
			"ROUTER_TEST_INSTANCE":  "1",
		}
		helper, marker, waitHelper := startCoordHelperProcess(t, "complete_query_block", env)
		journal := waitCoordJournal(t, paths, 25*time.Second, func(j Journal) bool {
			if j.Execution != nil {
				return false
			}
			result, ok := j.CoordinationResults[binding.OperationID]
			return ok && result.State == lifecycle.CoordinationStateCompleted
		})
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		completedRevision := journal.Revision
		if completedRevision != binding.AcceptedRevision+2 {
			t.Fatalf("completed revision = %d, want %d", completedRevision, binding.AcceptedRevision+2)
		}
		completed := journal.CoordinationResults[binding.OperationID]
		if completed.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			completed.CompletedRevision == nil || *completed.CompletedRevision != completedRevision {
			t.Fatalf("completed result = %+v", completed)
		}
		beforeQuery := readJournalBytes(t, paths.ManagerStatePath)
		// The query is admitted and paused inside Handle before the read-only
		// projection. The process is then killed, so no reply can reach the
		// caller even though the completion is already durable.
		conn, err := net.DialTimeout("unix", paths.ManagerSocketPath, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		writeFrame(t, conn, coordOperationQueryRequest(coordQueryID, binding.OperationID))
		if text := waitCoordFile(t, marker, 20*time.Second); text != "query:"+binding.OperationID.String() {
			_ = conn.Close()
			t.Fatalf("query barrier marker = %q", text)
		}
		if err := helper.Process.Kill(); err != nil {
			_ = conn.Close()
			t.Fatal(err)
		}
		_ = conn.Close()
		waitCoordTerminated(t, waitHelper, 20*time.Second)
		recovered := coordJournalLoad(t, paths)
		if recovered.Revision != completedRevision {
			t.Fatalf("reply loss replayed/wrote the journal: revision=%d want %d", recovered.Revision, completedRevision)
		}
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(beforeQuery, after) {
			t.Fatal("reply loss changed the completed record bytes")
		}
		if recoveredResult := recovered.CoordinationResults[binding.OperationID]; recoveredResult.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			recoveredResult.CompletedRevision == nil || *recoveredResult.CompletedRevision != completedRevision {
			t.Fatalf("reply loss changed the original result: %+v", recoveredResult)
		}
		if len(recovered.CoordinationResults) != 1 {
			t.Fatalf("reply loss created another coordination ID: %+v", recovered.CoordinationResults)
		}

		// A fresh real CLI manager serves the same operation_result from the
		// durable record: same ID, same completed revision, same binding.
		manager, waitManager := startCoordCLI(t, []string{
			verified.Path, "supervise", "run", "--test-runtime-root", paths.Root,
		}, os.Getenv("HOME"))
		_ = manager
		waitCoordSocket(t, paths.ManagerSocketPath, 20*time.Second)
		reply := managerRequest(t, paths.ManagerSocketPath, coordOperationQueryRequest(coordQueryID, binding.OperationID))
		if reply.Error != nil {
			t.Fatalf("recovered operation_result error = %+v", reply.Error)
		}
		operationResult, ok := reply.Result.(*lifecycle.OperationResult)
		if !ok || operationResult.OperationID != binding.OperationID || operationResult.Record == nil {
			t.Fatalf("recovered operation_result = %#v", reply.Result)
		}
		record := operationResult.Record
		if record.State != lifecycle.CoordinationStateCompleted ||
			record.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			record.CompletedRevision == nil || *record.CompletedRevision != completedRevision {
			t.Fatalf("recovered result record = %+v", record)
		}
		stored, ok := record.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild || stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("recovered result rebound the handoff: %#v", record.Binding)
		}
		if afterQuery := coordJournalLoad(t, paths); afterQuery.Revision != completedRevision {
			t.Fatalf("a read-only query wrote the journal: revision=%d", afterQuery.Revision)
		}
		if err := manager.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitManager, 0, 20*time.Second)

		argv, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		lateBytes := readJournalBytes(t, paths.ManagerStatePath)
		late, waitLate := startCoordCLI(t, argv, os.Getenv("HOME"))
		_ = late
		waitCoordRefused(t, waitLate, 20*time.Second)
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(lateBytes, after) {
			t.Fatal("a late instance changed the recovered journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a late instance opened an endpoint: %v", err)
		}
	})

	t.Run("v1_pending_handoff_is_preserved_not_replayed", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		paths, _ := actualRuntimeRoot(t)
		candidate := stageActualCandidateVersion(t, routerB, paths, "0.4.0", lifecycle.Pairing{})
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base := testEmptyJournal()
		receipt := lifecycle.CommandReceipt{ID: opC, RequestDigest: digestFor("v1-pending-handoff"), State: lifecycle.CommandStateAccepted}
		pending, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: base.Revision, Receipt: receipt,
			Intent: ReservationEvent{ExpectedRevision: base.Revision, OperationID: opC, Kind: lifecycle.MethodHandoffManager, CandidateID: candidate.Build.BuildID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(base.Revision, pending); err != nil {
			t.Fatal(err)
		}
		before := readJournalBytes(t, paths.ManagerStatePath)
		code, _, stderr := coordCLIExit(t, candidate.Path, []string{
			"supervise", "run", "--test-runtime-root", paths.Root,
		}, os.Getenv("HOME"))
		if code == 0 {
			t.Fatalf("a v1 pending handoff started a manager: %q", stderr)
		}
		if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
			t.Fatal("a v1 pending handoff was migrated or replayed")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a v1 pending handoff opened an endpoint: %v", err)
		}
	})

	t.Run("old_cli_rejects_v2_journal_without_rewrite", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		oldCLI, builtSHA, ok := buildCoordOldCLI(t)
		if !ok {
			t.Skip("NOT_RUN: fixed old commit CLI is unavailable offline; no new reader stands in")
		}
		if len(builtSHA) != 64 {
			t.Fatalf("old CLI built hash = %q", builtSHA)
		}
		paths, _ := actualRuntimeRoot(t)
		// Control: the same archived CLI on an empty runtime reaches its real
		// manager socket. That proves the later refusal is the v2 journal, not an
		// argv/path/state refusal.
		controlPaths, controlRoot := actualRuntimeRoot(t)
		controlCandidate := stageActualCandidateVersion(t, oldCLI, controlPaths, "0.5.0", lifecycle.Pairing{})
		control, waitControl := startCoordCLI(t, []string{
			controlCandidate.Path, "supervise", "run", "--test-runtime-root", controlRoot,
		}, os.Getenv("HOME"))
		_ = control
		waitCoordSocket(t, controlPaths.ManagerSocketPath, 15*time.Second)
		if err := control.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waitCoordExit(t, waitControl, 0, 15*time.Second)

		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		// The old CLI only enters its run path from a verified private version
		// copy. Publish the archived binary through the existing staging owner so
		// the old process reaches the journal read, not an argv/path refusal.
		candidate := stageActualCandidateVersion(t, oldCLI, paths, "0.5.0", lifecycle.Pairing{})
		before := readJournalBytes(t, paths.ManagerStatePath)
		cmd := exec.Command(candidate.Path, "supervise", "run", "--test-runtime-root", paths.Root)
		cmd.Env = coordIsolatedEnv(map[string]string{
			"HOME":                 os.Getenv("HOME"),
			"ROUTER_TEST_INSTANCE": "1",
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		if runErr == nil {
			t.Fatalf("old CLI accepted a v2 journal: %q", stderr.String())
		}
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			t.Fatalf("old CLI exit = %v stderr=%q", runErr, stderr.String())
		}
		if strings.Contains(stderr.String(), "requires a verified private version copy") {
			t.Fatalf("old CLI never reached the journal: %q", stderr.String())
		}
		after := readJournalBytes(t, paths.ManagerStatePath)
		if !bytes.Equal(before, after) {
			t.Fatal("old CLI rewrote a v2 journal it does not understand")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old CLI opened an endpoint over v2 state: %v", err)
		}
		t.Logf("old CLI commit=%s builtSHA256=%s exit=%d stderr=%q", coordOldCommit, builtSHA, exitErr.ExitCode(), stderr.String())
	})
}
