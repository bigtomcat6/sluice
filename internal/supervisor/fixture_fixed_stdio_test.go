//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/fixturecoord"
)

// Source regression using actual private files and injected constructor/ACK.
// Actual private files, injected original constructor/ACK; token42 grants no
// process authority. No actor, libproc, Wait, signal or cleanup importer.
func TestIncrement4HostFixedStdioLivesThroughCapture(t *testing.T) {
	for _, outcome := range []string{"ack", "lost_ack", "panic"} {
		t.Run(outcome, func(t *testing.T) {
			old := processHostAfterStart
			processHostAfterStart = nil
			defer func() { processHostAfterStart = old }()
			oldImporter := testCollectRuntimeCreations
			testCollectRuntimeCreations = nil
			defer func() { testCollectRuntimeCreations = oldImporter }()
			root, err := os.MkdirTemp(os.TempDir(), "mrt12-increment4-fd-")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("retained private file-only evidence: %s", root)
			h, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }, Now: func() time.Time { return time.Unix(1700000000, 0) }})
			if err != nil {
				t.Fatal(err)
			}
			if h.testObservation != nil || h.testCreationCapture != nil || testCollectRuntimeCreations != nil || processHostAfterStart != nil {
				t.Fatal("observer/importer/creationCapture/afterStart must be absent")
			}
			var stdin, output *os.File
			captures := 0
			injectedPanic := &struct{ label string }{"increment4 capture panic"}
			h.testSpawn = func(cmd *exec.Cmd) error {
				stdin = cmd.Stdin.(*os.File)
				output = cmd.Stdout.(*os.File)
				if cmd.Stderr != output {
					t.Error("stdout/stderr exact retained alias lost")
				}
				cmd.Process = &os.Process{Pid: 42}
				return nil
			}
			h.testFixtureCapture = func(context.Context, *os.Process, string) error {
				captures++
				if h.testObservation != nil || h.testCreationCapture != nil || testCollectRuntimeCreations != nil || processHostAfterStart != nil {
					t.Error("unexpected observer/importer/creationCapture/afterStart during capture")
				}
				for name, file := range map[string]*os.File{"stdin": stdin, "output": output} {
					if _, err := file.Stat(); err != nil {
						t.Errorf("%s closed before capture/ACK: %v", name, err)
					}
				}
				if !h.mu.TryLock() {
					t.Error("capture holds Host memory lock")
				} else {
					h.mu.Unlock()
				}
				if outcome == "panic" {
					panic(injectedPanic)
				}
				if outcome == "lost_ack" {
					return fixturecoord.ErrAbort
				}
				return nil
			}
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				_, err = h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router", LogPath: filepath.Join(root, "child.log")})
			}()
			if captures != 1 {
				t.Errorf("capture count %d, want exactly1", captures)
			}
			if outcome == "panic" {
				if recovered != injectedPanic {
					t.Errorf("panic %v, want exact injected value", recovered)
				}
			} else if recovered != nil {
				t.Errorf("unexpected panic: %v", recovered)
			}
			if outcome == "ack" && err != nil {
				t.Errorf("ACK returned error: %v", err)
			}
			if outcome == "lost_ack" && !errors.Is(err, fixturecoord.ErrStartedUntracked) {
				t.Errorf("creation outcome collapsed: %v", err)
			}
			if stdin == nil || output == nil {
				t.Fatal("injected spawn did not capture actual files")
			}
			// Successful ACK closes at assessment boundary; failed attribution/panic
			// must retain descriptors alongside original child custody for assessment.
			if outcome == "ack" {
				for _, file := range []*os.File{stdin, output} {
					if _, e := file.Stat(); !errors.Is(e, os.ErrClosed) {
						t.Error("successful assessment leaked transient")
					}
				}
			} else {
				for _, file := range []*os.File{stdin, output} {
					if _, e := file.Stat(); e != nil {
						t.Error("unresolved original descriptor evidence lost")
					}
				}
			}
			// Explicit local test finalization closes only actual test files. It is
			// not a conclusion that any child exited, and never waits/signals42.
			if stdin != nil {
				_ = stdin.Close()
			}
			if output != nil {
				_ = output.Close()
			}
			h.mu.Lock()
			h.child = nil
			h.mu.Unlock()
		})
	}
}

func TestIncrement4HostFixedStdioBeforePrearm(t *testing.T) {
	old, importer := processHostAfterStart, testCollectRuntimeCreations
	processHostAfterStart = nil
	testCollectRuntimeCreations = nil
	defer func() { processHostAfterStart = old; testCollectRuntimeCreations = importer }()
	for _, reject := range []bool{false, true} {
		h, _ := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }, Now: func() time.Time { return time.Unix(1700000000, 0) }})
		root, e := os.MkdirTemp(os.TempDir(), "mrt12-fixed-prearm-")
		if e != nil {
			t.Fatal(e)
		}
		var original *retainedHostStdio
		spawns, prearms := 0, 0
		h.testFixturePrearm = func(held *retainedHostStdio) error {
			prearms++
			original = held
			if !h.mu.TryLock() {
				t.Fatal("prearm holds Host lock")
			}
			reservation := h.activeCreation
			h.mu.Unlock()
			if reservation == nil {
				t.Fatal("prearm lacks original reservation")
			}
			for _, file := range []*os.File{held.stdin, held.output} {
				if _, e := file.Stat(); e != nil {
					t.Fatal("prearm precedes original objects")
				}
			}
			if _, e := h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router"}); !errors.Is(e, ErrProcessOwned) {
				t.Errorf("second Start admitted: %v", e)
			}
			if reject {
				return fixturecoord.ErrAbort
			}
			return nil
		}
		h.testSpawn = func(cmd *exec.Cmd) error { spawns++; cmd.Process = &os.Process{Pid: 42}; return nil }
		h.testFixtureCapture = func(context.Context, *os.Process, string) error { return nil }
		_, e = h.Start(context.Background(), LaunchSpec{Path: "/synthetic/router", LogPath: filepath.Join(root, "output")})
		if prearms != 1 || (reject && spawns != 0) || (!reject && spawns != 1) {
			t.Fatal("repeated acquisition/prearm/spawn")
		}
		if reject && !errors.Is(e, fixturecoord.ErrAbort) || !reject && e != nil {
			t.Fatalf("outcome %v", e)
		}
		if original == nil {
			t.Fatal("missing actual origins")
		}
		for _, file := range []*os.File{original.stdin, original.output} {
			if _, e := file.Stat(); !errors.Is(e, os.ErrClosed) {
				t.Error("completed precreation/assessment leaked transient")
			}
		}
		h.mu.Lock()
		if h.activeCreation != nil {
			t.Error("reservation leaked")
		}
		h.child = nil
		h.mu.Unlock()
	}
}

func TestIncrement4SuccessorFixedStdio(t *testing.T) {
	// Only failed capture/panic paths: no successful fake Release/Wait branch.
	for _, panics := range []bool{false, true} {
		root, e := os.MkdirTemp(os.TempDir(), "mrt12-fixed-successor-")
		if e != nil {
			t.Fatal(e)
		}
		stdin, e := os.Open(os.DevNull)
		if e != nil {
			t.Fatal(e)
		}
		output, e := os.OpenFile(filepath.Join(root, "output"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			stdin.Close()
			t.Fatal(e)
		}
		held := &retainedHostStdio{stdin: stdin, output: output}
		s := &Server{}
		calls := 0
		injected := &struct{}{}
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			outcome, e := s.finishSuccessorWithStdio(&os.Process{Pid: 42}, "/synthetic/router", nil, func(context.Context, *os.Process, string) error {
				calls++
				for _, file := range []*os.File{stdin, output} {
					if _, e := file.Stat(); e != nil {
						t.Error("successor closed before capture")
					}
				}
				if panics {
					panic(injected)
				}
				return fixturecoord.ErrAbort
			}, held)
			if outcome != spawnOutcomeStarted || !errors.Is(e, fixturecoord.ErrStartedUntracked) {
				t.Error("successful creation collapsed")
			}
		}()
		if calls != 1 || panics && recovered != injected || !panics && recovered != nil {
			t.Error("capture/panic mismatch")
		}
		if len(s.fixtureSuccessors) != 1 || len(s.fixtureSuccessorStdio) != 1 || s.fixtureSuccessorStdio[0] != held {
			t.Error("actual successor/origins not retained together")
		}
		for _, file := range []*os.File{stdin, output} {
			if _, e := file.Stat(); e != nil {
				t.Error("unresolved successor origins lost")
			}
		}
		held.close()
	}
}
