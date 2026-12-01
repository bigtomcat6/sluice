package supervisor

import (
	"errors"

	"sluice/internal/lifecycle"
)

// startupDecision is the private result of the final locked startup guard. Mode
// is one of ordinary/claimed/exit. ClaimID is set only when this process just
// persisted its own claim under the actual manager lock and therefore owes a
// completeHandoff before any service or background write.
type startupDecision struct {
	Mode    string
	ClaimID *lifecycle.OperationID
}

const (
	startupModeOrdinary = "ordinary"
	startupModeClaimed  = "claimed"
	startupModeExit     = "exit"

	// startupModeAbandonCustom is an ordinary start that must first terminalize
	// a register-custom accepted by a previous process. It is only reached by
	// the holder of the actual manager lock, which proves that in-process writer
	// no longer exists.
	startupModeAbandonCustom = "ordinary_abandon_custom"
	// startupModeAbandonHandoff is the dedicated same-ID abandoned commit for a
	// claim left by another holder. This instance proved it lost write authority
	// by taking the lock; it never continues that claim and then exits.
	startupModeAbandonHandoff = "handoff_abandoned"
)

// ErrHandoffStartupRefused reports a start the final locked guard refused. It
// always means no service, no background writer and no Core effect beyond a
// dedicated same-ID terminal commit.
var ErrHandoffStartupRefused = errors.New("supervisor handoff startup refused")

// classifyStartup decides what the locked owner may do with one journal
// snapshot. It performs no I/O, so the rules are reviewable in one place and
// prepareStartup applies them to the snapshot it just loaded.
//
// Order matters: v1 pending handoff is an explicit exception that must be
// recognized before any generic recovery, and an existing v2 handoff always
// wins over a caller's ordinary or different-build intent.
func classifyStartup(journal Journal, binding *HandoffBinding, build lifecycle.Build, manifestSHA string) string {
	execution := journal.Execution
	if execution != nil && execution.Kind == lifecycle.MethodHandoffManager && execution.Coordination == nil {
		// Never auto-complete, clear or migrate a v1 handoff, even when this
		// build is the recorded successor.
		return startupModeExit
	}
	if execution != nil && execution.Coordination != nil {
		switch execution.Kind {
		case lifecycle.MethodRegisterCustom:
			// A v2 handoff execution is the only record a binding may claim.
			// A custom registration is finished by the new lock owner as
			// abandoned, never by a bound start.
			if binding != nil {
				return startupModeExit
			}
			return startupModeAbandonCustom
		case lifecycle.MethodHandoffManagerV2:
			if !handoffBindingMatches(journal, binding, build, manifestSHA) {
				return startupModeExit
			}
			switch execution.Coordination.Phase {
			case lifecycle.CoordinationStateAccepted:
				return startupModeClaimed
			case lifecycle.CoordinationStateClaimed:
				// A recorded claim belongs to another holder; this instance
				// only performs the dedicated abandoned commit and exits.
				return startupModeAbandonHandoff
			default:
				return startupModeExit
			}
		default:
			return startupModeExit
		}
	}
	if binding != nil {
		// A binding without a live handoff record is a late binding for a
		// completed, failed or evicted operation. It never degrades into an
		// ordinary start.
		return startupModeExit
	}
	return startupModeOrdinary
}

// handoffBindingMatches compares the caller's frozen binding with the durable
// record and this process's own verified build/manifest identity.
func handoffBindingMatches(journal Journal, binding *HandoffBinding, build lifecycle.Build, manifestSHA string) bool {
	execution := journal.Execution
	if binding == nil || execution == nil || execution.Coordination == nil ||
		execution.Kind != lifecycle.MethodHandoffManagerV2 {
		return false
	}
	stored, ok := execution.Coordination.Binding.(*lifecycle.HandoffOperationBinding)
	if !ok || stored == nil || stored.Validate(lifecycle.MethodHandoffManagerV2) != nil {
		return false
	}
	if binding.OperationID != execution.OperationID || binding.RequestDigest != execution.RequestDigest {
		return false
	}
	// The frozen accepted revision is part of the binding identity: a start
	// built from a different arbitration round is not the same successor work.
	if binding.AcceptedRevision != execution.Coordination.AcceptedRevision {
		return false
	}
	if binding.SuccessorBuild != stored.SuccessorBuild || binding.ManifestSHA256 != stored.ManifestSHA256 {
		return false
	}
	if stored.CandidateID != stored.SuccessorBuild.BuildID {
		return false
	}
	// The running copy must be the exact successor the record froze. A custom
	// or unverified copy never becomes the successor by matching text.
	return binding.SuccessorBuild == build && binding.ManifestSHA256 == manifestSHA
}

// prepareStartup is the single final guard between taking the real manager lock
// and opening any service or background writer. It is passive on refusal: it
// never repairs, clears or completes a record it cannot prove, and it never
// opens a listener.
//
// The caller must already hold the actual manager lock. Production invokes it
// only from Run after AcquireManagerLockUntil succeeded; package tests may call
// it directly as explicit unit authority, which is not process-level proof.
func (s *Server) prepareStartup(binding *HandoffBinding) (startupDecision, error) {
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	if s.startupDone {
		// A second startup pass in one process would be a second authority
		// decision; refuse instead of re-claiming or re-migrating.
		return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
	}
	s.startupDone = true

	journal := s.currentJournal()
	if journal.Execution != nil && journal.Execution.Kind == lifecycle.MethodHandoffManagerV2 &&
		journal.Execution.Coordination != nil &&
		!handoffBindingMatches(journal, binding, s.opts.Build, s.opts.ManifestSHA256) {
		// A handoff exists but this start cannot prove it is the exact frozen
		// successor for the original operation round. Nothing is written; the
		// caller must obtain a fresh Go selection.
		s.logCode("handoff_binding_mismatch")
		return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
	}
	mode := classifyStartup(journal, binding, s.opts.Build, s.opts.ManifestSHA256)
	// A refusal that writes nothing (a preserved v1 handoff, a late binding, a
	// mismatched binding) needs no lock. Every decision that would write —
	// claim, abandon, generic recovery or migration — requires the actual
	// manager lock in this process and is otherwise refused without changing
	// the record.
	writeRequired := mode == startupModeClaimed || mode == startupModeAbandonCustom ||
		mode == startupModeAbandonHandoff
	if writeRequired && !s.lockHeld() {
		return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
	}
	switch mode {
	case startupModeExit:
		return startupDecision{Mode: startupModeExit}, nil
	case startupModeAbandonCustom:
		execution := journal.Execution
		if execution == nil || execution.Coordination == nil {
			return startupDecision{Mode: startupModeExit}, nil
		}
		if _, _, err := s.commitLocked(AbandonCoordinationEvent{
			ExpectedRevision: journal.Revision,
			OperationID:      execution.OperationID,
			RequestDigest:    execution.RequestDigest,
			Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
		}); err != nil {
			return startupDecision{Mode: startupModeExit}, err
		}
		s.releaseReservation(execution.OperationID)
		s.logCode("custom_registration_abandoned")
		journal = s.currentJournal()
	case startupModeAbandonHandoff:
		execution := journal.Execution
		if execution == nil || execution.Coordination == nil {
			return startupDecision{Mode: startupModeExit}, nil
		}
		if _, _, err := s.commitLocked(AbandonCoordinationEvent{
			ExpectedRevision: journal.Revision,
			OperationID:      execution.OperationID,
			RequestDigest:    execution.RequestDigest,
			Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
		}); err != nil {
			return startupDecision{Mode: startupModeExit}, err
		}
		s.releaseReservation(execution.OperationID)
		s.logCode("handoff_claimed_abandoned")
		return startupDecision{Mode: startupModeExit}, nil
	case startupModeClaimed:
		claimID, err := s.claimHandoff(journal, binding)
		if err != nil {
			return startupDecision{Mode: startupModeExit}, err
		}
		return startupDecision{Mode: startupModeClaimed, ClaimID: claimID}, nil
	}

	// Authorized ordinary recovery keeps the original order and semantics: a
	// manual-stop record is recovered first (which can itself abort a pending
	// restart execution), then any remaining non-unknown reservation is
	// terminalized conservatively. An unknown outcome stays fenced and is never
	// replayed. A pending handoff or custom record never reaches this branch.
	if journal.ManualStop != nil && !s.lockHeld() {
		return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
	}
	if journal.ManualStop != nil {
		next, _, err := Reduce(journal, RecoverManagerEvent{ExpectedRevision: journal.Revision})
		if err != nil {
			return startupDecision{Mode: startupModeExit}, err
		}
		if next.Revision != journal.Revision {
			if err := s.store.Save(journal.Revision, next); err != nil {
				return startupDecision{Mode: startupModeExit}, err
			}
			s.mu.Lock()
			s.journal = next
			s.mu.Unlock()
			journal = next
		}
	}
	execution := journal.Execution
	if execution != nil {
		if execution.Coordination != nil {
			return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
		}
		if !execution.Unknown {
			if !s.lockHeld() {
				return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
			}
			if _, _, err := s.commitLocked(AbortExecutionEvent{
				ExpectedRevision: journal.Revision,
				OperationID:      execution.OperationID,
				ResultCode:       ResultManagerRestartUnknown,
			}); err != nil {
				return startupDecision{Mode: startupModeExit}, err
			}
			journal = s.currentJournal()
		}
	}

	// A quiescent, valid v1 journal may move to v2 only while this holder has
	// closed admission and no execution/stop/job/accepted writer exists. It
	// happens through the reviewed CAS migration, never a plain Save.
	if journal.Version == JournalVersion && s.declaresSuccessorCapabilities() && CanMigrateV2(journal) {
		if !s.lockHeld() {
			return startupDecision{Mode: startupModeExit}, ErrHandoffStartupRefused
		}
		next, err := s.store.MigrateV2(journal.Revision)
		if err != nil {
			return startupDecision{Mode: startupModeExit}, err
		}
		s.mu.Lock()
		s.journal = next
		s.mu.Unlock()
		s.logCode("journal_migrated_v2")
	}
	return startupDecision{Mode: startupModeOrdinary}, nil
}

// claimHandoff persists this process's own claim ID under the actual lock. The
// returned authority is memory-only; the durable claim ID restored from disk is
// never proof that the reader owns the handoff.
func (s *Server) claimHandoff(journal Journal, binding *HandoffBinding) (*lifecycle.OperationID, error) {
	if !s.lockHeld() {
		return nil, ErrHandoffStartupRefused
	}
	execution := journal.Execution
	if execution == nil || execution.Coordination == nil {
		return nil, ErrHandoffStartupRefused
	}
	stored, ok := execution.Coordination.Binding.(*lifecycle.HandoffOperationBinding)
	if !ok || stored == nil {
		return nil, ErrHandoffStartupRefused
	}
	claimID, err := lifecycle.NewOperationID()
	if err != nil {
		return nil, ErrHandoffStartupRefused
	}
	if claimID == execution.OperationID {
		return nil, ErrHandoffStartupRefused
	}
	if binding == nil || !handoffBindingMatches(journal, binding, s.opts.Build, s.opts.ManifestSHA256) {
		return nil, ErrHandoffStartupRefused
	}
	if _, _, err := s.commitLocked(ClaimHandoffEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		Binding:          cloneCoordinationBinding(stored),
		ClaimID:          claimID,
	}); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.liveClaim = &claimID
	s.mu.Unlock()
	return &claimID, nil
}

// completeHandoff persists the original operation's terminal receipt and result
// in one atomic journal commit. It requires the live claim this process created
// in prepareStartup and an unchanged durable claimed record.
func (s *Server) completeHandoff(claimID lifecycle.OperationID) error {
	if _, err := lifecycle.ParseOperationID(claimID.String()); err != nil {
		return ErrHandoffStartupRefused
	}
	s.mu.RLock()
	live := s.liveClaim
	s.mu.RUnlock()
	if live == nil || *live != claimID {
		return ErrHandoffStartupRefused
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	execution := journal.Execution
	if execution == nil || execution.Kind != lifecycle.MethodHandoffManagerV2 ||
		execution.Coordination == nil ||
		execution.Coordination.Phase != lifecycle.CoordinationStateClaimed ||
		execution.Coordination.ClaimID == nil || *execution.Coordination.ClaimID != claimID {
		return ErrHandoffStartupRefused
	}
	claim := claimID
	if _, _, err := s.commitLocked(FinishCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
		ClaimID:          &claim,
		State:            lifecycle.CoordinationStateCompleted,
		ResultCode:       lifecycle.CoordinationResultHandoffCompleted,
	}); err != nil {
		return err
	}
	s.releaseReservation(execution.OperationID)
	s.mu.Lock()
	s.liveClaim = nil
	s.mu.Unlock()
	s.logCode("manager_handoff_completed")
	return nil
}

// failClaimedHandoff records one determined endpoint failure for the current live
// claim under this process's authority. A failed terminal publication keeps the
// claim and changes nothing, per the fail-closed rule.
func (s *Server) failClaimedHandoff(claimID lifecycle.OperationID, resultCode string) {
	s.mu.RLock()
	live := s.liveClaim
	s.mu.RUnlock()
	if live == nil || *live != claimID {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	execution := journal.Execution
	if execution == nil || execution.Kind != lifecycle.MethodHandoffManagerV2 ||
		execution.Coordination == nil ||
		execution.Coordination.Phase != lifecycle.CoordinationStateClaimed ||
		execution.Coordination.ClaimID == nil || *execution.Coordination.ClaimID != claimID {
		return
	}
	claim := claimID
	if _, _, err := s.commitLocked(FinishCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
		ClaimID:          &claim,
		State:            lifecycle.CoordinationStateFailed,
		ResultCode:       resultCode,
	}); err != nil {
		s.logCode("handoff_endpoint_finish_failed")
		return
	}
	s.releaseReservation(execution.OperationID)
	s.mu.Lock()
	s.liveClaim = nil
	s.mu.Unlock()
	s.logCode("handoff_endpoint_failed")
}

// startBackground starts only the post-gate background writers. It is called by
// the actual locked Run after prepareStartup (and, for a claim, completeHandoff)
// succeeded.
func (s *Server) startBackground() {
	s.startEngine()
	s.startReconciler()
}

// startReconciler starts only the observation reconciler. Tests that need the
// previous eager NewServer behavior opt in explicitly.
func (s *Server) startReconciler() {
	s.startWorker(func() { s.reconcileLoop() })
}

// markManagerLockHeld records the actual manager lock. Production calls it only
// from Run after the independent acquisition succeeded; the package test harness
// may call it as explicit test authority, which is not process-level proof.
func (s *Server) markManagerLockHeld() {
	s.mu.Lock()
	s.managerLockHeld = true
	s.mu.Unlock()
}

func (s *Server) lockHeld() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.managerLockHeld
}

func (s *Server) declaresSuccessorCapabilities() bool {
	for _, capability := range managerSuccessorCapabilities() {
		if !hasCapability(s.opts.Capabilities, capability) {
			return false
		}
	}
	return true
}
