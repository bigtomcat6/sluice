package supervisor

import (
	"os"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
)

const coordinationV2Empty = `{"version":2,"revision":"0","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null,"coordination_results":{}}`

func newCoordinationStore(t *testing.T) (*JournalStore, string) {
	t.Helper()
	store, path := newJournalTestStore(t)
	writeJournalRaw(t, path, coordinationV2Empty)
	return store, path
}

func coordinationAcceptedJournal(t *testing.T) Journal {
	t.Helper()
	current := testV2Journal()
	accepted, _ := mustReduce(t, current, testAcceptCustomEvent(t, current, opA))
	return accepted
}

func coordinationHandoffAcceptedJournal(t *testing.T) Journal {
	t.Helper()
	current := testV2Journal()
	accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
	return accepted
}

func coordinationClaimedJournal(t *testing.T) Journal {
	t.Helper()
	accepted := coordinationHandoffAcceptedJournal(t)
	claimed, _ := mustReduce(t, accepted, testClaimHandoffEvent(accepted, opB, opC))
	return claimed
}

func coordinationCompletedJournal(t *testing.T) Journal {
	t.Helper()
	accepted := coordinationAcceptedJournal(t)
	completed, _ := mustReduce(t, accepted, testCustomFinishEvent(accepted, opA))
	return completed
}

func handoffSuccessorBuild(doc map[string]any) map[string]any {
	return doc["execution"].(map[string]any)["coordination"].(map[string]any)["binding"].(map[string]any)["successor_build"].(map[string]any)
}

func coordinationTerminalJournal(t *testing.T, current Journal, state, code string) Journal {
	t.Helper()
	if current.Execution == nil || current.Execution.Coordination == nil {
		t.Fatal("terminal journal needs an active coordination execution")
	}
	execution := current.Execution
	coordination := execution.Coordination
	next := cloneJournal(current)
	next.Revision = current.Revision + 1
	next.Execution = nil
	next.CoordinationResults[execution.OperationID] = lifecycle.CoordinationResult{
		Method:            execution.Kind,
		RequestDigest:     execution.RequestDigest,
		ExpectedRevision:  coordination.ExpectedRevision,
		AcceptedRevision:  coordination.AcceptedRevision,
		State:             state,
		CompletedRevision: revisionPointer(next.Revision),
		ResultCode:        code,
		Binding:           cloneCoordinationBinding(coordination.Binding),
	}
	receipt := lifecycle.CommandReceipt{
		ID:               execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: coordination.AcceptedRevision,
		State:            coordinationReceiptState(state),
		ResultCode:       code,
	}
	retained := next.RecentCommands[:0]
	for _, existing := range next.RecentCommands {
		if existing.ID != receipt.ID {
			retained = append(retained, existing)
		}
	}
	next.RecentCommands = append(retained, receipt)
	return next
}

func TestCoordJournalCapacity(t *testing.T) {
	store, path := newJournalTestStore(t)
	oversized := coordinationV2Empty[:len(coordinationV2Empty)-2] +
		`,"padding":"` + strings.Repeat("x", int(maxJournalBytes)+1) + `"}`
	writeJournalRaw(t, path, oversized)
	if _, err := store.Load(); err == nil {
		t.Fatal("oversized journal load succeeded")
	}
	if err := store.Save(0, testEmptyJournal()); err == nil {
		t.Fatal("save over an oversized journal succeeded")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != oversized {
		t.Fatal("capacity failure truncated or rewrote the journal")
	}
}
