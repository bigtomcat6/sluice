package pii

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

// newGuardBackendEpochFixture opens the guard fixture with an explicit published
// selection epoch and, when asked, the same synthetic cache key as the existing
// cached fixture.
func newGuardBackendEpochFixture(t *testing.T, cached bool, policyEpoch func() uint64) *guardFixtureKit {
	t.Helper()
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)

	detector := &fakeGuardDetector{}
	loaderCalls := 0
	deps := GuardDeps{PolicyEpoch: policyEpoch}
	if cached {
		keys := &keyHolder{}
		keys.set([]byte("guard-synthetic-session-key-material"))
		deps.CacheKey = keys.get
	}
	backend, err := newGuardBackend(context.Background(), f.state, deps, f.manifest,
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

// A warm cache is not an exemption from the detector-selection fence. A request
// that froze an epoch before the policy switched away and back is released with
// the retryable timeout instead of adopting a result from the retired selection.
func TestGuardWarmCacheHonoursFrozenSelectionEpoch(t *testing.T) {
	var epoch atomic.Uint64
	epoch.Store(1)
	kit := newGuardBackendEpochFixture(t, true, epoch.Load)
	kit.detector.spans = guardFairSpans
	identity := kit.backend.ArtifactIdentity()
	other := PinnedManifest().Identity()
	kit.backend.AdoptPolicy(identity, 1)

	text := "cached " + guardFairEmail
	frozen := privacy.WithDetectorEpoch(context.Background(), 1)
	if matches, err := kit.find(t, frozen, []string{text}); err != nil || len(matches) != 1 || len(matches[0]) != 1 {
		t.Fatalf("case=epoch-cache-prime code=%s matches=%d", findCode(err), len(matches))
	}
	if calls := kit.detector.callCount(); calls != 1 {
		t.Fatalf("case=epoch-cache-prime-calls calls=%d", calls)
	}

	// Guard -> Privacy Filter -> Guard, with the epoch advancing at both
	// transitions, so the old epoch is stale even though the selection is the
	// same identity again.
	epoch.Store(2)
	kit.backend.AdoptPolicy(other, 2)
	epoch.Store(3)
	kit.backend.AdoptPolicy(identity, 3)

	if _, err := kit.find(t, frozen, []string{text}); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=epoch-warm-cache-stale code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != 1 {
		t.Fatalf("case=epoch-warm-cache-called-model calls=%d", calls)
	}

	current := privacy.WithDetectorEpoch(context.Background(), 3)
	matches, err := kit.find(t, current, []string{text})
	if err != nil || len(matches) != 1 || len(matches[0]) != 1 {
		t.Fatalf("case=epoch-warm-cache-current code=%s matches=%d", findCode(err), len(matches))
	}
	if calls := kit.detector.callCount(); calls != 1 {
		t.Fatalf("case=epoch-warm-cache-current-reread calls=%d", calls)
	}
}

// A request that was frozen before Guard -> Privacy Filter -> Guard cannot be
// admitted late under the final epoch. It is released before any detector call.
func TestGuardLateAdmissionHonoursFrozenSelectionEpoch(t *testing.T) {
	var epoch atomic.Uint64
	epoch.Store(1)
	kit := newGuardBackendEpochFixture(t, false, epoch.Load)
	kit.detector.spans = guardFairSpans
	identity := kit.backend.ArtifactIdentity()
	other := PinnedManifest().Identity()
	kit.backend.AdoptPolicy(identity, 1)

	frozen := privacy.WithDetectorEpoch(context.Background(), 1)
	text := "late " + guardFairEmail
	epoch.Store(2)
	kit.backend.AdoptPolicy(other, 2)
	epoch.Store(3)
	kit.backend.AdoptPolicy(identity, 3)

	if _, err := kit.find(t, frozen, []string{text}); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=epoch-late-stale code=%s", findCode(err))
	}
	if calls := kit.detector.callCount(); calls != 0 {
		t.Fatalf("case=epoch-late-called-model calls=%d", calls)
	}

	matches, err := kit.find(t, privacy.WithDetectorEpoch(context.Background(), 3), []string{text})
	if err != nil || len(matches) != 1 || len(matches[0]) != 1 {
		t.Fatalf("case=epoch-late-current code=%s matches=%d", findCode(err), len(matches))
	}
}

// A direct warm-cache call (no request epoch) must still observe the detector's
// adopted policy. Before the freeze epoch, the cache early return ran before the
// policy check, so a retired detector answered from its cache after a switch.
func TestWarmCacheDoesNotBypassAdoptedPolicy(t *testing.T) {
	t.Run("privacy filter", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("w", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		other := pinnedGuardManifest().Identity()
		backend.AdoptPolicy(identity, 1)
		text := "hi Alice"
		if got, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity); err != nil || len(got.Matches) != 1 {
			t.Fatalf("case=pf-adopted-cache-prime code=%s", findCode(err))
		}
		primed := fixture.batchCount(t)
		backend.AdoptPolicy(other, 2)
		if _, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity); findCode(err) != privacy.CodeTimeout {
			t.Fatalf("case=pf-adopted-cache-stale code=%s", findCode(err))
		}
		if got := fixture.batchCount(t); got != primed {
			t.Fatalf("case=pf-adopted-cache-reread count=%d want=%d", got, primed)
		}
	})

	t.Run("guard", func(t *testing.T) {
		kit := newCachedGuardBackendFixture(t)
		kit.detector.spans = guardFairSpans
		identity := kit.backend.ArtifactIdentity()
		other := PinnedManifest().Identity()
		kit.backend.AdoptPolicy(identity, 1)
		text := "cached " + guardFairEmail
		if matches, err := kit.find(t, context.Background(), []string{text}); err != nil || len(matches) != 1 || len(matches[0]) != 1 {
			t.Fatalf("case=guard-adopted-cache-prime code=%s", findCode(err))
		}
		primed := kit.detector.callCount()
		kit.backend.AdoptPolicy(other, 2)
		if _, err := kit.find(t, context.Background(), []string{text}); findCode(err) != privacy.CodeTimeout {
			t.Fatalf("case=guard-adopted-cache-stale code=%s", findCode(err))
		}
		if got := kit.detector.callCount(); got != primed {
			t.Fatalf("case=guard-adopted-cache-reread count=%d want=%d", got, primed)
		}
	})
}

// A request frozen from the newest published snapshot is admitted even before
// this detector's adoption callback runs, while a request frozen from the
// previous epoch is fenced. The shared repository epoch, not the local callback
// order, decides.
func TestSelectionEpochFencesBeforeAdoptionCallback(t *testing.T) {
	var epoch atomic.Uint64
	epoch.Store(2)
	fixture := newBackendFixture(t, "ok")
	backend := fixture.openWithPolicyEpoch(t, false, epoch.Load)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()

	if _, err := backend.Find(privacy.WithDetectorEpoch(context.Background(), 1), []string{"stale Alice"}, privacy.RequestPriority, identity); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=epoch-pre-adopt-stale code=%s", findCode(err))
	}
	if _, err := backend.Find(privacy.WithDetectorEpoch(context.Background(), 2), []string{"current Alice"}, privacy.RequestPriority, identity); err != nil {
		t.Fatalf("case=epoch-pre-adopt-current code=%s", findCode(err))
	}
}

// The Privacy Filter has the same frozen-epoch fence at its warm cache and at
// late admission.
func TestBackendSelectionEpochFencesWarmCacheAndLateAdmission(t *testing.T) {
	var epoch atomic.Uint64
	epoch.Store(1)
	fixture := newBackendFixture(t, "ok")
	fixture.keys.set([]byte(strings.Repeat("e", 32)))
	backend := fixture.openWithPolicyEpoch(t, true, epoch.Load)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()
	other := pinnedGuardManifest().Identity()
	backend.AdoptPolicy(identity, 1)

	text := "hi Alice"
	frozen := privacy.WithDetectorEpoch(context.Background(), 1)
	if got, err := backend.Find(frozen, []string{text}, privacy.RequestPriority, identity); err != nil || len(got.Matches) != 1 {
		t.Fatalf("case=pf-epoch-cache-prime code=%s matches=%d", findCode(err), len(got.Matches))
	}
	primed := fixture.batchCount(t)

	epoch.Store(2)
	backend.AdoptPolicy(other, 2)
	epoch.Store(3)
	backend.AdoptPolicy(identity, 3)

	if _, err := backend.Find(frozen, []string{text}, privacy.RequestPriority, identity); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=pf-epoch-warm-cache-stale code=%s", findCode(err))
	}
	if got := fixture.batchCount(t); got != primed {
		t.Fatalf("case=pf-epoch-warm-cache-reread count=%d want=%d", got, primed)
	}
	if got, err := backend.Find(privacy.WithDetectorEpoch(context.Background(), 3), []string{text}, privacy.RequestPriority, identity); err != nil || len(got.Matches) != 1 {
		t.Fatalf("case=pf-epoch-warm-cache-current code=%s", findCode(err))
	}
	if got := fixture.batchCount(t); got != primed {
		t.Fatalf("case=pf-epoch-warm-cache-current-reread count=%d want=%d", got, primed)
	}

	// Late admission after Guard -> Privacy Filter -> Guard: a request frozen at
	// epoch one must not start a call under epoch three.
	fresh := backend.ArtifactIdentity()
	lateText := "late Alice"
	if _, err := backend.Find(frozen, []string{lateText}, privacy.RequestPriority, fresh); findCode(err) != privacy.CodeTimeout {
		t.Fatalf("case=pf-epoch-late-stale code=%s", findCode(err))
	}
	if _, err := backend.Find(privacy.WithDetectorEpoch(context.Background(), 3), []string{lateText}, privacy.RequestPriority, fresh); err != nil {
		t.Fatalf("case=pf-epoch-late-current code=%s", findCode(err))
	}
}

// A Privacy Filter job that is dequeued after every text became cached must use
// the same policy boundary as the normal completion. A publication that lands
// between the worker's last switch check and the completion still releases it
// instead of returning a result from the old selection.
func TestBackendDequeuedCacheCompletionFencesSelectionRace(t *testing.T) {
	fixture := newBackendFixture(t, "ok")
	fixture.keys.set([]byte(strings.Repeat("r", 32)))
	var calls atomic.Int64
	// The first check sees the frozen epoch; the completion check observes the
	// publication that landed in between.
	epoch := func() uint64 {
		if calls.Add(1) == 1 {
			return 1
		}
		return 2
	}
	backend := fixture.openWithPolicyEpoch(t, true, epoch)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()
	text := "hi Alice"
	key, keyOK := backend.cacheKeyFor()
	if !keyOK {
		t.Fatal("case=pf-epoch-dequeue-no-cache-key")
	}
	generation := backend.cache.generationNow()
	backend.cache.put(key, text, nil, generation)

	job := newFindJob(context.Background(), []string{text}, privacy.RequestPriority, identity, 1, backend.queue.nextSequence(), backend.now())
	job.admit(generation)
	backend.runJob(job)
	select {
	case outcome := <-job.done:
		if findCode(outcome.err) != privacy.CodeTimeout || outcome.matches != nil {
			t.Fatalf("case=pf-epoch-dequeue code=%s matches=%d", findCode(outcome.err), len(outcome.matches))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("case=pf-epoch-dequeue-blocked")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("case=pf-epoch-dequeue-checks checks=%d", got)
	}
}

// A durable policy change notifies every waiting caller before running any
// detached job's claim cleanup.
func TestFailJobsNotifiesAllBeforeCleanup(t *testing.T) {
	release := make(chan struct{})
	cleanup := make(chan struct{}, 2)
	makeJob := func() *findJob {
		job := newFindJob(context.Background(), []string{"text"}, privacy.RequestPriority, privacy.ModelIdentity{}, 1, 1, time.Unix(0, 0))
		job.setAbandon(func() {
			cleanup <- struct{}{}
			<-release
		})
		return job
	}
	jobs := []*findJob{makeJob(), makeJob()}
	finished := make(chan struct{})
	go func() {
		failJobs(jobs, errPolicySwitched, time.Unix(1, 0))
		close(finished)
	}()
	for index, job := range jobs {
		select {
		case outcome := <-job.done:
			if findCode(outcome.err) != privacy.CodeTimeout {
				t.Fatalf("case=fail-all-notify index=%d code=%s", index, findCode(outcome.err))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("case=fail-all-notify-blocked index=%d", index)
		}
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("case=fail-all-cleanup-blocked")
	}
	if got := len(cleanup); got != len(jobs) {
		t.Fatalf("case=fail-all-cleanup count=%d want=%d", got, len(jobs))
	}
}

func TestGuardRequeuedProgressIsVisibleToImmediateSwitchRetry(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newCachedGuardBackendFixture(t)
	b := kit.backend
	gate := newGuardStepGate()
	kit.detector.wait, kit.detector.spans = gate.wait, guardFairSpans
	identity := b.ArtifactIdentity()
	b.AdoptPolicy(identity, 1)
	ctx := privacy.WithDetectorEpoch(context.Background(), 1)
	complete := "completed " + guardFairEmail
	incomplete := strings.Repeat("x", 3*guardPieceBytes)
	long := startFind(b, ctx, []string{complete, incomplete}, privacy.RequestPriority, identity)
	if gate.next(t) != complete {
		t.Fatal("expected the long request's first text")
	}

	// Pause the post-notification release ahead of the requeued job. A retry
	// must see that job's progress even if this cleanup has not returned.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	cleanupStarted, allowCleanup := make(chan struct{}), make(chan struct{})
	sentry := newFindJob(stopped, nil, privacy.RequestPriority, identity, 1, b.queue.nextSequence(), b.now())
	sentry.setAbandon(func() {
		close(cleanupStarted)
		<-allowCleanup
	})
	if enqueued, _ := b.queue.add(sentry); !enqueued {
		t.Fatal("could not queue cleanup barrier")
	}
	active := startFind(b, ctx, []string{"short active request"}, privacy.RequestPriority, identity)
	waitGuardWaiting(t, b, 2)
	gate.allow(1)
	if gate.next(t) != "short active request" {
		t.Fatal("long request did not requeue after its completed text")
	}
	adopted := make(chan struct{})
	go func() {
		b.AdoptPolicy(PinnedManifest().Identity(), 2)
		close(adopted)
	}()
	defer func() {
		close(allowCleanup)
		select {
		case <-adopted:
		case <-time.After(5 * time.Second):
			t.Error("switch cleanup did not finish")
		}
	}()
	select {
	case <-cleanupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("switch did not reach post-notification cleanup")
	}
	if got := waitFind(t, long); findCode(got.err) != privacy.CodeTimeout {
		t.Fatalf("retired job returned %s", findCode(got.err))
	}
	// This is the alternate-cache lookup that #221 performs on retry. It
	// must work without waiting for the old detector or asking it to scan.
	cached, err := b.FindCached(context.Background(), []string{complete, incomplete}, identity)
	if err != nil || len(cached.Hits) != 2 || !cached.Hits[0] || cached.Hits[1] || len(cached.Matches[0]) != 1 {
		t.Fatalf("case=immediate-retry-cache hits_len=%d code=%s", len(cached.Hits), findCode(err))
	}
	if kit.detector.callCount() != 2 {
		t.Fatal("switched request made an extra detector call")
	}
	gate.allow(1)
	if got := waitFind(t, active); findCode(got.err) != privacy.CodeTimeout {
		t.Fatalf("in-flight job returned %s", findCode(got.err))
	}
}

// A preview that owns a text a queued real request needs must not be starved by
// unrelated real traffic. It competes in the real selection and ages only while
// the real request is actually blocked behind it.
func TestGuardPreviewOwningRealTextInheritsRealPriority(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	kit.detector.spans = guardFairSpans
	identity := kit.backend.ArtifactIdentity()
	start := func(priority privacy.Priority, texts ...string) <-chan findOutcome {
		return startFind(kit.backend, context.Background(), texts, priority, identity)
	}

	shared := strings.Repeat("p", 3*guardPieceBytes)
	preview := start(privacy.PreviewPriority, shared)
	if got := gate.next(t); !strings.HasPrefix(got, "ppp") {
		t.Fatal("case=preview-promote-first-call")
	}
	real := start(privacy.RequestPriority, shared)
	waitGuardWaiting(t, kit.backend, 1)

	const unrelated = agingEvery + 3
	outcomes := make([]<-chan findOutcome, 0, unrelated)
	for i := 0; i < unrelated; i++ {
		outcomes = append(outcomes, start(privacy.RequestPriority, "small-"+string(rune('a'+i))))
	}
	waitGuardWaiting(t, kit.backend, 1+unrelated)

	// Release the preview's first call. With unrelated real work queued, the
	// preview is passed over exactly agingEvery times before its aged turn.
	gate.allow(1)
	for i := 0; i < agingEvery; i++ {
		if got := gate.next(t); strings.HasPrefix(got, "ppp") {
			t.Fatalf("case=preview-promote-too-early index=%d", i)
		}
		gate.allow(1)
	}
	if got := gate.next(t); !strings.HasPrefix(got, "ppp") {
		t.Fatalf("case=preview-promote-not-aged prefix_len=%d", min(len(got), 5))
	}

	gate.allow(64)
	for index, outcome := range append(outcomes, preview, real) {
		if got := waitFind(t, outcome); got.err != nil {
			t.Fatalf("case=preview-promote-failed index=%d code=%s", index, findCode(got.err))
		}
	}
}

// A policy callback detaches only requests that froze an older selection epoch.
// A request that froze the new snapshot during the publication window keeps its
// place, and a draft preview is never detached.
func TestQueueDetachesOnlyOlderSelectionEpochs(t *testing.T) {
	queue := newJobQueue()
	now := time.Unix(0, 0)
	old := newFindJob(context.Background(), []string{"old"}, privacy.RequestPriority, privacy.ModelIdentity{}, 1, queue.nextSequence(), now)
	newer := newFindJob(context.Background(), []string{"new"}, privacy.RequestPriority, privacy.ModelIdentity{}, 2, queue.nextSequence(), now)
	preview := newFindJob(context.Background(), []string{"preview"}, privacy.PreviewPriority, privacy.ModelIdentity{}, 1, queue.nextSequence(), now)
	for _, job := range []*findJob{old, newer, preview} {
		if enqueued, _ := queue.add(job); !enqueued {
			t.Fatal("case=detach-add-refused")
		}
	}
	stale := queue.detachStale(2)
	if len(stale) != 1 || stale[0] != old {
		t.Fatalf("case=detach-wrong-jobs count=%d", len(stale))
	}
	if requests, previews := queue.counts(); requests != 1 || previews != 1 {
		t.Fatalf("case=detach-left requests=%d previews=%d", requests, previews)
	}
	if got := queue.next(); got != newer {
		t.Fatal("case=detach-newer-not-kept")
	}
}

// A queued follower whose first planned call would be a large unrelated text
// still recovers the shared text whose owner crashed. The ordinary backoff keeps
// governing the unrelated text afterwards.
func TestGuardRecoversFailedSharedTextBeforeUnrelatedLargeText(t *testing.T) {
	pinGuardCallBudget(t, guardPieceBytes)
	kit := newGuardBackendFixture(t)
	gate := newGuardStepGate()
	kit.detector.wait = gate.wait
	var calls atomic.Int64
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if calls.Add(1) == 1 {
			return []guard.Span{{Start: -1, End: 3, Label: "email", Score: 1}}, nil
		}
		return guardFairSpans(text)
	}
	var now atomic.Int64
	now.Store(time.Unix(1700000000, 0).UnixNano())
	kit.backend.now = func() time.Time { return time.Unix(0, now.Load()) }

	shared := strings.Repeat("x", 3*guardPieceBytes)
	unrelated := strings.Repeat("y", 2*guardPieceBytes)
	owner := startFind(kit.backend, context.Background(), []string{shared}, privacy.RequestPriority, kit.backend.ArtifactIdentity())
	if got := gate.next(t); !strings.HasPrefix(got, "xxx") {
		t.Fatal("case=recovery-owner-first-call")
	}
	follower := startFind(kit.backend, context.Background(), []string{unrelated, shared}, privacy.RequestPriority, kit.backend.ArtifactIdentity())
	waitGuardWaiting(t, kit.backend, 1)

	// The owner crashes on its first read; the shared claim is marked failed.
	gate.allow(1)
	if got := waitFind(t, owner); got.err == nil {
		t.Fatal("case=recovery-owner-did-not-fail")
	}

	// The follower's ordinary first call would be the large unrelated text, so
	// recovery must explicitly pick the shared text instead. That single call
	// reads only the shared text; the unrelated text is not smuggled into it.
	gate.allow(1)
	if got := gate.next(t); !strings.HasPrefix(got, "xxx") {
		t.Fatalf("case=recovery-wrong-text prefix_len=%d", min(len(got), 3))
	}

	// The recovery call proves the detector healthy, so the follower finishes
	// its remaining ordinary work.
	gate.allow(8)
	if got := waitFind(t, follower); got.err != nil {
		t.Fatalf("case=recovery-follower code=%s", findCode(got.err))
	}
}
