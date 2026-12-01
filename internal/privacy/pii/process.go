package pii

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/privacy"
)

// CodeHelperFailed is the fixed code for a helper that could not start, load,
// answer or be reclaimed. It never carries stderr, a path, an exit status or an
// OS error.
const CodeHelperFailed = "privacy_model_helper_failed"

const (
	// gpuLoadTimeout bounds a GPU model load (kernels, warm-up) after the
	// process start. CPU loads are not separately timed; they are bounded only
	// by the caller's context.
	gpuLoadTimeout = 40 * time.Second

	// stderrTailBytes is the fixed in-memory stderr tail. The bytes are never
	// returned, logged or attached to an error: a failure is projected onto the
	// fixed Codes above only.
	stderrTailBytes = 16 << 10

	// stderrReadBytes is the fixed buffer of the one stderr reader. The tail
	// itself is bounded separately by stderrTailBytes.
	stderrReadBytes = 4 << 10

	// stderrDrainWait is the bounded, deadline-driven drain of the stderr reader
	// during reclamation. The child has already been reaped, so every byte it
	// wrote is either in the pipe or lost; the deadline only decides how long a
	// blocked read waits for bytes a descendant may never send.
	stderrDrainWait = 200 * time.Millisecond
)

// loadTimeoutEnded is the package-private marker for a start ended by the fixed
// GPU load bound while the caller's context was still live. It projects to
// CodeTimeout, so callers that only map codes need no change; Task 9 uses the
// marker to tell "the GPU did not load" (a CPU retry is allowed) apart from
// "the whole operation ran out of time" (no retry may start).
type loadTimeoutEnded struct{ code *Error }

func (e *loadTimeoutEnded) Error() string { return e.code.Error() }

func (e *loadTimeoutEnded) Unwrap() error { return e.code }

func isLoadTimeout(err error) bool {
	var ended *loadTimeoutEnded
	return errors.As(err, &ended)
}

// LoadTimer is the one-shot load bound. It is an interface only so tests can
// drive a fake clock; production uses a real *time.Timer.
type LoadTimer interface {
	Chan() <-chan time.Time
	Stop()
}

type realLoadTimer struct{ timer *time.Timer }

func (r realLoadTimer) Chan() <-chan time.Time { return r.timer.C }
func (r realLoadTimer) Stop()                  { r.timer.Stop() }

// ProcessDeps are the narrow seams for the process start and the load clock.
// They cannot supply a path, digest or verification claim: launch material
// always comes from a consumed installer credential.
type ProcessDeps struct {
	// Start replaces (*exec.Cmd).Start. It receives the fully prepared command,
	// including its allowlisted environment and single model argument.
	Start func(*exec.Cmd) error
	// After replaces the GPU load timer. A nil value uses a real timer.
	After func(time.Duration) LoadTimer
}

func (d ProcessDeps) start(cmd *exec.Cmd) error {
	if d.Start != nil {
		return d.Start(cmd)
	}
	return cmd.Start()
}

func (d ProcessDeps) after(duration time.Duration) LoadTimer {
	if d.After != nil {
		if timer := d.After(duration); timer != nil {
			return timer
		}
	}
	// A seam that yields no timer must not silently remove the load bound.
	return realLoadTimer{timer: time.NewTimer(duration)}
}

// Helper is one running pf-serve process. It is not safe for concurrent
// batches: one Core instance runs at most one batch at a time, and a second
// concurrent call fails with the fixed busy code instead of interleaving on the
// single pipe.
type Helper struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	out      *bufio.Reader
	stderr   *stderrTail
	waitDone chan struct{}
	load     LoadTimer

	// stderrRead is the parent's read end of the stderr pipe. It is owned here
	// rather than via cmd.Stderr so a descendant that inherits the child's
	// stderr cannot keep os/exec's implicit copy goroutine (and therefore
	// cmd.Wait) blocked after the helper itself has been killed.
	stderrRead io.ReadCloser
	// stderrDone closes when the bounded stderr reader has returned.
	stderrDone chan struct{}

	// loadCappedByContext records that the load bound was the caller's remaining
	// time, not the fixed 40 seconds. Its expiry is then budget exhaustion, not
	// a GPU that failed to load, and must never authorize a retry.
	loadCappedByContext bool

	hello helperHello

	mu       sync.Mutex
	inCall   bool
	shutdown atomic.Bool
	closed   atomic.Bool
	failed   atomic.Bool

	closeStdin  sync.Once
	closeStdout sync.Once
	closeStderr sync.Once
	killOnce    sync.Once
}

// StartHelper starts exactly the requested mode once. Paths, digests and the
// selected executable come only from artifacts; this function consumes that
// credential, rechecks it under the installer operation lock, and holds the
// lock through the actual process Start call. It never retries, never fetches a
// second credential and never decides GPU to CPU fallback: that is Task 9.
func StartHelper(ctx context.Context, artifacts *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error) {
	if ctx == nil {
		return nil, codeError(CodeInvalid)
	}
	if artifacts == nil {
		return nil, codeError(CodeCredentialInvalid)
	}
	var helper *Helper
	err := artifacts.withCredential(ctx, func(files verifiedFiles) error {
		if ctx.Err() != nil {
			return processError(ctx.Err())
		}
		built, err := startHelperProcess(ctx, files, cpu, deps)
		if err != nil {
			return err
		}
		helper = built
		return nil
	})
	if err != nil {
		return nil, processError(err)
	}
	if helper == nil {
		return nil, codeError(CodeHelperFailed)
	}
	if err := helper.awaitReady(ctx); err != nil {
		return nil, err
	}
	return helper, nil
}

// startHelperProcess prepares and starts one process while the installer lock is
// held. It returns as soon as the Start call returns; the ready handshake
// happens outside the lock.
func startHelperProcess(ctx context.Context, files verifiedFiles, cpu bool, deps ProcessDeps) (*Helper, error) {
	executable := files.GPUExecutable
	executableSHA := files.GPUExecutableSHA
	if cpu {
		executable = files.CPUExecutable
		executableSHA = files.CPUExecutableSHA
	}
	if executable == "" || executableSHA == "" || files.ModelPath == "" || files.ModelSHA == "" ||
		files.HelperDir == "" || files.ArchivePath == "" || files.ArchiveSHA == "" {
		return nil, codeError(CodeCredentialInvalid)
	}
	// The credential's shape is re-checked here: the chosen executable must be a
	// direct member of the verified helper directory, and the model and archive
	// must sit beside it in the same private cache. Nothing is accepted from a
	// caller-supplied path.
	helperDir := filepath.Clean(files.HelperDir)
	cacheDir := filepath.Dir(helperDir)
	if filepath.Dir(executable) != helperDir ||
		filepath.Dir(files.ModelPath) != cacheDir ||
		filepath.Dir(files.ArchivePath) != cacheDir {
		return nil, codeError(CodeCredentialInvalid)
	}
	cmd := exec.Command(executable, files.ModelPath)
	cmd.Env = helperEnvironment(cpu)

	// Explicit pipes, not StdinPipe/StdoutPipe: Wait closes the pipes it owns,
	// which would race a reader that is still draining the child's last bytes.
	// Owning both ends here lets Wait run concurrently with reads and lets every
	// path close exactly the ends it holds.
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, codeError(CodeHelperFailed)
	}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return nil, codeError(CodeHelperFailed)
	}
	// stderr is an explicit pipe too. Handing a non-*os.File to cmd.Stderr
	// would make os/exec own an implicit copy goroutine that cmd.Wait must
	// join, so a descendant that inherited the child's stderr could keep Wait
	// blocked forever after the helper itself was killed. Owning the read end
	// here gives the join a deadline and an explicit close.
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, codeError(CodeHelperFailed)
	}
	tail := newStderrTail(stderrTailBytes)
	cmd.Stdin = stdinRead
	cmd.Stdout = stdoutWrite
	cmd.Stderr = stderrWrite
	helper := &Helper{
		cmd:        cmd,
		stdin:      stdinWrite,
		stdout:     stdoutRead,
		out:        bufio.NewReaderSize(stdoutRead, maxHelloBytes),
		stderr:     tail,
		stderrRead: stderrRead,
		stderrDone: make(chan struct{}),
		waitDone:   make(chan struct{}),
	}
	closeChildEnds := func() {
		_ = stdinRead.Close()
		_ = stdoutWrite.Close()
		_ = stderrWrite.Close()
	}

	// The GPU load bound starts immediately before the Start call, so it covers
	// precisely process start plus the ready handshake.
	var load LoadTimer
	if !cpu {
		bound, capped := loadBound(ctx)
		helper.loadCappedByContext = capped
		load = deps.after(bound)
	}
	if err := deps.start(cmd); err != nil {
		stopTimer(load)
		closeChildEnds()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		// No reader was started, so the join this channel stands for is already
		// complete.
		close(helper.stderrDone)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, processError(ctxErr)
		}
		return nil, codeError(CodeHelperFailed)
	}
	closeChildEnds()
	helper.load = load
	go helper.readStderr()
	go func() {
		_ = cmd.Wait()
		close(helper.waitDone)
	}()
	return helper, nil
}

// readStderr copies the helper's stderr into the fixed 16 KiB tail until the
// pipe reaches EOF or the parent's read end is closed during reclamation.
func (h *Helper) readStderr() {
	defer close(h.stderrDone)
	buffer := make([]byte, stderrReadBytes)
	for {
		n, err := h.stderrRead.Read(buffer)
		if n > 0 {
			_, _ = h.stderr.Write(buffer[:n])
		}
		if err != nil {
			return
		}
	}
}

// joinStderr joins the bounded stderr reader and closes the parent's read end.
// It runs only after the helper itself has been reaped: in the ordinary case
// the pipe then reaches EOF at once, so all bytes the helper wrote are already
// in the tail. A descendant that inherited the child's stderr keeps the write
// end open after the helper exits; stderrDrainWait bounds that wait and closing
// the read end unblocks the reader on Unix and Windows alike. The second wait
// is a join, not a timer: Close is what makes the blocked read return.
func (h *Helper) joinStderr() {
	if h.stderrDone == nil {
		return
	}
	timer := time.NewTimer(stderrDrainWait)
	defer timer.Stop()
	select {
	case <-h.stderrDone:
	case <-timer.C:
	}
	h.closeStderr.Do(func() {
		if h.stderrRead != nil {
			_ = h.stderrRead.Close()
		}
	})
	<-h.stderrDone
}

// writeEncoded writes one already encoded request, retrying partial writes.
func writeEncoded(dest io.Writer, encoded []byte) error {
	for written := 0; written < len(encoded); {
		n, err := dest.Write(encoded[written:])
		written += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// loadBound is the smaller of the fixed GPU bound and the caller's remaining
// deadline, measured after re-verification so hashing time stays inside the
// original context. The second result reports that the context, not the fixed
// bound, chose the duration.
func loadBound(ctx context.Context) (time.Duration, bool) {
	bound := gpuLoadTimeout
	capped := false
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < bound {
			bound = remaining
			capped = true
		}
	}
	if bound <= 0 {
		return time.Nanosecond, true
	}
	return bound, capped
}

func stopTimer(timer LoadTimer) {
	if timer != nil {
		timer.Stop()
	}
}

func timerChannel(timer LoadTimer) <-chan time.Time {
	if timer == nil {
		return nil
	}
	return timer.Chan()
}

// awaitReady waits for one valid hello line. On timeout, cancellation or a
// failed handshake it kills and joins the process before returning, and it
// disarms the load timer once ready so a later 40-second mark can never kill a
// running helper.
func (h *Helper) awaitReady(ctx context.Context) error {
	// The timer is only for loading: once this function returns, in any branch,
	// it can never fire into a running helper's lifetime.
	defer stopTimer(h.load)
	if err := ctx.Err(); err != nil {
		h.terminate()
		return processError(err)
	}
	type readyResult struct {
		hello helperHello
		err   error
	}
	ready := make(chan readyResult, 1)
	go func() {
		hello, err := readHello(h.out)
		ready <- readyResult{hello: hello, err: err}
	}()
	select {
	case result := <-ready:
		return h.acceptReady(result.hello, result.err)
	case <-timerChannel(h.load):
		// A hello that already arrived wins over a simultaneous load bound: the
		// model did load, and the timer must not turn a ready helper into a
		// timeout.
		select {
		case result := <-ready:
			return h.acceptReady(result.hello, result.err)
		default:
		}
		h.terminate()
		<-ready
		if h.loadCappedByContext {
			// The bound was the caller's remaining time, not a GPU that failed
			// to load, so nothing may be retried.
			return processError(context.DeadlineExceeded)
		}
		return &loadTimeoutEnded{code: codeError(CodeTimeout)}
	case <-ctx.Done():
		h.terminate()
		<-ready
		return processError(ctx.Err())
	}
}

func (h *Helper) acceptReady(hello helperHello, err error) error {
	if err != nil {
		h.terminate()
		return codeError(CodeHelperFailed)
	}
	h.hello = hello
	return nil
}

// messageStop marks a batch that was refused by its caller's final admission
// check before any byte was written. It is not a helper failure.
type messageStop struct{ err error }

func (e *messageStop) Error() string { return e.err.Error() }
func (e *messageStop) Unwrap() error { return e.err }

// Classify sends one bounded batch and decodes one bounded response. A helper
// that answered with the separate explicit request-local refusal frame (status 2)
// is still healthy: that refusal is returned as an input failure and the process
// is kept. Status 1 stays ambiguous (legacy helpers send it for any classify
// failure), and any protocol, pipe or context failure kills and joins the
// helper, so a broken process never survives its failed call.
func (h *Helper) Classify(ctx context.Context, texts []string) ([][]privacy.Found, error) {
	return h.ClassifyContextStop(ctx, texts, nil)
}

// ClassifyContextStop is Classify with a final admission check. stop runs in the
// writer goroutine after the batch is encoded and immediately before the first
// byte is written, so a caller can fence a large encoded message without holding
// any lock across the pipe. A stop refusal is returned unchanged and leaves the
// helper healthy; it writes nothing.
func (h *Helper) ClassifyContextStop(ctx context.Context, texts []string, stop func() error) ([][]privacy.Found, error) {
	if ctx == nil {
		return nil, codeError(CodeInvalid)
	}
	if h == nil {
		return nil, codeError(CodeCanceled)
	}
	if h.failed.Load() {
		return nil, codeError(CodeHelperFailed)
	}
	if h.shutdown.Load() || h.closed.Load() {
		return nil, codeError(CodeCanceled)
	}
	h.mu.Lock()
	if h.inCall {
		h.mu.Unlock()
		return nil, codeError(CodeBusy)
	}
	h.inCall = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.inCall = false
		h.mu.Unlock()
	}()

	if err := ctx.Err(); err != nil {
		return nil, processError(err)
	}
	encoded, err := encodeBatch(texts)
	if err != nil {
		return nil, codeError(CodeInvalid)
	}
	// The write runs on its own goroutine so a helper that stops draining stdin
	// cannot pin this call: on cancellation terminate closes the pipe, the
	// writer returns, and both goroutines are joined. The stop check is the last
	// thing before the write starts, so an encoded batch is never initiated
	// after the caller retired the work.
	writeDone := make(chan error, 1)
	go func() {
		if stop != nil {
			if err := stop(); err != nil {
				writeDone <- &messageStop{err: err}
				return
			}
		}
		writeDone <- writeEncoded(h.stdin, encoded)
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			var stopped *messageStop
			if errors.As(err, &stopped) {
				return nil, stopped.err
			}
			h.terminate()
			return nil, codeError(CodeHelperFailed)
		}
	case <-ctx.Done():
		h.terminate()
		<-writeDone
		return nil, processError(ctx.Err())
	}

	type readResult struct {
		spans [][]privacy.Found
		err   error
	}
	readDone := make(chan readResult, 1)
	go func() {
		spans, err := readClassification(h.out, texts)
		readDone <- readResult{spans: spans, err: err}
	}()
	select {
	case result := <-readDone:
		if result.err != nil {
			if errors.Is(result.err, errClassifyRefused) {
				// The frame was complete, so the helper is alive and can answer a
				// later batch. Only this input is refused.
				return nil, result.err
			}
			h.terminate()
			return nil, codeError(CodeHelperFailed)
		}
		return result.spans, nil
	case <-ctx.Done():
		h.terminate()
		<-readDone
		return nil, processError(ctx.Err())
	}
}

// Close asks the helper to exit by ending stdin, then joins it. If the caller's
// context ends first, the process is killed and still joined; the caller gets
// the fixed cancellation or timeout code rather than a false success.
func (h *Helper) Close(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	if h == nil {
		return nil
	}
	h.shutdown.Store(true)
	h.closeStdin.Do(func() {
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
	})
	select {
	case <-h.waitDone:
		h.reclaim()
		return nil
	case <-ctx.Done():
		h.terminate()
		return processError(ctx.Err())
	}
}

// terminate kills the process once and joins both the process waiter and the
// bounded stderr reader. Every path that abandons a helper calls it, so no
// process, pipe or reader goroutine is left behind even when a descendant of
// the helper still holds an inherited end.
func (h *Helper) terminate() {
	h.shutdown.Store(true)
	h.closeStdin.Do(func() {
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
	})
	h.killOnce.Do(func() {
		if h.cmd != nil && h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
	})
	// Closing the parent's read end here keeps termination bounded even if a
	// child left a descendant holding the pipe: a blocked reader returns at
	// once instead of waiting for an EOF that may never come.
	h.release()
	<-h.waitDone
	h.joinStderr()
	h.failed.Store(true)
	h.closed.Store(true)
}

// reclaim finishes a helper that already exited on its own: it joins the
// stderr reader and closes the parent's pipe ends.
func (h *Helper) reclaim() {
	h.release()
	h.joinStderr()
	h.closed.Store(true)
}

// release closes the parent's stdout read end once the process has exited, so
// a reclaimed helper holds no pipe descriptor either.
func (h *Helper) release() {
	h.closeStdout.Do(func() {
		if h.stdout != nil {
			_ = h.stdout.Close()
		}
	})
}

// dead reports that this helper can never answer again: it was terminated,
// closed or marked failed. A caller uses it to decide whether the installed
// helper must be unpublished and joined.
func (h *Helper) dead() bool {
	if h == nil {
		return true
	}
	return h.failed.Load() || h.closed.Load()
}

// PID returns the OS process ID of the started helper, or zero before a
// process exists. Callers must also use alive/ProcessID to avoid reporting a
// reaped process.
func (h *Helper) PID() int {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

// alive reports whether this exact process has not exited or failed. The
// nonblocking waitDone check keeps a stopped helper out of current telemetry.
func (h *Helper) alive() bool {
	if h == nil || h.dead() || h.waitDone == nil {
		return false
	}
	select {
	case <-h.waitDone:
		return false
	default:
		return true
	}
}

// GPU reports whether the ready helper loaded the model on a GPU, from its own
// hello line. It says nothing about work already done, and the caller still
// owns every device decision.
func (h *Helper) GPU() bool {
	if h == nil {
		return false
	}
	return h.hello.GPU
}

// LoadMS is the helper's own reported load duration from the hello line.
func (h *Helper) LoadMS() int {
	if h == nil {
		return 0
	}
	return h.hello.MS
}

// stderrTail keeps the last max bytes of a stream without an unbounded buffer.
type stderrTail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newStderrTail(max int) *stderrTail {
	return &stderrTail{max: max}
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	written := len(p)
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return written, nil
	}
	if overflow := len(t.buf) + len(p) - t.max; overflow > 0 {
		t.buf = append(t.buf[:0], t.buf[overflow:]...)
	}
	t.buf = append(t.buf, p...)
	return written, nil
}

// retained reports the held byte count. Callers inside this package may bound
// on it; the bytes themselves never leave the type.
func (t *stderrTail) retained() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.buf)
}

// processError maps any internal or context failure to a fixed safe code. A
// privacy.Error is preserved because it already carries only a fixed code.
func processError(err error) error {
	if err == nil {
		return nil
	}
	var fixed *Error
	if errors.As(err, &fixed) && fixed != nil {
		return fixed
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return codeError(CodeTimeout)
	}
	if errors.Is(err, context.Canceled) {
		return codeError(CodeCanceled)
	}
	return codeError(CodeHelperFailed)
}
