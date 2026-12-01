package pii

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

// guardStepGate releases one detector input per token the test sends, so a test
// can observe the exact order in which jobs reach the model and hold a call at a
// chosen boundary.
type guardStepGate struct {
	started chan string
	release chan struct{}

	mu   sync.Mutex
	seen []string
}

func newGuardStepGate() *guardStepGate {
	return &guardStepGate{started: make(chan string, 8192), release: make(chan struct{}, 8192)}
}

func (g *guardStepGate) wait(ctx context.Context, text string) error {
	g.mu.Lock()
	g.seen = append(g.seen, text)
	g.mu.Unlock()
	g.started <- text
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *guardStepGate) next(t *testing.T) string {
	t.Helper()
	select {
	case text := <-g.started:
		return text
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-step-no-call")
		return ""
	}
}

func (g *guardStepGate) allow(count int) {
	for i := 0; i < count; i++ {
		g.release <- struct{}{}
	}
}

func (g *guardStepGate) count(prefix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	total := 0
	for _, text := range g.seen {
		if strings.HasPrefix(text, prefix) {
			total++
		}
	}
	return total
}

func waitGuardWaiting(t *testing.T, backend *GuardBackend, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := backend.Status().Waiting; got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("case=guard-waiting got=%d want=%d", backend.Status().Waiting, want)
}

// The queue orders runnable real jobs by the bytes still to read after the cache
// lookup, and equal bytes keep first-in first-out order.
func TestQueueSelectsShortestRemainingThenFirstIn(t *testing.T) {
	queue := newJobQueue()
	now := time.Unix(0, 0)
	makeJob := func(remaining int64) *findJob {
		job := newFindJob(context.Background(), []string{"x"}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
		job.remainingBytes.Store(remaining)
		return job
	}
	first := makeJob(500)
	small := makeJob(100)
	second := makeJob(500)
	for _, job := range []*findJob{first, small, second} {
		if enqueued, _ := queue.add(job); !enqueued {
			t.Fatal("case=queue-add-refused")
		}
	}
	for index, want := range []*findJob{small, first, second} {
		if got := queue.next(); got != want {
			t.Fatalf("case=queue-order index=%d", index)
		}
	}
	if got := queue.next(); got != nil {
		t.Fatal("case=queue-empty")
	}
}

// Bounded aging: a job that a selection passed over agingEvery times is served
// by the next selection, so a long request keeps moving while shorter work is
// always available.
func TestQueueServesOverdueJobAfterAgingEveryPasses(t *testing.T) {
	queue := newJobQueue()
	now := time.Unix(0, 0)
	short := newFindJob(context.Background(), []string{"s"}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
	short.remainingBytes.Store(10)
	long := newFindJob(context.Background(), []string{"l"}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
	long.remainingBytes.Store(1000)
	for _, job := range []*findJob{short, long} {
		if enqueued, _ := queue.add(job); !enqueued {
			t.Fatal("case=aging-add-refused")
		}
	}
	var served []*findJob
	for index := 0; index < 3*(agingEvery+1); index++ {
		job := queue.next()
		if job == nil {
			t.Fatalf("case=aging-empty index=%d", index)
		}
		served = append(served, job)
		if err := queue.requeue(job); err != nil {
			t.Fatalf("case=aging-requeue code=%s", findCode(err))
		}
	}
	// A job that was passed over agingEvery times is served by the next
	// selection, so the long job is never deferred more than that.
	for index, job := range served {
		aging := (index+1)%(agingEvery+1) == 0
		if aging && job != long {
			t.Fatalf("case=aging-missed index=%d", index)
		}
		if !aging && job != short {
			t.Fatalf("case=aging-short-missed index=%d", index)
		}
	}
}

// A real request always wins over a runnable preview, and a blocked job is
// skipped until its waiting text resolves.
func TestQueuePrefersRealAndSkipsBlocked(t *testing.T) {
	queue := newJobQueue()
	now := time.Unix(0, 0)
	real := newFindJob(context.Background(), []string{"r"}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
	real.remainingBytes.Store(1 << 20)
	waiting := newFindJob(context.Background(), []string{"w"}, privacy.RequestPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
	waiting.remainingBytes.Store(1)
	waiting.blocked.Store(true)
	preview := newFindJob(context.Background(), []string{"p"}, privacy.PreviewPriority, privacy.ModelIdentity{}, 0, queue.nextSequence(), now)
	preview.remainingBytes.Store(1)
	for _, job := range []*findJob{real, waiting, preview} {
		if enqueued, _ := queue.add(job); !enqueued {
			t.Fatal("case=queue-priority-add-refused")
		}
	}
	if got := queue.next(); got != real {
		t.Fatal("case=queue-preview-overtook-real")
	}
	if got := queue.next(); got != preview {
		t.Fatal("case=queue-blocked-not-skipped")
	}
	queue.releaseBlocked()
	if got := queue.next(); got != waiting {
		t.Fatal("case=queue-blocked-not-woken")
	}
}

const guardFairEmail = "fair-queue@example.com"

func guardFairSpans(text string) ([]guard.Span, error) {
	if at := strings.Index(text, guardFairEmail); at >= 0 {
		return []guard.Span{{Start: at, End: at + len(guardFairEmail), Label: "email", Score: 0.95}}, nil
	}
	return nil, nil
}

// The 2026-11-25 shape: one long first scan is in flight, then two requests with
// only a few new bytes arrive. Both small requests complete before the long scan
// gets a second call, so they are answered in one call plus themselves instead of
// waiting out the privacy deadline behind the whole history.
func TestGuardFairQueueSmallRequestsOvertakeLongFirstScan(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans

	long := strings.Repeat("l", 800<<10)
	smallA := "a " + guardFairEmail
	smallB := "bbbb " + guardFairEmail
	outcomes := make(chan error, 3)
	go func() {
		_, err := kit.find(t, context.Background(), []string{long})
		outcomes <- err
	}()
	if got := gate.next(t); !strings.HasPrefix(got, "lll") {
		t.Fatal("case=fair-first-call-not-long")
	}
	go func() {
		_, err := kit.find(t, context.Background(), []string{smallA})
		outcomes <- err
	}()
	go func() {
		_, err := kit.find(t, context.Background(), []string{smallB})
		outcomes <- err
	}()
	// The small requests are admitted while the long call is still in flight.
	waitGuardWaiting(t, kit.backend, 2)

	// Finish the long call. The two small requests are now the shortest remaining
	// work and must be served before another long piece.
	gate.allow(1)
	if got := gate.next(t); got != smallA {
		t.Fatal("case=fair-small-a-not-first")
	}
	gate.allow(1)
	if got := gate.next(t); got != smallB {
		t.Fatal("case=fair-small-b-not-second")
	}
	gate.allow(1)
	for i := 0; i < 2; i++ {
		if err := <-outcomes; err != nil {
			t.Fatalf("case=fair-small-failed index=%d code=%s", i, findCode(err))
		}
	}

	// Let the long scan finish; it must still complete.
	gate.allow(4 * len(long) / guardPieceBytes)
	if err := <-outcomes; err != nil {
		t.Fatalf("case=fair-long-failed code=%s", findCode(err))
	}
}

// Three long scans and five short requests arrive together: every short request
// finishes before the first long one, and every long scan keeps progressing.
func TestGuardFairQueueShortRequestsFinishBeforeLongScans(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans

	outcomes := make(chan error, 9)
	go func() {
		_, err := kit.find(t, context.Background(), []string{"active " + guardFairEmail})
		outcomes <- err
	}()
	if got := gate.next(t); !strings.HasPrefix(got, "active") {
		t.Fatal("case=finish-first-call-not-active")
	}
	shorts := make([]string, 5)
	for index := range shorts {
		shorts[index] = fmt.Sprintf("%s short-%d", strings.Repeat("s", index+1), index)
	}
	longs := []string{
		"L1" + strings.Repeat("1", 100<<10),
		"L2" + strings.Repeat("2", 100<<10),
		"L3" + strings.Repeat("3", 100<<10),
	}
	for _, text := range append(append([]string{}, shorts...), longs...) {
		text := text
		go func() {
			_, err := kit.find(t, context.Background(), []string{text})
			outcomes <- err
		}()
	}
	waitGuardWaiting(t, kit.backend, 8)

	// Release every call. The five short requests are selected first in shortest
	// order; the long scans then share the remaining calls.
	gate.allow(2000)
	var order []string
	for index := 0; index < 5; index++ {
		order = append(order, gate.next(t))
	}
	for index, want := range shorts {
		if order[index] != want {
			t.Fatalf("case=finish-short-order index=%d", index)
		}
	}
	for index := 0; index < 9; index++ {
		if err := <-outcomes; err != nil {
			t.Fatalf("case=finish-failed index=%d code=%s", index, findCode(err))
		}
	}
	if gate.count("L1") == 0 || gate.count("L2") == 0 || gate.count("L3") == 0 {
		t.Fatal("case=finish-long-never-served")
	}
}

// A continuous stream of newly arriving short requests must not starve a long
// scan: a runnable job is served by the selection after it was passed over
// agingEvery times, so the long request is served at least once every
// agingEvery+1 authorizations while the short work never stops arriving.
func TestGuardFairQueueAgesLongScanUnderContinuousSmallStream(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	identity := kit.backend.ArtifactIdentity()
	start := func(text string) <-chan findOutcome {
		return startFind(kit.backend, context.Background(), []string{text}, privacy.RequestPriority, identity)
	}
	long := start(strings.Repeat("m", 3*guardPieceBytes))
	gate.next(t)
	var short []<-chan findOutcome
	// Have at least one new short request waiting at every call boundary.
	for i := 1; i <= 2*(agingEvery+1); i++ {
		// The last short request is still waiting during the aged turn.
		if i != agingEvery+2 {
			short = append(short, start(fmt.Sprintf("small-%03d", i)))
			waiting := 2 // the long scan and the newly queued short request
			if i == 1 {
				waiting = 1 // the long scan is active, not queued yet
			}
			waitGuardWaiting(t, kit.backend, waiting)
		}
		gate.allow(1)
		if gotLong := strings.HasPrefix(gate.next(t), "m"); gotLong != (i%(agingEvery+1) == 0) {
			t.Fatalf("case=aging-wrong-turn turn=%d long=%t", i, gotLong)
		}
	}
	gate.allow(8)
	for _, call := range append(short, long) {
		if got := waitFind(t, call); got.err != nil {
			t.Fatalf("case=aging-failed code=%s", findCode(got.err))
		}
	}
}

func TestGuardKeepsProgressWhenRequeuedScanTimesOut(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newCachedGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans
	ctx := newGuardProgressDeadlineContext()
	start := func(ctx context.Context, texts ...string) <-chan findOutcome {
		return startFind(kit.backend, ctx, texts, privacy.RequestPriority, kit.backend.ArtifactIdentity())
	}
	read := "completed " + guardFairEmail
	unread := strings.Repeat("z", 2*guardPieceBytes)
	long := start(ctx, read, unread)
	if got := gate.next(t); got != read {
		t.Fatal("case=timed-out-progress-first-call")
	}
	short := start(context.Background(), "short interloper")
	waitGuardWaiting(t, kit.backend, 1)
	gate.allow(1)
	if got := gate.next(t); got != "short interloper" {
		t.Fatal("case=timed-out-progress-not-requeued")
	}
	ctx.expire()
	if got := waitFind(t, long); findCode(got.err) != privacy.CodeTimeout || got.result.Matches != nil {
		t.Fatalf("case=timed-out-progress-code %s", findCode(got.err))
	}
	retry := start(context.Background(), read, unread)
	gate.allow(8)
	if got := waitFind(t, short); got.err != nil {
		t.Fatalf("case=timed-out-progress-short code=%s", findCode(got.err))
	}
	if got := waitFind(t, retry); got.err != nil || len(got.result.Matches) != 2 || len(got.result.Matches[0]) != 1 {
		t.Fatalf("case=timed-out-progress-retry code=%s", findCode(got.err))
	}
	if calls := gate.count("completed"); calls != 1 {
		t.Fatalf("case=timed-out-progress-lost calls=%d", calls)
	}
}

// Two concurrent requests carrying the same uncached text reach the model once;
// the second adopts the first's fully read result.
func TestGuardCoalescesIdenticalUncachedText(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans

	text := strings.Repeat("c", 3*guardPieceBytes) + guardFairEmail
	first := make(chan [][]privacy.Found, 1)
	firstErr := make(chan error, 1)
	go func() {
		matches, err := kit.find(t, context.Background(), []string{text})
		first <- matches
		firstErr <- err
	}()
	if got := gate.next(t); !strings.HasPrefix(got, "ccc") {
		t.Fatal("case=coalesce-first-call")
	}
	gate.allow(1)
	if got := gate.next(t); !strings.HasPrefix(got, "ccc") {
		t.Fatal("case=coalesce-second-call")
	}
	second := make(chan [][]privacy.Found, 1)
	secondErr := make(chan error, 1)
	go func() {
		matches, err := kit.find(t, context.Background(), []string{text})
		second <- matches
		secondErr <- err
	}()
	// The owner is inside its second call, so the count is exactly the queued
	// waiter and not the owner between two calls.
	waitGuardWaiting(t, kit.backend, 1)

	gate.allow(len(text)/guardPieceBytes + 4)
	if err := <-firstErr; err != nil {
		t.Fatalf("case=coalesce-first code=%s", findCode(err))
	}
	if err := <-secondErr; err != nil {
		t.Fatalf("case=coalesce-second code=%s", findCode(err))
	}
	if got := gate.count("ccc"); got != 4 {
		t.Fatalf("case=coalesce-reread inputs=%d want=4", got)
	}
	firstMatches, secondMatches := <-first, <-second
	if len(firstMatches) != 1 || len(secondMatches) != 1 {
		t.Fatal("case=coalesce-shape")
	}
	if len(firstMatches[0]) != 1 || len(secondMatches[0]) != 1 {
		t.Fatal("case=coalesce-span")
	}
	if firstMatches[0][0] != secondMatches[0][0] {
		t.Fatal("case=coalesce-mismatch")
	}
}

// When the owner of an identical text is canceled mid-scan, its waiter does not
// inherit that failure: it scans the text itself and succeeds.
func TestGuardCoalescedWaiterRetriesAfterOwnerCancel(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans

	text := strings.Repeat("d", 3*guardPieceBytes) + guardFairEmail
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstErr := make(chan error, 1)
	go func() {
		_, err := kit.find(t, ctx, []string{text})
		firstErr <- err
	}()
	if got := gate.next(t); !strings.HasPrefix(got, "ddd") {
		t.Fatal("case=retry-first-call")
	}
	second := make(chan [][]privacy.Found, 1)
	secondErr := make(chan error, 1)
	go func() {
		matches, err := kit.find(t, context.Background(), []string{text})
		second <- matches
		secondErr <- err
	}()
	waitGuardWaiting(t, kit.backend, 1)

	// Two calls of the owner complete, then it is canceled at the boundary.
	gate.allow(1)
	if got := gate.next(t); !strings.HasPrefix(got, "ddd") {
		t.Fatal("case=retry-second-call")
	}
	cancel()
	gate.allow(1)
	if got := findCode(<-firstErr); got != privacy.CodeCanceled {
		t.Fatalf("case=retry-owner-code=%s", got)
	}
	// The waiter now reads every piece itself and succeeds.
	gate.allow(8)
	if err := <-secondErr; err != nil {
		t.Fatalf("case=retry-waiter code=%s", findCode(err))
	}
	matches := <-second
	if len(matches) != 1 || len(matches[0]) != 1 {
		t.Fatal("case=retry-waiter-span")
	}
}

// Waiting behind the same two texts in opposite orders must never create a
// claim cycle. Neither job owns bytes merely because it was queued first.
func TestGuardCoalescesCrossedTextsWithoutStalling(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	x := strings.Repeat("x", 2*guardPieceBytes)
	y := strings.Repeat("y", 2*guardPieceBytes)
	start := func(texts ...string) <-chan findOutcome {
		return startFind(kit.backend, context.Background(), texts, privacy.RequestPriority, kit.backend.ArtifactIdentity())
	}
	first := start(x, y)
	gate.next(t)
	second := start(y, x)
	waitGuardWaiting(t, kit.backend, 1)
	gate.allow(12)
	for _, call := range []<-chan findOutcome{first, second} {
		if got := waitFind(t, call); got.err != nil || len(got.result.Matches) != 2 {
			t.Fatalf("case=crossed-texts code=%s matches=%d", findCode(got.err), len(got.result.Matches))
		}
	}
	if calls := kit.detector.callCount(); calls != 6 {
		t.Fatalf("case=crossed-texts-reread got=%d want=6", calls)
	}
}

func TestGuardCoalescedWaiterRetriesAfterDetectorFailure(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if kit.detector.callCount() == 1 {
			return []guard.Span{{Start: -1, End: 3, Label: "email", Score: 1}}, nil
		}
		return guardFairSpans(text)
	}
	start := func() <-chan findOutcome {
		return startFind(kit.backend, context.Background(), []string{guardFairEmail}, privacy.RequestPriority, kit.backend.ArtifactIdentity())
	}
	first := start()
	gate.next(t)
	second := start()
	waitGuardWaiting(t, kit.backend, 1)
	gate.allow(2)
	if got := waitFind(t, first); got.err == nil {
		t.Fatal("case=invalid-owner-result-accepted")
	}
	if got := waitFind(t, second); got.err != nil || len(got.result.Matches) != 1 || len(got.result.Matches[0]) != 1 {
		t.Fatalf("case=detector-failure-inherited code=%s", findCode(got.err))
	}
	if got := gate.count(guardFairEmail); got != 2 {
		t.Fatalf("case=waiter-did-not-rescan calls=%d", got)
	}
}

// If a preview has not started scanning a text, it cannot hold up a real
// request for the same text or make the preview jump the real queue.
func TestGuardQueuedPreviewDoesNotOwnRealRequestText(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	identity := kit.backend.ArtifactIdentity()
	start := func(priority privacy.Priority, texts ...string) <-chan findOutcome {
		return startFind(kit.backend, context.Background(), texts, priority, identity)
	}
	active := start(privacy.RequestPriority, "active")
	gate.next(t)
	preview := start(privacy.PreviewPriority, "preview-only", "shared")
	waitGuardWaiting(t, kit.backend, 1)
	request := start(privacy.RequestPriority, "shared")
	waitGuardWaiting(t, kit.backend, 2)
	gate.allow(1)
	if got := gate.next(t); got != "shared" {
		t.Fatal("case=preview-jumped-real")
	}
	gate.allow(4)
	for _, call := range []<-chan findOutcome{active, request, preview} {
		if got := waitFind(t, call); got.err != nil {
			t.Fatalf("case=preview-coalescing code=%s", findCode(got.err))
		}
	}
	if calls := gate.count("shared"); calls != 1 {
		t.Fatalf("case=preview-repeated-text calls=%d", calls)
	}
}

// A durable policy change releases this detector's waiting real requests with the
// existing retryable timeout before they ever reach the model, lets the in-flight
// scan finish only its current call, keeps every fully read text in the cache,
// and never revokes a draft preview. Switching away and back cannot resurrect the
// released request.
func TestGuardReleasesQueueAtPolicySwitch(t *testing.T) {
	kit := newCachedGuardBackendFixture(t)
	identity := kit.backend.ArtifactIdentity()
	other := PinnedManifest().Identity()
	kit.backend.AdoptPolicy(identity, 1)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans

	kit.backend.mu.Lock()
	beforeSwitch := kit.backend.policyEpoch
	kit.backend.mu.Unlock()
	key, keyOK := kit.backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=switch-no-cache-key")
	}
	generation := kit.backend.cache.generationNow()
	short := "short-complete " + guardFairEmail
	long := strings.Repeat("x", 4*guardPieceBytes)
	inFlight := make(chan findOutcomeGuard, 1)
	go func() {
		matches, err := kit.find(t, context.Background(), []string{short, long})
		inFlight <- findOutcomeGuard{matches: matches, err: err}
	}()
	if got := gate.next(t); got != short {
		t.Fatal("case=switch-first-call")
	}
	gate.allow(1)
	if got := gate.next(t); !strings.HasPrefix(got, "xxx") {
		t.Fatal("case=switch-second-call")
	}

	previewText := "preview draft " + guardFairEmail
	preview := make(chan findOutcomeGuard, 1)
	go func() {
		result, err := kit.backend.Find(context.Background(), []string{previewText}, privacy.PreviewPriority, identity)
		preview <- findOutcomeGuard{matches: result.Matches, err: err}
	}()
	queued := make(chan findOutcomeGuard, 1)
	go func() {
		matches, err := kit.find(t, context.Background(), []string{"queued real " + guardFairEmail})
		queued <- findOutcomeGuard{matches: matches, err: err}
	}()
	waitGuardWaiting(t, kit.backend, 2)

	kit.backend.AdoptPolicy(other, 2)
	select {
	case got := <-queued:
		if findCode(got.err) != privacy.CodeTimeout || got.matches != nil {
			t.Fatalf("case=switch-queued code=%s matches=%d", findCode(got.err), len(got.matches))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("case=switch-queued-blocked")
	}

	gate.allow(1)
	got := <-inFlight
	if findCode(got.err) != privacy.CodeTimeout || got.matches != nil {
		t.Fatalf("case=switch-inflight code=%s matches=%d", findCode(got.err), len(got.matches))
	}
	if _, ok := kit.backend.cache.get(key, short, generation); !ok {
		t.Fatal("case=switch-completed-text-lost")
	}
	if _, ok := kit.backend.cache.get(key, long, generation); ok {
		t.Fatal("case=switch-partial-text-cached")
	}

	// The preview is not revoked by a live-policy change.
	if got := gate.next(t); got != previewText {
		t.Fatal("case=switch-preview-not-run")
	}
	gate.allow(1)
	if got := <-preview; got.err != nil || len(got.matches) != 1 || len(got.matches[0]) != 1 {
		t.Fatalf("case=switch-preview code=%s matches=%d", findCode(got.err), len(got.matches))
	}
	if gate.count("queued real") != 0 {
		t.Fatal("case=switch-queued-reached-model")
	}

	// A request admitted before the away switch keeps its old epoch, so switching
	// back to the same detector cannot resurrect it.
	kit.backend.AdoptPolicy(identity, 3)
	kit.backend.mu.Lock()
	epoch := kit.backend.policyEpoch
	stale := kit.backend.admitPolicyLocked(privacy.RequestPriority, identity, beforeSwitch)
	current := kit.backend.admitPolicyLocked(privacy.RequestPriority, identity, epoch)
	kit.backend.mu.Unlock()
	if stale {
		t.Fatal("case=switch-stale-request-admitted")
	}
	if !current {
		t.Fatal("case=switch-current-request-refused")
	}
}

type findOutcomeGuard struct {
	matches [][]privacy.Found
	err     error
}

// The privacy-filter detector releases its waiting real requests at a durable
// policy change with the existing retryable timeout and never issues another
// call. The retry scans the text with an unfinished context view, not the
// text that was complete after the primary pass.
func TestBackendReleasesQueueAtPolicySwitch(t *testing.T) {
	fixture := newBackendFixture(t, "gate")
	fixture.keys.set([]byte(strings.Repeat("p", 32)))
	backend := fixture.open(t, true)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()
	other := pinnedGuardManifest().Identity()
	backend.AdoptPolicy(identity, 1)
	key, keyOK := backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=pf-switch-no-cache-key")
	}
	generation := backend.cache.generationNow()

	plain := strings.Repeat("a", 3*batchChunkBytes)
	needsViews := "Synthetic Name standalone_identifier"
	texts := []string{plain, needsViews}
	first := startFind(backend, context.Background(), texts, privacy.RequestPriority, identity)
	fixture.waitBatches(t, 1)
	second := startFind(backend, context.Background(), []string{"queued small"}, privacy.RequestPriority, identity)
	waitWaiting(t, backend, 1)

	backend.AdoptPolicy(other, 2)
	select {
	case got := <-second:
		if findCode(got.err) != privacy.CodeTimeout || got.result.Matches != nil {
			t.Fatalf("case=pf-switch-queued code=%s matches=%d", findCode(got.err), len(got.result.Matches))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("case=pf-switch-queued-blocked")
	}

	fixture.releaseGate(t)
	got := waitFind(t, first)
	if findCode(got.err) != privacy.CodeTimeout || got.result.Matches != nil {
		t.Fatalf("case=pf-switch-inflight code=%s matches=%d", findCode(got.err), len(got.result.Matches))
	}
	if calls := fixture.batchCount(t); calls != 1 {
		t.Fatalf("case=pf-switch-extra-call count=%d", calls)
	}
	if _, ok := backend.cache.get(key, plain, generation); !ok {
		t.Fatal("case=pf-switch-completed-text-lost")
	}
	if _, ok := backend.cache.get(key, needsViews, generation); ok {
		t.Fatal("case=pf-switch-partial-text-cached")
	}

	// Switching back to this detector admits a retry, which scans again and
	// completes.
	backend.AdoptPolicy(identity, 3)
	got = waitFind(t, startFind(backend, context.Background(), texts, privacy.RequestPriority, identity))
	if got.err != nil {
		t.Fatalf("case=pf-switch-retry code=%s", findCode(got.err))
	}
	if len(got.result.Matches) != 2 {
		t.Fatalf("case=pf-switch-retry-shape matches=%d", len(got.result.Matches))
	}
	if calls := fixture.batchCount(t); calls != 3 {
		t.Fatalf("case=pf-switch-retry-calls count=%d", calls)
	}
}
