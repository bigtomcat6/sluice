package pii

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// HelperFactory is the reviewed Task 8 start boundary. A Backend must call it
// once per requested mode; it never accepts a path or an asserted verification.
type HelperFactory func(ctx context.Context, artifacts *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error)

const (
	// shutdownTimeout bounds the joins Close performs. It is a fixed internal
	// deadline so a caller's already-canceled context can never abandon a
	// process, cache writer or worker.
	shutdownTimeout = 30 * time.Second

	// drainGrace bounds an already-claimed inference batch after its caller went
	// away. The batch keeps the helper's already-started work and its
	// non-original result, but it can never run longer than this.
	drainGrace = 120 * time.Second
)

// BackendDeps binds installation activity and the narrow seams a Backend takes.
// Production uses the pinned manifest, real installer, StartHelper, timers and
// clock. A test supplies a synthetic manifest through its own installer, a
// compiled fake helper, and fake clocks.
type BackendDeps struct {
	// Installer is the private artifact installer. A nil value builds one from
	// the pinned manifest below stateDir.
	Installer *Installer
	// AcquireInstallMutation is forwarded to the default installer's new-work
	// admission. An explicitly injected Installer owns its own admission hook.
	AcquireInstallMutation func() (func(), error)
	// Factory replaces StartHelper. It receives the exact credential Task 8
	// consumes and the requested mode.
	Factory HelperFactory
	// Start and LoadAfter are forwarded to the factory as ProcessDeps: the
	// process start seam and the GPU 40 second load timer seam.
	Start     func(*exec.Cmd) error
	LoadAfter func(time.Duration) LoadTimer
	// After is the Backend's own clock for the idle unload and any restart
	// delay. A nil value uses real timers.
	After func(time.Duration) LoadTimer
	// Now is the monotonic-free clock used for measured queue wait and the crash
	// backoff deadline.
	Now func() time.Time
	// CacheKey returns the caller's derived detection key. It is consulted only
	// by detection and cache operations; installation and status never depend on
	// it. A failure or a missing callback simply disables the on-disk cache.
	CacheKey func() ([]byte, error)
	// PolicyEpoch returns the currently published detector-selection epoch. It
	// must be a short in-memory read and is never I/O. Production wires it to the
	// repository, so a request frozen before a publication is fenced even before
	// this detector's adoption callback runs. Nil keeps the backend's own adopted
	// epoch for direct construction.
	PolicyEpoch func() uint64
}

// Backend is the one local detector manager of this Core instance. It owns the
// single worker, the single helper, the scheduling queue, the detection cache, the
// GPU to CPU decision and the crash backoff.
type Backend struct {
	ctx      context.Context
	cancel   context.CancelFunc
	stateDir string

	installer *Installer
	factory   HelperFactory
	process   ProcessDeps
	now       func() time.Time
	after     func(time.Duration) LoadTimer
	cacheKey  func() ([]byte, error)
	// policyEpochFn reports the published selection epoch; nil keeps this
	// backend's own adopted epoch.
	policyEpochFn func() uint64

	identity privacy.ModelIdentity
	cache    *detectionCache
	queue    *jobQueue

	workerDone chan struct{}

	// startMu serializes every helper start against artifact removal. A Remove
	// holds it across the cache fence, the artifact deletion and the helper join,
	// so a worker that is just about to start cannot install a helper from
	// artifacts that removal has already deleted.
	startMu sync.Mutex

	mu        sync.Mutex
	helper    *Helper
	epoch     uint64
	active    *findJob
	loading   bool
	cpu       bool
	fails     int
	failureAt time.Time
	lastErr   string
	closed    bool

	// policy is the detector identity the last durable policy publication
	// selected; the zero identity means no detector (disabled). policyEpoch
	// advances on every change, so a request admitted before a switch — including
	// a switch away and back — can never be resumed by the newer policy.
	policy      privacy.ModelIdentity
	policyKnown bool
	policyEpoch uint64
}

// NewBackend opens the detector manager below stateDir. It creates only the
// private detection directory; it never contacts a network, verifies an artifact
// or starts a process.
func NewBackend(ctx context.Context, stateDir string, deps BackendDeps) (*Backend, error) {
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
	var manifest Manifest
	if deps.Installer == nil {
		manifest = PinnedManifest()
	}
	installer := deps.Installer
	if installer == nil {
		installer, err = NewInstaller(ctx, absolute, manifest, InstallDeps{AcquireMutation: deps.AcquireInstallMutation})
		if err != nil {
			return nil, backendError(err)
		}
	}
	identity := installer.manifest.Identity()

	dir := detectionDirectory(absolute)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return nil, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}

	lifecycle, cancel := context.WithCancel(ctx)
	queue := newJobQueue()
	backend := &Backend{
		ctx:           lifecycle,
		cancel:        cancel,
		stateDir:      absolute,
		installer:     installer,
		factory:       deps.Factory,
		process:       ProcessDeps{Start: deps.Start, After: deps.LoadAfter},
		now:           deps.Now,
		after:         deps.After,
		cacheKey:      deps.CacheKey,
		policyEpochFn: deps.PolicyEpoch,
		identity:      identity,
		cache:         newDetectionCache(dir, nil),
		queue:         queue,
		workerDone:    make(chan struct{}),
	}
	if backend.factory == nil {
		backend.factory = StartHelper
	}
	if backend.now == nil {
		backend.now = time.Now
	}
	if backend.after == nil {
		backend.after = func(d time.Duration) LoadTimer {
			return realLoadTimer{timer: time.NewTimer(d)}
		}
	}
	go backend.cache.loop()
	go backend.worker()
	return backend, nil
}

func detectionDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", cacheDirectoryName)
}

// ArtifactIdentity is the fixed manifest projection: a read of in-memory state
// only, never a disk or key operation.
func (b *Backend) ArtifactIdentity() privacy.ModelIdentity {
	if b == nil {
		return privacy.ModelIdentity{}
	}
	return b.identity
}

// Status merges the installer's artifact state with this Core's detector state.
// It reads no file and calls no key callback.
func (b *Backend) Status() privacy.ModelStatus {
	if b == nil {
		return privacy.ModelStatus{Device: privacy.ModelDeviceUnknown}
	}
	status := b.installer.Status()
	b.mu.Lock()
	helper := b.helper
	loading, lastErr, cpu := b.loading, b.lastErr, b.cpu
	fails, until := b.failuresLocked()
	b.mu.Unlock()

	requests, previews := b.queue.counts()
	status.Waiting = requests + previews
	status.Loading = loading
	status.FailureCount = fails
	status.BackoffUntilMS = until
	if helper != nil && !status.Downloading {
		status.Running = true
		status.GPU = helper.GPU()
		status.LoadMS = helper.LoadMS()
		status.Device = privacy.ModelDeviceMetal
		if !status.GPU {
			status.Device = privacy.ModelDeviceCPU
		} else if helperVulkanName(b.identity.Target) != "" {
			status.Device = privacy.ModelDeviceVulkan
		}
	} else {
		status.Device = privacy.ModelDeviceUnknown
		if cpu {
			// A Core fixed to CPU reports that even while unloaded: the next
			// request cannot return to the GPU.
			status.Device = privacy.ModelDeviceCPU
		}
	}
	// A detector failure is only reported when the artifact state itself has no
	// more specific fixed code: a download or verification error takes priority.
	if lastErr != "" && status.ErrorCode == "" {
		status.ErrorCode = lastErr
	}
	return status
}

// ProcessID reports the installed helper's PID only while that exact process is
// still live. It performs no I/O and never starts a process. The returned fact
// is an observation, not ownership or a routing decision.
func (b *Backend) ProcessID() (int, bool) {
	if b == nil {
		return 0, false
	}
	b.mu.Lock()
	helper := b.helper
	if helper == nil || !helper.alive() {
		b.mu.Unlock()
		return 0, false
	}
	pid := helper.PID()
	b.mu.Unlock()
	if pid <= 0 {
		return 0, false
	}
	return pid, true
}

// Verify revalidates the private artifacts and discards the enable-check
// credential. A real start obtains its own fresh credential through the factory.
func (b *Backend) Verify(ctx context.Context) error {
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
	// Nothing may start from an enable check. The credential simply goes away.
	_ = credential
	return nil
}

// StartDownload creates or reports the single installation operation.
func (b *Backend) StartDownload() (privacy.DownloadReceipt, error) {
	if b == nil {
		return privacy.DownloadReceipt{}, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	receipt, err := b.installer.Start()
	if err != nil {
		return privacy.DownloadReceipt{}, backendError(err)
	}
	return receipt, nil
}

// CancelDownload stops the current download and keeps its safe resume part.
func (b *Backend) CancelDownload() {
	if b == nil {
		return
	}
	b.installer.Cancel()
}

// Remove ends affected inference, fences and clears the detection cache and then
// removes the private artifacts. It reports only the actual result.
func (b *Backend) Remove(ctx context.Context) error {
	if b == nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	// Fence first: a late cache writeback of an older generation can no longer
	// become visible after the model is gone. startMu then keeps a start that is
	// already in flight from installing a helper after the artifacts are deleted.
	b.cache.fence()
	b.queue.drainAll(codeError(CodeCanceled), b.now())
	b.startMu.Lock()
	defer b.startMu.Unlock()
	joinCtx, cancel := b.joinContext(ctx)
	defer cancel()
	if err := b.dropHelper(joinCtx); err != nil && ctx.Err() != nil {
		return backendError(ctx.Err())
	}
	if err := b.cache.reset(ctx); err != nil {
		return backendError(err)
	}
	if err := b.installer.Remove(ctx); err != nil {
		return backendError(err)
	}
	return nil
}

// ResetCache fences the cache first, then waits for started writes to settle and
// clears the in-memory and on-disk results. It needs no usable or candidate key,
// so it is safe before a key repair. A failure never withdraws the fence.
func (b *Backend) ResetCache(ctx context.Context) error {
	if b == nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	if ctx == nil {
		return &privacy.Error{Code: privacy.CodeInvalid}
	}
	b.cache.fence()
	if err := b.cache.reset(ctx); err != nil {
		return backendError(err)
	}
	return nil
}

// Close stops the download, refuses and cancels queued work, unloads and joins
// the helper, persists nothing further and joins the cache writer and worker.
func (b *Backend) Close(ctx context.Context) error {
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

	// A shutdown join is bounded by a fixed internal deadline even if the
	// caller's context already ended: no worker, cache writer or process may
	// survive Close.
	joinCtx, joinCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer joinCancel()
	var firstErr error
	select {
	case <-b.workerDone:
	case <-joinCtx.Done():
		firstErr = joinCtx.Err()
	}
	// Reclamation gets its own fresh bound: even a worker that did not stop in
	// time must not leave a process or pipe behind, and a reclamation that fails
	// is reported rather than rounded up to success.
	reclaimCtx, reclaimCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer reclaimCancel()
	// A start attempt is bounded by the Core lifecycle, so cancelling b.ctx
	// aborts one that is still verifying or loading. The worker join above is
	// what proves the attempt returned: the worker performs every start, and its
	// own defer clears b.active only after the attempt has ended.
	if err := b.dropHelper(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	// The cache's fenced file must be gone before the writer stops, so a later
	// run can never reload what ResetCache or Remove fenced.
	if err := b.cache.settle(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	// One final snapshot is written, then the cache writer is joined. Nothing
	// further may publish.
	if err := b.cache.flush(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	b.cache.stopAndWait()
	// The download is cancelled and joined: a completed Close means the
	// installer owns no running operation. A join that does not finish inside
	// the shutdown bound is reported, never rounded up to success.
	if err := b.installer.CancelAndWait(reclaimCtx); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		return backendError(firstErr)
	}
	return nil
}

// joinContext bounds a reclamation step even when the caller's context has
// already ended, so Close and Remove can never abandon a process.
func (b *Backend) joinContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// Find runs one detection request. The identity and priority are explicit and
// never derived from current status. A cache hit returns at once with zero wait;
// a request that needs inference waits in the queue until the worker claims it
// or its context ends. The worker reads at most one IPC group per turn, so the
// queue re-selects the shortest remaining work after every call.
func (b *Backend) Find(ctx context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
	// The finder never claims a newer artifact than the caller froze: every
	// result carries the expected identity, including a failure result.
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
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return result, &privacy.Error{Code: privacy.CodeInvalid}
		}
	}
	if len(texts) == 0 {
		return result, nil
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return result, &privacy.Error{Code: privacy.CodeCanceled}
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

	key, keyOK := b.cacheKeyFor()
	generation := b.cache.generationNow()
	if keyOK {
		if matches, ok := b.cachedMatches(key, generation, texts); ok {
			// The result is a boundary of its own: a publication that landed
			// while the cache was read releases the request instead of letting
			// it adopt the retired detector's result.
			if b.policyRejects(priority, expected, epoch) {
				return result, errPolicySwitched
			}
			result.Matches = matches
			return result, nil
		}
	}

	// The caller's context bounds the wait and any start, so a client leaving
	// during a load aborts it and never triggers a fallback start. The batch that
	// is already running is finished under its own bounded drain context instead:
	// a request that goes away does not throw away work the helper already holds,
	// and its non-original result is still cached.
	job := newFindJob(ctx, texts, priority, expected, epoch, b.queue.nextSequence(), b.now())
	job.admit(generation)
	if b.backedOff() {
		// A Core in crash backoff answers at once: it does not queue work that
		// would only wait for a retry the Backend will not start.
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return result, &privacy.Error{Code: privacy.CodeCanceled}
	}
	// Policy admission and enqueue are decided under one lock, so a publication
	// that lands while this request is admitted either releases it here or finds
	// it in the queue and drains it.
	if !b.admitPolicyLocked(priority, expected, epoch) {
		b.mu.Unlock()
		return result, errPolicySwitched
	}
	enqueued, closed := b.queue.add(job)
	b.mu.Unlock()
	if !enqueued {
		// The queue refuses a taken preview slot and a closed Core under one
		// lock, so a Find that lost the race with Close can never be enqueued
		// into a queue nobody drains. A real request is refused only by Close.
		if closed {
			return result, &privacy.Error{Code: privacy.CodeCanceled}
		}
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	select {
	case outcome := <-job.done:
		result.Wait = outcome.wait
		if outcome.err != nil {
			return result, backendError(outcome.err)
		}
		result.Matches = outcome.matches
		return result, nil
	case <-ctx.Done():
		b.queue.remove(job)
		result.Wait = job.waitAt(b.now())
		return result, backendError(ctx.Err())
	}
}

// AdoptPolicy records the detector identity and selection epoch the durable
// policy just published, then releases this detector's real requests that froze
// an older epoch. A preview is left alone: it selects its own detector and is
// never dispatched. The snapshot is already visible to Freeze when this runs, so
// a caller released here retries against the new epoch.
func (b *Backend) AdoptPolicy(selection privacy.ModelIdentity, epoch uint64) {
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
	requests := b.queue.detachStale(epoch)
	b.mu.Unlock()
	failJobs(requests, errPolicySwitched, b.now())
}

// dispatchEpoch is the detector-selection epoch this call is bound to. A request
// carries the epoch its policy froze; a direct call without one falls back to
// the live epoch, preserving the previous admission behavior.
func (b *Backend) dispatchEpoch(ctx context.Context) uint64 {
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
func (b *Backend) admitPolicyLocked(priority privacy.Priority, expected privacy.ModelIdentity, epoch uint64) bool {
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
func (b *Backend) policyRejects(priority privacy.Priority, expected privacy.ModelIdentity, epoch uint64) bool {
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
func (b *Backend) switched(job *findJob) bool {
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
// cancellation no longer reaches the helper, but the operation's own deadline
// still does, and Core shutdown cancels it at once, so an abandoned batch cannot
// outlive either. The bound is real wall time: it is a containment limit, not a
// measured value, so it never depends on the injected clock.
func (b *Backend) workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(drainGrace)
	if own, ok := ctx.Deadline(); ok && own.Before(deadline) {
		deadline = own
	}
	drain, cancelDrain := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	stopShutdown := context.AfterFunc(b.ctx, cancelDrain)
	return drain, func() {
		stopShutdown()
		cancelDrain()
	}
}

// cacheKeyFor derives this Core's cache identity. A missing callback or an
// unavailable key disables the cache; it never fails detection or installation.
func (b *Backend) cacheKeyFor() (cacheKey, bool) {
	if b.cacheKey == nil {
		return cacheKey{}, false
	}
	base, err := b.cacheKey()
	if err != nil || len(base) == 0 {
		return cacheKey{}, false
	}
	key, err := deriveCacheKey(base, b.identity)
	if err != nil {
		return cacheKey{}, false
	}
	b.cache.use(key)
	return key, true
}

func (b *Backend) cachedMatches(key cacheKey, generation uint64, texts []string) ([][]privacy.Found, bool) {
	matches := make([][]privacy.Found, len(texts))
	for index, text := range texts {
		spans, ok := b.cache.get(key, text, generation)
		if !ok {
			return nil, false
		}
		matches[index] = spans
	}
	return matches, true
}

func (b *Backend) backedOff() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fails > 0 && b.now().Before(b.lastAttempt().Add(backoffAfter(b.fails)))
}

// lastAttempt is when the last failure was recorded.
func (b *Backend) lastAttempt() time.Time {
	if b.failureAt.IsZero() {
		return b.now()
	}
	return b.failureAt
}

// failuresLocked reports the consecutive detector failures and, while the crash
// backoff is still in force, the instant the next attempt is allowed. It is
// called with b.mu held, so the count and deadline come from one consistent
// state.
func (b *Backend) failuresLocked() (int, int64) {
	if b.fails <= 0 {
		return 0, 0
	}
	deadline := b.lastAttempt().Add(backoffAfter(b.fails))
	if !b.now().Before(deadline) {
		return b.fails, 0
	}
	return b.fails, deadline.UnixMilli()
}

func (b *Backend) succeeded() {
	b.mu.Lock()
	b.fails = 0
	b.failureAt = time.Time{}
	b.lastErr = ""
	b.mu.Unlock()
}

// refused records the latest fixed code without changing the crash count,
// backoff deadline or whether the helper is running.
func (b *Backend) refused(code string) {
	b.mu.Lock()
	b.lastErr = code
	b.mu.Unlock()
}

// failed records one consecutive failure and its fixed code. A canceled or
// timed-out request is a caller's decision, not a model crash, so it is not
// counted; a failure that ended because the Core is shutting down is not the
// model's failure either.
func (b *Backend) failed(ctx context.Context, err error) {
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

// worker is the single owner of inference. It drains queued jobs in priority
// order, unloads the helper after the idle bound, and exits on Core shutdown.
func (b *Backend) worker() {
	defer close(b.workerDone)
	// idle is armed for the helper of one epoch. Its expiry only unloads that
	// same helper: a helper started after the timer was armed is never ended by
	// an older idle window.
	var idle LoadTimer
	var idleEpoch uint64
	disarm := func() {
		if idle != nil {
			idle.Stop()
			idle, idleEpoch = nil, 0
		}
	}
	defer disarm()

	for {
		select {
		case <-b.ctx.Done():
			b.queue.failAll(codeError(CodeCanceled), b.now())
			return
		case <-b.queue.wake:
			disarm()
		case <-timerCh(idle):
			epoch := idleEpoch
			disarm()
			b.unloadIdle(epoch)
		}
		// Drain everything waiting, preferring a request over a preview at each
		// selection. A job that arrives while this loop runs is left to the next
		// wake, which the queue signal guarantees.
		for {
			job := b.queue.next()
			if job == nil {
				break
			}
			b.runJob(job)
		}
		if helper, epoch := b.helperState(); helper != nil && idle == nil {
			idle, idleEpoch = b.after(idleTimeout), epoch
		}
	}
}

func timerCh(timer LoadTimer) <-chan time.Time {
	if timer == nil {
		return nil
	}
	return timer.Chan()
}

func (b *Backend) currentHelper() *Helper {
	helper, _ := b.helperState()
	return helper
}

// helperState reads the current helper and its epoch under one lock.
func (b *Backend) helperState() (*Helper, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.helper, b.epoch
}

// unloadIdle ends the helper of epoch only. The idle window that expired belongs
// to that helper; one started later keeps its own window.
func (b *Backend) unloadIdle(epoch uint64) {
	if requests, previews := b.queue.counts(); requests+previews > 0 {
		return
	}
	b.mu.Lock()
	stale := b.helper == nil || b.epoch != epoch || b.active != nil || b.closed
	b.mu.Unlock()
	if stale {
		return
	}
	ctx, cancel := b.joinContext(b.ctx)
	defer cancel()
	_ = b.dropHelper(ctx)
}

// dropHelper removes the current helper and joins it. It is idempotent and never
// touches a helper a newer job already installed.
func (b *Backend) dropHelper(ctx context.Context) error {
	b.mu.Lock()
	helper := b.helper
	b.helper = nil
	if helper != nil {
		b.epoch++
	}
	b.mu.Unlock()
	if helper == nil {
		return nil
	}
	return helper.Close(ctx)
}

// installHelper publishes a ready helper and a new epoch.
func (b *Backend) installHelper(helper *Helper) {
	b.mu.Lock()
	b.helper = helper
	b.epoch++
	b.mu.Unlock()
}

// runJob runs at most one helper call for one claimed job, then puts the job
// back so the worker re-selects the shortest remaining work. The job's own work
// runs under a bounded drain context, so a caller that left still lets the
// helper finish and the cache keep a fully completed result; a start is refused
// when the caller's context has already ended.
func (b *Backend) runJob(job *findJob) {
	job.claim(b.now())
	wait := job.waitAt(b.now())
	b.mu.Lock()
	b.active = job
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.active = nil
		b.mu.Unlock()
	}()

	if job.ctx.Err() != nil {
		// The caller left before the worker claimed it. Nothing was started and
		// nothing is cached: this is the immediate cancel path, and the waiter
		// has already returned its measured wait.
		job.complete(jobOutcome{wait: wait, err: job.ctx.Err()})
		return
	}
	if b.switched(job) {
		job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
		return
	}
	key, keyOK := b.cacheKeyFor()
	generation := job.admittedGeneration()
	matches := make([][]privacy.Found, len(job.texts))
	var pending []int
	for index, text := range job.texts {
		if keyOK {
			if spans, ok := b.cache.get(key, text, generation); ok {
				matches[index] = spans
				continue
			}
		}
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		b.completeFind(job, matches, wait)
		return
	}

	// A helper start may only happen while the caller is still waiting: a
	// request that went away must never trigger a load or a CPU fallback. The
	// same original context bounds any later fallback start.
	if job.ctx.Err() != nil {
		job.complete(jobOutcome{wait: wait, err: job.ctx.Err()})
		return
	}
	workCtx, closeWork := b.workContext(job.ctx)
	defer closeWork()
	if b.backedOff() {
		job.complete(jobOutcome{wait: wait, err: codeError(CodeHelperFailed)})
		return
	}
	if b.switched(job) {
		// A publication between planning and start must not even start a helper.
		job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
		return
	}
	helper, err := b.ensureHelper(job)
	if err != nil {
		if b.switched(job) {
			job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
			return
		}
		// A missing or unverified artifact is the installer's state, not a model
		// crash: no process was started, so it must not begin a time backoff.
		// The next request can pick up an install that finished meanwhile.
		if !assetStateError(err) {
			b.failed(job.ctx, err)
		}
		job.complete(jobOutcome{wait: wait, err: err})
		return
	}
	var completed []bool
	run := func(target *Helper) error {
		if b.switched(job) {
			return errPolicySwitched
		}
		var err error
		completed, err = b.classifyRequest(workCtx, job, target, pending, matches)
		return err
	}
	err = b.turnWithFallback(workCtx, job.ctx, job, helper, run)
	if b.switched(job) {
		b.dropDeadHelper()
		b.publishCompleted(job.texts, matches, pending, completed, key, keyOK, generation)
		job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
		return
	}
	if err != nil {
		if errors.Is(err, errClassifyRefused) {
			// The helper answered this batch with the separate explicit
			// request-local refusal frame, so it is still running and this input
			// alone cannot be read. That is not a crash: keep the helper, record
			// the fixed code in status but never advance the crash count or the
			// backoff deadline, or one unreadable request would refuse every
			// other one for up to ten minutes.
			b.refused(privacy.CodePayloadTooLarge)
			job.complete(jobOutcome{wait: wait, err: inputRefusalError()})
			return
		}
		// A failed helper is joined and unpublished before anything else
		// happens, so a later start can never adopt it or its credential.
		b.dropDeadHelper()
		// A drain-context expiry is not the model's failure: the caller's own
		// cancellation already returned, so the backoff must not blame the model.
		if job.ctx.Err() == nil && workCtx.Err() == nil {
			b.failed(job.ctx, err)
		}
		job.complete(jobOutcome{wait: wait, err: err})
		return
	}
	b.succeeded()
	b.publishCompleted(job.texts, matches, pending, completed, key, keyOK, generation)
	b.completeFind(job, matches, wait)
}

// completeFind publishes one successful detector result only if the request's
// frozen selection epoch is still the published one. A switch that lands between
// the worker's last check and this point still releases the request, exactly as
// the normal completion path does.
func (b *Backend) completeFind(job *findJob, matches [][]privacy.Found, wait time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.admitPolicyLocked(job.priority, job.expected, job.policyEpoch) {
		job.complete(jobOutcome{wait: wait, err: errPolicySwitched})
		return
	}
	job.complete(jobOutcome{matches: matches, wait: wait})
}

// classifyRequest preserves the full request's join, IPC groups and context
// view budget. Policy is checked at every IPC boundary, including the view pass.
func (b *Backend) classifyRequest(ctx context.Context, job *findJob, helper *Helper, pending []int, matches [][]privacy.Found) ([]bool, error) {
	texts := job.texts
	completed := make([]bool, len(texts))
	for _, i := range pending {
		matches[i] = nil // A CPU retry starts the original plan from scratch.
	}
	inputs, positions, views := contextViewInputs(texts, pending)
	needsView := make([]bool, len(texts))
	for _, view := range views {
		needsView[view.index] = true
	}
	classify := func(input []string) ([][]privacy.Found, error) {
		if b.switched(job) {
			return nil, errPolicySwitched
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The helper checks this after encoding and immediately before it starts
		// writing the encoded batch. A policy switch during a large encode
		// therefore spends no write, and no policy lock is held across the pipe.
		stop := func() error {
			if b.switched(job) {
				return errPolicySwitched
			}
			return ctx.Err()
		}
		found, err := helper.ClassifyContextStop(ctx, input, stop)
		if err == nil && len(found) != len(input) {
			return nil, errors.New("privacy helper batch shape")
		}
		return found, err
	}
	chunks, placements := planBatches(texts, pending)
	for start := 0; start < len(chunks); {
		end, _ := groupEnd(chunks, start)
		found, err := classify(chunks[start:end])
		if err != nil {
			return completed, err
		}
		for i, spans := range found {
			group := placements[start+i]
			mapBatchSpans(texts, group, spans, matches)
			for _, place := range group {
				completed[place.index] = !needsView[place.index]
			}
		}
		start = end
	}
	if len(views) != 0 {
		found, err := classify(inputs)
		if err != nil {
			return completed, err
		}
		applyContextViews(texts, views, positions, found, matches)
		for _, view := range views {
			completed[view.index] = true
		}
	}
	return completed, nil
}

func (b *Backend) publishCompleted(texts []string, matches [][]privacy.Found, pending []int, completed []bool, key cacheKey, keyOK bool, generation uint64) {
	if !keyOK || completed == nil {
		return
	}
	wrote := false
	for _, index := range pending {
		if completed[index] {
			b.cache.put(key, texts[index], matches[index], generation)
			wrote = true
		}
	}
	if wrote {
		b.cache.signalSave()
	}
}

// turnWithFallback runs the request and, when a GPU helper fails while
// running, joins it, fixes CPU and repeats the original plan. The
// CPU attempt never recurses: a CPU failure is returned to the caller and enters
// the backoff. A batch the helper itself refused is returned at once: the
// process is healthy, so no fallback start may be spent on an input the other
// mode cannot read either. A policy switch that landed before the retry stops
// the request at the current call boundary instead of starting another call.
//
// drain is the bounded context that lets an already-started batch finish after
// its caller left. admission is the caller's own context: a fallback start is
// only allowed while the original request is still live, so a cancellation
// during inference can never cause a new process.
func (b *Backend) turnWithFallback(drain, admission context.Context, job *findJob, helper *Helper, run func(*Helper) error) error {
	err := run(helper)
	if err == nil || errors.Is(err, errClassifyRefused) {
		return err
	}
	if admission.Err() != nil || b.ctx.Err() != nil || drain.Err() != nil || b.cpuFixed() || !gpuRuntime(helper) {
		return err
	}
	if b.switched(job) {
		return errPolicySwitched
	}
	// A GPU helper failed while answering. It is already joined by Classify;
	// dropHelper finishes reclamation so the new credential cannot be taken
	// before the old process is gone.
	if closeErr := b.dropHelper(admission); closeErr != nil && admission.Err() != nil {
		return admission.Err()
	}
	if b.switched(job) {
		return errPolicySwitched
	}
	cpuHelper, startErr := b.startCPU(admission, err)
	if startErr != nil {
		return startErr
	}
	return run(cpuHelper)
}

// dropDeadHelper unpublishes and joins the installed helper once it can never
// answer again. Classify terminates a helper on every protocol, pipe or context
// failure, so the installed helper after a failed batch is dead — including the
// CPU helper of a failed retry, which must never stay installed for a later
// request to adopt. A helper that is still healthy (for example when a batch was
// refused before it was sent) is left installed and reusable. The join uses its
// own bounded context because the caller may already be gone.
func (b *Backend) dropDeadHelper() {
	b.mu.Lock()
	installed := b.helper
	if installed == nil || !installed.dead() {
		b.mu.Unlock()
		return
	}
	b.helper = nil
	b.epoch++
	b.mu.Unlock()
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = installed.Close(closeCtx)
}

// ensureHelper returns the running helper, starting one if needed. A GPU start
// that failed to start or to load is retried once on CPU. Nothing else is: a
// cancellation, an exhausted operation budget and a failed re-verification all
// propagate unchanged.
func (b *Backend) ensureHelper(job *findJob) (*Helper, error) {
	ctx := job.ctx
	if helper := b.currentHelper(); helper != nil {
		return helper, nil
	}
	b.mu.Lock()
	cpu := b.cpu
	b.loading = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.loading = false
		b.mu.Unlock()
	}()
	if b.switched(job) {
		return nil, errPolicySwitched
	}

	helper, err := b.startHelper(ctx, cpu)
	if err == nil {
		return helper, nil
	}
	if cpu || !mayFallBackToCPU(ctx, b.ctx, err) {
		return nil, err
	}
	if b.switched(job) {
		return nil, errPolicySwitched
	}
	// The GPU really failed to start or to load; StartHelper has already killed
	// and joined it. This Core is fixed to CPU from here on, then gets a fresh
	// credential and exactly one CPU start under the same context.
	return b.startCPU(ctx, err)
}

// mayFallBackToCPU reports whether a failed GPU attempt earns the one CPU
// retry. Only a GPU that could not start or load is a GPU defect: the helper's
// own startup/loading failure (CodeHelperFailed) or the fixed load bound's
// marker. A caller that already left, the operation's remaining time, a closed
// Core, a missing or unverified artifact and an invalid credential are
// decisions or boundaries, so they never start anything new.
func mayFallBackToCPU(ctx, lifecycle context.Context, err error) bool {
	if err == nil || ctx == nil || ctx.Err() != nil || (lifecycle != nil && lifecycle.Err() != nil) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isLoadTimeout(err) {
		return true
	}
	var layer *Error
	if errors.As(err, &layer) && layer != nil {
		switch layer.Code {
		case CodeCredentialInvalid, CodeNotInstalled, CodeVerificationFailed,
			CodeUnsupported, CodeInvalid, CodeCanceled, CodeTimeout, CodeBusy,
			CodeDownloadFailed, CodeDownloadCorrupt, CodeDiskFull, CodeInstallFailed:
			return false
		}
	}
	return true
}

// startHelper obtains a fresh credential and starts exactly the requested mode.
// startMu is held across the credential and the start so a concurrent Remove
// cannot delete the artifacts between them. The start is driven by a context
// derived from the Core lifecycle as well as the caller, so Close can abort a
// loading helper without touching the caller's own deadline.
func (b *Backend) startHelper(ctx context.Context, cpu bool) (*Helper, error) {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.isClosed() {
		return nil, codeError(CodeCanceled)
	}
	startCtx, stop := b.startContext(ctx)
	defer stop()
	credential, err := b.installer.Verify(startCtx)
	if err != nil {
		return nil, err
	}
	helper, err := b.factory(startCtx, credential, cpu, b.process)
	if err != nil {
		return nil, err
	}
	b.installHelper(helper)
	return helper, nil
}

// startContext links a start to the Core lifecycle without moving the caller's
// deadline. Cancellation (Close) aborts the start; the earlier of the two
// deadlines still bounds it, so a fallback can never gain time.
func (b *Backend) startContext(ctx context.Context) (context.Context, context.CancelFunc) {
	linked, cancel := context.WithCancel(ctx)
	stopShutdown := context.AfterFunc(b.ctx, cancel)
	return linked, func() {
		stopShutdown()
		cancel()
	}
}

func (b *Backend) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// startCPU fixes this Core's mode and performs the single CPU attempt.
func (b *Backend) startCPU(ctx context.Context, cause error) (*Helper, error) {
	b.mu.Lock()
	b.cpu = true
	b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	helper, err := b.startHelper(ctx, true)
	if err != nil {
		return nil, err
	}
	_ = cause
	return helper, nil
}

func (b *Backend) cpuFixed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cpu
}

// gpuRuntime reports that the helper under test really reported a GPU device.
// A helper that already fell back to CPU inside its own hello needs no retry.
func gpuRuntime(helper *Helper) bool {
	return helper != nil && helper.GPU()
}

// backendError projects any internal failure onto the parent's fixed codes.
func backendError(err error) error {
	if err == nil {
		return nil
	}
	var wire *privacy.Error
	if errors.As(err, &wire) && wire != nil {
		return wire
	}
	var layer *Error
	if errors.As(err, &layer) && layer != nil {
		switch layer.Code {
		case CodeCanceled:
			return &privacy.Error{Code: privacy.CodeCanceled}
		case CodeTimeout:
			return &privacy.Error{Code: privacy.CodeTimeout}
		case CodeInvalid:
			return &privacy.Error{Code: privacy.CodeInvalid}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &privacy.Error{Code: privacy.CodeTimeout}
	}
	if errors.Is(err, context.Canceled) {
		return &privacy.Error{Code: privacy.CodeCanceled}
	}
	return &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
}
