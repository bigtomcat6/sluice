package supervisor

import (
	"fmt"
	"testing"

	"sluice/internal/lifecycle"
)

func testCoordinationID(n int) lifecycle.OperationID {
	return lifecycle.OperationID(fmt.Sprintf("%032x", n))
}

func testV2Journal() Journal {
	journal := testEmptyJournal()
	journal.Version = JournalVersionV2
	journal.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
	return journal
}

func testCustomBinding(id lifecycle.OperationID) *lifecycle.CustomOperationBinding {
	return &lifecycle.CustomOperationBinding{
		Kind:             "custom",
		SnapshotRef:      id,
		SnapshotSHA256:   digestFor("snapshot-" + id.String()),
		SettingsRevision: 7,
	}
}

func testHandoffBinding() *lifecycle.HandoffOperationBinding {
	return &lifecycle.HandoffOperationBinding{
		Kind:           "handoff",
		CandidateID:    testBuild(2).BuildID,
		SuccessorBuild: testBuild(2),
		ManifestSHA256: digestFor("manifest"),
	}
}

func testRegisteredCandidate() *lifecycle.RegisteredCandidateResult {
	build := testBuild(3)
	return &lifecycle.RegisteredCandidateResult{
		CandidateID:  build.BuildID,
		Build:        build,
		Formats:      testTarget('b').Formats,
		AutoEligible: false,
	}
}

func testCandidateRecord() *CandidateRecord {
	target := testTarget('b')
	return &CandidateRecord{
		CandidateID:   target.CandidateID,
		Path:          target.Path,
		ManifestPath:  target.ManifestPath,
		Build:         target.Build,
		Formats:       target.Formats,
		SourceBuildID: target.SourceBuildID,
		Source:        target.Source,
		AutoEligible:  target.AutoEligible,
	}
}

func testAcceptCustomEvent(t *testing.T, journal Journal, id lifecycle.OperationID) AcceptCoordinationEvent {
	t.Helper()
	return AcceptCoordinationEvent{
		ExpectedRevision: journal.Revision,
		Receipt:          acceptedReceipt(id, "custom-"+id.String()),
		Method:           lifecycle.MethodRegisterCustom,
		Binding:          testCustomBinding(id),
	}
}

func testAcceptHandoffEvent(t *testing.T, journal Journal, id lifecycle.OperationID) AcceptCoordinationEvent {
	t.Helper()
	return AcceptCoordinationEvent{
		ExpectedRevision: journal.Revision,
		Receipt:          acceptedReceipt(id, "handoff-"+id.String()),
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding:          testHandoffBinding(),
	}
}

func testCustomFinishEvent(journal Journal, id lifecycle.OperationID) FinishCoordinationEvent {
	return FinishCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      id,
		RequestDigest:    digestFor("custom-" + id.String()),
		Binding:          testCustomBinding(id),
		State:            lifecycle.CoordinationStateCompleted,
		ResultCode:       lifecycle.CoordinationResultCustomRegistered,
		Candidate:        testRegisteredCandidate(),
	}
}

func testHandoffFinishEvent(journal Journal, id lifecycle.OperationID, claimID lifecycle.OperationID) FinishCoordinationEvent {
	return FinishCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      id,
		RequestDigest:    digestFor("handoff-" + id.String()),
		Binding:          testHandoffBinding(),
		ClaimID:          operationIDPointer(claimID),
		State:            lifecycle.CoordinationStateCompleted,
		ResultCode:       lifecycle.CoordinationResultHandoffCompleted,
	}
}

func testClaimHandoffEvent(journal Journal, id, claimID lifecycle.OperationID) ClaimHandoffEvent {
	return ClaimHandoffEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      id,
		RequestDigest:    digestFor("handoff-" + id.String()),
		Binding:          testHandoffBinding(),
		ClaimID:          claimID,
	}
}

func testAbandonEvent(journal Journal, id lifecycle.OperationID, binding lifecycle.CoordinationBinding) AbandonCoordinationEvent {
	return AbandonCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      id,
		RequestDigest:    digestFor("handoff-" + id.String()),
		Binding:          binding,
	}
}

func TestCoordReducerAbandon(t *testing.T) {
	t.Run("accepted handoff is never abandoned by a fresh lock", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		requireError(t, accepted, testAbandonEvent(accepted, opB, testHandoffBinding()), ErrStaleEvent)
	})

	t.Run("claimed handoff and accepted custom abandon atomically", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
		abandoned, effects := mustReduce(t, claimed, testAbandonEvent(claimed, opB, testHandoffBinding()))
		requireEffectKinds(t, effects)
		if abandoned.Execution != nil {
			t.Fatal("handoff abandon kept the reservation")
		}
		result := abandoned.CoordinationResults[opB]
		if result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned ||
			result.CompletedRevision == nil || *result.CompletedRevision != abandoned.Revision {
			t.Fatalf("abandoned result = %#v", result)
		}

		custom := testV2Journal()
		customAccepted, _ := mustReduce(t, custom, testAcceptCustomEvent(t, custom, opA))
		customAbandon := AbandonCoordinationEvent{
			ExpectedRevision: customAccepted.Revision,
			OperationID:      opA,
			RequestDigest:    digestFor("custom-" + opA.String()),
			Binding:          testCustomBinding(opA),
		}
		customFailed, effects := mustReduce(t, customAccepted, customAbandon)
		requireEffectKinds(t, effects)
		if customFailed.CoordinationResults[opA].ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon {
			t.Fatalf("custom abandon = %#v", customFailed.CoordinationResults)
		}
	})

	t.Run("wrong binding or digest cannot abandon and terminal replay is neutral", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
		wrongBinding := *testHandoffBinding()
		wrongBinding.ManifestSHA256 = digestFor("other-manifest")
		requireError(t, claimed, testAbandonEvent(claimed, opB, &wrongBinding), ErrTargetChanged)
		wrongDigest := testAbandonEvent(claimed, opB, testHandoffBinding())
		wrongDigest.RequestDigest = digestFor("other")
		requireError(t, claimed, wrongDigest, ErrStaleEvent)

		event := testAbandonEvent(claimed, opB, testHandoffBinding())
		abandoned, _ := mustReduce(t, claimed, event)
		again, effects, err := Reduce(abandoned, event)
		if err != nil {
			t.Fatalf("identical abandon replay: %v", err)
		}
		requireEffectKinds(t, effects)
		if again.Revision != abandoned.Revision {
			t.Fatal("identical abandon replay advanced revision")
		}
		changed := event
		changed.RequestDigest = digestFor("other")
		requireError(t, abandoned, changed, ErrReceiptConflict)
	})

	t.Run("finish cannot bypass the abandon transition", func(t *testing.T) {
		current := testV2Journal()
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
		event := testHandoffFinishEvent(claimed, opB, opC)
		event.State = lifecycle.CoordinationStateFailed
		event.ResultCode = lifecycle.CoordinationResultHandoffAbandoned
		requireError(t, claimed, event, ErrEventInvalid)
	})
}

func TestCoordReducerRetention(t *testing.T) {
	t.Run("the thirty-third terminal result evicts its receipt and result together", func(t *testing.T) {
		current := testV2Journal()
		firstID := testCoordinationID(0x100)
		var previous Journal
		for i := 0; i < maxRecentCommandReceipts+1; i++ {
			id := testCoordinationID(0x100 + i)
			accepted, _ := mustReduce(t, current, testAcceptCustomEvent(t, current, id))
			completed, _ := mustReduce(t, accepted, testCustomFinishEvent(accepted, id))
			if len(completed.RecentCommands) > maxRecentCommandReceipts ||
				len(completed.CoordinationResults) > maxRecentCommandReceipts {
				t.Fatalf("retention exceeded bounds: receipts=%d results=%d",
					len(completed.RecentCommands), len(completed.CoordinationResults))
			}
			assertCoordinationSubset(t, completed)
			previous = current
			current = completed
		}
		if _, ok := previous.CoordinationResults[firstID]; !ok {
			t.Fatal("test did not reach the eviction boundary")
		}
		if _, ok := current.CoordinationResults[firstID]; ok {
			t.Fatal("oldest terminal result was not evicted")
		}
		for _, receipt := range current.RecentCommands {
			if receipt.ID == firstID {
				t.Fatal("evicted result receipt remains")
			}
		}
	})

	t.Run("an active execution receipt stays pinned until its terminal commit", func(t *testing.T) {
		current := testV2Journal()
		for i := 0; i < maxRecentCommandReceipts-1; i++ {
			id := testCoordinationID(0x300 + i)
			next, _ := mustReduce(t, current, RecordCommandEvent{
				ExpectedRevision: current.Revision,
				Receipt: lifecycle.CommandReceipt{
					ID: id, RequestDigest: digestFor("filler-" + id.String()),
					AcceptedRevision: current.Revision + 1, State: lifecycle.CommandCompleted,
					ResultCode: "not_idle",
				},
			})
			current = next
		}
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		for i := 0; i < 10; i++ {
			id := testCoordinationID(0x400 + i)
			next, _ := mustReduce(t, accepted, RecordCommandEvent{
				ExpectedRevision: accepted.Revision,
				Receipt: lifecycle.CommandReceipt{
					ID: id, RequestDigest: digestFor("later-" + id.String()),
					AcceptedRevision: accepted.Revision + 1, State: lifecycle.CommandCompleted,
					ResultCode: "not_idle",
				},
			})
			accepted = next
		}
		if len(accepted.RecentCommands) != maxRecentCommandReceipts || !coordinationHasReceipt(accepted, opB) {
			t.Fatalf("active receipt was not pinned: %#v", accepted.RecentCommands)
		}
		claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
		completed, _ := mustReduce(t, claimed, testHandoffFinishEvent(claimed, opB, opC))
		if !coordinationHasReceipt(completed, opB) || completed.CoordinationResults[opB].State != lifecycle.CoordinationStateCompleted {
			t.Fatal("terminal receipt/result was lost at the retention boundary")
		}
		if len(completed.CoordinationResults) > len(completed.RecentCommands) {
			t.Fatal("results are not a receipt subset")
		}
	})
}

func assertCoordinationSubset(t *testing.T, journal Journal) {
	t.Helper()
	for id := range journal.CoordinationResults {
		if !coordinationHasReceipt(journal, id) {
			t.Fatalf("result %s has no retained receipt", id)
		}
	}
}

func coordinationHasReceipt(journal Journal, id lifecycle.OperationID) bool {
	for _, receipt := range journal.RecentCommands {
		if receipt.ID == id {
			return true
		}
	}
	return false
}
