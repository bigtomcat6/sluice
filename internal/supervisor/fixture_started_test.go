//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
)

// All effects here are existing in-memory host/HTTP boundaries or private
// journal files. No Core, manager, test helper or executable is started.
func TestFixtureStartedUntrackedRunStartPreservesAcceptedReceipt(t *testing.T) {
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	s, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("fixture-start"), State: lifecycle.CommandStateAccepted}
	seedServerJournal(t, s, func(j *Journal) {
		j.RecentCommands = []lifecycle.CommandReceipt{receipt}
		j.Execution = &ExecutionIntent{OperationID: opA, Kind: lifecycle.MethodStart, RequestDigest: receipt.RequestDigest, CandidateID: "candidate", ConfigPath: "/tmp/private/config", StateDir: "/tmp/private/state"}
	})
	calls := 0
	s.testStartCandidate = func(context.Context, string) error {
		calls++
		return &fixturecoord.StartedUntracked{Cause: fixturecoord.ErrAbort}
	}
	before := s.currentJournal()
	s.runStart(context.Background(), opA, receipt.RequestDigest, "candidate", false)
	after := s.currentJournal()
	if calls != 1 || after.RecentCommands[0] != receipt || after.Execution == nil || after.Revision != before.Revision {
		t.Fatalf("possibly started effect was terminalized: %+v calls=%d", after, calls)
	}
}

type fixtureStartedHost struct{ *fakeEngineHost }

func (h fixtureStartedHost) Start(ctx context.Context, spec LaunchSpec) (ChildIdentity, error) {
	_, err := h.fakeEngineHost.Start(ctx, spec)
	return testIdentity('u'), err
}
func TestFixtureStartedUntrackedEngineLaunchNeverRestores(t *testing.T) {
	h := newEngineHarness(t)
	config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", config, state)
	source := sourceRecord(t, "source", target, config, state)
	op := scheduleJob(t, h, target, source)
	h.stopAndReceipt(target, source, op)
	h.host.startErr = &fixturecoord.StartedUntracked{Cause: fixturecoord.ErrAbort}
	h.engine.host = fixtureStartedHost{h.host}
	h.advance(time.Second)
	h.step()
	j := h.current()
	if j.Job.State != StateStarting || j.Job.ResultCode != resultTargetUnverified || j.Job.RestoreAttempted || h.host.StartCount() != 1 || h.engine.ownership[op] != testIdentity('u') {
		t.Fatalf("started launch treated as absent: %+v", j.Job)
	}
	h.advance(time.Second)
	h.step()
	if h.host.StartCount() != 1 {
		t.Fatal("possibly started target replayed")
	}
}

type fixtureRestoreHost struct {
	*fakeEngineHost
	calls int
}

func (h *fixtureRestoreHost) Start(ctx context.Context, spec LaunchSpec) (ChildIdentity, error) {
	h.calls++
	if h.calls == 1 {
		h.fakeEngineHost.startErr = ErrProcessNotVerified
	} else {
		h.fakeEngineHost.startErr = &fixturecoord.StartedUntracked{Cause: fixturecoord.ErrAbort}
	}
	return fixtureStartedHost{h.fakeEngineHost}.Start(ctx, spec)
}
func TestFixtureStartedUntrackedRestoreNeverTerminalizesOrReplays(t *testing.T) {
	h := newEngineHarness(t)
	config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", config, state)
	source := sourceRecord(t, "source", target, config, state)
	op := scheduleJob(t, h, target, source)
	h.stopAndReceipt(target, source, op)
	h.engine.host = &fixtureRestoreHost{fakeEngineHost: h.host}
	h.advance(time.Second)
	h.step()
	j := h.current()
	if j.Job.State != StateRestoring || j.Job.ResultCode != resultRestorePaused || j.Job.RestoreLaunchAttempted == nil || !*j.Job.RestoreLaunchAttempted || h.engine.ownership[op] != testIdentity('u') {
		t.Fatalf("started restore terminalized: %+v", j.Job)
	}
	calls := h.host.StartCount()
	h.advance(time.Second)
	h.step()
	if h.host.StartCount() != calls {
		t.Fatal("possibly started restore replayed")
	}
}

func TestFixtureStartedUntrackedManualWorkerPreservesAcceptedContinuation(t *testing.T) {
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	s, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("fixture-manual"), State: lifecycle.CommandStateAccepted}
	p := manualRestartPlan{id: opA, digest: receipt.RequestDigest, core: testIdentity('m'), launch: lifecycle.LaunchTarget{CandidateID: "source", ConfigPath: "/tmp/private/config", StateDir: "/tmp/private/state", Source: "external-test"}}
	p.target.candidate.CandidateID = "target"
	seedServerJournal(t, s, func(j *Journal) {
		j.RecentCommands = []lifecycle.CommandReceipt{receipt}
		launch := p.launch
		j.LaunchTarget = &launch
		j.Execution = &ExecutionIntent{OperationID: p.id, Kind: lifecycle.MethodRestartNow, RequestDigest: p.digest, CandidateID: "target", ConfigPath: p.launch.ConfigPath, StateDir: p.launch.StateDir}
		j.ManualStop = &ManualStop{OperationID: p.id, Kind: lifecycle.MethodRestartNow, Core: p.core, Command: receipt, ConfigPath: p.launch.ConfigPath, StateDir: p.launch.StateDir}
	})
	checks, stops, starts := 0, 0, 0
	s.testRestartPlanVerify = func(context.Context, *manualRestartPlan, bool) error { checks++; return nil }
	s.testRestartSourceEffect = func(context.Context, manualRestartPlan) error { stops++; return nil }
	s.testStartCandidate = func(context.Context, string) error {
		starts++
		return &fixturecoord.StartedUntracked{Cause: fixturecoord.ErrAbort}
	}
	s.runManualRestart(context.Background(), p)
	j := s.currentJournal()
	if checks != 3 || stops != 1 || starts != 1 || j.RecentCommands[0] != receipt || j.Execution == nil || j.ManualStop != nil || j.LaunchTarget.CandidateID != "target" {
		t.Fatalf("manual started continuation lost: %+v checks=%d stops=%d starts=%d", j, checks, stops, starts)
	}
	// Calling the actual worker again cannot pass its original immutable journal
	// plan: the one continuation has already consumed ManualStop.
	s.runManualRestart(context.Background(), p)
	if starts != 1 {
		t.Fatal("manual continuation launched twice")
	}
}

func TestFix1StartCorrelationUsesOnlyAcceptedExecution(t *testing.T) {
	if _, _, _, err := fixtureStartCorrelation(emptyJournal(), true); err == nil {
		t.Fatal("missing execution minted a fixture operation")
	}
	for _, kind := range []string{lifecycle.MethodStart, lifecycle.MethodRestartNow} {
		j := emptyJournal()
		j.Revision = 3
		receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("start-correlation"), State: lifecycle.CommandStateAccepted, AcceptedRevision: 2}
		j.Execution = &ExecutionIntent{OperationID: opA, Kind: kind, RequestDigest: receipt.RequestDigest}
		j.RecentCommands = []lifecycle.CommandReceipt{receipt}
		op, rev, ordinal, err := fixtureStartCorrelation(j, true)
		if err != nil || op != opA.String() || rev != 3 || ordinal != 1 {
			t.Fatalf("accepted %s correlation lost: %s %d %d %v", kind, op, rev, ordinal, err)
		}
		j.Execution.OperationID = ""
		if _, _, _, err := fixtureStartCorrelation(j, true); err == nil {
			t.Fatal("empty operation admitted")
		}
		j.Execution.OperationID = opA
		j.RecentCommands[0].State = lifecycle.CommandFailed
		if _, _, _, err := fixtureStartCorrelation(j, true); err == nil {
			t.Fatal("terminal receipt minted a new launch")
		}
	}
	if _, _, _, err := fixtureStartCorrelation(emptyJournal(), false); err != nil {
		t.Fatal("ordinary prior authority changed", err)
	}
}
