//go:build darwin

package supervisor

import (
	"errors"
	"os"
	"testing"

	"sluice/internal/lifecycle"
)

func TestCoordReducerAtomicResult(t *testing.T) {
	t.Run("accepted result and terminal commit are one revision with no effects", func(t *testing.T) {
		current := testV2Journal()
		accepted, effects := mustReduce(t, current, testAcceptCustomEvent(t, current, opA))
		requireEffectKinds(t, effects)
		if accepted.Execution == nil || accepted.Execution.Coordination == nil ||
			accepted.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted ||
			accepted.Execution.Coordination.AcceptedRevision != accepted.Revision {
			t.Fatalf("accepted execution = %#v", accepted.Execution)
		}
		if len(accepted.RecentCommands) != 1 ||
			accepted.RecentCommands[0].AcceptedRevision != accepted.Revision ||
			accepted.RecentCommands[0].State != lifecycle.CommandStateAccepted {
			t.Fatalf("accepted receipt = %#v", accepted.RecentCommands)
		}
		accepted.Candidate = testCandidateRecord()
		projected, err := CoordinationResultFor(accepted, opA)
		if err != nil {
			t.Fatal(err)
		}
		if projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateAccepted ||
			projected.Record.CompletedRevision != nil || projected.Record.Candidate != nil {
			t.Fatalf("accepted projection = %#v", projected.Record)
		}

		completed, effects := mustReduce(t, accepted, testCustomFinishEvent(accepted, opA))
		requireEffectKinds(t, effects)
		if completed.Execution != nil {
			t.Fatal("terminal commit did not clear the execution reservation")
		}
		result, ok := completed.CoordinationResults[opA]
		if !ok {
			t.Fatal("terminal result missing")
		}
		if result.CompletedRevision == nil || *result.CompletedRevision != completed.Revision || completed.Execution != nil {
			t.Fatal("split completion")
		}
		if len(completed.RecentCommands) != 1 ||
			completed.RecentCommands[0].State != lifecycle.CommandCompleted ||
			completed.RecentCommands[0].ResultCode != lifecycle.CoordinationResultCustomRegistered {
			t.Fatalf("terminal receipt = %#v", completed.RecentCommands)
		}
		projected, err = CoordinationResultFor(completed, opA)
		if err != nil || projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateCompleted ||
			projected.Record.CompletedRevision == nil || *projected.Record.CompletedRevision != completed.Revision ||
			projected.Record.Candidate == nil {
			t.Fatalf("completed projection = %#v, %v", projected.Record, err)
		}
	})

	t.Run("durable publication failure keeps accepted and retry commits once", func(t *testing.T) {
		store, _ := newCoordinationStore(t)
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptCustomEvent(t, current, opA))
		if err := store.Save(0, accepted); err != nil {
			t.Fatal(err)
		}
		next, effects, err := Reduce(accepted, testCustomFinishEvent(accepted, opA))
		if err != nil {
			t.Fatal(err)
		}
		requireEffectKinds(t, effects)
		restoreJournalSeams(t)
		productionWrite := journalWrite
		journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
		if err := store.Save(accepted.Revision, next); err == nil {
			t.Fatal("terminal save unexpectedly succeeded")
		}
		journalWrite = productionWrite
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		projected, err := CoordinationResultFor(loaded, opA)
		if err != nil || projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateAccepted {
			t.Fatalf("failed terminal write changed state: %#v, %v", projected.Record, err)
		}
		if err := store.Save(accepted.Revision, next); err != nil {
			t.Fatal(err)
		}
		loaded, err = store.Load()
		if err != nil {
			t.Fatal(err)
		}
		projected, err = CoordinationResultFor(loaded, opA)
		if err != nil || projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateCompleted ||
			projected.Record.CompletedRevision == nil || *projected.Record.CompletedRevision != loaded.Revision {
			t.Fatalf("retry projection = %#v, %v", projected.Record, err)
		}
	})

	t.Run("terminal validation uses the closed task-one vocabulary", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptCustomEvent(t, current, opA))
		bad := testCustomFinishEvent(accepted, opA)
		bad.State = lifecycle.CoordinationStateFailed
		bad.ResultCode = "core_force_sent"
		bad.Candidate = nil
		requireError(t, accepted, bad, ErrEventInvalid)
		failed := bad
		failed.ResultCode = lifecycle.CoordinationResultCustomRegistrationCancel
		next, effects := mustReduce(t, accepted, failed)
		requireEffectKinds(t, effects)
		if next.Execution != nil || next.CoordinationResults[opA].ResultCode != lifecycle.CoordinationResultCustomRegistrationCancel {
			t.Fatalf("failed terminal result = %#v", next.CoordinationResults)
		}
	})

	t.Run("invalid receipt, method and binding are rejected without effects", func(t *testing.T) {
		current := testV2Journal()
		badReceipt := testAcceptCustomEvent(t, current, opA)
		badReceipt.Receipt.State = lifecycle.CommandCompleted
		requireError(t, current, badReceipt, ErrEventInvalid)
		wrongMethod := testAcceptCustomEvent(t, current, opA)
		wrongMethod.Binding = testHandoffBinding()
		requireError(t, current, wrongMethod, ErrEventInvalid)
		wrongSnapshot := testAcceptCustomEvent(t, current, opA)
		wrongSnapshot.Binding = testCustomBinding(opB)
		requireError(t, current, wrongSnapshot, ErrEventInvalid)
	})

	t.Run("revision overflow rejects without effects or state", func(t *testing.T) {
		current := testV2Journal()
		current.Revision = lifecycle.Revision(^uint64(0))
		event := testAcceptCustomEvent(t, current, opA)
		requireError(t, current, event, ErrRevisionOverflow)
		if current.Execution != nil || len(current.RecentCommands) != 0 {
			t.Fatal("overflow changed coordination state")
		}
	})

	t.Run("cloneJournal deep-copies results, candidates, bindings and claim pointers", func(t *testing.T) {
		accepted := coordinationAcceptedJournal(t)
		completed, _ := mustReduce(t, accepted, testCustomFinishEvent(accepted, opA))
		cloned := cloneJournal(completed)
		clonedResult := cloned.CoordinationResults[opA]
		clonedBinding := clonedResult.Binding.(*lifecycle.CustomOperationBinding)
		clonedBinding.SnapshotSHA256 = digestFor("mutated")
		clonedResult.Candidate.Formats.ConfigTOML = "mutated"
		cloned.CoordinationResults[opA] = clonedResult
		cloned.CoordinationResults[opB] = clonedResult
		if completed.CoordinationResults[opA].Binding.(*lifecycle.CustomOperationBinding).SnapshotSHA256 ==
			digestFor("mutated") || completed.CoordinationResults[opA].Candidate.Formats.ConfigTOML == "mutated" {
			t.Fatal("terminal result clone aliases the original")
		}
		if _, ok := completed.CoordinationResults[opB]; ok {
			t.Fatal("result map clone aliases the original map")
		}

		handoff := testV2Journal()
		handoffAccepted, _ := mustReduce(t, handoff, testAcceptHandoffEvent(t, handoff, opB))
		handoffClaimed, _ := mustReduce(t, handoffAccepted, testClaimHandoffEvent(handoffAccepted, opB, opC))
		claimClone := cloneJournal(handoffClaimed)
		*claimClone.Execution.Coordination.ClaimID = opD
		*claimClone.Execution.Coordination.ClaimRevision = 99
		if *handoffClaimed.Execution.Coordination.ClaimID != opC ||
			*handoffClaimed.Execution.Coordination.ClaimRevision != handoffClaimed.Revision {
			t.Fatal("claim clone aliases a mutable pointer")
		}
	})

	t.Run("v1 cannot accept a v2 coordination execution without migration", func(t *testing.T) {
		current := testEmptyJournal()
		requireError(t, current, testAcceptCustomEvent(t, current, opA), ErrEventInvalid)
	})
}

func TestCoordReducerClaimOnce(t *testing.T) {
	t.Run("claim records exactly one instance and completion requires it", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		claimID := opC
		claimed, effects := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, claimID))
		requireEffectKinds(t, effects)
		coordination := claimed.Execution.Coordination
		if coordination.Phase != lifecycle.CoordinationStateClaimed ||
			coordination.ClaimID == nil || *coordination.ClaimID != claimID ||
			coordination.ClaimRevision == nil || *coordination.ClaimRevision != claimed.Revision {
			t.Fatalf("claim = %#v", coordination)
		}
		if receipt := claimed.RecentCommands[0]; receipt.State != lifecycle.CommandStateAccepted {
			t.Fatalf("claimed old receipt projection changed: %#v", receipt)
		}
		projected, err := CoordinationResultFor(claimed, opB)
		if err != nil || projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateClaimed {
			t.Fatalf("claimed projection = %#v, %v", projected.Record, err)
		}

		repeat := testClaimHandoffEvent(accepted, opB, claimID)
		repeat.ExpectedRevision = accepted.Revision
		again, effects, err := Reduce(claimed, repeat)
		if err != nil {
			t.Fatalf("identical claim replay: %v", err)
		}
		requireEffectKinds(t, effects)
		if again.Revision != claimed.Revision {
			t.Fatal("identical claim replay advanced revision")
		}
		different := testClaimHandoffEvent(claimed, opB, opD)
		requireError(t, claimed, different, ErrReceiptConflict)

		noClaim := testHandoffFinishEvent(claimed, opB, claimID)
		noClaim.ClaimID = nil
		requireError(t, claimed, noClaim, ErrStaleEvent)
		wrongClaim := testHandoffFinishEvent(claimed, opB, opD)
		requireError(t, claimed, wrongClaim, ErrStaleEvent)
		completed, effects := mustReduce(t, claimed, testHandoffFinishEvent(claimed, opB, claimID))
		requireEffectKinds(t, effects)
		if completed.Execution != nil || completed.CoordinationResults[opB].State != lifecycle.CoordinationStateCompleted {
			t.Fatalf("completed handoff = %#v", completed)
		}
	})

	t.Run("stored claim is preserved on load and never auto-completed", func(t *testing.T) {
		store, _ := newCoordinationStore(t)
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		if err := store.Save(0, accepted); err != nil {
			t.Fatal(err)
		}
		claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
		if err := store.Save(accepted.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		reopened, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if reopened.Execution == nil || reopened.Execution.Coordination == nil ||
			reopened.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed {
			t.Fatalf("loaded claim = %#v", reopened.Execution)
		}
		projected, err := CoordinationResultFor(reopened, opB)
		if err != nil || projected.Record == nil || projected.Record.State != lifecycle.CoordinationStateClaimed {
			t.Fatalf("loaded projection = %#v, %v", projected.Record, err)
		}
		completed, _ := mustReduce(t, reopened, testHandoffFinishEvent(reopened, opB, opC))
		if completed.CoordinationResults[opB].State != lifecycle.CoordinationStateCompleted {
			t.Fatal("matching durable claim did not permit completion")
		}
	})

	t.Run("same operation and binding cannot be accepted twice", func(t *testing.T) {
		current := testV2Journal()
		event := testAcceptHandoffEvent(t, current, opB)
		accepted, _ := mustReduce(t, current, event)
		repeat := event
		repeat.ExpectedRevision = current.Revision
		again, effects, err := Reduce(accepted, repeat)
		if err != nil {
			t.Fatalf("identical accept replay: %v", err)
		}
		requireEffectKinds(t, effects)
		if again.Revision != accepted.Revision {
			t.Fatal("identical accept replay advanced revision")
		}
		changed := event
		changed.ExpectedRevision = current.Revision + 1
		requireError(t, accepted, changed, ErrReceiptConflict)
		changed = event
		changed.Receipt.RequestDigest = digestFor("other")
		requireError(t, accepted, changed, ErrReceiptConflict)
	})
}
