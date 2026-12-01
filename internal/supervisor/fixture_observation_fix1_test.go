//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"sluice/internal/fixturecoord"
)

// Active ordinary observer resources are real private files/FDs. Child facts
// stay in a standalone unimported tree. No process-import/stop callbacks are
// registered; only the observer's own real test process may be inspected.
func mixedFix1Observer(t *testing.T) (*testRuntimeObserver, **testRuntimeObservationAttempt) {
	t.Helper()
	home, err := os.MkdirTemp(os.TempDir(), "mrt12-observer-files-")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "runtime")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	// ValidateTestRuntimeRoot returns the resolved spelling; hand the observer
	// the same one so the route comparison matches. On macOS /var and
	// /private/var are one directory under two names.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	// Retain the exclusive directories and preserve all successful/failed file
	// evidence. Cleanup closes actual FDs only; it never imports receipts or
	// invokes process cleanup. Standard testing.TempDir cleanup is not installed.
	var retained []*os.File
	for _, path := range []string{home, root} {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			for _, file := range retained {
				_ = file.Close()
			}
			t.Fatal(err)
		}
		retained = append(retained, os.NewFile(uintptr(fd), "standalone observation directory"))
	}
	t.Cleanup(func() {
		for _, file := range retained {
			_ = file.Close()
		}
	})
	t.Setenv("HOME", home)
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Logf("retained file-only observation evidence: %s", root)
	// This helper only creates the existing private marker/sink files. Unlike
	// ownedTestRoot it does not register an importer or stop callback.
	enableTestRuntimeObservation(t, root)
	observer := newTestRuntimeObserver(true, root)
	if observer == nil || observer.err != nil {
		t.Fatalf("observer setup: %+v", observer)
	}
	observer.testChildIdentity = func(pid int, path string) (runtimeObservationProcess, error) {
		return runtimeObservationProcess{PID: pid, PPID: os.Getpid(), PGID: pid, UID: os.Getuid(), Start: "10.000020", Executable: path, SHA256: strings.Repeat("a", 64)}, nil
	}
	var prepared *testRuntimeObservationAttempt
	observer.testPrepared = func(a *testRuntimeObservationAttempt) { prepared = a }
	t.Cleanup(func() {
		if prepared != nil {
			_ = prepared.file.Close()
			var st unix.Stat_t
			if unix.Fstat(prepared.sink, &st) == nil {
				info, err := os.Stat(filepath.Join(root, runtimeObservationDirectory))
				if err == nil {
					_ = info
					fd, err := unix.Open(filepath.Join(root, runtimeObservationDirectory), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
					if err == nil {
						var current unix.Stat_t
						_ = unix.Fstat(fd, &current)
						_ = unix.Close(fd)
						if st.Dev == current.Dev && st.Ino == current.Ino {
							_ = unix.Close(prepared.sink)
						}
					}
				}
			}
		}
	})
	return observer, &prepared
}
func assertMixedFix1Finished(t *testing.T, observer *testRuntimeObserver, a *testRuntimeObservationAttempt) {
	t.Helper()
	if a == nil {
		t.Fatal("ordinary begin did not prepare sink/file")
	}
	if _, err := a.file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Error("ordinary pending file FD leaked")
	}
	if _, err := unix.FcntlInt(uintptr(a.sink), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Error("ordinary duplicated sink FD leaked")
	}
	files, _ := filepath.Glob(filepath.Join(observer.root, runtimeObservationDirectory, "*.json"))
	if len(files) != 1 {
		t.Errorf("ordinary successful creation receipt missing: %v", files)
		return
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var receipt runtimeObservationReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.Outcome != "started" || receipt.Tracking != "complete" || receipt.Child == nil || receipt.Child.PID != 42 {
		t.Fatalf("successful creation facts lost: %s", raw)
	}
}
func TestFix1HostOrdinaryObserverFinalizesOnFixtureFailure(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			old := processHostAfterStart
			processHostAfterStart = nil
			defer func() { processHostAfterStart = old }()
			observer, prepared := mixedFix1Observer(t)
			h, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }, Now: func() time.Time { return time.Unix(1700000000, 0) }})
			if err != nil {
				t.Fatal(err)
			}
			h.setTestRuntimeObserver(observer)
			h.testSpawn = func(cmd *exec.Cmd) error { cmd.Process = &os.Process{Pid: 42}; return nil }
			observed := observer.testChildIdentity
			observer.testChildIdentity = func(pid int, path string) (runtimeObservationProcess, error) {
				if !h.mu.TryLock() {
					t.Error("ordinary finalization holds Host memory lock")
				} else {
					if !h.creationInFlightLocked() {
						t.Error("ordinary finalization lost creation custody")
					}
					h.mu.Unlock()
				}
				return observed(pid, path)
			}
			h.testFixtureCapture = func(context.Context, *os.Process, string) error {
				if mode == "panic" {
					panic("injected ACK panic")
				}
				return fixturecoord.ErrAbort
			}
			func() {
				defer func() {
					value := recover()
					if mode == "panic" && value == nil {
						t.Error("missing ACK panic")
					}
					if mode == "error" && value != nil {
						t.Errorf("unexpected panic %v", value)
					}
				}()
				_, err := h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router"})
				if mode == "error" && !errors.Is(err, fixturecoord.ErrStartedUntracked) {
					t.Errorf("started classification lost: %v", err)
				}
			}()
			assertMixedFix1Finished(t, observer, *prepared)
			h.mu.Lock()
			if h.activeCreation != nil {
				t.Error("custody leaked after finalization")
			}
			h.child = nil
			h.mu.Unlock()
		})
	}
}
func TestFix1SuccessorOrdinaryObserverFinalizesBeforeRetainedError(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			observer, prepared := mixedFix1Observer(t)
			attempt := observer.begin("successor", "/synthetic/router")
			s := &Server{}
			child := &os.Process{Pid: 42}
			func() {
				defer func() {
					value := recover()
					if mode == "panic" && value == nil {
						t.Error("missing ACK panic")
					}
					if mode == "error" && value != nil {
						t.Errorf("unexpected panic %v", value)
					}
				}()
				outcome, err := s.finishSuccessorCreated(child, "/synthetic/router", attempt, func(context.Context, *os.Process, string) error {
					if mode == "panic" {
						panic("injected ACK panic")
					}
					return fixturecoord.ErrAbort
				})
				if outcome != spawnOutcomeStarted || err == nil {
					t.Errorf("successful successor creation collapsed: %v %v", outcome, err)
				}
			}()
			assertMixedFix1Finished(t, observer, *prepared)
			if len(s.fixtureSuccessors) != 1 || s.fixtureSuccessors[0] != child {
				t.Error("actual successor handle not retained after ACK failure")
			}
		})
	}
}
