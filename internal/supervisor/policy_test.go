//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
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

	"sluice/internal/control"
	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func TestPolicySkipSurvivesGuiReopen(t *testing.T) {
	h := newEngineHarness(t)
	configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", configPath, stateDir)
	source := sourceRecord(t, "source", target, configPath, stateDir)

	// Enable automatic policy and create one waiting reservation.
	_, _, err := h.commit(CommandAcceptanceEvent{
		ExpectedRevision: h.current().Revision,
		Receipt: lifecycle.CommandReceipt{
			ID: lifecycle.OperationID(strings.Repeat("1", 32)), RequestDigest: hashBytesForEngineTest([]byte("policy")),
			State: lifecycle.CommandCompleted,
		},
		Intent: SetAutoPolicyEvent{ExpectedRevision: h.current().Revision, Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	op := scheduleJob(t, h, target, source)

	// The user cancels this candidate; it must be recorded as skipped.
	cancelID := lifecycle.OperationID(strings.Repeat("2", 32))
	revision := h.current().Revision
	server, err := NewServer(Options{
		Paths: h.paths, Build: engineTestBuild("manager"), Store: h.store,
		Now: func() time.Time { return h.now }, Test: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := server.Handle(context.Background(), lifecycle.Request{
		V: lifecycle.ProtocolVersion, ID: cancelID, Method: lifecycle.MethodCancelIdleRestart,
		ExpectedRevision: &revision,
		Payload:          &lifecycle.CancelIdleRestartPayload{OperationID: op},
	})
	if reply.Error != nil {
		t.Fatalf("cancel: %+v", reply.Error)
	}
	if reply.Result == nil {
		t.Fatal("cancel returned no accepted result")
	}
	journal := h.current()
	if journal.Job == nil || journal.Job.State != StateCancelled {
		t.Fatalf("cancel state: %+v", journal.Job)
	}
	if len(journal.SkippedCandidates) != 1 || journal.SkippedCandidates[0] != target.CandidateID {
		t.Fatalf("skipped: %v", journal.SkippedCandidates)
	}
	// Close the automatic policy; no waiting reservation may remain.
	revision = journal.Revision
	reply = server.Handle(context.Background(), lifecycle.Request{
		V: lifecycle.ProtocolVersion, ID: lifecycle.OperationID(strings.Repeat("3", 32)), Method: lifecycle.MethodSetAutoPolicy,
		ExpectedRevision: &revision, Payload: &lifecycle.SetAutoPolicyPayload{Enabled: false},
	})
	if reply.Error != nil {
		t.Fatalf("policy off: %+v", reply.Error)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen from durable state: skip and policy are preserved.
	reopened, err := NewServer(Options{
		Paths: h.paths, Build: engineTestBuild("manager"), Store: h.store,
		Now: func() time.Time { return h.now }, Test: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	journal = h.current()
	if journal.AutoPolicy.Enabled {
		t.Fatal("automatic policy did not stay closed")
	}
	if len(journal.SkippedCandidates) != 1 || journal.SkippedCandidates[0] != target.CandidateID {
		t.Fatalf("skip lost across reopen: %v", journal.SkippedCandidates)
	}

	// A reopened GUI asking again for the skipped candidate must not create a
	// second reservation.
	revision = journal.Revision
	reply = reopened.Handle(context.Background(), lifecycle.Request{
		V: lifecycle.ProtocolVersion, ID: lifecycle.OperationID(strings.Repeat("4", 32)),
		Method: lifecycle.MethodScheduleIdleRestart, ExpectedRevision: &revision,
		ExpectedCore: identityPtr(source.Identity),
		Payload:      &lifecycle.ScheduleIdleRestartPayload{CandidateID: target.CandidateID},
	})
	if reply.Error != nil {
		t.Fatalf("reschedule skipped candidate: %+v", reply.Error)
	}
	journal = h.current()
	if journal.Job.OperationID != op || journal.Job.State != StateCancelled {
		t.Fatalf("skipped candidate was rescheduled: %+v", journal.Job)
	}

	// A cancelled job must never be started by the engine.
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
	h.step()
	if h.host.StartCount() != 0 {
		t.Fatal("cancelled job was started")
	}
}

func TestPrepareCandidateAcksBeforeBackgroundStage(t *testing.T) {
	h := newEngineHarness(t)
	server, err := NewServer(Options{
		Paths: h.paths, Build: engineTestBuild("manager"), Store: h.store,
		Now: func() time.Time { return h.now }, Test: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	called := make(chan string, 1)
	build := engineTestBuild("prepared")
	base := filepath.Join(t.TempDir(), platform.VersionsDirName, build.BuildID)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	candidate := coreruntime.Candidate{
		CandidateID: build.BuildID, Path: filepath.Join(base, platform.CoreExecutableName),
		ManifestPath: filepath.Join(base, platform.RuntimeManifestName),
		Build:        build, Formats: testFormats(), AutoEligible: true,
	}
	if err := os.WriteFile(candidate.Path, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := coreruntime.Manifest{
		SchemaVersion: 1, Build: build, OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1},
		Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: testFormats(), AutoEligible: true,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate.ManifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	server.engine.stage = func(_ context.Context, sourceApp string) (coreruntime.Candidate, error) {
		called <- sourceApp
		return candidate, nil
	}
	revision := h.current().Revision
	request := lifecycle.Request{
		V: lifecycle.ProtocolVersion, ID: lifecycle.OperationID(strings.Repeat("5", 32)),
		Method: lifecycle.MethodPrepareCandidate, ExpectedRevision: &revision,
		Payload: &lifecycle.PrepareCandidatePayload{SourceApp: "/Applications/Sluice.app"},
	}
	started := time.Now()
	reply := server.Handle(context.Background(), request)
	if reply.Error != nil || reply.Result == nil {
		t.Fatalf("prepare reply: %+v %+v", reply.Result, reply.Error)
	}
	if elapsed := time.Since(started); elapsed >= CommandAckBudget {
		t.Fatalf("prepare acknowledgement exceeded its budget: %s", elapsed)
	}
	select {
	case source := <-called:
		if source != "/Applications/Sluice.app" {
			t.Fatalf("stage source %q", source)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stage was not executed in the background")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		journal := h.current()
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == request.ID && receipt.State == lifecycle.CommandCompleted && receipt.ResultCode == "candidate_prepared" {
				if journal.Candidate == nil || journal.Candidate.CandidateID != candidate.CandidateID {
					t.Fatalf("prepared candidate was not persisted: %+v", journal.Candidate)
				}
				status := server.Handle(context.Background(), lifecycle.Request{
					V: lifecycle.ProtocolVersion, ID: lifecycle.OperationID(strings.Repeat("6", 32)),
					Method: lifecycle.MethodStatus, Payload: &lifecycle.StatusPayload{},
				})
				result, ok := status.Result.(*lifecycle.StatusResult)
				if !ok || result.Status.Candidate == nil || result.Status.Candidate.CandidateID != candidate.CandidateID {
					t.Fatalf("status candidate missing: %+v", status.Result)
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("prepare receipt was not persisted")
}

// A rejected App (for example an older manager's release rules) leaves the
// failure code in manager.log as well as in the rotating command receipts.
func TestPrepareCandidateFailureIsLoggedToManagerLog(t *testing.T) {
	h := newEngineHarness(t)
	server, err := NewServer(Options{
		Paths: h.paths, Build: engineTestBuild("manager"), Store: h.store,
		Now: func() time.Time { return h.now }, Test: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	server.engine.stage = func(context.Context, string) (coreruntime.Candidate, error) {
		return coreruntime.Candidate{}, &coreruntime.StageError{Code: "release_manifest_invalid"}
	}
	revision := h.current().Revision
	request := lifecycle.Request{
		V: lifecycle.ProtocolVersion, ID: lifecycle.OperationID(strings.Repeat("7", 32)),
		Method: lifecycle.MethodPrepareCandidate, ExpectedRevision: &revision,
		Payload: &lifecycle.PrepareCandidatePayload{SourceApp: "/Applications/Sluice.app"},
	}
	if reply := server.Handle(context.Background(), request); reply.Error != nil {
		t.Fatalf("prepare reply: %+v", reply.Error)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		failed := false
		for _, receipt := range h.current().RecentCommands {
			if receipt.ID == request.ID && receipt.State == lifecycle.CommandFailed {
				if receipt.ResultCode != "release_manifest_invalid" {
					t.Fatalf("receipt code = %q", receipt.ResultCode)
				}
				failed = true
			}
		}
		if failed {
			raw, err := platform.ReadPrivateFile(h.paths.ManagerLogPath, managerLogLimit)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"code":"prepare_candidate_failed-release_manifest_invalid"`) {
				t.Fatalf("manager log lacks the prepare failure: %q", raw)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("prepare failure receipt was not persisted")
}

func stagePolicyCandidate(t *testing.T, router string, paths platform.RuntimePaths, commit string, pairing lifecycle.Pairing) coreruntime.Candidate {
	t.Helper()
	raw, err := os.ReadFile(router)
	if err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Policy Router.app")
	for _, dir := range []string{
		filepath.Join(app, "Contents", "MacOS"),
		filepath.Join(app, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: "0.1.0", Commit: commit, CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: actualFormats(), Pairing: pairing,
	}
	contractRaw, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "core-runtime-contract.json"), contractRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	release := map[string]any{
		"version": "0.1.0", "commit": commit, "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": commit, "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("d", 64)},
		"toolchains":   map[string]string{},
	}
	releaseRaw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "release-build.json"), releaseRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	trust := coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui", TeamID: "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

type policyCoreFixture struct {
	configPath  string
	stateDir    string
	dataAddr    string
	controlAddr string
	identity    lifecycle.Identity
	fingerprint string
	server      *httptest.Server
}

func newPolicyCoreFixture(t *testing.T, paths platform.RuntimePaths, build lifecycle.Build) *policyCoreFixture {
	t.Helper()
	identity := lifecycle.Identity{PID: 5151, StartedAt: 1_700_000_222_333}
	fixture := &policyCoreFixture{identity: identity}
	fixture.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != coreLifecyclePath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(lifecycle.CoreLifecycle{
			Protocol:          lifecycle.CoreProtocolVersion,
			Identity:          fixture.identity,
			Build:             build,
			Formats:           actualFormats(),
			ControlContract:   lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
			LaunchFingerprint: fixture.fingerprint,
			GateView: lifecycle.GateView{
				Phase: lifecycle.PhaseRunning,
				Ready: true,
			},
			Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
		})
	}))
	t.Cleanup(fixture.server.Close)
	fixture.controlAddr = fixture.server.Listener.Addr().String()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fixture.dataAddr = listener.Addr().String()
	_ = listener.Close()
	base := t.TempDir()
	fixture.stateDir = filepath.Join(base, "state")
	if err := os.MkdirAll(fixture.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.stateDir, platform.SecretControlToken),
		[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.configPath = filepath.Join(base, "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(fixture.dataAddr) +
		"\ncontrol_addr = " + strconv.Quote(fixture.controlAddr) + "\n")
	if err := os.WriteFile(fixture.configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.fingerprint = lifecycle.LaunchFingerprint(build.BinarySHA256, build, actualFormats(), fixture.configPath, fixture.stateDir)
	fixture.server.Start()
	return fixture
}

func (f *policyCoreFixture) instance() platform.Instance {
	return platform.Instance{
		PID: int(f.identity.PID), StartedAt: f.identity.StartedAt, Version: "0.1.0",
		Commit: strings.Repeat("a", 40), ControlAddr: f.controlAddr, DataAddr: f.dataAddr,
		StateDir: f.stateDir, Test: true,
	}
}

func (f *policyCoreFixture) launchTarget(candidate coreruntime.Candidate) *lifecycle.LaunchTarget {
	return &lifecycle.LaunchTarget{
		ConfigPath: f.configPath, StateDir: f.stateDir,
		Source: "verified-app", CandidateID: candidate.CandidateID,
	}
}

func commitPolicyTarget(t *testing.T, server *Server, target *lifecycle.LaunchTarget) lifecycle.Revision {
	t.Helper()
	server.writeMu.Lock()
	defer server.writeMu.Unlock()
	current := server.currentJournal()
	next, _, err := server.commitLocked(ConfigureTargetEvent{ExpectedRevision: current.Revision, LaunchTarget: *target})
	if err != nil {
		t.Fatal(err)
	}
	return next.Revision
}

func preparePolicyCandidate(t *testing.T, server *Server, candidate coreruntime.Candidate, sourceBuildID string) lifecycle.Revision {
	t.Helper()
	server.writeMu.Lock()
	defer server.writeMu.Unlock()
	current := server.currentJournal()
	next, _, err := server.commitLocked(CandidatePreparedEvent{
		ExpectedRevision: current.Revision,
		Candidate: CandidateRecord{
			CandidateID: candidate.CandidateID, Path: candidate.Path, ManifestPath: candidate.ManifestPath,
			Build: candidate.Build, Formats: candidate.Formats, SourceBuildID: sourceBuildID,
			Source: "verified-app", AutoEligible: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return next.Revision
}

func TestAutomaticPolicySchedulesPreparedVerifiedCandidate(t *testing.T) {
	router := buildActualRouter(t)
	paths, root := actualRuntimeRoot(t)
	sourceCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("1", 40),
		lifecycle.Pairing{})
	targetCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("2", 40),
		lifecycle.Pairing{SourceBuildID: sourceCandidate.Build.BuildID, Evidence: "policy-target-pair"})
	core := newPolicyCoreFixture(t, paths, sourceCandidate.Build)
	cleanup, err := platform.WriteTestInstance(root, core.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	now := time.Unix(1900000000, 0)
	opts.Now = func() time.Time { return now }
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	commitPolicyTarget(t, server, core.launchTarget(sourceCandidate))
	preparePolicyCandidate(t, server, targetCandidate, sourceCandidate.Build.BuildID)
	current := server.currentJournal()
	revisionNow := current.Revision
	reply := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("71000000000000000000000000000001"),
		Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: &revisionNow,
		Payload: &lifecycle.SetAutoPolicyPayload{Enabled: true},
	})
	replyAccepted(t, reply)
	if err := server.engine.Step(ctx, now); err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Job == nil || journal.Job.State != StateWaitingIdle {
		t.Fatalf("automatic policy did not schedule: %+v", journal.Job)
	}
	if journal.Job.Source.Identity != core.identity || journal.Job.Target.CandidateID != targetCandidate.CandidateID {
		t.Fatalf("scheduled source/target = %+v -> %+v", journal.Job.Source.Identity, journal.Job.Target)
	}
	revisionNow = journal.Revision
	cancel := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("71000000000000000000000000000002"),
		Method: lifecycle.MethodCancelIdleRestart, ExpectedRevision: &revisionNow,
		Payload: &lifecycle.CancelIdleRestartPayload{OperationID: journal.Job.OperationID},
	})
	replyAccepted(t, cancel)
	cancelled, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Job == nil || cancelled.Job.State != StateCancelled {
		t.Fatalf("cancel state=%+v", cancelled.Job)
	}
	// The skipped candidate must not be scheduled again by the automatic owner.
	if err := server.engine.Step(ctx, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	afterCancel, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if afterCancel.Job == nil || afterCancel.Job.OperationID != cancelled.Job.OperationID ||
		afterCancel.Job.State != StateCancelled {
		t.Fatalf("skipped candidate was automatically rescheduled: %+v", afterCancel.Job)
	}
}

func TestAutomaticPreflightDiscardsStaleLaunchTarget(t *testing.T) {
	router := buildActualRouter(t)
	paths, root := actualRuntimeRoot(t)
	sourceCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("6", 40),
		lifecycle.Pairing{SourceBuildID: "baseline-build", Evidence: "stale-source-pair"})
	targetCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("7", 40),
		lifecycle.Pairing{SourceBuildID: sourceCandidate.Build.BuildID, Evidence: "stale-target-pair"})
	core := newPolicyCoreFixture(t, paths, sourceCandidate.Build)
	cleanup, err := platform.WriteTestInstance(root, core.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	now := time.Unix(1900000100, 0)
	opts.Now = func() time.Time { return now }
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	commitPolicyTarget(t, server, core.launchTarget(sourceCandidate))
	preparePolicyCandidate(t, server, targetCandidate, sourceCandidate.Build.BuildID)
	revisionNow := server.currentJournal().Revision
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("73000000000000000000000000000001"),
		Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: &revisionNow,
		Payload: &lifecycle.SetAutoPolicyPayload{Enabled: true},
	}))

	entered := make(chan struct{})
	release := make(chan struct{})
	server.testAutoPreflight = func() {
		close(entered)
		<-release
	}
	stepDone := make(chan error, 1)
	go func() { stepDone <- server.engine.Step(ctx, now) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("automatic preflight did not reach the barrier")
	}

	bState := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(bState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bState, platform.SecretControlToken),
		[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	bConfig := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(bConfig,
		[]byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:1\"\ncontrol_addr = \"127.0.0.1:1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The stale preflight must be discarded by a contract-valid transition. The
	// source instance has exited before B is configured, so the target change is
	// not an unsafe configure while an external Core still runs.
	cleanup()
	core.server.Close()
	revisionNow = server.currentJournal().Revision
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("73000000000000000000000000000002"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
		ExpectedCore: nil,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: bConfig, StateDir: bState,
			Source: "stale-preflight-test", CandidateID: sourceCandidate.CandidateID,
		},
	}))
	close(release)
	if err := <-stepDone; err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Job != nil {
		t.Fatalf("stale preflight committed a reservation: %+v", journal.Job)
	}
	if journal.LaunchTarget == nil || journal.LaunchTarget.CandidateID != sourceCandidate.CandidateID ||
		journal.LaunchTarget.ConfigPath != bConfig {
		t.Fatalf("newer launch target was overwritten: %+v", journal.LaunchTarget)
	}
	if server.reservation() != "" {
		t.Fatalf("stale automatic attempt left a reservation: %s", server.reservation())
	}

	// The discarded facts are not retried; the later attempt preflights the new
	// target afresh and safely declines because B has no staged source candidate.
	server.testAutoPreflight = nil
	if err := server.engine.Step(ctx, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Job != nil {
		t.Fatalf("stale facts were reused on the next tick: %+v", after.Job)
	}
}

func TestScheduleExpectedCoreDedupAndExplicitReplacement(t *testing.T) {
	router := buildActualRouter(t)
	paths, root := actualRuntimeRoot(t)
	sourceCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("3", 40),
		lifecycle.Pairing{})
	targetCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("4", 40),
		lifecycle.Pairing{SourceBuildID: sourceCandidate.Build.BuildID, Evidence: "schedule-target-pair"})
	replacementCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("5", 40),
		lifecycle.Pairing{SourceBuildID: sourceCandidate.Build.BuildID, Evidence: "schedule-replacement-pair"})
	core := newPolicyCoreFixture(t, paths, sourceCandidate.Build)
	cleanup, err := platform.WriteTestInstance(root, core.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	commitPolicyTarget(t, server, core.launchTarget(sourceCandidate))
	revisionNow := server.currentJournal().Revision
	wrong := core.identity
	wrong.PID++
	wrongReply := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("72000000000000000000000000000001"),
		Method: lifecycle.MethodScheduleIdleRestart, ExpectedRevision: &revisionNow, ExpectedCore: &wrong,
		Payload: &lifecycle.ScheduleIdleRestartPayload{CandidateID: targetCandidate.CandidateID},
	})
	if wrongReply.Error == nil || wrongReply.Error.Code != lifecycle.CodeCoreIdentityMismatch {
		t.Fatalf("foreign expected core was accepted: %+v", wrongReply.Error)
	}
	request := lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("72000000000000000000000000000002"),
		Method: lifecycle.MethodScheduleIdleRestart, ExpectedRevision: &revisionNow, ExpectedCore: &core.identity,
		Payload: &lifecycle.ScheduleIdleRestartPayload{CandidateID: targetCandidate.CandidateID},
	}
	replyAccepted(t, server.Handle(ctx, request))
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Job == nil || journal.Job.State != StateWaitingIdle || journal.Job.Target.CandidateID != targetCandidate.CandidateID {
		t.Fatalf("schedule journal = %+v", journal.Job)
	}
	originalOp := journal.Job.OperationID
	originalRevision := journal.Revision
	replyAccepted(t, server.Handle(ctx, request))
	replayed, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Revision != originalRevision || replayed.Job.OperationID != originalOp {
		t.Fatalf("retained schedule ID replayed a second transaction: %d %s", replayed.Revision, replayed.Job.OperationID)
	}
	replaceRevision := replayed.Revision
	replaceRequest := lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("72000000000000000000000000000003"),
		Method: lifecycle.MethodScheduleIdleRestart, ExpectedRevision: &replaceRevision, ExpectedCore: &core.identity,
		Payload: &lifecycle.ScheduleIdleRestartPayload{
			CandidateID: replacementCandidate.CandidateID, ReplaceOperationID: &originalOp,
		},
	}
	replyAccepted(t, server.Handle(ctx, replaceRequest))
	replaced, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Job == nil || replaced.Job.OperationID != originalOp ||
		replaced.Job.Target.CandidateID != replacementCandidate.CandidateID {
		t.Fatalf("explicit replacement changed job identity: %+v", replaced.Job)
	}
}

func TestConfigureTargetArbitratesExternalIdentityAndPathAtCommit(t *testing.T) {
	router := buildActualRouter(t)
	paths, root := actualRuntimeRoot(t)
	sourceCandidate := stagePolicyCandidate(t, router, paths, strings.Repeat("8", 40),
		lifecycle.Pairing{SourceBuildID: "external-source-build", Evidence: "external-source-pair"})
	core := newPolicyCoreFixture(t, paths, sourceCandidate.Build)
	cleanup, err := platform.WriteTestInstance(root, core.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	server, _ := newTestServer(t, opts)
	commitPolicyTarget(t, server, core.launchTarget(sourceCandidate))
	otherState := filepath.Join(t.TempDir(), "other-state")
	if err := os.MkdirAll(otherState, 0o700); err != nil {
		t.Fatal(err)
	}
	// A target change without the captured external identity is rejected even
	// though the manager owns no Child.
	revisionNow := server.currentJournal().Revision
	withoutIdentity := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("77000000000000000000000000000001"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/other/config.toml", StateDir: otherState,
			Source: "external-test", CandidateID: sourceCandidate.CandidateID,
		},
	})
	if withoutIdentity.Error == nil || withoutIdentity.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("external target changed without identity: %+v", withoutIdentity)
	}
	// The exact identity is not enough if the proposed config/state is not the
	// running external instance's path.
	wrongPath := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("77000000000000000000000000000002"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
		ExpectedCore: &core.identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/other/config.toml", StateDir: otherState,
			Source: "external-test", CandidateID: sourceCandidate.CandidateID,
		},
	})
	if wrongPath.Error == nil || wrongPath.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("external target changed for a different path: %+v", wrongPath)
	}
	// A candidate-only change is still an early target change while the
	// external source is live. The restart intent must carry the successor and
	// publish it at the confirmed stopped boundary instead.
	earlyCandidate := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("77000000000000000000000000000003"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
		ExpectedCore: &core.identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "external-test", CandidateID: "early-successor",
		},
	})
	if earlyCandidate.Error == nil || earlyCandidate.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("live external target accepted an early candidate change: %+v", earlyCandidate)
	}
	if got := server.currentJournal().LaunchTarget; got == nil || got.ConfigPath != core.configPath ||
		got.CandidateID != sourceCandidate.CandidateID {
		t.Fatalf("rejected configure mutated the target: %+v", got)
	}
	// A replacement published after the caller's observation is not an
	// authorization for the old request even if the replacement identity is
	// supplied alongside a new path.
	replacement := core.instance()
	replacement.PID++
	replacement.StartedAt++
	cleanupReplacement, err := platform.WriteTestInstance(root, replacement)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupReplacement()
	replacementIdentity := lifecycle.Identity{PID: uint32(replacement.PID), StartedAt: replacement.StartedAt}
	replaced := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("77000000000000000000000000000004"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
		ExpectedCore: &replacementIdentity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/other/config.toml", StateDir: otherState,
			Source: "external-test", CandidateID: sourceCandidate.CandidateID,
		},
	})
	if replaced.Error == nil || replaced.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("replacement external identity authorized a path change: %+v", replaced)
	}
}

func TestConfigureTargetRejectsExternalAppearanceAtProposedPaths(t *testing.T) {
	paths, _ := actualRuntimeRoot(t)
	rawDigest := strings.Repeat("c", 64)
	external := newPolicyCoreFixture(t, paths, lifecycle.Build{
		Version: "external", CodeSHA256: rawDigest, BinarySHA256: rawDigest,
		BuildID: "custom-" + rawDigest,
	})
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	server, _ := newTestServer(t, opts)
	sourceState := filepath.Join(t.TempDir(), "source-state")
	if err := os.MkdirAll(sourceState, 0o700); err != nil {
		t.Fatal(err)
	}
	sourceConfig := filepath.Join(t.TempDir(), "source-config.toml")
	if err := os.WriteFile(sourceConfig, []byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:1\"\ncontrol_addr = \"127.0.0.1:1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitPolicyTarget(t, server, &lifecycle.LaunchTarget{
		ConfigPath: sourceConfig, StateDir: sourceState,
		Source: "verified-app", CandidateID: "source-candidate",
	})
	// The external instance has no registry entry: only the proposed target
	// paths reveal it. This is the appearance-between-observation-and-commit
	// barrier.
	revisionNow := server.currentJournal().Revision
	ids := []lifecycle.OperationID{"77100000000000000000000000000001", "77100000000000000000000000000002"}
	for index, expected := range []*lifecycle.Identity{nil, &external.identity} {
		reply := server.Handle(context.Background(), lifecycle.Request{
			V: 1, ID: ids[index],
			Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
			ExpectedCore: expected,
			Payload: &lifecycle.ConfigureTargetPayload{
				ConfigPath: external.configPath, StateDir: external.stateDir,
				Source: "external-test", CandidateID: "appeared-candidate",
			},
		})
		if reply.Error == nil || reply.Error.Code != lifecycle.CodeTransactionBusy {
			t.Fatalf("external appearance at the proposed paths was committed: %+v", reply)
		}
	}
	if got := server.currentJournal().LaunchTarget; got == nil || got.ConfigPath != sourceConfig {
		t.Fatalf("rejected appearance mutated the target: %+v", got)
	}
}

func TestConfigureTargetAdoptsExactInitialExternalTargetOnly(t *testing.T) {
	paths, _ := actualRuntimeRoot(t)
	rawDigest := strings.Repeat("d", 64)
	external := newPolicyCoreFixture(t, paths, lifecycle.Build{
		Version: "external", CodeSHA256: rawDigest, BinarySHA256: rawDigest,
		BuildID: "custom-" + rawDigest,
	})
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	server, _ := newTestServer(t, opts)
	revisionNow := server.currentJournal().Revision
	request := func(id string, identity lifecycle.Identity) lifecycle.Reply {
		return server.Handle(context.Background(), lifecycle.Request{
			V: 1, ID: lifecycle.OperationID(id),
			Method: lifecycle.MethodConfigureTarget, ExpectedRevision: &revisionNow,
			ExpectedCore: &identity,
			Payload: &lifecycle.ConfigureTargetPayload{
				ConfigPath: external.configPath, StateDir: external.stateDir,
				Source: "external-test", CandidateID: "external-candidate",
			},
		})
	}
	// An initial target transfer must carry the exact captured instance. A
	// stale or replaced identity is not an adoption.
	wrong := external.identity
	wrong.PID++
	if reply := request("77200000000000000000000000000001", wrong); reply.Error == nil ||
		reply.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("initial external adoption accepted a different identity: %+v", reply)
	}
	if got := server.currentJournal().LaunchTarget; got != nil {
		t.Fatalf("rejected initial adoption mutated the target: %+v", got)
	}
	replyAccepted(t, request("77200000000000000000000000000002", external.identity))
	got := server.currentJournal().LaunchTarget
	if got == nil || *got != (lifecycle.LaunchTarget{
		ConfigPath: external.configPath, StateDir: external.stateDir,
		Source: "external-test", CandidateID: "external-candidate",
	}) {
		t.Fatalf("exact initial adoption target = %+v", got)
	}
}

func TestConfigureTargetFailsClosedOnUnknownExternalOwnership(t *testing.T) {
	paths, root := actualRuntimeRoot(t)
	opts := testOptions(t, nil)
	opts.Paths, opts.Test = paths, true
	server, _ := newTestServer(t, opts)
	release, err := platform.AcquireTestCoreLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	otherState := filepath.Join(t.TempDir(), "unknown-state")
	if err := os.MkdirAll(otherState, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := lifecycle.Identity{PID: 9191, StartedAt: 1700000009999}
	reply := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("77300000000000000000000000000001"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0),
		ExpectedCore: &identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/unknown/config.toml", StateDir: otherState,
			Source: "unknown-test", CandidateID: "unknown-candidate",
		},
	})
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("unknown external ownership permitted a target commit: %+v", reply)
	}
	if got := server.currentJournal().LaunchTarget; got != nil {
		t.Fatalf("unknown ownership mutated the target: %+v", got)
	}
}

// writeTargetConfig writes the minimal loopback configuration used by a
// proposed target. It intentionally carries no lifecycle capability: the Go
// manager must decide ownership from the config/listener/lock evidence.
func writeTargetConfig(t *testing.T, configPath, dataAddr, controlAddr string) {
	t.Helper()
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) +
		"\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestConfigureTargetRejectsLifecycleFailureWithoutVerifiedAbsence is the R2-1
// regression: a failed lifecycle probe is not proof that the proposed target is
// free. A live listener, a held state lock, or a hung probe must fail closed.
func TestConfigureTargetRejectsLifecycleFailureWithoutVerifiedAbsence(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, configPath, stateDir string) func()
	}{
		{
			name: "open listener with 404 lifecycle",
			prepare: func(t *testing.T, configPath, stateDir string) func() {
				t.Helper()
				external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}))
				writeTargetConfig(t, configPath, freeLoopbackAddr(t), external.Listener.Addr().String())
				return external.Close
			},
		},
		{
			name: "lifecycle probe timeout",
			prepare: func(t *testing.T, configPath, stateDir string) func() {
				t.Helper()
				hung, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				writeTargetConfig(t, configPath, freeLoopbackAddr(t), hung.Addr().String())
				return func() { _ = hung.Close() }
			},
		},
		{
			name: "held target state lock",
			prepare: func(t *testing.T, configPath, stateDir string) func() {
				t.Helper()
				writeTargetConfig(t, configPath, freeLoopbackAddr(t), freeLoopbackAddr(t))
				release, err := platform.AcquireLock(stateDir)
				if err != nil {
					t.Fatal(err)
				}
				return func() { _ = release() }
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paths, _ := actualRuntimeRoot(t)
			base := t.TempDir()
			configPath := filepath.Join(base, "config.toml")
			stateDir := filepath.Join(base, "state")
			if err := os.MkdirAll(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cleanupEvidence := tc.prepare(t, configPath, stateDir)
			defer cleanupEvidence()
			opts := testOptions(t, nil)
			opts.Paths = paths
			server, _ := newTestServer(t, opts)
			reply := server.Handle(context.Background(), lifecycle.Request{
				V: 1, ID: lifecycle.OperationID("77400000000000000000000000000001"),
				Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0),
				Payload: &lifecycle.ConfigureTargetPayload{
					ConfigPath: configPath, StateDir: stateDir,
					Source: "unverified-external", CandidateID: "unverified-candidate",
				},
			})
			if reply.Error == nil || reply.Error.Code != lifecycle.CodeTransactionBusy {
				t.Fatalf("lifecycle failure permitted an unsafe target commit: %+v", reply)
			}
			if got := server.currentJournal().LaunchTarget; got != nil {
				t.Fatalf("rejected target mutated the journal: %+v", got)
			}
		})
	}

	// A target with no listener, no held state lock, and no lifecycle owner is
	// still provably free and remains configurable.
	t.Run("provably free target", func(t *testing.T) {
		paths, _ := actualRuntimeRoot(t)
		base := t.TempDir()
		configPath := filepath.Join(base, "config.toml")
		stateDir := filepath.Join(base, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTargetConfig(t, configPath, freeLoopbackAddr(t), freeLoopbackAddr(t))
		opts := testOptions(t, nil)
		opts.Paths = paths
		server, _ := newTestServer(t, opts)
		reply := server.Handle(context.Background(), lifecycle.Request{
			V: 1, ID: lifecycle.OperationID("77400000000000000000000000000002"),
			Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0),
			Payload: &lifecycle.ConfigureTargetPayload{
				ConfigPath: configPath, StateDir: stateDir,
				Source: "free-target", CandidateID: "free-candidate",
			},
		})
		replyAccepted(t, reply)
		got := server.currentJournal().LaunchTarget
		if got == nil || got.ConfigPath != configPath || got.StateDir != stateDir {
			t.Fatalf("provably free target was not committed: %+v", got)
		}
	})
}

// legacyC8SnapshotJSON builds the authenticated snapshot a legacy C8 Core
// serves when it has no independent lifecycle endpoint.
func legacyC8SnapshotJSON(configPath, controlAddr, dataAddr string, identity lifecycle.Identity, state string) []byte {
	snapshot := control.Snapshot{
		Core: &control.CoreIdentity{
			PID: int(identity.PID), StartedAt: identity.StartedAt,
			Version: "0.1.0", Commit: strings.Repeat("a", 40), Test: true, State: state,
		},
		CoreBuild:               control.CoreBuild{Version: "dev", Commit: "none"},
		APIVersion:              control.APIVersion,
		ServerEpoch:             "11111111-1111-4111-8111-111111111111",
		Sequence:                "1",
		GeneratedAt:             "2026-10-07T08:00:00Z",
		ConfigRevision:          strings.Repeat("a", 64),
		DataState:               control.DataStateReady,
		Status:                  control.Status{Ready: true},
		Settings:                control.Settings{ConfigPath: configPath, DataAddr: dataAddr, ControlAddr: controlAddr},
		Providers:               []control.ProviderConfig{},
		Endpoints:               []control.EndpointConfig{},
		Selections:              []control.SelectionSummary{},
		Sessions:                []control.RoutingSession{},
		RecentRequests:          []control.RoutingRequest{},
		RouteStats:              []control.RouteStats{},
		RouteStatsWindowSeconds: 900,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		panic(err)
	}
	return raw
}

type legacyC8Fixture struct {
	identity    lifecycle.Identity
	configPath  string
	stateDir    string
	controlAddr string
	dataAddr    string
	server      *httptest.Server
	snapshot    atomic.Value
	shutdowns   atomic.Int32
	sawIdentity atomic.Bool
	shutdownCh  chan struct{}
}

func newLegacyC8Fixture(t *testing.T) *legacyC8Fixture {
	t.Helper()
	fixture := &legacyC8Fixture{
		identity:   lifecycle.Identity{PID: 7172, StartedAt: 1700000008888},
		shutdownCh: make(chan struct{}, 1),
	}
	base := t.TempDir()
	fixture.stateDir = filepath.Join(base, "state")
	if err := os.MkdirAll(fixture.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err := os.WriteFile(filepath.Join(fixture.stateDir, platform.SecretControlToken), token, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.dataAddr = freeLoopbackAddr(t)
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == coreLifecyclePath:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/snapshot":
			if r.Header.Get("Authorization") != "Bearer "+string(token) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture.snapshot.Load().([]byte))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/core/shutdown":
			fixture.shutdowns.Add(1)
			fixture.sawIdentity.Store(r.Header.Get("X-ModelRouter-Core-Identity") ==
				fmt.Sprintf("%d:%d", fixture.identity.PID, fixture.identity.StartedAt))
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"state":"draining","inflight":0}`)
			select {
			case fixture.shutdownCh <- struct{}{}:
			default:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fixture.server.Close)
	fixture.controlAddr = fixture.server.Listener.Addr().String()
	fixture.configPath = filepath.Join(base, "config.toml")
	writeTargetConfig(t, fixture.configPath, fixture.dataAddr, fixture.controlAddr)
	fixture.snapshot.Store(legacyC8SnapshotJSON(fixture.configPath, fixture.controlAddr, fixture.dataAddr, fixture.identity, "running"))
	return fixture
}

func (f *legacyC8Fixture) setSnapshot(identity lifecycle.Identity, state string) {
	f.snapshot.Store(legacyC8SnapshotJSON(f.configPath, f.controlAddr, f.dataAddr, identity, state))
}

func (f *legacyC8Fixture) install(t *testing.T, root string) func() {
	t.Helper()
	cleanup, err := platform.WriteTestInstance(root, platform.Instance{
		PID: int(f.identity.PID), StartedAt: f.identity.StartedAt, Version: "0.1.0",
		Commit: strings.Repeat("a", 40), ControlAddr: f.controlAddr, DataAddr: f.dataAddr,
		StateDir: f.stateDir, Test: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cleanup
}

func legacyC8ConfigureRequest(id lifecycle.OperationID, rev lifecycle.Revision, identity lifecycle.Identity, configPath, stateDir string) lifecycle.Request {
	return lifecycle.Request{
		V: 1, ID: id, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(rev),
		ExpectedCore: identityPtr(identity),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: configPath, StateDir: stateDir,
			Source: "external-legacy", CandidateID: "legacy-candidate",
		},
	}
}

// TestConfigureTargetAdoptsAuthenticatedLegacyC8AndKeepsManualControl covers
// R2-4: a legacy registered Core with authenticated snapshot/shutdown but no
// lifecycle or idle_stop endpoint must still be adoptable exactly, without
// granting automatic eligibility or force ownership.
func TestConfigureTargetAdoptsAuthenticatedLegacyC8AndKeepsManualControl(t *testing.T) {
	t.Run("manual stop", func(t *testing.T) {
		paths, root := actualRuntimeRoot(t)
		fixture := newLegacyC8Fixture(t)
		cleanup := fixture.install(t, root)
		opts := testOptions(t, nil)
		opts.Paths = paths
		server, store := newTestServer(t, opts)
		ctx := context.Background()

		replacement := fixture.identity
		replacement.PID++
		rejected := server.Handle(ctx, legacyC8ConfigureRequest(
			lifecycle.OperationID("77500000000000000000000000000001"), 0, replacement,
			fixture.configPath, fixture.stateDir))
		if rejected.Error == nil || rejected.Error.Code != lifecycle.CodeTransactionBusy {
			t.Fatalf("replacement identity authorized legacy adoption: %+v", rejected)
		}
		if got := server.currentJournal().LaunchTarget; got != nil {
			t.Fatalf("rejected replacement mutated the target: %+v", got)
		}

		// A replacement snapshot identity at the same registry paths is also not
		// an authorization for the captured identity.
		fixture.setSnapshot(replacement, "running")
		replaced := server.Handle(ctx, legacyC8ConfigureRequest(
			lifecycle.OperationID("77500000000000000000000000000004"), 0, fixture.identity,
			fixture.configPath, fixture.stateDir))
		if replaced.Error == nil || replaced.Error.Code != lifecycle.CodeTransactionBusy {
			t.Fatalf("replacement snapshot authorized legacy adoption: %+v", replaced)
		}
		// A draining instance is live but not an adoption source; manual
		// ownership is not invented from an unknown/draining state.
		fixture.setSnapshot(fixture.identity, "draining")
		draining := server.Handle(ctx, legacyC8ConfigureRequest(
			lifecycle.OperationID("77500000000000000000000000000005"), 0, fixture.identity,
			fixture.configPath, fixture.stateDir))
		if draining.Error == nil || draining.Error.Code != lifecycle.CodeTransactionBusy {
			t.Fatalf("draining snapshot authorized legacy adoption: %+v", draining)
		}
		fixture.setSnapshot(fixture.identity, "running")

		replyAccepted(t, server.Handle(ctx, legacyC8ConfigureRequest(
			lifecycle.OperationID("77500000000000000000000000000002"), 0, fixture.identity,
			fixture.configPath, fixture.stateDir)))
		journal := server.currentJournal()
		if journal.LaunchTarget == nil || journal.LaunchTarget.ConfigPath != fixture.configPath ||
			journal.LaunchTarget.StateDir != fixture.stateDir {
			t.Fatalf("legacy adoption target = %+v", journal.LaunchTarget)
		}
		if journal.AutoPolicy.Enabled {
			t.Fatal("legacy adoption enabled automatic policy")
		}
		if server.status().Core.State == lifecycle.CoreVerified {
			t.Fatal("legacy adoption invented a verified manager-owned Core")
		}
		if _, owned := server.host.LiveIdentity(); owned {
			t.Fatal("legacy adoption invented manager Child/force ownership")
		}

		stopID := lifecycle.OperationID("77500000000000000000000000000003")
		replyAccepted(t, server.Handle(ctx, stopRequest(stopID, journal.Revision, fixture.identity)))
		select {
		case <-fixture.shutdownCh:
		case <-time.After(5 * time.Second):
			t.Fatal("legacy manual stop did not send authenticated shutdown")
		}
		if fixture.shutdowns.Load() != 1 || !fixture.sawIdentity.Load() {
			t.Fatalf("legacy shutdown requests=%d identity=%v", fixture.shutdowns.Load(), fixture.sawIdentity.Load())
		}
		cleanup()
		fixture.server.Close()
		waitFor(t, 5*time.Second, func() bool {
			current, err := store.Load()
			if err != nil {
				return false
			}
			for _, receipt := range current.RecentCommands {
				if receipt.ID == stopID && receipt.State == lifecycle.CommandCompleted &&
					receipt.ResultCode == ResultCoreStopRequested {
					return true
				}
			}
			return false
		})
		completed, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if completed.ManualStop != nil || completed.AutoPolicy.Enabled {
			t.Fatalf("legacy stop left ownership/policy: %+v", completed)
		}
	})

	t.Run("manual restart refuses partial legacy authority before stop", func(t *testing.T) {
		paths, root := actualRuntimeRoot(t)
		router := buildActualRouter(t)
		candidate := stagePolicyCandidate(t, router, paths, strings.Repeat("a", 40), lifecycle.Pairing{})
		fixture := newLegacyC8Fixture(t)
		// Even matching version/commit and a matching journal target cannot
		// turn this snapshot's two Build fields into running-byte authority.
		var snapshot map[string]json.RawMessage
		if err := json.Unmarshal(fixture.snapshot.Load().([]byte), &snapshot); err != nil {
			t.Fatal(err)
		}
		snapshot["core_build"], _ = json.Marshal(control.CoreBuild{Version: candidate.Build.Version, Commit: candidate.Build.Commit})
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		fixture.snapshot.Store(raw)
		cleanup := fixture.install(t, root)
		defer cleanup()
		opts := testOptions(t, nil)
		opts.Paths = paths
		server, _ := newTestServer(t, opts)
		ctx := context.Background()
		configure := legacyC8ConfigureRequest(
			lifecycle.OperationID("77600000000000000000000000000001"), 0, fixture.identity,
			fixture.configPath, fixture.stateDir)
		configure.Payload.(*lifecycle.ConfigureTargetPayload).CandidateID = candidate.CandidateID
		replyAccepted(t, server.Handle(ctx, configure))
		journal := server.currentJournal()
		got := server.Handle(ctx, restartRequest("77600000000000000000000000000002", journal.Revision, fixture.identity, candidate.CandidateID))
		if got.Error == nil || got.Error.Code != lifecycle.CodeCoreIdentityUnverified {
			t.Fatalf("partial legacy restart accepted: %+v", got)
		}
		if fixture.shutdowns.Load() != 0 || server.currentJournal().Revision != journal.Revision || server.currentJournal().ManualStop != nil {
			t.Fatal("legacy refusal stopped source or accepted a mutation")
		}
		select {
		case <-fixture.shutdownCh:
			t.Fatal("legacy restart sent shutdown")
		default:
		}
	})
}
