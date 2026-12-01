package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	engineStopInterval  = time.Second
	engineVerifyBudget  = 30 * time.Second
	engineHealthTimeout = 3 * time.Second
)

var errSourcePaused = errors.New("supervisor automatic source paused")

const (
	resultCandidateInvalid     = "candidate_invalid"
	resultSourceChanged        = "source_changed"
	resultLaunchFailed         = "launch_failed"
	resultTargetExited         = "target_exited"
	resultVerifyTimeout        = "verify_timeout"
	resultActivationFailed     = "activation_failed"
	resultActivationUnknown    = "activation_unknown"
	resultRestoreFailed        = "restore_failed"
	resultTargetUnverified     = "target_unverified"
	resultRestorePaused        = "restore_paused"
	resultRestoreLaunchUnknown = "restore_launch_unknown"
	resultReleaseUnproven      = "release_unproven"
)

// coreLifecycleClient is the narrow Core control surface used by the engine.
type coreLifecycleClient interface {
	Lifecycle(context.Context) (lifecycle.CoreLifecycle, error)
	StopIfIdle(context.Context, lifecycle.StopIfIdleRequest) (lifecycle.StopResult, error)
	Activate(context.Context, lifecycle.OperationID) error
}

// engineHost is the retained Child handle used by the engine. Production uses
// *ProcessHost; it never reconstructs ownership from the journal.
type engineHost interface {
	Observe(context.Context) (Observation, error)
	LiveIdentity() (lifecycle.Identity, bool)
	OwnershipIdentity() (ChildIdentity, bool)
	Start(context.Context, LaunchSpec) (ChildIdentity, error)
	BindCoreFacts(ChildIdentity, CoreFacts) error
}

// releaseEvidence is the exact proof required before any automatic start.
type releaseEvidence struct {
	Known          bool
	SourceExited   bool
	TargetExited   bool
	LocksReleased  bool
	PortReleased   bool
	ForeignOwner   bool
	Receipt        lifecycle.ExitReceipt
	ReceiptPresent bool
}

type engineOptions struct {
	Paths    platform.RuntimePaths
	Store    *JournalStore
	Host     *ProcessHost
	Now      func() time.Time
	Test     bool
	Trust    coreruntime.TrustPolicy
	Commit   func(Event) (Journal, []Effect, error)
	Current  func() Journal
	LogCode  func(string)
	NewCore  func(configPath, stateDir string, expected lifecycle.Identity) (coreLifecycleClient, error)
	Stage    func(context.Context, string) (coreruntime.Candidate, error)
	Evidence func(context.Context, SourceRecord) (releaseEvidence, error)
	Auto     func(context.Context) error
}

// engine is the serialized natural-idle executor. All durable transitions go
// through the Task 6 reducer; every effect is executed only after its intent
// revision was persisted. External I/O never runs while a journal lock is held.
type engine struct {
	paths  platform.RuntimePaths
	store  *JournalStore
	host   engineHost
	now    func() time.Time
	test   bool
	trust  coreruntime.TrustPolicy
	commit func(Event) (Journal, []Effect, error)
	cur    func() Journal
	log    func(string)

	newClient    func(string, string, lifecycle.Identity) (coreLifecycleClient, error)
	stage        func(context.Context, string) (coreruntime.Candidate, error)
	release      func(context.Context, SourceRecord) (releaseEvidence, error)
	loadTarget   func(TargetRecord) (coreruntime.Manifest, error)
	loadSource   func(SourceRecord) (coreruntime.Manifest, error)
	configDigest func(string) (string, error)
	compatible   func(coreruntime.Manifest, coreruntime.Manifest, lifecycle.FormatSet) error
	dataHealth   func(context.Context, string) error
	autoSchedule func(context.Context) error

	mu              sync.Mutex
	lastStop        map[lifecycle.OperationID]time.Time
	verifySince     map[lifecycle.OperationID]time.Time
	launchAttempted map[lifecycle.OperationID]bool
	ownership       map[lifecycle.OperationID]ChildIdentity
	lastAuto        time.Time
}

func newEngine(opts engineOptions) (*engine, error) {
	if err := coreruntime.ValidateManagerRuntime(opts.Paths, opts.Test); err != nil {
		return nil, err
	}
	if opts.Store == nil || opts.Commit == nil || opts.Current == nil {
		return nil, fmt.Errorf("%w", ErrEventInvalid)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Trust.BundleID == "" {
		var err error
		opts.Trust, err = coreruntime.RuntimeTrustPolicy(opts.Paths)
		if err != nil {
			return nil, err
		}
	}
	e := &engine{
		paths:           opts.Paths,
		store:           opts.Store,
		host:            opts.Host,
		now:             opts.Now,
		test:            opts.Test,
		trust:           opts.Trust,
		commit:          opts.Commit,
		cur:             opts.Current,
		log:             opts.LogCode,
		newClient:       opts.NewCore,
		stage:           opts.Stage,
		release:         opts.Evidence,
		autoSchedule:    opts.Auto,
		lastStop:        make(map[lifecycle.OperationID]time.Time),
		verifySince:     make(map[lifecycle.OperationID]time.Time),
		launchAttempted: make(map[lifecycle.OperationID]bool),
		ownership:       make(map[lifecycle.OperationID]ChildIdentity),
	}
	if e.host == nil {
		return nil, fmt.Errorf("%w", ErrProcessNotRunning)
	}
	if e.newClient == nil {
		e.newClient = func(configPath, stateDir string, expected lifecycle.Identity) (coreLifecycleClient, error) {
			return NewCoreClient(configPath, stateDir, expected)
		}
	}
	if e.stage == nil {
		e.stage = func(ctx context.Context, sourceApp string) (coreruntime.Candidate, error) {
			return coreruntime.Stage(ctx, coreruntime.AppSource{Path: sourceApp}, e.paths, e.trust)
		}
	}
	if e.release == nil {
		e.release = e.collectReleaseEvidence
	}
	if e.loadTarget == nil {
		e.loadTarget = loadVerifiedTarget
	}
	if e.loadSource == nil {
		e.loadSource = loadVerifiedSource
	}
	if e.configDigest == nil {
		e.configDigest = readConfigDigest
	}
	if e.compatible == nil {
		e.compatible = coreruntime.Compatible
	}
	if e.dataHealth == nil {
		e.dataHealth = probeLocalDataHealth
	}
	return e, nil
}

func (e *engine) ensureMaps() {
	if e.lastStop == nil {
		e.lastStop = make(map[lifecycle.OperationID]time.Time)
	}
	if e.verifySince == nil {
		e.verifySince = make(map[lifecycle.OperationID]time.Time)
	}
	if e.launchAttempted == nil {
		e.launchAttempted = make(map[lifecycle.OperationID]bool)
	}
	if e.ownership == nil {
		e.ownership = make(map[lifecycle.OperationID]ChildIdentity)
	}
}

func (e *engine) logCode(code string) {
	if e.log != nil {
		e.log(code)
	}
}

// Commit is serialized with the manager's typed command admission. A comparison
// failure is a benign race and is retried by the next tick.
func (e *engine) persist(event Event) (Journal, []Effect, bool, error) {
	next, effects, err := e.commit(event)
	if err == nil {
		return next, effects, true, nil
	}
	switch {
	case errors.Is(err, ErrStaleEvent), errors.Is(err, ErrRevisionConflict),
		errors.Is(err, ErrTransactionBusy), errors.Is(err, ErrUnsafeRecovery),
		errors.Is(err, ErrJournalUncertain):
		return Journal{}, nil, false, nil
	default:
		return Journal{}, nil, false, err
	}
}

// Reconcile recovers durable intent after a manager restart. It performs no
// stop, launch or activation; Step continues only from proven state.
func (e *engine) Reconcile(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureMaps()
	journal := e.cur()
	job := journal.Job
	if job == nil || isTerminalJob(job.State) {
		return nil
	}
	switch job.State {
	case StateWaitingIdle:
		return e.reconcileWaiting(ctx, journal, job)
	case StateStopRequested:
		return e.reconcileStopRequested(ctx, journal, job)
	case StateStarting, StateVerifying:
		return e.reconcileTarget(ctx, journal, job)
	case StateRestoring:
		return e.reconcileRestore(ctx, journal, job)
	default:
		return nil
	}
}

func (e *engine) reconcileWaiting(ctx context.Context, journal Journal, job *Job) error {
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return nil
	}
	if observation.State == ObservationExited && observation.Identity != nil && *observation.Identity == job.Source.Identity {
		_, _, _, _ = e.persist(SourceExitedEvent{ExpectedRevision: journal.Revision})
		e.logCode("idle_source_already_exited")
	}
	return nil
}

func (e *engine) reconcileStopRequested(ctx context.Context, journal Journal, job *Job) error {
	evidence, err := e.release(ctx, job.Source)
	if err != nil || !evidence.Known {
		return nil
	}
	if !evidence.SourceExited || evidence.ForeignOwner || !evidence.LocksReleased || !evidence.PortReleased ||
		!evidence.ReceiptPresent {
		return nil
	}
	effect, err := e.commitRecoveryExit(journal, job, evidence)
	if err != nil || effect == nil {
		return nil
	}
	// Reconcile records the authorization; Step performs the launch.
	return nil
}

func (e *engine) reconcileTarget(ctx context.Context, journal Journal, job *Job) error {
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, lifecycle.Identity{})
	if err != nil {
		return nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return nil
	}
	if core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID &&
		(job.TargetIdentity == nil || core.Identity == *job.TargetIdentity) &&
		core.Build == job.Target.Build && core.LaunchFingerprint == job.Target.LaunchFingerprint {
		if job.TargetIdentity == nil {
			if next, _, ok, err := e.persist(TargetLaunchedEvent{
				ExpectedRevision:  journal.Revision,
				Identity:          core.Identity,
				LaunchFingerprint: core.LaunchFingerprint,
			}); err != nil || !ok {
				return nil
			} else {
				journal = next
			}
		}
		if job.State == StateStarting {
			if next, _, ok, err := e.persist(TargetVerifiedEvent{ExpectedRevision: journal.Revision}); err != nil || !ok {
				return nil
			} else {
				journal = next
			}
		}
		_, _, _, _ = e.persist(TargetActivatedEvent{
			ExpectedRevision:      journal.Revision,
			Identity:              core.Identity,
			ActivationOperationID: job.OperationID,
			Reconciled:            true,
		})
		e.logCode("core_activation_reconciled")
		return nil
	}
	if job.TargetIdentity == nil && core.Phase == lifecycle.PhaseAwaitingActivation &&
		core.Identity.PID != 0 && core.Build == job.Target.Build &&
		core.LaunchFingerprint == job.Target.LaunchFingerprint {
		_, _, _, _ = e.persist(TargetLaunchedEvent{
			ExpectedRevision:  journal.Revision,
			Identity:          core.Identity,
			LaunchFingerprint: core.LaunchFingerprint,
		})
	}
	return nil
}

func (e *engine) reconcileRestore(ctx context.Context, journal Journal, job *Job) error {
	if journal.PreviousVersion == nil {
		return nil
	}
	previous := *journal.PreviousVersion
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, lifecycle.Identity{})
	if err != nil {
		return nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return nil
	}
	if core.Build != previous.Build || core.LaunchFingerprint != previous.LaunchFingerprint {
		return nil
	}
	if core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID {
		_, _, _, _ = e.persist(RestoreCompletedEvent{ExpectedRevision: journal.Revision})
		e.logCode("core_restore_reconciled")
		return nil
	}
	if core.Phase == lifecycle.PhaseAwaitingActivation && core.OperationID != nil && *core.OperationID == job.OperationID {
		if job.RestoreIdentity == nil {
			_, _, _, _ = e.persist(RestoreBoundEvent{
				ExpectedRevision:  journal.Revision,
				Identity:          core.Identity,
				LaunchFingerprint: core.LaunchFingerprint,
			})
			e.logCode("core_restore_candidate_reconciled")
		} else if *job.RestoreIdentity != core.Identity {
			_ = e.pauseTarget(journal, job, resultRestorePaused)
		}
		return nil
	}
	if core.Phase == lifecycle.PhaseRunning {
		_ = e.pauseTarget(journal, job, resultRestorePaused)
	}
	return nil
}
func (e *engine) Step(ctx context.Context, now time.Time) error {
	if e.store != nil {
		if err := e.store.fixtureFence(); err != nil {
			return err
		}
	} else if err := fixturecoord.Fence(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureMaps()
	journal := e.cur()
	job := journal.Job
	if job == nil || isTerminalJob(job.State) {
		return e.maybeAutoSchedule(ctx, now, journal)
	}
	switch job.State {
	case StateWaitingIdle:
		return e.stepWaiting(ctx, now, journal, job)
	case StateStopRequested:
		return e.stepStopRequested(ctx, now, journal, job)
	case StateStarting:
		return e.stepStarting(ctx, now, journal, job)
	case StateVerifying:
		return e.stepVerifying(ctx, now, journal, job)
	case StateRestoring:
		return e.stepRestoring(ctx, now, journal, job)
	default:
		return nil
	}
}

// ---------------------------------------------------------------------------
// waiting / stop
// ---------------------------------------------------------------------------

func (e *engine) stepWaiting(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return nil
	}
	if observation.State == ObservationExited && observation.Identity != nil && *observation.Identity == job.Source.Identity {
		_, _, _, _ = e.persist(SourceExitedEvent{ExpectedRevision: journal.Revision})
		e.logCode("idle_source_exited")
		return nil
	}
	code, err := e.validateForStop(ctx, job)
	if err != nil {
		e.logCode(code)
		if errors.Is(err, errSourcePaused) {
			return nil
		}
		_, _, _, _ = e.persist(JobFailedEvent{ExpectedRevision: journal.Revision, ResultCode: code})
		return nil
	}
	if last, ok := e.lastStop[job.OperationID]; ok && now.Sub(last) < engineStopInterval {
		return nil
	}
	e.lastStop[job.OperationID] = now
	next, effects, ok, err := e.persist(StopAttemptEvent{ExpectedRevision: journal.Revision, OperationID: job.OperationID})
	if err != nil || !ok {
		return err
	}
	effect, found := findEffect(effects, EffectStopIfIdle)
	if !found {
		return nil
	}
	client, err := e.clientFor(effect.ConfigPath, effect.StateDir, effect.Identity)
	if err != nil {
		return nil
	}
	checkpointCtx, cancelCheckpoint := e.store.fixtureContext(ctx)
	defer cancelCheckpoint()
	stopRequest := lifecycle.StopIfIdleRequest{
		OperationID:       effect.OperationID,
		MinIdleSeconds:    effect.MinIdleSeconds,
		LaunchFingerprint: effect.LaunchFingerprint,
	}
	if err := e.store.fixtureEffect(checkpointCtx, next, effect.OperationID.String(), "stop_if_idle", true, stopRequest); err != nil {
		return err
	}
	result, err := client.StopIfIdle(ctx, stopRequest)
	if boundaryErr := e.store.fixtureEffect(checkpointCtx, next, effect.OperationID.String(), "stop_if_idle", false, struct {
		Result    lifecycle.StopResult
		Succeeded bool
	}{result, err == nil}); boundaryErr != nil {
		return boundaryErr
	}
	if err == nil && result.State == lifecycle.StopStateSubmitted {
		e.logCode("idle_stop_submitted")
		return nil
	}
	if errors.Is(err, ErrCoreNotIdle) || (err == nil && result.State == lifecycle.StopStateNotIdle) {
		_, _, _, _ = e.persist(StopBusyEvent{
			ExpectedRevision: next.Revision,
			OperationID:      job.OperationID,
			Result:           lifecycle.StopResult{State: lifecycle.StopStateNotIdle, OperationID: job.OperationID},
		})
		e.logCode("idle_stop_busy")
		return nil
	}
	// A lost stop reply is reconciled from the clean receipt; the request is
	// never re-sent from stop_requested.
	e.logCode("idle_stop_uncertain")
	return nil
}

func (e *engine) stepStopRequested(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	evidence, err := e.release(ctx, job.Source)
	if err != nil || !evidence.Known {
		return nil
	}
	if evidence.ForeignOwner {
		e.logCode("idle_foreign_owner")
		return nil
	}
	if !evidence.ReceiptPresent {
		// If the source is still running, revalidate its exact identity but never
		// send a second idle-stop request.
		if observation, observeErr := e.host.Observe(ctx); observeErr == nil &&
			observation.State == ObservationRunning {
			if _, validateErr := e.validateForStop(ctx, job); validateErr != nil {
				e.logCode("idle_source_changed_while_stopping")
			}
		}
		return nil
	}
	if !evidence.SourceExited || !evidence.LocksReleased || !evidence.PortReleased {
		return nil
	}
	effect, err := e.commitRecoveryExit(journal, job, evidence)
	if err != nil || effect == nil {
		return nil
	}
	return e.launchCandidate(ctx, *effect, job.Source)
}

func (e *engine) commitRecoveryExit(journal Journal, job *Job, evidence releaseEvidence) (*Effect, error) {
	next, effects, ok, err := e.persist(RecoveryExitEvent{
		ExpectedRevision: journal.Revision,
		Receipt:          evidence.Receipt,
		LocksReleased:    evidence.LocksReleased,
		PortReleased:     evidence.PortReleased,
		ForeignOwner:     evidence.ForeignOwner,
	})
	if err != nil || !ok {
		return nil, err
	}
	effect, found := findEffect(effects, EffectStartCandidate)
	if !found {
		return nil, nil
	}
	e.logCode("idle_recovery_authorized")
	_ = next
	return &effect, nil
}

// validateForStop re-verifies the candidate, compatible pair, live source
// identity/fingerprint and captured startup config before the atomic stop.
func (e *engine) validateForStop(ctx context.Context, job *Job) (string, error) {
	targetManifest, err := e.loadTarget(job.Target)
	if err != nil {
		return resultCandidateInvalid, err
	}
	if targetManifest.Build != job.Target.Build || targetManifest.Formats != job.Target.Formats ||
		targetManifest.AutoEligible != job.Target.AutoEligible {
		return resultCandidateInvalid, ErrProcessNotVerified
	}
	if job.Target.LaunchFingerprint != lifecycle.LaunchFingerprint(
		job.Target.Build.BinarySHA256, job.Target.Build, job.Target.Formats,
		job.Source.ConfigPath, job.Source.StateDir) {
		return resultCandidateInvalid, ErrProcessNotVerified
	}
	if job.Source.ConfigSHA256 != "" {
		digest, err := e.configDigest(job.Source.ConfigPath)
		if err != nil || digest != job.Source.ConfigSHA256 {
			return resultSourceChanged, errors.New("startup config changed")
		}
	}
	sourceManifest, err := e.loadSource(job.Source)
	if err != nil {
		return resultSourceChanged, fmt.Errorf("%w: %v", errSourcePaused, err)
	}
	if sourceManifest.Build != job.Source.Build {
		return resultSourceChanged, fmt.Errorf("%w: source build", errSourcePaused)
	}
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, job.Source.Identity)
	if err != nil {
		return resultSourceChanged, fmt.Errorf("%w: %v", errSourcePaused, err)
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return resultSourceChanged, fmt.Errorf("%w: %v", errSourcePaused, err)
	}
	if core.Identity != job.Source.Identity || core.Build != job.Source.Build ||
		core.LaunchFingerprint != job.Source.LaunchFingerprint {
		return resultSourceChanged, fmt.Errorf("%w: identity", errSourcePaused)
	}
	if core.Phase != lifecycle.PhaseRunning || !core.Ready ||
		!hasCapability(core.Capabilities, lifecycle.CapabilityIdleStop) {
		return resultSourceChanged, fmt.Errorf("%w: phase", errSourcePaused)
	}
	if err := e.compatible(sourceManifest, targetManifest, core.Formats); err != nil {
		return resultCandidateInvalid, err
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// candidate launch / verification / activation
// ---------------------------------------------------------------------------

func (e *engine) launchCandidate(ctx context.Context, effect Effect, source SourceRecord) error {
	if e.launchAttempted[effect.OperationID] {
		return nil
	}
	// The captured startup configuration is the single pre-launch guard for
	// both the recovery-exit path and the ordinary start path.
	if source.ConfigSHA256 != "" {
		if digest, err := e.configDigest(effect.ConfigPath); err != nil || digest != source.ConfigSHA256 {
			e.logCode("idle_startup_config_changed")
			_, _, _, _ = e.persist(JobFailedEvent{ExpectedRevision: e.cur().Revision, ResultCode: resultSourceChanged})
			return nil
		}
	}
	manifest, err := e.loadTarget(effect.Target)
	if err != nil || manifest.Build != effect.Target.Build || manifest.Formats != effect.Target.Formats ||
		effect.Target.LaunchFingerprint != lifecycle.LaunchFingerprint(effect.Target.Build.BinarySHA256,
			effect.Target.Build, effect.Target.Formats, effect.ConfigPath, effect.StateDir) {
		e.logCode("idle_target_invalid")
		return e.failTarget(ctx, e.cur(), e.cur().Job, resultCandidateInvalid, ActivationNotActivated, LaunchNotStarted, nil)
	}
	args := []string{
		"--config", effect.ConfigPath,
		"--state-dir", effect.StateDir,
		"serve",
		"--await-activation", effect.OperationID.String(),
	}
	checkpointCtx, cancelCheckpoint := e.store.fixtureContext(ctx)
	defer cancelCheckpoint()
	checkpointJournal := e.cur()
	if err := e.store.fixtureEffect(checkpointCtx, checkpointJournal, effect.OperationID.String(), "target_launch", true, effect.Target); err != nil {
		return err
	}
	e.launchAttempted[effect.OperationID] = true
	ownership, err := e.host.Start(ctx, LaunchSpec{
		Path:             effect.Target.Path,
		FixtureOperation: effect.OperationID.String(), FixtureRevision: uint64(e.cur().Revision), FixtureOrdinal: 1,
		Args:       args,
		Env:        coreProcessEnv(e.test, e.paths.Root),
		ConfigPath: effect.ConfigPath,
		StateDir:   effect.StateDir,
		LogPath:    filepath.Join(e.paths.LogsDir, "core-stdio.log"),
	})
	if err == nil || errors.Is(err, fixturecoord.ErrStartedUntracked) {
		e.ownership[effect.OperationID] = ownership
	}
	if boundaryErr := e.store.fixtureEffect(checkpointCtx, checkpointJournal, effect.OperationID.String(), "target_launch", false, struct {
		Ownership ChildIdentity
		Started   bool
	}{ownership, err == nil || errors.Is(err, fixturecoord.ErrStartedUntracked)}); boundaryErr != nil {
		return boundaryErr
	}
	if err != nil {
		if errors.Is(err, fixturecoord.ErrStartedUntracked) {
			e.ownership[effect.OperationID] = ownership
			return e.pauseTarget(e.cur(), e.cur().Job, resultTargetUnverified)
		}
		delete(e.ownership, effect.OperationID)
		e.logCode("idle_target_launch_failed")
		return e.failTarget(ctx, e.cur(), e.cur().Job, resultLaunchFailed, ActivationNotActivated, LaunchNotStarted, nil)
	}
	e.ownership[effect.OperationID] = ownership
	if _, exists := e.verifySince[effect.OperationID]; !exists {
		e.verifySince[effect.OperationID] = e.now()
	}
	identity, bound, bindErr := e.bindTargetFacts(ctx, effect.OperationID, effect.Target, effect.ConfigPath, effect.StateDir)
	if bindErr != nil {
		e.logCode("idle_target_bind_failed")
		return e.pauseTarget(e.cur(), e.cur().Job, resultTargetUnverified)
	}
	if bound {
		_, _, _, _ = e.persist(TargetLaunchedEvent{
			ExpectedRevision:  e.cur().Revision,
			Identity:          identity,
			LaunchFingerprint: effect.Target.LaunchFingerprint,
		})
	}
	return nil
}

// bindTargetFacts verifies the exact spawned Child PID against the verified
// lifecycle projection, then attaches those facts to the retained handle.
func (e *engine) bindTargetFacts(ctx context.Context, operation lifecycle.OperationID, target TargetRecord, configPath, stateDir string) (lifecycle.Identity, bool, error) {
	ownership, ok := e.ownership[operation]
	if !ok {
		return lifecycle.Identity{}, false, nil
	}
	client, err := e.clientFor(configPath, stateDir, lifecycle.Identity{})
	if err != nil {
		return lifecycle.Identity{}, false, nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return lifecycle.Identity{}, false, nil
	}
	if core.Identity.PID != ownership.PID {
		return lifecycle.Identity{}, false, ErrCoreIdentityMismatch
	}
	if core.Build != target.Build || core.LaunchFingerprint != target.LaunchFingerprint {
		return lifecycle.Identity{}, false, ErrCoreIdentityMismatch
	}
	if core.Phase != lifecycle.PhaseAwaitingActivation && core.Phase != lifecycle.PhaseRunning {
		return lifecycle.Identity{}, false, nil
	}
	facts, err := coreFactsFrom(core)
	if err != nil {
		return lifecycle.Identity{}, false, err
	}
	if err := e.host.BindCoreFacts(ownership, facts); err != nil {
		return lifecycle.Identity{}, false, err
	}
	return core.Identity, true, nil
}
func (e *engine) stepStarting(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	if job.TargetIdentity != nil {
		return e.verifyTarget(ctx, now, journal, job)
	}
	if _, owned := e.ownership[job.OperationID]; owned {
		identity, bound, bindErr := e.bindTargetFacts(ctx, job.OperationID, job.Target, job.Source.ConfigPath, job.Source.StateDir)
		if bindErr != nil {
			e.logCode("idle_target_bind_failed")
			if observation, observeErr := e.host.Observe(ctx); observeErr == nil &&
				observation.State == ObservationExited && observation.Identity == nil {
				return e.failTarget(ctx, journal, job, resultTargetExited, ActivationNotActivated, LaunchNotStarted, nil)
			}
			return e.pauseTarget(journal, job, resultTargetUnverified)
		}
		if bound {
			next, _, ok, err := e.persist(TargetLaunchedEvent{
				ExpectedRevision:  journal.Revision,
				Identity:          identity,
				LaunchFingerprint: job.Target.LaunchFingerprint,
			})
			if err != nil || !ok {
				return err
			}
			return e.verifyTarget(ctx, now, next, next.Job)
		}
	}
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return nil
	}
	sourceOwned := observation.Identity != nil && *observation.Identity == job.Source.Identity
	switch observation.State {
	case ObservationExited:
		if _, owned := e.ownership[job.OperationID]; owned && observation.Identity == nil {
			// The exact spawned Child exited before verified lifecycle facts were
			// bound. It was never activated and cannot be a live candidate; the
			// durable source receipt plus lock/port release still govern restore.
			return e.failTarget(ctx, journal, job, resultTargetExited, ActivationNotActivated, LaunchNotStarted, nil)
		}
		if sourceOwned {
			// The journal authorized the target start; the source handle is stale.
			return e.startNewTarget(ctx, journal, job)
		}
		if observation.Identity != nil {
			// A target was launched by an earlier manager lifetime. Record its
			// exact identity before terminal evidence.
			next, _, ok, err := e.persist(TargetLaunchedEvent{
				ExpectedRevision:  journal.Revision,
				Identity:          *observation.Identity,
				LaunchFingerprint: job.Target.LaunchFingerprint,
			})
			if err != nil || !ok {
				return err
			}
			return e.failTarget(ctx, next, job, resultTargetExited, ActivationNotActivated, LaunchExited, observation.Identity)
		}
	case ObservationRunning:
		if _, owned := e.ownership[job.OperationID]; owned {
			// The retained Child exists but its verified lifecycle facts are not
			// yet bound. Never adopt an unbound projection for launch advancement.
			if !e.withinVerifyBudget(job.OperationID, now) {
				return e.pauseTarget(journal, job, resultVerifyTimeout)
			}
			return nil
		}
		client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, lifecycle.Identity{})
		if err == nil {
			if core, coreErr := client.Lifecycle(ctx); coreErr == nil {
				if core.Build == job.Target.Build && core.LaunchFingerprint == job.Target.LaunchFingerprint &&
					(core.Phase == lifecycle.PhaseAwaitingActivation || core.Phase == lifecycle.PhaseRunning) {
					next, _, ok, err := e.persist(TargetLaunchedEvent{
						ExpectedRevision:  journal.Revision,
						Identity:          core.Identity,
						LaunchFingerprint: core.LaunchFingerprint,
					})
					if err != nil || !ok {
						return err
					}
					return e.verifyTarget(ctx, now, next, next.Job)
				}
				if observation.Identity != nil && core.Identity.PID != observation.Identity.PID {
					e.logCode("idle_foreign_target")
					return nil
				}
			}
		}
		if !e.withinVerifyBudget(job.OperationID, now) {
			return e.failTarget(ctx, journal, job, resultVerifyTimeout, ActivationNotActivated, LaunchRunning, nil)
		}
		return nil
	case ObservationAbsent:
		if _, owned := e.host.OwnershipIdentity(); owned {
			if !e.withinVerifyBudget(job.OperationID, now) {
				return e.failTarget(ctx, journal, job, resultVerifyTimeout, ActivationNotActivated, LaunchRunning, nil)
			}
			return nil
		}
		return e.startNewTarget(ctx, journal, job)
	}
	return nil
}

func (e *engine) startNewTarget(ctx context.Context, journal Journal, job *Job) error {
	evidence, err := e.release(ctx, job.Source)
	if err != nil || !evidence.Known {
		return nil
	}
	if !evidence.SourceExited || !evidence.LocksReleased || !evidence.PortReleased || evidence.ForeignOwner {
		e.logCode("idle_release_unproven")
		return nil
	}
	if job.Source.ConfigSHA256 != "" {
		if digest, err := e.configDigest(job.Source.ConfigPath); err != nil || digest != job.Source.ConfigSHA256 {
			e.logCode("idle_startup_config_changed")
			_, _, _, _ = e.persist(JobFailedEvent{ExpectedRevision: journal.Revision, ResultCode: resultSourceChanged})
			return nil
		}
	}
	effect := Effect{
		Kind:        EffectStartCandidate,
		OperationID: job.OperationID,
		Target:      job.Target,
		ConfigPath:  job.Source.ConfigPath,
		StateDir:    job.Source.StateDir,
	}
	return e.launchCandidate(ctx, effect, job.Source)
}

func (e *engine) stepVerifying(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	return e.verifyTarget(ctx, now, journal, job)
}

func (e *engine) verifyTarget(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	if job.TargetIdentity == nil {
		return nil
	}
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return nil
	}
	if observation.State == ObservationExited && observation.Identity != nil &&
		*observation.Identity == *job.TargetIdentity {
		if job.State == StateVerifying &&
			(job.ActivationAttempted == nil || *job.ActivationAttempted) {
			// The activation effect may already have opened business admission.
			// Exit alone proves process release, not nonactivation.
			return e.pauseTarget(journal, job, resultActivationUnknown)
		}
		return e.failTarget(ctx, journal, job, resultTargetExited, ActivationNotActivated, LaunchExited, job.TargetIdentity)
	}
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, *job.TargetIdentity)
	if err != nil {
		return nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		if e.attemptExpired(job.OperationID, now) {
			return e.pauseTarget(journal, job, resultVerifyTimeout)
		}
		return nil
	}
	if core.Identity != *job.TargetIdentity {
		e.logCode("idle_target_identity_changed")
		return e.pauseTarget(journal, job, resultTargetUnverified)
	}
	if core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID {
		_, _, _, _ = e.persist(TargetActivatedEvent{
			ExpectedRevision:      journal.Revision,
			Identity:              core.Identity,
			ActivationOperationID: job.OperationID,
			Reconciled:            true,
		})
		e.logCode("core_activation_reconciled")
		return nil
	}
	if core.Build != job.Target.Build || core.LaunchFingerprint != job.Target.LaunchFingerprint ||
		core.Formats != job.Target.Formats ||
		!hasCapability(core.Capabilities, lifecycle.CapabilityIdleStop) ||
		!hasCapability(core.Capabilities, lifecycle.CapabilityActivate) {
		e.logCode("idle_target_mismatch")
		return e.pauseTarget(journal, job, resultCandidateInvalid)
	}
	if core.Phase == lifecycle.PhaseRunning {
		e.logCode("idle_target_unproven_running")
		return e.pauseTarget(journal, job, resultActivationFailed)
	}
	if core.Phase != lifecycle.PhaseAwaitingActivation || core.OperationID == nil || *core.OperationID != job.OperationID {
		e.logCode("idle_target_not_awaiting")
		return e.pauseTarget(journal, job, resultCandidateInvalid)
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultVerifyTimeout)
	}
	healthCtx, cancel := e.attemptContext(ctx, job.OperationID, now)
	healthErr := e.dataHealth(healthCtx, job.Source.ConfigPath)
	cancel()
	if healthErr != nil {
		e.logCode("idle_target_unhealthy")
		return e.pauseTarget(journal, job, resultCandidateInvalid)
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultVerifyTimeout)
	}
	var effect Effect
	if job.State == StateStarting {
		next, effects, ok, err := e.persist(TargetVerifiedEvent{ExpectedRevision: journal.Revision})
		if err != nil || !ok {
			return err
		}
		journal = next
		found := false
		effect, found = findEffect(effects, EffectActivateCandidate)
		if !found {
			return nil
		}
	} else {
		effect = Effect{
			Kind:                  EffectActivateCandidate,
			OperationID:           job.OperationID,
			Target:                job.Target,
			Identity:              *job.TargetIdentity,
			LaunchFingerprint:     job.TargetLaunchFingerprint,
			ActivationOperationID: job.OperationID,
			ConfigPath:            job.Source.ConfigPath,
			StateDir:              job.Source.StateDir,
		}
	}
	return e.activate(ctx, now, journal, job, effect)
}

func (e *engine) activate(ctx context.Context, now time.Time, journal Journal, job *Job, effect Effect) error {
	if job.TargetIdentity == nil {
		return nil
	}
	client, err := e.clientFor(effect.ConfigPath, effect.StateDir, effect.Identity)
	if err != nil {
		return nil
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultVerifyTimeout)
	}
	if job.ActivationAttempted == nil || !*job.ActivationAttempted {
		next, _, ok, err := e.persist(ActivationAttemptEvent{
			ExpectedRevision: journal.Revision,
			OperationID:      job.OperationID,
		})
		if err != nil || !ok {
			return err
		}
		journal = next
		job = next.Job
	}
	activateCtx, cancel := e.attemptContext(ctx, job.OperationID, now)
	checkpointCtx, cancelCheckpoint := e.store.fixtureContext(activateCtx)
	defer cancelCheckpoint()
	if err := e.store.fixtureEffect(checkpointCtx, journal, job.OperationID.String(), "target_activation", true, effect.ActivationOperationID); err != nil {
		cancel()
		return err
	}
	activateErr := client.Activate(activateCtx, effect.ActivationOperationID)
	boundaryErr := e.store.fixtureEffect(checkpointCtx, journal, job.OperationID.String(), "target_activation", false, struct {
		Operation lifecycle.OperationID
		Succeeded bool
	}{effect.ActivationOperationID, activateErr == nil})
	cancel()
	if boundaryErr != nil {
		return boundaryErr
	}
	if activateErr == nil {
		_, _, _, _ = e.persist(TargetActivatedEvent{
			ExpectedRevision:      journal.Revision,
			Identity:              effect.Identity,
			ActivationOperationID: effect.ActivationOperationID,
		})
		e.logCode("core_activated")
		return nil
	}
	core, readErr := client.Lifecycle(ctx)
	if readErr == nil && core.ActivatedOperationID != nil && *core.ActivatedOperationID == effect.ActivationOperationID {
		_, _, _, _ = e.persist(TargetActivatedEvent{
			ExpectedRevision:      journal.Revision,
			Identity:              effect.Identity,
			ActivationOperationID: effect.ActivationOperationID,
			Reconciled:            true,
		})
		e.logCode("core_activation_reconciled")
		return nil
	}
	return e.pauseTarget(journal, job, resultActivationFailed)
}
func (e *engine) withinVerifyBudget(op lifecycle.OperationID, now time.Time) bool {
	since, ok := e.verifySince[op]
	if !ok {
		e.verifySince[op] = now
		return true
	}
	return now.Sub(since) < engineVerifyBudget
}

// attemptDeadline returns the single 30-second startup attempt boundary for one
// candidate. A later successful probe never extends it.
func (e *engine) attemptDeadline(op lifecycle.OperationID, now time.Time) time.Time {
	since, ok := e.verifySince[op]
	if !ok {
		since = now
		e.verifySince[op] = since
	}
	return since.Add(engineVerifyBudget)
}

func (e *engine) attemptExpired(op lifecycle.OperationID, now time.Time) bool {
	return !now.Before(e.attemptDeadline(op, now))
}

// attemptContext bounds a lifecycle, health or activation call by the remaining
// startup attempt budget.
func (e *engine) attemptContext(ctx context.Context, op lifecycle.OperationID, now time.Time) (context.Context, context.CancelFunc) {
	deadline := e.attemptDeadline(op, now)
	if current, ok := ctx.Deadline(); ok && current.Before(deadline) {
		deadline = current
	}
	return context.WithDeadline(ctx, deadline)
}

func (e *engine) pauseTarget(journal Journal, job *Job, code string) error {
	if job == nil {
		return nil
	}
	_, _, _, err := e.persist(PauseJobEvent{ExpectedRevision: journal.Revision, ResultCode: code})
	return err
}

func (e *engine) maybeAutoSchedule(ctx context.Context, now time.Time, journal Journal) error {
	if e.autoSchedule == nil || !journal.AutoPolicy.Enabled || journal.Candidate == nil ||
		journal.ManualStop != nil || journal.Execution != nil {
		return nil
	}
	if !e.lastAuto.IsZero() && now.Sub(e.lastAuto) < engineStopInterval {
		return nil
	}
	e.lastAuto = now
	return e.autoSchedule(ctx)
}
func (e *engine) failTarget(ctx context.Context, journal Journal, job *Job, code, activation, launch string, identity *lifecycle.Identity) error {
	if job == nil || journal.Job == nil || journal.Job.State == StateRestoring {
		return nil
	}
	if launch == LaunchRunning || launch == LaunchUnknown {
		return e.pauseTarget(journal, job, resultReleaseUnproven)
	}
	evidence, proven := e.targetEvidence(ctx, job, activation, launch, identity)
	if !proven {
		e.logCode("idle_release_unproven")
		return e.pauseTarget(journal, job, resultReleaseUnproven)
	}
	restore := e.restoreCompatible(job.Target)
	_, effects, ok, err := e.persist(TargetFailedEvent{
		ExpectedRevision:  journal.Revision,
		ResultCode:        code,
		RestoreCompatible: restore,
		Evidence:          evidence,
	})
	if err != nil || !ok {
		return err
	}
	effect, found := findEffect(effects, EffectRestorePrevious)
	if !found {
		return nil
	}
	e.logCode("idle_restore_started")
	return e.startRestore(ctx, effect)
}

// targetEvidence collects independent source-exit, target-exit and resource
// release proof. The source receipt remains the stop origin even after the
// manager's retained Child handle names the target.
func (e *engine) targetEvidence(ctx context.Context, job *Job, activation, launch string, identity *lifecycle.Identity) (TargetFailureEvidence, bool) {
	evidence := TargetFailureEvidence{Activation: activation, Launch: launch}
	if identity != nil {
		copy := *identity
		evidence.TargetIdentity = &copy
		evidence.TargetLaunchFingerprint = job.Target.LaunchFingerprint
	}
	release, err := e.release(ctx, job.Source)
	if err != nil || !release.Known {
		evidence.Launch = LaunchUnknown
		return evidence, false
	}
	evidence.SourceExited = release.SourceExited
	evidence.LocksReleased = release.LocksReleased
	evidence.PortReleased = release.PortReleased
	evidence.ForeignOwner = release.ForeignOwner
	if !release.SourceExited || !release.LocksReleased || !release.PortReleased || release.ForeignOwner {
		return evidence, false
	}
	if launch == LaunchExited {
		if !release.TargetExited || identity == nil {
			evidence.Launch = LaunchUnknown
			return evidence, false
		}
		return evidence, true
	}
	if launch == LaunchNotStarted {
		return evidence, true
	}
	evidence.Launch = LaunchUnknown
	return evidence, false
}
func (e *engine) restoreCompatible(target TargetRecord) bool {
	journal := e.cur()
	if journal.PreviousVersion == nil || journal.Job == nil {
		return false
	}
	previousManifest, err := e.loadTarget(*journal.PreviousVersion)
	if err != nil {
		return false
	}
	targetManifest, err := e.loadTarget(target)
	if err != nil {
		return false
	}
	if previousManifest.Formats != targetManifest.Formats || targetManifest.Formats != target.Formats {
		return false
	}
	return e.compatible(previousManifest, targetManifest, target.Formats) == nil
}

// ---------------------------------------------------------------------------
// one-shot restore
// ---------------------------------------------------------------------------

func (e *engine) stepRestoring(ctx context.Context, now time.Time, journal Journal, job *Job) error {
	if journal.PreviousVersion == nil {
		_, _, _, _ = e.persist(RestoreFailedEvent{ExpectedRevision: journal.Revision})
		return nil
	}
	previous := *journal.PreviousVersion
	if job.Source.ConfigSHA256 != "" {
		if digest, err := e.configDigest(job.Source.ConfigPath); err != nil || digest != job.Source.ConfigSHA256 {
			e.logCode("core_restore_config_changed")
			return e.failRestore(journal, job, resultSourceChanged)
		}
	}
	if manifest, err := e.loadTarget(previous); err != nil || manifest.Build != previous.Build ||
		manifest.Formats != previous.Formats ||
		previous.LaunchFingerprint != lifecycle.LaunchFingerprint(previous.Build.BinarySHA256,
			previous.Build, previous.Formats, job.Source.ConfigPath, job.Source.StateDir) {
		e.logCode("core_restore_candidate_changed")
		return e.failRestore(journal, job, resultCandidateInvalid)
	}

	if job.RestoreIdentity == nil {
		if job.RestoreLaunchAttempted == nil {
			// A legacy restoring journal has no explicit restore-launch progress.
			// Absence is not proof that no launch happened, so fence it.
			return e.pauseTarget(journal, job, resultRestoreLaunchUnknown)
		}
		if !*job.RestoreLaunchAttempted {
			evidence, err := e.release(ctx, job.Source)
			if err != nil || !evidence.Known {
				return nil
			}
			if !evidence.SourceExited || !evidence.LocksReleased || !evidence.PortReleased || evidence.ForeignOwner {
				e.logCode("core_restore_release_unproven")
				return nil
			}
			if _, _, ok, err := e.persist(RestoreLaunchEvent{
				ExpectedRevision: journal.Revision,
				OperationID:      job.OperationID,
			}); err != nil || !ok {
				return err
			}
			e.verifySince[job.OperationID] = now
			checkpointCtx, cancelCheckpoint := e.store.fixtureContext(ctx)
			defer cancelCheckpoint()
			checkpointJournal := e.cur()
			if err := e.store.fixtureEffect(checkpointCtx, checkpointJournal, job.OperationID.String(), "restore_launch", true, previous); err != nil {
				return err
			}
			ownership, startErr := e.host.Start(ctx, LaunchSpec{
				Path:             previous.Path,
				FixtureOperation: job.OperationID.String(), FixtureRevision: uint64(e.cur().Revision), FixtureOrdinal: 2,
				Args: []string{
					"--config", job.Source.ConfigPath,
					"--state-dir", job.Source.StateDir,
					"serve",
					"--await-activation", job.OperationID.String(),
				},
				Env:        coreProcessEnv(e.test, e.paths.Root),
				ConfigPath: job.Source.ConfigPath,
				StateDir:   job.Source.StateDir,
				LogPath:    filepath.Join(e.paths.LogsDir, "core-stdio.log"),
			})
			if startErr == nil || errors.Is(startErr, fixturecoord.ErrStartedUntracked) {
				e.ownership[job.OperationID] = ownership
			}
			if boundaryErr := e.store.fixtureEffect(checkpointCtx, checkpointJournal, job.OperationID.String(), "restore_launch", false, struct {
				Ownership ChildIdentity
				Started   bool
			}{ownership, startErr == nil || errors.Is(startErr, fixturecoord.ErrStartedUntracked)}); boundaryErr != nil {
				return boundaryErr
			}
			if startErr != nil {
				if errors.Is(startErr, fixturecoord.ErrStartedUntracked) {
					e.ownership[job.OperationID] = ownership
					return e.pauseTarget(e.cur(), e.cur().Job, resultRestorePaused)
				}
				delete(e.ownership, job.OperationID)
				e.logCode("core_restore_launch_failed")
				_, _, _, _ = e.persist(RestoreFailedEvent{ExpectedRevision: e.cur().Revision})
				return nil
			}
			e.ownership[job.OperationID] = ownership
			identity, bound, bindErr := e.bindRestoreFacts(ctx, job.OperationID, previous, job.Source.ConfigPath, job.Source.StateDir)
			if bindErr != nil {
				e.logCode("core_restore_bind_failed")
				return e.pauseTarget(e.cur(), job, resultRestorePaused)
			}
			if !bound {
				return nil
			}
			next, _, ok, err := e.persist(RestoreBoundEvent{
				ExpectedRevision:  e.cur().Revision,
				Identity:          identity,
				LaunchFingerprint: previous.LaunchFingerprint,
			})
			if err != nil || !ok {
				return err
			}
			journal = next
			job = next.Job
		} else {
			identity, bound, bindErr := e.bindRestoreFacts(ctx, job.OperationID, previous, job.Source.ConfigPath, job.Source.StateDir)
			if bindErr != nil {
				e.logCode("core_restore_bind_failed")
				return e.pauseTarget(journal, job, resultRestorePaused)
			}
			if bound {
				next, _, ok, err := e.persist(RestoreBoundEvent{
					ExpectedRevision:  journal.Revision,
					Identity:          identity,
					LaunchFingerprint: previous.LaunchFingerprint,
				})
				if err != nil || !ok {
					return err
				}
				journal = next
				job = next.Job
			} else {
				identity, phase, activated, probeErr := e.probeRestoreCandidate(ctx, job, previous)
				if probeErr == nil && activated {
					_, _, _, _ = e.persist(RestoreCompletedEvent{ExpectedRevision: journal.Revision})
					e.logCode("core_restore_reconciled")
					return nil
				}
				if probeErr == nil && phase == lifecycle.PhaseAwaitingActivation {
					next, _, ok, err := e.persist(RestoreBoundEvent{
						ExpectedRevision:  journal.Revision,
						Identity:          identity,
						LaunchFingerprint: previous.LaunchFingerprint,
					})
					if err != nil || !ok {
						return err
					}
					journal = next
					job = next.Job
				} else {
					observation, observeErr := e.host.Observe(ctx)
					if observeErr == nil && observation.State == ObservationExited &&
						observation.Identity != nil && job.RestoreIdentity != nil &&
						*observation.Identity == *job.RestoreIdentity {
						return e.failRestore(journal, job, resultTargetExited)
					}
					return e.pauseTarget(journal, job, resultRestorePaused)
				}
			}
		}
	}

	if job.RestoreIdentity == nil {
		return nil
	}
	identity := *job.RestoreIdentity
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return nil
	}
	if observation.State == ObservationExited && observation.Identity != nil && *observation.Identity == identity {
		return e.failRestore(journal, job, resultTargetExited)
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultRestorePaused)
	}
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, identity)
	if err != nil {
		return nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		if e.attemptExpired(job.OperationID, now) {
			return e.pauseTarget(journal, job, resultRestorePaused)
		}
		return nil
	}
	if core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID &&
		core.Build == previous.Build && core.LaunchFingerprint == previous.LaunchFingerprint {
		_, _, _, _ = e.persist(RestoreCompletedEvent{ExpectedRevision: journal.Revision})
		e.logCode("core_restored")
		return nil
	}
	if core.Identity != identity || core.Build != previous.Build ||
		core.LaunchFingerprint != previous.LaunchFingerprint || core.Formats != previous.Formats {
		_ = e.pauseTarget(journal, job, resultRestorePaused)
		return nil
	}
	if core.Phase == lifecycle.PhaseRunning {
		_ = e.pauseTarget(journal, job, resultRestorePaused)
		return nil
	}
	if core.Phase != lifecycle.PhaseAwaitingActivation || core.OperationID == nil || *core.OperationID != job.OperationID {
		return nil
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultVerifyTimeout)
	}
	healthCtx, cancel := e.attemptContext(ctx, job.OperationID, now)
	healthErr := e.dataHealth(healthCtx, job.Source.ConfigPath)
	cancel()
	if healthErr != nil {
		_ = e.pauseTarget(journal, job, resultRestorePaused)
		return nil
	}
	if e.attemptExpired(job.OperationID, now) {
		return e.pauseTarget(journal, job, resultVerifyTimeout)
	}
	activateCtx, cancelActivate := e.attemptContext(ctx, job.OperationID, now)
	checkpointCtx, cancelCheckpoint := e.store.fixtureContext(activateCtx)
	defer cancelCheckpoint()
	if err := e.store.fixtureEffect(checkpointCtx, journal, job.OperationID.String(), "restore_activation", true, job.OperationID); err != nil {
		cancelActivate()
		return err
	}
	activateErr := client.Activate(activateCtx, job.OperationID)
	boundaryErr := e.store.fixtureEffect(checkpointCtx, journal, job.OperationID.String(), "restore_activation", false, struct {
		Operation lifecycle.OperationID
		Succeeded bool
	}{job.OperationID, activateErr == nil})
	cancelActivate()
	if boundaryErr != nil {
		return boundaryErr
	}
	if activateErr != nil {
		core, readErr := client.Lifecycle(ctx)
		if readErr == nil && core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID {
			_, _, _, _ = e.persist(RestoreCompletedEvent{ExpectedRevision: journal.Revision})
			e.logCode("core_restored")
			return nil
		}
		return e.pauseTarget(journal, job, resultRestorePaused)
	}
	_, _, _, _ = e.persist(RestoreCompletedEvent{ExpectedRevision: journal.Revision})
	e.logCode("core_restored")
	return nil
}

func (e *engine) bindRestoreFacts(ctx context.Context, operation lifecycle.OperationID, previous TargetRecord, configPath, stateDir string) (lifecycle.Identity, bool, error) {
	ownership, ok := e.ownership[operation]
	if !ok {
		return lifecycle.Identity{}, false, nil
	}
	client, err := e.clientFor(configPath, stateDir, lifecycle.Identity{})
	if err != nil {
		return lifecycle.Identity{}, false, nil
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return lifecycle.Identity{}, false, nil
	}
	if core.Identity.PID != ownership.PID || core.Build != previous.Build ||
		core.LaunchFingerprint != previous.LaunchFingerprint {
		return lifecycle.Identity{}, false, ErrCoreIdentityMismatch
	}
	if core.Phase != lifecycle.PhaseAwaitingActivation && core.Phase != lifecycle.PhaseRunning {
		return lifecycle.Identity{}, false, nil
	}
	facts, err := coreFactsFrom(core)
	if err != nil {
		return lifecycle.Identity{}, false, err
	}
	if err := e.host.BindCoreFacts(ownership, facts); err != nil {
		return lifecycle.Identity{}, false, err
	}
	return core.Identity, true, nil
}

func (e *engine) probeRestoreCandidate(ctx context.Context, job *Job, previous TargetRecord) (lifecycle.Identity, lifecycle.Phase, bool, error) {
	client, err := e.clientFor(job.Source.ConfigPath, job.Source.StateDir, lifecycle.Identity{})
	if err != nil {
		return lifecycle.Identity{}, "", false, err
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return lifecycle.Identity{}, "", false, err
	}
	if core.Build != previous.Build || core.LaunchFingerprint != previous.LaunchFingerprint {
		return lifecycle.Identity{}, "", false, ErrCoreIdentityMismatch
	}
	if core.ActivatedOperationID != nil && *core.ActivatedOperationID == job.OperationID {
		return core.Identity, core.Phase, true, nil
	}
	if core.Phase == lifecycle.PhaseAwaitingActivation && core.OperationID != nil && *core.OperationID == job.OperationID {
		return core.Identity, core.Phase, false, nil
	}
	return core.Identity, core.Phase, false, ErrCoreIdentityMismatch
}

// failRestore terminates only when no launched candidate can still hold the
// transaction. Unknown launch outcomes and live candidates pause.
func (e *engine) failRestore(journal Journal, job *Job, code string) error {
	if job.RestoreIdentity == nil {
		if job.RestoreLaunchAttempted == nil || *job.RestoreLaunchAttempted {
			return e.pauseTarget(journal, job, resultRestorePaused)
		}
		_, _, _, _ = e.persist(RestoreFailedEvent{ExpectedRevision: journal.Revision})
		return nil
	}
	evidence, err := e.release(context.Background(), job.Source)
	if err != nil || !evidence.Known || !evidence.TargetExited || !evidence.LocksReleased ||
		!evidence.PortReleased || evidence.ForeignOwner {
		return e.pauseTarget(journal, job, resultRestorePaused)
	}
	_, _, _, _ = e.persist(RestoreFailedEvent{ExpectedRevision: journal.Revision})
	return nil
}

func (e *engine) startRestore(ctx context.Context, effect Effect) error {
	journal := e.cur()
	if journal.PreviousVersion == nil || journal.Job == nil || journal.Job.State != StateRestoring {
		return nil
	}
	return e.stepRestoring(ctx, e.now(), journal, journal.Job)
}
func (e *engine) clientFor(configPath, stateDir string, expected lifecycle.Identity) (coreLifecycleClient, error) {
	if e.newClient == nil {
		return NewCoreClient(configPath, stateDir, expected)
	}
	return e.newClient(configPath, stateDir, expected)
}

func findEffect(effects []Effect, kind EffectKind) (Effect, bool) {
	for _, effect := range effects {
		if effect.Kind == kind {
			return effect, true
		}
	}
	return Effect{}, false
}

// ---------------------------------------------------------------------------
// production verification / evidence helpers
// ---------------------------------------------------------------------------

func loadVerifiedTarget(target TargetRecord) (coreruntime.Manifest, error) {
	candidate, manifest, err := coreruntime.LoadExecutableCandidate(target.Path)
	if err != nil {
		return coreruntime.Manifest{}, err
	}
	if candidate.CandidateID != target.CandidateID || candidate.Build != target.Build ||
		candidate.Formats != target.Formats || candidate.ManifestPath != target.ManifestPath ||
		candidate.AutoEligible != target.AutoEligible {
		return coreruntime.Manifest{}, ErrProcessNotVerified
	}
	return manifest, nil
}

func loadVerifiedSource(source SourceRecord) (coreruntime.Manifest, error) {
	if source.Path == "" || source.ManifestPath == "" {
		return coreruntime.Manifest{}, ErrProcessNotVerified
	}
	candidate, manifest, err := coreruntime.LoadCandidate(source.Path)
	if err != nil {
		return coreruntime.Manifest{}, err
	}
	if candidate.Build != source.Build || candidate.ManifestPath != source.ManifestPath {
		return coreruntime.Manifest{}, ErrCoreIdentityMismatch
	}
	return manifest, nil
}

func readConfigDigest(path string) (string, error) {
	raw, err := platform.ReadPrivateFile(path, 1<<20)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func probeLocalDataHealth(parent context.Context, configPath string) error {
	if parent == nil {
		parent = context.Background()
	}
	_, dataAddr, err := ReadCoreConfigAddrs(configPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, engineHealthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+dataAddr+"/healthz", nil)
	if err != nil {
		return err
	}
	req.Host = dataAddr
	client := &http.Client{
		Timeout: engineHealthTimeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return ErrCoreRedirect
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		return errors.New("candidate local data health is not awaiting activation")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil || len(raw) == 0 || !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return errors.New("candidate local data health invalid")
	}
	var health struct {
		Alive *bool `json:"alive"`
		Ready *bool `json:"ready"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&health); err != nil || health.Alive == nil || health.Ready == nil ||
		!*health.Alive || *health.Ready {
		return errors.New("candidate local data health invalid")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("candidate local data health invalid")
	}
	return nil
}
func (e *engine) collectReleaseEvidence(ctx context.Context, source SourceRecord) (releaseEvidence, error) {
	evidence := releaseEvidence{}
	job := e.cur().Job
	observation, err := e.host.Observe(ctx)
	if err != nil {
		return evidence, err
	}
	ownershipIdentity, owned := e.host.OwnershipIdentity()
	switch observation.State {
	case ObservationExited:
		if observation.Identity != nil && *observation.Identity == source.Identity {
			evidence.SourceExited = true
		}
	case ObservationAbsent:
		if !owned || ownershipIdentity != source.Identity {
			evidence.SourceExited = true
		}
	default:
		evidence.SourceExited = false
	}
	// Once the durable recovery exit advanced the transaction, the source exit
	// was already proven by the clean maintenance receipt plus lock/port release.
	if job != nil && durableSourceExit(job) {
		evidence.SourceExited = true
	}
	stateRelease, lockErr := platform.AcquireLock(source.StateDir)
	if lockErr != nil {
		evidence.LocksReleased = false
	} else {
		evidence.LocksReleased = stateRelease() == nil
	}
	if e.test {
		held, heldErr := platform.TestCoreLockHeld(e.paths.Root)
		if heldErr != nil {
			return evidence, heldErr
		}
		evidence.LocksReleased = evidence.LocksReleased && !held
	} else {
		held, heldErr := platform.UserInstanceLockHeld()
		if heldErr != nil {
			return evidence, heldErr
		}
		evidence.LocksReleased = evidence.LocksReleased && !held
	}
	controlAddr, dataAddr, addrErr := ReadCoreConfigAddrs(source.ConfigPath)
	if addrErr != nil {
		return evidence, addrErr
	}
	evidence.PortReleased = portsFree(controlAddr) && portsFree(dataAddr)
	registry, foreign, regErr := e.registryIdentity(source)
	if regErr != nil {
		return evidence, regErr
	}
	evidence.ForeignOwner = foreign
	_ = registry
	targetIdentity := transactionTargetIdentity(job)
	switch observation.State {
	case ObservationExited:
		if targetIdentity != nil && observation.Identity != nil && *observation.Identity == *targetIdentity {
			evidence.TargetExited = true
		}
	case ObservationAbsent:
		if targetIdentity != nil && evidence.LocksReleased && evidence.PortReleased && !evidence.ForeignOwner {
			evidence.TargetExited = true
		}
	}
	receipt, receiptErr := e.readReceipt(source)
	if receiptErr != nil {
		return evidence, receiptErr
	}
	evidence.Receipt = receipt
	evidence.ReceiptPresent = receipt.OperationID != "" && validExitReceipt(receipt) &&
		receipt.OperationID == jobOperation(e.cur()) && receipt.Identity == source.Identity &&
		receipt.Build == source.Build && receipt.LaunchFingerprint == source.LaunchFingerprint &&
		receipt.Mode == lifecycle.ExitModeMaintenance && receipt.Clean
	evidence.Known = true
	return evidence, nil
}

func durableSourceExit(job *Job) bool {
	switch job.State {
	case StateStarting, StateVerifying, StateRestoring, StateRestored:
		return true
	}
	return job.Activation.Reached
}

func transactionTargetIdentity(job *Job) *lifecycle.Identity {
	if job == nil {
		return nil
	}
	if job.RestoreIdentity != nil {
		identity := *job.RestoreIdentity
		return &identity
	}
	if job.TargetIdentity != nil {
		identity := *job.TargetIdentity
		return &identity
	}
	return nil
}
func jobOperation(journal Journal) lifecycle.OperationID {
	if journal.Job == nil {
		return ""
	}
	return journal.Job.OperationID
}

func portsFree(addr string) bool {
	listener, err := net.Listen("tcp4", addr)
	if err != nil {
		return false
	}
	return listener.Close() == nil
}

func (e *engine) registryIdentity(source SourceRecord) (lifecycle.Identity, bool, error) {
	var instance platform.Instance
	var err error
	if e.test {
		instance, err = platform.ReadTestInstance(e.paths.Root)
	} else {
		instance, err = platform.ReadInstance()
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return lifecycle.Identity{}, false, nil
		}
		return lifecycle.Identity{}, true, nil
	}
	identity := lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}
	if identity.Validate() != nil {
		return identity, true, nil
	}
	if identity == source.Identity {
		return identity, false, nil
	}
	if token, owned := e.host.OwnershipIdentity(); owned && token.PID == identity.PID {
		return identity, false, nil
	}
	if job := e.cur().Job; job != nil {
		if job.RestoreIdentity != nil && identity == *job.RestoreIdentity {
			return identity, false, nil
		}
		if job.TargetIdentity != nil && identity == *job.TargetIdentity {
			return identity, false, nil
		}
	}
	return identity, true, nil
}

func (e *engine) readReceipt(source SourceRecord) (lifecycle.ExitReceipt, error) {
	journal := e.cur()
	if journal.Job == nil {
		return lifecycle.ExitReceipt{}, nil
	}
	path := filepath.Join(source.StateDir, "maintenance", journal.Job.OperationID.String()+".json")
	raw, err := platform.ReadPrivateFile(path, 64<<10)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return lifecycle.ExitReceipt{}, nil
		}
		return lifecycle.ExitReceipt{}, err
	}
	if !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return lifecycle.ExitReceipt{}, errors.New("maintenance receipt invalid")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var receipt lifecycle.ExitReceipt
	if err := decoder.Decode(&receipt); err != nil {
		return lifecycle.ExitReceipt{}, err
	}
	return receipt, nil
}
