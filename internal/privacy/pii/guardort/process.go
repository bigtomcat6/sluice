package guardort

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// ErrUnavailable reports that the helper can no longer answer: it failed to
// start or load, broke the protocol, died, or exceeded its own call deadline.
// It is the only failure a caller may replace with the in-process CPU path.
var ErrUnavailable = errors.New("guardort: helper unavailable")

// ErrCapacity reports a request-level admission refusal while the single
// helper is busy: the bounded admission slots are full, or the call's absolute
// deadline expired before the in-flight call finished. The helper is healthy;
// this is not a fallback signal.
var ErrCapacity = errors.New("guardort: helper admission full")

// errInvalid is a request-level input refusal. The helper is never contacted.
var errInvalid = errors.New("guardort: invalid token window")

const (
	// admissionSlots is the whole admission bound: one call can be in flight
	// and at most one more may wait for it. A third concurrent call is refused
	// with ErrCapacity instead of queueing without a bound.
	admissionSlots = 2

	// maxThreads bounds the configurable intra-op pool. The helper fixes the
	// inter-op pool at one and uses sequential execution.
	maxThreads = 64

	// stderrTailBytes is the fixed in-memory stderr tail. Its bytes are never
	// returned, logged or attached to an error.
	stderrTailBytes = 16 << 10

	// stderrReadBytes is the fixed buffer of the one stderr reader.
	stderrReadBytes = 4 << 10

	// stderrJoinWait bounds the final drain after the helper itself has been
	// reaped. A descendant that inherited the child's stderr may keep the pipe
	// open; the wait ends and the parent's read end is closed.
	stderrJoinWait = 200 * time.Millisecond

	// helperName and dylibName are the fixed basenames this package starts and
	// loads. Packaging verifies the bytes; these checks keep a caller from
	// substituting a different executable or an injected loader path.
	helperName = "guard-ort"
	dylibName  = "libonnxruntime.dylib"
)

// readyTimeout is the fixed upper bound on process start plus model load. It is
// measured from Start entry so launch time counts. A caller's shorter context
// deadline always wins.
var readyTimeout = 30 * time.Second

// readyTimeoutFP16 is the experimental path's cold budget. The CoreML static
// graph may compile on its first run, which takes longer than the settled INT8
// model load; no other engine mode uses it. A caller's shorter context deadline
// still wins.
var readyTimeoutFP16 = 5 * time.Minute

// inferCallTimeout is the absolute deadline of one Infer call. It covers
// admission wait, write, inference and reply. A caller's shorter context
// deadline always wins.
var inferCallTimeout = 30 * time.Second

// replyReceivedHook lets package tests place cancellation between the receipt
// and acceptance of a complete reply. It is nil in production.
var replyReceivedHook func()

// closeGrace is how long Close waits after ending stdin before killing the
// helper.
var closeGrace = 5 * time.Second

// Process is one running guard-ort helper. It is safe for concurrent use: one
// call is in flight at a time, one bounded waiter may queue, and every failure,
// cancellation or Close kills, reaps and joins the process and its I/O
// goroutines before returning.
type Process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	out    *bufio.Reader

	stderr     *stderrTail
	stderrRead io.ReadCloser
	stderrDone chan struct{}
	waitDone   chan struct{}

	admission chan struct{}
	inflight  chan struct{}
	nextID    atomic.Uint64

	closing atomic.Bool
	failed  atomic.Bool
	closed  atomic.Bool

	closeOnce    sync.Once
	closeDone    chan struct{}
	closeStdin   sync.Once
	closeStdout  sync.Once
	joinStderrCh sync.Once
	killOnce     sync.Once
}

// Start starts exactly one guard-ort helper. The helper path and the runtime
// dylib must be absolute and named exactly guard-ort and libonnxruntime.dylib;
// modelDir must be absolute and is passed through unchanged. Packaging verifies
// the artifact bytes and membership separately. The child inherits no
// environment and receives only the three documented arguments.
//
// Start returns only after the helper has loaded its model and sent a valid
// hello. On timeout, cancellation, protocol error or process failure the child
// is killed, reaped and joined before the error is returned.
func Start(ctx context.Context, helperPath, dylibPath, modelDir string, threads int) (*Process, error) {
	return start(ctx, helperPath, dylibPath, modelDir, threads, false)
}

// StartFP16 starts the same helper in the experimental static-512 FP16 CoreML
// mode. It passes the one extra boolean argument; an older helper rejects it as
// an unknown argument, which is a helper failure, never a silent FP16 success.
// Its cold ready budget is longer because CoreML may compile the graph.
func StartFP16(ctx context.Context, helperPath, dylibPath, modelDir string, threads int) (*Process, error) {
	return start(ctx, helperPath, dylibPath, modelDir, threads, true)
}

func start(ctx context.Context, helperPath, dylibPath, modelDir string, threads int, fp16CoreML bool) (*Process, error) {
	if ctx == nil {
		return nil, fmt.Errorf("guardort: nil context")
	}
	bound := readyTimeout
	if fp16CoreML {
		bound = readyTimeoutFP16
	}
	// The bound is absolute from entry: process launch and every check below
	// count against it, not just the hello read.
	readyDeadline := time.Now().Add(bound)
	readyCtx, cancel := context.WithDeadline(ctx, readyDeadline)
	defer cancel()
	if err := cutoffError(ctx, readyDeadline, ErrUnavailable); err != nil {
		return nil, err
	}
	if !fixedAbsolutePath(helperPath, helperExecutableName()) {
		return nil, fmt.Errorf("guardort: invalid helper path")
	}
	if !fixedAbsolutePath(dylibPath, dylibName) {
		return nil, fmt.Errorf("guardort: invalid runtime path")
	}
	if modelDir == "" || !filepath.IsAbs(modelDir) {
		return nil, fmt.Errorf("guardort: invalid model directory")
	}
	if threads < 1 || threads > maxThreads {
		return nil, fmt.Errorf("guardort: invalid thread count")
	}

	args := []string{
		"--dylib", dylibPath,
		"--model-dir", modelDir,
		"--threads", strconv.Itoa(threads),
	}
	if fp16CoreML {
		args = append(args, "--fp16-coreml")
	}
	cmd := exec.Command(helperPath, args...)
	// Never inherit the Core's environment: provider credentials, proxy
	// variables and loader injection (DYLD_*, ORT_DYLIB_PATH) must not reach the
	// child. The runtime path is passed explicitly and the executable is
	// absolute.
	cmd.Env = []string{}

	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return nil, ErrUnavailable
	}
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, ErrUnavailable
	}

	p := &Process{
		cmd:        cmd,
		stdin:      stdinWrite,
		stdout:     stdoutRead,
		out:        bufio.NewReaderSize(stdoutRead, 4<<10),
		stderr:     newStderrTail(stderrTailBytes),
		stderrRead: stderrRead,
		stderrDone: make(chan struct{}),
		waitDone:   make(chan struct{}),
		admission:  make(chan struct{}, admissionSlots),
		inflight:   make(chan struct{}, 1),
		closeDone:  make(chan struct{}),
	}
	cmd.Stdin = stdinRead
	cmd.Stdout = stdoutWrite
	cmd.Stderr = stderrWrite

	closeChildEnds := func() {
		_ = stdinRead.Close()
		_ = stdoutWrite.Close()
		_ = stderrWrite.Close()
	}
	if err := cmd.Start(); err != nil {
		closeChildEnds()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		close(p.stderrDone)
		return nil, cmp.Or(cutoffError(ctx, readyDeadline, ErrUnavailable), ErrUnavailable)
	}
	closeChildEnds()

	go p.readStderr()
	go func() {
		_ = p.cmd.Wait()
		// The child is reaped. Close every parent-owned pipe end and join the
		// stderr reader before waitDone is visible: an idle or unexpected exit
		// must not leak descriptors or report completion before cleanup.
		p.failed.Store(true)
		p.finish()
		close(p.waitDone)
	}()

	helloDone := make(chan error, 1)
	go func() {
		helloDone <- p.readHello()
	}()
	select {
	case helloErr := <-helloDone:
		err := cutoffError(ctx, readyDeadline, ErrUnavailable)
		if helloErr == nil && err == nil {
			return p, nil
		}
		p.terminate()
		return nil, cmp.Or(err, cutoffError(ctx, readyDeadline, ErrUnavailable), ErrUnavailable)
	case <-readyCtx.Done():
		// The bound fired first. Even a hello that is ready in the same select
		// is late: terminate, join the reader and report failure, never
		// success.
		err := cutoffError(ctx, readyDeadline, ErrUnavailable)
		p.terminate()
		<-helloDone
		return nil, err
	}
}

// fixedAbsolutePath reports an absolute path whose final element is exactly
// name.
func fixedAbsolutePath(path, name string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Base(path) == name
}

// helperExecutableName is the fixed basename on this platform. The published
// helper is a macOS executable; the Windows spelling only keeps this package's
// own tests buildable there.
func helperExecutableName() string {
	if runtime.GOOS == "windows" {
		return helperName + ".exe"
	}
	return helperName
}

// readHello reads and validates the one hello frame. It is called on its own
// goroutine so the ready bound is enforced without a blocking read.
func (p *Process) readHello() error {
	f, err := readHelloFrame(p.out)
	if err != nil {
		return errProtocol
	}
	return decodeHello(f.payload)
}

// Infer runs exactly one independent window of at most 510 content token ids
// plus its two special ids, and returns the model's row-major logits
// [1, len(ids), 21]. The ids already include the special tokens; this package
// adds nothing and interprets nothing.
//
// A request-level input error or ErrCapacity is returned without touching the
// helper. ErrUnavailable means a helper failure; if the caller's own context
// ended first, its context error is returned instead. A reply is accepted only
// if neither the caller's context nor the absolute call deadline ended before
// acceptance; a call that races either bound terminates, reaps and joins the
// helper and reports failure, never success.
func (p *Process) Infer(ctx context.Context, ids []int) ([]float32, error) {
	if p == nil || p.cmd == nil {
		return nil, ErrUnavailable
	}
	if ctx == nil {
		return nil, fmt.Errorf("guardort: nil context")
	}
	callDeadline := time.Now().Add(inferCallTimeout)
	if err := cutoffError(ctx, callDeadline, ErrCapacity); err != nil {
		return nil, err
	}
	if err := validateIDs(ids); err != nil {
		return nil, err
	}
	if p.closing.Load() || p.failed.Load() || p.closed.Load() {
		return nil, ErrUnavailable
	}

	select {
	case p.admission <- struct{}{}:
		defer func() { <-p.admission }()
	default:
		return nil, cmp.Or(cutoffError(ctx, callDeadline, ErrCapacity), ErrCapacity)
	}

	callCtx, cancel := context.WithDeadline(ctx, callDeadline)
	defer cancel()

	select {
	case p.inflight <- struct{}{}:
		defer func() { <-p.inflight }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-callCtx.Done():
		return nil, cutoffError(ctx, callDeadline, ErrCapacity)
	case <-p.waitDone:
		return nil, cmp.Or(cutoffError(ctx, callDeadline, ErrUnavailable), ErrUnavailable)
	}
	if err := cutoffError(ctx, callDeadline, ErrCapacity); err != nil {
		return nil, err
	}
	if p.closing.Load() || p.failed.Load() || p.closed.Load() {
		return nil, ErrUnavailable
	}

	requestID := p.nextID.Add(1)
	if requestID == 0 {
		// The hello frame owns id zero; skip it on wrap.
		requestID = p.nextID.Add(1)
	}
	encoded, err := encodeRequest(requestID, ids)
	if err != nil {
		return nil, errInvalid
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- writeFull(p.stdin, encoded)
	}()
	select {
	case writeErr := <-writeDone:
		// Do not read a reply for a call that expired during the write.
		err := cutoffError(ctx, callDeadline, ErrUnavailable)
		if writeErr != nil || err != nil {
			p.terminate()
			return nil, cmp.Or(err, cutoffError(ctx, callDeadline, ErrUnavailable), ErrUnavailable)
		}
	case <-ctx.Done():
		p.terminate()
		<-writeDone
		return nil, ctx.Err()
	case <-callCtx.Done():
		err := cutoffError(ctx, callDeadline, ErrUnavailable)
		p.terminate()
		<-writeDone
		return nil, err
	}

	type reply struct {
		logits []float32
		err    error
	}
	readDone := make(chan reply, 1)
	go func() {
		f, err := readReplyFrame(p.out, requestID, len(ids))
		if err != nil {
			readDone <- reply{err: err}
			return
		}
		switch f.kind {
		case kindLogits:
			logits, err := decodeLogits(f.payload, 1, len(ids))
			readDone <- reply{logits: logits, err: err}
		case kindError:
			readDone <- reply{err: decodeError(f.payload)}
		default:
			readDone <- reply{err: errProtocol}
		}
	}()

	select {
	case result := <-readDone:
		if replyReceivedHook != nil {
			replyReceivedHook()
		}
		// Both the reply and a bound can be ready in the same select. Check
		// before accepting: a request whose context ended or whose absolute
		// deadline expired must terminate, reap and join, never return logits
		// or a refusal.
		if err := cutoffError(ctx, callDeadline, ErrUnavailable); err != nil {
			p.terminate()
			return nil, err
		}
		if result.err != nil {
			if errors.Is(result.err, errRequestRefused) {
				// A complete refusal frame says this request is unreadable; the
				// helper is alive and can answer the next one.
				return nil, result.err
			}
			p.terminate()
			return nil, cmp.Or(cutoffError(ctx, callDeadline, ErrUnavailable), ErrUnavailable)
		}
		return result.logits, nil
	case <-ctx.Done():
		p.terminate()
		<-readDone
		return nil, ctx.Err()
	case <-callCtx.Done():
		err := cutoffError(ctx, callDeadline, ErrUnavailable)
		p.terminate()
		<-readDone
		return nil, err
	case <-p.waitDone:
		err := cutoffError(ctx, callDeadline, ErrUnavailable)
		p.terminate()
		<-readDone
		return nil, cmp.Or(err, cutoffError(ctx, callDeadline, ErrUnavailable), ErrUnavailable)
	}
}

// cutoffError honors a reported caller error. Otherwise, compare absolute
// deadlines: a timer can publish Done and Err after its cutoff has passed.
func cutoffError(ctx context.Context, helperDeadline time.Time, helperErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	callerDeadline, hasDeadline := ctx.Deadline()
	now := time.Now()
	if hasDeadline && !callerDeadline.After(helperDeadline) && !now.Before(callerDeadline) {
		return context.DeadlineExceeded
	}
	if !now.Before(helperDeadline) {
		return helperErr
	}
	return nil
}

// validateIDs bounds one window before any frame or slice is built: at most
// 510 content ids plus the two special ids, every id inside the pinned
// vocabulary.
func validateIDs(ids []int) error {
	if len(ids) == 0 || len(ids) > MaxWindowTokens {
		return errInvalid
	}
	for _, token := range ids {
		if token < 0 || token >= VocabSize {
			return errInvalid
		}
	}
	return nil
}

// Close ends the helper's stdin, waits up to closeGrace for it to exit, then
// kills and reaps it. It never exposes the child's output or exit status and is
// idempotent and safe to call while an Infer is in flight.
func (p *Process) Close() {
	if p == nil || p.cmd == nil {
		return
	}
	p.closeOnce.Do(func() {
		defer close(p.closeDone)
		p.closing.Store(true)
		p.closeStdin.Do(func() {
			_ = p.stdin.Close()
		})
		timer := time.NewTimer(closeGrace)
		defer timer.Stop()
		select {
		case <-p.waitDone:
			p.finish()
		case <-timer.C:
			p.terminate()
		}
	})
	<-p.closeDone
}

// terminate kills the helper once, closes the parent's pipe ends so a blocked
// read or write returns, and joins the process waiter and the bounded stderr
// reader. Every abandoned process path calls it.
func (p *Process) terminate() {
	p.failed.Store(true)
	p.closeStdin.Do(func() {
		_ = p.stdin.Close()
	})
	p.killOnce.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	})
	p.closeStdout.Do(func() {
		_ = p.stdout.Close()
	})
	<-p.waitDone
	p.finish()
}

// finish closes the parent-owned pipe ends and joins the stderr reader. It is
// called only after the process itself has been reaped and is idempotent: the
// waiter, Close and terminate may call it concurrently, and the first call
// performs the close and join, bounded by stderrJoinWait.
func (p *Process) finish() {
	p.closeStdin.Do(func() {
		_ = p.stdin.Close()
	})
	p.closeStdout.Do(func() {
		_ = p.stdout.Close()
	})
	p.joinStderrCh.Do(func() {
		timer := time.NewTimer(stderrJoinWait)
		defer timer.Stop()
		select {
		case <-p.stderrDone:
		case <-timer.C:
		}
		_ = p.stderrRead.Close()
		<-p.stderrDone
	})
	p.closed.Store(true)
}

// readStderr copies the helper's stderr into the fixed tail until EOF or until
// Close/terminate closes the parent's read end.
func (p *Process) readStderr() {
	defer close(p.stderrDone)
	buffer := make([]byte, stderrReadBytes)
	for {
		n, err := p.stderrRead.Read(buffer)
		if n > 0 {
			_, _ = p.stderr.Write(buffer[:n])
		}
		if err != nil {
			return
		}
	}
}

// stderrTail keeps the last max bytes of a stream in a bounded ring. Its bytes
// never leave the package: they are not logged, returned or attached to an
// error.
type stderrTail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newStderrTail(max int) *stderrTail { return &stderrTail{max: max} }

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

// retained reports the held byte count for package tests. The bytes themselves
// are never returned.
func (t *stderrTail) retained() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.buf)
}
