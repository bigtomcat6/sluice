//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

// TestHandoffV2RefusesRevisionFrozenBeforeInterveningStart pins the v2 handoff
// admission fence to the revision the caller observed rather than to whether an
// operation happens to be in flight. One caller reads R, another caller's start
// is accepted and reaches its terminal receipt with the reservation released,
// and only then does the handoff arrive at R. Nothing is in flight, yet the
// handoff must still be refused with revision_conflict and must leave the
// journal, the reservation and mutation admission untouched. The identical
// handoff at the current revision is accepted right afterwards, so the refusal
// above is the frozen revision alone and not a broken manager.
func TestHandoffV2RefusesRevisionFrozenBeforeInterveningStart(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := seedEmptyV2(t, opts)
	server := seededServerAuthority(t, opts, store, "", true)

	launch := lifecycle.LaunchTarget{
		ConfigPath:  filepath.Join(t.TempDir(), "config.toml"),
		StateDir:    filepath.Join(t.TempDir(), "state"),
		Source:      "handoff-fence",
		CandidateID: verified.CandidateID,
	}
	commitPolicyTarget(t, server, &launch)

	// The handoff caller observes R here and keeps it across the start.
	observed := replyStatus(t, server.Handle(context.Background(), statusRequest())).Revision

	// Only the launch boundary is doubled. Acceptance, the reservation, the
	// terminal receipt and its journal release remain production code.
	server.testStartCandidate = func(context.Context, string) error { return nil }
	replyAccepted(t, server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(observed),
		Payload: &lifecycle.StartPayload{CandidateID: verified.CandidateID},
	}))
	waitFor(t, 5*time.Second, func() bool {
		journal := server.currentJournal()
		if journal.Execution != nil || server.Reserved() != "" {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == opB {
				return receipt.State == lifecycle.CommandCompleted
			}
		}
		return false
	})

	// The precondition this fixture exists for: the accepted start already
	// terminalized, so no in-flight operation can explain a refusal.
	journal := server.currentJournal()
	if journal.Execution != nil || server.Reserved() != "" {
		t.Fatalf("in-flight operation before the stale handoff: execution=%+v reserved=%q",
			journal.Execution, server.Reserved())
	}
	if journal.Revision <= observed {
		t.Fatalf("the intervening start did not advance the revision: %d", journal.Revision)
	}

	before := readJournalBytes(t, paths.ManagerStatePath)
	stale := server.Handle(context.Background(), v2HandoffRequest(opC, observed, verified.Build))
	if stale.Error == nil || stale.Error.Code != lifecycle.CodeRevisionConflict ||
		stale.Error.CurrentStatus == nil || stale.Error.CurrentStatus.Revision != journal.Revision ||
		stale.Result != nil {
		t.Fatalf("handoff at the frozen revision = %+v err=%+v", stale, stale.Error)
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("the refused handoff wrote the journal")
	}
	if server.closed() || server.admissionClosed() || server.Reserved() != "" {
		t.Fatalf("the refused handoff changed the live manager: closed=%t admission=%t reserved=%q",
			server.closed(), server.admissionClosed(), server.Reserved())
	}

	// The same handoff at the revision this manager is actually at succeeds,
	// proving the manager still admits handoffs while nothing is in flight.
	accepted := replyAccepted(t, server.Handle(context.Background(), v2HandoffRequest(opC, journal.Revision, verified.Build)))
	if accepted.OperationID != opC || accepted.AcceptedRevision != journal.Revision+1 {
		t.Fatalf("current-revision handoff = %+v", accepted)
	}
	if !server.admissionClosed() {
		t.Fatal("the accepted handoff did not close mutation admission")
	}
}
