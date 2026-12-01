//go:build darwin

package supervisor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/platform"
)

// TestManagerCleanupOrder pins the exit order for the real locked Run: stop
// admission, join admitted handlers and workers, remove this process's socket,
// release the auxiliary test lock, and only then release manager.lock. Every
// observation is taken from the seams in the real exit path, so a reordering
// fails the test instead of passing a mock.
func TestManagerCleanupOrder(t *testing.T) {
	opts := testOptions(t, nil)
	opts.VerifyHandoffTarget = func(string) error { return nil }

	var (
		socketGone      atomic.Bool
		auxiliaryGone   atomic.Bool
		managerFree     atomic.Bool
		orderViolations atomic.Int32
	)
	restoreAfterSocket := managerAfterSocketCleanup
	restoreAfterAux := managerAfterAuxiliaryUnlock
	var once sync.Once
	managerAfterSocketCleanup = func() {
		socketGone.Store(true)
		// The auxiliary test lock must still be held here: the successor can
		// never observe "manager authority taken but still blocked by the old
		// test lock".
		if _, err := platform.AcquireTestManagerLock(opts.Paths); err == nil {
			orderViolations.Add(1)
		}
	}
	managerAfterAuxiliaryUnlock = func() {
		once.Do(func() {
			auxiliaryGone.Store(true)
			// manager.lock must still be held until the very last step.
			if release, err := platform.AcquireManagerLock(opts.Paths); err == nil {
				_ = release()
				orderViolations.Add(1)
			}
		})
	}
	t.Cleanup(func() {
		managerAfterSocketCleanup = restoreAfterSocket
		managerAfterAuxiliaryUnlock = restoreAfterAux
	})

	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("manager exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not become ready")
	}
	conn := dialSocket(t, opts.Paths.ManagerSocketPath)
	writeFrame(t, conn, handoffRequest(opA, 0))
	replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handoff exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handoff did not exit Run")
	}
	if orderViolations.Load() != 0 {
		t.Fatal("exit order released manager authority before the socket or auxiliary lock")
	}
	if !socketGone.Load() || !auxiliaryGone.Load() {
		t.Fatalf("exit seams: socket=%t auxiliary=%t", socketGone.Load(), auxiliaryGone.Load())
	}
	release, err := platform.AcquireManagerLock(opts.Paths)
	if err != nil {
		t.Fatalf("manager.lock was not released last: %v", err)
	}
	managerFree.Store(true)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if !managerFree.Load() {
		t.Fatal("manager lock was never free")
	}
	// After the exit the auxiliary test lock is free for a successor.
	aux, err := platform.AcquireTestManagerLock(opts.Paths)
	if err != nil {
		t.Fatalf("auxiliary test lock was not released: %v", err)
	}
	if err := aux(); err != nil {
		t.Fatal(err)
	}
}
