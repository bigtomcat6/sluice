//go:build unix

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// ForceMinElapsed is the approved monotonic gate between a successful manual
// graceful signal and an explicit force request.
const ForceMinElapsed = 35 * time.Second

// Observation states. An exited child remains identifiable until the manager
// itself reaps it; journal PIDs never substitute for this handle.
const (
	ObservationAbsent  = "absent"
	ObservationRunning = "running"
	ObservationExited  = "exited"
)

var (
	// ErrProcessOwned reports a second live child, which the manager never
	// starts or adopts.
	ErrProcessOwned = errors.New("supervisor process already owned")
	// ErrProcessNotRunning reports that no live child is owned.
	ErrProcessNotRunning = errors.New("supervisor process not running")
	// ErrProcessNotVerified reports a launch outside a verified version copy.
	ErrProcessNotVerified = errors.New("supervisor process not verified")
	// ErrStopNotCurrent reports a stop ID/identity that this host did not bind.
	ErrStopNotCurrent = errors.New("supervisor stop not current")
	// ErrChildExited reports that the exact child already exited before a
	// signal path could be entered.
	ErrChildExited = errors.New("supervisor child already exited")
	// ErrForceEarly reports an elapsed time below ForceMinElapsed.
	ErrForceEarly = errors.New("supervisor force early")
	// ErrForceAlreadySent reports a signal path that has already been entered.
	ErrForceAlreadySent = errors.New("supervisor force already sent")
	// ErrChildCheck reports a failed pre-signal child verification.
	ErrChildCheck = errors.New("supervisor child check failed")
)

// LaunchSpec is a fully fixed launch of one verified runtime copy. It carries
// no arbitrary shell, PID, signal or caller-provided argv from IPC.
type LaunchSpec struct {
	Path                            string
	FixtureOperation                string
	FixtureRevision, FixtureOrdinal uint64
	Args                            []string
	Env                             []string
	ConfigPath                      string
	StateDir                        string
	LogPath                         string
	Build                           lifecycle.Build
}

// ChildIdentity is the exact OS process identity captured at Start.
type ChildIdentity = lifecycle.Identity

// Observation is the live process projection. Identity remains available after
// exit so the manager can reconcile its own binding without a PID lookup.
type Observation struct {
	State    string
	Verified bool
	Identity *lifecycle.Identity
	Build    lifecycle.Build
	ExitCode *int
}

// ProcessHostOptions are explicit dependencies. Verify defaults to the private
// version-copy verifier; tests may provide an isolated executable verifier.
// CheckChild is a deterministic pre-signal check seam; production leaves it nil.
type ProcessHostOptions struct {
	Verify     func(string) error
	Now        func() time.Time
	CheckChild func() error
}

type stopBinding struct {
	id       lifecycle.OperationID
	identity lifecycle.Identity
	started  time.Time
}

type creationCustody struct {
	pid        int
	generation uint64
}

// An incomplete assessment retains the original constructor capability and its
// origins as one fenced record. No ordinary reaper may consume this evidence.
type unresolvedCreation struct {
	child                                       *os.Process
	stdio                                       *retainedHostStdio
	generation                                  uint64
	identity                                    ChildIdentity
	primaryError, captureError, assessmentError error
	primaryPanic, capturePanic, assessmentPanic any
}

// ProcessHost owns at most one live Core child and its stop/force binding. It
// never uses a PID, journal entry or instance.json to reconstruct ownership.
type ProcessHost struct {
	mu         sync.Mutex
	statusMu   sync.RWMutex
	verify     func(string) error
	now        func() time.Time
	checkChild func() error

	child                 *os.Process
	fixtureAttempt        *fixturecoord.Attempt
	ownership             lifecycle.Identity
	coreFacts             *CoreFacts
	identity              lifecycle.Identity
	build                 lifecycle.Build
	reaped                bool
	exitCode              int
	started               int
	stop                  *stopBinding
	forceHit              bool
	signals               int
	forceKillCore         func(int, syscall.Signal) error
	testObservation       *testRuntimeObserver
	creationGeneration    uint64
	activeCreation        *creationCustody
	unresolved            *unresolvedCreation
	testFixturePrearm     func(*retainedHostStdio) error
	testFixtureCapture    func(context.Context, *os.Process, string) error // nil-default private boundary fake
	testFinishObservation func(*testRuntimeObservationAttempt, runtimeObservationChild, string) error
	testWaitChild         func(*os.Process, *syscall.WaitStatus) (int, error)
	testReleaseChild      func(*os.Process) error
	testSpawn             func(*exec.Cmd) error // nil-default; only test binaries inject creation
	testCreationCapture   func(int)             // per-instance nil-default regression pause, outside locks

	snapLive     bool
	snapVerified bool
	snapIdentity lifecycle.Identity
	snapBuild    lifecycle.Build
	snapStop     *stopBinding
}

// NewProcessHost validates its explicit dependencies.
func NewProcessHost(opts ProcessHostOptions) (*ProcessHost, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Verify == nil {
		opts.Verify = func(path string) error {
			if _, _, err := coreruntime.LoadExecutableCandidate(path); err != nil {
				return fmt.Errorf("%w: %v", ErrProcessNotVerified, err)
			}
			return nil
		}
	}
	return &ProcessHost{verify: opts.Verify, now: opts.Now, checkChild: opts.CheckChild}, nil
}

// Start launches one fixed executable with NULL stdin and a private or NULL
// stdout/stderr, in a new process group. It deliberately does not bind the
// child to the caller context or to the manager's lifetime.
// processHostAfterStart is a test-binary observation seam. Production leaves it
// nil; no environment variable or public option enables it.
var processHostAfterStart func(*ProcessHost, *os.Process, ChildIdentity, LaunchSpec)

func (h *ProcessHost) Start(ctx context.Context, spec LaunchSpec) (returnedIdentity ChildIdentity, returnedError error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ChildIdentity{}, err
	}
	if spec.Path == "" || !filepath.IsAbs(spec.Path) {
		return ChildIdentity{}, ErrProcessNotVerified
	}
	if err := h.verify(spec.Path); err != nil {
		return ChildIdentity{}, err
	}
	launchEnv := append([]string(nil), spec.Env...)
	if launchEnv == nil {
		launchEnv = append([]string(nil), os.Environ()...)
	}
	// Admission checks existing compiled context before any fixture acquisition.
	admission, err := fixturecoord.AdmitFixedLaunch(ctx, "core", spec.Path, spec.Args, launchEnv, spec.FixtureOperation, spec.FixtureRevision, spec.FixtureOrdinal)
	if err != nil {
		return ChildIdentity{}, err
	}
	h.mu.Lock()
	observer, capture, afterStart := h.testObservation, h.testCreationCapture, processHostAfterStart
	fixtureCapture, spawn, prearm := h.testFixtureCapture, h.testSpawn, h.testFixturePrearm
	fixtureMode := admission != nil || fixtureCapture != nil || prearm != nil
	var custody *creationCustody
	if h.unresolved != nil {
		h.mu.Unlock()
		return ChildIdentity{}, ErrProcessOwned
	}
	if fixtureMode {
		if h.activeCreation != nil || (h.child != nil && !h.reaped) {
			h.mu.Unlock()
			return ChildIdentity{}, ErrProcessOwned
		}
		custody = &creationCustody{generation: h.creationGeneration + 1}
		h.activeCreation = custody
	}
	h.mu.Unlock()
	var held *retainedHostStdio
	var created runtimeObservationChild
	var createdIdentity ChildIdentity
	var direct *os.Process
	var fixtureAttempt *fixturecoord.Attempt
	var attempt *testRuntimeObservationAttempt
	locked := false
	// This is the SINGLE close/retain owner. No later Close defer may run ahead
	// of capture/ACK; panic and error keep actual origins with the original child.
	defer func() {
		primaryPanic := recover()
		if locked {
			h.mu.Unlock()
			locked = false
		}
		var captureError error
		var capturePanic any
		if created.pid > 0 && fixtureCapture != nil {
			capturePanic = creationAssessmentPanic(func() { captureError = fixtureCapture(ctx, direct, spec.Path) })
			if captureError != nil && returnedError == nil {
				returnedIdentity = createdIdentity
				returnedError = &fixturecoord.StartedUntracked{Cause: captureError}
			}
		}
		if primaryPanic == nil {
			primaryPanic = capturePanic
		}
		if created.pid > 0 && capture != nil && primaryPanic == nil {
			primaryPanic = creationAssessmentPanic(func() { capture(created.pid) })
		}
		// Exactly one ordinary assessment, even when capture failed or panicked.
		var assessmentError error
		assessmentPanic := creationAssessmentPanic(func() { assessmentError = h.finishObservation(attempt, created, spec.Path) })
		tracked := fixtureMode || attempt != nil || h.testFinishObservation != nil
		if created.pid > 0 && tracked && returnedError == nil && assessmentError != nil {
			returnedIdentity = createdIdentity
			returnedError = &fixturecoord.StartedUntracked{Cause: assessmentError}
		}
		if created.pid > 0 && afterStart != nil && returnedError == nil && primaryPanic == nil && assessmentPanic == nil {
			primaryPanic = creationAssessmentPanic(func() { afterStart(h, direct, createdIdentity, spec) })
		}
		complete := returnedError == nil && primaryPanic == nil && assessmentError == nil && assessmentPanic == nil
		retain := created.pid > 0 && tracked && !complete
		// Publish unresolved custody before relinquishing the in-flight fence.
		h.mu.Lock()
		if retain {
			h.unresolved = &unresolvedCreation{child: direct, stdio: held, generation: h.creationGeneration,
				identity: createdIdentity, primaryError: returnedError, captureError: captureError, assessmentError: assessmentError,
				primaryPanic: primaryPanic, capturePanic: capturePanic, assessmentPanic: assessmentPanic}
			h.child = direct
			h.statusMu.Lock()
			h.snapLive = true
			h.snapVerified = false
			h.snapIdentity = lifecycle.Identity{}
			h.snapBuild = lifecycle.Build{}
			h.snapStop = nil
			h.statusMu.Unlock()
		}
		if custody != nil && h.activeCreation == custody {
			h.activeCreation = nil
		}
		h.mu.Unlock()
		if !retain {
			held.close()
		}
		if primaryPanic != nil {
			panic(primaryPanic)
		}
		// An existing primary error wins over a secondary assessment panic.
		if assessmentPanic != nil && returnedError == nil {
			panic(assessmentPanic)
		}
	}()
	acquire := func() error {
		stdin, e := os.Open(os.DevNull)
		if e != nil {
			return e
		}
		held = &retainedHostStdio{stdin: stdin}
		output, e := openChildOutput(spec.LogPath)
		if e != nil {
			return e
		}
		held.output = output
		return nil
	}
	if fixtureMode {
		// Reservation is held, Host/status memory locks are not.
		if err = acquire(); err != nil {
			return ChildIdentity{}, err
		}
		if prearm != nil {
			if err = prearm(held); err != nil {
				return ChildIdentity{}, err
			}
		}
		if admission != nil {
			fixed, e := fixturecoord.BindFixedStdio(held.stdin, held.output, held.output)
			if e != nil {
				return ChildIdentity{}, e
			}
			fixtureAttempt, err = admission.Prepare(ctx, fixed)
			if err != nil {
				return ChildIdentity{}, err
			}
			launchEnv = fixtureAttempt.Environment(launchEnv)
			if fixtureCapture == nil {
				fixtureCapture = fixtureAttempt.Started
			}
		}
	}
	attempt = observer.begin("core", spec.Path)
	h.mu.Lock()
	locked = true
	if h.unresolved != nil {
		return ChildIdentity{}, ErrProcessOwned
	}
	if fixtureMode {
		if h.activeCreation != custody || custody.generation != h.creationGeneration+1 {
			return ChildIdentity{}, ErrProcessOwned
		}
	} else if h.activeCreation != nil {
		return ChildIdentity{}, ErrProcessOwned
	}
	if h.child != nil && !h.reaped {
		exited, e := h.reapIfExitedLocked()
		if e != nil {
			return ChildIdentity{}, e
		}
		if !exited {
			return ChildIdentity{}, ErrProcessOwned
		}
	}
	if !fixtureMode {
		if err = acquire(); err != nil {
			return ChildIdentity{}, err
		}
	}
	if fixtureMode {
		if err = ctx.Err(); err != nil {
			return ChildIdentity{}, err
		}
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Stdin = held.stdin
	cmd.Stdout = held.output
	cmd.Stderr = held.output
	cmd.Env = launchEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spawn == nil {
		spawn = func(command *exec.Cmd) error { return command.Start() }
	}
	if err = spawn(cmd); err != nil {
		return ChildIdentity{}, err
	}
	// Successful constructor first; no fallible observer/prearm remains before
	// actual direct child and its descriptor origins enter retained custody.
	created.pid = cmd.Process.Pid
	created.handle = cmd.Process
	direct = cmd.Process
	h.creationGeneration++
	if custody != nil {
		custody.pid = created.pid
		custody.generation = h.creationGeneration
	} else if fixtureCapture != nil || attempt != nil || afterStart != nil || capture != nil {
		custody = &creationCustody{pid: created.pid, generation: h.creationGeneration}
		h.activeCreation = custody
	}
	if fixtureCapture != nil {
		h.child = direct
		h.reaped = false
	}
	createdIdentity.PID = uint32(created.pid)
	createdIdentity.StartedAt = h.now().UTC().UnixMilli()
	identity := createdIdentity
	if identity.Validate() != nil {
		if fixtureCapture != nil {
			return identity, &fixturecoord.StartedUntracked{Cause: ErrProcessNotRunning}
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Release()
		return ChildIdentity{}, ErrProcessNotRunning
	}
	h.child = cmd.Process
	h.fixtureAttempt = fixtureAttempt
	h.ownership = identity
	h.coreFacts = nil
	h.identity = lifecycle.Identity{}
	h.build = lifecycle.Build{}
	h.reaped = false
	h.exitCode = 0
	h.stop = nil
	h.forceHit = false
	h.started++
	h.statusMu.Lock()
	h.snapLive = true
	h.snapVerified = false
	h.snapIdentity = lifecycle.Identity{}
	h.snapBuild = lifecycle.Build{}
	h.snapStop = nil
	h.statusMu.Unlock()
	createdIdentity = identity
	return identity, nil
}

func (h *ProcessHost) releaseCreationCustody(c *creationCustody) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeCreation == c {
		h.activeCreation = nil
	}
}
func (h *ProcessHost) creationInFlightLocked() bool {
	c := h.activeCreation
	return c != nil && c.generation == h.creationGeneration && h.child != nil && c.pid == h.child.Pid
}

func creationAssessmentPanic(effect func()) (panicked any) {
	defer func() { panicked = recover() }()
	effect()
	return nil
}

// Nil-default boundaries keep pure custody regressions from operating on their
// synthetic process handle, including while the old owner behavior is RED.
func (h *ProcessHost) finishObservation(attempt *testRuntimeObservationAttempt, child runtimeObservationChild, path string) error {
	if h.testFinishObservation != nil {
		return h.testFinishObservation(attempt, child, path)
	}
	return attempt.finish(child, path)
}
func (h *ProcessHost) waitChild(status *syscall.WaitStatus) (int, error) {
	if h.testWaitChild != nil {
		return h.testWaitChild(h.child, status)
	}
	return syscall.Wait4(h.child.Pid, status, syscall.WNOHANG, nil)
}
func (h *ProcessHost) releaseChild() error {
	if h.testReleaseChild != nil {
		return h.testReleaseChild(h.child)
	}
	return h.child.Release()
}

func (h *ProcessHost) setTestRuntimeObserver(observer *testRuntimeObserver) {
	h.mu.Lock()
	h.testObservation = observer
	h.mu.Unlock()
}

func openChildOutput(path string) (*os.File, error) {
	if path == "" {
		return os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("supervisor output path invalid")
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Observe performs a non-blocking wait on the same owned process handle. It is
// the only reaper in this host.
func (h *ProcessHost) Observe(ctx context.Context) (Observation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.child == nil {
		return Observation{State: ObservationAbsent}, nil
	}
	if h.reaped {
		return h.observationLocked(ObservationExited), nil
	}
	exited, err := h.pollLocked()
	if err != nil {
		return Observation{}, err
	}
	if exited {
		return h.observationLocked(ObservationExited), nil
	}
	return h.observationLocked(ObservationRunning), nil
}

func (h *ProcessHost) observationLocked(state string) Observation {
	out := Observation{State: state}
	if h.coreFacts != nil {
		identity := h.coreFacts.Identity
		out.Identity = &identity
		out.Build = h.coreFacts.Build
		out.Verified = true
	}
	if state == ObservationExited {
		code := h.exitCode
		out.ExitCode = &code
	}
	return out
}

func (h *ProcessHost) reapIfExitedLocked() (bool, error) {
	if h.unresolved != nil {
		return false, fixturecoord.ErrStartedUntracked
	}
	if h.child == nil || h.reaped {
		return true, nil
	}
	if h.creationInFlightLocked() {
		return false, nil
	}
	for {
		var status syscall.WaitStatus
		pid, err := h.waitChild(&status)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if pid == 0 {
			return false, nil
		}
		h.reaped = true
		h.exitCode = status.ExitStatus()
		h.fixtureAttempt.Joined(h.exitCode)
		_ = h.releaseChild()
		h.statusMu.Lock()
		h.snapLive = false
		h.snapStop = nil
		h.statusMu.Unlock()
		return true, nil
	}
}

func (h *ProcessHost) pollLocked() (bool, error) {
	if h.unresolved != nil {
		return false, fixturecoord.ErrStartedUntracked
	}
	if h.child == nil {
		return true, nil
	}
	if h.reaped {
		return true, nil
	}
	if h.creationInFlightLocked() {
		return false, nil
	}
	if h.checkChild != nil {
		if err := h.checkChild(); err != nil {
			return false, fmt.Errorf("%w: %v", ErrChildCheck, err)
		}
	}
	for {
		var status syscall.WaitStatus
		pid, err := h.waitChild(&status)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if pid == 0 {
			return false, nil
		}
		h.reaped = true
		h.exitCode = status.ExitStatus()
		h.fixtureAttempt.Joined(h.exitCode)
		_ = h.releaseChild()
		h.statusMu.Lock()
		h.snapLive = false
		h.snapStop = nil
		h.statusMu.Unlock()
		return true, nil
	}
}

// gracefulStop sends SIGTERM to the verified live process group and records the
// one monotonic force origin only after the signal path succeeded.
func (h *ProcessHost) gracefulStop(stopID lifecycle.OperationID, expected lifecycle.Identity) error {
	if _, err := lifecycle.ParseOperationID(stopID.String()); err != nil {
		return ErrStopNotCurrent
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.child == nil || h.reaped || expected != h.identity {
		return ErrStopNotCurrent
	}
	if h.stop != nil {
		return ErrStopNotCurrent
	}
	exited, err := h.pollLocked()
	if err != nil {
		return err
	}
	if exited {
		return ErrChildExited
	}
	if err := syscall.Kill(-h.child.Pid, syscall.SIGTERM); err != nil {
		return err
	}
	binding := &stopBinding{id: stopID, identity: expected, started: h.now()}
	h.stop = binding
	h.statusMu.Lock()
	h.snapStop = binding
	h.statusMu.Unlock()
	return nil
}

// StopElapsed reports the recorded monotonic origin for the exact binding. It
// does not reap, discover a PID or treat elapsed time as authorization.
func (h *ProcessHost) StopElapsed(stopID lifecycle.OperationID, expected lifecycle.Identity) (time.Duration, bool) {
	h.statusMu.RLock()
	binding := h.snapStop
	live := h.snapLive
	identity := h.snapIdentity
	h.statusMu.RUnlock()
	if !live || binding == nil || binding.id != stopID || binding.identity != expected || identity != expected {
		return 0, false
	}
	return h.now().Sub(binding.started), true
}

// BindCoreFacts attaches verified lifecycle facts to the retained live Child.
// The facts must name the exact owned PID; the manager never synthesizes them
// from its spawn clock.
func (h *ProcessHost) BindCoreFacts(ownership ChildIdentity, facts CoreFacts) error {
	if facts.Identity.Validate() != nil || facts.Build.Validate() != nil ||
		facts.LaunchFingerprint == "" || facts.Identity.PID != ownership.PID {
		return ErrCoreIdentityMismatch
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unresolved != nil {
		return fixturecoord.ErrStartedUntracked
	}
	if h.child == nil || h.reaped || h.ownership != ownership || facts.Identity.PID != h.ownership.PID {
		return ErrStopNotCurrent
	}
	h.coreFacts = &facts
	h.identity = facts.Identity
	h.build = facts.Build
	h.statusMu.Lock()
	h.snapVerified = true
	h.snapIdentity = facts.Identity
	h.snapBuild = facts.Build
	h.statusMu.Unlock()
	return nil
}

// OwnershipIdentity reports the retained handle token used only to pair the
// verified facts. It is never exposed as Core status.
func (h *ProcessHost) OwnershipIdentity() (ChildIdentity, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unresolved != nil || h.child == nil || h.reaped {
		return ChildIdentity{}, false
	}
	return h.ownership, true
}

// ForceEligibility revalidates the exact live child under the child lock. A
// false return with a nil error means no matching binding exists.
func (h *ProcessHost) ForceEligibility(stopID lifecycle.OperationID, expected lifecycle.Identity) (time.Duration, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop == nil || h.stop.id != stopID || h.stop.identity != expected ||
		h.child == nil || h.identity != expected {
		return 0, false, nil
	}
	exited, err := h.pollLocked()
	if err != nil {
		return 0, false, err
	}
	if exited {
		return 0, false, ErrChildExited
	}
	return h.now().Sub(h.stop.started), true, nil
}

// ForceStop is the only force path. It accepts no PID or signal parameter and
// reuses only the stop binding this host created. notSent is true only when the
// signal path was never invoked before a terminal error.
func (h *ProcessHost) ForceStop(expected lifecycle.Identity, stopID lifecycle.OperationID) (notSent bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop == nil || h.stop.id != stopID || h.stop.identity != expected ||
		h.child == nil || h.identity != expected {
		return true, ErrStopNotCurrent
	}
	if h.forceHit {
		return false, ErrForceAlreadySent
	}
	if h.now().Sub(h.stop.started) < ForceMinElapsed {
		return true, ErrForceEarly
	}
	exited, checkErr := h.pollLocked()
	if checkErr != nil {
		return true, checkErr
	}
	if exited {
		return true, ErrChildExited
	}
	// Entering the signal path commits this attempt even when the syscall fails.
	h.forceHit = true
	h.signals++
	kill := h.forceKillCore
	if kill == nil {
		kill = syscall.Kill
	}
	// Signal this exact retained Child handle. No group fallback, PID lookup or
	// second signal path exists; entering this syscall fences the attempt even
	// when the call returns an error.
	if err := kill(h.child.Pid, syscall.SIGKILL); err != nil {
		return false, fmt.Errorf("kill owned child %d: %w", h.child.Pid, err)
	}
	return false, nil
}

// LiveIdentity reports the exact owned identity without reaping. It is used by
// admission checks; force rechecks the child independently.
func (h *ProcessHost) LiveIdentity() (lifecycle.Identity, bool) {
	h.statusMu.RLock()
	defer h.statusMu.RUnlock()
	if !h.snapLive || !h.snapVerified {
		return lifecycle.Identity{}, false
	}
	return h.snapIdentity, true
}

// LiveObservation projects the currently owned handle without checking or
// reaping it. Status reads stay non-blocking; reconciliation reaps separately.
func (h *ProcessHost) LiveObservation() Observation {
	h.statusMu.RLock()
	defer h.statusMu.RUnlock()
	if !h.snapLive {
		return Observation{State: ObservationAbsent}
	}
	if !h.snapVerified {
		return Observation{State: ObservationRunning}
	}
	identity := h.snapIdentity
	return Observation{State: ObservationRunning, Verified: true, Identity: &identity, Build: h.snapBuild}
}

// retainedCoreFacts snapshots only facts already bound to this retained live
// Child. Callers must release server arbitration before acquiring the host
// mutex and must bind the fingerprint to their verified files and paths.
func (h *ProcessHost) retainedCoreFacts(expected lifecycle.Identity) (CoreFacts, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unresolved != nil || h.child == nil || h.reaped || h.coreFacts == nil || h.identity != expected ||
		h.coreFacts.Identity != expected || h.coreFacts.Phase != lifecycle.PhaseRunning {
		return CoreFacts{}, false
	}
	facts := *h.coreFacts
	facts.Capabilities = append([]string(nil), facts.Capabilities...)
	if facts.Gate.OperationID != nil {
		id := *facts.Gate.OperationID
		facts.Gate.OperationID = &id
	}
	if facts.Gate.ActivatedOperationID != nil {
		id := *facts.Gate.ActivatedOperationID
		facts.Gate.ActivatedOperationID = &id
	}
	return facts, true
}

func (h *ProcessHost) setCheckChild(fn func() error) {
	h.mu.Lock()
	h.checkChild = fn
	h.mu.Unlock()
}

func (h *ProcessHost) setForceKillCore(fn func(int, syscall.Signal) error) {
	h.mu.Lock()
	h.forceKillCore = fn
	h.mu.Unlock()
}

// ForceSignalCount is test/diagnostic evidence about entered signal paths.
func (h *ProcessHost) ForceSignalCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.signals
}

// StartCount is diagnostic evidence that automatic code never resurrects a
// stopped Core.
func (h *ProcessHost) StartCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started
}

// WaitExit waits for this exact child to exit without reaping a different PID.
func (h *ProcessHost) WaitExit(ctx context.Context, expected lifecycle.Identity, timeout time.Duration) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		h.mu.Lock()
		if h.identity != expected {
			h.mu.Unlock()
			return 0, ErrStopNotCurrent
		}
		exited, err := h.pollLocked()
		code := h.exitCode
		h.mu.Unlock()
		if err != nil {
			return 0, err
		}
		if exited {
			return code, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-deadline.C:
			return 0, context.DeadlineExceeded
		case <-ticker.C:
		}
	}
}

// Close releases host-local resources. It never signals the detached child.
func (h *ProcessHost) Close() {}
