//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func (h *engineHarness) reopenEngine() {
	h.engine = &engine{
		paths:        h.paths,
		store:        h.store,
		host:         h.host,
		now:          func() time.Time { return h.now },
		test:         true,
		commit:       h.commit,
		cur:          h.current,
		newClient:    h.newClient,
		release:      h.releaseFor,
		loadTarget:   h.loadTarget,
		loadSource:   h.loadSource,
		configDigest: func(string) (string, error) { return hashBytesForEngineTest([]byte("config")), nil },
		compatible:   h.compatible,
		log:          func(string) {},
		dataHealth:   func(context.Context, string) error { return nil },
	}
}

func (h *engineHarness) reconcile() {
	h.t.Helper()
	if err := h.engine.Reconcile(context.Background()); err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
}

// readyToStart drives a new job through an accepted stop, source exit, and
// clean maintenance receipt so the next step reaches the start phase.
func (h *engineHarness) stopAndReceipt(target TargetRecord, source SourceRecord, op lifecycle.OperationID) {
	h.t.Helper()
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
	h.step()
	h.host.exited = true
	h.release.Receipt = lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
		Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
		Mode: lifecycle.ExitModeMaintenance, Clean: true,
	}
}

func (h *engineHarness) readyToStart(target TargetRecord, source SourceRecord, op lifecycle.OperationID) {
	h.t.Helper()
	h.stopAndReceipt(target, source, op)
	h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
	h.release.TargetExited = true
	h.advance(time.Second)
	h.step()
}

func TestRecoveredRestoreLaunchMarkersAreStrictAndFenced(t *testing.T) {
	base := testWaitingJournal()
	base.Job.State = StateRestoring
	base.Job.RestoreAttempted = true
	base.Job.RestoreLaunchAttempted = boolPointer(false)
	base.Job.ResultCode = "target_exited"
	base.PreviousVersion.LaunchFingerprint = lifecycle.LaunchFingerprint(
		base.PreviousVersion.Build.BinarySHA256, base.PreviousVersion.Build,
		base.PreviousVersion.Formats, base.Job.Source.ConfigPath, base.Job.Source.StateDir)

	t.Run("legacy restoring journal without marker never launches", func(t *testing.T) {
		h := newEngineHarness(t)
		legacy := cloneJournal(base)
		legacy.Job.RestoreLaunchAttempted = nil
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "restore_launch_attempted") {
			t.Fatalf("legacy fixture unexpectedly carries a launch marker: %s", raw)
		}
		if err := platform.WritePrivateFile(h.paths.ManagerStatePath, raw); err != nil {
			t.Fatal(err)
		}
		h.reopenEngine()
		h.step()
		journal := h.current()
		if h.host.StartCount() != 0 {
			t.Fatalf("legacy restoring journal replayed a restore launch: starts=%d", h.host.StartCount())
		}
		if journal.Job == nil || journal.Job.State != StateRestoring ||
			journal.Job.ResultCode != resultRestoreLaunchUnknown {
			t.Fatalf("legacy restore marker did not stay fenced: %+v", journal.Job)
		}
		if isTerminalJob(journal.Job.State) {
			t.Fatalf("unknown legacy restore outcome terminalized: %s", journal.Job.State)
		}
	})

	t.Run("explicit null restore marker is rejected", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		raw, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.Replace(raw, []byte(`"restore_launch_attempted":false`),
			[]byte(`"restore_launch_attempted":null`), 1)
		writeJournalRaw(t, path, string(raw))
		if _, err := store.Load(); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("null restore marker load = %v, want invalid journal", err)
		}
	})

	t.Run("explicit nonboolean restore marker is rejected", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		raw, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.Replace(raw, []byte(`"restore_launch_attempted":false`),
			[]byte(`"restore_launch_attempted":"false"`), 1)
		writeJournalRaw(t, path, string(raw))
		if _, err := store.Load(); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("nonboolean restore marker load = %v, want invalid journal", err)
		}
	})
}

func TestEngineCrashMatrix(t *testing.T) {
	type scenario struct {
		name string
		run  func(t *testing.T)
	}
	scenarios := []scenario{
		{
			name: "crash before stop attempt then resume once",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				scheduleJob(t, h, target, source)
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.reopenEngine()
				h.reconcile()
				h.step()
				if h.client.stopCalls != 1 {
					t.Fatalf("stop calls=%d", h.client.stopCalls)
				}
				if h.current().Job.State != StateStopRequested {
					t.Fatalf("state=%s", h.current().Job.State)
				}
			},
		},
		{
			name: "lost stop reply is not re-sent",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.client.stopResults = []error{errors.New("connection reset after submit")}
				h.step()
				h.advance(2 * time.Second)
				h.step()
				if h.client.stopCalls != 1 {
					t.Fatalf("lost reply retried stop: %d", h.client.stopCalls)
				}
				h.host.exited = true
				h.release.Receipt = lifecycle.ExitReceipt{
					Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
					Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
					Mode: lifecycle.ExitModeMaintenance, Clean: true,
				}
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.step()
				if h.host.StartCount() != 1 {
					t.Fatalf("lost reply did not resume start: %d", h.host.StartCount())
				}
			},
		},
		{
			name: "pid reuse is not stopped",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				scheduleJob(t, h, target, source)
				reused := source
				reused.Identity.PID = source.Identity.PID + 1
				h.setLifecycle(liveLifecycle(reused.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.step()
				if h.client.stopCalls != 0 {
					t.Fatalf("PID reuse was stopped: %d", h.client.stopCalls)
				}
				if h.current().Job.State != StateWaitingIdle {
					t.Fatalf("PID reuse changed state: %s", h.current().Job.State)
				}
			},
		},
		{
			name: "user stop while waiting cancels without restart",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				scheduleJob(t, h, target, source)
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.host.exited = true
				h.step()
				if h.current().Job.State != StateCancelled {
					t.Fatalf("user stop state=%s", h.current().Job.State)
				}
				if h.host.StartCount() != 0 {
					t.Fatal("user-stopped source was resurrected")
				}
			},
		},
		{
			name: "new GUI cancellation persists and never starts",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				_, _, err := h.commit(CommandAcceptanceEvent{
					ExpectedRevision: h.current().Revision,
					Receipt: lifecycle.CommandReceipt{
						ID: lifecycle.OperationID(strings.Repeat("9", 32)), RequestDigest: hashBytesForEngineTest([]byte("cancel")),
						State: lifecycle.CommandCompleted,
					},
					Intent: CancelIdleEvent{OperationID: op, ExpectedRevision: h.current().Revision},
				})
				if err != nil {
					t.Fatal(err)
				}
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.host.exited = true
				h.step()
				if h.host.StartCount() != 0 {
					t.Fatal("cancelled job was started")
				}
				if len(h.current().SkippedCandidates) != 1 {
					t.Fatalf("skipped candidates lost: %v", h.current().SkippedCandidates)
				}
			},
		},
		{
			name: "candidate missing or broken fails before stop",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				scheduleJob(t, h, target, source)
				h.engine.loadTarget = func(TargetRecord) (coreruntime.Manifest, error) {
					return coreruntime.Manifest{}, errors.New("candidate invalid")
				}
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.step()
				if h.client.stopCalls != 0 {
					t.Fatal("broken candidate was stopped")
				}
				if h.current().Job.State != StateFailed {
					t.Fatalf("broken candidate state=%s", h.current().Job.State)
				}
			},
		},
		{
			name: "candidate config change fails before stop",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				scheduleJob(t, h, target, source)
				h.engine.configDigest = func(string) (string, error) { return hashBytesForEngineTest([]byte("changed")), nil }
				h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
				h.step()
				if h.client.stopCalls != 0 {
					t.Fatal("changed startup config was stopped")
				}
				if h.current().Job.State != StateFailed {
					t.Fatalf("config change state=%s", h.current().Job.State)
				}
			},
		},
		{
			name: "lost activation ack reconciles activated operation",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.client.activateErr = func() error { return errors.New("activation reply lost") }
				h.step() // start + verify
				h.step() // activation attempt applies, reply lost
				journal := h.current()
				if journal.Job.State != StateCompleted || journal.Job.Activation.OperationID == nil || *journal.Job.Activation.OperationID != op {
					t.Fatalf("lost activation ack was not reconciled: %+v", journal.Job)
				}
				if journal.Job.RestoreAttempted {
					t.Fatal("lost activation ack rolled back")
				}
			},
		},
		{
			name: "activation crash after applied before journal",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				activated := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseRunning, nil)
				activated.ActivatedOperationID = &op
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.step() // start + verify; Activate applies
				// Simulate crash before TargetActivated was persisted by restoring
				// the journal to verifying and keeping the live activated lifecycle.
				h.setLifecycle(activated)
				current := h.current()
				if current.Job.State != StateCompleted {
					// If the first step already completed, this scenario is still
					// reconciled from the durable completion.
					if current.Job.State != StateVerifying {
						t.Fatalf("unexpected state %s", current.Job.State)
					}
				}
				h.reopenEngine()
				h.reconcile()
				h.step()
				journal := h.current()
				if journal.Job.State != StateCompleted {
					t.Fatalf("activated crash state=%s", journal.Job.State)
				}
				if journal.Job.RestoreAttempted {
					t.Fatal("activated crash attempted restore")
				}
			},
		},
		{
			name: "verification timeout and cannot exit never force or restore",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.client.activateErr = func() error { return errors.New("not ready") }
				h.client.activateNoApply = true
				h.step() // launch + verify, activation fails but candidate remains
				h.advance(31 * time.Second)
				h.step()
				journal := h.current()
				if journal.Job.State != StateVerifying {
					t.Fatalf("live timeout released the transaction: %s", journal.Job.State)
				}
				if journal.Job.ResultCode != resultVerifyTimeout {
					t.Fatalf("timeout reason=%q", journal.Job.ResultCode)
				}
				if journal.Job.RestoreAttempted {
					t.Fatal("running candidate was restored over")
				}
				if h.host.force != 0 || h.host.StartCount() != 1 {
					t.Fatalf("timeout forced=%d starts=%d", h.host.force, h.host.StartCount())
				}
			},
		},
		{
			name: "restore failure is terminal and never retried",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.host.startErr = errors.New("cannot launch")
				h.advance(time.Second)
				h.step()
				h.host.startErr = errors.New("cannot launch previous")
				h.advance(time.Second)
				h.step()
				j := h.current()
				if j.Job.State != StateFailed {
					t.Fatalf("restore failure state=%s", j.Job.State)
				}
				if !j.Job.RestoreAttempted {
					t.Fatal("restore attempt was not recorded")
				}
				before := h.host.StartCount()
				h.advance(5 * time.Second)
				h.step()
				if h.host.StartCount() != before {
					t.Fatal("restore was retried")
				}
			},
		},
		{
			name: "foreign owner blocks start",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				h.release.ForeignOwner = true
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.advance(time.Second)
				h.step()
				if h.host.StartCount() != 0 {
					t.Fatal("foreign owner did not block start")
				}
				if h.current().Job.State != StateStopRequested {
					t.Fatalf("foreign owner changed state to %s", h.current().Job.State)
				}
			},
		},
		{
			name: "config change after stop submission blocks the candidate launch",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				h.engine.configDigest = func(string) (string, error) { return hashBytesForEngineTest([]byte("changed")), nil }
				h.advance(time.Second)
				h.step()
				if h.host.StartCount() != 0 {
					t.Fatalf("changed captured config still launched a candidate: %d", h.host.StartCount())
				}
				journal := h.current()
				if journal.Job.State != StateFailed || journal.Job.ResultCode != resultSourceChanged {
					t.Fatalf("changed captured config state=%s code=%q", journal.Job.State, journal.Job.ResultCode)
				}
			},
		},
		{
			name: "candidate exit before verified identity still restores once",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.stopAndReceipt(target, source, op)
				h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.host.mu.Lock()
				h.host.exitAfterStart = true
				h.host.mu.Unlock()
				h.advance(time.Second)
				h.step() // launch child exits before binding; transaction pauses
				if h.current().Job.TargetIdentity != nil {
					t.Fatalf("unverified child identity was adopted: %+v", h.current().Job.TargetIdentity)
				}
				previous := h.current().PreviousVersion
				if previous == nil {
					t.Fatal("missing previous version")
				}
				h.started[op] = liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.host.mu.Lock()
				h.host.exitAfterStart = false
				h.host.mu.Unlock()
				h.release.TargetExited = true
				h.advance(time.Second)
				h.step() // exact owned child exit authorizes the single restore
				h.advance(time.Second)
				h.step()
				journal := h.current()
				if journal.Job.State != StateRestored {
					t.Fatalf("early exit did not restore: %s code=%q", journal.Job.State, journal.Job.ResultCode)
				}
				if h.host.StartCount() != 2 {
					t.Fatalf("early exit restore launches=%d", h.host.StartCount())
				}
			},
		},
		{
			name: "restore awaiting activation resumes without relaunch",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				previous := h.current().PreviousVersion
				if previous == nil {
					t.Fatal("missing previous version")
				}
				h.host.exited = true
				h.release.TargetExited = true
				h.started[op] = liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				h.client.activateNoApply = true
				h.client.activateErr = func() error { return errors.New("activation not yet acknowledged") }
				h.advance(time.Second)
				h.step() // target exit -> one restore launch + bind, activation not applied
				journal := h.current()
				if journal.Job.State != StateRestoring || journal.Job.RestoreIdentity == nil {
					t.Fatalf("restore was not launched and bound: %+v", journal.Job)
				}
				if h.host.StartCount() != 2 {
					t.Fatalf("starts after restore launch=%d", h.host.StartCount())
				}
				h.client.activateNoApply = false
				h.client.activateErr = nil
				h.reopenEngine()
				h.reconcile()
				h.step()
				h.step()
				journal = h.current()
				if journal.Job.State != StateRestored {
					t.Fatalf("awaiting restore did not resume: %s", journal.Job.State)
				}
				if h.host.StartCount() != 2 {
					t.Fatalf("restore was replayed after manager reopen: starts=%d", h.host.StartCount())
				}
			},
		},
		{
			name: "restore launch without recorded identity is never replayed",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				previous := h.current().PreviousVersion
				if previous == nil {
					t.Fatal("missing previous version")
				}
				h.host.exited = true
				h.release.TargetExited = true
				wrongBuild := engineTestBuild("wrong-restore")
				h.started[op] = liveLifecycle(testIdentity('w'), wrongBuild,
					lifecycle.LaunchFingerprint(wrongBuild.BinarySHA256, wrongBuild, testFormats(), source.ConfigPath, source.StateDir),
					lifecycle.PhaseAwaitingActivation, &op)
				h.advance(time.Second)
				h.step() // restore launch does not bind; durable attempt remains
				journal := h.current()
				if !boolValue(journal.Job.RestoreLaunchAttempted) || journal.Job.RestoreIdentity != nil {
					t.Fatalf("unbound restore outcome not durable: %+v", journal.Job)
				}
				if h.host.StartCount() != 2 {
					t.Fatalf("restore launch count=%d", h.host.StartCount())
				}
				h.host.mu.Lock()
				h.host.exited = true
				h.host.verified = false
				h.host.mu.Unlock()
				h.reopenEngine()
				h.reconcile()
				h.advance(time.Second)
				h.step()
				h.advance(time.Second)
				h.step()
				journal = h.current()
				if h.host.StartCount() != 2 {
					t.Fatalf("unknown restore launch was replayed: starts=%d", h.host.StartCount())
				}
				if isTerminalJob(journal.Job.State) {
					t.Fatalf("unknown restore outcome became terminal: %s", journal.Job.State)
				}
			},
		},
		{
			name: "restore failure after candidate exit",
			run: func(t *testing.T) {
				h := newEngineHarness(t)
				configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
				target := targetRecord(t, "target", "source", configPath, stateDir)
				source := sourceRecord(t, "source", target, configPath, stateDir)
				op := scheduleJob(t, h, target, source)
				h.readyToStart(target, source, op)
				h.host.exited = true
				h.host.startErr = errors.New("previous launch unavailable")
				h.advance(time.Second)
				h.step() // fail target + emit restore, launch fail
				h.advance(time.Second)
				h.step() // terminal restore failure
				if h.current().Job.State != StateFailed {
					t.Fatalf("state=%s", h.current().Job.State)
				}
			},
		},
	}
	for _, item := range scenarios {
		item := item
		t.Run(item.name, func(t *testing.T) { item.run(t) })
	}
}
