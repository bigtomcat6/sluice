//go:build darwin

package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/platform"
)

// spawnSuccessor starts the one fixed successor run entry while the
// predecessor still owns manager.lock. It re-derives the frozen successor from
// this process's own published copy, holds one verified descriptor, and starts
// it through the public POSIX_SPAWN_START_SUSPENDED attribute. Only a complete
// KERN_PROCARGS2 proof that the child mapped that exact descriptor, plus the
// observed release from the spawn suspension, is resumed as started.
func (s *Server) spawnSuccessor(binding HandoffBinding) (spawnOutcome, error) {
	if spawnSuccessorOverride != nil {
		return spawnSuccessorOverride(s, binding)
	}
	paths := s.opts.Paths
	args, err := SuccessorArgv(paths, binding, s.opts.Test)
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	// Bind the launch to this process's immutable version copy now: the
	// manifest digest and build must still be the ones the predecessor froze in
	// the accepted handoff, and the compiled layout gate keeps old-version
	// copies refused.
	verified, _, manifestSHA, err := VerifyManagerCandidate(paths, args[0])
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	if verified.Build != binding.SuccessorBuild || manifestSHA != binding.ManifestSHA256 {
		return spawnOutcomeNotCreated, ErrHandoffStartupRefused
	}
	heldExecutable, err := coreruntime.OpenHeldExecutable(verified)
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	defer heldExecutable.Close()

	launchEnv := append([]string(nil), os.Environ()...)
	admission, err := fixturecoord.AdmitFixedLaunch(context.Background(), "successor", args[0], args[1:], launchEnv, binding.OperationID.String(), uint64(binding.AcceptedRevision), 1)
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	if err := platform.EnsurePrivateDir(paths.LogsDir); err != nil {
		return spawnOutcomeNotCreated, err
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	held := &retainedHostStdio{stdin: stdin}
	transferred := false
	defer func() {
		if !transferred {
			held.close()
		}
	}()
	output, err := openChildOutput(filepath.Join(paths.LogsDir, managerSuccessorLogName))
	if err != nil {
		return spawnOutcomeNotCreated, err
	}
	held.output = output

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = stdin
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = launchEnv
	var fixtureAttempt *fixturecoord.Attempt
	if admission != nil {
		fixed, fixedErr := fixturecoord.BindFixedStdio(stdin, output, output)
		if fixedErr != nil {
			return spawnOutcomeNotCreated, fixedErr
		}
		fixtureAttempt, err = admission.Prepare(context.Background(), fixed)
		if err != nil {
			return spawnOutcomeNotCreated, err
		}
	}
	cmd.Env = fixtureAttempt.Environment(cmd.Env)
	attempt := s.testRuntimeObservation.begin("successor", args[0])
	launch, startErr := startVerifiedExecutable(heldExecutable, cmd)
	if launch.Child == nil {
		_ = attempt.finish(runtimeObservationChild{}, args[0])
		return spawnOutcomeNotCreated, startErr
	}
	if startErr != nil {
		_ = attempt.finish(runtimeObservationChild{}, args[0])
		return spawnOutcomeUnknown, startErr
	}
	if !launch.Started {
		// The gate observed the child become terminal before it could confirm
		// the resume and already collected that status. No live successor
		// exists, but this was not a proven not-created attempt, so the accepted
		// record stays recoverable.
		_ = attempt.finish(runtimeObservationChild{}, args[0])
		return spawnOutcomeUnknown, errSuccessorLaunchUncertain
	}
	var capture func(context.Context, *os.Process, string) error
	if fixtureAttempt != nil {
		capture = fixtureAttempt.Started
	}
	process, processErr := os.FindProcess(launch.Child.pid)
	if processErr != nil {
		return spawnOutcomeUnknown, processErr
	}
	transferred = true
	return s.finishSuccessorWithStdio(process, args[0], attempt, capture, held)
}
