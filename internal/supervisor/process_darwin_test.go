//go:build darwin

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

func TestDetachedCoreSurvivesParentExit(t *testing.T) {
	for _, abnormal := range []bool{false, true} {
		t.Run(fmt.Sprintf("abnormal=%t", abnormal), func(t *testing.T) {
			root := ownedTestRoot(t, "p-")
			result := filepath.Join(root, "identity")
			executable, executableErr := os.Executable()
			if executableErr != nil {
				t.Fatal(executableErr)
			}
			cmd := exec.Command(executable, "-test.run=TestSupervisorHelper")
			cmd.Env = append(os.Environ(),
				"SUPERVISOR_HELPER_MODE=manager",
				"SUPERVISOR_HELPER_ROOT="+root,
				"SUPERVISOR_HELPER_RESULT="+result,
			)
			if abnormal {
				cmd.Env = append(cmd.Env, "SUPERVISOR_HELPER_ABNORMAL=1")
			}
			err := cmd.Start()
			if err == nil {
				registerTestCommand(t, cmd, root)
				err = cmd.Wait()
			}
			if abnormal {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
					t.Fatalf("manager helper exit = %v", err)
				}
			} else if err != nil {
				t.Fatalf("manager helper: %v", err)
			}
			raw, err := os.ReadFile(result)
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Fields(string(raw))
			if len(fields) != 2 {
				t.Fatalf("helper result = %q", raw)
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cleanupTestOwnedPID(t, pid) })
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("Core died with its parent: %v", err)
			}
			pgid, err := syscall.Getpgid(pid)
			if err != nil || pgid != pid {
				t.Fatalf("Core does not own a separate process group: pgid=%d err=%v", pgid, err)
			}
			heartbeat := filepath.Join(root, "heartbeat")
			deadline := time.Now().Add(2 * time.Second)
			var first []byte
			for time.Now().Before(deadline) {
				first, err = os.ReadFile(heartbeat)
				if err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				next, err := os.ReadFile(heartbeat)
				if err == nil && string(next) != string(first) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("detached Core stopped making progress after its parent exited")
		})
	}
}

func TestProcessHostRejectsDuplicateLiveChildAndSupportsObserve(t *testing.T) {
	host, err := NewProcessHost(ProcessHostOptions{Now: time.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	root := ownedTestRoot(t, "p-")
	heartbeat := filepath.Join(root, "heartbeat")
	spec := helperCoreSpec(t, heartbeat, false)
	id, err := host.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	facts := bindTestCoreFacts(t, host, id)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	if _, err := host.Start(context.Background(), spec); !errors.Is(err, ErrProcessOwned) {
		t.Fatalf("duplicate Start = %v", err)
	}
	observation, err := host.Observe(context.Background())
	if err != nil || observation.State != ObservationRunning || !observation.Verified || observation.Identity == nil || *observation.Identity != facts.Identity {
		t.Fatalf("observe = %+v, %v", observation, err)
	}
}

func TestForceStopRequiresLiveSameChildAndMinimumElapsed(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	host, err := NewProcessHost(ProcessHostOptions{Now: clock.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	id := startReadyCore(t, context.Background(), host)
	facts := bindTestCoreFacts(t, host, id)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	stopID := lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err := host.gracefulStop(stopID, facts.Identity); err != nil {
		t.Fatal(err)
	}
	clock.Advance(ForceMinElapsed - time.Millisecond)
	if notSent, err := host.ForceStop(facts.Identity, stopID); !notSent || !errors.Is(err, ErrForceEarly) {
		t.Fatalf("early force = notSent=%t err=%v", notSent, err)
	}
	if got := host.ForceSignalCount(); got != 0 {
		t.Fatalf("early force sent %d signals", got)
	}
	clock.Advance(time.Millisecond)
	if notSent, err := host.ForceStop(facts.Identity, stopID); notSent || err != nil {
		t.Fatalf("mature force = notSent=%t err=%v", notSent, err)
	}
	if got := host.ForceSignalCount(); got != 1 {
		t.Fatalf("force signal count = %d", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		observation, err := host.Observe(context.Background())
		if err == nil && observation.State == ObservationExited {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("forced child did not exit")
}

func TestGracefulStopFailureDoesNotRecordForceOrigin(t *testing.T) {
	host, err := NewProcessHost(ProcessHostOptions{Now: time.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	id, err := host.Start(context.Background(), helperCoreSpec(t, filepath.Join(ownedTestRoot(t, "h-"), "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	facts := bindTestCoreFacts(t, host, id)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	foreign := lifecycle.Identity{PID: facts.Identity.PID, StartedAt: facts.Identity.StartedAt + 1}
	if err := host.gracefulStop(lifecycle.OperationID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), foreign); err == nil {
		t.Fatal("graceful stop accepted a foreign identity")
	}
	if _, ok := host.StopElapsed(lifecycle.OperationID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), facts.Identity); ok {
		t.Fatal("failed graceful stop recorded a force origin")
	}
}

func TestProcessHostSeparatesOwnershipFromVerifiedFacts(t *testing.T) {
	host, err := NewProcessHost(ProcessHostOptions{Now: time.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ownership, err := host.Start(context.Background(), helperCoreSpec(t, filepath.Join(ownedTestRoot(t, "h-"), "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(ownership.PID)) })
	if _, ok := host.LiveIdentity(); ok {
		t.Fatal("spawn ownership was exposed as a verified Core identity")
	}
	facts := bindTestCoreFacts(t, host, ownership)
	live, ok := host.LiveIdentity()
	if !ok || live != facts.Identity || live.StartedAt == ownership.StartedAt {
		t.Fatalf("verified identity = %+v ownership=%+v", live, ownership)
	}
	observation, err := host.Observe(context.Background())
	if err != nil || !observation.Verified || observation.Identity == nil || *observation.Identity != facts.Identity ||
		observation.Build != facts.Build {
		t.Fatalf("verified observation = %+v, %v", observation, err)
	}
}

func TestImmediateFailedStartupDoesNotBlockNewStart(t *testing.T) {
	host, err := NewProcessHost(ProcessHostOptions{Now: time.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The creation recorder resolves the launched executable's runtime root;
	// a go test binary lives in the toolchain's build directory, which is not
	// a test-owned root. Give the spec the helper root the other helper-mode
	// spawns carry, pointing at this test's owned root.
	root := ownedTestRoot(t, "exit-")
	spec := LaunchSpec{Path: executable, Args: []string{"-test.run=TestSupervisorHelper"},
		Env: append(os.Environ(), "SUPERVISOR_HELPER_MODE=exit", "SUPERVISOR_HELPER_ROOT="+root)}
	first, err := host.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		observation, err := host.Observe(context.Background())
		if err == nil && observation.State == ObservationExited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed startup did not exit: %+v %v", observation, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	second, err := host.Start(context.Background(), helperCoreSpec(t, filepath.Join(ownedTestRoot(t, "h-"), "hb"), true))
	if err != nil {
		t.Fatalf("reaped failed child blocked the next start: %v", err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(second.PID)) })
	if second.PID == first.PID || second.StartedAt == 0 {
		t.Fatalf("new ownership = %+v old=%+v", second, first)
	}
}

// Every actual child is recorded into the original complete authority before
// it may exit. Only the delayed recorder under test sees the scratch view.
func TestCreationCaptureKeepsOriginalChildUntilObservation(t *testing.T) {
	root := ownedTestRoot(t, "custody-")
	host, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestHost(t, host) })
	spec := helperCoreSpec(t, filepath.Join(root, "first-hb"), false)
	secondSpec := helperCoreSpec(t, filepath.Join(root, "second-hb"), false)
	directory := filepath.Join(root, "versions", "custody")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(spec.Path)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "router")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	spec.Path = path
	secondSpec.Path = path
	scratch, err := os.MkdirTemp(root, "capture-view-")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan *testChildRecord, 2)
	release := make(chan struct{})
	captureErrors := make(chan error, 3)
	var calls atomic.Int32
	host.testCreationCapture = func(pid int) {
		process, _ := os.FindProcess(pid) // provenance is this actual successful Start callback
		owner, err := rememberTestChild(process, os.Getpid(), spec.Path, root, host, true)
		if err != nil {
			captureErrors <- err
			return
		}
		entered <- owner
		if calls.Add(1) == 1 {
			<-release
		}
	}
	original := processHostAfterStart
	processHostAfterStart = func(h *ProcessHost, _ *os.Process, id ChildIdentity, launched LaunchSpec) {
		if h != host {
			process, _ := os.FindProcess(int(id.PID))
			original(h, process, id, launched)
			return
		}
		old := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR")
		_ = os.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", scratch)
		defer os.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", old)
		process, _ := os.FindProcess(int(id.PID)) // immutable value from actual Start, never a guessed PID
		_, err := rememberTestChild(process, os.Getpid(), launched.Path, root, h, true)
		if err != nil {
			raw, _ := json.Marshal(map[string]any{"actual_started_PID": id.PID, "tracking_error": "native birth unavailable after reap"})
			_ = os.WriteFile(filepath.Join(scratch, "capture-error.json"), raw, 0600)
		}
		captureErrors <- err
	}
	defer func() { processHostAfterStart = original }()
	type result struct {
		id  ChildIdentity
		err error
	}
	done := make(chan result, 1)
	go func() { id, err := host.Start(context.Background(), spec); done <- result{id, err} }()
	var owner *testChildRecord
	select {
	case owner = <-entered:
	case err := <-captureErrors:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("actual creation pause not reached")
	}
	released := false
	defer func() {
		if !released {
			close(release)
			<-done
		}
	}()
	waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(filepath.Join(root, "first-hb")); return err == nil })
	if _, err := testValidatedOwnedRecord(owner.PID, owner.Executable); err != nil {
		t.Fatal(err)
	}
	if err := owner.process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool {
		r, live, err := testProcessIdentity(owner.PID)
		return err == nil && live && r.Start == owner.Start && strings.HasPrefix(r.State, "Z")
	})
	observed := make(chan Observation, 1)
	go func() { r, _ := host.Observe(context.Background()); observed <- r }()
	select {
	case r := <-observed:
		if r.State != ObservationRunning || r.Verified {
			t.Errorf("capture-in-flight Observe = %+v; original child must remain unverified and unreaped", r)
		}
	case <-time.After(time.Second):
		t.Error("Observe blocked behind capture I/O")
	}
	next, err := host.Start(context.Background(), secondSpec)
	if !errors.Is(err, ErrProcessOwned) {
		t.Errorf("second Start during capture = %+v %v; want owned", next, err)
	}
	if err == nil {
		second := <-entered
		waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(filepath.Join(root, "second-hb")); return err == nil })
		if err := stopTestChild(second); err != nil {
			t.Error(err)
		}
	}
	close(release)
	released = true
	first := <-done
	if first.err != nil || int(first.id.PID) != owner.PID {
		t.Errorf("successful original Start lost classification: %+v", first)
	}
	for len(captureErrors) > 0 {
		if err := <-captureErrors; err != nil {
			t.Errorf("original native creation capture lost: %v", err)
		}
	}
	r, err := host.Observe(context.Background())
	if err != nil || r.State != ObservationExited {
		t.Errorf("normal reap after capture = %+v %v", r, err)
	}
}

func TestCreationCustodyReleasesAfterCapturePanic(t *testing.T) {
	root := ownedTestRoot(t, "custody-panic-")
	host, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestHost(t, host) })
	spec := helperCoreSpec(t, filepath.Join(root, "first-hb"), false)
	var owner *testChildRecord
	host.testCreationCapture = func(pid int) {
		process, _ := os.FindProcess(pid)
		owner, err = rememberTestChild(process, os.Getpid(), spec.Path, root, host, true)
		if err != nil {
			panic(err)
		}
		panic("expected capture panic")
	}
	var caught any
	func() { defer func() { caught = recover() }(); _, _ = host.Start(context.Background(), spec) }()
	if caught != "expected capture panic" || owner == nil {
		t.Fatalf("capture panic = %v", caught)
	}
	host.mu.Lock()
	held := host.activeCreation != nil
	host.testCreationCapture = nil
	host.mu.Unlock()
	if held {
		t.Fatal("panic stranded creation custody")
	}
	if err := stopTestChild(owner); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Start(context.Background(), helperCoreSpec(t, filepath.Join(root, "second-hb"), false)); err != nil {
		t.Fatalf("new generation after panic/reap: %v", err)
	}
}

func TestNormalNoObserverOrHooksHasNoCreationCustody(t *testing.T) {
	root := ownedTestRoot(t, "custody-normal-")
	host, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	original := processHostAfterStart
	processHostAfterStart = nil
	defer func() { processHostAfterStart = original }()
	spec := helperCoreSpec(t, filepath.Join(root, "hb"), false)
	id, err := host.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	process, _ := os.FindProcess(int(id.PID))
	owner, err := rememberTestChild(process, os.Getpid(), spec.Path, root, host, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stopTestChild(owner); err != nil {
			t.Error(err)
		}
	})
	host.mu.Lock()
	held := host.activeCreation != nil
	host.mu.Unlock()
	if held {
		t.Fatal("normal no-observer launch activated custody")
	}
}
