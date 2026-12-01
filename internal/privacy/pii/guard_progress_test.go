package pii

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

const guardProgressEmail = "keep-progress@example.com"

// guardProgressSpans answers the synthetic marker on whichever piece carries it.
func guardProgressSpans(text string) ([]guard.Span, error) {
	if at := strings.Index(text, guardProgressEmail); at >= 0 {
		return []guard.Span{{Start: at, End: at + len(guardProgressEmail), Label: "email", Score: 0.95}}, nil
	}
	return nil, nil
}

// guardProgressLongText cuts into four planned pieces, with its only marker at
// the very end, so a request that stops early can never complete it.
func guardProgressLongText() string {
	return strings.Repeat("l", 3*guardPieceBytes-len(guardProgressEmail)) + guardProgressEmail
}

// A long text whose pieces are all distinct: three 8 KiB regions of different
// bytes plus the marker, so each planned piece is a different string. The plain
// guardProgressLongText is mostly one repeated byte, which makes several pieces
// byte-identical and unable to tell which piece a call actually read.
func guardProgressMarkedLongText() string {
	var builder strings.Builder
	for region := 0; region < 3; region++ {
		builder.WriteString(strings.Repeat(string(rune('a'+region)), guardPieceBytes))
	}
	builder.WriteString(guardProgressEmail)
	return builder.String()
}

func TestGuardRequesterEndedPrecedence(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	alive := context.Background()
	for _, c := range []struct {
		name        string
		requestCtx  context.Context
		workErr     error
		ownDeadline bool
		classify    error
		want        bool
	}{
		{"request canceled", requestCtx, nil, false, context.Canceled, true},
		{"prepare deadline", requestCtx, nil, true, context.DeadlineExceeded, true},
		{"owner deadline before Err", alive, context.DeadlineExceeded, true, context.DeadlineExceeded, true},
		{"owner deadline before Err on success", alive, context.DeadlineExceeded, true, nil, true},
		{"internal drain", alive, context.DeadlineExceeded, false, context.DeadlineExceeded, false},
		{"internal drain wins despite requester cancellation", requestCtx, context.DeadlineExceeded, false, context.DeadlineExceeded, false},
		{"request alive", alive, nil, false, context.Canceled, false},
		{"request alive no error", alive, nil, false, nil, false},
		{"work canceled", alive, context.Canceled, true, context.Canceled, false},
		{"detector failure", requestCtx, nil, false, codeError(CodeVerificationFailed), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := guardRequesterEnded(c.requestCtx, c.workErr, c.ownDeadline, c.classify); got != c.want {
				t.Fatalf("case=guard-request-ended got=%t want=%t", got, c.want)
			}
		})
	}
}

func TestGuardBackendKeepsCompletedTextsAfterRequestCancel(t *testing.T) {
	fill := func(prefix string) string {
		text := prefix + " " + guardProgressEmail
		return text + strings.Repeat("x", 5000-len(text))
	}
	first := fill("keep-first")
	second := fill("keep-second")
	long := guardProgressLongText()
	texts := []string{first, second, long}

	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-progress-baseline code=%s", findCode(err))
	}
	if len(want) != 3 || len(want[0]) != 1 || len(want[1]) != 1 || len(want[2]) != 1 {
		t.Fatalf("case=guard-progress-baseline-shape matches=%d", len(want))
	}

	kit := newCachedGuardBackendFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		// The second call is complete when its inference returns; the cancel
		// itself is observed before the next call starts.
		if kit.detector.callCount() == 2 {
			cancel()
		}
		return guardProgressSpans(text)
	}
	if _, err := kit.find(t, ctx, texts); findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-progress-cancel code=%s", findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	if calls := kit.detector.callCount(); calls != 2 {
		t.Fatalf("case=guard-progress-calls calls=%d want=2", calls)
	}

	// Both texts completed by the interrupted attempt are served from the
	// cache alone.
	before := kit.detector.callCount()
	gotShort, err := kit.find(t, context.Background(), []string{first, second})
	if err != nil {
		t.Fatalf("case=guard-progress-short-cached code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != before {
		t.Fatalf("case=guard-progress-short-miss calls=%d before=%d", calls, before)
	}
	if !reflect.DeepEqual(gotShort, want[:2]) {
		t.Fatalf("case=guard-progress-short-mismatch matches=%d want=%d", len(gotShort), len(want[:2]))
	}

	// The retry reads only the unfinished long text, from its first piece.
	before = kit.detector.callCount()
	got, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-progress-retry code=%s", findCode(err))
	}
	fresh := kit.detector.seenTexts()[before:]
	if len(fresh) != 4 {
		t.Fatalf("case=guard-progress-retry-inputs inputs=%d want=4", len(fresh))
	}
	for _, text := range fresh {
		if text == first || text == second {
			t.Fatal("case=guard-progress-retry-reread-completed")
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-progress-retry-mismatch matches=%d want=%d", len(got), len(want))
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-progress-failures failures=%d", guardFailures(kit.backend))
	}
}

// Each retry resumes after the text the previous attempt fully read, without
// re-reading a completed text, and the last retry's answer is byte-for-byte the
// uninterrupted answer.
func TestGuardBackendRetriesResumeUntilSuccess(t *testing.T) {
	fill := func(prefix string) string {
		text := prefix + " " + guardProgressEmail
		return text + strings.Repeat("x", 5000-len(text))
	}
	texts := []string{fill("retry-a"), fill("retry-b"), fill("retry-c")}
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-progress-retry-baseline code=%s", findCode(err))
	}

	kit := newCachedGuardBackendFixture(t)
	var attemptCalls atomic.Int32
	var cancelArmed atomic.Bool
	cancelArmed.Store(true)
	var cancelMu sync.Mutex
	var cancel context.CancelFunc
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if cancelArmed.Load() && attemptCalls.Add(1) == 1 {
			cancelMu.Lock()
			stop := cancel
			cancelMu.Unlock()
			stop()
		}
		return guardProgressSpans(text)
	}
	for attempt := 0; attempt < 2; attempt++ {
		attemptCalls.Store(0)
		ctx, stop := context.WithCancel(context.Background())
		cancelMu.Lock()
		cancel = stop
		cancelMu.Unlock()
		if _, err := kit.find(t, ctx, texts); findCode(err) != privacy.CodeCanceled {
			t.Fatalf("case=guard-progress-retry-cancel attempt=%d code=%s", attempt, findCode(err))
		}
		waitGuardIdle(t, kit.backend)
		stop()
	}
	cancelArmed.Store(false)
	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-progress-retry-final code=%s", findCode(err))
	}
	fresh := kit.detector.seenTexts()[before:]
	if len(fresh) != 1 || fresh[0] != texts[2] {
		t.Fatalf("case=guard-progress-retry-final-inputs inputs=%d", len(fresh))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-progress-retry-final-mismatch matches=%d want=%d", len(got), len(want))
	}
}

// guardProgressDeadlineContext reports a prepare-timeout DeadlineExceeded once
// the test releases it, without a wall-clock wait. Its Deadline is a real
// instant so the work bound can be recognized as the requester's own.
type guardProgressDeadlineContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	once     sync.Once
}

func newGuardProgressDeadlineContext() *guardProgressDeadlineContext {
	return &guardProgressDeadlineContext{Context: context.Background(), deadline: time.Now().Add(time.Hour), done: make(chan struct{})}
}

func (c *guardProgressDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *guardProgressDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *guardProgressDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// guardProgressOwnerDeadline is a requester whose own deadline instant is
// already here while its timer has not observed it yet: Deadline reports the
// instant, Err is still nil. The work timer winning first is exactly the race.
type guardProgressOwnerDeadline struct {
	context.Context
	deadline time.Time
}

func (c guardProgressOwnerDeadline) Deadline() (time.Time, bool) { return c.deadline, true }
func (c guardProgressOwnerDeadline) Done() <-chan struct{}       { return nil }
func (c guardProgressOwnerDeadline) Err() error                  { return nil }

func (c *guardProgressDeadlineContext) expire() {
	c.once.Do(func() { close(c.done) })
}

func TestGuardBackendKeepsCompletedTextsAfterPrepareDeadline(t *testing.T) {
	short := "keep-deadline " + guardProgressEmail
	long := guardProgressLongText()
	kit := newCachedGuardBackendFixture(t)
	ctx := newGuardProgressDeadlineContext()
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if kit.detector.callCount() == 2 {
			ctx.expire()
		}
		return guardProgressSpans(text)
	}
	if _, err := kit.find(t, ctx, []string{short, long}); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=guard-progress-timeout code=%s", findCode(err))
	}
	waitGuardIdle(t, kit.backend)

	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{short})
	if err != nil {
		t.Fatalf("case=guard-progress-timeout-short code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != before {
		t.Fatalf("case=guard-progress-timeout-miss calls=%d before=%d", calls, before)
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0].Label != "private_email" {
		t.Fatalf("case=guard-progress-timeout-shape matches=%d", len(got))
	}
}

func TestGuardBackendDoesNotKeepProgressOnDetectorFailure(t *testing.T) {
	good := "keep-good " + guardProgressEmail
	bad := "bad" + strings.Repeat("x", 2*guardPieceBytes)
	for _, c := range []struct {
		name    string
		want    string
		advance bool
		spans   func(text string) ([]guard.Span, error)
	}{
		{
			name:    "validation",
			want:    privacy.CodeConfigurationUnavailable,
			advance: true,
			spans: func(text string) ([]guard.Span, error) {
				if strings.Contains(text, "bad") {
					return []guard.Span{{Start: 0, End: 1, Label: "mystery", Score: 0.99}}, nil
				}
				return guardProgressSpans(text)
			},
		},
		{
			name: "text too large",
			want: privacy.CodePayloadTooLarge,
			spans: func(text string) ([]guard.Span, error) {
				if strings.Contains(text, "bad") {
					return nil, guard.ErrTextTooLarge
				}
				return guardProgressSpans(text)
			},
		},
		{
			name:    "panic",
			want:    privacy.CodeConfigurationUnavailable,
			advance: true,
			spans: func(text string) ([]guard.Span, error) {
				if strings.Contains(text, "bad") {
					panic("synthetic progress failure")
				}
				return guardProgressSpans(text)
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			kit := newCachedGuardBackendFixture(t)
			kit.detector.spans = c.spans
			if matches, err := kit.find(t, context.Background(), []string{good, bad}); matches != nil || findCode(err) != c.want {
				t.Fatalf("case=guard-progress-failure matches=%d code=%s want=%s", len(matches), findCode(err), c.want)
			}
			waitGuardIdle(t, kit.backend)
			if c.advance {
				kit.backend.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
			}
			before := kit.detector.callCount()
			got, err := kit.find(t, context.Background(), []string{good})
			if err != nil {
				t.Fatalf("case=guard-progress-failure-retry code=%s", findCode(err))
			}
			if calls := kit.detector.callCount(); calls == before {
				t.Fatal("case=guard-progress-failure-cached")
			}
			if len(got) != 1 || len(got[0]) != 1 || got[0][0].Label != "private_email" {
				t.Fatalf("case=guard-progress-failure-shape matches=%d", len(got))
			}
		})
	}
}

func TestGuardBackendCloseDuringScanKeepsNoProgress(t *testing.T) {
	good := "keep-close " + guardProgressEmail
	long := guardProgressLongText()
	kit := newCachedGuardBackendFixture(t)
	key, keyOK := kit.backend.cacheKeyFor()
	generation := kit.backend.cache.generationNow()
	gate := make(chan struct{})
	defer close(gate)
	closed := make(chan error, 1)
	var once sync.Once
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		once.Do(func() {
			kit.detector.mu.Lock()
			kit.detector.gate = gate
			kit.detector.mu.Unlock()
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				closed <- kit.backend.Close(ctx)
			}()
		})
		return guardProgressSpans(text)
	}
	if _, err := kit.find(t, context.Background(), []string{good, long}); findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-progress-close code=%s", findCode(err))
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("case=guard-progress-close-error code=%s", errorCode(err))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-progress-close-stuck")
	}
	if !keyOK {
		t.Fatal("case=guard-progress-close-no-key")
	}
	if _, ok := kit.backend.cache.get(key, good, generation); ok {
		t.Fatal("case=guard-progress-close-cached")
	}
}

func TestGuardBackendResetDuringScanDiscardsProgress(t *testing.T) {
	good := "keep-reset " + guardProgressEmail
	long := guardProgressLongText()
	kit := newCachedGuardBackendFixture(t)
	gate := make(chan struct{})
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.HasPrefix(text, "keep-reset ") {
			kit.detector.mu.Lock()
			kit.detector.gate = gate
			kit.detector.mu.Unlock()
		}
		return guardProgressSpans(text)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	outcome := make(chan error, 1)
	go func() {
		_, err := kit.find(t, ctx, []string{good, long})
		outcome <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for kit.detector.callCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("case=guard-progress-reset calls=%d", kit.detector.callCount())
		}
		time.Sleep(time.Millisecond)
	}
	if err := kit.backend.ResetCache(context.Background()); err != nil {
		t.Fatalf("case=guard-progress-reset-error code=%s", errorCode(err))
	}
	cancel()
	close(gate)
	select {
	case err := <-outcome:
		if got := findCode(err); got != privacy.CodeCanceled {
			t.Fatalf("case=guard-progress-reset-find code=%s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-progress-reset-stuck")
	}
	waitGuardIdle(t, kit.backend)
	before := kit.detector.callCount()
	if _, err := kit.find(t, context.Background(), []string{good}); err != nil {
		t.Fatalf("case=guard-progress-reset-retry code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls == before {
		t.Fatal("case=guard-progress-reset-old-generation-cached")
	}
}

// A cancellation can land between the inputs of one detector call: the inputs
// already read in that call are exact completed results, including a no-span
// and an empty one, while the inputs after the stop check and the whole text
// that never started stay unread. The retry must not read any completed input
// again, in the caller's own order.
func TestGuardBackendKeepsCompletedInputsAfterCancelInsideBatch(t *testing.T) {
	plain := "inside-batch plain text"
	marker := "inside-batch " + guardProgressEmail
	skipped := "inside-batch skipped " + guardProgressEmail
	texts := []string{plain, "", marker, skipped}
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-batch-baseline code=%s", findCode(err))
	}

	kit := newCachedGuardBackendFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if text == marker {
			// All four texts share one planned detector call. The inputs before
			// this one are fully read; the cancel is observed by the stop check
			// before the next input starts.
			once.Do(cancel)
		}
		return guardProgressSpans(text)
	}
	if matches, err := kit.find(t, ctx, texts); matches != nil || findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-batch-cancel matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	if batches := kit.detector.seenBatches(); !reflect.DeepEqual(batches, []int{4}) {
		t.Fatalf("case=guard-batch-cancel-boundary batches=%d want=1", len(batches))
	}

	// The three inputs completed inside the interrupted call, including the
	// empty and the no-span one, are served from the cache alone.
	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{plain, "", marker})
	if err != nil {
		t.Fatalf("case=guard-batch-cancel-cached code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != before {
		t.Fatalf("case=guard-batch-cancel-reread calls=%d before=%d", calls, before)
	}
	// A cache hit returns an empty slice where a fresh read returns nil; the
	// spans themselves are what must agree.
	if len(got) != 3 || len(got[0]) != 0 || len(got[1]) != 0 || !reflect.DeepEqual(got[2], want[2]) {
		t.Fatalf("case=guard-batch-cancel-mismatch matches=%d", len(got))
	}

	// The skipped input is the only one a full retry reads, and the final
	// answer is the baseline answer.
	all, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-batch-cancel-retry code=%s", findCode(err))
	}
	fresh := kit.detector.seenTexts()[before:]
	if len(fresh) != 1 || fresh[0] != skipped {
		t.Fatalf("case=guard-batch-cancel-order inputs=%d", len(fresh))
	}
	for i := range want {
		if !(len(all[i]) == 0 && len(want[i]) == 0 || reflect.DeepEqual(all[i], want[i])) {
			t.Fatalf("case=guard-batch-cancel-retry-mismatch text=%d spans=%d want=%d", i, len(all[i]), len(want[i]))
		}
	}
}

// A requester deadline and the work bound can be the same instant, and the
// work timer can be observed first while the requester still reports no error.
// The chosen bound is the requester's own deadline, so its expiry keeps the
// texts that were completed inside the interrupted call; an internal drain
// expiry never does.
func TestGuardWorkContextFlagsRequesterDeadline(t *testing.T) {
	backend := &GuardBackend{}
	own := time.Now()
	for _, c := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"no requester deadline", context.Background(), false},
		{"requester deadline first", guardProgressOwnerDeadline{Context: context.Background(), deadline: own}, true},
		{"requester deadline last", guardProgressOwnerDeadline{Context: context.Background(), deadline: own.Add(drainGrace + time.Second)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			work, ownDeadline, closeWork := backend.workContext(c.ctx, context.Background())
			defer closeWork()
			if ownDeadline != c.want {
				t.Fatalf("case=guard-work-context-own got=%t want=%t", ownDeadline, c.want)
			}
			if _, ok := work.Deadline(); !ok {
				t.Fatalf("case=guard-work-context-deadline missing")
			}
		})
	}
}

func TestGuardWorkErrorUsesElapsedDetectorDeadline(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name        string
		deadline    time.Time
		classifyErr error
		want        error
	}{
		{"timer delivery pending", now, context.DeadlineExceeded, context.DeadlineExceeded},
		{"work bound still ahead", now.Add(time.Hour), context.DeadlineExceeded, nil},
		{"completed scan", now, nil, nil},
		{"detector failure", now, codeError(CodeVerificationFailed), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := guardProgressOwnerDeadline{context.Background(), tc.deadline}
			if err := guardWorkError(work, tc.classifyErr); !errors.Is(err, tc.want) {
				t.Fatalf("case=guard-work-error deadline=%t want_deadline=%t", errors.Is(err, context.DeadlineExceeded), tc.want != nil)
			}
		})
	}
}

// The work bound expiring ahead of the requester's observed error must keep the
// input completed inside that call, including a no-span one, but not the
// input whose inference was still in flight.
func TestGuardBackendKeepsCompletedInputsWhenWorkDeadlineBeatsRequester(t *testing.T) {
	plain := "work-deadline plain text"
	unfinished := "work-deadline unfinished " + guardProgressEmail
	texts := []string{plain, unfinished}
	kit := newCachedGuardBackendFixture(t)
	var waitOnce sync.Once
	kit.detector.wait = func(work context.Context, text string) error {
		var err error
		if text == unfinished {
			waitOnce.Do(func() {
				<-work.Done()
				err = work.Err()
			})
		}
		return err
	}
	kit.detector.spans = guardProgressSpans
	ctx := guardProgressOwnerDeadline{Context: context.Background(), deadline: time.Now().Add(100 * time.Millisecond)}
	if matches, err := kit.find(t, ctx, texts); matches != nil || findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=guard-work-deadline matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-work-deadline-failures failures=%d", guardFailures(kit.backend))
	}
	if status := kit.backend.Status(); !status.Running || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-work-deadline-status running=%t failures=%d until=%d", status.Running, status.FailureCount, status.BackoffUntilMS)
	}

	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{plain})
	if err != nil {
		t.Fatalf("case=guard-work-deadline-cached code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != before {
		t.Fatalf("case=guard-work-deadline-reread calls=%d before=%d", calls, before)
	}
	if len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("case=guard-work-deadline-shape matches=%d", len(got))
	}

	// The unfinished input is the only one the retry reads.
	all, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-work-deadline-retry code=%s", findCode(err))
	}
	fresh := kit.detector.seenTexts()[before:]
	if len(fresh) != 1 || fresh[0] != unfinished {
		t.Fatalf("case=guard-work-deadline-order inputs=%d", len(fresh))
	}
	if len(all[1]) != 1 || all[1][0].Label != "private_email" {
		t.Fatalf("case=guard-work-deadline-retry-shape matches=%d", len(all[1]))
	}
}

// A successful classify that races the requester's deadline still keeps the
// fully validated result, but returns the timeout to the caller.
func TestGuardBackendKeepsFinalSuccessWhenWorkDeadlineBeatsRequester(t *testing.T) {
	text := "final-success " + guardProgressEmail
	kit := newCachedGuardBackendFixture(t)
	var waitOnce sync.Once
	kit.detector.wait = func(work context.Context, _ string) error {
		waitOnce.Do(func() { <-work.Done() })
		return nil
	}
	kit.detector.spans = guardProgressSpans
	ctx := guardProgressOwnerDeadline{Context: context.Background(), deadline: time.Now().Add(100 * time.Millisecond)}
	if matches, err := kit.find(t, ctx, []string{text}); matches != nil || findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=guard-work-success matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)

	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{text})
	if err != nil {
		t.Fatalf("case=guard-work-success-cached code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != before {
		t.Fatalf("case=guard-work-success-reread calls=%d before=%d", calls, before)
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0].Label != "private_email" {
		t.Fatalf("case=guard-work-success-shape matches=%d", len(got))
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-work-success-failures failures=%d", guardFailures(kit.backend))
	}
}

// Use the real job and cache with a preloaded detector, without filesystem or
// network waits that would prevent the test clock from advancing.
func newGuardHandoffTestBackend(detector guardDetector) *GuardBackend {
	ctx, cancel := context.WithCancel(context.Background())
	queue := newJobQueue()
	backend := &GuardBackend{
		ctx: ctx, cancel: cancel, now: time.Now,
		installer: &guardInstaller{}, queue: queue, workerDone: make(chan struct{}),
		model: &guardModel{detector: detector}, cache: newDetectionCache("", nil),
		cacheKey: func() ([]byte, error) { return []byte("synthetic-guard-cache-key"), nil },
	}
	backend.claims = newClaimSet(queue.signal)
	return backend
}

type guardHandoffErrContext struct {
	context.Context
	err func() error
}

func (c guardHandoffErrContext) Err() error { return c.err() }

func TestGuardBackendCloseBeforeProgressPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		good := "close-before-publish " + guardProgressEmail
		b := newGuardHandoffTestBackend(&fakeGuardDetector{spans: func(text string) ([]guard.Span, error) {
			cancel()
			return guardProgressSpans(text)
		}})
		key, _ := b.cacheKeyFor()
		generation := b.cache.generationNow()
		atEligibility, resume := make(chan struct{}), make(chan struct{})
		canceledReads := 0
		request := guardHandoffErrContext{ctx, func() error {
			err := ctx.Err()
			if err != nil {
				canceledReads++
				if canceledReads == 2 { // After the detector's stop check, in guardRequesterEnded.
					close(atEligibility)
					<-resume
				}
			}
			return err
		}}
		job := newFindJob(request, []string{good, "unread"}, privacy.RequestPriority, b.identity, 0, 0, time.Now())
		job.admit(generation)
		go b.cache.loop()
		go func() {
			defer close(b.workerDone)
			b.runJob(b.ctx, job)
		}()
		<-atEligibility
		closed := make(chan error, 1)
		go func() { closed <- b.Close(context.Background()) }()
		<-b.ctx.Done() // Close has marked the lifecycle closed before flushing.
		close(resume)
		if err := <-closed; err != nil {
			t.Fatalf("case=guard-interrupted-close code=%s", findCode(err))
		}
		if _, ok := b.cache.get(key, good, generation); ok {
			t.Fatal("interrupted progress was published after Close began")
		}
	})
}

// A fully successful scan is published through the same lifecycle fence as
// interrupted progress. A Close that takes the lifecycle lock first must leave
// the cache empty even though every text was read and validated.
func TestGuardBackendCloseBeforeSuccessPublication(t *testing.T) {
	text := "close-before-success " + guardProgressEmail
	b := newGuardHandoffTestBackend(&fakeGuardDetector{spans: guardProgressSpans})
	defer b.cancel()
	key, keyOK := b.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-success-close-no-key")
	}
	generation := b.cache.generationNow()
	job := newFindJob(context.Background(), []string{text}, privacy.RequestPriority, b.identity, 0, 0, time.Now())
	job.admit(generation)

	atSuccess, resume := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	active := guardHandoffErrContext{context.Background(), func() error {
		// The success path's first active-context check runs after classify
		// succeeded and before cache publication.
		if reads.Add(1) == 1 {
			close(atSuccess)
			<-resume
		}
		return nil
	}}
	go b.cache.loop()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		b.runJob(active, job)
		close(b.workerDone)
	}()
	<-atSuccess
	closed := make(chan error, 1)
	go func() { closed <- b.Close(context.Background()) }()
	<-b.ctx.Done() // Close has marked the lifecycle closed before flushing.
	close(resume)
	<-finished
	if err := <-closed; err != nil {
		t.Fatalf("case=guard-success-close code=%s", errorCode(err))
	}
	if _, ok := b.cache.get(key, text, generation); ok {
		t.Fatal("completed success was published after Close began")
	}
}

// Remove's lifecycle mark and a canceled worker context are refusals under the
// same publication lock, not merely a fence applied later by the cache.
func TestGuardBackendSuccessPublicationHonorsLifecycleFence(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name string
		stop func(*GuardBackend)
		ctx  context.Context
		want bool
	}{
		{name: "alive", stop: func(*GuardBackend) {}, ctx: context.Background(), want: true},
		{name: "close", stop: func(b *GuardBackend) { b.mu.Lock(); b.closed = true; b.mu.Unlock() }, ctx: context.Background()},
		{name: "remove", stop: func(b *GuardBackend) { b.mu.Lock(); b.removing = true; b.mu.Unlock() }, ctx: context.Background()},
		{name: "worker canceled", stop: func(*GuardBackend) {}, ctx: canceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := "lifecycle-fence " + guardProgressEmail
			b := newGuardHandoffTestBackend(&fakeGuardDetector{spans: guardProgressSpans})
			defer b.cancel()
			key, keyOK := b.cacheKeyFor()
			if !keyOK {
				t.Fatal("case=guard-lifecycle-fence-no-key")
			}
			generation := b.cache.generationNow()
			c.stop(b)
			at := strings.Index(text, guardProgressEmail)
			found := [][]privacy.Found{{{Start: at, End: at + len(guardProgressEmail), Label: "private_email"}}}
			b.publishGuardProgress(c.ctx, key, keyOK, generation, []string{text}, found, []bool{true}, []int{0})
			got, ok := b.cache.get(key, text, generation)
			if ok != c.want {
				t.Fatalf("case=guard-lifecycle-fence cached=%t want=%t", ok, c.want)
			}
			if ok && len(got) != 1 {
				t.Fatalf("case=guard-lifecycle-fence-spans spans=%d", len(got))
			}
		})
	}
}

func TestGuardBackendRequesterDeadlineBeforeSuccessHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := "timeout-before-handoff " + guardProgressEmail
		b := newGuardHandoffTestBackend(&fakeGuardDetector{spans: guardProgressSpans})
		defer b.cancel()
		key, _ := b.cacheKeyFor()
		generation := b.cache.generationNow()
		deadline := time.Now().Add(time.Second)
		request := guardProgressOwnerDeadline{Context: context.Background(), deadline: deadline}
		job := newFindJob(request, []string{text}, privacy.RequestPriority, b.identity, 0, 0, time.Now())
		job.admit(generation)
		active := guardHandoffErrContext{context.Background(), func() error {
			// Advance the clock immediately after the worker's first work.Err
			// snapshot, which precedes cache publication. Request Err stays nil.
			time.Sleep(time.Until(deadline))
			return nil
		}}
		b.runJob(active, job)
		outcome := <-job.done
		if outcome.err != context.DeadlineExceeded || outcome.matches != nil {
			t.Fatalf("case=guard-success-handoff deadline=%t matches=%d want=deadline-exceeded-no-matches", outcome.err == context.DeadlineExceeded, len(outcome.matches))
		}
		if got, ok := b.cache.get(key, text, generation); !ok || len(got) != 1 || got[0].Label != "private_email" {
			t.Fatal("the fully validated result was not cached for retry")
		}
	})
}
