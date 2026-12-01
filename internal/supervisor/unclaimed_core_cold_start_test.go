//go:build darwin

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// orphanCore is one real subprocess that stands in for a Core the previous
// manager launched and then lost: it holds the Core-owned test runtime lock, its
// state-directory lock and two loopback listeners, and it stays alive until the
// test's ownership cleanup signals it. It binds ephemeral ports and reports them
// so the caller never has to reserve and re-bind an address.
type orphanCore struct {
	cmd         *exec.Cmd
	controlAddr string
	dataAddr    string
}

// startOrphanCoreFixture starts that stand-in and waits for its report. The
// caller writes the Core configuration only after the reported addresses are
// known, exactly like a Core that starts serving with those listeners.
func startOrphanCoreFixture(t *testing.T, root, stateDir string) orphanCore {
	t.Helper()
	base := t.TempDir()
	ready := filepath.Join(base, "orphan-ready")
	logPath := filepath.Join(base, "orphan.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=TestSupervisorHelper")
	cmd.Env = append(os.Environ(),
		"SUPERVISOR_HELPER_MODE=orphan-core",
		"SUPERVISOR_HELPER_ROOT="+root,
		"SUPERVISOR_HELPER_STATE="+stateDir,
		"SUPERVISOR_HELPER_RESULT="+ready,
	)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	registerTestCommand(t, cmd, root)
	t.Cleanup(func() {
		if cleanupTestOwnedPID(t, cmd.Process.Pid) {
			_, _ = cmd.Process.Wait()
		}
		if t.Failed() {
			if raw, err := os.ReadFile(logPath); err == nil && len(raw) > 0 {
				t.Logf("orphan Core fixture log:\n%s", raw)
			}
		}
		_ = logFile.Close()
	})
	// The helper publishes PID and the ephemeral ports it actually bound. An
	// "error" body means it could not take one of the kernel locks or listeners.
	var report []string
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, err := os.ReadFile(ready)
		if err == nil {
			body := strings.TrimSpace(string(raw))
			if strings.HasPrefix(body, "error") {
				t.Fatalf("orphan Core fixture failed to acquire its locks/listeners: %q", body)
			}
			report = strings.Split(body, "\n")
			if len(report) == 3 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan Core fixture did not report: %q", strings.Join(report, "|"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if report[0] != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("orphan Core reported PID %q, started %d", report[0], cmd.Process.Pid)
	}
	return orphanCore{cmd: cmd, controlAddr: report[1], dataAddr: report[2]}
}

// TestColdStartManagerReportsUnclaimedCoreWithoutStoppingIt reproduces the
// handover residue left when a previous manager launched a Core and exited
// before it could claim it. The Core still holds the Core-owned runtime lock,
// its state-directory lock and both configured loopback listeners, the journal
// records only the launch target, and no manager socket exists.
//
// A cold-start manager must report that residue as external/unverified without
// inventing a PID, refuse to start a second Core on the same root, and leave the
// orphan running when it exits. The start refusal is the discriminating
// assertion: it comes from the kernel and configured-listener evidence the
// manager observes, not from the journal's remembered launch target.
//
// This is a regression reproduction of current behavior, not a red/green fix.
// Existing protocol can hand over manager authority but cannot claim a Core it
// did not start, so a future adoption of such a Core is expected to change these
// expectations rather than pass them unchanged.
func TestColdStartManagerReportsUnclaimedCoreWithoutStoppingIt(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold start requires no prior manager socket: %v", err)
	}

	base := t.TempDir()
	configPath := filepath.Join(base, "config.toml")
	stateDir := filepath.Join(base, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// The orphan binds its own ephemeral loopback ports; the configuration that
	// names them is written afterwards, exactly like a Core that was launched
	// with this file and is now listening on it.
	orphan := startOrphanCoreFixture(t, paths.Root, stateDir)
	writeTargetConfig(t, configPath, orphan.dataAddr, orphan.controlAddr)
	if control, data, err := ReadCoreConfigAddrs(configPath); err != nil || control != orphan.controlAddr || data != orphan.dataAddr {
		t.Fatalf("configured listeners = %q/%q, %v", control, data, err)
	}

	// The old manager's durable residue: it launched this Core and exited before
	// a verified binding was possible, so only the target remains.
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	residue := emptyJournal()
	residue.Revision = 1
	residue.LaunchTarget = &lifecycle.LaunchTarget{
		ConfigPath: configPath, StateDir: stateDir,
		Source: "orphaned-manager", CandidateID: "orphan-candidate",
	}
	if err := store.Save(0, residue); err != nil {
		t.Fatal(err)
	}

	// Precondition: the fixture really owns the kernel evidence the manager
	// classifies as an existing but unclaimed Core.
	if held, err := platform.TestCoreLockHeld(paths.Root); err != nil || !held {
		t.Fatalf("orphan Core runtime lock: held=%t err=%v", held, err)
	}
	if release, err := platform.AcquireLock(stateDir); err == nil {
		_ = release()
		t.Fatal("orphan Core does not hold its state lock")
	}
	controlAddr, dataAddr := orphan.controlAddr, orphan.dataAddr
	for _, addr := range []string{controlAddr, dataAddr} {
		if listening, err := platform.TCPAddrListening(addr); err != nil || !listening {
			t.Fatalf("orphan Core listener %s: listening=%t err=%v", addr, listening, err)
		}
	}

	// Cold start: no manager socket and no in-process child, only the durable
	// launch target and the kernel evidence the orphan holds.
	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("cold-start manager exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("cold-start manager did not become ready")
	}

	status := replyStatus(t, managerRequestFrame(t, paths, statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified || status.Core.Identity != nil {
		t.Fatalf("unclaimed Core status = %+v, want unverified without PID", status.Core)
	}
	if status.LaunchTarget == nil || status.LaunchTarget.ConfigPath != configPath {
		t.Fatalf("cold-start manager lost the launch target: %+v", status.LaunchTarget)
	}

	start := managerRequestFrame(t, paths, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: status.LaunchTarget.CandidateID},
	})
	if start.Error == nil || start.Error.Code != lifecycle.CodeCoreNotOwned {
		t.Fatalf("start beside the unclaimed Core = %+v", start)
	}
	afterStart := replyStatus(t, managerRequestFrame(t, paths, statusRequest()))
	if afterStart.Revision != status.Revision || len(afterStart.RecentCommands) != 0 {
		t.Fatalf("refused start changed the journal: revision %d -> %d receipts=%+v",
			status.Revision, afterStart.Revision, afterStart.RecentCommands)
	}
	if afterStart.Core.State != lifecycle.CoreUnverified || afterStart.Core.Identity != nil {
		t.Fatalf("refused start changed the Core status: %+v", afterStart.Core)
	}
	if starts := opts.Host.StartCount(); starts != 0 {
		t.Fatalf("manager launched a second Core beside the unclaimed one: starts=%d", starts)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cold-start manager exit = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cold-start manager did not exit")
	}

	// Manager loss must not end the Core the test still owns. Both locks and
	// both configured listeners remain held, so nothing could start a second
	// Core on this root either.
	if err := syscall.Kill(orphan.cmd.Process.Pid, 0); err != nil {
		t.Fatalf("manager exit killed the unclaimed Core: %v", err)
	}
	if held, err := platform.TestCoreLockHeld(paths.Root); err != nil || !held {
		t.Fatalf("orphan Core runtime lock after manager exit: held=%t err=%v", held, err)
	}
	if release, err := platform.AcquireLock(stateDir); err == nil {
		_ = release()
		t.Fatal("manager exit released the orphan Core state lock")
	} else {
		var perr *platform.Error
		if !errors.As(err, &perr) || perr.Code != platform.CodeLocked {
			t.Fatalf("orphan Core state lock error = %v", err)
		}
	}
	for _, addr := range []string{controlAddr, dataAddr} {
		if listening, err := platform.TCPAddrListening(addr); err != nil || !listening {
			t.Fatalf("orphan Core listener %s after manager exit: listening=%t err=%v", addr, listening, err)
		}
	}
	if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manager socket survived its own exit: %v", err)
	}
}
