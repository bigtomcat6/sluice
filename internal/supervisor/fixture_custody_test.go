//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"sluice/internal/fixturecoord"
)

// The spawn and kernel/ACK boundary are injected. PID 42 below is a pure token:
// these tests never execute, observe, wait, release or signal any OS process.
func TestFixtureCustodyOutsideMemoryLocksProtectsBothReapers(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(map[bool]string{false: "ack", true: "lost_ack"}[failure], func(t *testing.T) {
			old := processHostAfterStart
			processHostAfterStart = nil
			defer func() { processHostAfterStart = old }()
			h, _ := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }})
			h.testSpawn = func(cmd *exec.Cmd) error { cmd.Process = &os.Process{Pid: 42}; return nil }
			entered, release := make(chan struct{}), make(chan struct{})
			h.testFixtureCapture = func(context.Context, *os.Process, string) error {
				close(entered)
				<-release
				if failure {
					return fixturecoord.ErrAbort
				}
				return nil
			}
			done := make(chan error, 1)
			go func() { _, err := h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router"}); done <- err }()
			<-entered
			observeDone := make(chan error, 1)
			go func() { _, err := h.Observe(context.Background()); observeDone <- err }()
			select {
			case err := <-observeDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("ACK holds Host memory lock")
			}
			h.mu.Lock()
			exited, err := h.reapIfExitedLocked()
			h.mu.Unlock()
			if err != nil || exited {
				t.Fatal("creation custody entered Wait4/Release")
			}
			if _, err := h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router"}); !errors.Is(err, ErrProcessOwned) {
				t.Fatalf("second Start %v", err)
			}
			close(release)
			err = <-done
			if failure && !errors.Is(err, fixturecoord.ErrStartedUntracked) {
				t.Fatalf("creation collapsed: %v", err)
			}
			h.mu.Lock()
			if h.activeCreation != nil {
				t.Error("custody leaked")
			}
			h.child = nil
			h.mu.Unlock()
		})
	}
}
func TestFixtureCustodyReleasesOnCapturePanic(t *testing.T) {
	old := processHostAfterStart
	processHostAfterStart = nil
	defer func() { processHostAfterStart = old }()
	h, _ := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }})
	h.testSpawn = func(cmd *exec.Cmd) error { cmd.Process = &os.Process{Pid: 42}; return nil }
	h.testFixtureCapture = func(context.Context, *os.Process, string) error { panic("injected capture") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("missing panic")
			}
		}()
		_, _ = h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router"})
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeCreation != nil {
		t.Error("panic retained custody")
	}
	h.child = nil
}
