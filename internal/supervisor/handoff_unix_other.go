//go:build unix && !darwin

package supervisor

// The runtime is Darwin-only; other Unix platforms keep the explicit refusal
// before any launch attempt, including recovery of an older accepted handoff.
func (s *Server) spawnSuccessor(binding HandoffBinding) (spawnOutcome, error) {
	if spawnSuccessorOverride != nil {
		return spawnSuccessorOverride(s, binding)
	}
	s.logCode("manager_successor_descriptor_exec_unsupported")
	return spawnOutcomeNotCreated, ErrHandoffSpawnFailed
}
