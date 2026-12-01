//go:build windows

package supervisor

import "errors"

var errSuccessorUnsupported = errors.New("supervisor successor launch unsupported")

// spawnSuccessor is an explicit unsupported stub: Windows has no independent
// Core lifecycle and must not present a named-pipe or PID signal as equivalent.
func (s *Server) spawnSuccessor(HandoffBinding) (spawnOutcome, error) {
	return spawnOutcomeNotCreated, errSuccessorUnsupported
}
