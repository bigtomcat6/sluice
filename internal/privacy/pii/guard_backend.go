package pii

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/privacy/pii/guardort"
)

// GuardBackend is the second privacy.ModelManager of this Core; the compile-time
// assertion keeps its surface aligned with the control API the parent uses.
var _ privacy.ModelManager = (*GuardBackend)(nil)

// GuardDeps binds AstrLink Guard to the Core's install gate and cache key.
type GuardDeps struct {
	// Install is forwarded to the guard installer's operation.
	Install InstallDeps
	// CacheKey returns the caller's derived detection key. A missing callback
	// or a failed derivation disables the on-disk cache; it never fails
	// detection or installation.
	CacheKey func() ([]byte, error)
	// PolicyEpoch returns the currently published detector-selection epoch. It
	// must be a short in-memory read and is never I/O. Production wires it to the
	// repository, so a request frozen before a publication is fenced even before
	// this detector's adoption callback runs. Nil keeps the backend's own adopted
	// epoch for direct construction.
	PolicyEpoch func() uint64
	// ExperimentalFP16Model is the explicit startup opt-in for the FP16 CoreML
	// trial. It is an absolute local path to the exact pinned official model;
	// any other value disables the trial and leaves every existing engine path
	// unchanged. Production reads SLUICE_EXPERIMENTAL_GUARD_FP16_MODEL once at
	// assembly and passes it here.
	ExperimentalFP16Model string
}

// guardDetector is the loaded model's read surface. Production is
// *guard.Model; a test replaces loadGuard with its own detector. The stop
// check runs before each actual inference call, so a caller that left does not
// start another call while one already in flight still finishes. done is the
// exact per-input identity of the completed progress: done[i] is true only when
// input i was fully read, including one that found nothing or was empty, and is
// aligned to texts even when err is non-nil.
type guardDetector interface {
	FindBatchContextStop(ctx context.Context, texts []string, stop func() error) ([][]guard.Span, []bool, error)
}

// guardModel is the loaded detector. Loading is measured separately, so a
// published model is just the parsed weights. An optional engine carries its
// actual identity, its clamped thread count and the join that stops the child
// and releases the shared core reservation.
type guardModel struct {
	detector guardDetector
	engine   guardEngine
	identity privacy.ModelIdentity
	threads  int
	process  guardORTProcess
	close    func()
}

type guardWork struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// loadGuard is the model-load seam. Production verifies the bytes through the
// installer credential, then parses exactly those bytes.
func loadGuard(ctx context.Context, credential *guardCredential, installer *guardInstaller) (guardDetector, error) {
	raw, err := installer.consume(ctx, credential)
	if err != nil {
		return nil, err
	}
	if len(raw) != 3 {
		return nil, codeError(CodeVerificationFailed)
	}
	return guard.LoadBytes(raw[0], raw[1], raw[2])
}

// GuardBackend is the one AstrLink Guard detector manager of this Core instance.
// It owns a single worker, its scheduling queue, each engine's own detection
// cache and claim scope, the optional ORT CPU sidecar and the Go crash backoff.
// Its only fallback is from that sidecar to the legacy in-process Go engine of
// the same model; it never falls back to another model.
type GuardBackend struct {
	ctx      context.Context
	cancel   context.CancelFunc
	stateDir string

	installer *guardInstaller
	now       func() time.Time
	after     func(time.Duration) LoadTimer
	cacheKey  func() ([]byte, error)
	// policyEpochFn reports the published selection epoch; nil keeps this
	// backend's own adopted epoch.
	policyEpochFn func() uint64
	load          func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error)
	loadORT       func(context.Context, *guardCredential, *guardInstaller, int) (*guardModel, error)
	loadORTFP16   func(context.Context, *guardCredential, *guardInstaller, int) (*guardModel, error)

	// resolveORT and startORT are the two fixed artifact/process seams. Tests
	// replace them with synthetic helpers; production leaves them nil.
	resolveORT     func() (guardort.Artifact, error)
	ortResolveOnce sync.Once
	ortArtifact    guardort.Artifact
	ortResolveErr  error
	startORT       func(context.Context, guardort.Artifact, string, int, bool) (guardORTProcess, error)
	ortCoreLimit   func() int // live guard.Cores; overridable for synthetic resize tests

	identity     privacy.ModelIdentity
	ortIdentity  privacy.ModelIdentity
	fp16Identity privacy.ModelIdentity
	// ortSupported is this build's optional-engine capability. Production sets
	// it from the fixed release gate; tests may inject a supported value into a
	// synthetic fixture, but the gate itself is never weakened.
	ortSupported         bool
	cache                *detectionCache
	ortCache             *detectionCache
	ortCacheMu           sync.Mutex
	ortCacheClosed       bool
	ortCacheSeals        int
	ortCachePurgePending bool
	queue                *jobQueue
	claims               *claimSet
	ortClaims            *claimSet
	fp16Claims           *claimSet

	// fp16 is the explicit startup experiment. It is nil unless the operator
	// named a local, absolute pinned FP16 file. fp16Gone disables that path for
	// the rest of this process after its session fails; it never touches the
	// signed INT8 breaker.
	fp16     *guardFP16Config
	fp16Gone bool

	workerDone chan struct{}

	mu           sync.Mutex
	model        *guardModel
	ortModel     *guardModel
	active       *guardWork
	removing     bool
	loading      bool
	loadMS       int
	fails        int
	failureAt    time.Time
	ortFails     int
	ortFailureAt time.Time
	ortGone      bool
	ortRestart   bool
	lastErr      string
	closed       bool

	// adoptedEngine and adoptedThreads are the live persisted preference used
	// only to restart or unload an idle optional-engine session. The frozen
	// policy each request carries is authoritative for that attempt.
	adoptedEngine  guardEngine
	adoptedThreads int

	// policy is the detector identity the last durable policy publication
	// selected; the zero identity means no detector (disabled). policyEpoch
	// advances on every change, so a request admitted before a switch — including
	// a switch away and back — can never be resumed by the newer policy.
	policy      privacy.ModelIdentity
	policyKnown bool
	policyEpoch uint64
}

// NewGuardBackend opens the AstrLink Guard manager below stateDir. It creates
// only the guard's private directories; it never contacts a network, verifies
// an artifact or loads the model.
func NewGuardBackend(ctx context.Context, stateDir string, deps GuardDeps) (*GuardBackend, error) {
	manifest := pinnedGuardManifest()
	return newGuardBackend(ctx, stateDir, deps, manifest, loadGuard)
}

// newGuardBackend is the test seam: it takes the fixed manifest and model
// loader as explicit values, so a synthetic file set can exercise the installer
// and the queue without the real 39 MB weights.
func newGuardBackend(ctx context.Context, stateDir string, deps GuardDeps, manifest guardManifest, loader func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error)) (*GuardBackend, error) {
	if ctx == nil || stateDir == "" || filepath.Clean(stateDir) == "." {
		return nil, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx.Err() != nil {
		return nil, &privacy.Error{Code: privacy.CodeCanceled}
	}
	absolute, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	lifecycle, cancel := context.WithCancel(ctx)
	installer, err := newGuardInstaller(lifecycle, absolute, manifest, deps.Install)
	if err != nil {
		cancel()
		return nil, backendError(err)
	}
	dir := guardCacheDirectory(absolute)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		cancel()
		return nil, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}

	queue := newJobQueue()
	backend := &GuardBackend{
		ctx:            lifecycle,
		cancel:         cancel,
		stateDir:       absolute,
		installer:      installer,
		now:            time.Now,
		after:          func(d time.Duration) LoadTimer { return realLoadTimer{timer: time.NewTimer(d)} },
		cacheKey:       deps.CacheKey,
		policyEpochFn:  deps.PolicyEpoch,
		load:           loader,
		identity:       manifest.Identity(),
		ortIdentity:    guardORTIdentity(manifest.Identity()),
		fp16Identity:   guardFP16Identity(manifest.Identity()),
		ortSupported:   platform.PrivacyORTEngineSupported(),
		ortCoreLimit:   guard.Cores,
		cache:          newDetectionCache(dir, nil),
		queue:          queue,
		workerDone:     make(chan struct{}),
		adoptedEngine:  guardEngineGo,
		adoptedThreads: privacy.DefaultModelEngineThreads,
		fp16:           newGuardFP16Config(deps.ExperimentalFP16Model),
	}
	backend.claims = newClaimSet(queue.signal)
	backend.ortClaims = newClaimSet(queue.signal)
	backend.fp16Claims = newClaimSet(queue.signal)
	queue.refresh = func(job *findJob) { backend.guardScannable(job, job.workState().(*guardState)) }
	if backend.load == nil {
		backend.load = loadGuard
	}
	go backend.cache.loop()
	go backend.worker()
	return backend, nil
}

// ArtifactIdentity is the fixed guard manifest projection: an in-memory read,
// never a disk or key operation.
func (b *GuardBackend) ArtifactIdentity() privacy.ModelIdentity {
	if b == nil {
		return privacy.ModelIdentity{}
	}
	return b.identity
}

// Status merges the installer's artifact state with this Core's detector state.
// It reads no file and calls no key callback.
func (b *GuardBackend) Status() privacy.ModelStatus {
	if b == nil {
		return privacy.ModelStatus{Device: privacy.ModelDeviceUnknown}
	}
	status := b.installer.Status()
	b.mu.Lock()
	model := b.model
	ortModel := b.ortModel
	loading, loadMS, lastErr := b.loading, b.loadMS, b.lastErr
	fails, until := b.failuresLocked()
	b.mu.Unlock()
	requests, previews := b.queue.counts()
	status.Waiting = requests + previews
	status.Loading = loading
	status.FailureCount = fails
	status.BackoffUntilMS = until
	if (model != nil || ortModel != nil) && !status.Downloading {
		status.Running = true
		status.GPU = false
		status.Device = privacy.ModelDeviceCPU
		status.LoadMS = loadMS
	} else {
		status.Device = privacy.ModelDeviceUnknown
	}
	if lastErr != "" && status.ErrorCode == "" {
		status.ErrorCode = lastErr
	}
	return status
}

// failuresLocked reports the consecutive detector failures and, while the crash
// backoff is still in force, the instant the next attempt is allowed. It is
// called with b.mu held, so the count and deadline come from one consistent
// state.
func (b *GuardBackend) failuresLocked() (int, int64) {
	if b.fails <= 0 {
		return 0, 0
	}
	deadline := b.lastAttempt().Add(backoffAfter(b.fails))
	if !b.now().Before(deadline) {
		return b.fails, 0
	}
	return b.fails, deadline.UnixMilli()
}

// Verify revalidates the private artifacts from their actual bytes without
// loading the model. The installer's credential is discarded: an enable check
// never starts anything, and it must not allocate the full model as a side
// effect. The next detection takes its own fresh credential.
func (b *GuardBackend) Verify(ctx context.Context) error {
	if b == nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	credential, err := b.installer.Verify(ctx)
	if err != nil {
		return backendError(err)
	}
	_ = credential
	return nil
}

// StartDownload creates or reports the single installation operation.
func (b *GuardBackend) StartDownload() (privacy.DownloadReceipt, error) {
	if b == nil {
		return privacy.DownloadReceipt{}, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	receipt, err := b.installer.Start()
	if err != nil {
		return privacy.DownloadReceipt{}, backendError(err)
	}
	return receipt, nil
}

// CancelDownload stops the current download and keeps its safe resume parts.
func (b *GuardBackend) CancelDownload() {
	if b == nil {
		return
	}
	b.installer.Cancel()
}

// Remove ends affected inference, fences and clears the detection cache and then
// removes the private artifacts. It reports only the actual result.
func (b *GuardBackend) Remove(ctx context.Context) error {
	if b == nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	b.mu.Lock()
	if b.removing || b.closed {
		b.mu.Unlock()
		return backendError(codeError(CodeBusy))
	}
	b.removing = true
	b.cache.fence()
	ortCache := b.sealORTCache()
	queued := b.queue.detachAll()
	active := b.active
	b.mu.Unlock()
	failJobs(queued, codeError(CodeCanceled), b.now())
	defer func() {
		b.mu.Lock()
		b.removing = false
		b.mu.Unlock()
		b.unsealORTCache()
	}()
	if active != nil {
		active.cancel()
		select {
		case <-active.done:
		case <-ctx.Done():
			return backendError(ctx.Err())
		}
	}
	b.dropModel()
	if err := b.cache.reset(ctx); err != nil {
		return backendError(err)
	}
	if err := b.resetORTCache(ctx, ortCache); err != nil {
		return backendError(err)
	}
	_ = os.RemoveAll(guardORTModelDirectory(b.stateDir))
	if err := b.installer.Remove(ctx); err != nil {
		return backendError(err)
	}
	return nil
}

// ResetCache fences the cache first, then waits for started writes to settle and
// clears the in-memory and on-disk results.
func (b *GuardBackend) ResetCache(ctx context.Context) error {
	if b == nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	b.mu.Lock()
	b.ortRestart = true
	b.mu.Unlock()
	b.queue.signal()
	b.cache.fence()
	ortCache := b.sealORTCache()
	defer b.unsealORTCache()
	if err := b.cache.reset(ctx); err != nil {
		return backendError(err)
	}
	return backendError(b.resetORTCache(ctx, ortCache))
}

// Close stops the download, refuses and cancels queued work, unloads the model,
// persists nothing further and joins the cache writer and worker.
func (b *GuardBackend) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()

	b.queue.failAll(codeError(CodeCanceled), b.now())
	b.cancel()

	joinCtx, joinCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer joinCancel()
	var firstErr error
	select {
	case <-b.workerDone:
	case <-joinCtx.Done():
		firstErr = joinCtx.Err()
	}
	reclaimCtx, reclaimCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer reclaimCancel()
	b.dropModel()
	if err := b.cache.settle(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := b.cache.flush(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	b.cache.stopAndWait()
	if err := b.stopORTCache(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := b.installer.CancelAndWait(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		return backendError(firstErr)
	}
	return nil
}

// Find runs one guard detection request. A cache hit returns at once with zero
// wait; a request that needs the model waits in the queue until the worker
// claims it or its context ends. The whole-request text total is not a limit
// here: the worker looks up each text in the cache and reads only the misses in
// successive bounded calls, yielding to the queue after every call. The returned
// labels are the parent engine's supported helper labels.
func (b *GuardBackend) Find(ctx context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
	result := privacy.FindResult{ModelArtifact: expected}
	if ctx == nil {
		return result, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if priority != privacy.RequestPriority && priority != privacy.PreviewPriority {
		return result, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if expected != b.identity {
		// An identity mismatch fails before any queue slot or cache read, and
		// never falls back to the current status.
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	if err := ctx.Err(); err != nil {
		return result, backendError(err)
	}
	var chunked []bool
	for i, text := range texts {
		if !utf8.ValidString(text) {
			return result, &privacy.Error{Code: privacy.CodeInvalid}
		}
		if len(text) > guardPieceBytes {
			if chunked == nil {
				chunked = make([]bool, len(texts))
			}
			chunked[i] = true
		}
	}
	if len(texts) == 0 {
		return result, nil
	}
	engine, threads := b.requestEngine(ctx)
	if engine == guardEngineORT {
		if err := b.ensureORTCache(); err != nil {
			// A cache-directory failure is local state, not a helper failure:
			// it must not authorize a Go retry or open the optional breaker.
			return result, backendError(err)
		}
		if b.ortBackedOff() {
			return result, guardORTFallbackError(&privacy.Error{Code: privacy.CodeConfigurationUnavailable})
		}
	}
	cache := b.engineCache(engine)
	if cache == nil && !engine.experimentalFP16() {
		// The cache is required by both a lookup and a Find; its absence here is
		// a local lifecycle refusal, not evidence the helper failed. The trial
		// engine is the one deliberate exception: it keeps no persistent cache.
		return result, backendError(&privacy.Error{Code: privacy.CodeConfigurationUnavailable})
	}
	b.mu.Lock()
	closed, removing := b.closed, b.removing
	b.mu.Unlock()
	if closed {
		return result, &privacy.Error{Code: privacy.CodeCanceled}
	}
	if removing {
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	if err := ctx.Err(); err != nil {
		return result, backendError(err)
	}
	epoch := b.dispatchEpoch(ctx)
	if b.policyRejects(priority, expected, epoch) {
		// The durable policy no longer selects this detector for this request.
		// Release it before it can read the cache or join a queue whose calls
		// the request must not make; the existing 504 is the retryable code
		// clients already retry.
		return result, errPolicySwitched
	}

	// A result already in this engine's own cache needs no queue and no model
	// call. A current real request reaches this point only with its frozen
	// selection epoch still live, so a switched request never adopts an old
	// detector's result.
	key, keyOK := b.cacheKeyForEngine(engine)
	var generation uint64
	if cache != nil {
		generation = cache.generationNow()
	}
	if keyOK {
		if matches, ok := cachedMatchesOn(cache, key, generation, texts); ok {
			// The result is a boundary of its own: a publication that landed
			// while the cache was read releases the request instead of letting
			// it adopt the retired detector's result.
			if b.policyRejects(priority, expected, epoch) {
				return result, errPolicySwitched
			}
			result.Matches = matches
			result.Chunked = chunked
			result.ActualModelArtifact = b.actualEngineIdentity(engine)
			return result, nil
		}
	}

	job := newFindJob(ctx, texts, priority, expected, epoch, b.queue.nextSequence(), b.now())
	job.engine = engine
	job.threads = threads
	job.admit(generation)
	backedOff := false
	if engine == guardEngineORT {
		backedOff = b.ortBackedOff()
	} else if engine == guardEngineGo {
		backedOff = b.backedOff()
	}
	if backedOff {
		if engine == guardEngineORT {
			return result, guardORTFallbackError(&privacy.Error{Code: privacy.CodeConfigurationUnavailable})
		}
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return result, &privacy.Error{Code: privacy.CodeCanceled}
	}
	if b.removing {
		b.mu.Unlock()
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	// Policy admission and enqueue are decided under one lock, so a publication
	// that lands while this request is admitted either releases it here or finds
	// it in the queue and drains it.
	if !b.admitPolicyLocked(priority, expected, epoch) {
		b.mu.Unlock()
		return result, errPolicySwitched
	}
	if engine.experimentalFP16() && b.fp16Gone {
		b.mu.Unlock()
		if err := guardCallerContextError(ctx); err != nil {
			return result, backendError(err)
		}
		return result, retiredFP16Error()
	}
	// Register the cache misses while serialized with cache publication. A
	// concurrent result is either in the cache or in the registered claim.
	state := b.guardPrepare(job, key, keyOK)
	job.setWork(state)
	job.setAbandon(func() { b.releaseGuardClaims(job) })
	enqueued, closed := b.queue.add(job)
	b.mu.Unlock()
	if !enqueued {
		b.releaseGuardClaims(job)
		if closed {
			return result, &privacy.Error{Code: privacy.CodeCanceled}
		}
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	select {
	case outcome := <-job.done:
		result.Wait = outcome.wait
		if outcome.err != nil {
			if errors.Is(outcome.err, privacy.ErrDetectorFP16Fallback) {
				if err := guardCallerContextError(ctx); err != nil {
					return result, backendError(err)
				}
				return result, guardORTFP16FallbackError(backendError(outcome.err))
			}
			if errors.Is(outcome.err, privacy.ErrDetectorFallback) {
				return result, guardORTFallbackError(backendError(outcome.err))
			}
			return result, backendError(outcome.err)
		}
		result.Matches = outcome.matches
		result.Chunked = chunked
		result.ActualModelArtifact = outcome.actualIdentity
		return result, nil
	case <-ctx.Done():
		if b.queue.remove(job) {
			b.abandonGuardJob(job)
		}
		result.Wait = job.waitAt(b.now())
		return result, backendError(ctx.Err())
	}
}

// AdoptPolicy records the detector identity and selection epoch the durable
// policy just published, then releases this detector's real requests that froze
// an older epoch. A preview is left alone: it selects its own detector and is
// never dispatched. The snapshot is already visible to Freeze when this runs, so
// a caller released here retries against the new epoch.
func (b *GuardBackend) AdoptPolicy(selection privacy.ModelIdentity, epoch uint64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.policyKnown && b.policy == selection && b.policyEpoch == epoch {
		b.mu.Unlock()
		return
	}
	b.policyKnown = true
	b.policy = selection
	b.policyEpoch = epoch
	// A detector-selection change tears down the optional session after any
	// active call finishes; its cache and cached results stay under their own
	// identity for a later toggle back.
	b.ortRestart = true
	requests := b.queue.detachStale(epoch)
	b.mu.Unlock()
	b.queue.signal()
	// A retry may immediately consult Guard as the alternate cache. Publish
	// every retired turn's complete texts before any waiter gets its 504;
	// only queue persistence on the existing disk owner, never wait for it.
	for _, job := range requests {
		state, _ := job.workState().(*guardState)
		b.publishGuardState(b.ctx, job, state)
	}
	failJobs(requests, errPolicySwitched, b.now())
}

// dispatchEpoch is the detector-selection epoch this call is bound to. A request
// carries the epoch its policy froze; a direct call without one falls back to
// the live epoch, preserving the previous admission behavior.
func (b *GuardBackend) dispatchEpoch(ctx context.Context) uint64 {
	if epoch, ok := privacy.DetectorEpochFromContext(ctx); ok {
		return epoch
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.policyEpochFn != nil {
		return b.policyEpochFn()
	}
	return b.policyEpoch
}

// admitPolicyLocked reports whether this request may join the queue under the
// live published policy. Only a real request is bound to the live selection: a
// preview names its own detector in its frozen policy. When the repository
// epoch is wired, equality with it is the whole fence: the frozen settings and
// epoch were published together, so the engine already selected this detector.
func (b *GuardBackend) admitPolicyLocked(priority privacy.Priority, expected privacy.ModelIdentity, epoch uint64) bool {
	if priority != privacy.RequestPriority {
		return true
	}
	if b.policyEpochFn != nil {
		return epoch == b.policyEpochFn()
	}
	if !b.policyKnown {
		return true
	}
	return b.policyEpoch == epoch && b.policy == expected
}

// policyRejects is the unlocked projection of admitPolicyLocked.
func (b *GuardBackend) policyRejects(priority privacy.Priority, expected privacy.ModelIdentity, epoch uint64) bool {
	if priority != privacy.RequestPriority {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.admitPolicyLocked(priority, expected, epoch)
}

// switched reports that the live durable policy no longer selects this detector
// for a real request that was already admitted. Such a request stops at the
// current call boundary; a switch away and back bumps the epoch twice, so it can
// never resume.
func (b *GuardBackend) switched(job *findJob) bool {
	if job.priority != privacy.RequestPriority {
		return false
	}
	if b.policyEpochFn != nil {
		return job.policyEpoch != b.policyEpochFn()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.policyKnown {
		return false
	}
	return b.policyEpoch != job.policyEpoch || b.policy != job.expected
}

// workContext is the bounded drain context for one claimed batch. A caller's
// cancellation no longer reaches the model, but the operation's own deadline
// and Core shutdown still do. ownDeadline reports that the chosen bound is the
// caller's own deadline rather than the internal drainGrace: the two can have
// the same instant, so the drain timer may expire before requestCtx.Err()
// observes it, and only the caller's own bound is a requester decision.
func (b *GuardBackend) workContext(ctx, activeCtx context.Context) (work context.Context, ownDeadline bool, closeWork context.CancelFunc) {
	deadline := time.Now().Add(drainGrace)
	if own, ok := ctx.Deadline(); ok && !deadline.Before(own) {
		deadline = own
		ownDeadline = true
	}
	drain, cancelDrain := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	stop := context.AfterFunc(activeCtx, cancelDrain)
	return drain, ownDeadline, func() {
		stop()
		cancelDrain()
	}
}

// cacheKeyFor derives this Core's cache identity. A missing callback or an
// unavailable key disables the cache; it never fails detection or installation.
func (b *GuardBackend) cacheKeyFor() (cacheKey, bool) {
	return b.cacheKeyForEngine(guardEngineGo)
}

// cacheKeyForEngine derives one engine's own cache identity. The legacy Go
// engine uses exactly the previous identity and directory; only the optional
// engine appends its engine and helper pair fields.
func (b *GuardBackend) cacheKeyForEngine(engine guardEngine) (cacheKey, bool) {
	if engine.experimentalFP16() {
		// The trial deliberately keeps no persistent detection cache, so no
		// FP16 result can ever be read as a signed INT8 result.
		return cacheKey{}, false
	}
	if b.cacheKey == nil {
		return cacheKey{}, false
	}
	base, err := b.cacheKey()
	if err != nil || len(base) == 0 {
		return cacheKey{}, false
	}
	identity, cache := b.identity, b.cache
	if engine == guardEngineORT {
		identity, cache = b.ortIdentity, b.optionalORTCache()
	}
	if cache == nil {
		return cacheKey{}, false
	}
	key, err := deriveCacheKey(base, identity)
	if err != nil {
		return cacheKey{}, false
	}
	cache.use(key)
	return key, true
}

// cachedMatches reports every text from this detector's cache in one
// generation. A partial hit still queues the whole request, and the worker
// re-checks each text, so a text cached meanwhile is never read again.
func (b *GuardBackend) cachedMatches(key cacheKey, generation uint64, texts []string) ([][]privacy.Found, bool) {
	return cachedMatchesOn(b.cache, key, generation, texts)
}

func cachedMatchesOn(cache *detectionCache, key cacheKey, generation uint64, texts []string) ([][]privacy.Found, bool) {
	if cache == nil {
		return nil, false
	}
	matches := make([][]privacy.Found, len(texts))
	for index, text := range texts {
		spans, ok := cache.get(key, text, generation)
		if !ok {
			return nil, false
		}
		matches[index] = spans
	}
	return matches, true
}

func (b *GuardBackend) backedOff() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fails > 0 && b.now().Before(b.lastAttempt().Add(backoffAfter(b.fails)))
}

func (b *GuardBackend) lastAttempt() time.Time {
	if b.failureAt.IsZero() {
		return b.now()
	}
	return b.failureAt
}

// succeeded clears the consecutive failure state and the last fixed code after
// a complete detection succeeded.
func (b *GuardBackend) succeeded() {
	b.mu.Lock()
	b.fails = 0
	b.failureAt = time.Time{}
	b.lastErr = ""
	b.mu.Unlock()
}

// refused records the latest fixed code without changing the crash count,
// backoff deadline or whether the model is loaded.
func (b *GuardBackend) refused(code string) {
	b.mu.Lock()
	b.lastErr = code
	b.mu.Unlock()
}

// assetStateError reports an installer result about the asset set itself (not
// installed, not the pinned bytes, or no helper for this target). It is not a
// model crash, and it happens before any process exists, so neither backend may
// start a time backoff for it: a request that found the model missing must be
// able to use it as soon as an install completes.
func assetStateError(err error) bool {
	var layer *Error
	if !errors.As(err, &layer) || layer == nil {
		return false
	}
	switch layer.Code {
	case CodeNotInstalled, CodeVerificationFailed, CodeCredentialInvalid, CodeUnsupported,
		CodeDownloadFailed, CodeDownloadCorrupt, CodeDiskFull, CodeInstallFailed:
		return true
	}
	return false
}

// failed records one consecutive failure and its fixed code. A canceled or
// timed-out request is a caller's decision, not a model crash.
func (b *GuardBackend) failed(ctx context.Context, err error) {
	if err == nil || (ctx != nil && ctx.Err() != nil) || b.ctx.Err() != nil {
		return
	}
	code := CodeHelperFailed
	var layer *Error
	if errors.As(err, &layer) && layer != nil && layer.Code != "" {
		code = layer.Code
	}
	b.mu.Lock()
	b.fails++
	b.failureAt = b.now()
	b.lastErr = code
	b.mu.Unlock()
}

// worker owns model inference and idle unload.
func (b *GuardBackend) worker() {
	defer close(b.workerDone)
	var idle LoadTimer
	stopIdle := func() {
		if idle != nil {
			idle.Stop()
			idle = nil
		}
	}
	defer stopIdle()
	for {
		select {
		case <-b.ctx.Done():
			b.queue.failAll(codeError(CodeCanceled), b.now())
			return
		case <-b.queue.wake:
		case <-timerCh(idle):
			if requests, previews := b.queue.counts(); requests+previews == 0 {
				b.dropModel()
			}
		}
		stopIdle()
		b.reconcileEngine()
		for b.runNext() {
		}
		b.reconcileEngine()
		if b.currentModel() != nil || b.currentORTModel() != nil {
			idle = b.after(idleTimeout)
		}
	}
}

// Claim and register under the removal lock so no job slips past the drain.
func (b *GuardBackend) runNext() bool {
	b.mu.Lock()
	if b.removing || b.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	job := b.queue.next()
	if job == nil {
		b.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(b.ctx)
	active := &guardWork{cancel: cancel, done: make(chan struct{})}
	b.active = active
	b.mu.Unlock()
	b.runJob(ctx, job)
	cancel()
	b.mu.Lock()
	b.active = nil
	close(active.done)
	b.mu.Unlock()
	return true
}

// currentModel returns the loaded Go model under the detector lock.
func (b *GuardBackend) currentModel() *guardModel {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.model
}

// currentORTModel returns the loaded optional-engine model under the lock.
func (b *GuardBackend) currentORTModel() *guardModel {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ortModel
}

// dropModel removes both loaded models and joins the optional child outside the
// lock. The Go model is pure memory, so only the optional engine can block.
func (b *GuardBackend) dropModel() {
	b.mu.Lock()
	goModel, ortModel := b.model, b.ortModel
	b.model, b.ortModel = nil, nil
	b.loadMS = 0
	b.mu.Unlock()
	if ortModel != nil && ortModel.close != nil {
		ortModel.close()
	}
	_ = goModel
}

// dropModelEngine removes and joins one engine's loaded model.
func (b *GuardBackend) dropModelEngine(engine guardEngine) {
	b.mu.Lock()
	var model *guardModel
	if engine.usesORT() {
		model, b.ortModel = b.ortModel, nil
	} else {
		model, b.model = b.model, nil
	}
	b.mu.Unlock()
	if model != nil && model.close != nil {
		model.close()
	}
}

// installModel publishes a loaded model under its own engine slot.
func (b *GuardBackend) installModel(model *guardModel, loadMS int, engine guardEngine) {
	var old *guardModel
	b.mu.Lock()
	if engine.usesORT() {
		old, b.ortModel = b.ortModel, model
	} else {
		b.model = model
	}
	b.loadMS = loadMS
	b.mu.Unlock()
	if old != nil && old.close != nil {
		old.close()
	}
}

// runJob runs at most one detector call for one claimed job, then puts the job
// back so the worker re-selects the shortest remaining work. The job keeps its
// per-text progress between turns; a real request whose live policy selection
// changed stops at the call boundary, keeps every text it fully read, and
// returns the retryable timeout instead of starting another call.
func (b *GuardBackend) runJob(activeCtx context.Context, job *findJob) {
	job.claim(b.now())
	wait := job.waitAt(b.now())

	if job.ctx.Err() != nil {
		b.abandonGuardJob(job)
		job.complete(jobOutcome{wait: wait, err: job.ctx.Err()})
		return
	}
	state, ok := job.workState().(*guardState)
	if !ok {
		key, keyOK := b.cacheKeyForEngine(job.engine)
		state = b.guardPrepare(job, key, keyOK)
		job.setWork(state)
		job.setAbandon(func() { b.releaseGuardClaims(job) })
	}

	if b.switched(job) {
		b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
		return
	}
	scannable := b.guardScannable(job, state)
	if len(scannable) == 0 {
		b.settleGuardTurn(activeCtx, job, state, wait)
		return
	}
	call := guardNextCall(job.texts, scannable, state)
	if call == nil {
		b.settleGuardTurn(activeCtx, job, state, wait)
		return
	}

	workCtx, ownDeadline, closeWork := b.workContext(job.ctx, activeCtx)
	defer closeWork()
	if job.ctx.Err() != nil {
		b.stopGuardJob(activeCtx, job, state, wait, job.ctx.Err())
		return
	}
	if b.switched(job) {
		// A publication after planning must not start detector work, take over a
		// crashed claim, or spend a backoff recovery turn.
		b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
		return
	}
	if job.engine == guardEngineORT && b.ortBackedOff() {
		b.discardGuardProgress(activeCtx, job, state)
		b.releaseGuardClaims(job)
		job.complete(jobOutcome{wait: wait, err: guardORTFallbackError(&privacy.Error{Code: privacy.CodeConfigurationUnavailable})})
		return
	}
	if job.engine == guardEngineGo && b.backedOff() {
		recovery := b.takeRecoveryCall(job, scannable, state)
		if recovery == nil {
			// A detector in crash backoff answers at once; a later turn of a
			// long job must not start a model call the backoff has not
			// permitted yet.
			b.discardGuardProgress(activeCtx, job, state)
			b.releaseGuardClaims(job)
			job.complete(jobOutcome{wait: wait, err: codeError(CodeHelperFailed)})
			return
		}
		// Only the shared text whose owner crashed bypasses the backoff. The
		// rest of this job waits for the normal backoff like any new work.
		call = recovery
	}
	loadCtx, cancelLoad := context.WithCancel(job.ctx)
	stopLoad := context.AfterFunc(activeCtx, cancelLoad)
	model, err := b.ensureModel(loadCtx, job.engine, job.threads)
	stopLoad()
	cancelLoad()
	if err != nil {
		if b.switched(job) {
			b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
			return
		}
		// A missing or unverified asset is the installer's state, not a model
		// crash: the next request must be able to pick up an install that
		// finished meanwhile instead of waiting out a crash backoff.
		if job.engine.usesORT() {
			callerEnded := guardCallerContextError(job.ctx) != nil || activeCtx.Err() != nil ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
			if !callerEnded && !assetStateError(err) && !errors.Is(err, guardort.ErrCapacity) {
				b.dropModelEngine(job.engine)
				if job.engine.experimentalFP16() {
					// A failed trial session is disabled until restart and
					// never increments the signed INT8 breaker.
					b.fp16Failed()
					err = guardORTFP16FallbackError(err)
				} else {
					b.ortFailed()
					err = guardORTFallbackError(err)
				}
			} else if job.engine.experimentalFP16() && !callerEnded && !errors.Is(err, guardort.ErrCapacity) {
				// Installer state is not a trial session crash. Retry the
				// signed helper without disabling the experiment: a later
				// install or replacement may legitimately change that state.
				err = guardORTFP16FallbackError(err)
			}
		} else if activeCtx.Err() == nil && !assetStateError(err) {
			b.failed(job.ctx, err)
		}
		b.discardGuardProgress(activeCtx, job, state)
		b.releaseGuardClaims(job)
		job.complete(jobOutcome{wait: wait, err: err})
		return
	}
	if b.switched(job) {
		// A switch that landed while the model was loading stops before any
		// call. A previous turn's completed texts are still published.
		b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
		return
	}
	classifyErr := b.execGuardCall(workCtx, job.ctx, model, job, state, call)
	workErr := guardWorkError(workCtx, classifyErr)
	err = classifyErr
	if activeCtx.Err() != nil {
		err = activeCtx.Err()
	} else if workErr != nil {
		err = workErr
	}
	if errors.Is(err, errPolicySwitched) {
		// The stop check observed a publication at a call boundary. Keep every
		// text this call fully read, release the rest and let the retry use the
		// newly selected detector.
		b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
		return
	}
	if err != nil {
		// A requester that ended is an ordinary way for one long request to
		// stop. Keep the texts it fully classified, and the validated prefix of
		// the text it was reading, under the generation this job was admitted
		// under, so a retry resumes instead of starting over. A worker teardown
		// or any detector failure discards the whole run.
		switched := b.switched(job)
		ended := guardRequesterEnded(job.ctx, workErr, ownDeadline, classifyErr)
		if switched || ended {
			b.publishGuardState(activeCtx, job, state)
		}
		// A malformed result is never progress, even when a policy switch
		// happened to race it. Any other failure that is neither a requester
		// interruption nor a policy switch also discards the run: only the two
		// deliberate stop causes keep a validated prefix for the retry.
		invalid := classifyErr != nil &&
			!errors.Is(classifyErr, context.Canceled) &&
			!errors.Is(classifyErr, context.DeadlineExceeded) &&
			!errors.Is(classifyErr, errPolicySwitched) &&
			!errors.Is(classifyErr, guard.ErrTextTooLarge)
		if invalid || (!switched && !ended) {
			b.discardGuardProgress(activeCtx, job, state)
		}
		if errors.Is(err, guard.ErrTextTooLarge) {
			b.releaseGuardClaims(job)
			// The tokenizer's own bound is a verified request-local refusal:
			// keep the loaded model, do not count a crash or extend a backoff,
			// and still publish the fixed code in status. This branch already
			// existed before the piece split: both the shipped 9d1e9346 build
			// and 0a9735d0 exempted ErrTextTooLarge from backoff, so it does not
			// explain the historical backoff by itself; that cause remains
			// unverified and needs no live investigation here.
			b.refused(privacy.CodePayloadTooLarge)
			if switched {
				err = errPolicySwitched
			} else {
				err = &privacy.Error{Code: privacy.CodePayloadTooLarge}
			}
			job.complete(jobOutcome{wait: wait, err: err})
			return
		}
		if job.engine.usesORT() && errors.Is(err, guardort.ErrCapacity) {
			// The helper is healthy; the single call's admission refused this
			// request. That is neither a crash nor a fallback: keep the session,
			// do not open the breaker, and do not hand the texts to Go.
			b.discardGuardProgress(activeCtx, job, state)
			b.releaseGuardClaims(job)
			job.complete(jobOutcome{wait: wait, err: err, actualIdentity: privacy.ModelIdentity{}})
			return
		}
		if job.engine.usesORT() && classifyErr != nil &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
			!errors.Is(err, guard.ErrTextTooLarge) && !errors.Is(err, errPolicySwitched) {
			b.dropModelEngine(job.engine)
			if job.engine.experimentalFP16() {
				// Disable only the trial. A later request retries on the
				// signed INT8 helper with its breaker and cache untouched.
				b.fp16Failed()
				err = guardORTFP16FallbackError(err)
			} else {
				b.ortFailed()
				err = guardORTFallbackError(err)
			}
		} else if job.engine.usesORT() && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			// The transport terminates a child when its call context ends, so a
			// canceled or timed-out call never leaves a session to reuse. This is
			// cleanup, not a breaker failure.
			b.dropModelEngine(job.engine)
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && job.engine == guardEngineGo {
			b.dropModel()
		}
		crashed := workErr == nil && job.ctx.Err() == nil && workCtx.Err() == nil
		if crashed && job.engine == guardEngineGo {
			b.failed(job.ctx, err)
		}
		b.stateClaims(state).leave(job, state, crashed)
		if switched {
			err = errPolicySwitched
		}
		job.complete(jobOutcome{wait: wait, err: err, actualIdentity: privacy.ModelIdentity{}})
		return
	}
	if job.engine == guardEngineORT {
		b.ortSucceeded()
	} else if !job.engine.experimentalFP16() {
		b.succeeded()
	}
	if b.switched(job) {
		b.stopGuardJob(activeCtx, job, state, wait, errPolicySwitched)
		return
	}
	// The requester's own deadline can cross between the call and this point.
	// Everything fully read so far is published for the retry, and every
	// unfinished text keeps its validated prefix, exactly as an interrupted
	// call does.
	if deadline, ok := job.ctx.Deadline(); ok && !time.Now().Before(deadline) {
		b.publishGuardState(activeCtx, job, state)
		b.releaseGuardClaims(job)
		job.complete(jobOutcome{wait: wait, err: context.DeadlineExceeded, actualIdentity: state.actualIdentity()})
		return
	}
	if guardAllComplete(state) {
		// The same lifecycle fence as interrupted progress: a Close or Remove
		// that took the lock first leaves the fully successful result out of the
		// cache, while the completed response is still returned.
		b.publishGuardState(activeCtx, job, state)
		b.releaseGuardClaims(job)
		b.completeGuard(job, state, wait)
		return
	}
	// More work remains: put the job back for its next call without publishing
	// yet. A completed text is still shared with its identical-text waiters; the
	// in-progress text keeps its prefix in the job state, and a later failure of
	// this job discards it, matching the detector-failure rule, while a timeout,
	// cancellation or switch keeps everything fully read through
	// publishGuardState.
	b.requeueGuard(activeCtx, job, state, wait)
}

// guardPrepare builds a job's per-text plan at admission: cache hits,
// identical-text claims and the remaining work the queue orders by. done reports
// every text is already answered by the cache or another job's published result.
// A retained unfinished prefix is adopted later, in claimGuardCall, atomically
// with taking ownership of the text, so a queued waiter never holds a copy that
// its owner may still discard.
func (b *GuardBackend) guardPrepare(job *findJob, key cacheKey, keyOK bool) *guardState {
	generation := job.admittedGeneration()
	matches := make([][]privacy.Found, len(job.texts))
	pending := make([]int, 0, len(job.texts))
	state := newGuardState(job.texts, nil)
	state.engine = job.engine
	state.cache = b.engineCache(job.engine)
	state.claimScope = b.engineClaims(job.engine)
	state.modelIdentity = b.actualEngineIdentity(job.engine)
	if state.cache != nil {
		for index, text := range job.texts {
			if keyOK {
				if spans, ok := state.cache.get(key, text, generation); ok {
					matches[index] = spans
					continue
				}
			}
			pending = append(pending, index)
		}
	} else {
		for index := range job.texts {
			pending = append(pending, index)
		}
	}
	state.pending = pending
	state.matches = matches
	state.key, state.keyOK, state.generation = key, keyOK, generation
	for _, index := range pending {
		state.claims[index] = state.claimScope.register(claimKey{generation: generation, text: job.texts[index]})
	}
	return state
}

// settleGuardTurn finishes a turn that has no call to make: every pending text
// is final, or the remaining texts are already being read by another job.
func (b *GuardBackend) settleGuardTurn(activeCtx context.Context, job *findJob, state *guardState, wait time.Duration) {
	if job.ctx.Err() != nil {
		b.publishGuardState(activeCtx, job, state)
		b.releaseGuardClaims(job)
		job.complete(jobOutcome{wait: wait, err: job.ctx.Err()})
		return
	}
	if guardAllComplete(state) {
		b.publishGuardState(activeCtx, job, state)
		b.releaseGuardClaims(job)
		b.completeGuard(job, state, wait)
		return
	}
	// The remaining texts are another job's in-flight identical scans. The job
	// is skipped by the queue until one of them resolves; a resolved failure
	// wakes it so it scans those bytes itself.
	if job.blocked.Load() {
		b.requeueGuard(activeCtx, job, state, wait)
		return
	}
	// Nothing can be read and nothing is awaited: a plan that cannot progress is
	// a fixed detector failure, never a silent requeue that would spin.
	b.discardGuardProgress(activeCtx, job, state)
	b.releaseGuardClaims(job)
	job.complete(jobOutcome{wait: wait, err: codeError(CodeHelperFailed)})
}

// Requeue and policy retirement share the same lock as new admission, so a
// switch cannot leave an old turn queued behind a new detector call.
func (b *GuardBackend) requeueGuard(activeCtx context.Context, job *findJob, state *guardState, wait time.Duration) {
	b.mu.Lock()
	var err error
	switch {
	case !b.admitPolicyLocked(job.priority, job.expected, job.policyEpoch):
		err = errPolicySwitched
	case b.closed || b.removing || activeCtx.Err() != nil:
		err = context.Canceled
	default:
		err = b.queue.requeue(job)
	}
	b.mu.Unlock()
	if err != nil {
		b.stopGuardJob(activeCtx, job, state, wait, err)
	}
}

func (b *GuardBackend) completeGuard(job *findJob, state *guardState, wait time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.admitPolicyLocked(job.priority, job.expected, job.policyEpoch) {
		job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
	} else {
		job.complete(jobOutcome{matches: state.matches, wait: wait, actualIdentity: state.actualIdentity()})
	}
}

// stopGuardJob ends a real job at the current call boundary after the live
// policy changed. Only texts that were fully read are published; the validated
// unfinished prefix is retained in memory and any claim on a partially read text
// is released so its waiters resume from that prefix.
func (b *GuardBackend) stopGuardJob(activeCtx context.Context, job *findJob, state *guardState, wait time.Duration, cause error) {
	b.publishGuardState(activeCtx, job, state)
	b.releaseGuardClaims(job)
	job.complete(jobOutcome{wait: wait, err: cause})
}

// publishGuardState writes the texts this job has fully read under the cache
// generation it was admitted under, and keeps the validated unfinished prefix
// of every other text. A disabled cache skips both.
func (b *GuardBackend) publishGuardState(activeCtx context.Context, job *findJob, state *guardState) {
	if state == nil || !state.keyOK {
		return
	}
	b.publishGuardProgressOn(activeCtx, b.stateCache(state), state.key, state.keyOK, state.generation, job.texts, state.matches, state.complete, state.pending)
	b.retainGuardProgress(activeCtx, job, state)
}

// retainGuardProgress keeps each unfinished text's validated prefix in the
// bounded expiring memory store, and forgets the prefix of a text that is now
// complete. Only offsets, labels and scores are retained, keyed by the same
// cache key and the text's HMAC; the caller's text itself never enters the
// store. Completion is decided by text key, not by index: when one of two
// identical indices completes, neither index may keep a prefix beside the whole
// result. It shares publishGuardProgress's lifecycle fence and lock order, so a
// Close, Remove or reset that won the lock first leaves nothing retained.
func (b *GuardBackend) retainGuardProgress(activeCtx context.Context, job *findJob, state *guardState) {
	cache := b.stateCache(state)
	if state == nil || !state.keyOK || cache == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.removing || activeCtx.Err() != nil {
		return
	}
	type retained struct {
		text     string
		progress guardProgress
		complete bool
	}
	texts := make(map[[32]byte]*retained, len(state.pending))
	for _, index := range state.pending {
		// A short text is one piece: it either completed or was never read, and
		// it can never retain a prefix. Skipping it also avoids an HMAC over
		// every ordinary text on a large interrupted request.
		if len(job.texts[index]) <= guardPieceBytes {
			continue
		}
		complete, read := state.complete[index], state.read[index]
		if !complete && read <= 0 {
			continue
		}
		key := state.key.textKey(job.texts[index])
		entry := texts[key]
		if entry == nil {
			entry = &retained{text: job.texts[index]}
			texts[key] = entry
		}
		if complete {
			entry.complete = true
			continue
		}
		if read <= entry.progress.read {
			continue
		}
		entry.progress = guardProgress{
			read:  read,
			reads: state.reads[index],
			spans: state.spans[index],
		}
	}
	for _, entry := range texts {
		if entry.complete {
			cache.forgetGuardProgress(state.key, entry.text, state.generation)
			continue
		}
		if entry.progress.read <= 0 {
			continue
		}
		cache.putGuardProgress(state.key, entry.text, state.generation, entry.progress)
	}
}

// discardGuardProgress drops every retained prefix this job actually read. An
// invalid result or a detector failure invalidates this job's own validated
// work, but a job that never adopted or read a text must not delete a prefix
// another owner left for a later attempt.
func (b *GuardBackend) discardGuardProgress(activeCtx context.Context, job *findJob, state *guardState) {
	cache := b.stateCache(state)
	if state == nil || !state.keyOK || cache == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.removing || activeCtx.Err() != nil {
		return
	}
	for _, index := range state.pending {
		if state.read[index] <= 0 {
			continue
		}
		// A short text is one piece: its read can only be the whole text, and
		// such a text never retains a prefix.
		if len(job.texts[index]) <= guardPieceBytes {
			continue
		}
		cache.forgetGuardProgress(state.key, job.texts[index], state.generation)
	}
}

// abandonGuardJob salvages a queued job its caller gave up on: every fully read
// text is still published under its admitted generation (#216), the validated
// prefix of every unfinished text is retained for the next identical request,
// and only then are the claims released for waiters to resume.
func (b *GuardBackend) abandonGuardJob(job *findJob) {
	if state, _ := job.workState().(*guardState); state != nil {
		b.publishGuardState(b.ctx, job, state)
	}
	if release := job.takeAbandon(); release != nil {
		release()
	}
}

// releaseGuardClaims abandons every text this job still claims: the text was not
// fully read, so no result about it may be shared. Its validated prefix was
// already retained at the interruption; waiters are woken and resume from it.
func (b *GuardBackend) releaseGuardClaims(job *findJob) {
	state, _ := job.workState().(*guardState)
	if state == nil {
		return
	}
	b.stateClaims(state).leave(job, state, false)
}

// takeRecoveryCall plans the one call a crash backoff lets an already queued
// claimant make for shared work whose owner crashed. The failed claim is chosen
// from every remaining text this job can scan, not only the texts that happen to
// fit the ordinary first call: a large unrelated text must not hide the shared
// text whose owner just died. Only the first claimant takes it, and the call
// covers that shared text alone, so unrelated work keeps the ordinary backoff.
// If verification or inference fails again, the ordinary backoff still wins.
func (b *GuardBackend) takeRecoveryCall(job *findJob, scannable []int, state *guardState) []guardPiece {
	b.mu.Lock()
	singleFailure := b.fails == 1
	if job.engine == guardEngineORT {
		singleFailure = b.ortFails == 1
	}
	b.mu.Unlock()
	if !singleFailure {
		return nil
	}
	claims := b.stateClaims(state)
	claims.mu.Lock()
	index := -1
	for _, candidate := range scannable {
		claim := state.claims[candidate]
		if claim != nil && claim.failed {
			claim.failed = false
			index = candidate
			break
		}
	}
	claims.mu.Unlock()
	if index < 0 {
		return nil
	}
	return guardNextCall(job.texts, []int{index}, state)
}

// guardAllComplete reports every admitted miss text is final.
func guardAllComplete(state *guardState) bool {
	for _, index := range state.pending {
		if !state.complete[index] {
			return false
		}
	}
	return true
}

func guardWorkError(workCtx context.Context, classifyErr error) error {
	if err := workCtx.Err(); err != nil {
		return err
	}
	// The detector can observe the wall-clock deadline before the timer delivers Err.
	if errors.Is(classifyErr, context.DeadlineExceeded) {
		if deadline, ok := workCtx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
	}
	return nil
}

// guardRequesterEnded distinguishes a requester interruption from a detector
// failure or internal drain expiry. The work timer for a requester-owned bound
// can fire first, even when the requester's Err is still nil.
func guardRequesterEnded(requestCtx context.Context, workErr error, ownDeadline bool, classifyErr error) bool {
	if classifyErr != nil &&
		!errors.Is(classifyErr, context.Canceled) && !errors.Is(classifyErr, context.DeadlineExceeded) {
		return false
	}
	// The selected work bound takes precedence if it ended the job.
	if workErr != nil {
		return ownDeadline && errors.Is(workErr, context.DeadlineExceeded)
	}
	return requestCtx.Err() != nil
}

// publishGuardProgress writes the texts this job fully read and validated under
// the generation it was admitted under. Partial pieces of a long text were never
// completed and stay out of the whole-text cache; only the bounded memory prefix
// store retains them for a retry. Publication is serialized with Close and Remove
// in lifecycle-to-cache lock order: a lifecycle operation that won the lock first
// leaves the results out, and a reset during inference still fences the old
// generation.
func (b *GuardBackend) publishGuardProgress(activeCtx context.Context, key cacheKey, keyOK bool, generation uint64, texts []string, found [][]privacy.Found, complete []bool, pending []int) {
	b.publishGuardProgressOn(activeCtx, b.cache, key, keyOK, generation, texts, found, complete, pending)
}

// publishGuardProgressOn writes one engine's completed texts under its own
// cache and generation. The optional engine never writes a Go entry, and vice
// versa.
func (b *GuardBackend) publishGuardProgressOn(activeCtx context.Context, cache *detectionCache, key cacheKey, keyOK bool, generation uint64, texts []string, found [][]privacy.Found, complete []bool, pending []int) {
	if cache == nil || !keyOK || len(found) != len(texts) || len(complete) != len(texts) {
		return
	}
	// Serialize publication with Close and Remove, in lifecycle-to-cache order.
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.removing || activeCtx.Err() != nil {
		return
	}
	wrote := false
	for _, index := range pending {
		if !complete[index] {
			continue
		}
		cache.put(key, texts[index], found[index], generation)
		wrote = true
	}
	if wrote {
		cache.signalSave()
	}
}

// ensureModel returns the loaded model, loading one from verified bytes if
// needed. A load is refused after the caller has left.
func (b *GuardBackend) ensureModel(ctx context.Context, engine guardEngine, threads int) (model *guardModel, err error) {
	defer func() {
		if recover() != nil {
			model, err = nil, codeError(CodeHelperFailed)
		}
	}()
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	if engine == guardEngineGo {
		// A Go scan takes the shared core budget, which an idle optional child
		// may still hold whole. Reap it before any window can block forever.
		b.dropModelEngine(guardEngineORT)
	}
	if engine.usesORT() {
		threads = guard.ClampThreads(threads)
		if model := b.currentORTModel(); model != nil {
			if model.engine == engine && model.threads == threads {
				return model, nil
			}
			// The loaded session holds its whole core reservation until its
			// child is reaped. Close it out before acquiring a replacement whose
			// threads could otherwise exceed the cap while the old one lives.
			b.dropModelEngine(guardEngineORT)
		}
	} else if model := b.currentModel(); model != nil {
		return model, nil
	}
	b.mu.Lock()
	b.loading = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.loading = false
		b.mu.Unlock()
	}()

	credential, err := b.installer.Verify(ctx)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	if engine == guardEngineORTFP16 {
		load := b.loadORTFP16
		if load == nil {
			load = b.loadGuardORTFP16
		}
		model, err = load(ctx, credential, b.installer, threads)
	} else if engine == guardEngineORT {
		load := b.loadORT
		if load == nil {
			load = b.loadGuardORT
		}
		model, err = load(ctx, credential, b.installer, threads)
	} else {
		var detector guardDetector
		detector, err = b.load(ctx, credential, b.installer)
		if err == nil {
			model = &guardModel{detector: detector, engine: guardEngineGo}
		}
	}
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		if model != nil && model.close != nil {
			model.close()
		}
		return nil, ctxErr
	}
	if err != nil {
		if engine.usesORT() && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		}
		var layer *Error
		if errors.As(err, &layer) && layer != nil {
			return nil, layer
		}
		if errors.Is(err, guardort.ErrUnavailable) || errors.Is(err, guardort.ErrCapacity) {
			return nil, err
		}
		return nil, codeError(CodeHelperFailed)
	}
	b.installModel(model, int(time.Since(started)/time.Millisecond), engine)
	return model, nil
}
