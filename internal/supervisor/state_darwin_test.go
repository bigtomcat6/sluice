//go:build darwin

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"sluice/internal/lifecycle"
)

func TestReducerRejectsStaleCancelAndTargetReplacement(t *testing.T) {
	t.Run("schedule then cancel with exact operation", func(t *testing.T) {
		next, effects := mustReduce(t, testEmptyJournal(), ScheduleIdleEvent{
			OperationID:      opA,
			ExpectedRevision: 0,
			Source:           testSource(),
			Target:           testTarget('b'),
			LaunchTarget:     testWaitingJournal().LaunchTarget,
			PreviousVersion:  testWaitingJournal().PreviousVersion,
		})
		requireEffectKinds(t, effects)
		if next.Job == nil || next.Job.State != StateWaitingIdle || next.Revision != 1 {
			t.Fatalf("unexpected schedule result: %#v", next)
		}

		cancelled, effects := mustReduce(t, next, CancelIdleEvent{OperationID: opA, ExpectedRevision: next.Revision})
		requireEffectKinds(t, effects)
		if cancelled.Job.State != StateCancelled {
			t.Fatalf("state = %s, want cancelled", cancelled.Job.State)
		}
		if len(cancelled.SkippedCandidates) != 1 || cancelled.SkippedCandidates[0] != next.Job.Target.CandidateID {
			t.Fatalf("skipped candidates = %#v", cancelled.SkippedCandidates)
		}
	})

	t.Run("stale revision and another operation cannot cancel", func(t *testing.T) {
		current := testWaitingJournal()
		requireError(t, current, CancelIdleEvent{OperationID: opA, ExpectedRevision: current.Revision - 1}, ErrStaleEvent)
		requireError(t, current, CancelIdleEvent{OperationID: opB, ExpectedRevision: current.Revision}, ErrStaleEvent)
	})

	t.Run("candidate cannot silently change without explicit replacement", func(t *testing.T) {
		current := testWaitingJournal()
		requireError(t, current, ScheduleIdleEvent{
			OperationID:      opA,
			ExpectedRevision: current.Revision,
			Source:           current.Job.Source,
			Target:           testTarget('c'),
		}, ErrTargetChanged)
		replace := opA
		next, effects := mustReduce(t, current, ScheduleIdleEvent{
			OperationID:        opA,
			ExpectedRevision:   current.Revision,
			Source:             current.Job.Source,
			Target:             testTarget('c'),
			ReplaceOperationID: &replace,
			PreviousVersion:    current.PreviousVersion,
		})
		requireEffectKinds(t, effects)
		if next.Job.Target != testTarget('c') {
			t.Fatal("explicit replacement did not change the target")
		}
		if next.Job.Source != current.Job.Source {
			t.Fatal("replacement changed the source")
		}
		store, _ := newJournalTestStore(t)
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(current.Revision, next); err != nil {
			t.Fatalf("persist explicit replacement: %v", err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Job.Target != testTarget('c') {
			t.Fatal("explicit replacement was not durable")
		}
	})

	t.Run("cancel cannot retarget another job or resurrect a terminal job", func(t *testing.T) {
		current := testWaitingJournal()
		current.Job.State = StateStopRequested
		requireError(t, current, CancelIdleEvent{OperationID: opA, ExpectedRevision: current.Revision}, ErrTransactionBusy)
		current.Job.State = StateCancelled
		requireError(t, current, CancelIdleEvent{OperationID: opA, ExpectedRevision: current.Revision}, ErrStaleEvent)
	})

	t.Run("manual stop cancels waiting idle but never steals a committed stop", func(t *testing.T) {
		current := testWaitingJournal()
		next, effects := mustReduce(t, current, ManualStopEvent{
			OperationID:      opB,
			ExpectedRevision: current.Revision,
			Kind:             lifecycle.MethodStop,
			Identity:         current.Job.Source.Identity,
			Command:          lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("manual"), AcceptedRevision: current.Revision + 1, State: lifecycle.CommandStateAccepted},
		})
		requireEffectKinds(t, effects)
		if next.Job.State != StateCancelled || next.ManualStop == nil || next.ManualStop.OperationID != opB {
			t.Fatalf("manual stop result: %#v", next)
		}

		committed := testWaitingJournal()
		committed.Job.State = StateStopRequested
		requireError(t, committed, ManualStopEvent{
			OperationID:      opB,
			ExpectedRevision: committed.Revision,
			Kind:             lifecycle.MethodStop,
			Identity:         committed.Job.Source.Identity,
			Command:          lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("manual"), AcceptedRevision: committed.Revision + 1, State: lifecycle.CommandStateAccepted},
		}, ErrTransactionBusy)
	})

	t.Run("disabling automatic policy cancels waiting without skipping the candidate", func(t *testing.T) {
		current := testWaitingJournal()
		current.AutoPolicy.Enabled = true
		next, effects := mustReduce(t, current, SetAutoPolicyEvent{ExpectedRevision: current.Revision, Enabled: false})
		requireEffectKinds(t, effects)
		if next.Job.State != StateCancelled || len(next.SkippedCandidates) != 0 {
			t.Fatalf("policy disable result: %#v", next)
		}
	})

	t.Run("duplicate command receipts are no-ops and the table is bounded", func(t *testing.T) {
		current := testEmptyJournal()
		receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("one"), AcceptedRevision: 1, State: lifecycle.CommandStateAccepted}
		next, effects := mustReduce(t, current, RecordCommandEvent{ExpectedRevision: 0, Receipt: receipt})
		requireEffectKinds(t, effects)
		if next.Revision != 1 || len(next.RecentCommands) != 1 {
			t.Fatalf("receipt result: %#v", next)
		}
		again, effects := mustReduce(t, next, RecordCommandEvent{ExpectedRevision: next.Revision, Receipt: receipt})
		requireEffectKinds(t, effects)
		if again.Revision != next.Revision || len(again.RecentCommands) != 1 {
			t.Fatal("identical receipt advanced revision")
		}
		changed := receipt
		changed.RequestDigest = digestFor("two")
		requireError(t, next, RecordCommandEvent{ExpectedRevision: next.Revision, Receipt: changed}, ErrReceiptConflict)

		for i := 0; i < 40; i++ {
			id := lifecycle.OperationID(fmt.Sprintf("%032x", i+1))
			receipt := lifecycle.CommandReceipt{ID: id, RequestDigest: digestFor("r" + id.String()), AcceptedRevision: next.Revision, State: lifecycle.CommandStateAccepted}
			next, _ = mustReduce(t, next, RecordCommandEvent{ExpectedRevision: next.Revision, Receipt: receipt})
		}
		if len(next.RecentCommands) != maxRecentCommandReceipts {
			t.Fatalf("recent receipts = %d, want %d", len(next.RecentCommands), maxRecentCommandReceipts)
		}
	})

	t.Run("PID reuse cannot replace a target launch identity", func(t *testing.T) {
		current := testStartingJournal(t)
		next, effects := mustReduce(t, current, TargetLaunchedEvent{
			ExpectedRevision:  current.Revision,
			Identity:          lifecycle.Identity{PID: 5000, StartedAt: 1700000000001},
			LaunchFingerprint: current.Job.Target.LaunchFingerprint,
		})
		requireEffectKinds(t, effects, EffectVerifyCandidate)
		if next.Job.State != StateStarting || next.Job.TargetIdentity == nil {
			t.Fatalf("launch result: %#v", next)
		}
		requireError(t, next, TargetLaunchedEvent{
			ExpectedRevision:  next.Revision,
			Identity:          lifecycle.Identity{PID: 5000, StartedAt: 1700000000002},
			LaunchFingerprint: current.Job.Target.LaunchFingerprint,
		}, ErrStaleEvent)
	})
}

func TestRecoveryNeverReplaysForce(t *testing.T) {
	setupManual := func(t *testing.T, kind string) (Journal, lifecycle.Identity) {
		t.Helper()
		current := testEmptyJournal()
		identity := lifecycle.Identity{PID: 6000, StartedAt: 1700000001000}
		next, effects := mustReduce(t, current, ManualStopEvent{
			OperationID:      opA,
			ExpectedRevision: current.Revision,
			Kind:             kind,
			Identity:         identity,
			Command:          lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("manual-" + kind), AcceptedRevision: current.Revision + 1, State: lifecycle.CommandStateAccepted},
			LaunchTarget:     testWaitingJournal().LaunchTarget,
			PreviousVersion:  testWaitingJournal().PreviousVersion,
		})
		requireEffectKinds(t, effects)
		return next, identity
	}

	t.Run("acceptance persists a receipt and atomically aborts restart", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodRestartNow)
		next, effects := mustReduce(t, current, ForceAcceptEvent{
			OperationID:      opB,
			StopOperationID:  opA,
			ExpectedRevision: current.Revision,
			ExpectedCore:     identity,
			RequestDigest:    digestFor("force"),
		})
		requireEffectKinds(t, effects)
		if next.ManualStop.ForceAttempt == nil || next.ManualStop.ForceAttempt.NotSent {
			t.Fatal("force attempt was not accepted with not_sent=false")
		}
		if !next.ManualStop.RestartAborted {
			t.Fatal("force acceptance did not abort the manual restart")
		}
		if next.ManualStop.ForceAttempt.Receipt.AcceptedRevision != next.Revision {
			t.Fatal("accepted receipt did not carry the committed revision")
		}
	})

	t.Run("pending or sent attempts fence another force id", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodStop)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		requireError(t, current, ForceAcceptEvent{OperationID: opC, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force2")}, ErrForceUnavailable)
	})

	t.Run("proven unsent failure permits a fresh explicit attempt but never revives restart", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodRestartNow)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		failed := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO}
		next, effects := mustReduce(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: failed, NotSent: true})
		requireEffectKinds(t, effects)
		if !next.ManualStop.ForceAttempt.NotSent || next.ManualStop.ForceAttempt.Receipt.State != lifecycle.CommandFailed {
			t.Fatal("proven unsent failure was not persisted")
		}
		if !next.ManualStop.RestartAborted {
			t.Fatal("unsent proof incorrectly revived the aborted restart")
		}
		retried, effects := mustReduce(t, next, ForceAcceptEvent{OperationID: opC, StopOperationID: opA, ExpectedRevision: next.Revision, ExpectedCore: identity, RequestDigest: digestFor("force2")})
		requireEffectKinds(t, effects)
		if retried.ManualStop.ForceAttempt.Receipt.ID != opC || retried.ManualStop.ForceAttempt.NotSent {
			t.Fatalf("new attempt = %#v", retried.ManualStop.ForceAttempt)
		}
		if !retried.ManualStop.RestartAborted {
			t.Fatal("new force revived the aborted restart")
		}
	})

	t.Run("manager recovery reconciles an unfinished force and loses force authority", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodRestartNow)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		next, effects := mustReduce(t, current, RecoverManagerEvent{ExpectedRevision: current.Revision})
		requireEffectKinds(t, effects)
		if !next.ManualStop.Recovered || !next.ManualStop.RestartAborted {
			t.Fatalf("recovery lost manual facts: %#v", next.ManualStop)
		}
		if next.ManualStop.ForceAttempt.Receipt.State != lifecycle.CommandFailed ||
			next.ManualStop.ForceAttempt.Receipt.ResultCode != lifecycle.ResultCoreForceOutcomeUnknown ||
			next.ManualStop.ForceAttempt.NotSent {
			t.Fatalf("force outcome = %#v", next.ManualStop.ForceAttempt)
		}
		requireError(t, next, ForceAcceptEvent{
			OperationID:      opC,
			StopOperationID:  opA,
			ExpectedRevision: next.Revision,
			ExpectedCore:     identity,
			RequestDigest:    digestFor("force2"),
		}, ErrForceUnavailable)
	})

	t.Run("recovered not_sent true still cannot restore eligibility", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodStop)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		failed := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO}
		current, _ = mustReduce(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: failed, NotSent: true})
		current, _ = mustReduce(t, current, RecoverManagerEvent{ExpectedRevision: current.Revision})
		requireError(t, current, ForceAcceptEvent{OperationID: opC, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force2")}, ErrForceUnavailable)
	})

	t.Run("signal failure is terminal and never retried or restarted", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodRestartNow)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		failed := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO}
		next, effects := mustReduce(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: failed, NotSent: false})
		requireEffectKinds(t, effects)
		if next.ManualStop.ForceAttempt.NotSent {
			t.Fatal("signal failure was mislabeled as unsent")
		}
		requireError(t, next, ForceAcceptEvent{OperationID: opC, StopOperationID: opA, ExpectedRevision: next.Revision, ExpectedCore: identity, RequestDigest: digestFor("force2")}, ErrForceUnavailable)
	})

	t.Run("failed proof persistence does not open a new force", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		manual, identity := setupManual(t, lifecycle.MethodStop)
		if err := store.Save(0, manual); err != nil {
			t.Fatal(err)
		}
		current, _ := mustReduce(t, manual, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: manual.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		if err := store.Save(manual.Revision, current); err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		productionWrite := journalWrite
		journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
		failed := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO}
		next, effects, err := Reduce(current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: failed, NotSent: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(effects) != 0 {
			t.Fatal("force failure produced an effect")
		}
		if err := store.Save(current.Revision, next); err == nil {
			t.Fatal("proof persistence unexpectedly succeeded")
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.ManualStop.ForceAttempt.NotSent || loaded.ManualStop.ForceAttempt.Receipt.State != lifecycle.CommandStateAccepted {
			t.Fatalf("failed proof changed the durable acceptance: %#v", loaded.ManualStop.ForceAttempt)
		}
		journalWrite = productionWrite
		requireError(t, loaded, ForceAcceptEvent{
			OperationID:      opC,
			StopOperationID:  opA,
			ExpectedRevision: next.Revision,
			ExpectedCore:     identity,
			RequestDigest:    digestFor("force2"),
		}, ErrStaleEvent)
	})

	t.Run("source stop failure aborts the restart continuation monotonically", func(t *testing.T) {
		current, _ := setupManual(t, lifecycle.MethodRestartNow)
		next, effects := mustReduce(t, current, AbortRestartEvent{ExpectedRevision: current.Revision, OperationID: opA, ResultCode: lifecycle.CodeIO})
		requireEffectKinds(t, effects)
		if !next.ManualStop.RestartAborted {
			t.Fatal("source stop failure did not abort restart")
		}
		again, effects := mustReduce(t, next, AbortRestartEvent{ExpectedRevision: next.Revision, OperationID: opA, ResultCode: lifecycle.CodeIO})
		requireEffectKinds(t, effects)
		if again.Revision != next.Revision || !again.ManualStop.RestartAborted {
			t.Fatal("duplicate abort changed durable state")
		}
	})

	t.Run("not_sent proof cannot be undone by a later terminal write", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodStop)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		failed := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO}
		current, _ = mustReduce(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: failed, NotSent: true})
		sent := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandCompleted, ResultCode: lifecycle.ResultCoreForceSent}
		requireError(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: sent, NotSent: false}, ErrForceUnavailable)
	})

	t.Run("successful force records core_force_sent without claiming exit", func(t *testing.T) {
		current, identity := setupManual(t, lifecycle.MethodStop)
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		sent := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: current.Revision, State: lifecycle.CommandCompleted, ResultCode: lifecycle.ResultCoreForceSent}
		next, effects := mustReduce(t, current, ForceTerminalEvent{ExpectedRevision: current.Revision, StopOperationID: opA, Receipt: sent, NotSent: false})
		requireEffectKinds(t, effects)
		if next.ManualStop == nil || next.ManualStop.ForceAttempt.Receipt.ResultCode != lifecycle.ResultCoreForceSent {
			t.Fatalf("sent result = %#v", next.ManualStop)
		}
	})
}

func TestReducerCrashMatrix(t *testing.T) {
	// The matrix records the durable decision point for each reducer step. Save
	// failure always means "pause": no effect may run and the previous journal
	// must remain the authority. Save success means only the returned effect may
	// run, never a recovered Child, timer or signal.
	current := testWaitingJournal()
	receipt := lifecycle.ExitReceipt{
		Version:           ExitReceiptVersion,
		OperationID:       opA,
		Identity:          current.Job.Source.Identity,
		Build:             current.Job.Source.Build,
		LaunchFingerprint: current.Job.Source.LaunchFingerprint,
		Mode:              lifecycle.ExitModeMaintenance,
		Clean:             true,
	}
	events := []Event{
		CancelIdleEvent{OperationID: opA, ExpectedRevision: current.Revision},
		ManualStopEvent{OperationID: opB, ExpectedRevision: current.Revision, Kind: lifecycle.MethodStop, Identity: current.Job.Source.Identity, Command: lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("manual"), AcceptedRevision: current.Revision + 1, State: lifecycle.CommandStateAccepted}},
	}
	for _, event := range events {
		next, effects := mustReduce(t, current, event)
		if next.Revision != current.Revision+1 {
			t.Fatal("state change was not committed as a new revision")
		}
		requireEffectKinds(t, effects)
	}

	stopped := testWaitingJournal()
	stopped.Job.State = StateStopRequested
	started, effects := mustReduce(t, stopped, RecoveryExitEvent{ExpectedRevision: stopped.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
	requireEffectKinds(t, effects, EffectStartCandidate)
	launched, effects := mustReduce(t, started, TargetLaunchedEvent{ExpectedRevision: started.Revision, Identity: lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}, LaunchFingerprint: started.Job.Target.LaunchFingerprint})
	requireEffectKinds(t, effects, EffectVerifyCandidate)
	verified, effects := mustReduce(t, launched, TargetVerifiedEvent{ExpectedRevision: launched.Revision})
	requireEffectKinds(t, effects, EffectActivateCandidate)
	completed, effects := mustReduce(t, verified, TargetActivatedEvent{ExpectedRevision: verified.Revision, Identity: lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}, ActivationOperationID: opA})
	requireEffectKinds(t, effects)
	if completed.Job.State != StateCompleted {
		t.Fatalf("completed state = %s", completed.Job.State)
	}

	t.Run("save failure pauses before an effect and a crash after save never replays it", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		stopped := testWaitingJournal()
		stopped.Job.State = StateStopRequested
		if err := store.Save(0, stopped); err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		productionWrite := journalWrite
		journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }

		event := RecoveryExitEvent{ExpectedRevision: stopped.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true}
		next, effects, err := Reduce(stopped, event)
		if err != nil {
			t.Fatal(err)
		}
		executed := 0
		if err := store.Save(stopped.Revision, next); err == nil {
			executed += len(effects)
		}
		if executed != 0 {
			t.Fatal("effect ran although persistence failed")
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Revision != stopped.Revision || loaded.Job.State != StateStopRequested {
			t.Fatal("failed persistence changed the authority journal")
		}

		journalWrite = productionWrite
		next, effects, err = Reduce(loaded, event)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(loaded.Revision, next); err != nil {
			t.Fatal(err)
		}
		executed += len(effects)
		if executed != 1 {
			t.Fatalf("start effects = %d, want 1", executed)
		}
		recovered, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if recovered.Job.State != StateStarting {
			t.Fatalf("state after crash = %s, want starting", recovered.Job.State)
		}
		_, replayEffects, replayErr := Reduce(recovered, event)
		if !errors.Is(replayErr, ErrStaleEvent) || len(replayEffects) != 0 {
			t.Fatalf("replayed recovery = effects %#v err %v", replayEffects, replayErr)
		}
	})
}

func TestStopEffectRequiresPersistence(t *testing.T) {
	store, _ := newJournalTestStore(t)
	current := testWaitingJournal()
	if err := store.Save(0, current); err != nil {
		t.Fatal(err)
	}
	next, effects, err := Reduce(current, StopAttemptEvent{OperationID: opA, ExpectedRevision: current.Revision})
	if err != nil {
		t.Fatal(err)
	}
	requireEffectKinds(t, effects, EffectStopIfIdle)
	if effects[0].Identity != current.Job.Source.Identity {
		t.Fatalf("stop effect identity = %#v, want committed source identity", effects[0].Identity)
	}
	restoreJournalSeams(t)
	productionWrite := journalWrite
	journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
	executed := 0
	if err := store.Save(current.Revision, next); err == nil {
		executed += len(effects)
	}
	if executed != 0 {
		t.Fatal("stop effect ran before persistence")
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Job.State != StateWaitingIdle {
		t.Fatal("failed stop persistence changed state")
	}
	journalWrite = productionWrite
	if err := store.Save(loaded.Revision, next); err != nil {
		t.Fatal(err)
	}
	executed += len(effects)
	if executed != 1 {
		t.Fatalf("stop effects = %d, want 1", executed)
	}
}

func TestCommandAcceptanceNoopEvictionAndReplay(t *testing.T) {
	t.Run("persist crash has no partial intent or receipt", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		receipt := acceptedReceipt(opA, "schedule")
		event := CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: receipt, Intent: ScheduleIdleEvent{OperationID: opA, ExpectedRevision: 0, Source: testSource(), Target: testTarget('b')}}
		next, effects, err := Reduce(testEmptyJournal(), event)
		if err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		productionWrite := journalWrite
		journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
		if err := store.Save(0, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		if loaded, err := store.Load(); err != nil || loaded.Revision != 0 || len(loaded.RecentCommands) != 0 {
			t.Fatalf("failed save exposed intent: %#v %v", loaded, err)
		}
		journalWrite = productionWrite
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		if len(effects) != 0 {
			t.Fatal("schedule produced an effect")
		}
	})

	t.Run("new no-op command advances one revision and retains canonical receipt", func(t *testing.T) {
		receipt := acceptedReceipt(opB, "policy")
		current, effects := mustReduce(t, testEmptyJournal(), CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: receipt, Intent: SetAutoPolicyEvent{ExpectedRevision: 0, Enabled: false}})
		requireEffectKinds(t, effects)
		if current.Revision != 1 || current.AutoPolicy.Enabled {
			t.Fatalf("no-op acceptance = rev %d policy %v", current.Revision, current.AutoPolicy.Enabled)
		}
		if !hasReceipt(current, opB, receipt.RequestDigest, 1) {
			t.Fatal("no-op receipt missing or revision changed")
		}
		replayed, effects := mustReduce(t, current, CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: receipt, Intent: SetAutoPolicyEvent{ExpectedRevision: 0, Enabled: false}})
		requireEffectKinds(t, effects)
		if replayed.Revision != current.Revision || !hasReceipt(replayed, opB, receipt.RequestDigest, 1) {
			t.Fatal("retained replay was not neutral")
		}
		changed := receipt
		changed.RequestDigest = digestFor("other-policy")
		requireError(t, current, CommandAcceptanceEvent{ExpectedRevision: current.Revision, Receipt: changed, Intent: SetAutoPolicyEvent{ExpectedRevision: current.Revision, Enabled: false}}, ErrReceiptConflict)
	})

	t.Run("evicted old ID is rejected by stale revision instead of replaying", func(t *testing.T) {
		firstReceipt := acceptedReceipt(opA, "first")
		current, _ := mustReduce(t, testEmptyJournal(), CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: firstReceipt, Intent: ScheduleIdleEvent{OperationID: opA, ExpectedRevision: 0, Source: testSource(), Target: testTarget('b')}})
		for i := 0; i < 40; i++ {
			receipt := acceptedReceipt(lifecycle.OperationID(fmt.Sprintf("%032x", 0x100+i)), "noop")
			current, _ = mustReduce(t, current, CommandAcceptanceEvent{ExpectedRevision: current.Revision, Receipt: receipt, Intent: SetAutoPolicyEvent{ExpectedRevision: current.Revision, Enabled: false}})
		}
		if len(current.RecentCommands) != maxRecentCommandReceipts || lookup(current, opA) {
			t.Fatal("old receipt was not evicted")
		}
		requireError(t, current, CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: firstReceipt, Intent: ScheduleIdleEvent{OperationID: opA, ExpectedRevision: 0, Source: testSource(), Target: testTarget('b')}}, ErrStaleEvent)
	})
}

func TestRestartAbortTerminalizesParentReceipt(t *testing.T) {
	assertParent := func(t *testing.T, journal Journal) {
		t.Helper()
		if journal.ManualStop.Command.State != lifecycle.CommandFailed || journal.ManualStop.Command.ResultCode != lifecycle.ResultCoreRestartAborted {
			t.Fatalf("parent command = %#v", journal.ManualStop.Command)
		}
		found := false
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == opA {
				found = true
				if receipt.State != lifecycle.CommandFailed || receipt.ResultCode != lifecycle.ResultCoreRestartAborted {
					t.Fatalf("recent parent = %#v", receipt)
				}
			}
		}
		if !found {
			t.Fatal("parent receipt missing from recent table")
		}
	}

	t.Run("force acceptance terminalizes atomically", func(t *testing.T) {
		current, identity := testManualStopJournal(t, lifecycle.MethodRestartNow, "restart")
		next, effects := mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		requireEffectKinds(t, effects)
		assertParent(t, next)
		sent := lifecycle.CommandReceipt{ID: opB, RequestDigest: digestFor("force"), AcceptedRevision: next.Revision, State: lifecycle.CommandCompleted, ResultCode: lifecycle.ResultCoreForceSent}
		next, _ = mustReduce(t, next, ForceTerminalEvent{ExpectedRevision: next.Revision, StopOperationID: opA, Receipt: sent})
		assertParent(t, next)
	})

	t.Run("explicit abort terminalizes", func(t *testing.T) {
		current, _ := testManualStopJournal(t, lifecycle.MethodRestartNow, "restart")
		next, effects := mustReduce(t, current, AbortRestartEvent{ExpectedRevision: current.Revision, OperationID: opA, ResultCode: lifecycle.CodeIO})
		requireEffectKinds(t, effects)
		assertParent(t, next)
	})

	t.Run("manager recovery terminalizes", func(t *testing.T) {
		current, _ := testManualStopJournal(t, lifecycle.MethodRestartNow, "restart")
		next, effects := mustReduce(t, current, RecoverManagerEvent{ExpectedRevision: current.Revision})
		requireEffectKinds(t, effects)
		assertParent(t, next)
	})

	t.Run("failed force persistence does not expose a partial parent abort", func(t *testing.T) {
		manual, identity := testManualStopJournal(t, lifecycle.MethodRestartNow, "restart")
		store, _ := newJournalTestStore(t)
		if err := store.Save(0, manual); err != nil {
			t.Fatal(err)
		}
		next, effects, err := Reduce(manual, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: manual.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")})
		if err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		productionWrite := journalWrite
		journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
		if err := store.Save(manual.Revision, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.ManualStop.Command.State != lifecycle.CommandStateAccepted || loaded.ManualStop.ForceAttempt != nil {
			t.Fatal("failed persistence exposed a partial abort")
		}
		if len(effects) != 0 {
			t.Fatal("force acceptance produced an effect")
		}
		journalWrite = productionWrite
		if err := store.Save(manual.Revision, next); err != nil {
			t.Fatal(err)
		}
		loaded, err = store.Load()
		if err != nil {
			t.Fatal(err)
		}
		assertParent(t, loaded)
	})

	t.Run("save rejects restoring an aborted parent receipt", func(t *testing.T) {
		manual, _ := testManualStopJournal(t, lifecycle.MethodRestartNow, "restart")
		store, _ := newJournalTestStore(t)
		if err := store.Save(0, manual); err != nil {
			t.Fatal(err)
		}
		current, _ := mustReduce(t, manual, AbortRestartEvent{ExpectedRevision: manual.Revision, OperationID: opA, ResultCode: lifecycle.CodeIO})
		if err := store.Save(manual.Revision, current); err != nil {
			t.Fatal(err)
		}
		next := current
		next.Revision = current.Revision + 1
		next.ManualStop.Command = acceptedReceipt(opA, "restart")
		next.ManualStop.RestartAborted = false
		if err := store.Save(current.Revision, next); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("save = %v, want invalid", err)
		}
		tampered := current
		tampered.Revision = current.Revision + 1
		for i := range tampered.RecentCommands {
			if tampered.RecentCommands[i].ID == opA {
				tampered.RecentCommands[i] = acceptedReceipt(opA, "restart")
			}
		}
		if err := store.Save(current.Revision, tampered); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("recent parent tamper save = %v, want invalid", err)
		}
	})
}
