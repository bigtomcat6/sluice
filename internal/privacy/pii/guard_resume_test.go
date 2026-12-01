package pii

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

// newScanGuardBackend is the smallest real backend that still runs the
// production queue, worker, guard state, cache and Find admission. The detector
// is already loaded, so no installer, file or model are needed; a nil cache key
// disables both the whole-text cache and the retained unfinished-prefix store.
func newScanGuardBackend(detector guardDetector, cacheKey func() ([]byte, error)) *GuardBackend {
	ctx, cancel := context.WithCancel(context.Background())
	queue := newJobQueue()
	backend := &GuardBackend{
		ctx: ctx, cancel: cancel, now: time.Now,
		installer: &guardInstaller{}, queue: queue, workerDone: make(chan struct{}),
		model: &guardModel{detector: detector}, cache: newDetectionCache("", nil),
		cacheKey: cacheKey,
		// No idle unload inside the deterministic virtual clock; a test that
		// scans 1 MiB across retries must keep the preloaded detector.
		after: func(time.Duration) LoadTimer { return realLoadTimer{timer: time.NewTimer(24 * time.Hour)} },
	}
	backend.claims = newClaimSet(queue.signal)
	queue.refresh = func(job *findJob) { backend.guardScannable(job, job.workState().(*guardState)) }
	go backend.worker()
	return backend
}

func stopScanGuardBackend(t *testing.T, backend *GuardBackend) {
	t.Helper()
	backend.cancel()
	<-backend.workerDone
}

// The same unread long text must resume at the first unfinished piece after each
// interruption, never re-read a completed prefix, and end with exactly the
// uninterrupted answer.
func TestGuardResumeStartsAtFirstUnfinishedPiece(t *testing.T) {
	long := guardProgressLongText()
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-resume-baseline code=%s", findCode(err))
	}
	plan := baseline.detector.seenTexts()
	if len(plan) < 2 {
		t.Fatalf("case=guard-resume-plan pieces=%d", len(plan))
	}
	pieces := planGuardPieces([]string{long}, []int{0})
	if len(pieces) != len(plan) {
		t.Fatalf("case=guard-resume-plan-mismatch pieces=%d read=%d", len(pieces), len(plan))
	}

	kit := newCachedGuardBackendFixture(t)
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-resume-no-key")
	}
	generation := kit.backend.cache.generationNow()

	// Interrupt after every planned piece but the last. The fake detector plans
	// all remaining pieces into one call, but the cancel is observed by the
	// production stop check before the next input, so exactly one piece completes
	// per attempt. The retained prefix must cover it, and the next attempt must
	// start at the next piece, never re-read a completed one.
	for attempt := 0; attempt < len(plan)-1; attempt++ {
		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		kit.detector.spans = func(text string) ([]guard.Span, error) {
			once.Do(cancel)
			return guardProgressSpans(text)
		}
		before := kit.detector.callCount()
		if matches, err := kit.find(t, ctx, []string{long}); matches != nil || findCode(err) != privacy.CodeCanceled {
			t.Fatalf("case=guard-resume-interrupt attempt=%d matches=%d code=%s", attempt, len(matches), findCode(err))
		}
		waitGuardIdle(t, kit.backend)
		cancel()
		got := kit.detector.seenTexts()[before:]
		if !reflect.DeepEqual(got, plan[attempt:attempt+1]) {
			t.Fatalf("case=guard-resume-piece attempt=%d inputs=%d", attempt, len(got))
		}
		progress, ok := kit.backend.cache.getGuardProgress(key, long, generation)
		if !ok || progress.read != pieces[attempt].end {
			t.Fatalf("case=guard-resume-retained attempt=%d present=%t read=%d want=%d", attempt, ok, progress.read, pieces[attempt].end)
		}
		kit.backend.cache.mu.Lock()
		_, keyed := kit.backend.cache.progress.entries[key.textKey(long)]
		stored := len(kit.backend.cache.progress.entries)
		kit.backend.cache.mu.Unlock()
		if !keyed || stored != 1 {
			t.Fatalf("case=guard-resume-keyed attempt=%d keyed=%t entries=%d", attempt, keyed, stored)
		}
		if _, ok := kit.backend.cache.get(key, long, generation); ok {
			t.Fatalf("case=guard-resume-partial-cached attempt=%d", attempt)
		}
	}

	// The last attempt reads only the remaining pieces and produces exactly the
	// uninterrupted answer.
	before := kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-resume-final code=%s", findCode(err))
	}
	resumed := kit.detector.seenTexts()[before:]
	if !reflect.DeepEqual(resumed, plan[len(plan)-1:]) {
		t.Fatalf("case=guard-resume-final-inputs inputs=%d want=1", len(resumed))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-resume-mismatch spans=%d want=%d", len(got), len(want))
	}
	if calls := kit.detector.callCount(); calls != len(plan) {
		t.Fatalf("case=guard-resume-reread calls=%d want=%d", calls, len(plan))
	}
	if progress, ok := kit.backend.cache.getGuardProgress(key, long, generation); ok {
		t.Fatalf("case=guard-resume-complete-retained read=%d", progress.read)
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-resume-failures failures=%d", guardFailures(kit.backend))
	}
}

// A request already queued behind an interrupted identical scan must inherit its
// retained pieces when the owner stops, not only a later request admitted after
// the interruption.
func TestGuardResumeHandsCompletedPiecesToQueuedWaiter(t *testing.T) {
	long := guardProgressLongText()
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-handoff-baseline code=%s", findCode(err))
	}
	plan := baseline.detector.seenTexts()

	kit := newCachedGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardProgressSpans
	identity := kit.backend.ArtifactIdentity()
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	first := startFind(kit.backend, firstCtx, []string{long}, privacy.RequestPriority, identity)
	if got := gate.next(t); got != plan[0] {
		t.Fatal("case=guard-handoff-first-call")
	}
	second := startFind(kit.backend, context.Background(), []string{long}, privacy.RequestPriority, identity)
	waitGuardWaiting(t, kit.backend, 1)

	cancelFirst()
	gate.allow(1) // Finish the first piece; its stop check then sees the cancel.
	if got := waitFind(t, first); got.result.Matches != nil || findCode(got.err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-handoff-first matches=%d code=%s", len(got.result.Matches), findCode(got.err))
	}

	for index := 1; index < len(plan); index++ {
		if got := gate.next(t); got != plan[index] {
			t.Fatalf("case=guard-handoff-resume index=%d", index)
		}
		gate.allow(1)
	}
	got := waitFind(t, second)
	if got.err != nil {
		t.Fatalf("case=guard-handoff-second code=%s", findCode(got.err))
	}
	if !reflect.DeepEqual(got.result.Matches, want) {
		t.Fatalf("case=guard-handoff-mismatch spans=%d want=%d", len(got.result.Matches), len(want))
	}
	if inputs := kit.detector.seenTexts(); !reflect.DeepEqual(inputs, plan) {
		t.Fatalf("case=guard-handoff-reread inputs=%d want=%d", len(inputs), len(plan))
	}
}

// Two queued waiters behind an interrupted identical scan. Queue refresh may
// use the retained prefix only to order them; the first waiter adopts it when it
// takes ownership and resumes at the next piece, while the second waiter holds
// no copy. When the first waiter's resumed piece fails validation, its result is
// discarded and the second waiter must start that text from piece zero.
func TestGuardResumeSecondWaiterRestartsAfterOwnerInvalid(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	long := guardProgressMarkedLongText()
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-waiter-baseline code=%s", findCode(err))
	}
	plan := baseline.detector.seenTexts()
	pieces := planGuardPieces([]string{long}, []int{0})
	if len(plan) != len(pieces) || len(plan) < 3 {
		t.Fatalf("case=guard-waiter-plan pieces=%d read=%d", len(pieces), len(plan))
	}
	planIndex := func(text string) int {
		for index := range plan {
			if plan[index] == text {
				return index
			}
		}
		return -1
	}

	kit := newCachedGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	var failNext atomic.Bool
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if failNext.CompareAndSwap(true, false) {
			return []guard.Span{{Start: 0, End: 1, Label: "email", Score: 1.1}}, nil
		}
		return guardProgressSpans(text)
	}
	identity := kit.backend.ArtifactIdentity()

	// The first owner is interrupted after one completed piece. Its validated
	// prefix is retained, so the next waiter can resume after that piece.
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	first := startFind(kit.backend, firstCtx, []string{long}, privacy.RequestPriority, identity)
	if index := planIndex(gate.next(t)); index != 0 {
		t.Fatalf("case=guard-waiter-first-piece index=%d", index)
	}
	cancelFirst()
	gate.allow(1)
	if got := waitFind(t, first); got.result.Matches != nil || findCode(got.err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-waiter-first matches=%d code=%s", len(got.result.Matches), findCode(got.err))
	}
	waitGuardIdle(t, kit.backend)
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-waiter-no-key")
	}
	generation := kit.backend.cache.generationNow()
	if progress, ok := kit.backend.cache.getGuardProgress(key, long, generation); !ok || progress.read != pieces[0].end {
		t.Fatalf("case=guard-waiter-retained present=%t read=%d", ok, progress.read)
	}

	// Hold the worker on an unrelated text so both waiters are queued before
	// either is selected. Queue refresh runs for both while the first is not yet
	// the owner.
	blockerText := "blocker " + guardProgressEmail
	blocker := startFind(kit.backend, context.Background(), []string{blockerText}, privacy.RequestPriority, identity)
	if got := gate.next(t); got != blockerText {
		t.Fatal("case=guard-waiter-blocker")
	}
	second := startFind(kit.backend, context.Background(), []string{long}, privacy.RequestPriority, identity)
	waitGuardWaiting(t, kit.backend, 1)
	third := startFind(kit.backend, context.Background(), []string{long}, privacy.RequestPriority, identity)
	waitGuardWaiting(t, kit.backend, 2)
	gate.allow(1)
	if got := waitFind(t, blocker); got.err != nil {
		t.Fatalf("case=guard-waiter-blocker code=%s", findCode(got.err))
	}

	// The first waiter owns the text and adopts the prefix, so it resumes at
	// the piece after the retained one. Its invalid reading then fails the job.
	if index := planIndex(gate.next(t)); index != 1 {
		t.Fatalf("case=guard-waiter-first-adopt index=%d", index)
	}
	failNext.Store(true)
	gate.allow(1)
	if got := waitFind(t, second); got.result.Matches != nil || findCode(got.err) != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-waiter-invalid matches=%d code=%s", len(got.result.Matches), findCode(got.err))
	}
	if progress, ok := kit.backend.cache.getGuardProgress(key, long, generation); ok {
		t.Fatalf("case=guard-waiter-invalid-retained read=%d", progress.read)
	}

	// The second waiter holds no copy of the prefix. It starts the text again at
	// its first piece and ends with the uninterrupted answer.
	if index := planIndex(gate.next(t)); index != 0 {
		t.Fatalf("case=guard-waiter-second-restart index=%d", index)
	}
	gate.allow(1)
	for index := 1; index < len(plan); index++ {
		if got := planIndex(gate.next(t)); got != index {
			t.Fatalf("case=guard-waiter-second-piece index=%d got_index=%d", index, got)
		}
		gate.allow(1)
	}
	got := waitFind(t, third)
	if got.err != nil {
		t.Fatalf("case=guard-waiter-second code=%s", findCode(got.err))
	}
	if !reflect.DeepEqual(got.result.Matches, want) {
		t.Fatalf("case=guard-waiter-second-mismatch spans=%d", len(got.result.Matches))
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-waiter-failures failures=%d", guardFailures(kit.backend))
	}
}

// An interrupted prefix is not just offsets: the actionable readings already
// validated inside it must survive and merge with the resumed pieces into exactly
// the uninterrupted answer.
func TestGuardResumeKeepsStoredReadings(t *testing.T) {
	markers := []string{"first.resume@example.com", "second.resume@example.com", "third.resume@example.com", "fourth.resume@example.com"}
	offsets := []int{100, 10000, 17000, 24000}
	text := make([]byte, 3*guardPieceBytes+100)
	for i := range text {
		text[i] = 'r'
	}
	for i, marker := range markers {
		copy(text[offsets[i]:], marker)
	}
	long := string(text)
	readSpans := func(piece string) ([]guard.Span, error) {
		var spans []guard.Span
		for _, marker := range markers {
			if at := strings.Index(piece, marker); at >= 0 {
				spans = append(spans, guard.Span{Start: at, End: at + len(marker), Label: "email", Score: 0.95})
			}
		}
		return spans, nil
	}

	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = readSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil || len(want) != 1 || len(want[0]) != len(markers) {
		t.Fatalf("case=guard-resume-reading-baseline matches=%d code=%s", len(want), findCode(err))
	}
	plan := baseline.detector.seenTexts()
	pieces := planGuardPieces([]string{long}, []int{0})
	if len(plan) < 2 || len(pieces) != len(plan) {
		t.Fatalf("case=guard-resume-reading-plan pieces=%d call=%d", len(pieces), len(plan))
	}

	kit := newCachedGuardBackendFixture(t)
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-resume-reading-no-key")
	}
	generation := kit.backend.cache.generationNow()
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	kit.detector.spans = func(piece string) ([]guard.Span, error) {
		once.Do(cancel)
		return readSpans(piece)
	}
	before := kit.detector.callCount()
	if matches, err := kit.find(t, ctx, []string{long}); matches != nil || findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-resume-reading-interrupt matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	cancel()
	if seen := kit.detector.seenTexts()[before:]; !reflect.DeepEqual(seen, plan[:1]) {
		t.Fatalf("case=guard-resume-reading-interrupt-inputs inputs=%d", len(seen))
	}
	progress, ok := kit.backend.cache.getGuardProgress(key, long, generation)
	if !ok || len(progress.spans) != 1 || progress.spans[0].Label != "email" || progress.spans[0].Start != offsets[0] {
		t.Fatalf("case=guard-resume-reading-retained present=%t spans=%d", ok, len(progress.spans))
	}

	before = kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-resume-reading-final code=%s", findCode(err))
	}
	if resumed := kit.detector.seenTexts()[before:]; !reflect.DeepEqual(resumed, plan[1:]) {
		t.Fatalf("case=guard-resume-reading-final-inputs inputs=%d", len(resumed))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-resume-reading-mismatch spans=%d want=%d", len(got[0]), len(want[0]))
	}
}

// An invalid later reading is a detector failure, never work to resume: the
// retained prefix from an earlier interruption must be dropped and the retry
// must start that text from its first piece.
func TestGuardResumeInvalidMidstreamRetainsNothing(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	long := guardProgressLongText()
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-invalid-baseline code=%s", findCode(err))
	}
	plan := baseline.detector.seenTexts()

	kit := newCachedGuardBackendFixture(t)
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-invalid-no-key")
	}
	generation := kit.backend.cache.generationNow()
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		once.Do(cancel)
		return guardProgressSpans(text)
	}
	if matches, err := kit.find(t, ctx, []string{long}); matches != nil || findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-invalid-first matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	cancel()
	if progress, ok := kit.backend.cache.getGuardProgress(key, long, generation); !ok || progress.read != len(plan[0]) {
		t.Fatalf("case=guard-invalid-first-progress present=%t read=%d", ok, progress.read)
	}

	before := kit.detector.callCount()
	invalid := true
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if invalid {
			return []guard.Span{{Start: 0, End: 1, Label: "email", Score: 1.1}}, nil
		}
		return guardProgressSpans(text)
	}
	if matches, err := kit.find(t, context.Background(), []string{long}); matches != nil || findCode(err) != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-invalid-retry matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	if got := kit.detector.seenTexts()[before:]; !reflect.DeepEqual(got, plan[1:2]) {
		t.Fatalf("case=guard-invalid-resumed inputs=%d", len(got))
	}
	if _, ok := kit.backend.cache.getGuardProgress(key, long, generation); ok {
		t.Fatal("case=guard-invalid-progress-retained")
	}

	// The detector crashed, so advance past its backoff and retry cleanly. The
	// prefix is gone: the first piece is read again.
	kit.backend.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	invalid = false
	before = kit.detector.callCount()
	got, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-invalid-final code=%s", findCode(err))
	}
	if resumed := kit.detector.seenTexts()[before:]; !reflect.DeepEqual(resumed, plan) {
		t.Fatalf("case=guard-invalid-final-inputs inputs=%d want=%d", len(resumed), len(plan))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-invalid-final-mismatch spans=%d want=%d", len(got), len(want))
	}
}

// A real cancellation after the first duplicate index completed and the second
// had read one piece must publish the whole result and no partial prefix beside
// it. Resuming that duplicate index separately would otherwise reinsert the
// second index's prefix for the same text key.
func TestGuardDuplicateIndexCancelRetainsNoPrefix(t *testing.T) {
	long := guardProgressMarkedLongText()
	pieces := planGuardPieces([]string{long}, []int{0})
	if len(pieces) < 3 {
		t.Fatalf("case=guard-duplicate-cancel-plan pieces=%d", len(pieces))
	}

	kit := newCachedGuardBackendFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		// Calls are one piece each: the first index completes on call
		// len(pieces), and the second index's first piece is the next call.
		if kit.detector.callCount() == len(pieces)+1 {
			once.Do(cancel)
		}
		return guardProgressSpans(text)
	}
	matches, err := kit.find(t, ctx, []string{long, long})
	if matches != nil || findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-duplicate-cancel matches=%d code=%s", len(matches), findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-duplicate-cancel-no-key")
	}
	generation := kit.backend.cache.generationNow()
	want, ok := kit.backend.cache.get(key, long, generation)
	if !ok || len(want) != 1 || want[0].Label != "private_email" {
		t.Fatalf("case=guard-duplicate-cancel-whole hit=%t spans=%d", ok, len(want))
	}
	if progress, ok := kit.backend.cache.getGuardProgress(key, long, generation); ok {
		t.Fatalf("case=guard-duplicate-cancel-prefix read=%d", progress.read)
	}
}

// When one index of duplicate identical texts completes, completion wins by text
// key: publishing a cancellation in that same turn must not retain the other
// duplicate index's partial prefix beside the whole cached result.
func TestGuardDuplicateTextCompletionWinsByTextKey(t *testing.T) {
	long := guardProgressLongText()
	at := strings.Index(long, guardProgressEmail)
	want := []privacy.Found{{Start: at, End: at + len(guardProgressEmail), Label: "private_email"}}
	for _, completed := range []int{0, 1} {
		completed := completed
		t.Run("completed-index-"+strconv.Itoa(completed), func(t *testing.T) {
			cache := newDetectionCache("", nil)
			key, err := deriveCacheKey([]byte(strings.Repeat("d", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
			if err != nil {
				t.Fatal("case=guard-duplicate-key")
			}
			cache.use(key)
			generation := cache.generationNow()
			backend := &GuardBackend{cache: cache}
			job := newFindJob(context.Background(), []string{long, long}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, 0, time.Now())
			job.admit(generation)
			state := newGuardState(job.texts, []int{0, 1})
			state.key, state.keyOK, state.generation = key, true, generation
			state.complete[completed] = true
			state.matches[completed] = want
			partial := 1 - completed
			state.read[partial], state.reads[partial] = guardPieceBytes, 1

			// Simulate an interruption in the turn that completed the first
			// index: the other duplicate is still partial. Publishing the whole
			// result must not leave a prefix of that same text behind.
			backend.publishGuardState(context.Background(), job, state)
			if got, ok := cache.get(key, long, generation); !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("case=guard-duplicate-cached hit=%t spans=%d", ok, len(got))
			}
			if progress, ok := cache.getGuardProgress(key, long, generation); ok {
				t.Fatalf("case=guard-duplicate-prefix-retained read=%d", progress.read)
			}
		})
	}
}

func TestGuardResumeResetDuringScanProhibitsReuse(t *testing.T) {
	long := guardProgressLongText()
	baseline := newCachedGuardBackendFixture(t)
	baseline.detector.spans = guardProgressSpans
	want, err := baseline.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-reset-baseline code=%s", findCode(err))
	}
	plan := baseline.detector.seenTexts()

	kit := newCachedGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardProgressSpans
	identity := kit.backend.ArtifactIdentity()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	outcome := startFind(kit.backend, ctx, []string{long}, privacy.RequestPriority, identity)
	if got := gate.next(t); got != plan[0] {
		t.Fatal("case=guard-reset-first-call")
	}
	if err := kit.backend.ResetCache(context.Background()); err != nil {
		t.Fatalf("case=guard-reset-error code=%s", errorCode(err))
	}
	// The reset fences the generation while the piece is held. Cancel the
	// request next, then release the held piece: its completed result belongs to
	// the fenced generation, so it may not be retained for the retry.
	cancel()
	gate.allow(1)
	got := waitFind(t, outcome)
	if got.result.Matches != nil || findCode(got.err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-reset-first matches=%d code=%s", len(got.result.Matches), findCode(got.err))
	}
	waitGuardIdle(t, kit.backend)
	// The gate held the interrupted piece only. The retry must be free to read
	// every planned piece from the start.
	kit.detector.mu.Lock()
	kit.detector.wait = nil
	kit.detector.mu.Unlock()
	kit.backend.cache.mu.Lock()
	entries := len(kit.backend.cache.progress.entries)
	kit.backend.cache.mu.Unlock()
	if entries != 0 {
		t.Fatalf("case=guard-reset-progress entries=%d", entries)
	}

	before := kit.detector.callCount()
	all, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-reset-retry code=%s", findCode(err))
	}
	if resumed := kit.detector.seenTexts()[before:]; !reflect.DeepEqual(resumed, plan) {
		t.Fatalf("case=guard-reset-retry-inputs inputs=%d want=%d", len(resumed), len(plan))
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("case=guard-reset-retry-mismatch spans=%d want=%d", len(all), len(want))
	}
}

// Queue refresh may use a retained prefix only for its scheduling estimate; the
// prefix is copied into the job state only when the job takes ownership of the
// text. A queued waiter that is not the owner therefore holds no copy, so a
// later invalid result of the owner, or a reset/expiry, cannot leave it scanning
// from a stale offset.
func TestGuardProgressAdoptsOnlyWithOwnership(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	cache := newDetectionCache("", nil)
	key, err := deriveCacheKey([]byte(strings.Repeat("k", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatal("case=guard-resume-owned-key")
	}
	cache.use(key)
	generation := cache.generationNow()
	text := strings.Repeat("x", 3*guardPieceBytes)
	cache.putGuardProgress(key, text, generation, guardProgress{read: guardPieceBytes, reads: 1})

	state := newGuardState([]string{text}, []int{0})
	state.key, state.keyOK, state.generation = key, true, generation
	claim := &textClaim{}
	state.claims[0] = claim
	backend := &GuardBackend{cache: cache}
	backend.claims = newClaimSet(func() {})
	job := &findJob{texts: []string{text}, priority: privacy.RequestPriority}

	// Scheduling sees the retained offset without adopting it.
	if scannable := backend.guardScannable(job, state); len(scannable) != 1 {
		t.Fatalf("case=guard-resume-scheduling scannable=%d", len(scannable))
	}
	if state.read[0] != 0 {
		t.Fatalf("case=guard-resume-scheduling-adopted read=%d", state.read[0])
	}
	if got := job.remainingBytes.Load(); got != int64(len(text)-guardPieceBytes) {
		t.Fatalf("case=guard-resume-scheduling-remaining remaining=%d", got)
	}

	// The ownership step adopts it under the claim lock, and the call is
	// replanned from the adopted offset.
	call := guardNextCall([]string{text}, []int{0}, state)
	owned := backend.claimGuardCall(job, state, call)
	if claim.owner != job || state.read[0] != guardPieceBytes {
		t.Fatalf("case=guard-resume-owned owner=%t read=%d", claim.owner == job, state.read[0])
	}
	if len(owned) != 1 || owned[0].start != guardPieceBytes-guardPieceOverlap {
		t.Fatalf("case=guard-resume-owned-plan start=%d", owned[0].start)
	}

	// A text another job owns is neither adopted nor claimed by this job.
	other := &findJob{}
	claim.owner = other
	state.read[0], state.reads[0], state.spans[0] = 0, 0, nil
	backend.claimGuardCall(job, state, call)
	if claim.owner != other || state.read[0] != 0 {
		t.Fatalf("case=guard-resume-other-owner owner=%t read=%d", claim.owner == other, state.read[0])
	}
}

func TestGuardReplannedCallDoesNotOwnPrunedTexts(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	cache := newDetectionCache("", nil)
	key, err := deriveCacheKey([]byte(strings.Repeat("k", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatal("case=guard-replan-key")
	}
	cache.use(key)
	generation := cache.generationNow()
	long := strings.Repeat("x", 3*guardPieceBytes)
	otherLong := strings.Repeat("y", len(long))
	texts := []string{long, "unclaimed", "already owned", otherLong}
	job := &findJob{texts: texts}
	state := newGuardState(texts, []int{0, 1, 2, 3})
	state.key, state.keyOK, state.generation = key, true, generation
	backend := &GuardBackend{cache: cache, claims: newClaimSet(func() {})}
	for i, text := range texts {
		state.claims[i] = backend.claims.register(claimKey{generation: generation, text: text})
	}
	state.claims[2].owner = job
	waiter := &findJob{texts: texts[1:3], priority: privacy.RequestPriority}
	waiterState := newGuardState(waiter.texts, []int{0, 1})
	for i, text := range waiter.texts {
		waiterState.claims[i] = backend.claims.register(claimKey{generation: generation, text: text})
	}

	// With three pieces of each long text already read, both tails fit beside
	// the short texts. Replacing the first prefix forces the first tail to grow.
	threePieces := guardProgress{read: 3*guardPieceBytes - 2*guardPieceOverlap}
	cache.putGuardProgress(key, long, generation, threePieces)
	cache.putGuardProgress(key, otherLong, generation, threePieces)
	plan := newGuardState(texts, state.pending)
	plan.read[0] = cache.peekGuardProgressRead(key, long, generation)
	plan.read[3] = cache.peekGuardProgressRead(key, otherLong, generation)
	call := guardNextCall(texts, state.pending, plan)
	if len(call) != 4 {
		t.Fatalf("case=guard-replan-preliminary pieces=%d want=4", len(call))
	}
	cache.putGuardProgress(key, long, generation, guardProgress{read: guardPieceBytes})
	final := backend.claimGuardCall(job, state, call)
	want := guardPiece{text: 0, start: guardPieceBytes - guardPieceOverlap, end: 2*guardPieceBytes - guardPieceOverlap}
	if len(final) != 1 || final[0] != want || state.claims[0].owner != job || state.read[0] != guardPieceBytes {
		t.Fatalf("case=guard-replan-final pieces=%d owned=%t read=%d", len(final), state.claims[0].owner == job, state.read[0])
	}
	if scannable := backend.guardScannable(waiter, waiterState); len(scannable) != 1 || scannable[0] != 0 {
		t.Fatalf("case=guard-replan-waiter scannable=%d unclaimed=%t prior_owner_unchanged=%t", len(scannable), state.claims[1].owner == nil, state.claims[2].owner == job)
	}
	if state.claims[3].owner != nil || state.read[3] != 0 {
		t.Fatalf("case=guard-replan-pruned-long owned=%t read=%d", state.claims[3].owner != nil, state.read[3])
	}
}

// The retained prefixes are bounded by entry count and charged bytes, expire by
// TTL, and belong to one cache key scope: a detector identity change clears them.
func TestGuardProgressStoreBoundsScopeAndExpiry(t *testing.T) {
	t.Run("entry bound evicts least recently used", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		key, err := deriveCacheKey([]byte(strings.Repeat("g", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-key")
		}
		cache.use(key)
		generation := cache.generationNow()
		cache.progress.maxEntries = 2
		for _, text := range []string{"first", "second", "third"} {
			cache.putGuardProgress(key, text, generation, guardProgress{read: 1, reads: 1})
		}
		if _, ok := cache.getGuardProgress(key, "first", generation); ok {
			t.Fatal("case=guard-progress-entry-oldest-retained")
		}
		if _, ok := cache.getGuardProgress(key, "second", generation); !ok {
			t.Fatal("case=guard-progress-entry-second-missing")
		}
		cache.putGuardProgress(key, "fourth", generation, guardProgress{read: 1, reads: 1})
		if _, ok := cache.getGuardProgress(key, "third", generation); ok {
			t.Fatal("case=guard-progress-entry-third-retained")
		}
		if _, ok := cache.getGuardProgress(key, "fourth", generation); !ok {
			t.Fatal("case=guard-progress-entry-fourth-missing")
		}
	})

	t.Run("byte bound keeps the charged prefixes inside the budget", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		key, err := deriveCacheKey([]byte(strings.Repeat("h", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-byte-key")
		}
		cache.use(key)
		generation := cache.generationNow()
		progress := guardProgress{read: 1, reads: 1, spans: []guard.Span{{Start: 0, End: 1, Label: "email", Score: 0.9}}}
		perEntry := guardProgressCost(progress)
		cache.progress.maxEntries = 100
		cache.progress.maxBytes = perEntry
		cache.putGuardProgress(key, "one", generation, progress)
		cache.putGuardProgress(key, "two", generation, progress)
		cache.progress.now = func() time.Time { return time.Unix(1, 0) }
		cache.mu.Lock()
		entries, bytes := len(cache.progress.entries), cache.progress.bytes
		cache.mu.Unlock()
		if entries != 1 || bytes != perEntry {
			t.Fatalf("case=guard-progress-byte entries=%d bytes=%d want=%d", entries, bytes, perEntry)
		}
	})

	t.Run("expiry drops an untouched prefix", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		key, err := deriveCacheKey([]byte(strings.Repeat("i", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-ttl-key")
		}
		cache.use(key)
		generation := cache.generationNow()
		now := time.Unix(100, 0)
		cache.progress.now = func() time.Time { return now }
		cache.progress.ttl = time.Minute
		cache.putGuardProgress(key, "expiring", generation, guardProgress{read: 1, reads: 1})
		if _, ok := cache.getGuardProgress(key, "expiring", generation); !ok {
			t.Fatal("case=guard-progress-ttl-missing")
		}
		now = now.Add(2 * time.Minute)
		if _, ok := cache.getGuardProgress(key, "expiring", generation); ok {
			t.Fatal("case=guard-progress-ttl-retained")
		}
	})

	t.Run("detector identity change clears the scope", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		first, err := deriveCacheKey([]byte(strings.Repeat("j", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-scope-first-key")
		}
		cache.use(first)
		generation := cache.generationNow()
		cache.putGuardProgress(first, "scoped", generation, guardProgress{read: 1, reads: 1})
		if _, ok := cache.getGuardProgress(first, "scoped", generation); !ok {
			t.Fatal("case=guard-progress-scope-missing")
		}
		second, err := deriveCacheKey([]byte(strings.Repeat("j", 32)), privacy.ModelIdentity{ModelSHA256: "other", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-scope-second-key")
		}
		cache.use(second)
		if _, ok := cache.getGuardProgress(second, "scoped", cache.generationNow()); ok {
			t.Fatal("case=guard-progress-scope-reused")
		}
		cache.mu.Lock()
		entries := len(cache.progress.entries)
		cache.mu.Unlock()
		if entries != 0 {
			t.Fatalf("case=guard-progress-scope entries=%d", entries)
		}
	})
}

// A retained prefix must expire without any request touching it. The cache's
// single owner arms one timer for the earliest expiry and re-arms after every
// stored prefix, so no extra goroutine exists and no callback can outlive the
// cache.
func TestGuardProgressExpiresAtRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newDetectionCache("", nil)
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("x", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatal("case=guard-progress-rest-key")
		}
		cache.use(key)
		generation := cache.generationNow()
		text := strings.Repeat("r", 3*guardPieceBytes)
		cache.mu.Lock()
		cache.progress.ttl = time.Minute
		cache.mu.Unlock()
		cache.putGuardProgress(key, text, generation, guardProgress{read: guardPieceBytes, reads: 1})
		if _, ok := cache.getGuardProgress(key, text, generation); !ok {
			t.Fatal("case=guard-progress-rest-missing")
		}

		// Leave the cache idle and advance the virtual clock past the TTL. No
		// lookup runs here, so only the owner's timer can drop the entry.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cache.mu.Lock()
		entries := len(cache.progress.entries)
		cache.mu.Unlock()
		if entries != 0 {
			t.Fatalf("case=guard-progress-rest-retained entries=%d", entries)
		}
		if _, ok := cache.progressExpiryDelay(); ok {
			t.Fatal("case=guard-progress-rest-timer-armed")
		}
	})
}

func TestGuardProgressExpiryRearmsWhenClockAdvancesDuringPurge(t *testing.T) {
	cache := newDetectionCache("", nil)
	now := time.Unix(100, 0)
	cache.progress.now = func() time.Time { return now }
	cache.progress.ttl = time.Minute
	cache.progress.put([32]byte{1}, guardProgress{read: 1})
	now = now.Add(time.Second)
	cache.progress.put([32]byte{2}, guardProgress{read: 1})
	now = now.Add(time.Minute - time.Second)
	// The first prefix is due now; the second expires between an inconsistent
	// purge-time sample and a third sample when computing the next delay.
	cache.progress.now = func() time.Time {
		sample := now
		now = now.Add(500 * time.Millisecond)
		return sample
	}
	if delay, ok := cache.progressExpiryDelay(); !ok || delay != time.Second {
		t.Fatalf("case=guard-progress-rest-rearm armed=%t delay_ns=%d want_ns=%d", ok, delay, time.Second)
	}
}

// scanBudgetDetector spends a fixed virtual time on each input and marks the one
// piece carrying the test's email. A request with a preparation deadline can
// therefore read only a bounded number of pieces; the production queue, worker,
// Find and progress store run unchanged around it.
type scanBudgetDetector struct {
	mu     sync.Mutex
	inputs []string
	marker string
	cost   time.Duration
}

func (d *scanBudgetDetector) FindBatchContextStop(ctx context.Context, texts []string, stop func() error) ([][]guard.Span, []bool, error) {
	spans := make([][]guard.Span, len(texts))
	done := make([]bool, len(texts))
	for i, text := range texts {
		if stop != nil {
			if err := stop(); err != nil {
				return spans, done, err
			}
		}
		if d.cost > 0 {
			time.Sleep(d.cost)
		}
		if at := strings.Index(text, d.marker); at >= 0 {
			spans[i] = []guard.Span{{Start: at, End: at + len(d.marker), Label: "email", Score: 0.95}}
		}
		done[i] = true
		d.mu.Lock()
		d.inputs = append(d.inputs, text)
		d.mu.Unlock()
	}
	return spans, done, nil
}

func (d *scanBudgetDetector) recordings() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.inputs...)
}

// A saturated 1 MiB scan cannot finish inside one 120 s preparation budget (the
// real service bound), so every attempt on a backend without retained progress
// reads the same first pieces and times out. The same request on a backend with
// the bounded progress store resumes after its last completed piece, and its
// retries together read every planned piece exactly once and produce the
// uninterrupted answer. The virtual clock keeps the test instant; the 11 s piece
// cost is only a scaled stand-in for the real inference cost.
func TestGuardSaturatedLongScanResumesAcrossPreparationBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const attempts = 20
		const pieceCost = 11 * time.Second
		const prepareBudget = 120 * time.Second
		const email = "saturated.resume@example.com"
		text := strings.Repeat("s", (1<<20)-len(email)) + email

		full := newScanGuardBackend(&scanBudgetDetector{marker: email}, nil)
		defer stopScanGuardBackend(t, full)
		want, err := full.Find(context.Background(), []string{text}, privacy.RequestPriority, full.ArtifactIdentity())
		if err != nil || len(want.Matches) != 1 {
			t.Fatalf("case=guard-saturated-full matches=%d code=%s", len(want.Matches), findCode(err))
		}
		pieces := planGuardPieces([]string{text}, []int{0})

		// Baseline: a nil key stands in for the pre-change backend, where neither
		// whole-text results nor unfinished pieces survive between attempts. Every
		// attempt starts at the first piece.
		baseline := newScanGuardBackend(&scanBudgetDetector{marker: email, cost: pieceCost}, nil)
		defer stopScanGuardBackend(t, baseline)
		firstPiece := text[:pieces[0].end]
		for attempt := 0; attempt < attempts; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), prepareBudget)
			before := len(scanInputs(baseline))
			result, err := baseline.Find(ctx, []string{text}, privacy.RequestPriority, baseline.ArtifactIdentity())
			cancel()
			if err == nil || findCode(err) != privacy.CodeTimeout || result.Matches != nil {
				t.Fatalf("case=guard-saturated-baseline attempt=%d matches=%d code=%s", attempt, len(result.Matches), findCode(err))
			}
			read := scanInputs(baseline)
			if len(read) == before {
				t.Fatalf("case=guard-saturated-baseline attempt=%d no-input", attempt)
			}
			if read[before] != firstPiece {
				t.Fatalf("case=guard-saturated-baseline attempt=%d first-piece-mismatch", attempt)
			}
			waitGuardIdle(t, baseline)
		}

		// Resume: the same saturated calls, but the store keeps each completed
		// prefix across the timeout. The attempts together read every split
		// piece exactly once and reach the final answer.
		resume := newScanGuardBackend(&scanBudgetDetector{marker: email, cost: pieceCost}, func() ([]byte, error) {
			return []byte("guard-saturated-progress-key-material"), nil
		})
		defer stopScanGuardBackend(t, resume)
		var got privacy.FindResult
		success := false
		for attempt := 0; attempt < attempts; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), prepareBudget)
			got, err = resume.Find(ctx, []string{text}, privacy.RequestPriority, resume.ArtifactIdentity())
			cancel()
			if err == nil {
				success = true
				break
			}
			if findCode(err) != privacy.CodeTimeout || got.Matches != nil {
				t.Fatalf("case=guard-saturated-resume attempt=%d matches=%d code=%s", attempt, len(got.Matches), findCode(err))
			}
			waitGuardIdle(t, resume)
		}
		if !success {
			t.Fatalf("case=guard-saturated-resume-not-complete attempts=%d", attempts)
		}
		if got.ModelArtifact != resume.ArtifactIdentity() || len(got.Matches) != 1 || got.Matches[0][0].Label != "private_email" {
			t.Fatalf("case=guard-saturated-shape matches=%d", len(got.Matches))
		}
		if !reflect.DeepEqual(got.Matches, want.Matches) {
			t.Fatalf("case=guard-saturated-mismatch matches=%d want=%d", len(got.Matches), len(want.Matches))
		}
		recorded := scanInputs(resume)
		wantInputs := make([]string, len(pieces))
		for i, piece := range pieces {
			wantInputs[i] = text[piece.start:piece.end]
		}
		if !reflect.DeepEqual(recorded, wantInputs) {
			t.Fatalf("case=guard-saturated-reread inputs=%d want=%d", len(recorded), len(wantInputs))
		}
		if guardFailures(resume) != 0 {
			t.Fatalf("case=guard-saturated-failures failures=%d", guardFailures(resume))
		}
	})
}

func scanInputs(backend *GuardBackend) []string {
	return backend.model.detector.(*scanBudgetDetector).recordings()
}
