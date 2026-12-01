package guard

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// patternTokens builds n tokens whose ids cycle through patternLogits' tags.
// Each token owns one byte, so decode and its offsets can be compared exactly.
func patternTokens(n int) []token {
	toks := make([]token, n)
	for i := range toks {
		toks[i] = token{id: i % 6, start: i, end: i + 1}
	}
	return toks
}

// patternLogits is a deterministic stand-in for the model's logits: ids 0..5
// map to B-email, I-email, I-email, O, B-phone, I-phone, so spans cross the
// window boundaries and the overlap rule has to merge them. Every third row's
// confidence is under Floor, so spans with and without such a token both
// occur. The output depends only on ids, never on procs or call order.
func patternLogits(ids []int, _ int) []float32 {
	tags := [...]int{tag("B-email"), tag("I-email"), tag("I-email"), tag("O"), tag("B-phone"), tag("I-phone")}
	out := make([]float32, len(ids)*len(labels))
	for row, id := range ids {
		mx := float32(5) // softmax probability about 0.88, over Floor
		if id%3 == 0 {
			mx = 2.5 // about 0.38, under Floor
		}
		out[row*len(labels)+tags[id%len(tags)]] = mx
	}
	return out
}

// goForward adapts a Go-style logits double to the window forward signature
// without changing its scheduling: nil errors, and the same procs argument.
func goForward(logits func(ids []int, procs int) []float32) func(context.Context, []int, int) ([]float32, error) {
	return func(_ context.Context, ids []int, procs int) ([]float32, error) {
		return logits(ids, procs), nil
	}
}

// Reading many inputs in one window queue must find exactly what reading each
// input alone finds, window by window: the same spans with the same scores and
// byte offsets, and every input done. Empty and one-token inputs are included.
func TestFindCallUsingMatchesSequentialReads(t *testing.T) {
	lengths := []int{0, 1, window - 1, window, window + 1, 2 * window, 3*window + 7}
	inputs := make([][]token, len(lengths))
	for i, n := range lengths {
		inputs[i] = patternTokens(n)
	}
	got, done, err := findCallUsing(context.Background(), inputs, nil, goForward(patternLogits), Cores())
	if err != nil {
		t.Fatalf("case=find-call-read code=%s", err)
	}
	if len(got) != len(inputs) || len(done) != len(inputs) {
		t.Fatalf("case=find-call-shape spans=%d done=%d inputs=%d", len(got), len(done), len(inputs))
	}
	for i, n := range lengths {
		want, err := findTokensUsing(context.Background(), patternTokens(n), goForward(patternLogits), Cores())
		if err != nil {
			t.Fatalf("case=find-call-sequential code=%s input=%d", err, i)
		}
		if !done[i] {
			t.Fatalf("case=find-call-done done=%t input=%d tokens=%d", done[i], i, n)
		}
		if !reflect.DeepEqual(got[i], want) {
			t.Fatalf("case=find-call-spans input=%d tokens=%d spans=%v want=%v", i, n, got[i], want)
		}
	}
}

func TestFindCallUsingReturnsWhileContenderHoldsLastPermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pinCores(t, 1) // inside the bubble, so Wait sees the blocked take
		toks := patternTokens(1)
		batchStarted, finishBatch, batchReturned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var done []bool
		var err error
		go func() {
			defer close(batchReturned)
			_, done, err = findCallUsing(context.Background(), [][]token{toks}, nil, goForward(func(ids []int, procs int) []float32 {
				close(batchStarted)
				<-finishBatch
				return patternLogits(ids, procs)
			}), Cores())
		}()
		<-batchStarted
		contenderStarted, finishContender, contenderReturned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(contenderReturned)
			_, _ = findTokensUsing(context.Background(), toks, goForward(func(ids []int, procs int) []float32 {
				close(contenderStarted)
				<-finishContender
				return patternLogits(ids, procs)
			}), Cores())
		}()
		synctest.Wait() // the other scan is waiting for the batch's permit
		close(finishBatch)
		<-contenderStarted
		synctest.Wait()
		select {
		case <-batchReturned:
		default:
			t.Error("completed batch still waiting for the other scan's permit")
		}
		close(finishContender)
		<-contenderReturned
		<-batchReturned
		if err != nil || !reflect.DeepEqual(done, []bool{true}) || corePool.heldCount() != 0 {
			t.Fatalf("completed batch: done=%v err=%v permits still held=%d", done, err, corePool.heldCount())
		}
	})
}

// stop is checked before each window starts, not only before each input. After
// it returns an error no further window starts, an input whose windows were all
// read keeps its spans and is done, and an input with an unread window stays
// not done. The empty input is done without needing a window or a stop check.
func TestFindCallUsingStopsBeforeEachWindowKeepsCompleted(t *testing.T) {
	pinCores(t, 1) // one window at a time, in queue order
	inputs := [][]token{
		nil,                       // no window: done before any stop check
		patternTokens(1),          // one window, read before the stop
		patternTokens(window + 1), // two windows; the stop fires before the second
		patternTokens(1),          // never reached
		nil,                       // no window: done even behind the stop
	}
	stop := errors.New("synthetic window stop")
	checks := 0
	spans, done, err := findCallUsing(context.Background(), inputs, func() error {
		checks++
		if checks == 3 {
			return stop
		}
		return nil
	}, goForward(patternLogits), Cores())
	if !errors.Is(err, stop) {
		t.Fatalf("case=find-call-stop code=%s", err)
	}
	if checks != 3 {
		t.Fatalf("case=find-call-stop-checks checks=%d want=3", checks)
	}
	want := []bool{true, true, false, false, true}
	if !reflect.DeepEqual(done, want) {
		t.Fatalf("case=find-call-stop-done done=%v want=%v", done, want)
	}
	read, err := findTokensUsing(context.Background(), patternTokens(1), goForward(patternLogits), Cores())
	if err != nil {
		t.Fatalf("case=find-call-stop-reference code=%s", err)
	}
	if !reflect.DeepEqual(spans[1], read) {
		t.Fatalf("case=find-call-stop-spans spans=%v want=%v", spans[1], read)
	}
	if spans[0] != nil || spans[2] != nil || spans[3] != nil || spans[4] != nil {
		t.Fatalf("case=find-call-stop-unread spans=%v %v %v %v", spans[0], spans[2], spans[3], spans[4])
	}
}

// A worker waiting for a core permit when another admission's stop check
// returns an error must not start its window afterwards. Admission after a
// permit is serialized, so only the window admitted before the error runs and
// no stop call follows the one that ended the call.
func TestFindCallUsingStopsBeforeStartingWindowWaitingForPermit(t *testing.T) {
	pinCores(t, 2)
	// Fill all but one permit: the first window holds the last free one and
	// the second worker blocks on the pool.
	if !corePool.tryTake() {
		t.Fatal("case=find-call-stop-permit: no permit to fill")
	}

	const inputs = 4
	toks := make([][]token, inputs)
	toks[0] = []token{{id: 1, start: 0, end: 1}}
	for i := 1; i < inputs; i++ {
		toks[i] = patternTokens(1) // one window each
	}
	stop := errors.New("synthetic permit stop")
	var stopCalls, logitsCalls atomic.Int32
	stopHit := make(chan struct{})
	spans, done, err := findCallUsing(context.Background(), toks, func() error {
		if stopCalls.Add(1) == 2 {
			close(stopHit)
			return stop
		}
		return nil
	}, goForward(func(ids []int, procs int) []float32 {
		if logitsCalls.Add(1) == 1 {
			// The running window holds the only free permit. Releasing it lets
			// the waiter reach admission, where the second stop call fails; it
			// and the workers behind it must not start a window.
			give(1)
			select {
			case <-stopHit:
			case <-time.After(5 * time.Second):
				t.Errorf("case=find-call-stop-permit: stop was not checked after the permit")
			}
		}
		return patternLogits(ids, procs)
	}), Cores())
	if !errors.Is(err, stop) {
		t.Fatalf("case=find-call-stop-permit code=%s", err)
	}
	if got := stopCalls.Load(); got != 2 {
		t.Fatalf("case=find-call-stop-permit-checks checks=%d want=2", got)
	}
	if got := logitsCalls.Load(); got != 1 {
		t.Fatalf("case=find-call-stop-permit-started windows=%d want=1", got)
	}
	if want := []bool{true, false, false, false}; !reflect.DeepEqual(done, want) {
		t.Fatalf("case=find-call-stop-permit-done done=%v want=%v", done, want)
	}
	ref, err := findTokensUsing(context.Background(), toks[0], goForward(patternLogits), Cores())
	if err != nil {
		t.Fatalf("case=find-call-stop-permit-reference code=%s", err)
	}
	if !reflect.DeepEqual(spans[0], ref) {
		t.Fatalf("case=find-call-stop-permit-spans spans=%v want=%v", spans[0], ref)
	}
	for i := 1; i < inputs; i++ {
		if spans[i] != nil {
			t.Fatalf("case=find-call-stop-permit-unread input=%d spans=%v", i, spans[i])
		}
	}
}

// A sealed call can reach the helper with the context already ended, after every
// text was encoded. Empty inputs were read when they were encoded, so they stay
// done, and no window starts.
func TestFindCallUsingKeepsEmptyInputsDoneWhenContextAlreadyEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spans, done, err := findCallUsing(ctx, [][]token{patternTokens(1), nil, nil}, nil, goForward(patternLogits), Cores())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("case=find-call-expired code=%s", err)
	}
	if want := []bool{false, true, true}; !reflect.DeepEqual(done, want) {
		t.Fatalf("case=find-call-expired-done done=%v want=%v", done, want)
	}
	for i, span := range spans {
		if span != nil {
			t.Fatalf("case=find-call-expired-spans input=%d spans=%v", i, span)
		}
	}
	_, done, err = findCallUsing(ctx, [][]token{nil, nil}, nil, goForward(patternLogits), Cores())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("case=find-call-expired-empty code=%s", err)
	}
	if want := []bool{true, true}; !reflect.DeepEqual(done, want) {
		t.Fatalf("case=find-call-expired-empty-done done=%v want=%v", done, want)
	}
}

// Windows of different inputs run side by side: with four one-window inputs and
// six cores, all four must be in flight together. Each window holds at least
// one core, and the core permits held at once never exceed Cores().
func TestFindCallUsingReadsWindowsOfDifferentInputsAtOnce(t *testing.T) {
	pinCores(t, 6)
	const inputs = 4
	toks := make([][]token, inputs)
	for i := range toks {
		toks[i] = patternTokens(1) // one window each: only the shared queue can overlap them
	}
	want := min(Cores(), inputs)
	var inFlight, maxInFlight atomic.Int32
	var held, maxHeld atomic.Int32
	var arrived atomic.Int32
	start := make(chan struct{})
	var open sync.Once
	deadline := time.After(5 * time.Second)
	_, done, err := findCallUsing(context.Background(), toks, nil, goForward(func(ids []int, procs int) []float32 {
		n := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if n <= old || maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}
		h := held.Add(int32(procs))
		for {
			old := maxHeld.Load()
			if h <= old || maxHeld.CompareAndSwap(old, h) {
				break
			}
		}
		if arrived.Add(1) == int32(want) {
			open.Do(func() { close(start) })
		}
		select {
		case <-start:
		case <-deadline:
		}
		held.Add(-int32(procs))
		inFlight.Add(-1)
		return patternLogits(ids, procs)
	}), Cores())
	if err != nil {
		t.Fatalf("case=find-call-concurrent code=%s", err)
	}
	if got := maxInFlight.Load(); got != int32(want) {
		t.Fatalf("case=find-call-concurrent-windows max=%d want=%d", got, want)
	}
	if got := maxHeld.Load(); got > int32(Cores()) || got != int32(want) {
		t.Fatalf("case=find-call-concurrent-cores max=%d want=%d cap=%d", got, want, Cores())
	}
	for i, ok := range done {
		if !ok {
			t.Fatalf("case=find-call-concurrent-done done=%t input=%d", ok, i)
		}
	}
}

// A panic in the model's logits is panicked again on the caller's goroutine,
// never left on a worker goroutine or allowed to admit another window.
func TestFindCallUsingPropagatesPanic(t *testing.T) {
	pinCores(t, 6) // only one permit is free.
	held := take(Cores() - 1)
	defer give(held)
	toks := [][]token{patternTokens(1), patternTokens(window + 1)}
	var calls atomic.Int32
	defer func() {
		if r := recover(); r != "synthetic model panic" {
			t.Fatalf("case=find-call-panic recovered=%v", r)
		}
		if got := calls.Load(); got != 1 || corePool.heldCount() != held {
			t.Fatalf("case=find-call-panic windows=%d permits still held=%d want=1,%d", got, corePool.heldCount(), held)
		}
	}()
	findCallUsing(context.Background(), toks, nil, goForward(func(ids []int, procs int) []float32 {
		if calls.Add(1) == 1 {
			panic("synthetic model panic")
		}
		return patternLogits(ids, procs)
	}), Cores())
	t.Fatal("case=find-call-panic swallowed")
}

// A context ending during an input's last window does not discard that input:
// all its windows were read, so it is decoded and done. Inputs whose windows
// were not read are left not done, and the cancellation is returned.
func TestFindCallUsingKeepsCompletedInputWhenContextEnds(t *testing.T) {
	pinCores(t, 1) // one window at a time, in queue order
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inputs := [][]token{patternTokens(window + 1), patternTokens(1), patternTokens(1)}
	var calls atomic.Int32
	spans, done, err := findCallUsing(ctx, inputs, nil, goForward(func(ids []int, procs int) []float32 {
		if calls.Add(1) == 2 { // the first input's last window
			cancel()
		}
		return patternLogits(ids, procs)
	}), Cores())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("case=find-call-context code=%s", err)
	}
	if want := []bool{true, false, false}; !reflect.DeepEqual(done, want) {
		t.Fatalf("case=find-call-context-done done=%v want=%v", done, want)
	}
	want, err := findTokensUsing(context.Background(), patternTokens(window+1), goForward(patternLogits), Cores())
	if err != nil {
		t.Fatalf("case=find-call-context-reference code=%s", err)
	}
	if !reflect.DeepEqual(spans[0], want) {
		t.Fatalf("case=find-call-context-spans spans=%v want=%v", spans[0], want)
	}
	if spans[1] != nil || spans[2] != nil {
		t.Fatalf("case=find-call-context-unread spans=%v %v", spans[1], spans[2])
	}
}
