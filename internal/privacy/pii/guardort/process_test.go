package guardort

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeHelperDir holds one compiled fake helper for this package's test run.
// The fixture reads its mode from a file in controlDir, so a single build
// serves every case.
var fakeHelperDir struct {
	once       sync.Once
	root       string
	controlDir string
	err        error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if fakeHelperDir.root != "" {
		_ = os.RemoveAll(fakeHelperDir.root)
	}
	os.Exit(code)
}

func buildFakeHelper(t *testing.T) string {
	t.Helper()
	fakeHelperDir.once.Do(func() {
		fakeHelperDir.root, fakeHelperDir.err = os.MkdirTemp("", "guardort-fake-*")
		if fakeHelperDir.err != nil {
			return
		}
		fakeHelperDir.controlDir, fakeHelperDir.err = os.MkdirTemp(fakeHelperDir.root, "control-*")
		if fakeHelperDir.err != nil {
			return
		}
		goTool, lookErr := exec.LookPath("go")
		if lookErr != nil {
			goTool = filepath.Join(runtime.GOROOT(), "bin", "go")
			if runtime.GOOS == "windows" {
				goTool += ".exe"
			}
		}
		name := helperName
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		out := filepath.Join(fakeHelperDir.root, name)
		cmd := exec.Command(goTool, "build",
			"-ldflags", "-X main.mode=ok -X main.controlDir="+fakeHelperDir.controlDir,
			"-o", out, "./testdata/fake_helper.go")
		cmd.Dir = "."
		if output, err := cmd.CombinedOutput(); err != nil {
			_ = output
			fakeHelperDir.err = errors.New("fake helper build failed")
		}
	})
	if fakeHelperDir.err != nil {
		t.Fatalf("case=fake-helper-build-failed")
	}
	return filepath.Join(fakeHelperDir.root, helperName+platformExe())
}

func platformExe() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// helperFixture writes the requested mode and returns the fixed absolute
// helper, dylib and model paths. The helper itself never opens either file.
func helperFixture(t *testing.T, mode string) (helper, dylib, modelDir string) {
	t.Helper()
	helper = buildFakeHelper(t)
	if err := os.WriteFile(filepath.Join(fakeHelperDir.controlDir, "mode"), []byte(mode), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(fakeHelperDir.controlDir, "blocked"))
	dylib = filepath.Join(fakeHelperDir.root, dylibName)
	if err := os.WriteFile(dylib, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	modelDir = filepath.Join(fakeHelperDir.root, "model")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"model_int8.onnx", "model_int8.onnx_data"} {
		if err := os.WriteFile(filepath.Join(modelDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return helper, dylib, modelDir
}

func startFake(t *testing.T, mode string) *Process {
	t.Helper()
	helper, dylib, modelDir := helperFixture(t, mode)
	p, err := Start(context.Background(), helper, dylib, modelDir, 2)
	if err != nil {
		t.Fatalf("start %s: %v", mode, err)
	}
	t.Cleanup(p.Close)
	return p
}

func startFakeErr(t *testing.T, mode string, ctx context.Context) (*Process, error) {
	t.Helper()
	helper, dylib, modelDir := helperFixture(t, mode)
	return Start(ctx, helper, dylib, modelDir, 2)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestStartChecksArgumentsEnvironmentAndStderr(t *testing.T) {
	p := startFake(t, "check")
	ids := []int{0, 5, 6, 7, 2}
	logits, err := p.Infer(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(logits) != len(ids)*LabelCount {
		t.Fatalf("logits=%d", len(logits))
	}
	waitFor(t, "stderr sentinel", func() bool { return p.stderr.retained() > 0 })
	if p.stderr.retained() > stderrTailBytes {
		t.Fatalf("stderr retained=%d", p.stderr.retained())
	}
}

func TestInferReturnsFiniteLogits(t *testing.T) {
	p := startFake(t, "ok")
	ids := []int{0, 11, 12, 2}
	logits, err := p.Infer(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(logits) != len(ids)*LabelCount {
		t.Fatalf("len=%d", len(logits))
	}
	for index, value := range logits {
		want := float32(index%13-6) * 0.125
		if value != want {
			t.Fatalf("logits[%d]=%v want %v", index, value, want)
		}
	}
}

func TestInferRejectsInvalidWindow(t *testing.T) {
	p := startFake(t, "ok")
	cases := [][]int{
		nil,
		make([]int, MaxWindowTokens+1),
		{-1},
		{VocabSize},
	}
	for _, ids := range cases {
		_, err := p.Infer(context.Background(), ids)
		if err == nil || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrCapacity) {
			t.Fatalf("ids=%d err=%v", len(ids), err)
		}
	}
	if _, err := p.Infer(context.Background(), []int{0, 3, 2}); err != nil {
		t.Fatalf("helper not healthy after invalid input: %v", err)
	}
}

// The experimental flag is sent only by StartFP16. A helper expecting it must
// reject the settled Start path, and a helper expecting the settled argument set
// must reject the extra flag: that is how an older helper fails safely instead
// of looking like FP16 success.
func TestStartFP16PassesOnlyTheExperimentalFlag(t *testing.T) {
	helper, dylib, modelDir := helperFixture(t, "fp16-check")
	p, err := StartFP16(context.Background(), helper, dylib, modelDir, 2)
	if err != nil {
		t.Fatalf("fp16 start rejected: %v", err)
	}
	p.Close()

	helper, dylib, modelDir = helperFixture(t, "check")
	if _, err := StartFP16(context.Background(), helper, dylib, modelDir, 2); err == nil {
		t.Fatal("fp16 start accepted the settled argument set")
	}
	helper, dylib, modelDir = helperFixture(t, "fp16-check")
	if _, err := Start(context.Background(), helper, dylib, modelDir, 2); err == nil {
		t.Fatal("settled start accepted the experimental argument set")
	}
}

// The CoreML cold budget applies only to StartFP16; the settled INT8 ready
// bound and every caller deadline remain unchanged.
func TestStartFP16UsesExperimentalColdBudgetOnly(t *testing.T) {
	previous := readyTimeout
	previousFP16 := readyTimeoutFP16
	readyTimeout = 100 * time.Millisecond
	readyTimeoutFP16 = 2 * time.Second
	t.Cleanup(func() {
		readyTimeout = previous
		readyTimeoutFP16 = previousFP16
	})
	helper, dylib, modelDir := helperFixture(t, "late-hello")
	p, err := StartFP16(context.Background(), helper, dylib, modelDir, 2)
	if p != nil {
		p.Close()
	}
	if err != nil {
		t.Fatalf("fp16 cold budget rejected a late hello: %v", err)
	}
	if _, err := Start(context.Background(), helper, dylib, modelDir, 2); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("settled start did not keep its ready bound: %v", err)
	}
}

func TestStartRejectsFixedNamesAndThreads(t *testing.T) {
	helper, dylib, modelDir := helperFixture(t, "ok")
	otherHelper := filepath.Join(filepath.Dir(helper), "other")
	otherDylib := filepath.Join(filepath.Dir(dylib), "other.dylib")
	cases := []struct {
		name    string
		helper  string
		dylib   string
		model   string
		threads int
	}{
		{"helper-name", otherHelper, dylib, modelDir, 1},
		{"dylib-name", helper, otherDylib, modelDir, 1},
		{"relative-helper", "guard-ort", dylib, modelDir, 1},
		{"relative-model", helper, dylib, "model", 1},
		{"threads-zero", helper, dylib, modelDir, 0},
		{"threads-high", helper, dylib, modelDir, maxThreads + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Start(context.Background(), tc.helper, tc.dylib, tc.model, tc.threads); err == nil {
				t.Fatalf("accepted")
			}
		})
	}
	if _, err := Start(nil, helper, dylib, modelDir, 1); err == nil {
		t.Fatalf("accepted nil context")
	}
}

func TestStartHonorsCallerContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	p, err := startFakeErr(t, "hang", ctx)
	if p != nil {
		p.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("elapsed=%v", elapsed)
	}
}

func TestBadHelloFailsStart(t *testing.T) {
	modes := []string{
		"bad-hello-version", "bad-hello-kind", "bad-hello-id", "bad-hello-label",
		"bad-hello-count", "bad-hello-empty", "bad-hello-over", "bad-hello-short",
		"bad-hello-trailing", "exit",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			started := time.Now()
			p, err := startFakeErr(t, mode, context.Background())
			if p != nil {
				p.Close()
			}
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("elapsed=%v", elapsed)
			}
		})
	}
}

func TestBadReplyFailsInferAndHelper(t *testing.T) {
	modes := []string{"bad-id", "bad-kind", "bad-shape", "bad-count", "bad-float", "bad-short", "stdout-noise", "exit-infer"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			p := startFake(t, mode)
			if _, err := p.Infer(context.Background(), []int{0, 4, 2}); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if _, err := p.Infer(context.Background(), []int{0, 4, 2}); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("second err=%v", err)
			}
			if !p.closed.Load() {
				t.Fatalf("process not marked closed")
			}
		})
	}
}

func TestRequestRefusalKeepsHelper(t *testing.T) {
	p := startFake(t, "refuse")
	_, err := p.Infer(context.Background(), []int{0, 4, 2})
	if err == nil || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrCapacity) {
		t.Fatalf("err=%v", err)
	}
	logits, err := p.Infer(context.Background(), []int{0, 4, 2})
	if err != nil {
		t.Fatalf("healthy helper: %v", err)
	}
	if len(logits) != 3*LabelCount {
		t.Fatalf("len=%d", len(logits))
	}
}

func TestCallerContextWinsOverChildTimeout(t *testing.T) {
	p := startFake(t, "slow")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := p.Infer(ctx, []int{0, 4, 2})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if !p.closed.Load() {
		t.Fatalf("process not reaped")
	}
}

func TestChildDeadlineIsUnavailable(t *testing.T) {
	previous := inferCallTimeout
	inferCallTimeout = 150 * time.Millisecond
	t.Cleanup(func() { inferCallTimeout = previous })
	p := startFake(t, "slow")
	_, err := p.Infer(context.Background(), []int{0, 4, 2})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err=%v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("child timeout exposed as caller context: %v", err)
	}
	if !p.closed.Load() {
		t.Fatalf("process not reaped")
	}
}

func TestAdmissionIsBounded(t *testing.T) {
	p := startFake(t, "block")
	first := make(chan error, 1)
	go func() {
		_, err := p.Infer(context.Background(), []int{0, 4, 2})
		first <- err
	}()
	waitFor(t, "blocked marker", func() bool {
		_, err := os.Stat(filepath.Join(fakeHelperDir.controlDir, "blocked"))
		return err == nil
	})
	second := make(chan error, 1)
	go func() {
		_, err := p.Infer(context.Background(), []int{0, 5, 2})
		second <- err
	}()
	waitFor(t, "both admission slots", func() bool { return len(p.admission) == admissionSlots })
	if _, err := p.Infer(context.Background(), []int{0, 6, 2}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("third err=%v", err)
	}
	// The blocked helper sleeps only after receiving the first request; cancel
	// it and join every caller.
	p.terminate()
	select {
	case err := <-first:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("first err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("first call did not return")
	}
	select {
	case err := <-second:
		if err != nil && !errors.Is(err, ErrUnavailable) {
			t.Fatalf("second err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("second call did not return")
	}
}

func TestCloseGracefulAndIdempotent(t *testing.T) {
	p := startFake(t, "ok")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.Close()
		}()
	}
	wg.Wait()
	if p.cmd.ProcessState == nil {
		t.Fatalf("process not reaped")
	}
	if !p.cmd.ProcessState.Success() {
		t.Fatalf("exit=%v", p.cmd.ProcessState)
	}
	if _, err := p.Infer(context.Background(), []int{0, 4, 2}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("infer after close err=%v", err)
	}
}

func TestCloseKillsHungHelper(t *testing.T) {
	previous := closeGrace
	closeGrace = 100 * time.Millisecond
	t.Cleanup(func() { closeGrace = previous })
	p := startFake(t, "close-hang")
	started := time.Now()
	p.Close()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("elapsed=%v", elapsed)
	}
	if p.cmd.ProcessState == nil || p.cmd.ProcessState.Success() {
		t.Fatalf("state=%v", p.cmd.ProcessState)
	}
	if !p.closed.Load() {
		t.Fatalf("process not closed")
	}
}

func TestCloseDuringInfer(t *testing.T) {
	previous := closeGrace
	closeGrace = 100 * time.Millisecond
	t.Cleanup(func() { closeGrace = previous })
	p := startFake(t, "slow")
	done := make(chan error, 1)
	go func() {
		_, err := p.Infer(context.Background(), []int{0, 4, 2})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	p.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("infer err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("infer did not return after close")
	}
}

func TestLeakedPipeDoesNotBlockCancellation(t *testing.T) {
	p := startFake(t, "leak-pipe")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := p.Infer(ctx, []int{0, 4, 2})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("elapsed=%v", elapsed)
	}
	if !p.closed.Load() {
		t.Fatalf("process not reaped")
	}
}

func TestStderrFloodIsBounded(t *testing.T) {
	p := startFake(t, "stderr-flood")
	if _, err := p.Infer(context.Background(), []int{0, 4, 2}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "stderr ring full", func() bool { return p.stderr.retained() == stderrTailBytes })
}

func TestConcurrentInferSerializes(t *testing.T) {
	p := startFake(t, "ok")
	var wg sync.WaitGroup
	results := make([][]float32, 2)
	errs := make([]error, 2)
	for index := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			ids := []int{0, 3 + index, 8 + index, 2}
			results[index], errs[index] = p.Infer(context.Background(), ids)
		}(index)
	}
	wg.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("infer %d: %v", index, err)
		}
		if len(results[index]) != 4*LabelCount {
			t.Fatalf("infer %d len=%d", index, len(results[index]))
		}
	}
}

func TestStderrNeverReachesErrorMessage(t *testing.T) {
	p := startFake(t, "bad-id")
	_, err := p.Infer(context.Background(), []int{0, 4, 2})
	if err == nil {
		t.Fatal("accepted bad id reply")
	}
	if strings.Contains(err.Error(), "SYNTHETIC") || strings.Contains(err.Error(), filepath.Base(helperName)) {
		t.Fatalf("error leaked helper text: %v", err)
	}
}

// TestIdleExitClosesOwnedPipes covers a helper that exits without Close or a
// request. Every parent-owned pipe end must already be closed and the stderr
// reader joined when waitDone becomes visible.
func TestIdleExitClosesOwnedPipes(t *testing.T) {
	p := startFake(t, "idle-exit")
	select {
	case <-p.waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("helper did not exit")
	}
	select {
	case <-p.stderrDone:
	default:
		t.Fatal("waitDone visible before the stderr join")
	}
	if !p.closed.Load() {
		t.Fatal("process not marked closed")
	}
	if err := p.stdin.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stdin not closed at exit: %v", err)
	}
	if _, err := p.stdout.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stdout not closed at exit: %v", err)
	}
	if _, err := p.stderrRead.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stderr not closed at exit: %v", err)
	}
	if _, err := p.Infer(context.Background(), []int{0, 4, 2}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("infer after idle exit err=%v", err)
	}
	p.Close()
}

// TestStartEnforcesAbsoluteReadyDeadline covers a helper that sends hello only
// after the ready bound. Start must terminate, reap and join it and report an
// unavailable helper, never a late success.
func TestStartEnforcesAbsoluteReadyDeadline(t *testing.T) {
	previous := readyTimeout
	readyTimeout = 150 * time.Millisecond
	t.Cleanup(func() { readyTimeout = previous })
	for _, mode := range []string{"hang", "late-hello"} {
		t.Run(mode, func(t *testing.T) {
			started := time.Now()
			p, err := startFakeErr(t, mode, context.Background())
			if p != nil {
				p.Close()
			}
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Fatalf("internal bound exposed as caller context: %v", err)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("elapsed=%v", elapsed)
			}
		})
	}
}

// pendingDeadline models the interval after a deadline has elapsed but before
// the context timer has published it through Done and Err.
type pendingDeadline struct {
	context.Context
	at time.Time
}

func (c pendingDeadline) Deadline() (time.Time, bool) { return c.at, true }

func TestStartRejectsHelloAfterUnreportedCallerDeadline(t *testing.T) {
	helper, dylib, modelDir := helperFixture(t, "late-hello")
	ctx := pendingDeadline{context.Background(), time.Now().Add(100 * time.Millisecond)}
	p, err := Start(ctx, helper, dylib, modelDir, 2)
	if p != nil {
		p.Close()
	}
	if p != nil || err != context.DeadlineExceeded {
		t.Fatalf("accepted hello=%t, err=%v; want caller deadline", p != nil, err)
	}
}

// replyReader is an in-memory reply stream whose Close completes the fake
// waiter, as terminate closing the real pipes does.
type replyReader struct {
	data     []byte
	offset   int
	closeOne sync.Once
	waitDone chan struct{}
}

func (r *replyReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

func (r *replyReader) Close() error {
	r.closeOne.Do(func() { close(r.waitDone) })
	return os.ErrClosed
}

type discardWriteCloser struct{}

func (discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriteCloser) Close() error                { return nil }

// replyOnlyProcess builds the in-memory half of a Process whose next reply is
// already available to the frame reader. Closing the reply reader completes the
// fake waiter, as the real terminate closes the pipes before reaping.
func replyOnlyProcess(reply []byte) *Process {
	waitDone := make(chan struct{})
	stdout := &replyReader{data: reply, waitDone: waitDone}
	stderrDone := make(chan struct{})
	close(stderrDone)
	return &Process{
		cmd:        &exec.Cmd{},
		stdin:      discardWriteCloser{},
		stdout:     stdout,
		out:        bufio.NewReader(stdout),
		stderr:     newStderrTail(stderrTailBytes),
		stderrRead: io.NopCloser(strings.NewReader("")),
		stderrDone: stderrDone,
		waitDone:   waitDone,
		admission:  make(chan struct{}, admissionSlots),
		inflight:   make(chan struct{}, 1),
		closeDone:  make(chan struct{}),
	}
}

func logitsReply(id uint64, seq int) []byte {
	payload := make([]byte, 8+4*seq*LabelCount)
	binary.LittleEndian.PutUint16(payload[0:2], 1)
	binary.LittleEndian.PutUint16(payload[2:4], uint16(seq))
	binary.LittleEndian.PutUint32(payload[4:8], uint32(seq*LabelCount))
	return frame{version: ProtocolVersion, kind: kindLogits, id: id, payload: payload}.encode()
}

func refusalReply(id uint64) []byte {
	return frame{version: ProtocolVersion, kind: kindError, id: id, payload: []byte{refusalBadRequest, 0}}.encode()
}

// TestCanceledCallNeverAcceptsReadyReply places cancellation exactly between a
// complete reply being received and the accept decision, so the reply and the
// canceled context are both ready at that instant. Neither logits nor a refusal
// may be returned: the call must terminate, reap and join the helper and report
// the cancellation.
func TestCanceledCallNeverAcceptsReadyReply(t *testing.T) {
	replies := map[string][]byte{
		"logits":  logitsReply(1, 3),
		"refusal": refusalReply(1),
	}
	for name, reply := range replies {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			replyReceivedHook = cancel
			t.Cleanup(func() { replyReceivedHook = nil })
			p := replyOnlyProcess(reply)
			_, err := p.Infer(ctx, []int{0, 4, 2})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v", err)
			}
			if !p.closed.Load() {
				t.Fatalf("process not closed")
			}
		})
	}
}

func TestInferUsesFirstCutoffWithUnreportedCallerDeadline(t *testing.T) {
	previous := inferCallTimeout
	inferCallTimeout = 2 * time.Second
	t.Cleanup(func() { inferCallTimeout = previous })
	for _, tc := range []struct {
		name        string
		callerAfter time.Duration
		want        error
	}{
		{"caller-first", time.Second, context.DeadlineExceeded},
		{"same-time", 2 * time.Second, context.DeadlineExceeded},
		{"helper-first", 3 * time.Second, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := pendingDeadline{context.Background(), time.Now().Add(tc.callerAfter)}
				// Accept only after both cutoffs have elapsed, so choosing
				// the caller just because its deadline is past is also wrong.
				replyReceivedHook = func() { time.Sleep(4 * time.Second) }
				defer func() { replyReceivedHook = nil }()
				p := replyOnlyProcess(logitsReply(1, 3))
				logits, err := p.Infer(ctx, []int{0, 4, 2})
				if logits != nil || err != tc.want {
					t.Fatalf("accepted reply=%t, err=%v; want %v", logits != nil, err, tc.want)
				}
				if !p.closed.Load() {
					t.Fatal("process not closed")
				}
			})
		})
	}
}
