package pii

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/privacy/pii/guardort"
)

// guardEngine is one Guard forward implementation. The zero value is the
// unchanged in-process Go engine.
type guardEngine uint8

const (
	guardEngineGo guardEngine = iota
	guardEngineORT
	// guardEngineORTFP16 is the experimental FP16 CoreML session under the same
	// public "ort" engine. It shares the one helper slot and core lease with the
	// signed INT8 session, but keeps its own identity and an isolated claim
	// scope and no persistent cache.
	guardEngineORTFP16
)

// usesORT reports an engine that runs the out-of-process helper. Both helper
// modes share the one session slot and its core lease.
func (e guardEngine) usesORT() bool { return e == guardEngineORT || e == guardEngineORTFP16 }

// experimentalFP16 reports the trial-only engine.
func (e guardEngine) experimentalFP16() bool { return e == guardEngineORTFP16 }

func (b *GuardBackend) engineFromSetting(engine string) guardEngine {
	if engine == privacy.ModelEngineORT && b != nil && b.ortSupported {
		return guardEngineORT
	}
	return guardEngineGo
}

// guardORTProcess is the transport surface GuardBackend consumes. Guardort's
// *Process implements it; tests can provide a synthetic helper.
type guardORTProcess interface {
	Infer(ctx context.Context, ids []int) ([]float32, error)
	Close()
}

// ensureORTCache creates the optional engine's directory lazily, only for an
// admitted ORT attempt. The disabled default never creates this directory.
func (b *GuardBackend) ensureORTCache() error {
	b.ortCacheMu.Lock()
	defer b.ortCacheMu.Unlock()
	if b.ortCacheClosed {
		return &privacy.Error{Code: privacy.CodeCanceled}
	}
	if b.ortCacheSeals > 0 || b.ortCachePurgePending {
		// Don't reopen a root while its purge is in progress or still owed.
		return codeError(CodeBusy)
	}
	if b.ortCache != nil {
		return nil
	}
	dir := guardORTCacheDirectory(b.stateDir)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return codeError(CodeVerificationFailed)
	}
	b.openORTCacheLocked(dir)
	return nil
}

// engineCache returns the cache for one engine, or nil when the optional cache
// has not been created or the trial deliberately keeps no persistent cache.
func (b *GuardBackend) engineCache(engine guardEngine) *detectionCache {
	if engine.experimentalFP16() {
		return nil
	}
	if engine == guardEngineORT {
		return b.optionalORTCache()
	}
	return b.cache
}

func (b *GuardBackend) engineClaims(engine guardEngine) *claimSet {
	switch engine {
	case guardEngineORT:
		return b.ortClaims
	case guardEngineORTFP16:
		return b.fp16Claims
	default:
		return b.claims
	}
}

// stateCache is the cache a prepared state was admitted under, with the legacy
// Go default for a state built directly by a test.
func (b *GuardBackend) stateCache(state *guardState) *detectionCache {
	if state != nil {
		if state.engine.usesORT() {
			// A helper state owns its cache choice: the trial has none, and
			// must never fall through to the Go cache.
			return state.cache
		}
		if state.cache != nil {
			return state.cache
		}
	}
	return b.cache
}

func (b *GuardBackend) stateClaims(state *guardState) *claimSet {
	if state != nil {
		if state.engine.usesORT() {
			if state.claimScope != nil {
				return state.claimScope
			}
			if state.engine.experimentalFP16() {
				return b.fp16Claims
			}
			return b.ortClaims
		}
		if state.claimScope != nil {
			return state.claimScope
		}
	}
	return b.claims
}

// resolveORTArtifact resolves the fixed helper pair once. A plain development
// build has no embedded pin and therefore reports the optional engine
// unavailable; that is a typed primary failure, never a silent ORT claim.
func (b *GuardBackend) resolveORTArtifact() (guardort.Artifact, error) {
	if b.resolveORT != nil {
		return b.resolveORT()
	}
	b.ortResolveOnce.Do(func() {
		b.ortArtifact, b.ortResolveErr = guardort.Resolve()
	})
	return b.ortArtifact, b.ortResolveErr
}

func (b *GuardBackend) startORTProcess(ctx context.Context, artifact guardort.Artifact, modelDir string, threads int, fp16 bool) (guardORTProcess, error) {
	if b.startORT != nil {
		return b.startORT(ctx, artifact, modelDir, threads, fp16)
	}
	if fp16 {
		return guardort.StartFP16(ctx, artifact.HelperPath(), artifact.DylibPath(), modelDir, threads)
	}
	return guardort.Start(ctx, artifact.HelperPath(), artifact.DylibPath(), modelDir, threads)
}

// stageGuardORTModel writes the exact verified model bytes the caller already
// received to a fresh private directory. The child opens only these staged
// direct members, never a caller-selected path or the installer's live
// directory. Read-back compares every byte and the private identity before the
// directory is returned.
func stageGuardORTModel(stateDir string, onnx, external []byte) (string, func(), error) {
	return stageGuardORTModelFiles(stateDir, []guardStagedModelFile{
		{name: "model_int8.onnx", raw: onnx},
		{name: "model_int8.onnx_data", raw: external},
	})
}

// guardStagedModelFile is one file to write into a fresh private session
// directory. Its name is fixed by the caller, never derived from an input path.
type guardStagedModelFile struct {
	name string
	raw  []byte
}

// stageGuardORTModelFiles is the shared staging boundary for the signed INT8
// and experimental FP16 session directories.
func stageGuardORTModelFiles(stateDir string, files []guardStagedModelFile) (string, func(), error) {
	root := guardORTModelDirectory(stateDir)
	if err := platform.EnsurePrivateDir(root); err != nil {
		return "", nil, codeError(CodeVerificationFailed)
	}
	dir, err := os.MkdirTemp(root, "session-")
	if err != nil {
		return "", nil, codeError(CodeInstallFailed)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := platform.VerifyPrivateDir(dir); err != nil {
		cleanup()
		return "", nil, codeError(CodeVerificationFailed)
	}
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		if err := platform.WritePrivateFile(path, file.raw); err != nil {
			cleanup()
			return "", nil, codeError(CodeInstallFailed)
		}
		if _, err := privateFileIdentity(path, false); err != nil {
			cleanup()
			return "", nil, codeError(CodeVerificationFailed)
		}
		got, err := platform.ReadPrivateFile(path, int64(len(file.raw)))
		if err != nil || len(got) != len(file.raw) {
			cleanup()
			return "", nil, codeError(CodeVerificationFailed)
		}
		wantSum := sha256.Sum256(file.raw)
		gotSum := sha256.Sum256(got)
		if gotSum != wantSum {
			cleanup()
			return "", nil, codeError(CodeVerificationFailed)
		}
	}
	return dir, cleanup, nil
}

// loadGuardORT starts the signed INT8 optional helper from verified bytes.
func (b *GuardBackend) loadGuardORT(ctx context.Context, credential *guardCredential, installer *guardInstaller, threads int) (*guardModel, error) {
	return b.loadGuardORTSession(ctx, credential, installer, threads, false)
}

// loadGuardORTFP16 starts the experimental FP16 CoreML helper from the exact
// verified local model. It still requires the signed tokenizer/artifact to be
// installed; it never downloads or substitutes another file set.
func (b *GuardBackend) loadGuardORTFP16(ctx context.Context, credential *guardCredential, installer *guardInstaller, threads int) (*guardModel, error) {
	return b.loadGuardORTSession(ctx, credential, installer, threads, true)
}

// loadGuardORTSession is the one helper launch path for both modes. It reserves
// the shared core budget for the whole session and loads only the Go tokenizer.
// Every failure reaps the child, removes the staged bytes and releases the
// reservation before returning.
func (b *GuardBackend) loadGuardORTSession(ctx context.Context, credential *guardCredential, installer *guardInstaller, threads int, fp16 bool) (*guardModel, error) {
	if ctx == nil {
		return nil, codeError(CodeCanceled)
	}
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	artifact, err := b.resolveORTArtifact()
	if err != nil {
		b.markORTGone()
		return nil, fmt.Errorf("%w: artifact", guardort.ErrUnavailable)
	}
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	var fp16Raw []byte
	if fp16 {
		config := b.fp16Config()
		if config == nil {
			return nil, fmt.Errorf("%w: fp16 artifact", guardort.ErrUnavailable)
		}
		fp16Raw, err = readGuardFP16Model(config.path, config.size, config.sha)
		if err != nil {
			return nil, fmt.Errorf("%w: fp16 artifact", guardort.ErrUnavailable)
		}
		if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
			return nil, ctxErr
		}
	}
	raw, err := installer.consume(ctx, credential)
	if err != nil {
		return nil, err
	}
	if len(raw) != 3 {
		return nil, codeError(CodeVerificationFailed)
	}
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	var dir string
	var cleanup func()
	if fp16 {
		dir, cleanup, err = stageGuardORTFP16Model(b.stateDir, fp16Raw)
	} else {
		dir, cleanup, err = stageGuardORTModel(b.stateDir, raw[0], raw[1])
	}
	if err != nil {
		// Staging is part of launching the optional engine; the verified bytes
		// are still in memory and the Go engine can read them through its own
		// credential, so this is a retryable optional-engine failure.
		return nil, fmt.Errorf("%w: stage", guardort.ErrUnavailable)
	}
	threads = guard.ClampThreads(threads)
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		cleanup()
		return nil, ctxErr
	}
	lease, err := guard.AcquireCoresUpTo(ctx, threads)
	if err != nil {
		cleanup()
		return nil, err
	}
	// The grant is the launch count, not the count requested before the last
	// mode change: AcquireCoresUpTo may grant fewer cores than the limit it
	// observed, and the helper must never start more threads than the lease
	// accounts for.
	threads = lease.Held()
	if threads <= 0 {
		cleanup()
		lease.Release()
		return nil, codeError(CodeHelperFailed)
	}
	if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
		cleanup()
		lease.Release()
		return nil, ctxErr
	}
	proc, err := b.startORTProcess(ctx, artifact, dir, threads, fp16)
	if err != nil {
		cleanup()
		lease.Release()
		if ctxErr := guardCallerContextError(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, guardort.ErrUnavailable) || errors.Is(err, guardort.ErrCapacity) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: start", guardort.ErrUnavailable)
	}
	detector, err := guard.LoadTokenizerForward(raw[2], b.inferORT)
	if err != nil {
		proc.Close()
		cleanup()
		lease.Release()
		return nil, codeError(CodeVerificationFailed)
	}
	engine := guardEngineORT
	if fp16 {
		engine = guardEngineORTFP16
	}
	return &guardModel{
		detector: detector,
		engine:   engine,
		identity: b.actualEngineIdentity(engine),
		threads:  threads,
		process:  proc,
		close: func() {
			// The child's threads stay accounted until it is reaped; release
			// the shared reservation only after Close has joined it.
			proc.Close()
			cleanup()
			lease.Release()
		},
	}, nil
}

// inferORT runs serially within the worker's call. The cap check admits this
// inference only; a shrink during Infer takes effect at the next boundary.
func (b *GuardBackend) inferORT(ctx context.Context, ids []int) ([]float32, error) {
	model := b.currentORTModel()
	for {
		if err := guardCallerContextError(ctx); err != nil {
			return nil, err
		}
		if model == nil || model.process == nil {
			return nil, guardort.ErrUnavailable
		}
		limit := b.ortCoreLimit()
		if model.threads <= limit {
			break
		}
		// The helper's fixed thread count stays leased until it is reaped.
		// ensureModel closes it before taking a fresh grant; check again in
		// case the limit shrank while the replacement was starting.
		var err error
		model, err = b.ensureModel(ctx, model.engine, limit)
		if err != nil {
			return nil, err
		}
	}
	out, err := model.process.Infer(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(out) != len(ids)*guardort.LabelCount {
		return nil, fmt.Errorf("%w: logits shape", guardort.ErrUnavailable)
	}
	return out, nil
}

func (b *GuardBackend) markORTGone() {
	b.mu.Lock()
	b.ortGone = true
	b.mu.Unlock()
}

// fp16Config is the live startup opt-in, absent when the operator did not
// supply one.
func (b *GuardBackend) fp16Config() *guardFP16Config {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fp16
}

// fp16Active reports whether the next helper attempt may use the experiment.
// A failed FP16 session stays disabled until this process restarts.
func (b *GuardBackend) fp16Active() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ortSupported && b.fp16 != nil && !b.fp16Gone
}

// fp16Failed disables only the experimental session. The signed INT8 breaker
// and its failure count are deliberately untouched.
func (b *GuardBackend) fp16Failed() {
	b.mu.Lock()
	b.fp16Gone = true
	queued := b.queue.detachFP16()
	b.mu.Unlock()
	failJobs(queued, retiredFP16Error(), b.now())
}

func (b *GuardBackend) PreselectModelEngine(expected privacy.ModelIdentity, engine string, threads int) (string, int) {
	engine, threads, _ = b.PreselectModelEngineVariant(expected, engine, threads)
	return engine, threads
}

// PreselectModelEngineVariant chooses the engine and its exact helper variant
// before cache lookup. The signed INT8 breaker does not hide an active trial.
func (b *GuardBackend) PreselectModelEngineVariant(_ privacy.ModelIdentity, engine string, threads int) (string, int, bool) {
	if engine != privacy.ModelEngineORT || !b.ortSupported {
		return privacy.ModelEngineGo, 0, false
	}
	if _, err := b.resolveORTArtifact(); err != nil {
		b.markORTGone()
		return privacy.ModelEngineGo, 0, false
	}
	b.mu.Lock()
	fp16 := b.fp16 != nil && !b.fp16Gone
	open := b.ortFails > 0 && b.now().Before(b.ortFailureAt.Add(backoffAfter(b.ortFails)))
	gone := b.ortGone
	b.mu.Unlock()
	if gone || (open && !fp16) {
		return privacy.ModelEngineGo, 0, false
	}
	return privacy.ModelEngineORT, guard.ClampThreads(threads), fp16
}

// ortBackedOff reports the optional engine's own breaker without touching the
// Go crash state.
func (b *GuardBackend) ortBackedOff() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ortFails > 0 && b.now().Before(b.ortFailureAt.Add(backoffAfter(b.ortFails)))
}

func (b *GuardBackend) ortSucceeded() {
	b.mu.Lock()
	b.ortFails = 0
	b.ortFailureAt = time.Time{}
	b.mu.Unlock()
}

func (b *GuardBackend) ortFailed() {
	b.mu.Lock()
	b.ortFails++
	b.ortFailureAt = b.now()
	b.mu.Unlock()
}

// AdoptEngine records the live persisted preference and resets the optional
// breaker when the selection changes. It never starts or stops anything on the
// publication path; the worker reconciles an idle session on its next turn.
func (b *GuardBackend) AdoptEngine(engine string, threads int) {
	if b == nil {
		return
	}
	next := b.engineFromSetting(engine)
	b.mu.Lock()
	changed := b.adoptedEngine != next || b.adoptedThreads != threads
	b.adoptedEngine, b.adoptedThreads = next, threads
	if changed {
		b.ortFails = 0
		b.ortFailureAt = time.Time{}
	}
	b.mu.Unlock()
	if changed {
		b.queue.signal()
	}
}

// reconcileEngine closes an idle optional session whose live preference or
// thread count no longer matches. Only the worker calls it, so no ORT call is
// in flight.
func (b *GuardBackend) reconcileEngine() {
	requests, previews := b.queue.counts()
	busy := requests+previews > 0
	b.mu.Lock()
	threads := guard.ClampThreads(b.adoptedThreads)
	model := b.ortModel
	drop := !busy && model != nil && (b.adoptedEngine != guardEngineORT || model.threads != threads || b.ortRestart)
	if drop {
		b.ortModel = nil
	}
	if !busy {
		b.ortRestart = false
	}
	b.mu.Unlock()
	if drop && model.close != nil {
		model.close()
	}
}

// actualIdentity is the engine identity a result from this state must carry.
// Go returns the zero value so the unchanged path persists no new field.
func (s *guardState) actualIdentity() privacy.ModelIdentity {
	if s != nil && s.engine.usesORT() {
		return s.modelIdentity
	}
	return privacy.ModelIdentity{}
}

func guardORTFallbackError(err error) error {
	return fmt.Errorf("%w: %w", privacy.ErrDetectorFallback, err)
}

// guardORTFP16FallbackError marks a failed experimental session. The parent
// engine retries the original texts on the signed INT8 helper before its
// existing Go fallback; this is deliberately not the generic fallback marker.
func guardORTFP16FallbackError(err error) error {
	return fmt.Errorf("%w: %w", privacy.ErrDetectorFP16Fallback, err)
}

func retiredFP16Error() error {
	return guardORTFP16FallbackError(&privacy.Error{Code: privacy.CodeConfigurationUnavailable})
}

// guardCallerContextError reports the caller's own ended bound. It also checks
// the wall-clock deadline directly: a timer callback can lag the deadline, and
// that gap must never turn a caller timeout into a helper failure or a fallback
// attempt. A helper-only failure leaves it nil.
func guardCallerContextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (b *GuardBackend) optionalORTCache() *detectionCache {
	b.ortCacheMu.Lock()
	defer b.ortCacheMu.Unlock()
	if b.ortCacheClosed || b.ortCacheSeals > 0 || b.ortCachePurgePending {
		return nil
	}
	cache, _ := b.attachORTCacheLocked()
	return cache
}

// attachORTCacheLocked returns the live optional cache, attaching a verified
// namespace written by an earlier boot. It never creates the directory or
// starts a helper.
func (b *GuardBackend) attachORTCacheLocked() (*detectionCache, error) {
	if b.ortCache != nil {
		return b.ortCache, nil
	}
	dir := guardORTCacheDirectory(b.stateDir)
	if err := platform.VerifyPrivateDir(dir); err != nil {
		return nil, err
	}
	return b.openORTCacheLocked(dir), nil
}

func (b *GuardBackend) openORTCacheLocked(dir string) *detectionCache {
	cache := newDetectionCache(dir, nil)
	b.ortCache = cache
	go cache.loop()
	return cache
}

// sealORTCache fences even a cold cache before the caller can wait or cancel.
// Hold the seal through the purge so a racing lookup can't publish a new owner.
func (b *GuardBackend) sealORTCache() *detectionCache {
	b.ortCacheMu.Lock()
	defer b.ortCacheMu.Unlock()
	b.ortCacheSeals++
	if b.ortCacheClosed || b.ortCachePurgePending {
		return nil
	}
	cache, err := b.attachORTCacheLocked()
	if cache != nil {
		cache.fence()
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		// An unverified root can become readable later; don't let it be
		// attached until a reset or removal actually purges it.
		b.ortCachePurgePending = true
	}
	return cache
}

func (b *GuardBackend) unsealORTCache() {
	b.ortCacheMu.Lock()
	b.ortCacheSeals--
	b.ortCacheMu.Unlock()
}

// resetORTCache clears through the owner captured by the seal. An unverified
// root has no owner and stays blocked until its purge succeeds.
func (b *GuardBackend) resetORTCache(ctx context.Context, cache *detectionCache) error {
	b.ortCacheMu.Lock()
	if b.ortCacheClosed {
		b.ortCacheMu.Unlock()
		return &privacy.Error{Code: privacy.CodeCanceled}
	}
	if cache == nil && b.ortCachePurgePending {
		if err := os.RemoveAll(guardORTCacheDirectory(b.stateDir)); err != nil {
			b.ortCacheMu.Unlock()
			return codeError(CodeInstallFailed)
		}
		b.ortCachePurgePending = false
	}
	b.ortCacheMu.Unlock()
	if cache != nil {
		return cache.reset(ctx)
	}
	return nil
}

// stopORTCache prevents a late cache creation, then settles, flushes and joins
// the optional cache's disk owner. It is called only after the worker joined.
func (b *GuardBackend) stopORTCache(ctx context.Context) error {
	b.ortCacheMu.Lock()
	b.ortCacheClosed = true
	cache := b.ortCache
	b.ortCacheMu.Unlock()
	if cache == nil {
		return nil
	}
	var firstErr error
	if err := cache.settle(ctx); err != nil {
		firstErr = err
	}
	if err := cache.flush(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	// The owner must be joined on every path. A failed settle or flush leaves
	// the ONLY owner alive otherwise, and its trailing-edge timer could
	// publish a snapshot after Close returned.
	cache.stopAndWait()
	if firstErr != nil {
		return firstErr
	}
	return nil
}

// attachedORTCache returns the cache object that already exists, if any. It
// does not attach a cold namespace or perform I/O, and it keeps reporting a
// sealed or closed cache's cumulative counters instead of making them appear
// to decrease during a reset or shutdown.
func (b *GuardBackend) attachedORTCache() *detectionCache {
	b.ortCacheMu.Lock()
	defer b.ortCacheMu.Unlock()
	return b.ortCache
}

// requestEngine reads the frozen attempt's engine marker. A direct caller with
// no marker keeps the legacy Go path exactly as before.
func (b *GuardBackend) requestEngine(ctx context.Context) (guardEngine, int) {
	engine, threads, ok := privacy.ModelEngineFromContext(ctx)
	if !ok || engine != privacy.ModelEngineORT || !b.ortSupported {
		return guardEngineGo, 0
	}
	fp16, exact := privacy.ModelEngineFP16FromContext(ctx)
	if !exact {
		fp16 = b.fp16Active()
	}
	if fp16 {
		return guardEngineORTFP16, guard.ClampThreads(threads)
	}
	return guardEngineORT, guard.ClampThreads(threads)
}

// actualEngineIdentity is the additive actual identity for one engine. Go
// returns zero so the unchanged path adds no field to results, stats or the
// journal.
func (b *GuardBackend) actualEngineIdentity(engine guardEngine) privacy.ModelIdentity {
	switch engine {
	case guardEngineORT:
		return b.ortIdentity
	case guardEngineORTFP16:
		return b.fp16Identity
	default:
		return privacy.ModelIdentity{}
	}
}
