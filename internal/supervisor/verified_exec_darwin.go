//go:build darwin

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"sluice/internal/coreruntime"
)

const (
	// Darwin sys/proc.h process states. A child suspended by
	// POSIX_SPAWN_START_SUSPENDED reports SSTOP until this process sends
	// SIGCONT; a zombie reports SZOMB.
	darwinSSTOP = 4
	darwinSZOMB = 5

	// resumeConfirmTimeout bounds the observation that the proven child really
	// left the spawn-suspend state after SIGCONT.
	resumeConfirmTimeout = 5 * time.Second
	// execSuspendTimeout bounds the observation that a spawned child is
	// suspended before the proof. It is a confirmation of the flag, not a wait
	// for user code.
	execSuspendTimeout = 2 * time.Second
	// toolRunTimeout bounds one built-in init/migrate run.
	toolRunTimeout = 30 * time.Second
)

// verifiedProcessExecutable is the narrow kernel-evidence boundary. Production
// always reads the bounded KERN_PROCARGS2 vector; only a test may substitute a
// deterministic failure to exercise the fail-closed path.
var verifiedProcessExecutable = coreruntime.ReadProcessExecutableIdentity

// verifiedChildWhileSuspended is a deterministic test-only pause after the
// suspended spawn and before the held descriptor is re-proved. Production
// leaves it nil.
var verifiedChildWhileSuspended func(pid int)

// verifiedToolTimeout is the production tool bound, overridable by a test.
var verifiedToolTimeout = toolRunTimeout

// errVerifiedExecUnsupported keeps the refusal vocabulary visible: a build
// without the reviewed binding says so explicitly instead of guessing.
var (
	errVerifiedExecUnsupported = errors.New("supervisor verified executable launch unsupported")
	errVerifiedExecRefused     = errors.New("supervisor verified executable launch refused")
	errVerifiedToolFailed      = errors.New("verified tool exited with a failure status")
	errVerifiedChildGone       = errors.New("verified child exit state unavailable")
)

// verifiedLaunch is one launch decision. A nil Child means no process was
// created. A non-nil Child with Started false was created but never observed to
// resume; the gate either killed and reaped it or collected its terminal status.
// Started is true only after the kernel was observed to release the proven child
// from its spawn suspension.
type verifiedLaunch struct {
	Child   *verifiedChild
	Started bool
}

// verifiedChild is the single owner of one gated child's numeric pid. Every
// wait goes through this value and records the terminal status; after that no
// signal may be addressed to the pid again. A wait that reports a stop is not
// terminal and is retried, never mistaken for an exit. haveStatus distinguishes
// a collected WaitStatus from the zero value of a child this process no longer
// owns, so an unavailable status can never read as a successful zero exit.
type verifiedChild struct {
	pid        int
	reaped     bool
	haveStatus bool
	status     syscall.WaitStatus
}

// startVerifiedExecutable starts cmd's exact argv and environment through the
// public POSIX_SPAWN_START_SUSPENDED attribute, proves the kernel mapped exactly
// the held object, and only then resumes it. Stdio must be concrete files,
// because this spawn is a direct descriptor handoff rather than an os/exec pipe.
func startVerifiedExecutable(held *coreruntime.HeldExecutable, cmd *exec.Cmd) (verifiedLaunch, error) {
	if held == nil || cmd == nil || cmd.Path == "" || len(cmd.Args) == 0 ||
		cmd.Args[0] != cmd.Path || !filepath.IsAbs(cmd.Path) {
		return verifiedLaunch{}, errVerifiedExecRefused
	}
	// This gate owns exactly SIGCONT/SIGKILL on the pid and uses its own wait
	// owner, so any os/exec process attribute that would change the identity,
	// trace, session or group of the child is refused instead of silently
	// ignored. The gate sets its own process group through posix_spawn.
	if attr := cmd.SysProcAttr; attr != nil &&
		(attr.Setpgid || attr.Pgid != 0 || attr.Setsid || attr.Setctty ||
			attr.Noctty || attr.Ctty != 0 || attr.Foreground || attr.Ptrace ||
			attr.Chroot != "" || attr.Credential != nil) {
		return verifiedLaunch{}, errVerifiedExecRefused
	}
	stdin, stdinOK := cmd.Stdin.(*os.File)
	stdout, stdoutOK := cmd.Stdout.(*os.File)
	stderr, stderrOK := cmd.Stderr.(*os.File)
	if !stdinOK || !stdoutOK || !stderrOK {
		return verifiedLaunch{}, errVerifiedExecRefused
	}
	// cmd.Environ is the exact environment os/exec would have passed: a nil Env
	// inherits the process environment and duplicates are deduplicated. The
	// kernel proof below compares against this same slice.
	env := cmd.Environ()
	pid, created, err := posixSpawnSuspended(cmd.Path, cmd.Args, env, stdin, stdout, stderr)
	if !created {
		// The POSIX spawn contract: an error with no child leaves nothing to own.
		return verifiedLaunch{}, err
	}
	child := &verifiedChild{pid: pid}
	fail := func(cause error) (verifiedLaunch, error) {
		child.killAndReap()
		return verifiedLaunch{Child: child}, cause
	}
	if err != nil {
		// posix_spawn reported a child but not a usable pid; it is not ours to
		// signal or wait for, so the launch stays unknown.
		return verifiedLaunch{Child: child}, err
	}
	// POSIX_SPAWN_START_SUSPENDED returns with the child already executable and
	// unable to run user code. Confirm that state within a bound instead of
	// trusting the flag alone; any other state fails closed.
	if !awaitSuspended(pid, execSuspendTimeout) {
		return fail(errVerifiedExecRefused)
	}
	if verifiedChildWhileSuspended != nil {
		verifiedChildWhileSuspended(pid)
	}
	// Re-prove the held bytes and layout while the child cannot run, so a
	// change after the caller approved the copy is never resumed.
	if err := held.Reverify(); err != nil {
		return fail(errVerifiedExecRefused)
	}
	proof, err := verifiedProcessExecutable(pid, cmd.Args, env)
	if err != nil || proof != held.Identity() {
		return fail(errVerifiedExecRefused)
	}
	if !processSuspended(pid) {
		return fail(errVerifiedExecRefused)
	}
	started, err := child.resume()
	if err != nil {
		return fail(err)
	}
	// A child that became terminal during the confirmation was never verified
	// as a running successor. The gate already collected its status; callers
	// must not report it as started.
	return verifiedLaunch{Child: child, Started: started}, nil
}

// resume delivers SIGCONT and observes the child leave SSTOP. The returned
// bool is true only after that observation; a child that exited first is left
// reaped and false.
func (c *verifiedChild) resume() (bool, error) {
	if err := syscall.Kill(c.pid, syscall.SIGCONT); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			// The child died before it could be resumed. Collect the terminal
			// status if this process still owns it, and report no resume.
			_, _ = c.waitTerminal(0)
			return false, nil
		}
		return false, err
	}
	deadline := time.Now().Add(resumeConfirmTimeout)
	for {
		state, err := processState(c.pid)
		if err == nil {
			switch state {
			case darwinSSTOP:
				// Not resumed yet; keep observing within the bound.
			case darwinSZOMB:
				_, _ = c.waitTerminal(0)
				return false, nil
			default:
				return true, nil
			}
		} else if terminal, _ := c.terminalNow(); terminal {
			return false, nil
		}
		if time.Now().After(deadline) {
			return false, errVerifiedExecRefused
		}
		time.Sleep(time.Millisecond)
	}
}

// terminalNow reports whether one non-blocking wait already collected a
// terminal status. Stops are not terminal.
func (c *verifiedChild) terminalNow() (bool, error) {
	var ws syscall.WaitStatus
	got, err := syscall.Wait4(c.pid, &ws, syscall.WNOHANG|syscall.WUNTRACED, nil)
	if errors.Is(err, syscall.EINTR) {
		return false, nil
	}
	if errors.Is(err, syscall.ECHILD) {
		c.reaped = true
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if got == 0 || waitStatusStopped(ws) {
		return false, nil
	}
	c.reaped, c.haveStatus, c.status = true, true, ws
	return true, nil
}

// waitTerminal waits for a terminal status. timeout < 0 blocks until the child
// is reaped; otherwise the wait stops polling at the deadline. A stop is never
// terminal. ECHILD marks the child reaped, because the pid is no longer ours and
// must never be signalled by number again.
func (c *verifiedChild) waitTerminal(timeout time.Duration) (syscall.WaitStatus, error) {
	if c == nil {
		return 0, errVerifiedChildGone
	}
	if c.reaped {
		// A reaped child this process no longer owns has no status of ours: an
		// unavailable status must never read as a zero exit.
		if !c.haveStatus {
			return 0, errVerifiedChildGone
		}
		return c.status, errVerifiedChildGone
	}
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		var ws syscall.WaitStatus
		got, err := syscall.Wait4(c.pid, &ws, syscall.WNOHANG|syscall.WUNTRACED, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ECHILD) {
			c.reaped = true
			return 0, errVerifiedChildGone
		}
		if err != nil {
			return 0, err
		}
		if got != 0 {
			if waitStatusStopped(ws) {
				// Without WUNTRACED this cannot normally happen; a stop still is
				// not an exit, so keep waiting.
				continue
			}
			c.reaped, c.haveStatus, c.status = true, true, ws
			return ws, nil
		}
		if timeout >= 0 && !time.Now().Before(deadline) {
			return 0, context.DeadlineExceeded
		}
		time.Sleep(time.Millisecond)
	}
}

// killAndReap terminates exactly the child this gate created and waits for its
// terminal status. The child was suspended before any user code, so it cannot
// have descendants. An already-reaped child is never signalled again.
func (c *verifiedChild) killAndReap() {
	if c == nil || c.reaped {
		return
	}
	// The child is not reaped yet, so its pid cannot have been recycled: this
	// signal is addressed to exactly this child. ESRCH still falls through to
	// the terminal wait.
	_ = syscall.Kill(c.pid, syscall.SIGKILL)
	_, _ = c.waitTerminal(-1)
}

// processState reads the kernel process state for pid.
func processState(pid int) (int8, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return info.Proc.P_stat, nil
}

// processSuspended reports only the spawn-suspend state. The syscall may fail
// while a process is exiting; that is never evidence of suspension.
func processSuspended(pid int) bool {
	state, err := processState(pid)
	return err == nil && state == darwinSSTOP
}

// awaitSuspended confirms the spawn-suspend state within a bound. It fails
// closed: an exited, running or unreadable child is not a suspended child.
func awaitSuspended(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		state, err := processState(pid)
		if err == nil {
			switch state {
			case darwinSSTOP:
				return true
			case darwinSZOMB:
				return false
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// waitStatusStopped reads the BSD wait word directly. syscall.WaitStatus.Stopped
// deliberately excludes SIGSTOP stops, so the proof must not use it.
func waitStatusStopped(status syscall.WaitStatus) bool {
	return uint32(status)&0x7f == 0x7f
}

// runVerifiedTool executes the fixed built-in init/migrate entry against one
// verified private version copy. It never falls back to a pathname launch after
// the proof gate: any refusal is a visible failed tool result, and only a real
// zero exit records completion.
func (s *Server) runVerifiedTool(spec ToolSpec) error {
	if !verifiedExecSupported {
		return errVerifiedExecUnsupported
	}
	if !codeToken(spec.CandidateID) {
		return ErrProcessNotVerified
	}
	path, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, spec.CandidateID))
	if err != nil {
		return ErrProcessNotVerified
	}
	candidate, _, err := coreruntime.LoadExecutableCandidate(path)
	if err != nil || candidate.CandidateID != spec.CandidateID {
		return ErrProcessNotVerified
	}
	if spec.ConfigPath == "" || spec.StateDir == "" || !filepath.IsAbs(spec.ConfigPath) ||
		!filepath.IsAbs(spec.StateDir) || (spec.Kind != "init" && spec.Kind != "migrate") {
		return ErrProcessNotVerified
	}
	held, err := coreruntime.OpenHeldExecutable(candidate)
	if err != nil {
		return ErrProcessNotVerified
	}
	defer held.Close()
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer stdin.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer output.Close()
	argv := []string{path, "--config", spec.ConfigPath, "--state-dir", spec.StateDir, spec.Kind}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = stdin
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = coreProcessEnv(spec.Test, s.opts.Paths.Root)
	launch, err := startVerifiedExecutable(held, cmd)
	if launch.Child == nil {
		if err != nil {
			return err
		}
		return ErrProcessNotVerified
	}
	if err != nil {
		return err
	}
	if !launch.Started {
		// The child reached a terminal status during the gate's own resume
		// observation. A status this process no longer owns is never a zero exit.
		if !launch.Child.haveStatus {
			return errVerifiedChildGone
		}
		return toolStatusError(launch.Child.status)
	}
	status, waitErr := launch.Child.waitTerminal(verifiedToolTimeout)
	if waitErr == nil {
		return toolStatusError(status)
	}
	// Any wait failure leaves the outcome unknown; never leave a tool running.
	launch.Child.killAndReap()
	if errors.Is(waitErr, context.DeadlineExceeded) {
		return waitErr
	}
	if errors.Is(waitErr, errVerifiedChildGone) {
		return errVerifiedChildGone
	}
	return waitErr
}

// toolStatusError maps a terminal tool status to the effect's result. Only a
// normal zero exit is completion; a nonzero exit or a signal is a failure.
func toolStatusError(status syscall.WaitStatus) error {
	if status.Exited() && status.ExitStatus() == 0 {
		return nil
	}
	return errVerifiedToolFailed
}
