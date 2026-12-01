//go:build unix

package supervisor

import (
	"context"
	"errors"
	"os"

	"sluice/internal/fixturecoord"
)

// errSuccessorLaunchUncertain reports a launch attempt whose outcome cannot be
// classified as "no process was created". It is never treated as a failed
// handoff: the accepted record stays recoverable for the exact successor.
var errSuccessorLaunchUncertain = errors.New("supervisor successor launch uncertain")

// One post-successful-Start owner, also used by pure mixed-observer regression
// seams. The caller retains the actual child; numeric tokens grant no authority.
func (s *Server) finishSuccessorCreated(child *os.Process, path string, attempt *testRuntimeObservationAttempt, capture func(context.Context, *os.Process, string) error) (outcome spawnOutcome, returnedErr error) {
	return s.finishSuccessorWithStdio(child, path, attempt, capture, nil)
}
func (s *Server) finishSuccessorWithStdio(child *os.Process, path string, attempt *testRuntimeObservationAttempt, capture func(context.Context, *os.Process, string) error, held *retainedHostStdio) (outcome spawnOutcome, returnedErr error) {
	outcome = spawnOutcomeStarted
	retained := capture != nil || attempt != nil
	if retained {
		s.fixtureSuccessorMu.Lock()
		s.fixtureSuccessors = append(s.fixtureSuccessors, child)
		if held != nil {
			s.fixtureSuccessorStdio = append(s.fixtureSuccessorStdio, held)
		}
		s.fixtureSuccessorMu.Unlock()
	}
	finished := false
	defer func() {
		if !finished {
			finished = true
			if err := attempt.finish(runtimeObservationChild{pid: child.Pid, handle: child}, path); err != nil && returnedErr == nil {
				returnedErr = err
			}
		}
	}()
	if capture != nil {
		if err := capture(context.Background(), child, path); err != nil {
			return spawnOutcomeStarted, &fixturecoord.StartedUntracked{Cause: err}
		}
	}
	finished = true
	if err := attempt.finish(runtimeObservationChild{pid: child.Pid, handle: child}, path); err != nil {
		return spawnOutcomeStarted, err
	}
	// Parent descriptor assessment completes only after ACK and observation.
	held.close()
	// Release is reached only after fixture ACK and independent observation.
	_ = child.Release()
	if retained {
		s.fixtureSuccessorMu.Lock()
		for i, value := range s.fixtureSuccessors {
			if value == child {
				s.fixtureSuccessors = append(s.fixtureSuccessors[:i], s.fixtureSuccessors[i+1:]...)
				break
			}
		}
		for i, value := range s.fixtureSuccessorStdio {
			if value == held {
				s.fixtureSuccessorStdio = append(s.fixtureSuccessorStdio[:i], s.fixtureSuccessorStdio[i+1:]...)
				break
			}
		}
		s.fixtureSuccessorMu.Unlock()
	}
	s.logCode("manager_successor_started")
	return spawnOutcomeStarted, nil
}
