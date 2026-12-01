package supervisor

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
)

const (
	opA = lifecycle.OperationID("11111111111111111111111111111111")
	opB = lifecycle.OperationID("22222222222222222222222222222222")
	opC = lifecycle.OperationID("33333333333333333333333333333333")
	opD = lifecycle.OperationID("44444444444444444444444444444444")
)

func digestFor(value string) string {
	if len(value) > 64 {
		value = value[:64]
	}
	for len(value) < 64 {
		value += "0"
	}
	out := []byte(value)
	for i := range out {
		switch {
		case out[i] >= '0' && out[i] <= '9':
		case out[i] >= 'a' && out[i] <= 'f':
		default:
			out[i] = 'a'
		}
	}
	return string(out)
}

func testBuild(seed byte) lifecycle.Build {
	commit := strings.Repeat(string([]byte{'a' + seed%6}), 40)
	binary := strings.Repeat(string([]byte{'a' + seed%6}), 64)
	return lifecycle.Build{
		Version:      "1.0.0",
		Commit:       commit,
		CodeSHA256:   strings.Repeat(string([]byte{'0' + seed%6}), 64),
		BinarySHA256: binary,
		BuildID:      commit + "-" + binary,
	}
}

func testSource() SourceRecord {
	return SourceRecord{
		Identity:          lifecycle.Identity{PID: 4000, StartedAt: 1700000000000},
		Build:             testBuild(1),
		LaunchFingerprint: "source-fingerprint",
		ConfigPath:        "/tmp/router/config.toml",
		StateDir:          "/tmp/router/state",
	}
}

func testTarget(seed byte) TargetRecord {
	build := testBuild(seed)
	return TargetRecord{
		CandidateID:       build.BuildID,
		Path:              "/tmp/router/runtime/versions/" + build.BuildID + "/router",
		ManifestPath:      "/tmp/router/runtime/versions/" + build.BuildID + "/runtime-manifest.json",
		Build:             build,
		Formats:           lifecycle.FormatSet{ConfigTOML: "toml-v4", RouterJSON: "router-json-v1", Credentials: "accounts-v1+router-auth-v1", SessionBinding: "configured-session-bindings-v1", MigrationLedgerSHA256: digestFor("ledger")},
		SourceBuildID:     build.BuildID,
		Source:            "/Applications/Sluice.app",
		AutoEligible:      true,
		LaunchFingerprint: "target-fingerprint-" + string([]byte{'a' + seed%6}),
	}
}

func testEmptyJournal() Journal {
	return Journal{
		Version:           JournalVersion,
		Revision:          0,
		AutoPolicy:        lifecycle.AutoPolicy{},
		SkippedCandidates: []string{},
		RecentCommands:    []lifecycle.CommandReceipt{},
	}
}

func testWaitingJournal() Journal {
	j := testEmptyJournal()
	j.Revision = 1
	j.Job = &Job{
		OperationID: opA,
		Kind:        JobKindIdleRestart,
		State:       StateWaitingIdle,
		Source:      testSource(),
		Target:      testTarget('b'),
	}
	j.LaunchTarget = &lifecycle.LaunchTarget{
		ConfigPath:  "/tmp/router/config.toml",
		StateDir:    "/tmp/router/state",
		Source:      "/Applications/Sluice.app",
		CandidateID: testTarget('a').CandidateID,
	}
	j.PreviousVersion = ptrTarget(testTarget('a'))
	return j
}

func ptrTarget(target TargetRecord) *TargetRecord { return &target }

func mustReduce(t *testing.T, journal Journal, event Event) (Journal, []Effect) {
	t.Helper()
	next, effects, err := Reduce(journal, event)
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision != journal.Revision && next.Revision != journal.Revision+1 {
		t.Fatalf("revision moved by more than one: %d -> %d", journal.Revision, next.Revision)
	}
	return next, effects
}

func requireError(t *testing.T, journal Journal, event Event, target error) {
	t.Helper()
	next, effects, err := Reduce(journal, event)
	if !errors.Is(err, target) {
		t.Fatalf("Reduce error = %v, want %v", err, target)
	}
	if len(effects) != 0 {
		t.Fatalf("rejected event produced effects: %#v", effects)
	}
	if next.Revision != journal.Revision {
		t.Fatalf("rejected event advanced revision: %d -> %d", journal.Revision, next.Revision)
	}
}

func requireEffectKinds(t *testing.T, effects []Effect, want ...EffectKind) {
	t.Helper()
	if len(effects) != len(want) {
		t.Fatalf("effects = %#v, want %v", effects, want)
	}
	for i := range want {
		if effects[i].Kind != want[i] {
			t.Fatalf("effect[%d] = %s, want %s", i, effects[i].Kind, want[i])
		}
	}
}

func TestRecoveryRequiresExactExitReceipt(t *testing.T) {
	source := testSource()
	receipt := lifecycle.ExitReceipt{
		Version:           ExitReceiptVersion,
		OperationID:       opA,
		Identity:          source.Identity,
		Build:             source.Build,
		LaunchFingerprint: source.LaunchFingerprint,
		Mode:              lifecycle.ExitModeMaintenance,
		Clean:             true,
	}
	stopped := func() Journal {
		j := testWaitingJournal()
		j.Job.State = StateStopRequested
		return j
	}

	t.Run("manual, unclean or mismatched receipts never authorize automatic start", func(t *testing.T) {
		for name, mutate := range map[string]func(*lifecycle.ExitReceipt){
			"manual mode":    func(r *lifecycle.ExitReceipt) { r.Mode = lifecycle.ExitModeManualStop },
			"manual restart": func(r *lifecycle.ExitReceipt) { r.Mode = lifecycle.ExitModeManualRestart },
			"unclean":        func(r *lifecycle.ExitReceipt) { r.Clean = false },
			"other op":       func(r *lifecycle.ExitReceipt) { r.OperationID = opB },
			"pid reuse":      func(r *lifecycle.ExitReceipt) { r.Identity.StartedAt++ },
			"other build":    func(r *lifecycle.ExitReceipt) { r.Build = testBuild(4) },
			"fingerprint":    func(r *lifecycle.ExitReceipt) { r.LaunchFingerprint = "other" },
			"bad version":    func(r *lifecycle.ExitReceipt) { r.Version = 2 },
		} {
			t.Run(name, func(t *testing.T) {
				bad := receipt
				mutate(&bad)
				current := stopped()
				requireError(t, current, RecoveryExitEvent{
					ExpectedRevision: current.Revision,
					Receipt:          bad,
					LocksReleased:    true,
					PortReleased:     true,
				}, ErrUnsafeRecovery)
			})
		}
	})

	t.Run("incomplete evidence pauses without effects or a state change", func(t *testing.T) {
		for name, event := range map[string]RecoveryExitEvent{
			"locks held":    {Receipt: receipt, LocksReleased: false, PortReleased: true},
			"port held":     {Receipt: receipt, LocksReleased: true, PortReleased: false},
			"foreign owner": {Receipt: receipt, LocksReleased: true, PortReleased: true, ForeignOwner: true},
			"no receipt":    {LocksReleased: true, PortReleased: true},
		} {
			t.Run(name, func(t *testing.T) {
				current := stopped()
				event.ExpectedRevision = current.Revision
				next, effects := mustReduce(t, current, event)
				requireEffectKinds(t, effects)
				if next.Revision != current.Revision || next.Job.State != StateStopRequested {
					t.Fatalf("incomplete evidence changed state: %#v", next)
				}
			})
		}
	})

	t.Run("exact clean automatic receipt plus complete release starts the candidate", func(t *testing.T) {
		current := stopped()
		next, effects := mustReduce(t, current, RecoveryExitEvent{
			ExpectedRevision: current.Revision,
			Receipt:          receipt,
			LocksReleased:    true,
			PortReleased:     true,
		})
		requireEffectKinds(t, effects, EffectStartCandidate)
		if effects[0].Target != next.Job.Target || effects[0].OperationID != opA {
			t.Fatalf("start effect = %#v", effects[0])
		}
		if next.Job.State != StateStarting {
			t.Fatalf("state = %s, want starting", next.Job.State)
		}
	})

	t.Run("source user stop during waiting cancels and is never revived", func(t *testing.T) {
		current := testWaitingJournal()
		next, effects := mustReduce(t, current, SourceExitedEvent{ExpectedRevision: current.Revision})
		requireEffectKinds(t, effects)
		if next.Job.State != StateCancelled {
			t.Fatalf("state = %s, want cancelled", next.Job.State)
		}
		requireError(t, next, RecoveryExitEvent{
			ExpectedRevision: next.Revision,
			Receipt:          receipt,
			LocksReleased:    true,
			PortReleased:     true,
		}, ErrStaleEvent)
	})

	t.Run("lost activation reply completes but activated failure never restores", func(t *testing.T) {
		current := stopped()
		identity := lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}
		current, _ = mustReduce(t, current, RecoveryExitEvent{ExpectedRevision: current.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
		current, _ = mustReduce(t, current, TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: identity, LaunchFingerprint: current.Job.Target.LaunchFingerprint})
		current, _ = mustReduce(t, current, TargetVerifiedEvent{ExpectedRevision: current.Revision})
		next, effects := mustReduce(t, current, TargetActivatedEvent{
			ExpectedRevision:      current.Revision,
			Identity:              identity,
			ActivationOperationID: opA,
			Reconciled:            true,
		})
		requireEffectKinds(t, effects)
		if next.Job.State != StateCompleted || !next.Job.Activation.Reached {
			t.Fatalf("activation result: %#v", next)
		}
		if next.LaunchTarget == nil || next.LaunchTarget.CandidateID != next.Job.Target.CandidateID {
			t.Fatal("approved launch target was not advanced")
		}
		requireError(t, next, TargetFailedEvent{ExpectedRevision: next.Revision, ResultCode: "candidate_failed", RestoreCompatible: true}, ErrStaleEvent)
	})

	t.Run("pre-activation failure restores at most once", func(t *testing.T) {
		current := stopped()
		identity := lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}
		current, _ = mustReduce(t, current, RecoveryExitEvent{ExpectedRevision: current.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
		current, _ = mustReduce(t, current, TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: identity, LaunchFingerprint: current.Job.Target.LaunchFingerprint})
		evidence := TargetFailureEvidence{
			Activation: ActivationNotActivated, Launch: LaunchExited,
			TargetIdentity: &identity, TargetLaunchFingerprint: current.Job.Target.LaunchFingerprint,
			SourceExited: true, LocksReleased: true, PortReleased: true,
		}
		next, effects := mustReduce(t, current, TargetFailedEvent{ExpectedRevision: current.Revision, ResultCode: "verify_failed", RestoreCompatible: true, Evidence: evidence})
		requireEffectKinds(t, effects, EffectRestorePrevious)
		if next.Job.State != StateRestoring || !next.Job.RestoreAttempted {
			t.Fatalf("restore result: %#v", next)
		}
		again, effects := mustReduce(t, next, TargetFailedEvent{ExpectedRevision: next.Revision, ResultCode: "restore_failed", RestoreCompatible: true})
		requireEffectKinds(t, effects)
		if again.Job.State != StateFailed {
			t.Fatalf("second recovery state = %s, want failed", again.Job.State)
		}
		restored, effects := mustReduce(t, next, RestoreCompletedEvent{ExpectedRevision: next.Revision})
		requireEffectKinds(t, effects)
		if restored.Job.State != StateRestored || restored.LaunchTarget.CandidateID != restored.PreviousVersion.CandidateID {
			t.Fatalf("restored result: %#v", restored)
		}
	})
}

func acceptedReceipt(id lifecycle.OperationID, digest string) lifecycle.CommandReceipt {
	return lifecycle.CommandReceipt{ID: id, RequestDigest: digestFor(digest), State: lifecycle.CommandStateAccepted}
}

func testManualStopJournal(t *testing.T, kind, digest string) (Journal, lifecycle.Identity) {
	t.Helper()
	identity := lifecycle.Identity{PID: 6000, StartedAt: 1700000001000}
	receipt := acceptedReceipt(opA, digest)
	next, _ := mustReduce(t, testEmptyJournal(), ManualStopEvent{
		OperationID: opA, ExpectedRevision: 0, Kind: kind, Identity: identity,
		Command:         receipt,
		LaunchTarget:    testWaitingJournal().LaunchTarget,
		PreviousVersion: testWaitingJournal().PreviousVersion,
	})
	return next, identity
}

func testStoppedJournal(t *testing.T) Journal {
	t.Helper()
	job := testWaitingJournal()
	job.Job.State = StateStopRequested
	return job
}

func testStartingJournal(t *testing.T) Journal {
	t.Helper()
	current := testStoppedJournal(t)
	receipt := lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: opA,
		Identity: current.Job.Source.Identity, Build: current.Job.Source.Build,
		LaunchFingerprint: current.Job.Source.LaunchFingerprint,
		Mode:              lifecycle.ExitModeMaintenance, Clean: true,
	}
	current, _ = mustReduce(t, current, RecoveryExitEvent{ExpectedRevision: current.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
	return current
}

func testVerifyingJournal(t *testing.T) (Journal, lifecycle.Identity) {
	t.Helper()
	current := testStoppedJournal(t)
	receipt := lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: opA,
		Identity: current.Job.Source.Identity, Build: current.Job.Source.Build,
		LaunchFingerprint: current.Job.Source.LaunchFingerprint,
		Mode:              lifecycle.ExitModeMaintenance, Clean: true,
	}
	current, _ = mustReduce(t, current, RecoveryExitEvent{ExpectedRevision: current.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
	identity := lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}
	current, _ = mustReduce(t, current, TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: identity, LaunchFingerprint: current.Job.Target.LaunchFingerprint})
	current, _ = mustReduce(t, current, TargetVerifiedEvent{ExpectedRevision: current.Revision})
	return current, identity
}

func TestTargetFailureRestoreEvidence(t *testing.T) {
	t.Run("unknown activation outcome pauses even after a lost reply", func(t *testing.T) {
		current, identity := testVerifyingJournal(t)
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "timeout", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationUnknown, Launch: LaunchExited, TargetIdentity: &identity, TargetLaunchFingerprint: current.Job.Target.LaunchFingerprint, SourceExited: true, LocksReleased: true, PortReleased: true},
		})
		if next.Revision != current.Revision || next.Job.State != StateVerifying || len(effects) != 0 {
			t.Fatalf("unknown activation changed state: %s %v", next.Job.State, effects)
		}
	})

	for name, evidence := range map[string]TargetFailureEvidence{
		"live candidate":        {Activation: ActivationNotActivated, Launch: LaunchRunning, SourceExited: true, LocksReleased: true, PortReleased: true},
		"foreign owner":         {Activation: ActivationNotActivated, Launch: LaunchExited, SourceExited: true, LocksReleased: true, PortReleased: true, ForeignOwner: true},
		"old source present":    {Activation: ActivationNotActivated, Launch: LaunchExited, SourceExited: false, LocksReleased: true, PortReleased: true},
		"locks held":            {Activation: ActivationNotActivated, Launch: LaunchExited, SourceExited: true, LocksReleased: false, PortReleased: true},
		"port held":             {Activation: ActivationNotActivated, Launch: LaunchExited, SourceExited: true, LocksReleased: true, PortReleased: false},
		"unknown launch result": {Activation: ActivationNotActivated, Launch: LaunchUnknown, SourceExited: true, LocksReleased: true, PortReleased: true},
	} {
		t.Run(name, func(t *testing.T) {
			current, identity := testVerifyingJournal(t)
			evidence.TargetIdentity = &identity
			evidence.TargetLaunchFingerprint = current.Job.Target.LaunchFingerprint
			next, effects := mustReduce(t, current, TargetFailedEvent{ExpectedRevision: current.Revision, ResultCode: "failed", RestoreCompatible: true, Evidence: evidence})
			if next.Revision != current.Revision || next.Job.State != StateVerifying || len(effects) != 0 {
				t.Fatalf("unsafe evidence restored: state=%s effects=%v", next.Job.State, effects)
			}
		})
	}

	t.Run("identity or fingerprint mismatch pauses", func(t *testing.T) {
		current, identity := testVerifyingJournal(t)
		wrongIdentity := identity
		wrongIdentity.StartedAt++
		for name, evidence := range map[string]TargetFailureEvidence{
			"identity":    {Activation: ActivationNotActivated, Launch: LaunchExited, TargetIdentity: &wrongIdentity, TargetLaunchFingerprint: current.Job.Target.LaunchFingerprint, SourceExited: true, LocksReleased: true, PortReleased: true},
			"fingerprint": {Activation: ActivationNotActivated, Launch: LaunchExited, TargetIdentity: &identity, TargetLaunchFingerprint: "other", SourceExited: true, LocksReleased: true, PortReleased: true},
		} {
			t.Run(name, func(t *testing.T) {
				next, effects := mustReduce(t, current, TargetFailedEvent{ExpectedRevision: current.Revision, ResultCode: "failed", RestoreCompatible: true, Evidence: evidence})
				if next.Revision != current.Revision || len(effects) != 0 {
					t.Fatalf("mismatch restored: %v", effects)
				}
			})
		}
	})

	t.Run("exact exited instance and release evidence restores", func(t *testing.T) {
		current, identity := testVerifyingJournal(t)
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "verify_failed", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationNotActivated, Launch: LaunchExited, TargetIdentity: &identity, TargetLaunchFingerprint: current.Job.Target.LaunchFingerprint, SourceExited: true, LocksReleased: true, PortReleased: true},
		})
		requireEffectKinds(t, effects, EffectRestorePrevious)
		if next.Job.State != StateRestoring || !next.Job.RestoreAttempted {
			t.Fatalf("restore state = %#v", next.Job)
		}
	})

	t.Run("start never launched may restore with truthful evidence", func(t *testing.T) {
		current := testStoppedJournal(t)
		receipt := lifecycle.ExitReceipt{Version: ExitReceiptVersion, OperationID: opA, Identity: current.Job.Source.Identity, Build: current.Job.Source.Build, LaunchFingerprint: current.Job.Source.LaunchFingerprint, Mode: lifecycle.ExitModeMaintenance, Clean: true}
		current, _ = mustReduce(t, current, RecoveryExitEvent{ExpectedRevision: current.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "start_failed", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationNotActivated, Launch: LaunchNotStarted, SourceExited: true, LocksReleased: true, PortReleased: true},
		})
		requireEffectKinds(t, effects, EffectRestorePrevious)
		if next.Job.State != StateRestoring {
			t.Fatalf("state = %s", next.Job.State)
		}
	})

	t.Run("stop_requested while the source still runs never restores", func(t *testing.T) {
		current := testStoppedJournal(t)
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "timeout", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationNotActivated, Launch: LaunchNotStarted, SourceExited: false, LocksReleased: true, PortReleased: true},
		})
		if next.Revision != current.Revision || len(effects) != 0 {
			t.Fatalf("restored while source runs: %v", effects)
		}
	})
	t.Run("stop_requested never restores directly without RecoveryExit proof", func(t *testing.T) {
		current := testStoppedJournal(t)
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "ended", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationNotActivated, Launch: LaunchNotStarted, SourceExited: true, LocksReleased: true, PortReleased: true},
		})
		if next.Revision != current.Revision || next.Job.State != StateStopRequested || len(effects) != 0 {
			t.Fatalf("stop_requested restored without start proof: %s %v", next.Job.State, effects)
		}
		requireError(t, current, TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}, LaunchFingerprint: current.Job.Target.LaunchFingerprint}, ErrStaleEvent)
	})

	t.Run("recorded target identity contradicts not_started", func(t *testing.T) {
		current := testStartingJournal(t)
		identity := lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}
		current, _ = mustReduce(t, current, TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: identity, LaunchFingerprint: current.Job.Target.LaunchFingerprint})
		next, effects := mustReduce(t, current, TargetFailedEvent{
			ExpectedRevision: current.Revision, ResultCode: "start_failed", RestoreCompatible: true,
			Evidence: TargetFailureEvidence{Activation: ActivationNotActivated, Launch: LaunchNotStarted, SourceExited: true, LocksReleased: true, PortReleased: true},
		})
		if next.Revision != current.Revision || len(effects) != 0 {
			t.Fatalf("contradictory not_started restored: %v", effects)
		}
	})

}

func TestStopAndCommandAcceptanceAtomic(t *testing.T) {
	current := testEmptyJournal()
	scheduleReceipt := acceptedReceipt(opA, "schedule")
	schedule := ScheduleIdleEvent{
		OperationID: opA, ExpectedRevision: 0, Source: testSource(), Target: testTarget('b'),
		LaunchTarget: testWaitingJournal().LaunchTarget, PreviousVersion: testWaitingJournal().PreviousVersion,
	}
	next, effects := mustReduce(t, current, CommandAcceptanceEvent{ExpectedRevision: 0, Receipt: scheduleReceipt, Intent: schedule})
	requireEffectKinds(t, effects)
	if next.Revision != 1 || next.Job.State != StateWaitingIdle {
		t.Fatalf("schedule acceptance = rev %d state %s", next.Revision, next.Job.State)
	}
	if !hasReceipt(next, scheduleReceipt.ID, scheduleReceipt.RequestDigest, 1) {
		t.Fatal("schedule receipt was not committed with the intent")
	}

	stopReceipt := acceptedReceipt(opC, "stop")
	next, effects = mustReduce(t, next, CommandAcceptanceEvent{
		ExpectedRevision: next.Revision, Receipt: stopReceipt,
		Intent: StopAttemptEvent{OperationID: opA, ExpectedRevision: next.Revision},
	})
	requireEffectKinds(t, effects, EffectStopIfIdle)
	if next.Revision != 2 || next.Job.State != StateStopRequested || effects[0].MinIdleSeconds != CoreIdleStopMinSeconds {
		t.Fatalf("stop attempt = rev %d state %s effects %v", next.Revision, next.Job.State, effects)
	}
	if !hasReceipt(next, stopReceipt.ID, stopReceipt.RequestDigest, 2) {
		t.Fatal("stop receipt was not committed with stop_requested")
	}

	next, effects = mustReduce(t, next, StopBusyEvent{OperationID: opA, ExpectedRevision: next.Revision, Result: lifecycle.StopResult{State: lifecycle.StopStateNotIdle, OperationID: opA}})
	requireEffectKinds(t, effects)
	if next.Revision != 3 || next.Job.State != StateWaitingIdle {
		t.Fatalf("busy result = rev %d state %s", next.Revision, next.Job.State)
	}

	stopReceipt2 := acceptedReceipt(opD, "stop2")
	next, effects = mustReduce(t, next, CommandAcceptanceEvent{ExpectedRevision: next.Revision, Receipt: stopReceipt2, Intent: StopAttemptEvent{OperationID: opA, ExpectedRevision: next.Revision}})
	requireEffectKinds(t, effects, EffectStopIfIdle)
	receipt := lifecycle.ExitReceipt{Version: ExitReceiptVersion, OperationID: opA, Identity: next.Job.Source.Identity, Build: next.Job.Source.Build, LaunchFingerprint: next.Job.Source.LaunchFingerprint, Mode: lifecycle.ExitModeMaintenance, Clean: true}
	next, effects = mustReduce(t, next, RecoveryExitEvent{ExpectedRevision: next.Revision, Receipt: receipt, LocksReleased: true, PortReleased: true})
	requireEffectKinds(t, effects, EffectStartCandidate)
	identity := lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}
	next, effects = mustReduce(t, next, TargetLaunchedEvent{ExpectedRevision: next.Revision, Identity: identity, LaunchFingerprint: next.Job.Target.LaunchFingerprint})
	requireEffectKinds(t, effects, EffectVerifyCandidate)
	next, effects = mustReduce(t, next, TargetVerifiedEvent{ExpectedRevision: next.Revision})
	requireEffectKinds(t, effects, EffectActivateCandidate)
	next, effects = mustReduce(t, next, TargetActivatedEvent{ExpectedRevision: next.Revision, Identity: identity, ActivationOperationID: opA})
	requireEffectKinds(t, effects)
	if next.Job.State != StateCompleted {
		t.Fatalf("final state = %s", next.Job.State)
	}
}

func hasReceipt(journal Journal, id lifecycle.OperationID, digest string, accepted lifecycle.Revision) bool {
	for _, receipt := range journal.RecentCommands {
		if receipt.ID == id && receipt.RequestDigest == digest && receipt.AcceptedRevision == accepted {
			return true
		}
	}
	return false
}

func lookup(journal Journal, id lifecycle.OperationID) bool {
	for _, receipt := range journal.RecentCommands {
		if receipt.ID == id {
			return true
		}
	}
	return false
}

func TestForceRetainedDedupAndCollision(t *testing.T) {
	t.Run("cross-command ID collision never overwrites a retained digest", func(t *testing.T) {
		current, identity := testManualStopJournal(t, lifecycle.MethodStop, "manual")
		existing := acceptedReceipt(opB, "other")
		existing.AcceptedRevision = current.Revision + 1
		current, _ = mustReduce(t, current, RecordCommandEvent{ExpectedRevision: current.Revision, Receipt: existing})
		before := current.Revision
		requireError(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digestFor("force")}, ErrReceiptConflict)
		if current.Revision != before || !hasReceipt(current, opB, existing.RequestDigest, before) {
			t.Fatal("conflict changed retained receipt or revision")
		}
	})

	t.Run("private force marker survives receipt eviction and replays neutrally", func(t *testing.T) {
		current, identity := testManualStopJournal(t, lifecycle.MethodStop, "manual")
		digest := digestFor("force")
		current, _ = mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: current.Revision, ExpectedCore: identity, RequestDigest: digest})
		acceptedRevision := current.Revision
		for i := 0; i < 40; i++ {
			receipt := acceptedReceipt(lifecycle.OperationID(fmt.Sprintf("%032x", 0x200+i)), "filler")
			current, _ = mustReduce(t, current, RecordCommandEvent{ExpectedRevision: current.Revision, Receipt: receipt})
		}
		if lookup(current, opB) {
			t.Fatal("force receipt was not evicted from the recent table")
		}
		replayed, effects := mustReduce(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: 0, ExpectedCore: identity, RequestDigest: digest})
		requireEffectKinds(t, effects)
		if replayed.Revision != current.Revision || replayed.ManualStop.ForceAttempt.Receipt.AcceptedRevision != acceptedRevision {
			t.Fatal("force marker replay was not neutral")
		}
		requireError(t, current, ForceAcceptEvent{OperationID: opB, StopOperationID: opA, ExpectedRevision: 0, ExpectedCore: identity, RequestDigest: digestFor("different")}, ErrReceiptConflict)
	})
}

func TestTargetLaunchFingerprintFrozen(t *testing.T) {
	current := testStartingJournal(t)
	wrong := TargetLaunchedEvent{ExpectedRevision: current.Revision, Identity: lifecycle.Identity{PID: 5000, StartedAt: 1700000000001}, LaunchFingerprint: "fingerprint-b"}
	next, effects := mustReduce(t, current, wrong)
	requireEffectKinds(t, effects)
	if next.Revision != current.Revision || next.Job.State != StateStarting {
		t.Fatal("wrong initial fingerprint changed state")
	}
	right := wrong
	right.LaunchFingerprint = current.Job.Target.LaunchFingerprint
	next, effects = mustReduce(t, current, right)
	requireEffectKinds(t, effects, EffectVerifyCandidate)
	if next.Job.TargetLaunchFingerprint != current.Job.Target.LaunchFingerprint {
		t.Fatal("launch fingerprint was not frozen")
	}
	corrupt := next
	corrupt.Job.TargetLaunchFingerprint = "fingerprint-b"
	if err := corrupt.Validate(); !errors.Is(err, ErrJournalInvalid) {
		t.Fatalf("journal accepted a changed frozen fingerprint: %v", err)
	}
}

func TestRestoreLaunchProgressIsDurableAndMonotonic(t *testing.T) {
	journal := testWaitingJournal()
	journal.Job.State = StateRestoring
	journal.Job.RestoreAttempted = true
	journal.Job.RestoreLaunchAttempted = boolPointer(false)
	journal.Job.ResultCode = "target_exited"
	next, effects := mustReduce(t, journal, PauseJobEvent{ExpectedRevision: journal.Revision, ResultCode: "release_unproven"})
	requireEffectKinds(t, effects)
	if next.Job.ResultCode != "release_unproven" {
		t.Fatalf("pause code=%q", next.Job.ResultCode)
	}
	journal = next
	next, effects = mustReduce(t, journal, RestoreLaunchEvent{ExpectedRevision: journal.Revision, OperationID: opA})
	requireEffectKinds(t, effects)
	if !boolValue(next.Job.RestoreLaunchAttempted) || next.Job.RestoreIdentity != nil {
		t.Fatalf("restore launch progress=%+v", next.Job)
	}
	journal = next
	requireError(t, journal, RestoreLaunchEvent{ExpectedRevision: journal.Revision, OperationID: opA}, ErrStaleEvent)
	identity := lifecycle.Identity{PID: 4100, StartedAt: 1700000001000}
	next, effects = mustReduce(t, journal, RestoreBoundEvent{
		ExpectedRevision: journal.Revision, Identity: identity,
		LaunchFingerprint: journal.PreviousVersion.LaunchFingerprint,
	})
	requireEffectKinds(t, effects)
	if next.Job.RestoreIdentity == nil || *next.Job.RestoreIdentity != identity ||
		next.Job.RestoreLaunchFingerprint != journal.PreviousVersion.LaunchFingerprint {
		t.Fatalf("restore bound progress=%+v", next.Job)
	}
	journal = next
	next, effects = mustReduce(t, journal, RestoreCompletedEvent{ExpectedRevision: journal.Revision})
	requireEffectKinds(t, effects)
	if next.Job.State != StateRestored || next.Job.ResultCode != "" {
		t.Fatalf("restore completion=%+v", next.Job)
	}
}
