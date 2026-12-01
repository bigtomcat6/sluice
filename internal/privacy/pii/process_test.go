package pii

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	fakeHelperModeFlag    = "-X=main.mode="
	fakeHelperControlFlag = "-X=main.controlDir="
	syntheticSecret       = "SYNTHETIC_PROVIDER_SECRET_SENTINEL"
	fakeStderrSentinel    = "SYNTHETIC_HELPER_STDERR_SENTINEL"
	// These three mirror testdata/fake_helper.go, which is a separate program and
	// cannot import this package. They name the fixture's own control files.
	descendantMarkerName = "descendants-alive"
	descendantPIDSuffix  = ".pid"
)

// fakeHelperDir holds helpers compiled once for this test binary's run.
var fakeHelperDir struct {
	once    sync.Once
	dir     string
	control string
	err     error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if fakeHelperDir.dir != "" {
		_ = os.RemoveAll(fakeHelperDir.dir)
	}
	if fakeHelperDir.control != "" {
		_ = os.RemoveAll(fakeHelperDir.control)
	}
	os.Exit(code)
}

// fakeHelperBinary compiles testdata/fake_helper.go with mode baked in by
// ldflags. The helper never takes its mode from arguments or the environment,
// so a production start path can pass only the model path. The fixture's
// descendant control directory is baked in the same way and is this test run's
// own temporary directory.
func fakeHelperBinary(t *testing.T, mode string) []byte {
	t.Helper()
	fakeHelperDir.once.Do(func() {
		fakeHelperDir.dir, fakeHelperDir.err = os.MkdirTemp("", "pii-fake-helper-*")
		if fakeHelperDir.err != nil {
			return
		}
		fakeHelperDir.control, fakeHelperDir.err = os.MkdirTemp("", "pii-fake-helper-control-*")
	})
	if fakeHelperDir.err != nil {
		t.Fatalf("case=fake-helper-temp-failed")
	}
	name := "fake-helper-" + mode
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(fakeHelperDir.dir, name)
	if _, err := os.Stat(out); err == nil {
		data, readErr := os.ReadFile(out)
		if readErr != nil {
			t.Fatalf("case=fake-helper-read-failed")
		}
		return data
	}
	goTool, lookErr := exec.LookPath("go")
	if lookErr != nil {
		goTool = filepath.Join(runtime.GOROOT(), "bin", "go")
		if runtime.GOOS == "windows" {
			goTool += ".exe"
		}
	}
	cmd := exec.Command(goTool, "build",
		"-ldflags", fakeHelperModeFlag+mode+" "+fakeHelperControlFlag+fakeHelperDir.control,
		"-o", out, "./testdata/fake_helper.go")
	cmd.Dir = "."
	if output, err := cmd.CombinedOutput(); err != nil {
		_ = output
		t.Fatalf("case=fake-helper-build-failed mode_len=%d", len(mode))
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("case=fake-helper-read-failed")
	}
	return data
}

// helperFixture installs a compiled fake helper as the pinned executable and
// returns the real installer-issued credential for it. The archive and model
// are synthetic; no network, real model or release helper is involved.
func helperFixture(t *testing.T, mode string) (*Installer, *VerifiedArtifacts) {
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
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
	startAndWait(t, inst)
	cred, err := inst.Verify(context.Background())
	if err != nil {
		t.Fatalf("case=helper-fixture-verify-failed")
	}
	return inst, cred
}

// fakeClock records requested load bounds and fires them on command.
type fakeClock struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	d       time.Duration
	ch      chan time.Time
	mu      sync.Mutex
	fired   bool
	stopped bool
}

func (c *fakeClock) after(d time.Duration) LoadTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeTimer{d: d, ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, timer)
	return timer
}

func (c *fakeClock) requests() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.timers))
	for index, timer := range c.timers {
		out[index] = timer.d
	}
	return out
}

func (c *fakeClock) latest() *fakeTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return nil
	}
	return c.timers[len(c.timers)-1]
}

func (t *fakeTimer) Chan() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() {
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
}

func (t *fakeTimer) fire() bool {
	t.mu.Lock()
	if t.stopped || t.fired {
		t.mu.Unlock()
		return false
	}
	t.fired = true
	t.mu.Unlock()
	t.ch <- time.Now()
	return true
}

// startRecorder wraps the real start so tests can observe the prepared command
// and count every process start.
type startRecorder struct {
	mu      sync.Mutex
	starts  atomic.Int32
	cmds    []*exec.Cmd
	fail    error
	started chan struct{}
}

func newStartRecorder() *startRecorder {
	return &startRecorder{started: make(chan struct{}, 8)}
}

func (r *startRecorder) start(cmd *exec.Cmd) error {
	r.starts.Add(1)
	r.mu.Lock()
	r.cmds = append(r.cmds, cmd)
	r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	select {
	case r.started <- struct{}{}:
	default:
	}
	return nil
}

func (r *startRecorder) commands() []*exec.Cmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*exec.Cmd, len(r.cmds))
	copy(out, r.cmds)
	return out
}

func (r *startRecorder) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(10 * time.Second):
		t.Fatal("case=fake-helper-never-started")
	}
}

func waitProcessExit(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cmd.ProcessState != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("case=process-not-joined")
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("case=error-missing want=%s", code)
	}
	if !hasCode(err, code) {
		t.Fatalf("case=error-code-mismatch want=%s", code)
	}
}

func classifyTexts() []string {
	return []string{"hi Alice", "mail bob@example.com", "on 2026-01-02 at example.com"}
}

// descendantControl arms the fixture's marker file and returns a function that
// waits for the next descendant this test's own helper spawned to publish its
// pid. Cleanup removes the marker, which ends exactly the fixture processes the
// test started, and then joins on their own pid files. Nothing here scans for,
// signals or inspects any process the test did not start.
func descendantControl(t *testing.T) (waitPID func() int) {
	t.Helper()
	if fakeHelperDir.control == "" {
		t.Fatalf("case=descendant-control-dir-missing")
	}
	markerPath := filepath.Join(fakeHelperDir.control, descendantMarkerName)
	if err := os.WriteFile(markerPath, nil, 0o600); err != nil {
		t.Fatalf("case=descendant-marker-create-failed")
	}
	before := descendantPIDFiles(t)
	t.Cleanup(func() {
		_ = os.Remove(markerPath)
		for name := range descendantPIDFiles(t) {
			if before[name] {
				continue
			}
			waitFileGone(t, filepath.Join(fakeHelperDir.control, name))
		}
	})
	return func() int {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			for name := range descendantPIDFiles(t) {
				if before[name] {
					continue
				}
				raw, err := os.ReadFile(filepath.Join(fakeHelperDir.control, name))
				if err != nil {
					continue
				}
				pid, convErr := strconv.Atoi(string(raw))
				if convErr == nil && pid > 0 {
					return pid
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("case=descendant-pid-missing")
		return 0
	}
}

// descendantPIDFiles lists the fixture's published pid files.
func descendantPIDFiles(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(fakeHelperDir.control)
	if err != nil {
		t.Fatalf("case=descendant-control-read-failed")
	}
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), descendantPIDSuffix) {
			continue
		}
		out[entry.Name()] = true
	}
	return out
}

// waitFileGone waits for the fixture to remove its own pid file, which it does
// immediately before exiting. It is a join on the fixture's own signal, not a
// sleep that hides a hang.
func waitFileGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("case=descendant-not-exited name_len=%d", len(filepath.Base(path)))
}

func TestPIIHelperGPUFallbackAndJoin(t *testing.T) {
	// The historical name is kept, but this test proves only Task 8's single
	// start per call, the GPU load bound, and process reclamation. GPU to CPU
	// fallback and its second credential belong to Task 9's Backend and are
	// not composed here.
	t.Run("GPU starts once, serves a batch and joins", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=gpu-start-failed")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		got, err := helper.Classify(context.Background(), classifyTexts())
		if err != nil {
			t.Fatalf("case=gpu-classify-failed")
		}
		if len(got) != 3 || len(got[0]) != 1 || len(got[1]) != 2 || len(got[2]) != 2 {
			t.Fatalf("case=gpu-span-count texts=%d spans=%d", len(got), countSpans(got))
		}
		if got[0][0].Label != "private_person" || got[1][0].Label != "private_email" {
			t.Fatalf("case=gpu-label-mismatch")
		}
		again, err := helper.Classify(context.Background(), []string{"hi Alice"})
		if err != nil || len(again) != 1 || len(again[0]) != 1 {
			t.Fatalf("case=gpu-second-batch-failed")
		}
		if !helper.GPU() || helper.LoadMS() != 7 {
			t.Fatalf("case=gpu-hello-mismatch gpu=%t ms=%d", helper.GPU(), helper.LoadMS())
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=gpu-close-failed")
		}
		waitProcessExit(t, recorder.commands()[0])
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count-after-close count=%d", got)
		}
	})

	t.Run("a refused final admission check writes nothing and keeps the helper", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=stop-start-failed")
		}
		retired := errors.New("synthetic_retired")
		got, err := helper.ClassifyContextStop(context.Background(), classifyTexts(), func() error { return retired })
		if !errors.Is(err, retired) || got != nil {
			t.Fatalf("case=stop-not-returned got=%d code=%s", len(got), findCode(err))
		}
		// A stop refusal is not a helper failure: the same process answers the
		// next batch normally and no new process was started.
		again, err := helper.Classify(context.Background(), []string{"hi Alice"})
		if err != nil || len(again) != 1 || len(again[0]) != 1 {
			t.Fatalf("case=stop-helper-lost code=%s", findCode(err))
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=stop-restart count=%d want=1", got)
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=stop-close-failed")
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("GPU load bound is 40 seconds under a fake clock", func(t *testing.T) {
		if gpuLoadTimeout != 40*time.Second {
			t.Fatalf("case=gpu-load-bound seconds=%d want=40", int(gpuLoadTimeout/time.Second))
		}
		_, cred := helperFixture(t, "loadhang")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		type startResult struct {
			helper *Helper
			err    error
		}
		done := make(chan startResult, 1)
		go func() {
			helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{
				Start: recorder.start,
				After: clock.after,
			})
			done <- startResult{helper: helper, err: err}
		}()
		recorder.waitStarted(t)
		requests := clock.requests()
		if len(requests) != 1 || requests[0] != gpuLoadTimeout {
			t.Fatalf("case=gpu-load-request count=%d", len(requests))
		}
		if !clock.latest().fire() {
			t.Fatal("case=fake-timer-already-stopped")
		}
		var result startResult
		select {
		case result = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("case=load-timeout-never-returned")
		}
		requireCode(t, result.err, CodeTimeout)
		if result.helper != nil {
			t.Fatal("case=timed-out-helper-returned")
		}
		if !isLoadTimeout(result.err) {
			t.Fatal("case=load-bound-not-marked")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("GPU load deadline is the smaller context remainder", func(t *testing.T) {
		_, cred := helperFixture(t, "loadhang")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = StartHelper(ctx, cred, false, ProcessDeps{Start: recorder.start, After: clock.after})
		}()
		recorder.waitStarted(t)
		requests := clock.requests()
		if len(requests) != 1 || requests[0] > 20*time.Second || requests[0] <= 0 {
			t.Fatalf("case=context-load-request count=%d", len(requests))
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("case=context-cancel-never-returned")
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("an exhausted operation budget is not a GPU load timeout", func(t *testing.T) {
		_, cred := helperFixture(t, "loadhang")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err := StartHelper(ctx, cred, false, ProcessDeps{Start: recorder.start, After: clock.after})
		requireCode(t, err, CodeTimeout)
		if isLoadTimeout(err) {
			t.Fatal("case=budget-exhaustion-marked-as-load-timeout")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("context cancellation during load joins the process", func(t *testing.T) {
		_, cred := helperFixture(t, "loadhang")
		ctx, cancel := context.WithCancel(context.Background())
		clock := &fakeClock{}
		recorder := newStartRecorder()
		done := make(chan error, 1)
		go func() {
			_, err := StartHelper(ctx, cred, false, ProcessDeps{Start: recorder.start, After: clock.after})
			done <- err
		}()
		recorder.waitStarted(t)
		cancel()
		select {
		case err := <-done:
			requireCode(t, err, CodeCanceled)
			if isLoadTimeout(err) {
				t.Fatal("case=context-cancel-marked-as-load-timeout")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=cancel-never-returned")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("a nil or zero credential starts nothing", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		_, err := StartHelper(context.Background(), nil, true, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeCredentialInvalid)
		_, err = StartHelper(nil, cred, true, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeInvalid)
		_, err = StartHelper(context.Background(), &VerifiedArtifacts{}, true, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeCredentialInvalid)
		if got := recorder.starts.Load(); got != 0 {
			t.Fatalf("case=start-count count=%d want=0", got)
		}
	})

	t.Run("an already canceled context starts nothing", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		recorder := newStartRecorder()
		_, err := StartHelper(ctx, cred, false, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeCanceled)
		if got := recorder.starts.Load(); got != 0 {
			t.Fatalf("case=start-count count=%d want=0", got)
		}
	})

	t.Run("CPU mode adds no GPU timer and starts once", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start, After: clock.after})
		if err != nil {
			t.Fatalf("case=cpu-start-failed")
		}
		if got := len(clock.requests()); got != 0 {
			t.Fatalf("case=cpu-timer-count count=%d want=0", got)
		}
		got, err := helper.Classify(context.Background(), []string{"hi Alice"})
		if err != nil || len(got) != 1 || len(got[0]) != 1 {
			t.Fatalf("case=cpu-classify-failed")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=cpu-close-failed")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=cpu-start-count count=%d want=1", got)
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	for _, mode := range []string{"badhello", "longhello", "emptydevice"} {
		t.Run("a failed ready handshake is one attempt and joined "+mode, func(t *testing.T) {
			_, cred := helperFixture(t, mode)
			recorder := newStartRecorder()
			_, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
			requireCode(t, err, CodeHelperFailed)
			if got := recorder.starts.Load(); got != 1 {
				t.Fatalf("case=start-count count=%d want=1", got)
			}
			waitProcessExit(t, recorder.commands()[0])
		})
	}

	t.Run("CPU load failure is one attempt and joined", func(t *testing.T) {
		_, cred := helperFixture(t, "loadfail")
		recorder := newStartRecorder()
		_, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeHelperFailed)
		if strings.Contains(err.Error(), fakeStderrSentinel) || strings.Contains(err.Error(), syntheticSecret) {
			t.Fatal("case=hello-error-leaked")
		}
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=cpu-start-count count=%d want=1", got)
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("a start error remains one attempt and leaks no process", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		recorder.fail = errors.New("synthetic start failure")
		_, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start, After: clock.after})
		requireCode(t, err, CodeHelperFailed)
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		if timer := clock.latest(); timer != nil && !timer.stopped {
			t.Fatal("case=load-timer-left-armed")
		}
	})

	t.Run("the installer lock is released once the start call returns", func(t *testing.T) {
		inst, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=gpu-start-failed")
		}
		// The helper keeps running; a fresh Verify must not block on a lock held
		// for the helper's lifetime.
		verifyDone := make(chan error, 1)
		go func() {
			_, err := inst.Verify(context.Background())
			verifyDone <- err
		}()
		select {
		case verifyErr := <-verifyDone:
			if verifyErr != nil {
				t.Fatalf("case=verify-during-helper-failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=installer-lock-held-while-running")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("a ready helper survives the load bound", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		clock := &fakeClock{}
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start, After: clock.after})
		if err != nil {
			t.Fatalf("case=gpu-start-failed")
		}
		timer := clock.latest()
		if timer == nil {
			t.Fatal("case=load-timer-missing")
		}
		if !timer.stopped {
			t.Fatal("case=load-timer-still-armed")
		}
		if timer.fire() {
			t.Fatal("case=stopped-timer-fired")
		}
		if _, err := helper.Classify(context.Background(), []string{"hi Alice"}); err != nil {
			t.Fatalf("case=ready-helper-lost")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("repeated Close joins once and stays safe", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=cpu-start-failed")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=second-close-failed")
		}
		select {
		case <-helper.waitDone:
		default:
			t.Fatal("case=wait-not-complete")
		}
		waitProcessExit(t, recorder.commands()[0])
	})

	t.Run("a credential is consumed by one start only", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=cpu-start-failed")
		}
		_, err = StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeCredentialInvalid)
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("Close kills and joins a helper that ignores stdin", func(t *testing.T) {
		_, cred := helperFixture(t, "closehang")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=closehang-start-failed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		started := time.Now()
		err = helper.Close(ctx)
		requireCode(t, err, CodeTimeout)
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("case=close-blocked seconds=%d", int(elapsed/time.Second))
		}
		waitProcessExit(t, recorder.commands()[0])
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-after-kill-failed")
		}
	})

	t.Run("stdout EOF fails the batch and Close still reclaims it", func(t *testing.T) {
		_, cred := helperFixture(t, "eof")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=eof-start-failed")
		}
		_, err = helper.Classify(context.Background(), []string{"hi Alice"})
		requireCode(t, err, CodeHelperFailed)
		waitProcessExit(t, recorder.commands()[0])
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-after-eof-failed")
		}
	})

	t.Run("a helper crash fails the batch with a fixed code", func(t *testing.T) {
		_, cred := helperFixture(t, "crash")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=crash-start-failed")
		}
		_, err = helper.Classify(context.Background(), []string{"hi Alice"})
		requireCode(t, err, CodeHelperFailed)
		if strings.Contains(err.Error(), syntheticSecret) || strings.Contains(err.Error(), fakeStderrSentinel) {
			t.Fatal("case=crash-error-leaked-stderr")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=crash-close-failed")
		}
	})

	t.Run("a canceled batch kills and joins the helper", func(t *testing.T) {
		_, cred := helperFixture(t, "slow")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=slow-start-failed")
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := helper.Classify(ctx, []string{"hi Alice"})
			done <- err
		}()
		waitInCall(t, helper)
		cancel()
		select {
		case err := <-done:
			requireCode(t, err, CodeCanceled)
		case <-time.After(10 * time.Second):
			t.Fatal("case=batch-cancel-never-returned")
		}
		waitProcessExit(t, recorder.commands()[0])
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("a second concurrent batch is refused as busy", func(t *testing.T) {
		_, cred := helperFixture(t, "slow")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=slow-start-failed")
		}
		first := make(chan error, 1)
		go func() {
			_, err := helper.Classify(context.Background(), []string{"hi Alice"})
			first <- err
		}()
		waitInCall(t, helper)
		_, err = helper.Classify(context.Background(), []string{"hi Alice"})
		requireCode(t, err, CodeBusy)
		select {
		case err := <-first:
			if err != nil {
				t.Fatalf("case=first-batch-failed")
			}
		case <-time.After(20 * time.Second):
			t.Fatal("case=first-batch-never-returned")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("process and pipe descriptors are reclaimed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("descriptor counting is only available on Unix")
		}
		inst, cred := helperFixture(t, "ok")
		cycle := func(credential *VerifiedArtifacts) {
			t.Helper()
			helper, err := StartHelper(context.Background(), credential, true, ProcessDeps{})
			if err != nil {
				t.Fatalf("case=fdc-start-failed")
			}
			if _, err := helper.Classify(context.Background(), []string{"hi Alice"}); err != nil {
				t.Fatalf("case=fdc-classify-failed")
			}
			if err := helper.Close(context.Background()); err != nil {
				t.Fatalf("case=fdc-close-failed")
			}
		}
		cycle(cred)
		before := openDescriptors(t)
		for round := 0; round < 3; round++ {
			next, err := inst.Verify(context.Background())
			if err != nil {
				t.Fatalf("case=fdc-verify-failed")
			}
			cycle(next)
		}
		after := openDescriptors(t)
		if after > before {
			t.Fatalf("case=descriptor-leak before=%d after=%d", before, after)
		}
	})

	t.Run("a failed helper stays failed for later batches", func(t *testing.T) {
		_, cred := helperFixture(t, "crash")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=crash-start-failed")
		}
		if _, err := helper.Classify(context.Background(), []string{"hi Alice"}); err == nil {
			t.Fatal("case=crash-batch-succeeded")
		}
		_, err = helper.Classify(context.Background(), []string{"hi Alice"})
		requireCode(t, err, CodeHelperFailed)
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("invalid batches never reach the helper", func(t *testing.T) {
		_, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=cpu-start-failed")
		}
		if _, err := helper.Classify(context.Background(), []string{string([]byte{0xff})}); err == nil {
			t.Fatal("case=invalid-utf8-accepted")
		}
		if _, err := helper.Classify(nil, []string{"hi"}); err == nil {
			t.Fatal("case=nil-context-accepted")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})
}

// TestPIIHelperDescendantStderrJoin proves the supervisor's join does not depend
// on stderr reaching EOF: the synthetic helper hands its inherited stderr pipe
// to a descendant that outlives it, and every abandonment path must still return
// in bounded time with the helper reaped and no reader left behind. The fixture
// is this test's own compiled helper; its descendant is controlled through the
// fixture's build-time temp directory and no other process is inspected or
// signalled.
func TestPIIHelperDescendantStderrJoin(t *testing.T) {
	// Both subtests drive the real helper binary. A platform that cannot start a
	// fixture executable at all is not the subject here, so a start failure is a
	// real failure rather than a skip.

	t.Run("a load timeout joins the helper while a descendant holds stderr", func(t *testing.T) {
		_, cred := helperFixture(t, "loaddescendant")
		waitPID := descendantControl(t)
		clock := &fakeClock{}
		recorder := newStartRecorder()
		type startResult struct {
			helper *Helper
			err    error
		}
		done := make(chan startResult, 1)
		go func() {
			helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{
				Start: recorder.start,
				After: clock.after,
			})
			done <- startResult{helper: helper, err: err}
		}()
		recorder.waitStarted(t)
		// Wait for the fixture's own descendant before firing the bound, so the
		// stderr write end really is inherited when reclamation begins.
		descendantPID := waitPID()
		if descendantPID <= 0 {
			t.Fatal("case=descendant-pid-invalid")
		}
		if !clock.latest().fire() {
			t.Fatal("case=fake-timer-already-stopped")
		}
		var result startResult
		select {
		case result = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("case=descendant-load-timeout-never-returned")
		}
		requireCode(t, result.err, CodeTimeout)
		if result.helper != nil {
			t.Fatalf("case=timed-out-helper-returned")
		}
		waitProcessExit(t, recorder.commands()[0])
		if got := recorder.starts.Load(); got != 1 {
			t.Fatalf("case=start-count count=%d want=1", got)
		}
	})

	t.Run("an abandoned batch joins the helper while a descendant holds stderr", func(t *testing.T) {
		_, cred := helperFixture(t, "closehangdescendant")
		waitPID := descendantControl(t)
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=descendant-start-failed")
		}
		descendantPID := waitPID()
		if descendantPID <= 0 {
			t.Fatal("case=descendant-pid-invalid")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		started := time.Now()
		err = helper.Close(ctx)
		requireCode(t, err, CodeTimeout)
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("case=descendant-close-blocked seconds=%d", int(elapsed/time.Second))
		}
		waitProcessExit(t, recorder.commands()[0])
		requireStderrJoined(t, helper, "descendant-close")
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=descendant-close-after-kill-failed")
		}
	})

	t.Run("a successful Close joins while a descendant holds stderr", func(t *testing.T) {
		_, cred := helperFixture(t, "readydescendant")
		waitPID := descendantControl(t)
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=ready-descendant-start-failed")
		}
		if pid := waitPID(); pid <= 0 {
			t.Fatal("case=descendant-pid-invalid")
		}
		// Wait for the state under test: the helper's own sentinel has reached the
		// bounded tail. No sleep decides this.
		waitStderrTail(t, helper)
		started := time.Now()
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=ready-descendant-close-failed")
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("case=ready-descendant-close-blocked seconds=%d", int(elapsed/time.Second))
		}
		waitProcessExit(t, recorder.commands()[0])
		if got := helper.stderr.retained(); got == 0 || got > stderrTailBytes {
			t.Fatalf("case=descendant-stderr-tail-out-of-bound length=%d", got)
		}
		requireStderrJoined(t, helper, "ready-descendant-close")
	})
}

// requireStderrJoined proves the bounded stderr reader actually finished rather
// than merely being abandoned: its done channel is closed and its parent read
// end is closed. A fixed timeout would not distinguish those.
func requireStderrJoined(t *testing.T, helper *Helper, label string) {
	t.Helper()
	select {
	case <-helper.stderrDone:
	default:
		t.Fatalf("case=%s-stderr-reader-not-joined", label)
	}
	if err := helper.stderrRead.Close(); err == nil {
		t.Fatalf("case=%s-stderr-read-end-still-open", label)
	}
}

// waitStderrTail waits until the bounded stderr reader has observed bytes. It
// polls the state the reader publishes, not a duration.
func waitStderrTail(t *testing.T, helper *Helper) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if helper.stderr.retained() > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("case=stderr-tail-never-filled")
}

// TestPIIHelperExecutableSelection covers the selected CPU/GPU executable for
// every pinned target purely as data: no helper is built or started, so it makes
// no claim about native execution. It exists so the selection rule is checked on
// linux/windows amd64 (where GPU is the Vulkan build) even when the tests run on
// macOS arm64.
func TestPIIHelperExecutableSelection(t *testing.T) {
	targets := []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64"}
	seenVulkan := 0
	for _, target := range targets {
		target := target
		t.Run(target, func(t *testing.T) {
			if _, ok := pinnedHelperSHA[target]; !ok {
				t.Fatalf("case=target-not-pinned")
			}
			layout := layoutFor(target)
			base := helperExecutableName(target)
			if layout.exe != base {
				t.Fatalf("case=base-executable-mismatch name_len=%d", len(layout.exe))
			}
			if !layout.executables[base] {
				t.Fatal("case=base-executable-not-executable")
			}
			vulkan := helperVulkanName(target)
			if layout.vulkan != vulkan {
				t.Fatalf("case=vulkan-name-mismatch name_len=%d", len(layout.vulkan))
			}
			if vulkan != "" {
				seenVulkan++
				if !layout.executables[vulkan] {
					t.Fatal("case=vulkan-executable-not-executable")
				}
			}
			proof := &artifactProof{
				target:     target,
				helperDir:  filepath.Join("cache", helperDirectoryName(target)),
				exeName:    base,
				exeSHA:     "synthetic-cpu-digest",
				vulkanName: vulkan,
				vulkanSHA:  "synthetic-gpu-digest",
				layout:     layout,
			}
			files := proof.launchFiles()
			wantCPU := filepath.Join(proof.helperDir, base)
			if files.CPUExecutable != wantCPU {
				t.Fatalf("case=cpu-executable-mismatch name_len=%d", len(filepath.Base(files.CPUExecutable)))
			}
			if files.CPUExecutableSHA != proof.exeSHA {
				t.Fatal("case=cpu-executable-digest-mismatch")
			}
			wantGPU, wantGPUSHA := wantCPU, proof.exeSHA
			if vulkan != "" {
				wantGPU = filepath.Join(proof.helperDir, vulkan)
				wantGPUSHA = proof.vulkanSHA
			}
			if files.GPUExecutable != wantGPU {
				t.Fatalf("case=gpu-executable-mismatch name_len=%d", len(filepath.Base(files.GPUExecutable)))
			}
			if files.GPUExecutableSHA != wantGPUSHA {
				t.Fatal("case=gpu-executable-digest-mismatch")
			}
			if vulkan != "" {
				if files.GPUExecutable == files.CPUExecutable {
					t.Fatal("case=gpu-equals-cpu-where-vulkan-exists")
				}
			} else if files.GPUExecutable != files.CPUExecutable {
				t.Fatal("case=gpu-differs-without-vulkan")
			}
		})
	}
	if seenVulkan != 2 {
		t.Fatalf("case=vulkan-target-count count=%d want=2", seenVulkan)
	}
}

func TestPIIHelperEnvironmentAndIdentity(t *testing.T) {
	t.Run("environment is an explicit allowlist and argv holds only the model", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", syntheticSecret)
		t.Setenv("ROUTER_DATA_TOKEN", syntheticSecret)
		t.Setenv("PRIVACY_SYNTHETIC_SECRET", syntheticSecret)
		inst, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=gpu-start-failed")
		}
		cmds := recorder.commands()
		if len(cmds) != 1 {
			t.Fatalf("case=start-count count=%d", len(cmds))
		}
		cmd := cmds[0]
		allowed := make(map[string]bool)
		for _, name := range helperEnvNames() {
			allowed[name] = true
		}
		allowed["GGML_METAL_NO_RESIDENCY"] = true
		allowed["PF_DEVICE"] = true
		for _, entry := range cmd.Env {
			name, value, ok := strings.Cut(entry, "=")
			if !ok || !allowed[name] {
				t.Fatalf("case=environment-name-not-allowed name_len=%d", len(name))
			}
			if strings.Contains(value, syntheticSecret) {
				t.Fatalf("case=environment-secret-leaked name_len=%d", len(name))
			}
		}
		if !containsEnv(cmd.Env, "GGML_METAL_NO_RESIDENCY=1") {
			t.Fatal("case=residency-not-fixed")
		}
		if containsEnvName(cmd.Env, "PF_DEVICE") {
			t.Fatal("case=gpu-device-overridden")
		}
		if len(cmd.Args) != 2 {
			t.Fatalf("case=argv-shape args=%d", len(cmd.Args))
		}
		if cmd.Args[0] != cmd.Path {
			t.Fatalf("case=argv-program-mismatch args=%d", len(cmd.Args))
		}
		if cmd.Args[1] != filepath.Join(inst.cacheDir, modelFilename()) {
			t.Fatalf("case=argv-model-mismatch name_len=%d", len(filepath.Base(cmd.Args[1])))
		}
		wantExe := filepath.Join(inst.cacheDir, helperDirectoryName(testTarget(t)), helperExeName(testTarget(t)))
		if vulkan := fixtureVulkanName(testTarget(t)); vulkan != "" {
			wantExe = filepath.Join(inst.cacheDir, helperDirectoryName(testTarget(t)), vulkan)
		}
		if cmd.Path != wantExe {
			t.Fatalf("case=gpu-executable-mismatch name_len=%d", len(filepath.Base(cmd.Path)))
		}
		if strings.Contains(strings.Join(cmd.Args, "\x00"), "Alice") ||
			strings.Contains(strings.Join(cmd.Args, "\x00"), syntheticSecret) {
			t.Fatal("case=argv-carried-text")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("CPU mode fixes PF_DEVICE=cpu", func(t *testing.T) {
		inst, cred := helperFixture(t, "ok")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=cpu-start-failed")
		}
		cmd := recorder.commands()[0]
		wantExe := filepath.Join(inst.cacheDir, helperDirectoryName(testTarget(t)), helperExeName(testTarget(t)))
		if cmd.Path != wantExe {
			t.Fatalf("case=cpu-executable-mismatch name_len=%d", len(filepath.Base(cmd.Path)))
		}
		if !containsEnv(cmd.Env, "PF_DEVICE=cpu") {
			t.Fatal("case=cpu-device-missing")
		}
		if !containsEnv(cmd.Env, "GGML_METAL_NO_RESIDENCY=1") {
			t.Fatal("case=residency-missing")
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("a replaced executable is refused before any start", func(t *testing.T) {
		inst, cred := helperFixture(t, "ok")
		target := testTarget(t)
		paths := []string{filepath.Join(inst.cacheDir, helperDirectoryName(target), helperExeName(target))}
		if vulkan := fixtureVulkanName(target); vulkan != "" {
			paths = append(paths, filepath.Join(inst.cacheDir, helperDirectoryName(target), vulkan))
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("case=executable-read-failed")
			}
			if len(data) == 0 {
				t.Fatal("case=executable-empty")
			}
			data[len(data)/2] ^= 0xff
			if err := os.WriteFile(path, data, 0o700); err != nil {
				t.Fatalf("case=executable-write-failed")
			}
		}
		recorder := newStartRecorder()
		_, err := StartHelper(context.Background(), cred, false, ProcessDeps{Start: recorder.start})
		requireCode(t, err, CodeCredentialInvalid)
		if got := recorder.starts.Load(); got != 0 {
			t.Fatalf("case=start-count count=%d want=0", got)
		}
	})

	t.Run("stderr stays bounded memory and never reaches an error", func(t *testing.T) {
		_, cred := helperFixture(t, "crash")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=crash-start-failed")
		}
		_, err = helper.Classify(context.Background(), []string{"hi Alice"})
		requireCode(t, err, CodeHelperFailed)
		if strings.Contains(err.Error(), syntheticSecret) || strings.Contains(err.Error(), fakeStderrSentinel) {
			t.Fatal("case=stderr-leaked-into-error")
		}
		if got := helper.stderr.retained(); got == 0 || got > stderrTailBytes {
			t.Fatalf("case=stderr-retained-out-of-bound length=%d", got)
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})

	t.Run("a stderr flood keeps only the 16 KiB tail", func(t *testing.T) {
		_, cred := helperFixture(t, "stderrflood")
		recorder := newStartRecorder()
		helper, err := StartHelper(context.Background(), cred, true, ProcessDeps{Start: recorder.start})
		if err != nil {
			t.Fatalf("case=flood-start-failed")
		}
		deadline := time.Now().Add(10 * time.Second)
		for helper.stderr.retained() < stderrTailBytes && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := helper.stderr.retained(); got != stderrTailBytes {
			t.Fatalf("case=stderr-tail-length length=%d want=%d", got, stderrTailBytes)
		}
		if err := helper.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed")
		}
	})
}

// waitInCall waits for the state under test, not a duration: Classify marks the
// pipe busy before it encodes the batch.
func waitInCall(t *testing.T, helper *Helper) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		helper.mu.Lock()
		busy := helper.inCall
		helper.mu.Unlock()
		if busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("case=batch-never-started")
		}
		time.Sleep(time.Millisecond)
	}
}

// openDescriptors counts this process's open descriptors. The directory read
// itself contributes one entry in every sample, so the comparison is stable.
func openDescriptors(t *testing.T) int {
	t.Helper()
	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("descriptor listing is unavailable")
	}
	return len(entries)
}

func containsEnv(env []string, want string) bool {
	for _, entry := range env {
		if entry == want {
			return true
		}
	}
	return false
}

func containsEnvName(env []string, name string) bool {
	for _, entry := range env {
		got, _, ok := strings.Cut(entry, "=")
		if ok && got == name {
			return true
		}
	}
	return false
}
