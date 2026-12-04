package pii

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/privacy/pii/guardort"
)

// newGuardEngineFixture builds the production guard layers over a synthetic
// installed set, then replaces only the two model loaders. The queue, cache,
// claims, generations and policy fences are real.
func newGuardEngineFixture(t *testing.T, goDetector, ortDetector guardDetector) *GuardBackend {
	t.Helper()
	return newGuardEngineFixtureAt(t, newGuardFixture(t), goDetector, ortDetector)
}

// newGuardEngineFixtureAt opens one backend over an existing fixture state, so
// a test can close it and reopen the same on-disk cache namespace.
func newGuardEngineFixtureAt(t *testing.T, f *guardFixture, goDetector, ortDetector guardDetector) *GuardBackend {
	t.Helper()
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{
		CacheKey: func() ([]byte, error) { return []byte("0123456789abcdef0123456789abcdef"), nil },
	}, f.manifest, func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
		return goDetector, nil
	})
	if err != nil {
		t.Fatalf("case=guard-engine-open-failed code=%s", errorCode(err))
	}
	// The production gate stays untouched. This synthetic fixture injects the
	// supported capability so ORT scenarios run on hosts where the release
	// build would select Go, and clears the resolver's cached pins.
	backend.ortSupported = true
	backend.ortResolveOnce = sync.Once{}
	backend.resolveORT = func() (guardort.Artifact, error) { return guardort.Artifact{}, nil }
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	})
	if ortDetector != nil {
		backend.loadORT = func(_ context.Context, _ *guardCredential, _ *guardInstaller, threads int) (*guardModel, error) {
			return &guardModel{
				detector: ortDetector,
				engine:   guardEngineORT,
				identity: backend.ortIdentity,
				threads:  guard.ClampThreads(threads),
				close:    func() {},
			}, nil
		}
	}
	return backend
}

func guardEngineContext(engine string, threads int) context.Context {
	return privacy.WithModelEngine(context.Background(), engine, threads)
}

// syntheticORTTokenizer is the smallest tokenizer LoadTokenizerForward accepts:
// the exact 40003-piece Unigram vocabulary, a valid empty charsmap, and one
// special "x" that encodes without the normalizer. It lets a test exercise the
// real loadGuardORT lease and helper start without the publisher's asset.
func syntheticORTTokenizer(t *testing.T) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"added_tokens":[{"id":1,"content":"x","special":true}],`)
	b.WriteString(`"normalizer":{"type":"Precompiled","precompiled_charsmap":"AAAAAA=="},`)
	b.WriteString(`"pre_tokenizer":{"pretokenizers":[{"type":"WhitespaceSplit"}]},`)
	b.WriteString(`"model":{"type":"Unigram","unk_id":0,"vocab":[`)
	for i := 0; i < 40003; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`["a",0]`)
	}
	b.WriteString(`]}}`)
	return []byte(b.String())
}

// useSyntheticORTTokenizer replaces the fixture's tokenizer with one the real
// tokenizer loader accepts, keeping its manifest digest and served bytes
// consistent.
func useSyntheticORTTokenizer(t *testing.T, f *guardFixture) {
	t.Helper()
	const rel = "int8/tokenizer.json"
	raw := syntheticORTTokenizer(t)
	f.bodies[rel] = raw
	f.server.bodies["/"+rel] = raw
	sum := sha256.Sum256(raw)
	for i := range f.manifest.Files {
		if f.manifest.Files[i].RelPath == rel {
			f.manifest.Files[i].Size = int64(len(raw))
			f.manifest.Files[i].SHA = hex.EncodeToString(sum[:])
		}
	}
}

// fakeORTProcess is a synthetic helper: it starts nothing and returns zero
// logits, so the test can observe the thread count the backend launched with.
type fakeORTProcess struct {
	closed atomic.Bool
}

func (p *fakeORTProcess) Infer(_ context.Context, ids []int) ([]float32, error) {
	return make([]float32, len(ids)*guardort.LabelCount), nil
}

func (p *fakeORTProcess) Close() { p.closed.Store(true) }

type observedORTProcess struct {
	*fakeORTProcess
	onInfer func([]int)
}

func (p *observedORTProcess) Infer(ctx context.Context, ids []int) ([]float32, error) {
	p.onInfer(ids)
	return p.fakeORTProcess.Infer(ctx, ids)
}

func TestGuardORTShrinksBeforeNextInferInSameCall(t *testing.T) {
	budget := guard.Cores()
	if budget < 4 {
		t.Skip("core budget too small to start a four-thread helper")
	}
	f := newGuardFixture(t)
	useSyntheticORTTokenizer(t, f)
	backend := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Leave exactly four cores for the old process. A replacement can't
	// reserve anything until the old process is reaped and returns its grant.
	hold, err := guard.AcquireCores(ctx, budget-4)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	limit := 4
	backend.ortCoreLimit = func() int { return limit }
	var launches, inferences, inputSizes []int
	var first *fakeORTProcess
	backend.startORT = func(_ context.Context, _ guardort.Artifact, _ string, threads int, _ bool) (guardORTProcess, error) {
		proc := &fakeORTProcess{}
		if first == nil {
			first = proc
		} else if !first.closed.Load() {
			return nil, errors.New("replacement started before the old helper was reaped")
		}
		launches = append(launches, threads)
		return &observedORTProcess{proc, func(ids []int) {
			inferences = append(inferences, threads)
			inputSizes = append(inputSizes, len(ids))
			if len(inferences) == 1 {
				limit = 2 // an in-flight inference still finishes on the old session
			}
		}}, nil
	}
	model, err := backend.ensureModel(ctx, guardEngineORT, 4)
	if err != nil {
		t.Fatal(err)
	}
	_, done, err := model.detector.FindBatchContextStop(ctx, []string{"x", "xx", "xxx"}, nil)
	if err != nil || !slices.Equal(done, []bool{true, true, true}) || !slices.Equal(launches, []int{4, 2}) ||
		!slices.Equal(inferences, []int{4, 2, 2}) || !slices.Equal(inputSizes, []int{3, 4, 5}) {
		t.Fatalf("case=ort-inflight-replacement done=%t err_present=%t launches=%d inference_threads=%d input_sizes=%d",
			done, err != nil, launches, inferences, inputSizes)
	}
}

// A helper starts with exactly the thread count its lease was granted, never
// with the count requested before the grant was clamped: an engine launched
// with more threads than the pool accounts for would overcommit the machine.
func TestGuardORTLaunchesExactlyTheGrantedThreads(t *testing.T) {
	budget := guard.Cores()
	if budget < 2 {
		t.Skip("core budget too small to observe a partial grant")
	}
	f := newGuardFixture(t)
	useSyntheticORTTokenizer(t, f)
	backend := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Leave exactly one free core, so the requested four can only be granted
	// as one.
	hold, err := guard.AcquireCores(ctx, budget-1)
	if err != nil {
		t.Fatalf("case=ort-threads-hold code=%s", errorCode(err))
	}
	defer hold.Release()

	var launched []int
	var procs []*fakeORTProcess
	backend.startORT = func(_ context.Context, _ guardort.Artifact, _ string, threads int, _ bool) (guardORTProcess, error) {
		launched = append(launched, threads)
		p := &fakeORTProcess{}
		procs = append(procs, p)
		return p, nil
	}
	load := func(threads int) *guardModel {
		t.Helper()
		credential, err := backend.installer.Verify(ctx)
		if err != nil {
			t.Fatalf("case=ort-threads-credential code=%s", errorCode(err))
		}
		model, err := backend.loadGuardORT(ctx, credential, backend.installer, threads)
		if err != nil {
			t.Fatalf("case=ort-threads-load code=%s", errorCode(err))
		}
		return model
	}

	first := load(4)
	defer func() {
		if first != nil {
			first.close()
		}
	}()
	if first.threads != 1 || len(launched) != 1 {
		t.Fatalf("case=ort-threads-first model=%d launched_len=%d want=1", first.threads, len(launched))
	}
	if launched[0] != 1 {
		t.Fatalf("case=ort-threads-first-launch launched=%d want=1", launched[0])
	}
	// The helper's one core is accounted for: with the other budget-1 still
	// held the pool is full, so another reservation cannot complete.
	fullCtx, fullCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer fullCancel()
	if lease, err := guard.AcquireCores(fullCtx, 1); err == nil {
		lease.Release()
		t.Fatal("case=ort-threads-accounting: the helper's core was not reserved")
	}
	first.close()
	first = nil
	if !procs[0].closed.Load() {
		t.Fatal("case=ort-threads-close: helper not closed")
	}
	hold.Release()
	// Releasing the held core after the helper is reaped frees the last one.
	releasedCtx, releasedCancel := context.WithTimeout(context.Background(), time.Second)
	defer releasedCancel()
	released, err := guard.AcquireCores(releasedCtx, 1)
	if err != nil {
		t.Fatalf("case=ort-threads-release code=%s", errorCode(err))
	}
	released.Release()

	// A later session starts with its own exact grant.
	second := load(2)
	defer func() {
		if second != nil {
			second.close()
		}
	}()
	if second.threads != 2 || len(launched) != 2 {
		t.Fatalf("case=ort-threads-second model=%d launched_len=%d want=2", second.threads, len(launched))
	}
	if launched[1] != 2 {
		t.Fatalf("case=ort-threads-second-launch launched=%d want=2", launched[1])
	}
	second.close()
	second = nil
}

func TestGuardEnginesUseSeparateCachesAndClaims(t *testing.T) {
	goDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "private_person", Score: .99}}, nil
	}}
	ortDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 5, End: 9, Label: "email", Score: .99}}, nil
	}}
	backend := newGuardEngineFixture(t, goDetector, ortDetector)
	text := "abcd wxyz"

	ortResult, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=ort-find-1 code=%s", err)
	}
	if len(ortResult.Matches) != 1 || len(ortResult.Matches[0]) != 1 || ortResult.Matches[0][0].Label != "private_email" {
		t.Fatalf("case=ort-spans matches=%d", len(ortResult.Matches))
	}
	if ortResult.ActualModelArtifact.Engine != privacy.ModelEngineORT {
		t.Fatalf("case=ort-actual engine=%s", ortResult.ActualModelArtifact.Engine)
	}
	if ortDetector.callCount() != 1 {
		t.Fatalf("case=ort-calls-1 calls=%d", ortDetector.callCount())
	}

	// The same engine reads its own cached result without another inference.
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=ort-find-2 code=%s", err)
	}
	if ortDetector.callCount() != 1 {
		t.Fatalf("case=ort-cache-reuse calls=%d", ortDetector.callCount())
	}

	// The Go engine never reads the ORT cache or its claims.
	goResult, err := backend.Find(guardEngineContext(privacy.ModelEngineGo, 0), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=go-find code=%s", err)
	}
	if len(goResult.Matches) != 1 || len(goResult.Matches[0]) != 1 || goResult.Matches[0][0].Label != "private_person" {
		t.Fatalf("case=go-spans matches=%d", len(goResult.Matches))
	}
	if goResult.ActualModelArtifact != (privacy.ModelIdentity{}) {
		t.Fatalf("case=go-actual zero=%t", goResult.ActualModelArtifact == (privacy.ModelIdentity{}))
	}
	if goDetector.callCount() != 1 || ortDetector.callCount() != 1 {
		t.Fatalf("case=engine-cross-calls go=%d ort=%d", goDetector.callCount(), ortDetector.callCount())
	}

	// Toggling back to ORT still uses its valid cache; no rescan.
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=ort-toggle-back code=%s", err)
	}
	if ortDetector.callCount() != 1 {
		t.Fatalf("case=ort-toggle-back-calls calls=%d", ortDetector.callCount())
	}
}

func TestGuardORTCacheOnlyLookupStaysInORTCache(t *testing.T) {
	goDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "private_person", Score: .99}}, nil
	}}
	ortDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 5, End: 9, Label: "email", Score: .99}}, nil
	}}
	backend := newGuardEngineFixture(t, goDetector, ortDetector)
	text := "abcd wxyz"
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=ort-find code=%s", err)
	}
	ortCached, err := backend.FindCached(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, backend.ArtifactIdentity())
	if err != nil || !ortCached.Hits[0] || ortCached.ActualModelArtifact.Engine != privacy.ModelEngineORT {
		t.Fatalf("case=ort-cached err_code=%s hits=%t actual=%s", errorCode(err), ortCached.Hits[0], ortCached.ActualModelArtifact.Engine)
	}
	goCached, err := backend.FindCached(guardEngineContext(privacy.ModelEngineGo, 0), []string{text}, backend.ArtifactIdentity())
	if err != nil || goCached.Hits[0] {
		t.Fatalf("case=go-cached err_code=%s hits=%t", errorCode(err), goCached.Hits[0])
	}
}

func TestGuardORTFailureClosesChildAndOpensBreaker(t *testing.T) {
	goDetector := &fakeGuardDetector{}
	closes := 0
	backend := newGuardEngineFixture(t, goDetector, &fakeGuardDetector{})
	backend.loadORT = func(_ context.Context, _ *guardCredential, _ *guardInstaller, threads int) (*guardModel, error) {
		return &guardModel{
			detector: &fakeGuardDetector{wait: func(context.Context, string) error {
				return guardort.ErrUnavailable
			}},
			engine:   guardEngineORT,
			identity: backend.ortIdentity,
			threads:  guard.ClampThreads(threads),
			close:    func() { closes++ },
		}, nil
	}
	now := time.Unix(1_700_000_000, 0)
	backend.now = func() time.Time { return now }
	_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd wxyz"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err == nil || !errors.Is(err, privacy.ErrDetectorFallback) {
		t.Fatalf("case=ort-failure fallback=%t code=%s", errors.Is(err, privacy.ErrDetectorFallback), errorCode(err))
	}
	if closes != 1 {
		t.Fatalf("case=ort-failure-close closes=%d", closes)
	}
	engine, _ := backend.PreselectModelEngine(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2)
	if engine != privacy.ModelEngineGo {
		t.Fatalf("case=ort-breaker-open engine=%s", engine)
	}
	now = now.Add(backoffAfter(1))
	engine, threads := backend.PreselectModelEngine(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2)
	if engine != privacy.ModelEngineORT || threads != guard.ClampThreads(2) {
		t.Fatalf("case=ort-half-open engine=%s threads=%d", engine, threads)
	}
}

func TestGuardORTUnsupportedHostNeverStarts(t *testing.T) {
	// The synthetic fixture injects a supported-capable build; forcing it back
	// off must behave like a release build for another target: the frozen ORT
	// marker selects Go, no artifact is resolved and no helper is started.
	goDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "private_person", Score: .99}}, nil
	}}
	backend := newGuardEngineFixture(t, goDetector, &fakeGuardDetector{})
	backend.ortSupported = false
	starts, resolves := 0, 0
	backend.startORT = func(context.Context, guardort.Artifact, string, int, bool) (guardORTProcess, error) {
		starts++
		return nil, guardort.ErrUnavailable
	}
	backend.resolveORT = func() (guardort.Artifact, error) {
		resolves++
		return guardort.Artifact{}, nil
	}
	_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=ort-unsupported-go-find code=%s", errorCode(err))
	}
	if goDetector.callCount() != 1 {
		t.Fatalf("case=ort-unsupported-go-calls calls=%d", goDetector.callCount())
	}
	if starts != 0 || resolves != 0 {
		t.Fatalf("case=ort-unsupported-start starts=%d resolves=%d", starts, resolves)
	}
	if engine, _ := backend.PreselectModelEngine(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2); engine != privacy.ModelEngineGo {
		t.Fatalf("case=ort-unsupported-preselect engine=%s", engine)
	}
}

func TestGuardMissingORTArtifactStaysTypedPrimary(t *testing.T) {
	backend := newGuardEngineFixture(t, &fakeGuardDetector{}, nil)
	backend.resolveORT = func() (guardort.Artifact, error) { return guardort.Artifact{}, guardort.ErrUnavailable }
	_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err == nil || !errors.Is(err, privacy.ErrDetectorFallback) {
		t.Fatalf("case=ort-missing fallback=%t code=%s", errors.Is(err, privacy.ErrDetectorFallback), errorCode(err))
	}
	if engine, _ := backend.PreselectModelEngine(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2); engine != privacy.ModelEngineGo {
		t.Fatalf("case=ort-missing-preselect engine=%s", engine)
	}
}

// guardDeadlineContext reports a deadline already in the past while its Err
// still reads nil, the gap a real timer callback can leave. The pointer form
// lets a fake startup move the deadline after the pre-start checks.
type guardDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c *guardDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

// A caller deadline that expired before the timer notification must stay the
// caller's deadline: it never opens the ORT breaker, never becomes
// ErrUnavailable and must not authorize a fallback.
func TestGuardORTStartCallerDeadlinePreserved(t *testing.T) {
	goDetector := &fakeGuardDetector{}
	backend := newGuardEngineFixture(t, goDetector, nil)
	backend.resolveORT = func() (guardort.Artifact, error) { return guardort.Artifact{}, nil }
	started := false
	ctx := &guardDeadlineContext{Context: context.Background(), deadline: time.Now().Add(time.Hour)}
	backend.startORT = func(context.Context, guardort.Artifact, string, int, bool) (guardORTProcess, error) {
		started = true
		// The caller's timer has not published Expired yet, but the absolute
		// deadline has crossed while startup ran.
		ctx.deadline = time.Now().Add(-time.Second)
		return nil, guardort.ErrUnavailable
	}
	credential, err := backend.installer.Verify(ctx)
	if err != nil {
		t.Fatalf("case=ort-deadline-credential code=%s", errorCode(err))
	}
	if _, err := backend.loadGuardORT(ctx, credential, backend.installer, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("case=ort-deadline-start caller_deadline=%t code=%s", errors.Is(err, context.DeadlineExceeded), errorCode(err))
	}
	if !started {
		t.Fatal("case=ort-deadline-start-not-attempted")
	}
	backend.mu.Lock()
	fails := backend.ortFails
	backend.mu.Unlock()
	if fails != 0 {
		t.Fatalf("case=ort-deadline-breaker fails=%d", fails)
	}
	if engine, _ := backend.PreselectModelEngine(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2); engine != privacy.ModelEngineORT {
		t.Fatalf("case=ort-deadline-preselect engine=%s", engine)
	}
}

// A queued request keeps the engine its policy froze, even after the live
// preference switches to Go. Adapter cleanup may drop an idle session at a turn
// boundary, but it never retargets or cancels queued work.
func TestGuardQueuedORTJobKeepsFrozenEngineAcrossLiveSwitch(t *testing.T) {
	goDetector := &fakeGuardDetector{}
	gate := make(chan struct{})
	ortDetector := &fakeGuardDetector{gate: gate, spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "email", Score: .99}}, nil
	}}
	backend := newGuardEngineFixture(t, goDetector, ortDetector)
	backend.loadORT = func(_ context.Context, _ *guardCredential, _ *guardInstaller, threads int) (*guardModel, error) {
		return &guardModel{
			detector: ortDetector,
			engine:   guardEngineORT,
			identity: backend.ortIdentity,
			threads:  guard.ClampThreads(threads),
			close:    func() {},
		}, nil
	}
	type result struct {
		matches [][]privacy.Found
		actual  privacy.ModelIdentity
		err     error
	}
	run := func(text string, done chan<- result) {
		got, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
		done <- result{matches: got.Matches, actual: got.ActualModelArtifact, err: err}
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go run("abcd one", first)
	waitGuardInference(t, ortDetector)
	go run("abcd two", second)
	// Both finds are now admitted with ORT. Only then does the live preference
	// change; neither job may be retargeted.
	backend.AdoptEngine(privacy.ModelEngineGo, 2)
	close(gate)
	for i := 0; i < 2; i++ {
		select {
		case got := <-first:
			if got.err != nil || len(got.matches) != 1 || got.actual.Engine != privacy.ModelEngineORT {
				t.Fatalf("case=queued-frozen-first code=%s actual=%s", errorCode(got.err), got.actual.Engine)
			}
			first = nil
		case got := <-second:
			if got.err != nil || len(got.matches) != 1 || got.actual.Engine != privacy.ModelEngineORT {
				t.Fatalf("case=queued-frozen-second code=%s actual=%s", errorCode(got.err), got.actual.Engine)
			}
			second = nil
		case <-time.After(10 * time.Second):
			t.Fatal("case=queued-frozen-timeout")
		}
	}
	if goDetector.callCount() != 0 {
		t.Fatalf("case=queued-frozen-go-calls calls=%d", goDetector.callCount())
	}
	backend.mu.Lock()
	adopted := backend.adoptedEngine
	backend.mu.Unlock()
	if adopted != guardEngineGo {
		t.Fatalf("case=queued-frozen-adopted engine=%d", adopted)
	}
}

// A warm optional session holds the whole shared core reservation between
// worker turns. A Go scan must close and reap that session before it starts
// taking cores, or the single worker would wait forever for a budget only the
// idle child holds.
func TestGuardGoScanReapsIdleORTSessionBeforeTakingCores(t *testing.T) {
	threads := guard.Cores()
	var reaped atomic.Bool
	goDetector := &fakeGuardDetector{wait: func(ctx context.Context, _ string) error {
		if !reaped.Load() {
			return errors.New("go scan reached cores before the ort session was reaped")
		}
		// Take the full in-process budget exactly as a real Go scan does.
		lease, err := guard.AcquireCores(ctx, threads)
		if err != nil {
			return err
		}
		lease.Release()
		return nil
	}}
	backend := newGuardEngineFixture(t, goDetector, &fakeGuardDetector{})
	backend.AdoptEngine(privacy.ModelEngineORT, threads)
	backend.loadORT = func(ctx context.Context, _ *guardCredential, _ *guardInstaller, _ int) (*guardModel, error) {
		lease, err := guard.AcquireCores(ctx, threads)
		if err != nil {
			return nil, err
		}
		var once sync.Once
		return &guardModel{
			detector: &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
				return nil, nil
			}},
			engine:   guardEngineORT,
			identity: backend.ortIdentity,
			threads:  threads,
			close: func() {
				once.Do(func() {
					// The account is released only after the child is considered
					// reaped, which is why the Go scan can observe it.
					reaped.Store(true)
					lease.Release()
				})
			},
		}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ortText := "idle ort session holds every core"
	if _, err := backend.Find(privacy.WithModelEngine(ctx, privacy.ModelEngineORT, threads), []string{ortText}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=ort-warm code=%s", errorCode(err))
	}
	// The cache must not answer the Go text: the Go scan is the point here.
	if _, err := backend.Find(privacy.WithModelEngine(ctx, privacy.ModelEngineGo, 0), []string{"plain go text"}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=go-after-ort code=%s", errorCode(err))
	}
	if goDetector.callCount() != 1 || !reaped.Load() {
		t.Fatalf("case=go-after-ort calls=%d reaped=%t", goDetector.callCount(), reaped.Load())
	}
}

// A replacement with different threads must close the old session before it
// reserves the new budget: old plus new would otherwise exceed the cap and wait
// on each other forever.
func TestGuardORTThreadReplacementReapsOldSessionFirst(t *testing.T) {
	maxThreads := guard.Cores()
	if maxThreads < 2 {
		t.Skip("cores budget too small to test a replacement")
	}
	backend := newGuardEngineFixture(t, &fakeGuardDetector{}, nil)
	backend.AdoptEngine(privacy.ModelEngineORT, maxThreads)
	var oldReaped atomic.Bool
	loads := 0
	backend.loadORT = func(ctx context.Context, _ *guardCredential, _ *guardInstaller, threads int) (*guardModel, error) {
		loads++
		if loads > 1 && !oldReaped.Load() {
			return nil, errors.New("replacement reserved cores before the old session was reaped")
		}
		lease, err := guard.AcquireCores(ctx, threads)
		if err != nil {
			return nil, err
		}
		isOld := loads == 1
		return &guardModel{
			detector: &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
				return nil, nil
			}},
			engine:   guardEngineORT,
			identity: backend.ortIdentity,
			threads:  threads,
			close: func() {
				if isOld {
					oldReaped.Store(true)
				}
				lease.Release()
			},
		}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := backend.Find(privacy.WithModelEngine(ctx, privacy.ModelEngineORT, maxThreads), []string{"warm full session"}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=ort-thread-warm code=%s", errorCode(err))
	}
	replacement, err := backend.ensureModel(ctx, guardEngineORT, 1)
	if err != nil {
		t.Fatalf("case=ort-thread-replace code=%s", errorCode(err))
	}
	if replacement == nil || !oldReaped.Load() {
		t.Fatalf("case=ort-thread-replace replaced=%t reaped=%t", replacement != nil, oldReaped.Load())
	}
	if replacement.close != nil {
		replacement.close()
	}
}

// a completed Go text never satisfies an ORT waiter, and vice versa.
func TestGuardEngineClaimsSeparateWithoutCacheKey(t *testing.T) {
	goDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "private_person", Score: .99}}, nil
	}}
	ortDetector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "email", Score: .99}}, nil
	}}
	backend := newGuardEngineFixture(t, goDetector, ortDetector)
	backend.cacheKey = nil
	text := "abcd"
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineGo, 0), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=no-key-go code=%s", errorCode(err))
	}
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=no-key-ort code=%s", errorCode(err))
	}
	if goDetector.callCount() != 1 || ortDetector.callCount() != 1 {
		t.Fatalf("case=no-key-calls go=%d ort=%d", goDetector.callCount(), ortDetector.callCount())
	}
}

// A cold boot must read a verified ORT cache from an earlier run before any
// warm-up and before the other detector's cache wins. Removal and reinstall
// without any ORT inference must purge those earlier entries.
func TestGuardORTColdCacheReadAndRemovalPurge(t *testing.T) {
	f := newGuardFixture(t)
	goSpans := func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 0, End: 4, Label: "private_person", Score: .99}}, nil
	}
	ortSpans := func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 5, End: 9, Label: "email", Score: .99}}, nil
	}
	text := "abcd wxyz"
	first := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{spans: goSpans}, &fakeGuardDetector{spans: ortSpans})
	if _, err := first.Find(guardEngineContext(privacy.ModelEngineGo, 0), []string{text}, privacy.RequestPriority, first.ArtifactIdentity()); err != nil {
		t.Fatalf("case=cold-go-warm code=%s", errorCode(err))
	}
	if _, err := first.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, privacy.RequestPriority, first.ArtifactIdentity()); err != nil {
		t.Fatalf("case=cold-ort-warm code=%s", errorCode(err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := first.Close(ctx); err != nil {
		t.Fatalf("case=cold-first-close code=%s", errorCode(err))
	}

	// Reopened: no ORT Find or helper start has happened this boot. The ORT
	// namespace must answer Step 1, ahead of the competing Go hit.
	reopened := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{spans: goSpans}, &fakeGuardDetector{spans: ortSpans})
	goCached, err := reopened.FindCached(guardEngineContext(privacy.ModelEngineGo, 0), []string{text}, reopened.ArtifactIdentity())
	if err != nil || !goCached.Hits[0] || goCached.Matches[0][0].Label != "private_person" {
		t.Fatalf("case=cold-go-cached err_code=%s hits=%t", errorCode(err), goCached.Hits[0])
	}
	ortCached, err := reopened.FindCached(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, reopened.ArtifactIdentity())
	if err != nil || !ortCached.Hits[0] || len(ortCached.Matches[0]) != 1 || ortCached.Matches[0][0].Label != "private_email" {
		t.Fatalf("case=cold-ort-cached err_code=%s hits=%t", errorCode(err), ortCached.Hits[0])
	}
	if ortCached.ActualModelArtifact.Engine != privacy.ModelEngineORT {
		t.Fatalf("case=cold-ort-actual engine=%s", ortCached.ActualModelArtifact.Engine)
	}

	// Remove and reinstall with no ORT inference in between: the earlier boot's
	// entries must not survive into the reinstalled detector.
	if err := reopened.Remove(ctx); err != nil {
		t.Fatalf("case=cold-remove code=%s", errorCode(err))
	}
	startGuardAndWait(t, reopened.installer)
	after, err := reopened.FindCached(guardEngineContext(privacy.ModelEngineORT, 2), []string{text}, reopened.ArtifactIdentity())
	if err != nil || after.Hits[0] {
		t.Fatalf("case=cold-after-reinstall err_code=%s hits=%t", errorCode(err), after.Hits[0])
	}

	// A fresh boot that never reads the ORT cache must still purge it on
	// removal. Warm again, close, then remove without any ORT FindCached first.
	warmText := "warm again before unattached removal"
	if _, err := reopened.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{warmText}, privacy.RequestPriority, reopened.ArtifactIdentity()); err != nil {
		t.Fatalf("case=cold-rewarm code=%s", errorCode(err))
	}
	if err := reopened.Close(ctx); err != nil {
		t.Fatalf("case=cold-rewarm-close code=%s", errorCode(err))
	}
	unattached := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{spans: goSpans}, &fakeGuardDetector{spans: ortSpans})
	if err := unattached.Remove(ctx); err != nil {
		t.Fatalf("case=cold-unattached-remove code=%s", errorCode(err))
	}
	startGuardAndWait(t, unattached.installer)
	afterUnattached, err := unattached.FindCached(guardEngineContext(privacy.ModelEngineORT, 2), []string{warmText}, unattached.ArtifactIdentity())
	if err != nil || afterUnattached.Hits[0] {
		t.Fatalf("case=cold-unattached-after-reinstall err_code=%s hits=%t", errorCode(err), afterUnattached.Hits[0])
	}
}

// TestGuardORTStopJoinsOwnerOnFailure proves Close joins the optional cache's
// single disk owner even when settle or flush reports a failure. Otherwise its
// trailing-edge timer could publish after Close returned.
func TestGuardORTStopJoinsOwnerOnFailure(t *testing.T) {
	t.Run("settle", func(t *testing.T) {
		cache := newDetectionCache(t.TempDir(), nil)
		cache.remove = func(string) error { return errors.New("synthetic removal failure") }
		cache.fence()
		go cache.loop()
		guard := &GuardBackend{ortCache: cache}
		if err := guard.stopORTCache(context.Background()); !hasCode(err, CodeInstallFailed) {
			t.Fatalf("case=ort-stop-settle-failed err_code=%s", errorCode(err))
		}
		select {
		case <-cache.done:
		default:
			t.Fatal("case=ort-stop-settle-owner-survived")
		}
	})
	t.Run("flush", func(t *testing.T) {
		cache := newDetectionCache(t.TempDir(), func(*os.File, []byte) (int, error) {
			return 0, errors.New("synthetic write failure")
		})
		go cache.loop()
		guard := &GuardBackend{ortCache: cache}
		key, err := deriveCacheKey([]byte("0123456789abcdef"), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=ort-stop-flush-key-failed")
		}
		cache.use(key)
		cache.put(key, "hi Alice", []privacy.Found{{Start: 3, End: 8, Label: "private_person"}}, cache.generationNow())
		if err := guard.stopORTCache(context.Background()); !hasCode(err, CodeInstallFailed) {
			t.Fatalf("case=ort-stop-flush-failed err_code=%s", errorCode(err))
		}
		select {
		case <-cache.done:
		default:
			t.Fatal("case=ort-stop-flush-owner-survived")
		}
	})
}

func TestGuardORTResetPurgesColdCache(t *testing.T) {
	for _, name := range []string{"reset", "canceled reset", "canceled removal", "unverified canceled reset"} {
		t.Run(name, func(t *testing.T) {
			f := newGuardFixture(t)
			texts := []string{"cold reset entry"}
			ortCtx := guardEngineContext(privacy.ModelEngineORT, 2)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			first := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, &fakeGuardDetector{})
			if _, err := first.Find(ortCtx, texts, privacy.RequestPriority, first.ArtifactIdentity()); err != nil {
				t.Fatalf("case=reset-cold-warm code=%s", findCode(err))
			}
			if err := first.Close(ctx); err != nil {
				t.Fatalf("case=reset-cold-flush code=%s", findCode(err))
			}
			dir := guardORTCacheDirectory(f.state)
			if _, err := os.Stat(filepath.Join(dir, cacheFileName)); err != nil {
				t.Fatal("case=reset-cold-missing-persisted-entry")
			}

			started, release := make(chan struct{}), make(chan struct{})
			goDetector := &fakeGuardDetector{wait: func(ctx context.Context, _ string) error {
				close(started)
				<-release // Hold the active Go call past Remove's canceled drain.
				return ctx.Err()
			}}
			reopened := newGuardEngineFixtureAt(t, f, goDetector, &fakeGuardDetector{})
			defer close(release)
			opCtx, wantCode := ctx, ""
			if name != "reset" {
				canceled, cancelOp := context.WithCancel(ctx)
				cancelOp()
				opCtx, wantCode = canceled, privacy.CodeCanceled
			}
			operation := reopened.ResetCache
			if name == "canceled removal" {
				operation = reopened.Remove
				go func() {
					_, _ = reopened.Find(ctx, []string{"active Go call"}, privacy.RequestPriority, reopened.ArtifactIdentity())
				}()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("case=reset-cold-go-inference-not-started")
				}
			}
			if name == "unverified canceled reset" {
				if err := os.Rename(dir, dir+"-saved"); err != nil {
					t.Fatal("case=reset-cold-save-dir-failed")
				}
				if err := os.WriteFile(dir, []byte("not a private directory"), 0o600); err != nil {
					t.Fatal("case=reset-cold-replace-dir-failed")
				}
			}
			if err := operation(opCtx); findCode(err) != wantCode {
				t.Fatalf("case=reset-cold-lifecycle code=%s want=%s", findCode(err), wantCode)
			}
			if name == "reset" {
				if _, err := os.Stat(filepath.Join(dir, cacheFileName)); !os.IsNotExist(err) {
					t.Fatalf("case=reset-cold-disk-not-cleared exists=%t", err == nil)
				}
			}
			if name == "unverified canceled reset" {
				if err := os.Remove(dir); err != nil {
					t.Fatal("case=reset-cold-remove-unsafe-root-failed")
				}
				if err := os.Rename(dir+"-saved", dir); err != nil {
					t.Fatal("case=reset-cold-restore-dir-failed")
				}
			}
			after, err := reopened.FindCached(ortCtx, texts, reopened.ArtifactIdentity())
			if err != nil || len(after.Hits) != 1 || after.Hits[0] {
				t.Fatalf("case=reset-cold-lookup-not-miss code=%s hit_len=%d", findCode(err), len(after.Hits))
			}
			if name == "unverified canceled reset" {
				if _, err := reopened.Find(ortCtx, texts, privacy.RequestPriority, reopened.ArtifactIdentity()); findCode(err) != privacy.CodeConfigurationUnavailable {
					t.Fatalf("case=reset-cold-quarantine-not-enforced code=%s", findCode(err))
				}
				// A successful retry purges the quarantined root and permits reuse again.
				if err := reopened.ResetCache(ctx); err != nil {
					t.Fatalf("case=reset-cold-retry code=%s", findCode(err))
				}
				if _, err := reopened.Find(ortCtx, texts, privacy.RequestPriority, reopened.ArtifactIdentity()); err != nil {
					t.Fatalf("case=reset-cold-post-purge-inference code=%s", findCode(err))
				}
			}
		})
	}
}

func TestGuardORTCacheDirectoryErrorDoesNotAuthorizeFallback(t *testing.T) {
	goDetector := &fakeGuardDetector{}
	backend := newGuardEngineFixture(t, goDetector, &fakeGuardDetector{})
	cacheDir := guardORTCacheDirectory(backend.stateDir)
	if err := os.MkdirAll(filepath.Dir(cacheDir), 0o700); err != nil {
		t.Fatalf("case=cache-dir-parent code=%s", errorCode(err))
	}
	if err := os.WriteFile(cacheDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("case=cache-dir-file code=%s", errorCode(err))
	}
	_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err == nil || errors.Is(err, privacy.ErrDetectorFallback) {
		t.Fatalf("case=cache-dir-error fallback=%t code=%s", errors.Is(err, privacy.ErrDetectorFallback), errorCode(err))
	}
	backend.mu.Lock()
	fails := backend.ortFails
	backend.mu.Unlock()
	if fails != 0 {
		t.Fatalf("case=cache-dir-breaker fails=%d", fails)
	}
	if goDetector.callCount() != 0 {
		t.Fatalf("case=cache-dir-go-calls calls=%d", goDetector.callCount())
	}
}

func TestGuardORTCapacityRefusalKeepsHealthySession(t *testing.T) {
	goDetector := &fakeGuardDetector{}
	closes := 0
	backend := newGuardEngineFixture(t, goDetector, nil)
	backend.AdoptEngine(privacy.ModelEngineORT, 2)
	backend.loadORT = func(_ context.Context, _ *guardCredential, _ *guardInstaller, threads int) (*guardModel, error) {
		return &guardModel{
			detector: &fakeGuardDetector{wait: func(context.Context, string) error {
				return guardort.ErrCapacity
			}},
			engine:   guardEngineORT,
			identity: backend.ortIdentity,
			threads:  guard.ClampThreads(threads),
			close:    func() { closes++ },
		}, nil
	}
	_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd wxyz"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err == nil || errors.Is(err, privacy.ErrDetectorFallback) {
		t.Fatalf("case=ort-capacity fallback=%t code=%s", errors.Is(err, privacy.ErrDetectorFallback), errorCode(err))
	}
	if closes != 0 {
		t.Fatalf("case=ort-capacity-close closes=%d", closes)
	}
	backend.mu.Lock()
	fails := backend.ortFails
	backend.mu.Unlock()
	if fails != 0 {
		t.Fatalf("case=ort-capacity-breaker fails=%d", fails)
	}
	if backend.currentORTModel() == nil {
		t.Fatal("case=ort-capacity-session-dropped")
	}
	if goDetector.callCount() != 0 {
		t.Fatalf("case=ort-capacity-go-calls calls=%d", goDetector.callCount())
	}
}

// directory appears, and the fixed policy identity keeps its empty engine.
func TestGuardGoDefaultCreatesNoORTState(t *testing.T) {
	backend := newGuardEngineFixture(t, &fakeGuardDetector{}, nil)
	text := "plain text"
	if _, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=go-default-find code=%s", errorCode(err))
	}
	if err := backend.ResetCache(context.Background()); err != nil {
		t.Fatalf("case=go-default-reset code=%s", errorCode(err))
	}
	if err := backend.Remove(context.Background()); err != nil {
		t.Fatalf("case=go-default-remove code=%s", errorCode(err))
	}
	if _, err := os.Stat(guardORTCacheDirectory(backend.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("case=go-default-ort-cache exists=%t", err == nil)
	}
	if _, err := os.Stat(guardORTModelDirectory(backend.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("case=go-default-ort-model exists=%t", err == nil)
	}
	if engine := backend.ArtifactIdentity().Engine; engine != "" {
		t.Fatalf("case=go-default-identity engine_len=%d", len(engine))
	}
}
