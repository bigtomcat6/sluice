package pii

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

// newCachedGuardBackendFixture is newGuardBackendFixture with a synthetic cache
// key, so a second request can prove that an aggregate over the detector's
// former whole-batch limits is answered from the cache alone.
func newCachedGuardBackendFixture(t *testing.T) *guardFixtureKit {
	t.Helper()
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)

	detector := &fakeGuardDetector{}
	loaderCalls := 0
	keys := &keyHolder{}
	keys.set([]byte("guard-synthetic-session-key-material"))
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{CacheKey: keys.get}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			loaderCalls++
			return detector, nil
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	})
	return &guardFixtureKit{fixture: f, detector: detector, loader: &loaderCalls, backend: backend}
}

// A request's raw work unit is bounded by entry count as well as bytes:
// empty texts add inputs without adding bytes, so they must be read in several
// detector calls, each within the detector's own input bound, and every text
// still gets its own result.
func TestGuardBackendSplitsByCallEntryCount(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.HasPrefix(text, "marker-") {
			return []guard.Span{{Start: 0, End: len(text), Label: "email", Score: 0.95}}, nil
		}
		return nil, nil
	}
	count := 2*guard.MaxBatchTexts + 1
	texts := make([]string, count)
	// One reading per expected call: empty texts never reach the byte bound,
	// so only the input count can split them.
	for i, at := range []int{0, guard.MaxBatchTexts, 2 * guard.MaxBatchTexts} {
		texts[at] = "marker-" + strconv.Itoa(i)
	}
	matches, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-entry-count code=%s", findCode(err))
	}
	if len(matches) != count {
		t.Fatalf("case=guard-entry-count-shape matches=%d want=%d", len(matches), count)
	}
	want := []int{guard.MaxBatchTexts, guard.MaxBatchTexts, 1}
	batches := kit.detector.seenBatches()
	if !reflect.DeepEqual(batches, want) {
		first := -1
		if len(batches) > 0 {
			first = batches[0]
		}
		t.Fatalf("case=guard-entry-count-calls calls=%d want=%d first=%d", len(batches), len(want), first)
	}
	for i, text := range texts {
		if text == "" {
			if matches[i] != nil {
				t.Fatalf("case=guard-entry-count-empty text=%d spans=%d", i, len(matches[i]))
			}
			continue
		}
		if len(matches[i]) != 1 || matches[i][0].Label != "private_email" {
			t.Fatalf("case=guard-entry-count-span text=%d spans=%d", i, len(matches[i]))
		}
		if got := text[matches[i][0].Start:matches[i][0].End]; got != text {
			t.Fatalf("case=guard-entry-count-offset text=%d span_len=%d", i, len(got))
		}
	}
	if guardFailures(kit.backend) != 0 || *kit.loader != 1 {
		t.Fatalf("case=guard-entry-count-state failures=%d loads=%d", guardFailures(kit.backend), *kit.loader)
	}
}

// A request whose texts together exceed the detector's former whole-batch
// limits must not be refused before the cache lookup: with every text already cached,
// the model is never loaded and the request succeeds.
func TestGuardBackendAllCachedOverBatchBoundSkipsModel(t *testing.T) {
	kit := newCachedGuardBackendFixture(t)
	const email = "synthetic.user@example.com"
	makeText := func(fill string) string {
		return strings.Repeat(fill, 140<<10)[:140<<10-len(email)] + email
	}
	texts := []string{makeText("a"), makeText("b")}
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if at := strings.Index(text, email); at >= 0 {
			return []guard.Span{{Start: at, End: at + len(email), Label: "email", Score: 0.95}}, nil
		}
		return nil, nil
	}
	// Fill the cache one text at a time: each is below the former whole-batch bound, so
	// this is legal on the old code and isolates the aggregate cache-hit path
	// from the miss-path call sealing under test.
	first := make([][]privacy.Found, len(texts))
	for index, text := range texts {
		found, err := kit.find(t, context.Background(), []string{text})
		if err != nil {
			t.Fatalf("case=guard-cache-fill-refused text=%d code=%s", index, findCode(err))
		}
		if len(found) != 1 || len(found[0]) != 1 {
			t.Fatalf("case=guard-cache-fill-shape text=%d matches=%d spans=%d", index, len(found), len(found[0]))
		}
		first[index] = found[0]
	}
	calls := kit.detector.callCount()
	if calls == 0 {
		t.Fatal("case=guard-cache-fill-never-read")
	}

	second, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-all-cached-over-bound code=%s", findCode(err))
	}
	if len(second) != len(first) {
		t.Fatalf("case=guard-all-cached-shape matches=%d want=%d", len(second), len(first))
	}
	for index := range first {
		if !reflect.DeepEqual(second[index], first[index]) {
			t.Fatalf("case=guard-all-cached-spans text=%d spans=%d want=%d", index, len(second[index]), len(first[index]))
		}
	}
	if kit.detector.callCount() != calls {
		t.Fatalf("case=guard-all-cached-calls calls=%d want=%d", kit.detector.callCount(), calls)
	}
}

// A none-cached request over the former whole-batch bounds is read in successive
// detector calls, including a single text far over that bound, and produces
// the same spans as reading each text alone. The aggregate is over 1 MiB, so
// this is also the repeatable offline QA for the size-refusal regression.
func TestGuardBackendReadsMoreThanOneCallAndMatchesSingles(t *testing.T) {
	kit := newGuardBackendFixture(t)
	const marker = "synthetic.user@example.com"
	makeText := func(prefix string, size int) string {
		if size <= len(prefix)+len(marker) {
			t.Fatalf("case=guard-test-text-too-small prefix=%s size=%d", prefix, size)
		}
		return prefix + strings.Repeat("x", size-len(prefix)-len(marker)) + marker
	}
	texts := []string{
		makeText("first ", 100<<10),
		makeText("second ", 100<<10),
		makeText("third ", 100<<10),
		makeText("large ", 800<<10),
	}
	total := 0
	for _, text := range texts {
		total += len(text)
	}
	if total < 1<<20 {
		t.Fatalf("case=guard-test-total total=%d", total)
	}
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if at := strings.Index(text, marker); at >= 0 {
			return []guard.Span{{Start: at, End: at + len(marker), Label: "email", Score: 0.95}}, nil
		}
		return nil, nil
	}

	matches, err := kit.find(t, context.Background(), texts)
	if err != nil {
		t.Fatalf("case=guard-over-1mib-refused code=%s", findCode(err))
	}
	if len(matches) != len(texts) {
		t.Fatalf("case=guard-over-1mib-shape matches=%d", len(matches))
	}
	for index, text := range texts {
		if len(matches[index]) != 1 {
			t.Fatalf("case=guard-over-1mib-spans text=%d spans=%d", index, len(matches[index]))
		}
		span := matches[index][0]
		if got := text[span.Start:span.End]; got != marker || span.Label != "private_email" {
			t.Fatalf("case=guard-over-1mib-span text=%d label_len=%d span_len=%d", index, len(span.Label), span.End-span.Start)
		}
		single, err := kit.find(t, context.Background(), []string{text})
		if err != nil {
			t.Fatalf("case=guard-single-refused text=%d code=%s", index, findCode(err))
		}
		if !reflect.DeepEqual(single[0], matches[index]) {
			t.Fatalf("case=guard-batch-single-mismatch text=%d", index)
		}
	}
	if guardFailures(kit.backend) != 0 || *kit.loader != 1 {
		t.Fatalf("case=guard-over-1mib-state failures=%d loads=%d", guardFailures(kit.backend), *kit.loader)
	}
}

// A refusal in a later call keeps the existing request-local behavior: the
// whole request fails with the fixed 413, the model stays loaded, and no crash
// count or backoff starts.
func TestGuardBackendLaterCallRefusalKeepsModelAndNoBackoff(t *testing.T) {
	kit := newGuardBackendFixture(t)
	plain := strings.Repeat("plain agent output\n", (100<<10)/len("plain agent output\n"))
	refusing := strings.Repeat("refuse\n", (100<<10)/len("refuse\n"))
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.Contains(text, "refuse") {
			return nil, guard.ErrTextTooLarge
		}
		return nil, nil
	}

	matches, err := kit.find(t, context.Background(), []string{plain, plain, refusing})
	if matches != nil || findCode(err) != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-later-refusal matches=%d code=%s", len(matches), findCode(err))
	}
	if kit.detector.callCount() == 0 {
		t.Fatal("case=guard-later-refusal-never-read")
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-later-refusal-backoff fails=%d", guardFailures(kit.backend))
	}
	status := kit.backend.Status()
	if !status.Running || status.FailureCount != 0 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-later-refusal-status running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if _, err := kit.find(t, context.Background(), []string{"fine"}); err != nil {
		t.Fatalf("case=guard-later-refusal-next code=%s", findCode(err))
	}
	if status := kit.backend.Status(); status.ErrorCode != "" || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-later-refusal-cleared code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if *kit.loader != 1 {
		t.Fatalf("case=guard-later-refusal-reloaded loads=%d", *kit.loader)
	}
}

// A canceled long request must not publish the pieces it did read into the
// detection cache. The unfinished prefix is retained only in bounded memory, so
// the next identical request resumes at the first unfinished piece instead of
// receiving a partial result or re-reading the completed prefix.
func TestGuardCanceledRequestDoesNotCachePartialResult(t *testing.T) {
	kit := newCachedGuardBackendFixture(t)
	gate := make(chan struct{})
	kit.detector.gate = gate
	text := strings.Repeat("a", 3*guardPieceBytes)
	pieces := planGuardPieces([]string{text}, []int{0})
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=guard-cancel-cache-no-key")
	}
	generation := kit.backend.cache.generationNow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := kit.find(t, ctx, []string{text})
		first <- err
	}()
	waitGuardInference(t, kit.detector)
	cancel()
	close(gate)
	select {
	case err := <-first:
		if got := findCode(err); got != privacy.CodeCanceled {
			t.Fatalf("case=guard-cancel-cache-first code=%s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-cancel-cache-first-stuck")
	}
	waitGuardIdle(t, kit.backend)
	if _, ok := kit.backend.cache.get(key, text, generation); ok {
		t.Fatal("case=guard-cancel-cache-partial-published")
	}
	progress, ok := kit.backend.cache.getGuardProgress(key, text, generation)
	if !ok || progress.read == 0 || progress.read >= len(text) {
		t.Fatalf("case=guard-cancel-cache-progress present=%t read=%d", ok, progress.read)
	}
	before := kit.detector.callCount()
	if _, err := kit.find(t, context.Background(), []string{text}); err != nil {
		t.Fatalf("case=guard-cancel-cache-next code=%s", findCode(err))
	}
	fresh := kit.detector.seenTexts()[before:]
	if len(fresh) == 0 || len(fresh) >= len(pieces) {
		t.Fatalf("case=guard-cancel-cache-reread inputs=%d pieces=%d", len(fresh), len(pieces))
	}
	if fresh[0] != text[pieces[1].start:pieces[1].end] {
		t.Fatal("case=guard-cancel-cache-resume-at-start")
	}
}

// Public Find: a caller cancels while the first piece of a long text is in
// flight. That piece finishes, no later piece starts, and a request already
// queued behind it still completes.
func TestGuardFindCancellationStopsLongTextAndQueuedRequestContinues(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := make(chan struct{})
	kit.detector.gate = gate
	long := strings.Repeat("a", guardPieceBytes) + strings.Repeat("b", 3*guardPieceBytes)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	first := make(chan error, 1)
	go func() {
		_, err := kit.find(t, firstCtx, []string{long})
		first <- err
	}()
	waitGuardInference(t, kit.detector)

	queued := make(chan error, 1)
	go func() {
		_, err := kit.find(t, context.Background(), []string{"queued"})
		queued <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for kit.backend.Status().Waiting != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("case=guard-cancel-queue waiting=%d", kit.backend.Status().Waiting)
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancelFirst()
	close(gate)
	select {
	case err := <-first:
		if got := findCode(err); got != privacy.CodeCanceled {
			t.Fatalf("case=guard-cancel-first code=%s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-cancel-first-stuck")
	}
	select {
	case err := <-queued:
		if err != nil {
			t.Fatalf("case=guard-cancel-queued code=%s", findCode(err))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-cancel-queued-stuck")
	}
	waitGuardIdle(t, kit.backend)
	if calls := kit.detector.callCount(); calls != 2 {
		t.Fatalf("case=guard-cancel-calls calls=%d want=2", calls)
	}
}

// A refusal in a later piece of one long text stops the remaining pieces and
// keeps the existing request-local behavior: fixed 413, model stays loaded,
// no crash count or backoff.
func TestGuardBackendLongTextLaterPieceRefusalKeepsModel(t *testing.T) {
	kit := newGuardBackendFixture(t)
	// A scaled call budget still leaves this long text over two detector calls;
	// the marker sits in the second piece of the first call, so its refusal
	// exercises a later input and must stay request-local.
	kit.detector.budget = guardCallBytes()
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.Contains(text, "REFUSE-LATER") {
			return nil, guard.ErrTextTooLarge
		}
		return nil, nil
	}
	long := strings.Repeat("a", guardPieceBytes) + "REFUSE-LATER" + strings.Repeat("b", guardPieceBytes)
	if len(long) < 2*guardPieceBytes {
		t.Fatalf("case=guard-long-refusal-test-too-short len=%d", len(long))
	}
	if _, err := kit.find(t, context.Background(), []string{long}); findCode(err) != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-long-refusal code=%s", findCode(err))
	}
	if kit.detector.callCount() < 2 {
		t.Fatalf("case=guard-long-refusal-calls calls=%d budget=%d", kit.detector.callCount(), guardCallBytes())
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-long-refusal-backoff fails=%d", guardFailures(kit.backend))
	}
	if status := kit.backend.Status(); !status.Running || status.FailureCount != 0 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-long-refusal-status running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if _, err := kit.find(t, context.Background(), []string{"fine"}); err != nil {
		t.Fatalf("case=guard-long-refusal-next code=%s", findCode(err))
	}
	if *kit.loader != 1 {
		t.Fatalf("case=guard-long-refusal-reloaded loads=%d", *kit.loader)
	}
}

// When the caller ends after one call, the remaining calls must not start: no
// later text reaches the detector, and the worker stops at the call boundary.
func TestGuardStopsBeforeNextCallOnCancel(t *testing.T) {
	kit := newGuardBackendFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const endFirst = "END-OF-FIRST-BATCH"
	secondSeen := false
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.Contains(text, "SECOND-BATCH") {
			secondSeen = true
		}
		if strings.HasSuffix(text, endFirst) {
			cancel()
		}
		return nil, nil
	}
	texts := []string{
		strings.Repeat("a", 100<<10),
		strings.Repeat("b", 100<<10-len(endFirst)) + endFirst,
		strings.Repeat("SECOND-BATCH\n", (100<<10)/len("SECOND-BATCH\n")),
	}

	_, err := kit.find(t, ctx, texts)
	if findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-batch-cancel code=%s", findCode(err))
	}
	waitGuardIdle(t, kit.backend)
	if secondSeen {
		t.Fatal("case=guard-batch-cancel-continued")
	}
}
