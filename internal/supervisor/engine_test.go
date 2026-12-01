//go:build darwin

package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// ---------------------------------------------------------------------------
// deterministic harness
// ---------------------------------------------------------------------------

type fakeCoreClient struct {
	mu                        sync.Mutex
	harness                   *engineHarness
	lifeCalls                 int
	stopCalls                 int
	activateCalls             int
	shutdownCalls             int
	forceCalls                int
	stopResults               []error // consumed in order; nil means submitted
	stopTimes                 []time.Time
	activateErr               func() error
	activateNoApply           bool
	failLifecycleAfterAttempt bool
	activateDeadline          time.Time
}

func (f *fakeCoreClient) Lifecycle(ctx context.Context) (lifecycle.CoreLifecycle, error) {
	f.mu.Lock()
	f.lifeCalls++
	harness := f.harness
	unavailable := f.failLifecycleAfterAttempt && f.activateCalls > 0
	f.mu.Unlock()
	if unavailable {
		return lifecycle.CoreLifecycle{}, errors.New("lifecycle unavailable")
	}
	return harness.lifecycle()
}

func (f *fakeCoreClient) StopIfIdle(ctx context.Context, req lifecycle.StopIfIdleRequest) (lifecycle.StopResult, error) {
	f.mu.Lock()
	f.stopCalls++
	f.stopTimes = append(f.stopTimes, f.harness.now)
	var err error
	if len(f.stopResults) > 0 {
		err = f.stopResults[0]
		f.stopResults = f.stopResults[1:]
	}
	f.mu.Unlock()
	if err != nil {
		return lifecycle.StopResult{}, err
	}
	return lifecycle.StopResult{State: lifecycle.StopStateSubmitted, OperationID: req.OperationID}, nil
}

func (f *fakeCoreClient) Activate(ctx context.Context, op lifecycle.OperationID) error {
	f.mu.Lock()
	f.activateCalls++
	if deadline, ok := ctx.Deadline(); ok {
		f.activateDeadline = deadline
	}
	activateErr := f.activateErr
	noApply := f.activateNoApply
	f.mu.Unlock()
	if noApply {
		if activateErr != nil {
			return activateErr()
		}
		return f.harness.activate(op)
	}
	if err := f.harness.activate(op); err != nil {
		return err
	}
	if activateErr != nil {
		return activateErr()
	}
	return nil
}

type fakeEngineHost struct {
	mu             sync.Mutex
	harness        *engineHarness
	starts         []LaunchSpec
	force          int
	live           *lifecycle.Identity
	exited         bool
	verified       bool
	bindCalls      int
	bound          []CoreFacts
	startErr       error
	exitAfterStart bool
	ownership      bool
}

func (f *fakeEngineHost) Observe(context.Context) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live == nil {
		return Observation{State: ObservationAbsent}, nil
	}
	if f.exited {
		if !f.verified {
			return Observation{State: ObservationExited}, nil
		}
		return Observation{State: ObservationExited, Verified: true, Identity: f.live}, nil
	}
	if !f.verified {
		return Observation{State: ObservationRunning}, nil
	}
	return Observation{State: ObservationRunning, Verified: true, Identity: f.live}, nil
}

func (f *fakeEngineHost) LiveIdentity() (lifecycle.Identity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live == nil || f.exited || !f.verified {
		return lifecycle.Identity{}, false
	}
	return *f.live, true
}

func (f *fakeEngineHost) OwnershipIdentity() (ChildIdentity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exited {
		return lifecycle.Identity{}, false
	}
	return lifecycle.Identity{}, f.ownership
}

func (f *fakeEngineHost) Start(ctx context.Context, spec LaunchSpec) (ChildIdentity, error) {
	f.mu.Lock()
	f.starts = append(f.starts, spec)
	err := f.startErr
	f.mu.Unlock()
	if err != nil {
		return lifecycle.Identity{}, err
	}
	identity, err := f.harness.launchTarget(spec)
	if err != nil {
		return lifecycle.Identity{}, err
	}
	f.mu.Lock()
	f.verified = false
	if f.exitAfterStart {
		f.exited = true
	}
	f.mu.Unlock()
	// The spawn token and Core lifecycle identity share the PID but not the
	// manager-observed start instant; binding must not require equality.
	return ChildIdentity{PID: identity.PID, StartedAt: f.harness.now.UTC().UnixMilli()}, nil
}

func (f *fakeEngineHost) BindCoreFacts(ownership ChildIdentity, facts CoreFacts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live == nil || f.exited || facts.Identity.PID != ownership.PID || f.live.PID != ownership.PID {
		return ErrCoreIdentityMismatch
	}
	f.verified = true
	f.bindCalls++
	f.bound = append(f.bound, facts)
	return nil
}

func (f *fakeEngineHost) BindCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bindCalls
}

func (f *fakeEngineHost) ForceStop(lifecycle.Identity, lifecycle.OperationID) (bool, error) {
	f.mu.Lock()
	f.force++
	f.mu.Unlock()
	return false, nil
}

func (f *fakeEngineHost) StartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts)
}

type engineHarness struct {
	t       *testing.T
	paths   platform.RuntimePaths
	store   *JournalStore
	now     time.Time
	engine  *engine
	client  *fakeCoreClient
	host    *fakeEngineHost
	release releaseEvidence

	mu       sync.Mutex
	lc       lifecycle.CoreLifecycle
	started  map[lifecycle.OperationID]lifecycle.CoreLifecycle
	launched []lifecycle.Identity
}

func newEngineHarness(t *testing.T) *engineHarness {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	root := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.VersionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	h := &engineHarness{
		t:       t,
		paths:   paths,
		store:   store,
		now:     time.Unix(1_800_000_000, 0).UTC(),
		started: make(map[lifecycle.OperationID]lifecycle.CoreLifecycle),
	}
	h.client = &fakeCoreClient{harness: h}
	h.host = &fakeEngineHost{harness: h, ownership: true}
	h.release = releaseEvidence{
		Known: true, SourceExited: true, LocksReleased: true, PortReleased: true,
		Receipt: lifecycle.ExitReceipt{Version: ExitReceiptVersion, Clean: true, Mode: lifecycle.ExitModeMaintenance},
	}
	h.engine = &engine{
		paths:        paths,
		store:        store,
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
	return h
}

func (h *engineHarness) commit(event Event) (Journal, []Effect, error) {
	current, err := h.store.Load()
	if err != nil {
		return current, nil, err
	}
	next, effects, err := Reduce(current, event)
	if err != nil {
		return current, nil, err
	}
	if next.Revision != current.Revision {
		if err := h.store.Save(current.Revision, next); err != nil {
			return current, nil, err
		}
	}
	return next, effects, nil
}

func (h *engineHarness) current() Journal {
	journal, err := h.store.Load()
	if err != nil {
		h.t.Fatalf("load journal: %v", err)
	}
	return journal
}

func (h *engineHarness) newClient(string, string, lifecycle.Identity) (coreLifecycleClient, error) {
	return h.client, nil
}

func (h *engineHarness) releaseFor(context.Context, SourceRecord) (releaseEvidence, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.release
	out.Known = true
	out.ReceiptPresent = out.Receipt.OperationID != "" && out.Receipt.Clean &&
		validExitReceipt(out.Receipt)
	return out, nil
}

func (h *engineHarness) lifecycle() (lifecycle.CoreLifecycle, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lc, nil
}

func (h *engineHarness) setLifecycle(value lifecycle.CoreLifecycle) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lc = value
}

func (h *engineHarness) activate(op lifecycle.OperationID) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lc.GateView.Phase != lifecycle.PhaseAwaitingActivation || h.lc.GateView.OperationID == nil || *h.lc.GateView.OperationID != op {
		return errors.New("activation unavailable")
	}
	h.lc.GateView.Phase = lifecycle.PhaseRunning
	h.lc.GateView.Ready = true
	h.lc.GateView.ActivatedOperationID = &op
	return nil
}

func (h *engineHarness) launchTarget(spec LaunchSpec) (lifecycle.Identity, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var op lifecycle.OperationID
	for i := 0; i+1 < len(spec.Args); i++ {
		if spec.Args[i] == "--await-activation" {
			parsed, err := lifecycle.ParseOperationID(spec.Args[i+1])
			if err != nil {
				return lifecycle.Identity{}, err
			}
			op = parsed
		}
	}
	lc, ok := h.started[op]
	if !ok {
		return lifecycle.Identity{}, errors.New("no scripted candidate")
	}
	h.host.live = &lc.Identity
	h.host.exited = false
	h.lc = lc
	h.launched = append(h.launched, lc.Identity)
	return lc.Identity, nil
}

func (h *engineHarness) loadTarget(target TargetRecord) (coreruntime.Manifest, error) {
	return fakeManifest(target), nil
}

func (h *engineHarness) loadSource(source SourceRecord) (coreruntime.Manifest, error) {
	return coreruntime.Manifest{
		SchemaVersion: 1,
		Build:         source.Build,
		OS:            "darwin",
		Arch:          "arm64",
		MinSystem:     "26.0",
		ManagerIPC:    lifecycle.ManagerIPC{Major: 1},
		Capabilities:  []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
		ControlContract: lifecycle.ControlContract{
			Snapshot:      lifecycle.ControlSnapshotV1,
			Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats:      testFormats(),
		AutoEligible: true,
		Pairing:      lifecycle.Pairing{SourceBuildID: source.Build.BuildID, Evidence: "test-source-pair"},
	}, nil
}

func fakeManifest(target TargetRecord) coreruntime.Manifest {
	return coreruntime.Manifest{
		SchemaVersion: 1,
		Build:         target.Build,
		OS:            "darwin",
		Arch:          "arm64",
		MinSystem:     "26.0",
		ManagerIPC:    lifecycle.ManagerIPC{Major: 1},
		Capabilities:  []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
		ControlContract: lifecycle.ControlContract{
			Snapshot:      lifecycle.ControlSnapshotV1,
			Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats:      target.Formats,
		AutoEligible: target.AutoEligible,
		Pairing:      lifecycle.Pairing{SourceBuildID: target.SourceBuildID, Evidence: "test-pair"},
	}
}

func (h *engineHarness) compatible(source, target coreruntime.Manifest, live lifecycle.FormatSet) error {
	if source.Formats != target.Formats || target.Formats != live {
		return errFormatMismatchTest
	}
	if target.Pairing.SourceBuildID != source.Build.BuildID {
		return errPairTest
	}
	return nil
}

func (h *engineHarness) step() {
	h.t.Helper()
	if err := h.engine.Step(context.Background(), h.now); err != nil {
		h.t.Fatalf("step: %v", err)
	}
}

func (h *engineHarness) advance(d time.Duration) {
	h.now = h.now.Add(d)
}

// testIdentity derives a deterministic identity from a single seed byte.
func testIdentity(seed byte) lifecycle.Identity {
	return lifecycle.Identity{PID: 4000 + uint32(seed), StartedAt: 1_700_000_000_000 + int64(seed)}
}

func engineTestBuild(tag string) lifecycle.Build {
	code := sha256.Sum256([]byte("code-" + tag))
	binary := sha256.Sum256([]byte("binary-" + tag))
	commitDigest := sha256.Sum256([]byte("commit-" + tag))
	commit := hex.EncodeToString(commitDigest[:])[:40]
	return lifecycle.Build{
		Version:      "1.0." + tag,
		Commit:       commit,
		CodeSHA256:   hex.EncodeToString(code[:]),
		BinarySHA256: hex.EncodeToString(binary[:]),
		BuildID:      commit + "-" + hex.EncodeToString(binary[:]),
	}
}

func targetRecord(t *testing.T, tag, sourceTag string, configPath, stateDir string) TargetRecord {
	t.Helper()
	return targetRecordWithBuild(t, engineTestBuild(tag), sourceTag, configPath, stateDir)
}

func targetRecordWithBuild(t *testing.T, build lifecycle.Build, sourceTag, configPath, stateDir string) TargetRecord {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, platform.VersionsDirName, build.BuildID, platform.CoreExecutableName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(filepath.Dir(path), platform.RuntimeManifestName)
	if err := os.WriteFile(manifest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceBuildID := ""
	if sourceTag != "" {
		sourceBuildID = engineTestBuild(sourceTag).BuildID
	}
	return TargetRecord{
		CandidateID:       build.BuildID,
		Path:              path,
		ManifestPath:      manifest,
		Build:             build,
		Formats:           testFormats(),
		SourceBuildID:     sourceBuildID,
		Source:            "test-app",
		AutoEligible:      true,
		LaunchFingerprint: lifecycle.LaunchFingerprint(build.BinarySHA256, build, testFormats(), configPath, stateDir),
	}
}

func sourceRecord(t *testing.T, tag string, target TargetRecord, configPath, stateDir string) SourceRecord {
	t.Helper()
	build := engineTestBuild(tag)
	return SourceRecord{
		Identity:          testIdentity('s'),
		Build:             build,
		LaunchFingerprint: lifecycle.LaunchFingerprint(build.BinarySHA256, build, testFormats(), configPath, stateDir),
		ConfigPath:        configPath,
		StateDir:          stateDir,
		ConfigSHA256:      hashBytesForEngineTest([]byte("config")),
	}
}

func hashBytesForEngineTest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func scheduleJob(t *testing.T, h *engineHarness, target TargetRecord, source SourceRecord) lifecycle.OperationID {
	t.Helper()
	op, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	previous := targetRecordWithBuild(t, source.Build, source.Build.BuildID, source.ConfigPath, source.StateDir)
	previous.SourceBuildID = source.Build.BuildID
	target.SourceBuildID = source.Build.BuildID
	target.LaunchFingerprint = lifecycle.LaunchFingerprint(target.Build.BinarySHA256, target.Build, target.Formats, source.ConfigPath, source.StateDir)
	_, _, err = h.commit(ScheduleIdleEvent{
		OperationID:      op,
		ExpectedRevision: h.current().Revision,
		Source:           source,
		Target:           target,
		LaunchTarget: &lifecycle.LaunchTarget{
			ConfigPath: source.ConfigPath, StateDir: source.StateDir,
			Source: target.Source, CandidateID: target.CandidateID,
		},
		PreviousVersion: &previous,
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	h.host.live = &source.Identity
	h.host.exited = false
	h.host.verified = true
	return op
}

func liveLifecycle(identity lifecycle.Identity, build lifecycle.Build, fp string, phase lifecycle.Phase, op *lifecycle.OperationID) lifecycle.CoreLifecycle {
	return lifecycle.CoreLifecycle{
		Protocol:          lifecycle.CoreProtocolVersion,
		Identity:          identity,
		Build:             build,
		Formats:           testFormats(),
		ControlContract:   lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		LaunchFingerprint: fp,
		GateView: lifecycle.GateView{
			Phase:       phase,
			Ready:       phase == lifecycle.PhaseRunning,
			OperationID: op,
		},
		Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
	}
}

// ---------------------------------------------------------------------------
// required task tests
// ---------------------------------------------------------------------------

func TestEngineNaturalIdleNeverDrainsBusyCore(t *testing.T) {
	h := newEngineHarness(t)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", configPath, stateDir)
	source := sourceRecord(t, "source", target, configPath, stateDir)
	op := scheduleJob(t, h, target, source)
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
	h.client.stopResults = []error{ErrCoreNotIdle, ErrCoreNotIdle, ErrCoreNotIdle}

	for i := 0; i < 6; i++ {
		h.step()
		h.advance(400 * time.Millisecond)
	}
	if h.client.stopCalls != 2 {
		t.Fatalf("stop attempts=%d, want one per monotonic second", h.client.stopCalls)
	}
	for i := 1; i < len(h.client.stopTimes); i++ {
		if h.client.stopTimes[i].Sub(h.client.stopTimes[i-1]) < time.Second {
			t.Fatalf("poll interval %s under one second", h.client.stopTimes[i].Sub(h.client.stopTimes[i-1]))
		}
	}
	journal := h.current()
	if journal.Job == nil || journal.Job.State != StateWaitingIdle || journal.Job.OperationID != op {
		t.Fatalf("busy Core left waiting state: %+v", journal.Job)
	}
	if h.client.shutdownCalls != 0 || h.host.force != 0 {
		t.Fatalf("busy Core was shut down or forced: shutdown=%d force=%d", h.client.shutdownCalls, h.host.force)
	}
}

func TestEngineNeverForcesAutomaticTransactions(t *testing.T) {
	h := newEngineHarness(t)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", configPath, stateDir)
	source := sourceRecord(t, "source", target, configPath, stateDir)
	op := scheduleJob(t, h, target, source)
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))

	h.step() // stop submitted
	h.advance(36 * time.Second)
	h.step() // source still alive
	h.advance(5 * time.Second)
	h.step()
	if h.host.force != 0 || h.client.shutdownCalls != 0 {
		t.Fatalf("automatic wait produced force=%d shutdown=%d", h.host.force, h.client.shutdownCalls)
	}
	// The committed stop may later finish; the automatic restart path still
	// has no force call.
	h.host.exited = true
	h.release.Receipt = lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
		Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
		Mode: lifecycle.ExitModeMaintenance, Clean: true,
	}
	targetLifecycle := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
	h.started[op] = targetLifecycle
	h.step() // recovery authorized, start effect executed
	h.step() // verify + activate
	h.step() // completed reconciliation
	if h.host.force != 0 || h.client.shutdownCalls != 0 {
		t.Fatalf("automatic transaction used force=%d shutdown=%d", h.host.force, h.client.shutdownCalls)
	}
}

func TestEngineActivationAndSingleRestore(t *testing.T) {
	t.Run("activation only after verified launch", func(t *testing.T) {
		h := newEngineHarness(t)
		configPath := filepath.Join(t.TempDir(), "config.toml")
		stateDir := filepath.Join(t.TempDir(), "state")
		target := targetRecord(t, "target", "source", configPath, stateDir)
		source := sourceRecord(t, "source", target, configPath, stateDir)
		op := scheduleJob(t, h, target, source)
		h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
		h.host.exited = false

		h.step() // stop_if_idle submitted
		h.host.exited = true
		h.release.Receipt = lifecycle.ExitReceipt{
			Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
			Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
			Mode: lifecycle.ExitModeMaintenance, Clean: true,
		}
		targetLifecycle := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
		h.started[op] = targetLifecycle
		h.step() // recovery exit + start
		h.step() // target launched + verify + activate

		if h.host.StartCount() != 1 {
			t.Fatalf("candidate starts=%d", h.host.StartCount())
		}
		spec := h.host.starts[0]
		joined := strings.Join(spec.Args, " ")
		if !strings.Contains(joined, "--await-activation "+op.String()) {
			t.Fatalf("candidate launch missing await activation: %v", spec.Args)
		}
		if h.host.BindCount() == 0 {
			t.Fatal("launched candidate facts were never bound to the retained child")
		}
		if live, ok := h.host.LiveIdentity(); !ok || live.PID != h.host.live.PID {
			t.Fatalf("verified candidate is not bound to the host: %+v %v", live, ok)
		}
		if h.client.activateCalls == 0 {
			t.Fatal("candidate was never activated")
		}
		if h.client.activateCalls > 1 {
			t.Fatalf("activation was repeated: %d", h.client.activateCalls)
		}
		journal := h.current()
		if journal.Job.State != StateCompleted || journal.Job.Activation.OperationID == nil || *journal.Job.Activation.OperationID != op {
			t.Fatalf("activation boundary not recorded: %+v", journal.Job)
		}
		if journal.Job.RestoreAttempted {
			t.Fatal("successful activation attempted restore")
		}
	})

	t.Run("pre-activation failure restores at most once", func(t *testing.T) {
		h := newEngineHarness(t)
		configPath := filepath.Join(t.TempDir(), "config.toml")
		stateDir := filepath.Join(t.TempDir(), "state")
		target := targetRecord(t, "target", "source", configPath, stateDir)
		source := sourceRecord(t, "source", target, configPath, stateDir)
		op := scheduleJob(t, h, target, source)
		h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
		h.step()
		h.host.exited = true
		h.release.Receipt = lifecycle.ExitReceipt{
			Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
			Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
			Mode: lifecycle.ExitModeMaintenance, Clean: true,
		}
		targetLifecycle := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
		h.started[op] = targetLifecycle
		h.step() // start target
		// The candidate exits before verification succeeds.
		h.host.exited = true
		h.release.TargetExited = true
		h.release.Receipt = lifecycle.ExitReceipt{
			Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
			Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
			Mode: lifecycle.ExitModeMaintenance, Clean: true,
		}
		// Previous version is scripted as a second launch.
		previous := h.current().PreviousVersion
		if previous == nil {
			t.Fatal("missing previous version")
		}
		prevLifecycle := liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
		h.started[op] = prevLifecycle
		h.step() // target failure -> restore launch
		h.step() // restore verify/activate
		h.step()
		journal := h.current()
		if journal.Job.RestoreAttempted != true {
			t.Fatalf("restore boundary not recorded: %+v", journal.Job)
		}
		if journal.Job.State != StateRestored {
			t.Fatalf("restore state=%s, want restored", journal.Job.State)
		}
		if h.host.StartCount() > 2 {
			t.Fatalf("restore started more than once: %d", h.host.StartCount())
		}
		if journal.Job.Activation.Reached {
			t.Fatal("failed pre-activation target was marked activated")
		}
	})
}

// TestEngineSwitchRefusesFormatIdentityMismatch proves the automatic switch
// admission refuses a cross-identity pair before any stop is requested, in both
// directions: an old-format source never automatically installs a new-format
// target, and a new-format source never automatically installs an old-format
// target. Only a manual stop/install/start may cross the encrypted-key bump.
func TestEngineSwitchRefusesFormatIdentityMismatch(t *testing.T) {
	newFormats := actualFormats()
	oldFormats := newFormats
	oldFormats.RouterJSON = "router-json-v7+system-one-v1"
	if newFormats.RouterJSON == oldFormats.RouterJSON {
		t.Fatal("encrypted-key format identity was not bumped")
	}

	cases := []struct {
		name           string
		source, target lifecycle.FormatSet
	}{
		{name: "old source refuses new target", source: oldFormats, target: newFormats},
		{name: "new source refuses old target", source: newFormats, target: oldFormats},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newEngineHarness(t)
			h.engine.compatible = coreruntime.Compatible
			configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
			target := targetRecord(t, "target", "source", configPath, stateDir)
			target.Formats = tc.target
			target.LaunchFingerprint = lifecycle.LaunchFingerprint(target.Build.BinarySHA256, target.Build, target.Formats, configPath, stateDir)
			source := sourceRecord(t, "source", target, configPath, stateDir)
			source.LaunchFingerprint = lifecycle.LaunchFingerprint(source.Build.BinarySHA256, source.Build, tc.source, configPath, stateDir)

			loadSource := h.engine.loadSource
			h.engine.loadSource = func(source SourceRecord) (coreruntime.Manifest, error) {
				manifest, err := loadSource(source)
				manifest.Formats = tc.source
				return manifest, err
			}

			op, err := lifecycle.NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.commit(ScheduleIdleEvent{
				OperationID:      op,
				ExpectedRevision: h.current().Revision,
				Source:           source,
				Target:           target,
				LaunchTarget: &lifecycle.LaunchTarget{
					ConfigPath: source.ConfigPath, StateDir: source.StateDir,
					Source: target.Source, CandidateID: target.CandidateID,
				},
			}); err != nil {
				t.Fatalf("schedule: %v", err)
			}
			h.host.live = &source.Identity
			h.host.exited = false
			h.host.verified = true
			sourceLifecycle := liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil)
			sourceLifecycle.Formats = tc.source
			h.setLifecycle(sourceLifecycle)

			h.step()

			journal := h.current()
			if journal.Job == nil || journal.Job.State != StateFailed || journal.Job.ResultCode != resultCandidateInvalid {
				t.Fatalf("cross-format switch state = %+v", journal.Job)
			}
			if h.client.stopCalls != 0 || h.host.StartCount() != 0 {
				t.Fatalf("cross-format switch stopped/started: stops=%d starts=%d", h.client.stopCalls, h.host.StartCount())
			}
		})
	}
}

// TestEngineRestoreRefusesFormatIdentitySwitch covers both recovery directions
// after the encrypted-key identity change: a failed new-format target must not
// restore an old-format predecessor, and a failed old-format target must not
// restore a new-format predecessor. Recovery is only valid inside one exact
// format set.
func TestEngineRestoreRefusesFormatIdentitySwitch(t *testing.T) {
	newFormats := actualFormats()
	oldFormats := newFormats
	oldFormats.RouterJSON = "router-json-v7+system-one-v1"
	if newFormats.RouterJSON == oldFormats.RouterJSON {
		t.Fatal("encrypted-key format identity was not bumped")
	}

	cases := []struct {
		name             string
		previous, target lifecycle.FormatSet
		restores         bool
	}{
		{name: "old predecessor for a failed new target", previous: oldFormats, target: newFormats},
		{name: "new predecessor for a failed old target", previous: newFormats, target: oldFormats},
		{name: "matching formats still restore", previous: newFormats, target: newFormats, restores: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newEngineHarness(t)
			h.engine.compatible = coreruntime.Compatible
			configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
			target := targetRecord(t, "target", "source", configPath, stateDir)
			target.Formats = tc.target
			target.LaunchFingerprint = lifecycle.LaunchFingerprint(target.Build.BinarySHA256, target.Build, target.Formats, configPath, stateDir)
			source := sourceRecord(t, "source", target, configPath, stateDir)

			// Keep the source manifest on the target's format facts so the
			// pre-stop compatibility check accepts the pair; only the previous
			// version differs.
			loadSource := h.engine.loadSource
			h.engine.loadSource = func(source SourceRecord) (coreruntime.Manifest, error) {
				manifest, err := loadSource(source)
				manifest.Formats = tc.target
				return manifest, err
			}

			op, err := lifecycle.NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			previous := targetRecordWithBuild(t, source.Build, source.Build.BuildID, source.ConfigPath, source.StateDir)
			previous.Formats = tc.previous
			previous.SourceBuildID = source.Build.BuildID
			previous.LaunchFingerprint = lifecycle.LaunchFingerprint(previous.Build.BinarySHA256, previous.Build, previous.Formats, source.ConfigPath, source.StateDir)
			target.SourceBuildID = source.Build.BuildID
			if _, _, err := h.commit(ScheduleIdleEvent{
				OperationID:      op,
				ExpectedRevision: h.current().Revision,
				Source:           source,
				Target:           target,
				LaunchTarget: &lifecycle.LaunchTarget{
					ConfigPath: source.ConfigPath, StateDir: source.StateDir,
					Source: target.Source, CandidateID: target.CandidateID,
				},
				PreviousVersion: &previous,
			}); err != nil {
				t.Fatalf("schedule: %v", err)
			}
			h.host.live = &source.Identity
			h.host.exited = false
			h.host.verified = true
			sourceLifecycle := liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil)
			sourceLifecycle.Formats = tc.target
			h.setLifecycle(sourceLifecycle)

			h.step() // stop submitted
			h.host.exited = true
			h.release.Receipt = lifecycle.ExitReceipt{
				Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
				Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
				Mode: lifecycle.ExitModeMaintenance, Clean: true,
			}
			targetLifecycle := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
			targetLifecycle.Formats = tc.target
			h.started[op] = targetLifecycle
			h.step() // start target
			h.host.exited = true
			h.release.TargetExited = true
			if tc.restores {
				previousLifecycle := liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
				previousLifecycle.Formats = previous.Formats
				h.started[op] = previousLifecycle
			}
			h.step() // target failure; restore only within the same format set
			if tc.restores {
				h.step() // restore verify + activate
				h.step()
			}

			journal := h.current()
			if tc.restores {
				if journal.Job == nil || journal.Job.State != StateRestored || !journal.Job.RestoreAttempted || h.host.StartCount() != 2 {
					t.Fatalf("matching-format restore state = %+v starts=%d", journal.Job, h.host.StartCount())
				}
				return
			}
			if journal.Job == nil || journal.Job.State != StateFailed || journal.Job.RestoreAttempted {
				t.Fatalf("cross-format restore state = %+v", journal.Job)
			}
			if journal.Job.ResultCode != resultTargetExited {
				t.Fatalf("cross-format failure code = %q, want %q", journal.Job.ResultCode, resultTargetExited)
			}
			if h.host.StartCount() != 1 {
				t.Fatalf("cross-format recovery launched %d candidates", h.host.StartCount())
			}
		})
	}
}

func TestEngineActivationUncertaintyNeverAutorizesRestore(t *testing.T) {
	scenarios := []struct {
		name          string
		restartBefore bool
	}{
		{name: "same manager"},
		{name: "manager restart before exit", restartBefore: true},
	}
	for _, scenario := range scenarios {
		scenario := scenario
		t.Run(scenario.name, func(t *testing.T) {
			h := newEngineHarness(t)
			configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
			target := targetRecord(t, "target", "source", configPath, stateDir)
			source := sourceRecord(t, "source", target, configPath, stateDir)
			op := scheduleJob(t, h, target, source)
			h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
			h.step() // stop submitted
			h.host.exited = true
			h.release.Receipt = lifecycle.ExitReceipt{
				Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
				Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
				Mode: lifecycle.ExitModeMaintenance, Clean: true,
			}
			h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
			h.advance(time.Second)
			h.step() // launch + bind only
			if h.current().Job.TargetIdentity == nil {
				t.Fatalf("candidate was not bound: %+v", h.current().Job)
			}

			// Activation applies in Core, the acknowledgement is lost, and the
			// immediate lifecycle reconciliation is unavailable.
			h.client.activateErr = func() error { return errors.New("activation acknowledgement lost") }
			h.client.failLifecycleAfterAttempt = true
			h.advance(time.Second)
			h.step()
			paused := h.current()
			if paused.Job.State != StateVerifying || !boolValue(paused.Job.ActivationAttempted) {
				t.Fatalf("activation uncertainty was not durable: %+v", paused.Job)
			}
			if paused.Job.Activation.Reached || paused.Job.RestoreAttempted ||
				isTerminalJob(paused.Job.State) || h.host.StartCount() != 1 || h.host.force != 0 {
				t.Fatalf("lost activation proof changed ownership: job=%+v starts=%d force=%d",
					paused.Job, h.host.StartCount(), h.host.force)
			}

			if scenario.restartBefore {
				h.reopenEngine()
				h.reconcile()
			}
			// The target exits after a possibly successful activation.
			h.host.exited = true
			h.advance(time.Second)
			h.step()

			journal := h.current()
			if journal.Job == nil || journal.Job.State != StateVerifying {
				t.Fatalf("target exit terminalized the uncertain activation: %+v", journal.Job)
			}
			if journal.Job.ResultCode != resultActivationUnknown {
				t.Fatalf("exit did not preserve the activation-unknown fence: %q", journal.Job.ResultCode)
			}
			if journal.Job.RestoreAttempted || journal.Job.Activation.Reached {
				t.Fatalf("uncertain activation authorized a downgrade: %+v", journal.Job)
			}
			if h.host.StartCount() != 1 || h.host.force != 0 {
				t.Fatalf("automatic downgrade/force occurred: starts=%d force=%d", h.host.StartCount(), h.host.force)
			}
		})
	}
}

var (
	errCoreNotIdleForTest = &gateErrorForTest{code: "core_not_idle"}
	errFormatMismatchTest = errors.New("format mismatch")
	errPairTest           = errors.New("pair unverified")
)

type gateErrorForTest struct{ code string }

func (e *gateErrorForTest) Error() string { return e.code }

func healthConfigFile(t *testing.T, dataAddr string) string {
	t.Helper()
	base := t.TempDir()
	control, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	controlAddr := control.Addr().String()
	_ = control.Close()
	path := filepath.Join(base, "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) + "\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeLocalDataHealthRejectsRedirectAndNonConforming(t *testing.T) {
	t.Run("redirect is never followed", func(t *testing.T) {
		var targetHits int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&targetHits, 1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"alive":true,"ready":false}`)
		}))
		defer target.Close()
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/healthz", http.StatusFound)
		}))
		defer source.Close()
		if err := probeLocalDataHealth(context.Background(), healthConfigFile(t, source.Listener.Addr().String())); err == nil {
			t.Fatal("redirected health response accepted")
		}
		if atomic.LoadInt32(&targetHits) != 0 {
			t.Fatal("redirect target was contacted")
		}
	})
	for _, tc := range []struct {
		name   string
		status int
		body   string
		wantOK bool
	}{
		{"awaiting activation ready false", http.StatusServiceUnavailable, `{"alive":true,"ready":false}`, true},
		{"200 with ready false", http.StatusOK, `{"alive":true,"ready":false}`, false},
		{"ready true", http.StatusServiceUnavailable, `{"alive":true,"ready":true}`, false},
		{"missing ready", http.StatusServiceUnavailable, `{"alive":true}`, false},
		{"alive false", http.StatusServiceUnavailable, `{"alive":false,"ready":false}`, false},
		{"unknown field", http.StatusServiceUnavailable, `{"alive":true,"ready":false,"extra":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			err := probeLocalDataHealth(context.Background(), healthConfigFile(t, server.Listener.Addr().String()))
			if tc.wantOK && err != nil {
				t.Fatalf("valid awaiting health rejected: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("invalid health %d %s accepted", tc.status, tc.body)
			}
		})
	}
}

func TestEngineVerificationBudgetBoundsForwardEffects(t *testing.T) {
	t.Run("healthy after deadline is not activated", func(t *testing.T) {
		h := newEngineHarness(t)
		configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
		target := targetRecord(t, "target", "source", configPath, stateDir)
		source := sourceRecord(t, "source", target, configPath, stateDir)
		op := scheduleJob(t, h, target, source)
		h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
		h.step() // stop submitted
		h.host.exited = true
		h.release.Receipt = lifecycle.ExitReceipt{
			Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
			Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
			Mode: lifecycle.ExitModeMaintenance, Clean: true,
		}
		h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
		h.advance(time.Second)
		h.step() // recovery exit + launch + bind, no verification yet
		if h.current().Job.TargetIdentity == nil {
			t.Fatalf("candidate was not bound: %+v", h.current().Job)
		}
		h.advance(31 * time.Second)
		h.step()
		journal := h.current()
		if h.client.activateCalls != 0 {
			t.Fatalf("late healthy candidate was activated %d times", h.client.activateCalls)
		}
		if isTerminalJob(journal.Job.State) || journal.Job.ResultCode != resultVerifyTimeout {
			t.Fatalf("late candidate did not pause: state=%s code=%q", journal.Job.State, journal.Job.ResultCode)
		}
	})

	t.Run("activation carries the remaining attempt deadline", func(t *testing.T) {
		h := newEngineHarness(t)
		configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
		target := targetRecord(t, "target", "source", configPath, stateDir)
		source := sourceRecord(t, "source", target, configPath, stateDir)
		op := scheduleJob(t, h, target, source)
		h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
		h.step()
		h.host.exited = true
		h.release.Receipt = lifecycle.ExitReceipt{
			Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
			Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
			Mode: lifecycle.ExitModeMaintenance, Clean: true,
		}
		h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
		h.advance(time.Second)
		h.step() // launch + bind
		h.advance(28 * time.Second)
		h.step() // verify + activate within remaining 2s
		if h.client.activateCalls != 1 {
			t.Fatalf("activation calls=%d", h.client.activateCalls)
		}
		if h.client.activateDeadline.IsZero() {
			t.Fatal("activation call had no remaining-budget deadline")
		}
		remaining := h.client.activateDeadline.Sub(h.now)
		if remaining <= 0 || remaining > 2*time.Second {
			t.Fatalf("activation remaining budget=%s", remaining)
		}
	})
}

func TestEngineHealthFailureWithLiveCandidateKeepsReservation(t *testing.T) {
	h := newEngineHarness(t)
	configPath, stateDir := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "state")
	target := targetRecord(t, "target", "source", configPath, stateDir)
	source := sourceRecord(t, "source", target, configPath, stateDir)
	op := scheduleJob(t, h, target, source)
	h.setLifecycle(liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil))
	h.step()
	h.host.exited = true
	h.release.Receipt = lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
		Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
		Mode: lifecycle.ExitModeMaintenance, Clean: true,
	}
	h.started[op] = liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
	h.engine.dataHealth = func(context.Context, string) error { return errors.New("unhealthy") }
	h.advance(time.Second)
	h.step() // launch + bind
	h.step() // verification sees unhealthy live candidate
	journal := h.current()
	if isTerminalJob(journal.Job.State) || journal.Job.ResultCode != resultCandidateInvalid {
		t.Fatalf("live failed candidate released the transaction: state=%s code=%q", journal.Job.State, journal.Job.ResultCode)
	}
	if journal.Job.RestoreAttempted || h.host.StartCount() != 1 || h.host.force != 0 {
		t.Fatalf("live failed candidate restored/forced: restore=%v starts=%d force=%d", journal.Job.RestoreAttempted, h.host.StartCount(), h.host.force)
	}
	if h.client.activateCalls != 0 {
		t.Fatal("unhealthy candidate was activated")
	}
}

func TestCollectReleaseEvidencePreservesSourceExitAndTargetExit(t *testing.T) {
	h := newEngineHarness(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freeDataAddr := free.Addr().String()
	_ = free.Close()
	configPath := healthConfigFile(t, freeDataAddr)
	target := targetRecord(t, "target", "source", configPath, stateDir)
	source := sourceRecord(t, "source", target, configPath, stateDir)
	op := scheduleJob(t, h, target, source)
	revisionNow := func() lifecycle.Revision { return h.current().Revision }
	if _, _, err := h.commit(StopAttemptEvent{ExpectedRevision: revisionNow(), OperationID: op}); err != nil {
		t.Fatal(err)
	}
	receipt := lifecycle.ExitReceipt{
		Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity,
		Build: source.Build, LaunchFingerprint: source.LaunchFingerprint,
		Mode: lifecycle.ExitModeMaintenance, Clean: true,
	}
	if _, _, err := h.commit(RecoveryExitEvent{
		ExpectedRevision: revisionNow(), Receipt: receipt,
		LocksReleased: true, PortReleased: true, ForeignOwner: false,
	}); err != nil {
		t.Fatal(err)
	}
	targetIdentity := testIdentity('t')
	if _, _, err := h.commit(TargetLaunchedEvent{
		ExpectedRevision: revisionNow(), Identity: targetIdentity,
		LaunchFingerprint: target.LaunchFingerprint,
	}); err != nil {
		t.Fatal(err)
	}
	h.host.mu.Lock()
	h.host.live = &targetIdentity
	h.host.exited = true
	h.host.verified = true
	h.host.mu.Unlock()
	release, err := h.engine.collectReleaseEvidence(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if !release.SourceExited {
		t.Fatal("durable source exit was lost after the host switched to the target")
	}
	if !release.TargetExited {
		t.Fatal("exact target exit was not collected")
	}
	if !release.LocksReleased || !release.PortReleased || release.ForeignOwner {
		t.Fatalf("release facts = %+v", release)
	}
}
