//go:build darwin

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func TestManagerForceStopRetryOnlyAfterProvenNonExecution(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	facts, restartCandidate := bindOwnedRestartProof(t, server, id)
	core := facts.Identity
	stopID := lifecycle.OperationID("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	replyAccepted(t, server.Handle(ctx, restartRequest(stopID, server.currentJournal().Revision, core, restartCandidate)))
	waitFor(t, 3*time.Second, func() bool { _, ok := opts.Host.StopElapsed(stopID, core); return ok })
	busyStop := server.Handle(ctx, stopRequest(lifecycle.OperationID("fafafafafafafafafafafafafafafafa"), 2, core))
	if busyStop.Error == nil || busyStop.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("new stop during manual reservation = %+v", busyStop.Error)
	}
	clock.Advance(36 * time.Second)

	checkErr := errors.New("try_wait failed")
	opts.Host.setCheckChild(func() error { return checkErr })
	accepted := replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("abababababababababababababababab"), 2, core, stopID)))
	if accepted.AcceptedRevision != 3 {
		t.Fatalf("accepted revision = %d", accepted.AcceptedRevision)
	}
	waitFor(t, 3*time.Second, func() bool {
		journal, err := store.Load()
		return err == nil && journal.ManualStop != nil && journal.ManualStop.ForceAttempt != nil &&
			journal.ManualStop.ForceAttempt.Receipt.State == lifecycle.CommandFailed &&
			journal.ManualStop.ForceAttempt.NotSent && journal.Revision == 4
	})
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("pre-signal check failure sent a signal")
	}
	blocked := replyStatus(t, server.Handle(ctx, statusRequest()))
	if blocked.ManualStop == nil || blocked.ManualStop.Force.Kind != lifecycle.ForceBlocked || blocked.ManualStop.Force.Code != lifecycle.CodeIO {
		t.Fatalf("blocked force status = %+v", blocked.ManualStop)
	}
	// Identical replay returns the original acceptance, never a new effect.
	replay := replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("abababababababababababababababab"), 2, core, stopID)))
	if replay.AcceptedRevision != accepted.AcceptedRevision {
		t.Fatalf("replay accepted revision = %d", replay.AcceptedRevision)
	}
	old := server.Handle(ctx, forceRequest(lifecycle.OperationID("cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"), 2, core, stopID))
	if old.Error == nil || old.Error.Code != lifecycle.CodeRevisionConflict {
		t.Fatalf("old revision = %+v", old.Error)
	}
	stillBlocked := server.Handle(ctx, forceRequest(lifecycle.OperationID("90909090909090909090909090909090"), 4, core, stopID))
	if stillBlocked.Error == nil || stillBlocked.Error.Code != lifecycle.CodeIO {
		t.Fatalf("blocked retry was accepted = %+v", stillBlocked.Error)
	}
	busyAfterUnsent := server.Handle(ctx, stopRequest(lifecycle.OperationID("91919191919191919191919191919191"), 4, core))
	if busyAfterUnsent.Error == nil || busyAfterUnsent.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("new stop after unsent force = %+v", busyAfterUnsent.Error)
	}
	opts.Host.setCheckChild(nil)
	eligible := replyStatus(t, server.Handle(ctx, statusRequest()))
	if eligible.ManualStop == nil || eligible.ManualStop.Force.Kind != lifecycle.ForceEligible {
		t.Fatalf("revalidated force = %+v", eligible.ManualStop)
	}
	replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"), 4, core, stopID)))
	waitFor(t, 3*time.Second, func() bool { return opts.Host.ForceSignalCount() == 1 })
	forceID := lifecycle.OperationID("cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd")
	waitFor(t, 3*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == forceID && receipt.State == lifecycle.CommandCompleted &&
				receipt.ResultCode == lifecycle.ResultCoreForceSent {
				return true
			}
		}
		return false
	})
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.ManualStop != nil && journal.ManualStop.ForceAttempt != nil &&
		(journal.ManualStop.ForceAttempt.NotSent || journal.ManualStop.ForceAttempt.Receipt.State != lifecycle.CommandCompleted) {
		t.Fatalf("force terminal marker = %+v", journal.ManualStop)
	}
	waitFor(t, 3*time.Second, func() bool {
		observation, err := opts.Host.Observe(ctx)
		return err == nil && observation.State == ObservationExited && observation.Verified &&
			observation.Identity != nil && *observation.Identity == core
	})
	if opts.Host.StartCount() != 1 {
		t.Fatalf("restart continuation ran after force: starts=%d", opts.Host.StartCount())
	}
}

func TestManualRestartCheckErrorAbortsContinuation(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	facts, restartCandidate := bindOwnedRestartProof(t, server, id)
	core := facts.Identity
	opts.Host.setCheckChild(func() error { return errors.New("check failed") })
	stopID := lifecycle.OperationID("78787878787878787878787878787878")
	replyAccepted(t, server.Handle(ctx, restartRequest(stopID, server.currentJournal().Revision, core, restartCandidate)))
	waitFor(t, 3*time.Second, func() bool {
		journal, err := store.Load()
		return err == nil && journal.ManualStop != nil && journal.ManualStop.RestartAborted &&
			journal.ManualStop.Command.ResultCode == lifecycle.ResultCoreRestartAborted
	})
	if opts.Host.StartCount() != 1 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("restart failure effects: starts=%d signals=%d", opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
	opts.Host.setCheckChild(nil)
	clock.Advance(40 * time.Second)
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	force := server.Handle(ctx, forceRequest(lifecycle.OperationID("89898989898989898989898989898989"), journal.Revision, core, stopID))
	if force.Error == nil || force.Error.Code != lifecycle.CodeCoreStopUnverified {
		t.Fatalf("force without graceful signal = %+v", force.Error)
	}
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("restart failure acquired force authority")
	}
}

func TestManualStopAndRestartTerminalReceipts(t *testing.T) {
	t.Run("stop exit completes without blocking status or matching force", func(t *testing.T) {
		clock := newFakeClock(time.Unix(1700000000, 0))
		opts := testOptions(t, clock)
		waiting := make(chan struct{})
		release := make(chan struct{})
		opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) {
			close(waiting)
			<-release
			return 0, nil
		}
		server, store := newTestServer(t, opts)
		ctx := context.Background()
		id := startReadyCore(t, ctx, opts.Host)
		facts := bindTestCoreFacts(t, opts.Host, id)
		core := facts.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
		stopID := lifecycle.OperationID("1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a")
		replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
		<-waiting
		if status := replyStatus(t, server.Handle(ctx, statusRequest())); status.Revision != 1 {
			t.Fatalf("status blocked or changed revision: %d", status.Revision)
		}
		clock.Advance(35 * time.Second)
		if status := replyStatus(t, server.Handle(ctx, statusRequest())); status.ManualStop == nil || status.ManualStop.Force.Kind != lifecycle.ForceEligible {
			t.Fatalf("matching force was blocked by stop wait: %+v", status.ManualStop)
		}
		close(release)
		waitFor(t, 3*time.Second, func() bool {
			journal, err := store.Load()
			if err != nil {
				return false
			}
			for _, receipt := range journal.RecentCommands {
				if receipt.ID == stopID && receipt.State == lifecycle.CommandCompleted && receipt.ResultCode == ResultCoreStopRequested {
					return true
				}
			}
			return false
		})
	})

	t.Run("stop timeout keeps live manual ownership", func(t *testing.T) {
		clock := newFakeClock(time.Unix(1700000000, 0))
		opts := testOptions(t, clock)
		opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) {
			return 0, context.DeadlineExceeded
		}
		server, store := newTestServer(t, opts)
		ctx := context.Background()
		id := startReadyCore(t, ctx, opts.Host)
		facts := bindTestCoreFacts(t, opts.Host, id)
		core := facts.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
		stopID := lifecycle.OperationID("2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b")
		replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
		waitFor(t, 3*time.Second, func() bool {
			journal, err := store.Load()
			if err != nil {
				return false
			}
			for _, receipt := range journal.RecentCommands {
				if receipt.ID == stopID && receipt.State == lifecycle.CommandFailed && receipt.ResultCode == ResultCoreStopTimeout {
					return networkStopPreserved(journal.ManualStop, stopID, core)
				}
			}
			return false
		})
		clock.Advance(40 * time.Second)
		status := replyStatus(t, server.Handle(ctx, statusRequest()))
		if status.ManualStop == nil || status.ManualStop.Force.Kind != lifecycle.ForceEligible || status.ManualStop.StopElapsedMS == nil {
			t.Fatalf("timeout lost force context: %+v", status.ManualStop)
		}
	})

	t.Run("restart waits independently aborts on timeout and starts once on success", func(t *testing.T) {
		for _, timeout := range []bool{false, true} {
			name := "success"
			if timeout {
				name = "timeout"
			}
			t.Run(name, func(t *testing.T) {
				clock := newFakeClock(time.Unix(1700000000, 0))
				opts := testOptions(t, clock)
				opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) {
					if timeout {
						return 0, context.DeadlineExceeded
					}
					return 0, nil
				}
				server, store := newTestServer(t, opts)
				var starts atomic.Int32
				server.testStartCandidate = func(context.Context, string) error {
					starts.Add(1)
					return nil
				}
				ctx := context.Background()
				id := startReadyCore(t, ctx, opts.Host)
				facts, restartCandidate := bindOwnedRestartProof(t, server, id)
				core := facts.Identity
				t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
				server.testAfterRestartExit = func() {
					server.reconcileOnce()
					journal := server.currentJournal()
					if !timeout && (journal.ManualStop == nil || journal.Execution == nil) {
						t.Errorf("reconciler cleared a live restart: manual=%+v execution=%+v", journal.ManualStop, journal.Execution)
					}
				}
				restartID := lifecycle.OperationID("3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c")
				replyAccepted(t, server.Handle(ctx, restartRequest(restartID, server.currentJournal().Revision, core, restartCandidate)))
				waitFor(t, 3*time.Second, func() bool {
					journal, err := store.Load()
					return err == nil && journal.ManualStop != nil && journal.ManualStop.RestartAborted == timeout
				})
				if timeout {
					if starts.Load() != 0 {
						t.Fatal("timed-out restart started a successor")
					}
					journal, err := store.Load()
					if err != nil {
						t.Fatal(err)
					}
					if journal.ManualStop.Command.ResultCode != ResultCoreRestartTimeout || journal.Execution != nil {
						t.Fatalf("timeout abort = %+v execution=%+v", journal.ManualStop, journal.Execution)
					}
				} else {
					waitFor(t, 3*time.Second, func() bool {
						journal, err := store.Load()
						if err != nil {
							return false
						}
						for _, receipt := range journal.RecentCommands {
							if receipt.ID == restartID && receipt.State == lifecycle.CommandCompleted {
								return starts.Load() == 1 && journal.Execution == nil
							}
						}
						return false
					})
				}
			})
		}
	})
}

func networkStopPreserved(manual *ManualStop, id lifecycle.OperationID, core lifecycle.Identity) bool {
	return manual != nil && manual.OperationID == id && manual.Core == core && !manual.Recovered
}

func TestRestartCompletionArbitrationAtomic(t *testing.T) {
	t.Run("force accepted before completion decision never spawns", func(t *testing.T) {
		clock := newFakeClock(time.Unix(1700000000, 0))
		opts := testOptions(t, clock)
		opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { return 0, nil }
		server, store := newTestServer(t, opts)
		var starts atomic.Int32
		server.testStartCandidate = func(context.Context, string) error { starts.Add(1); return nil }
		id := startReadyCore(t, context.Background(), opts.Host)
		facts, restartCandidate := bindOwnedRestartProof(t, server, id)
		core := facts.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
		restartID := lifecycle.OperationID("11112222333344445555666677778888")
		forceID := lifecycle.OperationID("88887777666655554444333322221111")
		server.testAfterRestartExit = func() {
			pending := server.currentJournal()
			if pending.Execution == nil || pending.Execution.Kind != lifecycle.MethodRestartNow ||
				pending.Execution.CandidateID != restartCandidate {
				t.Fatalf("restart execution intent = %+v", pending.Execution)
			}
			clock.Advance(36 * time.Second)
			force := server.Handle(context.Background(), forceRequest(forceID, pending.Revision, core, restartID))
			replyAccepted(t, force)
		}
		replyAccepted(t, server.Handle(context.Background(), restartRequest(restartID, server.currentJournal().Revision, core, restartCandidate)))
		waitFor(t, 3*time.Second, func() bool {
			journal, err := store.Load()
			return err == nil && journal.ManualStop != nil && journal.ManualStop.RestartAborted
		})
		if starts.Load() != 0 {
			t.Fatalf("aborted restart spawned %d successors", starts.Load())
		}
	})

	t.Run("failed completion persistence never spawns", func(t *testing.T) {
		clock := newFakeClock(time.Unix(1700000000, 0))
		opts := testOptions(t, clock)
		opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { return 0, nil }
		server, store := newTestServer(t, opts)
		var starts atomic.Int32
		server.testStartCandidate = func(context.Context, string) error { starts.Add(1); return nil }
		id := startReadyCore(t, context.Background(), opts.Host)
		facts, restartCandidate := bindOwnedRestartProof(t, server, id)
		core := facts.Identity
		t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
		restoreWrite := journalWrite
		hookEntered := make(chan struct{})
		server.testAfterRestartExit = func() {
			journalWrite = func(file *os.File, raw []byte) (int, error) {
				journalWrite = restoreWrite
				return 0, errors.New("synthetic completion persistence failure")
			}
			close(hookEntered)
		}
		restartID := lifecycle.OperationID("aaaa1111bbbb2222cccc3333dddd4444")
		replyAccepted(t, server.Handle(context.Background(), restartRequest(restartID, server.currentJournal().Revision, core, restartCandidate)))
		select {
		case <-hookEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("completion hook not reached")
		}
		_ = server.Close()
		if err := server.WaitWorkers(context.Background()); err != nil {
			t.Fatal(err)
		}
		journalWrite = restoreWrite
		if starts.Load() != 0 {
			t.Fatalf("failed completion persistence spawned %d successors", starts.Load())
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.ManualStop == nil || journal.ManualStop.OperationID != restartID {
			t.Fatalf("completion failure lost manual ownership: %+v", journal.ManualStop)
		}
	})
}

func TestExternalVerifiedCoreManualRestartContinuesAfterBoundedExit(t *testing.T) {
	paths, _ := actualRuntimeRoot(t)
	router := buildActualRouter(t)
	candidate := stageCustomRestartProof(t, router, paths)
	stateDir := filepath.Join(t.TempDir(), "external-restart-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken),
		[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dataAddr := dataListener.Addr().String()
	_ = dataListener.Close()
	identity := lifecycle.Identity{PID: 6262, StartedAt: 1700000000002}
	externalBuild := candidate.Build
	var configPath string
	var external *httptest.Server
	external = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == coreLifecyclePath {
			_ = json.NewEncoder(w).Encode(lifecycle.CoreLifecycle{
				Protocol: lifecycle.CoreProtocolVersion, Identity: identity, Build: externalBuild,
				Formats: actualFormats(), ControlContract: lifecycle.ControlContract{
					Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
				},
				LaunchFingerprint: lifecycle.LaunchFingerprint(externalBuild.BinarySHA256, externalBuild, actualFormats(), configPath, stateDir),
				GateView:          lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
				Capabilities:      []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
			})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/core/shutdown" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"state":"draining","inflight":0}`)
		go func() {
			time.Sleep(30 * time.Millisecond)
			external.Close()
			_ = os.Remove(filepath.Join(paths.Root, platform.TestInstanceName))
		}()
	}))
	controlAddr := external.Listener.Addr().String()
	configPath = filepath.Join(t.TempDir(), "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) + "\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	instance := platform.Instance{
		PID: int(identity.PID), StartedAt: identity.StartedAt, Version: "1.0.0",
		Commit: strings.Repeat("b", 40), ControlAddr: controlAddr, DataAddr: dataAddr,
		StateDir: stateDir, Test: true,
	}
	cleanup, err := platform.WriteTestInstance(paths.Root, instance)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, store := newTestServer(t, opts)
	stoppedBoundary := make(chan string, 1)
	server.testAfterRestartExit = func() {
		journal := server.currentJournal()
		candidate := ""
		if journal.LaunchTarget != nil {
			candidate = journal.LaunchTarget.CandidateID
		}
		stoppedBoundary <- candidate
	}
	started := make(chan string, 1)
	server.testStartCandidate = func(_ context.Context, candidate string) error {
		journal := server.currentJournal()
		if journal.LaunchTarget == nil || journal.LaunchTarget.CandidateID != candidate ||
			journal.LaunchTarget.ConfigPath != configPath || journal.LaunchTarget.StateDir != stateDir {
			return fmt.Errorf("restart effect saw stale target: %+v candidate=%q", journal.LaunchTarget, candidate)
		}
		started <- candidate
		return nil
	}
	ctx := context.Background()
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("efefefefefefefefefefefefefefefef"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0), ExpectedCore: &identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: configPath, StateDir: stateDir, Source: "external-test", CandidateID: candidate.CandidateID,
		},
	}))
	restartID := lifecycle.OperationID("a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1")
	replyAccepted(t, server.Handle(ctx, restartRequest(restartID, 1, identity, candidate.CandidateID)))
	select {
	case gotCandidate := <-stoppedBoundary:
		if gotCandidate != candidate.CandidateID {
			t.Fatalf("restart target changed before the stopped boundary: %q", gotCandidate)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("external restart did not reach the stopped boundary")
	}
	select {
	case gotCandidate := <-started:
		if gotCandidate != candidate.CandidateID {
			t.Fatalf("restart candidate=%q", gotCandidate)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("external restart did not continue after confirmed exit")
	}
	waitFor(t, 5*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == restartID && receipt.State == lifecycle.CommandCompleted {
				return true
			}
		}
		return false
	})
}

func TestManagedRestartSamePathCandidateTransitionsAtStoppedBoundary(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { return 0, nil }
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	source := stagePolicyCandidate(t, restartProofRouter(t), opts.Paths, strings.Repeat("a", 40), lifecycle.Pairing{})
	successor := stagePolicyCandidate(t, restartProofRouter(t), opts.Paths, strings.Repeat("b", 40), lifecycle.Pairing{SourceBuildID: source.Build.BuildID, Evidence: "verified-pair"})
	fixture := newPolicyCoreFixture(t, opts.Paths, source.Build)
	fixture.identity = lifecycle.Identity{PID: id.PID, StartedAt: id.StartedAt + 1000}
	core := fixture.identity
	configPath, stateDir := fixture.configPath, fixture.stateDir
	facts, err := ReadCoreFacts(ctx, configPath, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := opts.Host.BindCoreFacts(id, facts); err != nil {
		t.Fatal(err)
	}
	commitPolicyTarget(t, server, fixture.launchTarget(source))

	stopped := make(chan lifecycle.LaunchTarget, 1)
	server.testAfterRestartExit = func() {
		journal := server.currentJournal()
		if journal.LaunchTarget == nil {
			stopped <- lifecycle.LaunchTarget{}
			return
		}
		stopped <- *journal.LaunchTarget
	}
	started := make(chan lifecycle.LaunchTarget, 1)
	server.testStartCandidate = func(_ context.Context, candidate string) error {
		if candidate != successor.CandidateID {
			return fmt.Errorf("restart candidate = %q", candidate)
		}
		journal := server.currentJournal()
		if journal.LaunchTarget == nil {
			return fmt.Errorf("restart effect saw no target")
		}
		started <- *journal.LaunchTarget
		return nil
	}
	restartID := lifecycle.OperationID("d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1")
	reply := server.Handle(ctx, restartRequest(restartID, server.currentJournal().Revision, core, successor.CandidateID))
	if reply.Error != nil {
		t.Fatalf("restart admission = %+v; observation=%+v", reply.Error, opts.Host.LiveObservation())
	}
	replyAccepted(t, reply)
	// The effect runs in a background worker that re-verifies both frozen
	// candidates. A loaded host (the sharded fast suite runs several supervisor
	// shards and real Core fixtures at once) must not turn that bounded wall
	// clock into a failure.
	const effectWait = 20 * time.Second
	select {
	case target := <-stopped:
		if target.CandidateID != source.CandidateID || target.ConfigPath != configPath || target.StateDir != stateDir {
			t.Fatalf("target changed before the stopped boundary: %+v", target)
		}
	case <-time.After(effectWait):
		t.Fatalf("restart did not reach the stopped boundary: observation=%+v receipts=%+v", opts.Host.LiveObservation(), server.currentJournal().RecentCommands)
	}
	select {
	case target := <-started:
		if target.CandidateID != successor.CandidateID || target.ConfigPath != configPath || target.StateDir != stateDir {
			t.Fatalf("restart effect target = %+v", target)
		}
	case <-time.After(effectWait):
		t.Fatalf("restart did not start the approved successor: observation=%+v receipts=%+v", opts.Host.LiveObservation(), server.currentJournal().RecentCommands)
	}
	waitFor(t, effectWait, func() bool {
		journal, loadErr := store.Load()
		if loadErr != nil {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == restartID && receipt.State == lifecycle.CommandCompleted {
				return journal.LaunchTarget != nil && journal.LaunchTarget.CandidateID == successor.CandidateID
			}
		}
		return false
	})
}
