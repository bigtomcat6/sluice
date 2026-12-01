package pii

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// The backend tests drive the real Backend, the real production orchestration
// and a compiled synthetic helper installed by the real installer. Nothing here
// composes a GPU/CPU sequence by hand: the fallback asserted below is the one the
// Backend itself performs.

const (
	// These mirror testdata/fake_helper.go's own control files. The fixture is a
	// separate program and cannot import this package.
	gateTagName       = "gate-tag"
	releasePrefix     = "release-"
	batchesName       = "batches.log"
	cpuFailMarkerName = "cpu-fail"
)

const backendFixtureTimeout = 30 * time.Second

var gateSequence atomic.Int64

// testClock is the Backend's own clock seam. It decides the measured queue wait,
// the crash backoff deadline and the idle deadline; a test advances or fires it,
// never a sleep.
type testClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []*testWait
}

type testWait struct {
	d       time.Duration
	ch      chan time.Time
	mu      sync.Mutex
	fired   bool
	stopped bool
}

func newTestClock() *testClock {
	return &testClock{now: time.Unix(1700000000, 0).UTC()}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *testClock) After(d time.Duration) LoadTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	wait := &testWait{d: d, ch: make(chan time.Time, 1)}
	c.waits = append(c.waits, wait)
	return wait
}

func (w *testWait) Chan() <-chan time.Time { return w.ch }

func (w *testWait) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
}

func (c *testClock) durations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.waits))
	for index, wait := range c.waits {
		out[index] = wait.d
	}
	return out
}

func (c *testClock) last() *testWait {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.waits) == 0 {
		return nil
	}
	return c.waits[len(c.waits)-1]
}

func (w *testWait) fire() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired {
		return false
	}
	w.fired = true
	w.ch <- time.Now()
	return true
}

// waitClockDuration waits for at least one wait of the wanted duration and
// returns it, so a test never depends on which unrelated wait came first.
func waitClockDuration(t *testing.T, clock *testClock, want time.Duration) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, got := range clock.durations() {
			if got == want {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=clock-duration-missing want_seconds=%d", int(want/time.Second))
}

// keyHolder is a mutable CacheKey callback. It never holds its own lock while
// running a test hook, so a test can prove the Backend does not hold a cache lock
// across the callback.
type keyHolder struct {
	mu    sync.Mutex
	value []byte
	err   error
	hook  func()
}

func (h *keyHolder) get() ([]byte, error) {
	h.mu.Lock()
	hook := h.hook
	value := append([]byte(nil), h.value...)
	err := h.err
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return value, err
}

func (h *keyHolder) set(value []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.value = append([]byte(nil), value...)
}

func (h *keyHolder) setHook(hook func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hook = hook
}

// factoryCall records one real StartHelper request from the Backend.
type factoryCall struct {
	cpu         bool
	credential  *VerifiedArtifacts
	deadline    time.Time
	hasDeadline bool
	joinedPrior bool
	helper      *Helper
}

// factoryRecorder wraps the production helper factory. It observes which mode
// the Backend asked for, on which credential and under which deadline, and
// whether every earlier helper process had already been joined at that moment.
// Join state is read from the helper's own wait-done channel and never from
// Cmd.ProcessState, so observing it cannot race the production waiter.
type factoryRecorder struct {
	mu        sync.Mutex
	inner     HelperFactory
	helpers   []*Helper
	calls     []factoryCall
	waitPrior func() bool
}

func (r *factoryRecorder) start(ctx context.Context, artifacts *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error) {
	call := factoryCall{cpu: cpu, credential: artifacts}
	call.deadline, call.hasDeadline = ctx.Deadline()
	r.mu.Lock()
	for _, prior := range r.helpers {
		select {
		case <-prior.waitDone:
		default:
			call.joinedPrior = false
			r.mu.Unlock()
			return r.finishStart(ctx, artifacts, cpu, deps, call)
		}
	}
	call.joinedPrior = true
	r.mu.Unlock()
	return r.finishStart(ctx, artifacts, cpu, deps, call)
}

func (r *factoryRecorder) finishStart(ctx context.Context, artifacts *VerifiedArtifacts, cpu bool, deps ProcessDeps, call factoryCall) (*Helper, error) {
	helper, err := r.inner(ctx, artifacts, cpu, deps)
	r.mu.Lock()
	call.helper = helper
	r.calls = append(r.calls, call)
	if helper != nil {
		r.helpers = append(r.helpers, helper)
	}
	r.mu.Unlock()
	return helper, err
}

func (r *factoryRecorder) snapshot() []factoryCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]factoryCall, len(r.calls))
	copy(out, r.calls)
	return out
}

// joined reports whether every helper the factory started has already been
// joined by the code under test. Channel close is the production waiter's own
// happens-before edge, so this observation is race free.
func (r *factoryRecorder) joined() bool {
	r.mu.Lock()
	helpers := append([]*Helper(nil), r.helpers...)
	r.mu.Unlock()
	for _, helper := range helpers {
		select {
		case <-helper.waitDone:
		default:
			return false
		}
	}
	return true
}

// backendFixture owns one installed synthetic artifact set and the seams a
// backend test needs. A restart rebuilds the installer over the same private
// state so the cache file is the only thing carried across.
type backendFixture struct {
	state     string
	manifest  Manifest
	tag       string
	installer *Installer
	recorder  *startRecorder
	loads     *fakeClock
	clock     *testClock
	keys      *keyHolder
	factory   *factoryRecorder
	backend   *Backend
}

func newBackendFixture(t *testing.T, mode string) *backendFixture {
	t.Helper()
	target := testTarget(t)
	binary := fakeHelperBinary(t, mode)
	entries := canonicalHelperEntries(target)
	vulkan := fixtureVulkanName(target)
	for index := range entries {
		if entries[index].Name == helperExeName(target) || (vulkan != "" && entries[index].Name == vulkan) {
			entries[index].Data = binary
		}
	}
	helperZip := buildZip(t, entries)
	model := testModelBytes()
	_, srv := startFakeArtifacts(t, model, helperZip)
	state := newStateDir(t)
	manifest := testManifest(srv.URL, model, helperZip, target)
	fixture := &backendFixture{
		state:     state,
		manifest:  manifest,
		installer: newTestInstaller(t, state, manifest, InstallDeps{}),
		recorder:  newStartRecorder(),
		loads:     &fakeClock{},
		clock:     newTestClock(),
		keys:      &keyHolder{},
	}
	startAndWait(t, fixture.installer)
	fixture.factory = &factoryRecorder{inner: StartHelper}
	// Every fixture publishes its own tag before any process starts, so the
	// synthetic helper's counter and gate file belong to this test only.
	fixture.tag = strconv.FormatInt(gateSequence.Add(1), 10)
	path := filepath.Join(fakeHelperDir.control, gateTagName)
	if err := os.WriteFile(path, []byte(fixture.tag), 0o600); err != nil {
		t.Fatalf("case=gate-tag-write-failed")
	}
	return fixture
}

// reinstall builds a second installer over the same private state, which is what
// Core does after a restart. The artifacts are re-verified from their bytes.
func (f *backendFixture) reinstall(t *testing.T) {
	t.Helper()
	f.installer = newTestInstaller(t, f.state, f.manifest, InstallDeps{})
}

func (f *backendFixture) open(t *testing.T, cache bool) *Backend {
	t.Helper()
	return f.openWithPolicyEpoch(t, cache, nil)
}

// openWithPolicyEpoch opens the fixture with an explicit published selection
// epoch seam. Nil keeps the backend's own adopted epoch.
func (f *backendFixture) openWithPolicyEpoch(t *testing.T, cache bool, policyEpoch func() uint64) *Backend {
	t.Helper()
	deps := BackendDeps{
		Installer:   f.installer,
		Factory:     f.factory.start,
		Start:       f.recorder.start,
		LoadAfter:   f.loads.after,
		After:       f.clock.After,
		Now:         f.clock.Now,
		PolicyEpoch: policyEpoch,
	}
	if cache {
		deps.CacheKey = f.keys.get
	}
	backend, err := NewBackend(context.Background(), f.state, deps)
	if err != nil {
		t.Fatalf("case=backend-open-failed")
	}
	f.backend = backend
	return backend
}

func (f *backendFixture) close(t *testing.T) {
	t.Helper()
	if f.backend == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), backendFixtureTimeout)
	defer cancel()
	if err := f.backend.Close(ctx); err != nil {
		t.Fatalf("case=backend-close-failed")
	}
	f.backend = nil
}

// holdCPUFailure marks this run's CPU helper so its next batch fails, and
// releaseCPUFailure lets a newly started CPU helper answer normally.
func (f *backendFixture) holdCPUFailure(t *testing.T) {
	t.Helper()
	path := filepath.Join(fakeHelperDir.control, cpuFailMarkerName+"-"+f.tag)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("case=cpu-fail-marker-write-failed")
	}
}

func (f *backendFixture) releaseCPUFailure(t *testing.T) {
	t.Helper()
	path := filepath.Join(fakeHelperDir.control, cpuFailMarkerName+"-"+f.tag)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("case=cpu-fail-marker-remove-failed")
	}
}

// releaseGate lets this fixture's gated helper answer every batch it holds. A
// gate can be released more than once; each release lets the helper answer the
// next held batch too.
func (f *backendFixture) releaseGate(t *testing.T) {
	t.Helper()
	if f.tag == "" {
		t.Fatal("case=gate-tag-missing")
	}
	path := filepath.Join(fakeHelperDir.control, releasePrefix+f.tag)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("case=gate-release-failed")
	}
}

// holdGate re-arms the gate for the next held batch.
func (f *backendFixture) holdGate(t *testing.T) {
	t.Helper()
	if f.tag == "" {
		t.Fatal("case=gate-tag-missing")
	}
	path := filepath.Join(fakeHelperDir.control, releasePrefix+f.tag)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("case=gate-hold-failed")
	}
}

type batchRecord struct {
	texts int
	bytes int
}

// batchRecords are this fixture's own protocol counter: the number of texts and
// their total bytes per batch. It never holds a text.
func (f *backendFixture) batchRecords(t *testing.T) []batchRecord {
	t.Helper()
	if fakeHelperDir.control == "" || f.tag == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(fakeHelperDir.control, batchesName+"-"+f.tag))
	if err != nil {
		return nil
	}
	var out []batchRecord
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		texts, textsErr := strconv.Atoi(fields[0])
		bytes, bytesErr := strconv.Atoi(fields[1])
		if textsErr != nil || bytesErr != nil {
			continue
		}
		out = append(out, batchRecord{texts: texts, bytes: bytes})
	}
	return out
}

func (f *backendFixture) batchCount(t *testing.T) int {
	t.Helper()
	return len(f.batchRecords(t))
}

func (f *backendFixture) waitBatches(t *testing.T, atLeast int) []batchRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if records := f.batchRecords(t); len(records) >= atLeast {
			return records
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=batch-count-short count=%d want=%d", f.batchCount(t), atLeast)
	return nil
}

func waitStarts(t *testing.T, recorder *startRecorder, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := int(recorder.starts.Load()); got >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=start-count-short count=%d want=%d", int(recorder.starts.Load()), want)
}

// waitAllJoined waits until every helper the factory started has been joined.
// It reads the production waiter's own channel close, never Cmd.ProcessState.
func waitAllJoined(t *testing.T, fixture *backendFixture) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.factory.joined() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=processes-not-joined count=%d", len(fixture.factory.snapshot()))
}

func waitWaiting(t *testing.T, backend *Backend, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := backend.Status().Waiting; got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=waiting-count-mismatch got=%d want=%d", backend.Status().Waiting, want)
}

func waitRunning(t *testing.T, backend *Backend, want bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := backend.Status().Running; got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=running-state-mismatch got=%t want=%t", backend.Status().Running, want)
}

// waitJobIdle waits until the worker holds no job. It reads the state the worker
// publishes, so a "no further start" assertion is made after the attempt settled.
func waitJobIdle(t *testing.T, backend *Backend) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		backend.mu.Lock()
		active := backend.active
		backend.mu.Unlock()
		if active == nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("case=worker-job-never-settled")
}

type findOutcome struct {
	result privacy.FindResult
	err    error
}

func startFind(backend interface {
	Find(context.Context, []string, privacy.Priority, privacy.ModelIdentity) (privacy.FindResult, error)
}, ctx context.Context, texts []string, priority privacy.Priority, identity privacy.ModelIdentity) <-chan findOutcome {
	out := make(chan findOutcome, 1)
	go func() {
		result, err := backend.Find(ctx, texts, priority, identity)
		out <- findOutcome{result: result, err: err}
	}()
	return out
}

func waitFind(t *testing.T, outcome <-chan findOutcome) findOutcome {
	t.Helper()
	select {
	case got := <-outcome:
		return got
	case <-time.After(backendFixtureTimeout):
		t.Fatal("case=find-never-returned")
		return findOutcome{}
	}
}

func TestPIIIdleBackoffAndBudget(t *testing.T) {
	t.Run("a GPU load timeout joins the old helper then starts one CPU helper with a fresh credential", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		before := fixture.batchCount(t)

		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		waitStarts(t, fixture.recorder, 1)
		if got := fixture.loads.requests(); len(got) != 1 || got[0] != gpuLoadTimeout {
			t.Fatalf("case=gpu-load-bound-count count=%d", len(got))
		}
		if !fixture.loads.latest().fire() {
			t.Fatal("case=fake-load-timer-already-fired")
		}
		result := waitFind(t, outcome)
		if result.err != nil {
			t.Fatalf("case=fallback-failed")
		}
		if len(result.result.Matches) != 1 || len(result.result.Matches[0]) != 1 {
			t.Fatalf("case=fallback-matches spans=%d", countSpans(result.result.Matches))
		}
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=start-count count=%d want=2", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 2 || calls[0].cpu || !calls[1].cpu {
			t.Fatalf("case=fallback-mode-count count=%d", len(calls))
		}
		if calls[0].credential == calls[1].credential {
			t.Fatal("case=cpu-reused-old-credential")
		}
		if !calls[1].joinedPrior {
			t.Fatal("case=cpu-started-before-gpu-joined")
		}
		if got := len(fixture.loads.requests()); got != 1 {
			t.Fatalf("case=cpu-load-timer-count count=%d", got)
		}
		if got := fixture.batchCount(t) - before; got != 1 {
			t.Fatalf("case=batch-count count=%d want=1", got)
		}
		status := backend.Status()
		if !status.Running || status.GPU || status.Device != privacy.ModelDeviceCPU {
			t.Fatalf("case=device-state-mismatch gpu=%t", status.GPU)
		}

		// The idle deadline unloads the CPU helper. The next request must start
		// CPU again: a GPU that failed fixed this Core's mode.
		waitClockDuration(t, fixture.clock, idleTimeout)
		fixture.clock.last().fire()
		waitAllJoined(t, fixture)
		waitRunning(t, backend, false)
		second := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		if got := waitFind(t, second); got.err != nil {
			t.Fatalf("case=cpu-restart-failed")
		}
		waitStarts(t, fixture.recorder, 3)
		calls = fixture.factory.snapshot()
		if len(calls) != 3 || !calls[2].cpu {
			t.Fatalf("case=cpu-not-sticky calls=%d", len(calls))
		}
	})

	t.Run("a GPU runtime failure joins it, fixes CPU and retries once", func(t *testing.T) {
		fixture := newBackendFixture(t, "crashsecondgpu")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		// The first batch answers on the GPU, so the helper is running when the
		// second request arrives.
		if got := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=gpu-first-batch-failed")
		}
		status := backend.Status()
		if !status.Running || !status.GPU {
			t.Fatalf("case=gpu-not-reported gpu=%t", status.GPU)
		}

		second := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
		if second.err != nil {
			t.Fatalf("case=gpu-runtime-fallback-failed")
		}
		if len(second.result.Matches) != 1 || len(second.result.Matches[0]) != 1 {
			t.Fatalf("case=gpu-runtime-matches spans=%d", countSpans(second.result.Matches))
		}
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=gpu-runtime-start-count count=%d want=2", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 2 || calls[0].cpu || !calls[1].cpu {
			t.Fatalf("case=gpu-runtime-modes calls=%d", len(calls))
		}
		if calls[0].credential == calls[1].credential {
			t.Fatal("case=gpu-runtime-reused-credential")
		}
		if !calls[1].joinedPrior {
			t.Fatal("case=gpu-runtime-cpu-started-before-join")
		}
		// The failed GPU process must be reaped, not merely dropped: closure of
		// its own wait channel is the production waiter's happens-before edge.
		crashed := calls[0].helper
		if crashed == nil {
			t.Fatal("case=gpu-runtime-helper-unrecorded")
		}
		select {
		case <-crashed.waitDone:
		default:
			t.Fatal("case=gpu-runtime-crashed-helper-not-joined")
		}
		// CPU is now fixed for this Core, and a later request starts CPU only.
		if got := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=cpu-after-runtime-failure-failed")
		}
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=cpu-sticky-start-count count=%d want=2", got)
		}
	})

	t.Run("a CPU retry failure backs off without another start", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadfail")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		waitStarts(t, fixture.recorder, 1)
		if !fixture.loads.latest().fire() {
			t.Fatal("case=fake-load-timer-already-fired")
		}
		result := waitFind(t, outcome)
		requireFixed(t, result.err, privacy.CodeConfigurationUnavailable)
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=start-count count=%d want=2", got)
		}
		if got := len(fixture.factory.snapshot()); got != 2 {
			t.Fatalf("case=factory-count count=%d want=2", got)
		}
		if backend.Status().Waiting != 0 {
			t.Fatalf("case=backoff-queued count=%d", backend.Status().Waiting)
		}

		started := time.Now()
		_, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		requireFixed(t, err, privacy.CodeConfigurationUnavailable)
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("case=backoff-blocked seconds=%d", int(elapsed/time.Second))
		}
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=backoff-start-count count=%d want=2", got)
		}

		// 29 of the 30 seconds: still held back, and nothing starts.
		fixture.clock.Advance(29 * time.Second)
		_, err = backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		requireFixed(t, err, privacy.CodeConfigurationUnavailable)
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=early-backoff-start-count count=%d want=2", got)
		}
		// 30 seconds: tried again. This Core is already fixed to CPU, so the
		// retry is one CPU start and no new GPU load window.
		fixture.clock.Advance(time.Second)
		second := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		requireFixed(t, waitFind(t, second).err, privacy.CodeConfigurationUnavailable)
		if got := int(fixture.recorder.starts.Load()); got != 3 {
			t.Fatalf("case=second-start-count count=%d want=3", got)
		}
		if got := len(fixture.loads.requests()); got != 1 {
			t.Fatalf("case=retry-gpu-load-window count=%d want=1", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 3 || !calls[2].cpu {
			t.Fatalf("case=retry-not-cpu calls=%d", len(calls))
		}
		// The second consecutive failure doubles the backoff: 60 seconds, and a
		// request inside it is still held back.
		fixture.clock.Advance(59 * time.Second)
		_, err = backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		requireFixed(t, err, privacy.CodeConfigurationUnavailable)
		if got := int(fixture.recorder.starts.Load()); got != 3 {
			t.Fatalf("case=doubled-backoff-start-count count=%d want=3", got)
		}
	})

	t.Run("the crash backoff doubles from 30 seconds and caps at 10 minutes", func(t *testing.T) {
		want := []time.Duration{
			30 * time.Second,
			60 * time.Second,
			120 * time.Second,
			240 * time.Second,
			480 * time.Second,
			600 * time.Second,
			600 * time.Second,
		}
		for index, expected := range want {
			if got := backoffAfter(index + 1); got != expected {
				t.Fatalf("case=backoff-mismatch attempt=%d seconds=%d", index+1, int(got/time.Second))
			}
		}
	})

	t.Run("the GPU and CPU attempts share the original deadline", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		original, ok := ctx.Deadline()
		if !ok {
			t.Fatal("case=test-deadline-missing")
		}
		outcome := startFind(backend, ctx, []string{"hi Alice"}, privacy.RequestPriority, identity)
		waitStarts(t, fixture.recorder, 1)
		if got := fixture.loads.requests(); len(got) != 1 || got[0] != gpuLoadTimeout {
			t.Fatalf("case=gpu-load-bound-count count=%d", len(got))
		}
		fixture.loads.latest().fire()
		if result := waitFind(t, outcome); result.err != nil {
			t.Fatalf("case=shared-deadline-failed")
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 2 || !calls[1].hasDeadline {
			t.Fatalf("case=cpu-deadline-missing calls=%d", len(calls))
		}
		if calls[1].deadline.After(original) {
			t.Fatal("case=retry-extended-the-deadline")
		}
	})

	t.Run("a 120 second privacy budget bounds the GPU window and forbids a reset", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		// Task 10 opens one 120 second subcontext for the whole privacy phase;
		// Task 9 must spend it, never reopen it.
		budget, endBudget := context.WithTimeout(context.Background(), 120*time.Second)
		defer endBudget()
		identity := backend.ArtifactIdentity()
		outcome := startFind(backend, budget, []string{"hi Alice"}, privacy.RequestPriority, identity)
		waitStarts(t, fixture.recorder, 1)
		requests := fixture.loads.requests()
		if len(requests) != 1 {
			t.Fatalf("case=budget-window-count count=%d", len(requests))
		}
		// The GPU bound is the fixed 40 seconds: it is smaller than the remaining
		// budget, so a load timeout is a GPU failure and one CPU retry follows.
		if requests[0] != gpuLoadTimeout {
			t.Fatalf("case=budget-window-seconds seconds=%d", int(requests[0]/time.Second))
		}
		if !fixture.loads.latest().fire() {
			t.Fatal("case=budget-timer-already-fired")
		}
		if result := waitFind(t, outcome); result.err != nil {
			t.Fatalf("case=budget-fallback-failed")
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 2 || !calls[1].hasDeadline {
			t.Fatalf("case=budget-cpu-deadline calls=%d", len(calls))
		}
		original, _ := budget.Deadline()
		if calls[1].deadline.After(original) {
			t.Fatal("case=budget-reset-on-retry")
		}
		// No second GPU window exists: exactly one load bound was requested.
		if got := len(fixture.loads.requests()); got != 1 {
			t.Fatalf("case=budget-second-gpu-window count=%d want=1", got)
		}
	})

	t.Run("an exhausted operation budget starts no CPU helper", func(t *testing.T) {
		fixture := newBackendFixture(t, "loadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		// The budget is smaller than the fixed GPU load bound, so the load window
		// is capped by the caller's remaining time. Its expiry is budget
		// exhaustion, not a GPU that failed to load: nothing may be retried.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		outcome := startFind(backend, ctx, []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		waitStarts(t, fixture.recorder, 1)
		requests := fixture.loads.requests()
		if len(requests) != 1 || requests[0] > 20*time.Second || requests[0] <= 0 {
			t.Fatalf("case=budget-load-window count=%d", len(requests))
		}
		if !fixture.loads.latest().fire() {
			t.Fatal("case=budget-load-timer-already-fired")
		}
		requireFixed(t, waitFind(t, outcome).err, privacy.CodeTimeout)
		waitJobIdle(t, backend)
		waitAllJoined(t, fixture)
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=budget-start-count count=%d want=1", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 1 {
			t.Fatalf("case=budget-factory-count count=%d want=1", len(calls))
		}
		if calls[0].cpu {
			t.Fatal("case=budget-retried-on-cpu")
		}
	})

	t.Run("a canceled operation disarms the GPU load wait and starts no CPU helper", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		ctx, cancel := context.WithCancel(context.Background())
		outcome := startFind(backend, ctx, []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		waitStarts(t, fixture.recorder, 1)
		cancel()
		requireFixed(t, waitFind(t, outcome).err, privacy.CodeCanceled)
		// Cancellation ends the start's own load wait: awaitReady disarms the
		// load timer and joins the helper before StartHelper returns. Waiting for
		// the worker to settle makes that happens-before explicit; firing the
		// fake timer after cancellation would race that cleanup and test nothing
		// real.
		waitJobIdle(t, backend)
		if fixture.loads.latest().fire() {
			t.Fatal("case=canceled-operation-left-load-timer-armed")
		}
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=canceled-start-count count=%d want=1", got)
		}
		if got := len(fixture.factory.snapshot()); got != 1 {
			t.Fatalf("case=canceled-factory-count count=%d want=1", got)
		}
	})

	t.Run("a cancellation during GPU inference never verifies or starts a CPU helper", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuruntimegatefail")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		// The first batch answers on the GPU, so the helper is running.
		if got := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=gpu-warmup-failed")
		}
		// The second batch is held by the helper after it recorded it, so the
		// GPU is really inferring when the caller is canceled.
		ctx, cancel := context.WithCancel(context.Background())
		running := startFind(backend, ctx, []string{"mail bob@example.com"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 2)
		cancel()
		requireFixed(t, waitFind(t, running).err, privacy.CodeCanceled)

		// The already-claimed batch is allowed to drain, and the GPU fails while
		// doing so. That failure must not authorize a new verification or start:
		// the original request is gone.
		fixture.releaseGate(t)
		waitJobIdle(t, backend)
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=during-inference-cancel-start-count count=%d want=1", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 1 || calls[0].cpu {
			t.Fatalf("case=during-inference-cancel-mode calls=%d", len(calls))
		}
		if got := fixture.batchCount(t); got != 2 {
			t.Fatalf("case=during-inference-cancel-batches count=%d want=2", got)
		}
		// The Core is not CPU-fixed by a request that no longer exists: the next
		// real request starts a GPU helper again.
		if got := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=gpu-after-cancel-failed")
		}
		waitStarts(t, fixture.recorder, 2)
		calls = fixture.factory.snapshot()
		if len(calls) != 2 || calls[1].cpu {
			t.Fatalf("case=gpu-not-reused calls=%d", len(calls))
		}
	})

	t.Run("a real GPU startup failure earns one CPU attempt", func(t *testing.T) {
		// The GPU process reports its own hello error and exits at once. That is
		// an actual startup/loading failure, not a load timeout, a cancellation
		// or an exhausted budget, so exactly one CPU attempt is owed.
		fixture := newBackendFixture(t, "gpuhellofail")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		result := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
		if result.err != nil {
			t.Fatalf("case=gpu-hello-fail-fallback-failed")
		}
		if len(result.result.Matches) != 1 || len(result.result.Matches[0]) != 1 {
			t.Fatalf("case=gpu-hello-fail-matches spans=%d", countSpans(result.result.Matches))
		}
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=gpu-hello-fail-start-count count=%d want=2", got)
		}
		calls := fixture.factory.snapshot()
		if len(calls) != 2 || calls[0].cpu || !calls[1].cpu {
			t.Fatalf("case=gpu-hello-fail-modes calls=%d", len(calls))
		}
		if calls[0].credential == calls[1].credential {
			t.Fatal("case=gpu-hello-fail-reused-credential")
		}
		if !calls[1].joinedPrior {
			t.Fatal("case=gpu-hello-fail-cpu-started-before-join")
		}
		status := backend.Status()
		if !status.Running || status.GPU || status.Device != privacy.ModelDeviceCPU {
			t.Fatalf("case=gpu-hello-fail-device gpu=%t", status.GPU)
		}
	})

	t.Run("a failed CPU retry is joined and unpublished before the backoff", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuruntimecpufail")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		// The first batch answers on the GPU, so the second is a running failure.
		if got := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=cpu-retry-warmup-failed")
		}
		fixture.holdCPUFailure(t)
		second := waitFind(t, startFind(backend, context.Background(), []string{"mail bob@example.com"}, privacy.RequestPriority, identity))
		requireFixed(t, second.err, privacy.CodeConfigurationUnavailable)
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=cpu-retry-start-count count=%d want=2", got)
		}
		if backend.currentHelper() != nil {
			t.Fatal("case=cpu-retry-helper-retained")
		}
		if !fixture.factory.joined() {
			t.Fatal("case=cpu-retry-processes-not-joined")
		}
		// The failed CPU helper may never be adopted by a later request. After
		// the backoff expires, a fresh CPU helper answers.
		fixture.releaseCPUFailure(t)
		fixture.clock.Advance(30 * time.Second)
		if got := waitFind(t, startFind(backend, context.Background(), []string{"third Alice"}, privacy.RequestPriority, identity)); got.err != nil {
			t.Fatalf("case=cpu-retry-after-backoff-failed")
		}
		waitStarts(t, fixture.recorder, 3)
		calls := fixture.factory.snapshot()
		if len(calls) != 3 || !calls[2].cpu {
			t.Fatalf("case=cpu-retry-fresh-mode calls=%d", len(calls))
		}
		if calls[1].credential == calls[2].credential {
			t.Fatal("case=cpu-retry-reused-credential")
		}
		if !calls[2].joinedPrior {
			t.Fatal("case=cpu-retry-fresh-started-before-join")
		}
	})

	t.Run("an invalidated credential starts no CPU helper", func(t *testing.T) {
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		waitStarts(t, fixture.recorder, 1)
		// On macOS the started child may still need its executable mapped.
		// Removing it before main reaches the load wait tests launch failure,
		// not invalidation of a loading GPU helper followed by CPU reverify.
		loading := filepath.Join(fakeHelperDir.control, "loading-"+fixture.tag)
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(loading); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("case=gpu-helper-load-wait-not-reached")
			}
			time.Sleep(2 * time.Millisecond)
		}
		if err := fixture.installer.Remove(context.Background()); err != nil {
			t.Fatalf("case=fixture-artifact-remove-failed")
		}
		if !fixture.loads.latest().fire() {
			t.Fatal("case=fake-load-timer-already-fired")
		}
		result := waitFind(t, outcome)
		if result.err == nil {
			t.Fatal("case=invalid-credential-succeeded")
		}
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=invalid-credential-start-count count=%d want=1", got)
		}
	})

	t.Run("ten idle minutes unload the helper and a later request loads it again", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		if result := waitFind(t, outcome); result.err != nil {
			t.Fatalf("case=idle-first-find-failed")
		}
		waitClockDuration(t, fixture.clock, idleTimeout)
		fixture.clock.last().fire()
		waitAllJoined(t, fixture)
		waitRunning(t, backend, false)
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=idle-start-count count=%d want=1", got)
		}
		second := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		if result := waitFind(t, second); result.err != nil {
			t.Fatalf("case=idle-restart-failed")
		}
		waitStarts(t, fixture.recorder, 2)
	})
}

// TestPIIBackendManagerContract covers the parent ModelManager surface: the
// identity is a pure projection, status and installation do not depend on a
// usable configuration key, and Close/Remove refuse later work.
func TestPIIBackendManagerContract(t *testing.T) {
	t.Run("the Backend is a ModelManager", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		var manager privacy.ModelManager = backend
		if manager.ArtifactIdentity() != backend.ArtifactIdentity() {
			t.Fatal("case=manager-identity-mismatch")
		}
		if got := manager.ArtifactIdentity(); got.ModelSHA256 == "" || got.DetectorVersion == "" {
			t.Fatal("case=manager-identity-incomplete")
		}
	})

	t.Run("ArtifactIdentity and Status touch no disk and need no key", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.mu.Lock()
		fixture.keys.err = os.ErrNotExist
		fixture.keys.mu.Unlock()
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		// Remove every artifact from disk. Identity and status are in-memory
		// projections, so they must still answer without a key or a read error.
		for _, name := range []string{modelFilename()} {
			if err := os.Remove(filepath.Join(fixture.installer.cacheDir, name)); err != nil {
				t.Fatalf("case=contract-remove-model-failed")
			}
		}
		if backend.ArtifactIdentity() != identity {
			t.Fatal("case=identity-read-changed")
		}
		status := backend.Status()
		if status.ModelID == "" && status.Supported {
			t.Fatal("case=status-model-id-missing")
		}
		if status.Device != privacy.ModelDeviceUnknown && status.Device != privacy.ModelDeviceCPU {
			t.Fatalf("case=status-device-unexpected")
		}
		if got := backend.cacheKey; got == nil {
			t.Fatal("case=cache-key-callback-lost")
		}
		// A missing key never fails detection setup; the cache is simply unused.
		if _, ok := backend.cacheKeyFor(); ok {
			t.Fatal("case=unavailable-key-used")
		}
		if err := backend.Verify(context.Background()); err == nil {
			t.Fatal("case=verify-succeeded-without-model")
		}
	})

	t.Run("Verify issues and discards a credential without starting", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		if err := backend.Verify(context.Background()); err != nil {
			t.Fatalf("case=verify-failed")
		}
		if got := int(fixture.recorder.starts.Load()); got != 0 {
			t.Fatalf("case=verify-started-helper count=%d", got)
		}
	})

	t.Run("StartDownload and CancelDownload delegate to the installer", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		receipt, err := backend.StartDownload()
		if err != nil {
			t.Fatalf("case=start-download-failed")
		}
		if receipt.State != ReceiptInstalled {
			// The fixture artifacts are already installed, so a repeated start
			// reports installed and never claims a second download.
			t.Fatalf("case=start-download-state state_len=%d", len(receipt.State))
		}
		backend.CancelDownload()
		if _, err := backend.StartDownload(); err != nil {
			t.Fatalf("case=repeat-start-failed")
		}
	})

	t.Run("Remove fences the cache, ends inference and deletes the artifacts", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("x", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=remove-first-failed")
		}
		before := fixture.batchCount(t)
		if err := backend.Remove(context.Background()); err != nil {
			t.Fatalf("case=remove-failed")
		}
		if got := backend.Status().Installed; got {
			t.Fatal("case=remove-claims-installed")
		}
		waitAllJoined(t, fixture)
		if got := backend.Status().Running; got {
			t.Fatal("case=remove-claims-running")
		}
		if _, err := os.Lstat(filepath.Join(detectionDirectory(fixture.state), cacheFileName)); !os.IsNotExist(err) {
			t.Fatal("case=remove-left-cache-file")
		}
		// A later inference cannot reuse a cleared cache result, and the missing
		// artifacts fail the start rather than serving a stale position.
		_, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		if err == nil {
			t.Fatal("case=remove-then-infer-succeeded")
		}
		if got := fixture.batchCount(t); got != before {
			t.Fatalf("case=remove-then-inference count=%d", got)
		}
	})

	t.Run("Close refuses further work and joins everything once", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=close-first-failed")
		}
		if err := backend.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
		fixture.backend = nil
		waitAllJoined(t, fixture)
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err == nil {
			t.Fatal("case=closed-find-succeeded")
		}
		if err := backend.Close(context.Background()); err != nil {
			t.Fatalf("case=repeat-close-failed")
		}
		select {
		case <-backend.workerDone:
		default:
			t.Fatal("case=worker-not-joined")
		}
	})

	t.Run("ResetCache requires a context and an assembly", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		if err := backend.ResetCache(nil); err == nil {
			t.Fatal("case=nil-reset-accepted")
		}
		var unset *Backend
		if err := unset.ResetCache(context.Background()); err == nil {
			t.Fatal("case=nil-backend-reset-accepted")
		}
		if _, err := NewBackend(nil, fixture.state, BackendDeps{Installer: fixture.installer}); err == nil {
			t.Fatal("case=nil-context-backend-accepted")
		}
		if _, err := NewBackend(context.Background(), "", BackendDeps{Installer: fixture.installer}); err == nil {
			t.Fatal("case=empty-state-backend-accepted")
		}
	})
}

// TestPIIBackendLifecycle covers the shutdown and admission boundaries: a Close
// that runs while a helper is still loading must abort and join it, and a Find
// that races Close must never be enqueued behind a worker that has stopped.
func TestPIIBackendLifecycle(t *testing.T) {
	t.Run("Close aborts and joins a loading CPU helper", func(t *testing.T) {
		// The GPU helper never becomes ready, so the fixed load bound produces
		// the one CPU attempt, whose mode of the same binary never becomes ready
		// either. A CPU load has no fixed load timer, so only the Core lifecycle
		// can end it.
		fixture := newBackendFixture(t, "gpuonlyloadhangcpuhang")
		backend := fixture.open(t, false)
		identity := backend.ArtifactIdentity()
		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity)
		waitStarts(t, fixture.recorder, 1)
		if !fixture.loads.latest().fire() {
			t.Fatal("case=close-during-load-timer-fired")
		}
		waitStarts(t, fixture.recorder, 2)

		closed := make(chan error, 1)
		go func() { closed <- backend.Close(context.Background()) }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("case=close-during-load-failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=close-during-load-hung")
		}
		fixture.backend = nil
		// The waiting request is answered by the same shutdown.
		requireFixed(t, waitFind(t, outcome).err, privacy.CodeCanceled)
		// Both started processes are reaped: the join is a fact of the production
		// waiter, not of a later cleanup.
		waitAllJoined(t, fixture)
		if got := int(fixture.recorder.starts.Load()); got != 2 {
			t.Fatalf("case=close-during-load-start-count count=%d want=2", got)
		}
	})

	t.Run("Close aborts and joins a loading GPU helper", func(t *testing.T) {
		// The GPU helper never becomes ready and its fake load timer is never
		// fired: only the Core lifecycle can end this start.
		fixture := newBackendFixture(t, "gpuonlyloadhang")
		backend := fixture.open(t, false)
		outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
		waitStarts(t, fixture.recorder, 1)
		closed := make(chan error, 1)
		go func() { closed <- backend.Close(context.Background()) }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("case=close-gpu-load-failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=close-gpu-load-hung")
		}
		fixture.backend = nil
		requireFixed(t, waitFind(t, outcome).err, privacy.CodeCanceled)
		waitAllJoined(t, fixture)
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=close-gpu-load-start-count count=%d want=1", got)
		}
	})

	t.Run("Close cancels and joins a running download", func(t *testing.T) {
		// A dedicated installer over a local server whose body stalls after the
		// first bytes: the operation is genuinely running when Close begins, and
		// a completed Close must leave no running operation behind.
		target := testTarget(t)
		binary := fakeHelperBinary(t, "ok")
		entries := canonicalHelperEntries(target)
		vulkan := fixtureVulkanName(target)
		for index := range entries {
			if entries[index].Name == helperExeName(target) || (vulkan != "" && entries[index].Name == vulkan) {
				entries[index].Data = binary
			}
		}
		helperZip := buildZip(t, entries)
		model := testModelBytes()
		artifacts, srv := startFakeArtifacts(t, model, helperZip)
		artifacts.mu.Lock()
		artifacts.slowPath = "/model"
		artifacts.chunk = 1
		artifacts.chunkDelay = 5 * time.Second
		artifacts.mu.Unlock()
		state := newStateDir(t)
		// A short header bound keeps the fixture offline-fast; the stall bound
		// stays long so only Close's cancellation can end the transfer.
		installer := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{
			HeaderTimeout: 5 * time.Second,
			StallTimeout:  60 * time.Second,
		})
		backend, err := NewBackend(context.Background(), state, BackendDeps{Installer: installer})
		if err != nil {
			t.Fatalf("case=close-download-open-failed")
		}
		if _, err := backend.StartDownload(); err != nil {
			t.Fatalf("case=close-download-start-failed")
		}
		op := installer.currentOp()
		select {
		case <-op.done:
			t.Fatal("case=close-download-finished-too-early")
		case <-time.After(200 * time.Millisecond):
		}
		if !installer.Status().Downloading {
			t.Fatal("case=close-download-not-running")
		}
		started := time.Now()
		if err := backend.Close(context.Background()); err != nil {
			t.Fatalf("case=close-download-failed")
		}
		// Close waited for the operation: by the time it returned the operation's
		// own goroutine had finished and the status no longer claims a download.
		select {
		case <-op.done:
		default:
			t.Fatal("case=close-download-not-joined")
		}
		if installer.Status().Downloading {
			t.Fatal("case=close-download-still-running")
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("case=close-download-slow seconds=%d", int(elapsed/time.Second))
		}
	})

	t.Run("a Find racing Close is refused instead of waiting forever", func(t *testing.T) {
		fixture := newBackendFixture(t, "gate")
		fixture.keys.set([]byte(strings.Repeat("z", 32)))
		backend := fixture.open(t, true)
		identity := backend.ArtifactIdentity()

		// Hold the worker on a real batch so Close has work to drain.
		active := startFind(backend, context.Background(), []string{"active Alice"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 1)
		// A barrier in the key callback runs inside Find after its first closed
		// check and before enqueue: Close completes there, so the callback
		// resumes into an already-closed queue.
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		fixture.keys.setHook(func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		})
		racing := startFind(backend, context.Background(), []string{"racing Bob"}, privacy.RequestPriority, identity)
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("case=close-race-hook-missing")
		}
		closed := make(chan error, 1)
		go func() { closed <- backend.Close(context.Background()) }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("case=close-race-close-failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=close-race-close-hung")
		}
		fixture.backend = nil
		close(release)
		// The racing Find must return: a queue that nobody drains would hang it.
		outcome := waitFind(t, racing)
		requireFixed(t, outcome.err, privacy.CodeCanceled)
		// The in-flight batch is drained by the shutdown, and the held gate is
		// released only to let the fixture exit.
		fixture.releaseGate(t)
		requireFixed(t, waitFind(t, active).err, privacy.CodeCanceled)
		waitAllJoined(t, fixture)
	})
}
