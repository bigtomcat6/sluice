//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
)

// Standalone file roots and injected host/client/transport only. These tests
// never call testOptions/ownedTestRoot, import ownership receipts or spawn.
func increment3Server(t *testing.T) *Server {
	t.Helper()
	h := newEngineHarness(t)
	s, err := NewServer(Options{Paths: h.paths, Build: engineTestBuild("manager"), Store: h.store, Now: func() time.Time { return h.now }, Test: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func increment3Policy(id lifecycle.OperationID, rev lifecycle.Revision) lifecycle.Request {
	return lifecycle.Request{V: 1, ID: id, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(rev), Payload: &lifecycle.SetAutoPolicyPayload{Enabled: false}}
}
func TestIncrement3JournalFactsBindActualCASAndContent(t *testing.T) {
	s := increment3Server(t)
	base := emptyJournal()
	base.Revision = 1
	if err := s.store.Save(0, base); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.journal = base
	s.mu.Unlock()
	seen := 0
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name != "journal.main.after_rename_before_dirsync" {
			return nil
		}
		seen++
		raw, err := os.ReadFile(s.store.path)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(f)
		var body map[string]any
		_ = json.Unmarshal(encoded, &body)
		if body["expected_revision"] != float64(1) || body["next_revision"] != float64(2) || body["content_sha256"] != hashBytesForEngineTest(raw) || body["request_digest"] != digestFor("journal-fixture") {
			t.Errorf("incomplete actual durable facts: %s", encoded)
		}
		return nil
	}
	_, _, err := s.engineCommit(fixtureAcceptEvent(s))
	if err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Fatalf("actual main boundary missing: %d", seen)
	}
}
func TestIncrement3StopAbortPreservesActualIntentAndNoReplay(t *testing.T) {
	for _, name := range []string{"engine.stop_if_idle.before_call", "engine.stop_if_idle.after_call"} {
		t.Run(name, func(t *testing.T) {
			h := newEngineHarness(t)
			config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
			target := targetRecord(t, "target", "source", config, state)
			source := sourceRecord(t, "source", target, config, state)
			op := scheduleJob(t, h, target, source)
			h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
			seen := 0
			h.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
				if f.Name == name {
					seen++
					return fixturecoord.ErrAbort
				}
				return nil
			}
			err := h.engine.Step(context.Background(), h.now)
			if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, ErrJournalIO) {
				t.Errorf("instrumentation outcome=%v", err)
			}
			want := 0
			if name == "engine.stop_if_idle.after_call" {
				want = 1
			}
			if seen != 1 || h.client.stopCalls != want {
				t.Errorf("owning boundary seen=%d stop calls=%d want=%d", seen, h.client.stopCalls, want)
			}
			j := h.current()
			if j.Job == nil || j.Job.OperationID != op || j.Job.State != StateStopRequested {
				t.Fatal("lost persisted stop intent")
			}
			h.advance(time.Second)
			_ = h.engine.Step(context.Background(), h.now)
			if h.client.stopCalls != want || h.host.StartCount() != 0 || h.host.force != 0 {
				t.Fatal("effect replay/launch/force after abort")
			}
		})
	}
}
func TestIncrement3AcceptedReplyDropUsesOriginalReceiptWithoutResubmit(t *testing.T) {
	s := increment3Server(t)
	request := increment3Policy(opA, 0)
	response := s.Handle(context.Background(), request)
	accepted := replyAccepted(t, response)
	before := s.currentJournal()
	sends := 0
	seen := 0
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name == "manager.reply.before_send" {
			seen++
			return fixturecoord.ErrDropReply
		}
		return nil
	}
	err := s.writeReply(context.Background(), request, response, func([]byte) error { sends++; return nil })
	if err != nil || sends != 0 || seen != 1 {
		t.Errorf("owning original reply was not dropped: err=%v sends=%d seen=%d", err, sends, seen)
	}
	status := replyStatus(t, s.Handle(context.Background(), statusRequest()))
	if len(status.RecentCommands) != 1 || status.RecentCommands[0].ID != request.ID || status.RecentCommands[0].RequestDigest != requestDigest(request) || status.RecentCommands[0].AcceptedRevision != accepted.AcceptedRevision {
		t.Fatal("original receipt lookup lost its exact identity")
	}
	if s.currentJournal().Revision != before.Revision {
		t.Fatal("lookup resubmitted the original command")
	}
	changed := increment3Policy(opA, before.Revision)
	if r := s.Handle(context.Background(), changed); r.Error == nil || r.Error.Code != lifecycle.CodeRequestIDConflict {
		t.Fatal("digest conflict lost")
	}
}
func TestIncrement3AbortedJournalFencesAlreadyAcceptedManualStart(t *testing.T) {
	s := increment3Server(t)
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("start"), State: lifecycle.CommandStateAccepted}
	seedServerJournal(t, s, func(j *Journal) {
		j.RecentCommands = []lifecycle.CommandReceipt{receipt}
		j.Execution = &ExecutionIntent{OperationID: opA, Kind: lifecycle.MethodStart, RequestDigest: receipt.RequestDigest, CandidateID: "target", ConfigPath: "/tmp/private/config", StateDir: "/tmp/private/state"}
	})
	original := s.currentJournal()
	next := cloneJournal(original)
	next.Revision++
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name == "journal.main.before_rename" {
			return fixturecoord.ErrAbort
		}
		return nil
	}
	if err := s.store.Save(original.Revision, next); !errors.Is(err, fixturecoord.ErrAbort) {
		t.Fatal(err)
	}
	effects := 0
	s.testStartCandidate = func(context.Context, string) error { effects++; return nil }
	s.runStart(context.Background(), opA, receipt.RequestDigest, "target", false)
	s.opts.ToolRunner = func(context.Context, ToolSpec) error { effects++; return nil }
	s.engine.stage = func(context.Context, string) (coreruntime.Candidate, error) {
		effects++
		return coreruntime.Candidate{}, nil
	}
	s.runTool(opA, receipt.RequestDigest, ToolSpec{})
	s.runPrepare(opA, receipt.RequestDigest, "/private/unused.app")
	if effects != 0 {
		t.Fatalf("already accepted workers entered %d effects after instrumentation abort", effects)
	}
	if s.currentJournal().Revision != original.Revision {
		t.Fatal("aborted instrumentation published a terminal outcome")
	}
}

func TestIncrement3LaunchAndActivationAbortKeepsActualEffects(t *testing.T) {
	for _, purpose := range []string{"target_launch", "target_activation", "restore_launch", "restore_activation"} {
		for _, phase := range []string{"before_call", "after_call"} {
			t.Run(purpose+"."+phase, func(t *testing.T) {
				h := newEngineHarness(t)
				config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", config, state)
				source := sourceRecord(t, "source", target, config, state)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				isRestore := purpose == "restore_launch" || purpose == "restore_activation"
				if isRestore {
					h.engine.host = &increment3RestoreHost{fakeEngineHost: h.host}
					h.started[op] = liveLifecycle(testIdentity('p'), h.current().PreviousVersion.Build, h.current().PreviousVersion.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				} else {
					h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				}
				seen := 0
				h.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
					if !fixturecoord.ValidateCheckpoint(f) {
						t.Errorf("incomplete actual fact: %+v", f)
					}
					if f.Name == "engine."+purpose+"."+phase {
						seen++
						return fixturecoord.ErrAbort
					}
					return nil
				}
				var err error
				for i := 0; i < 4 && seen == 0; i++ {
					h.advance(time.Second)
					err = h.engine.Step(context.Background(), h.now)
				}
				if seen != 1 || !errors.Is(err, fixturecoord.ErrAbort) {
					t.Fatalf("owning boundary not reached: seen=%d err=%v job=%+v", seen, err, h.current().Job)
				}
				starts, activations := h.host.StartCount(), h.client.activateCalls
				if purpose == "target_launch" {
					want := 0
					if phase == "after_call" {
						want = 1
					}
					if starts != want {
						t.Fatalf("start calls=%d want=%d", starts, want)
					}
				}
				if purpose == "restore_launch" {
					want := 1
					if phase == "after_call" {
						want = 2
					}
					if starts != want {
						t.Fatalf("restore start calls=%d want=%d", starts, want)
					}
				}
				if purpose == "target_activation" || purpose == "restore_activation" {
					want := 0
					if phase == "after_call" {
						want = 1
					}
					if activations != want {
						t.Fatalf("activate calls=%d want=%d", activations, want)
					}
				}
				if phase == "after_call" && (purpose == "target_launch" || purpose == "restore_launch") && h.engine.ownership[op].PID == 0 {
					t.Fatal("successful original creation ownership erased")
				}
				if isTerminalJob(h.current().Job.State) {
					t.Fatal("instrumentation abort forged terminal outcome")
				}
				h.advance(time.Second)
				_ = h.engine.Step(context.Background(), h.now)
				if h.host.StartCount() != starts || h.client.activateCalls != activations || h.host.force != 0 {
					t.Fatal("effect replay after sticky abort")
				}
			})
		}
	}
}

type increment3RestoreHost struct {
	*fakeEngineHost
	calls int
}

func (h *increment3RestoreHost) Start(ctx context.Context, spec LaunchSpec) (ChildIdentity, error) {
	h.calls++
	if h.calls == 1 {
		h.fakeEngineHost.startErr = ErrProcessNotVerified
	} else {
		h.fakeEngineHost.startErr = nil
	}
	return h.fakeEngineHost.Start(ctx, spec)
}
func TestIncrement3AcceptedReplyFactsAndChannelFailureAreDistinct(t *testing.T) {
	s := increment3Server(t)
	req := increment3Policy(opA, 0)
	response := s.Handle(context.Background(), req)
	accepted := replyAccepted(t, response)
	original := s.currentJournal()
	seen := 0
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		seen++
		if !fixturecoord.ValidateCheckpoint(f) || f.OperationID != req.ID.String() || f.ExpectedRevision != uint64(accepted.AcceptedRevision) || f.RequestDigest != requestDigest(req) || f.ContentSHA256 != fixtureContent(response) {
			t.Errorf("wrong original accepted receipt facts: %+v", f)
		}
		return fixturecoord.ErrAbort
	}
	sends := 0
	err := s.writeReply(context.Background(), req, response, func([]byte) error { sends++; return nil })
	if !errors.Is(err, fixturecoord.ErrAbort) || sends != 0 || seen != 1 {
		t.Fatal("channel failure became success/drop")
	}
	if s.store.fixtureFence() == nil || s.currentJournal().Revision != original.Revision {
		t.Fatal("reply abort lost sticky fence/original intent")
	}
	if s.Handle(context.Background(), statusRequest()).Error != nil {
		t.Fatal("readonly lookup stopped")
	}
}
func TestIncrement3PublicationBudgetExpiresAsFixtureAbort(t *testing.T) {
	s := increment3Server(t)
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		t.Fatal("expired budget entered hook")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := s.commitContext(ctx, fixtureAcceptEvent(s))
	if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, ErrJournalIO) {
		t.Fatal(err)
	}
	if s.currentJournal().Revision != 0 {
		t.Fatal("expired checkpoint published clean success")
	}
}

func TestIncrement3ManualRestartContinuationsRespectSharedAbort(t *testing.T) {
	for _, phase := range []string{"prestop", "postexit", "prelaunch"} {
		t.Run(phase, func(t *testing.T) {
			s := increment3Server(t)
			receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("manual-fence"), State: lifecycle.CommandStateAccepted}
			p := manualRestartPlan{id: opA, digest: receipt.RequestDigest, core: testIdentity('m'), launch: lifecycle.LaunchTarget{CandidateID: "source", ConfigPath: "/tmp/private/config", StateDir: "/tmp/private/state", Source: "external-test"}}
			p.target.candidate.CandidateID = "target"
			seedServerJournal(t, s, func(j *Journal) {
				j.RecentCommands = []lifecycle.CommandReceipt{receipt}
				launch := p.launch
				j.LaunchTarget = &launch
				j.Execution = &ExecutionIntent{OperationID: p.id, Kind: lifecycle.MethodRestartNow, RequestDigest: p.digest, CandidateID: "target", ConfigPath: p.launch.ConfigPath, StateDir: p.launch.StateDir}
				j.ManualStop = &ManualStop{OperationID: p.id, Kind: lifecycle.MethodRestartNow, Core: p.core, Command: receipt, ConfigPath: p.launch.ConfigPath, StateDir: p.launch.StateDir}
			})
			checks, stops, starts, aborts := 0, 0, 0, 0
			s.testRestartPlanVerify = func(context.Context, *manualRestartPlan, bool) error { checks++; return nil }
			s.testRestartSourceEffect = func(context.Context, manualRestartPlan) error { stops++; return nil }
			s.testStartCandidate = func(context.Context, string) error { starts++; return nil }
			s.testRestartBoundary = func(name string) {
				if name == phase {
					aborts++
					s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error { return fixturecoord.ErrAbort }
					err := s.store.fixtureEffect(context.Background(), s.currentJournal(), p.id.String(), "manual_launch", true, p.target.candidate.Build)
					if !errors.Is(err, fixturecoord.ErrAbort) {
						t.Error(err)
					}
				}
			}
			s.runManualRestart(context.Background(), p)
			wantStop := 0
			if phase != "prestop" {
				wantStop = 1
			}
			if aborts != 1 || stops != wantStop || starts != 0 || checks == 0 {
				t.Fatalf("continuation crossed abort: checks=%d stop=%d start=%d abort=%d", checks, stops, starts, aborts)
			}
			j := s.currentJournal()
			if len(j.RecentCommands) != 1 || j.RecentCommands[0].State != lifecycle.CommandStateAccepted || j.Execution == nil {
				t.Fatal("manual abort forged terminal outcome")
			}
			s.runManualRestart(context.Background(), p)
			if starts != 0 || stops != wantStop {
				t.Fatal("manual continuation replayed")
			}
		})
	}
}
func TestIncrement3EffectWaitDoesNotBlockReadonlyStatus(t *testing.T) {
	s := increment3Server(t)
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		close(entered)
		<-release
		return fixturecoord.ErrAbort
	}
	go func() {
		done <- s.store.fixtureEffect(context.Background(), Journal{Revision: 1}, opA.String(), "target_launch", true, "fixed-target")
	}()
	<-entered
	status := make(chan lifecycle.Reply, 1)
	go func() { status <- s.Handle(context.Background(), statusRequest()) }()
	select {
	case r := <-status:
		if r.Error != nil {
			t.Error(r.Error)
		}
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("status waited on effect checkpoint")
	}
	close(release)
	if !errors.Is(<-done, fixturecoord.ErrAbort) {
		t.Fatal("missing typed abort")
	}
}

// Both owner budgets are exercised through real engine Steps and actual fake
// activation state changes. No process/HTTP/OS identity boundary is entered.
type increment3Fix1ActivationClient struct {
	*fakeCoreClient
	after func(context.Context)
}

func (c increment3Fix1ActivationClient) Activate(ctx context.Context, op lifecycle.OperationID) error {
	if err := c.fakeCoreClient.Activate(ctx, op); err != nil {
		return err
	}
	c.after(ctx)
	return nil
}
func TestIncrement3Fix1ActivationOwnersShareRemainingPrivateBudget(t *testing.T) {
	for _, restore := range []bool{false, true} {
		for _, earlier := range []bool{false, true} {
			name := "target"
			if restore {
				name = "restore"
			}
			if earlier {
				name += "/earlier_caller"
			} else {
				name += "/private_pair"
			}
			t.Run(name, func(t *testing.T) {
				h := newEngineHarness(t)
				config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", config, state)
				source := sourceRecord(t, "source", target, config, state)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				purpose := "target_activation"
				if restore {
					purpose = "restore_activation"
					h.engine.host = &increment3RestoreHost{fakeEngineHost: h.host}
					previous := h.current().PreviousVersion
					h.started[op] = liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				} else {
					h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				}
				caller := context.Background()
				var cancel context.CancelFunc = func() {}
				var earlierDeadline time.Time
				if earlier {
					// Keep the caller deadline distinct and earlier than the fake
					// attempt deadline, but do not race test setup against a short
					// wall-clock deadline. The activation owner cancels explicitly
					// below to model the caller terminating the in-flight call.
					earlierDeadline = time.Now().Add(time.Hour)
					caller, cancel = context.WithDeadline(caller, earlierDeadline)
				}
				defer cancel()
				before, after := 0, 0
				var checkpointCtx context.Context
				h.store.fixtureHook = func(ctx context.Context, f fixturecoord.CheckpointFact) error {
					if f.Name == "engine."+purpose+".before_call" {
						before++
						checkpointCtx = ctx
					}
					if f.Name == "engine."+purpose+".after_call" {
						after++
					}
					return nil
				}
				wrapper := increment3Fix1ActivationClient{h.client, func(ctx context.Context) {
					deadline, ok := ctx.Deadline()
					if !ok {
						t.Error("native activation lost original attempt context")
					}
					if earlier {
						if !deadline.Equal(earlierDeadline) {
							t.Error("earlier caller deadline did not win")
						}
						cancel()
						<-ctx.Done()
					} else {
						if time.Until(deadline) <= fixturecoord.Budget {
							t.Error("private pair budget shortened native Activate's existing context")
						}
						if checkpointCtx == nil {
							t.Error("activation checkpoint context unavailable")
							return
						}
						// Wait for the exact private pair budget object used by the
						// surrounding effect pair; a fixed sleep raced timer delivery.
						<-checkpointCtx.Done()
					}
				}}
				h.engine.newClient = func(string, string, lifecycle.Identity) (coreLifecycleClient, error) { return wrapper, nil }
				var err error
				for i := 0; i < 4 && h.client.activateCalls == 0; i++ {
					h.advance(time.Second)
					err = h.engine.Step(caller, h.now)
				}
				if h.client.activateCalls != 1 || before != 1 {
					t.Fatalf("activation owner not reached: calls=%d before=%d err=%v", h.client.activateCalls, before, err)
				}
				if !errors.Is(err, fixturecoord.ErrAbort) || after != 0 {
					t.Errorf("expired pair allowed completion: err=%v after-hooks=%d", err, after)
				}
				lc, _ := h.lifecycle()
				if lc.ActivatedOperationID == nil || *lc.ActivatedOperationID != op {
					t.Fatal("actual successful activation was erased")
				}
				j := h.current()
				if isTerminalJob(j.Job.State) || j.Job.Activation.Reached {
					t.Error("expired pair published clean terminal/activation success")
				}
				starts := h.host.StartCount()
				h.advance(time.Second)
				_ = h.engine.Step(context.Background(), h.now)
				if h.client.activateCalls != 1 || h.host.StartCount() != starts || h.host.force != 0 {
					t.Error("activation/restore replayed after abort")
				}
			})
		}
	}
}
func TestIncrement3Fix1FinalJournalHookCancellationCannotCleanSave(t *testing.T) {
	s := increment3Server(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := 0
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name == "journal.main.after_marker_clear" {
			last++
			cancel()
		}
		return nil
	}
	_, _, err := s.commitContext(ctx, fixtureAcceptEvent(s))
	if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, ErrJournalIO) || last != 1 {
		t.Errorf("final boundary cancellation became clean publication: %v last=%d", err, last)
	}
	raw, readErr := os.ReadFile(s.store.path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	var physical Journal
	if json.Unmarshal(raw, &physical) != nil || physical.Revision != 1 {
		t.Fatal("actual durable main publication lost")
	}
	if s.currentJournal().Revision != 0 {
		t.Error("canceled final Save published clean memory success")
	}
	if s.store.fixtureFence() == nil {
		t.Error("final cancellation was not sticky")
	}
	if s.Handle(context.Background(), statusRequest()).Error != nil {
		t.Fatal("readonly status lost")
	}
}
func TestIncrement3Fix1ExpiredBeforeEffectCannotUseLiveCaller(t *testing.T) {
	h := newEngineHarness(t)
	config, state := filepath.Join(t.TempDir(), "config"), filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", config, state)
	source := sourceRecord(t, "source", target, config, state)
	scheduleJob(t, h, target, source)
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
	caller := context.Background()
	seen := 0
	h.store.fixtureHook = func(ctx context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name == "engine.stop_if_idle.before_call" {
			seen++
			// Wait for the exact checkpoint budget to expire. Sleeping a fixed
			// duration left a timer-scheduling race under load: the timer callback
			// could be late enough that the boundary still looked live.
			<-ctx.Done()
		}
		return nil
	}
	err := h.engine.Step(caller, h.now)
	if !errors.Is(err, fixturecoord.ErrAbort) || seen != 1 {
		t.Fatalf("missing expired checkpoint: %v seen=%d", err, seen)
	}
	if caller.Err() != nil || h.client.stopCalls != 0 {
		t.Errorf("expired checkpoint entered %d effects with still-live caller", h.client.stopCalls)
	}
	if h.current().Job.State != StateStopRequested {
		t.Fatal("lost persisted stop intent")
	}
}
func TestIncrement3Fix1CanceledReplyHookIsAbortRatherThanExpectedDrop(t *testing.T) {
	s := increment3Server(t)
	req := increment3Policy(opA, 0)
	response := s.Handle(context.Background(), req)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		cancel()
		return fixturecoord.ErrDropReply
	}
	sends := 0
	err := s.writeReply(ctx, req, response, func([]byte) error { sends++; return nil })
	if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, fixturecoord.ErrDropReply) || sends != 0 || s.store.fixtureFence() == nil {
		t.Errorf("canceled drop admitted: %v sends=%d", err, sends)
	}
}
func TestIncrement3Fix1NormalJournalIgnoresFixtureOnlyCancellation(t *testing.T) {
	s := increment3Server(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	j := emptyJournal()
	j.Revision = 1
	if err := s.store.saveContext(ctx, 0, j); err != nil {
		t.Fatalf("ordinary durable I/O acquired fixture cancellation: %v", err)
	}
	physical, err := s.store.Load()
	if err != nil || physical.Revision != 1 {
		t.Fatal("normal publication semantics changed", err)
	}
}
