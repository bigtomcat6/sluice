//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"sluice/internal/fixturecoord"
)

// Every old and corrected path uses these explicit injected boundaries. The
// synthetic Process never reaches a real observer, Wait4, Release or signal.
type fix1CustodyHarness struct {
	host                    *ProcessHost
	original                *os.Process
	first                   *retainedHostStdio
	spawns, waits, releases int
	path                    string
}

func newFix1CustodyHarness(t *testing.T) *fix1CustodyHarness {
	t.Helper()
	after, importer := processHostAfterStart, testCollectRuntimeCreations
	processHostAfterStart, testCollectRuntimeCreations = nil, nil
	t.Cleanup(func() { processHostAfterStart, testCollectRuntimeCreations = after, importer })
	h, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }, Now: func() time.Time { return time.Unix(1700000000, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(os.TempDir(), "mrt12-fix1-custody-")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("owned root mode=%v, want directory0700", info.Mode())
	}
	t.Logf("retained private file-only root=%s mode=%#o", root, info.Mode().Perm())
	f := &fix1CustodyHarness{host: h, path: filepath.Join(root, "output")}
	h.testFixturePrearm = func(held *retainedHostStdio) error {
		if f.first == nil {
			f.first = held
		}
		t.Cleanup(held.close)
		return nil
	}
	h.testSpawn = func(command *exec.Cmd) error {
		f.spawns++
		command.Process = &os.Process{Pid: 42}
		if f.original == nil {
			f.original = command.Process
		}
		return nil
	}
	h.testWaitChild = func(child *os.Process, status *syscall.WaitStatus) (int, error) {
		f.waits++
		if child != f.original {
			t.Error("reaper received replacement capability")
		}
		*status = 0
		return child.Pid, nil
	}
	h.testReleaseChild = func(child *os.Process) error {
		f.releases++
		if child != f.original {
			t.Error("release received replacement capability")
		}
		return nil
	}
	return f
}

func (f *fix1CustodyHarness) assertPure(t *testing.T) {
	t.Helper()
	if f.host.testObservation != nil || f.host.testCreationCapture != nil || processHostAfterStart != nil || testCollectRuntimeCreations != nil {
		t.Fatal("actual observer/importer/creationCapture/afterStart enabled")
	}
	if f.host.testWaitChild == nil || f.host.testReleaseChild == nil || f.host.testFinishObservation == nil {
		t.Fatal("missing explicit pure reaper/assessment boundary")
	}
}

func (f *fix1CustodyHarness) start() (identity ChildIdentity, err error, panicked any) {
	defer func() { panicked = recover() }()
	identity, err = f.host.Start(context.Background(), LaunchSpec{Path: "/synthetic/router", LogPath: f.path})
	return
}

func (f *fix1CustodyHarness) unresolved(t *testing.T) *unresolvedCreation {
	t.Helper()
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	record := f.host.unresolved
	if record == nil || record.child != f.original || record.stdio != f.first || record.generation != f.host.creationGeneration || record.identity.PID != 42 {
		t.Fatal("unresolved original Child/origins/generation/assessment are not retained together")
	}
	if f.host.activeCreation != nil {
		t.Fatal("unresolved transfer did not relinquish completed in-flight reservation")
	}
	return record
}

func TestIncrement4Fix1UnresolvedCustodyFencesOrdinaryOwners(t *testing.T) {
	for _, panicCapture := range []bool{false, true} {
		t.Run(map[bool]string{false: "capture_error", true: "capture_panic"}[panicCapture], func(t *testing.T) {
			f := newFix1CustodyHarness(t)
			injected := &struct{}{}
			captures, finishes := 0, 0
			f.host.testFixtureCapture = func(context.Context, *os.Process, string) error {
				f.assertPure(t)
				captures++
				if panicCapture {
					panic(injected)
				}
				return fixturecoord.ErrAbort
			}
			f.host.testFinishObservation = func(_ *testRuntimeObservationAttempt, child runtimeObservationChild, _ string) error {
				f.assertPure(t)
				finishes++
				if child.handle != f.original {
					t.Error("assessment reconstructed original from PID")
				}
				if !f.host.mu.TryLock() {
					t.Fatal("assessment holds Host lock")
				}
				f.host.mu.Unlock()
				return nil
			}
			f.assertPure(t)
			_, err, panicked := f.start()
			t.Logf("initial err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			if panicCapture && panicked != injected || !panicCapture && (panicked != nil || !errors.Is(err, fixturecoord.ErrStartedUntracked)) {
				t.Fatalf("initial capture outcome err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			}
			if captures != 1 || finishes != 1 {
				t.Fatalf("want exactly1 capture/assessment: err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			}
			if f.first == nil || f.original == nil {
				t.Fatalf("missing acquired origins/original: err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			}
			record := f.unresolved(t)
			originalGeneration := f.host.creationGeneration
			// On the old RED owner these reach only the injected fake reaper.
			_, observeErr := f.host.Observe(context.Background())
			if !errors.Is(observeErr, fixturecoord.ErrStartedUntracked) {
				t.Error("ordinary Observe did not report unresolved assessment")
			}
			f.host.mu.Lock()
			_, reapErr := f.host.reapIfExitedLocked()
			f.host.mu.Unlock()
			if !errors.Is(reapErr, fixturecoord.ErrStartedUntracked) {
				t.Error("ordinary reap did not report unresolved assessment")
			}
			if _, admitted := f.host.OwnershipIdentity(); admitted {
				t.Error("unresolved child advertised an admitted ownership identity")
			}
			if _, admitted := f.host.LiveIdentity(); admitted || f.host.LiveObservation().Verified {
				t.Error("unresolved child advertised verified facts")
			}
			f.host.Close() // Actual Host.Close is a no-op, never a detach API.
			_, replacementErr, replacementPanic := f.start()
			if !errors.Is(replacementErr, ErrProcessOwned) || replacementPanic != nil {
				t.Error("unresolved original allowed replacement")
			}
			if f.spawns != 1 || f.waits != 0 || f.releases != 0 {
				t.Errorf("ordinary actions spawns=%d waits=%d releases=%d", f.spawns, f.waits, f.releases)
			}
			if f.host.child != f.original || f.host.creationGeneration != originalGeneration || f.host.reaped {
				t.Error("original child/generation consumed")
			}
			if f.unresolved(t) != record {
				t.Error("unresolved assessment record replaced")
			}
			for _, file := range []*os.File{f.first.stdin, f.first.output} {
				if _, e := file.Stat(); e != nil {
					t.Error("unresolved origins lost")
				}
			}
		})
	}
}

func TestIncrement4Fix1CaptureAndAssessmentBothOwnCompletion(t *testing.T) {
	captureErr, assessmentErr := errors.New("capture primary"), errors.New("assessment incomplete")
	capturePanic, assessmentPanic := &struct{ role string }{"capture"}, &struct{ role string }{"assessment"}
	for _, tc := range []struct{ name, capture, assessment string }{
		{"complete", "ack", "ok"},
		{"ack_assessment_error", "ack", "error"},
		{"ack_assessment_panic", "ack", "panic"},
		{"capture_error_assessment_error", "error", "error"},
		{"capture_error_assessment_panic", "error", "panic"},
		{"capture_panic_assessment_error", "panic", "error"},
		{"capture_panic_assessment_panic", "panic", "panic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix1CustodyHarness(t)
			captures, finishes := 0, 0
			f.host.testFixtureCapture = func(context.Context, *os.Process, string) error {
				f.assertPure(t)
				captures++
				if tc.capture == "panic" {
					panic(capturePanic)
				}
				if tc.capture == "error" {
					return captureErr
				}
				return nil
			}
			f.host.testFinishObservation = func(_ *testRuntimeObservationAttempt, child runtimeObservationChild, _ string) error {
				f.assertPure(t)
				finishes++
				if child.handle != f.original {
					t.Error("assessment reconstructed original from PID")
				}
				if !f.host.mu.TryLock() {
					t.Fatal("assessment holds Host lock")
				}
				f.host.mu.Unlock()
				if f.first == nil {
					t.Fatalf("assessment reached without acquired origins: captures=%d assessments=%d spawns=%d", captures, finishes, f.spawns)
				}
				for _, file := range []*os.File{f.first.stdin, f.first.output} {
					if _, e := file.Stat(); e != nil {
						t.Error("origin closed before ordinary assessment")
					}
				}
				if tc.assessment == "panic" {
					panic(assessmentPanic)
				}
				if tc.assessment == "error" {
					return assessmentErr
				}
				return nil
			}
			f.assertPure(t)
			identity, err, panicked := f.start()
			t.Logf("initial identity=%v err=%v panic=%#v captures=%d assessments=%d spawns=%d", identity, err, panicked, captures, finishes, f.spawns)
			if captures != 1 || finishes != 1 || f.spawns != 1 {
				t.Fatalf("want exactly1 constructor/capture/assessment: err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			}
			if f.first == nil || f.original == nil {
				t.Fatalf("missing acquired origins/original: err=%v panic=%#v captures=%d assessments=%d spawns=%d", err, panicked, captures, finishes, f.spawns)
			}
			switch tc.capture {
			case "panic":
				if panicked != capturePanic {
					t.Error("primary capture panic replaced")
				}
			case "error":
				if panicked != nil || !errors.Is(err, fixturecoord.ErrStartedUntracked) || !errors.Is(err, captureErr) {
					t.Error("primary capture error replaced")
				}
			default:
				if tc.assessment == "panic" {
					if panicked != assessmentPanic {
						t.Error("assessment panic lost")
					}
				} else if tc.assessment == "error" {
					if panicked != nil || !errors.Is(err, fixturecoord.ErrStartedUntracked) || !errors.Is(err, assessmentErr) {
						t.Error("incomplete assessment reported success")
					}
				} else if panicked != nil || err != nil || identity.PID != 42 {
					t.Error("complete assessment did not succeed")
				}
			}
			complete := tc.capture == "ack" && tc.assessment == "ok"
			if complete {
				if f.host.unresolved != nil || f.host.activeCreation != nil {
					t.Error("complete assessment retained unresolved custody")
				}
			} else {
				record := f.unresolved(t)
				if tc.capture == "error" && record.captureError != captureErr || tc.capture == "panic" && record.capturePanic != capturePanic {
					t.Error("primary capture evidence lost")
				}
				if tc.assessment == "error" && record.assessmentError != assessmentErr || tc.assessment == "panic" && record.assessmentPanic != assessmentPanic {
					t.Error("ordinary assessment evidence lost")
				}
			}
			for _, file := range []*os.File{f.first.stdin, f.first.output} {
				_, e := file.Stat()
				if complete && !errors.Is(e, os.ErrClosed) || !complete && e != nil {
					t.Error("descriptor close predicate ignores incomplete assessment")
				}
			}
			if f.host.child != f.original || f.waits != 0 || f.releases != 0 {
				t.Error("original constructor capability changed")
			}
		})
	}
}
