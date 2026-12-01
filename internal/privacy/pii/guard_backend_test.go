package pii

import (
	"context"
	"errors"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

// fakeGuardDetector stands in only for the compiled model. Every other layer
// under test is production code: the synthetic installed bytes, the installer
// credential, the queue, the cache and the label mapping.
type fakeGuardDetector struct {
	mu    sync.Mutex
	texts []string
	calls int
	// batches records the input count of each detector call, so a test can
	// prove how many texts one call carried.
	batches []int
	gate    chan struct{}
	spans   func(text string) ([]guard.Span, error)
	// wait, when non-nil, runs before each input's inference and returns its
	// error; it receives the work context, so a test can hold one input under
	// the detector's real work bound without touching other inputs.
	wait func(ctx context.Context, text string) error
	// budget injects a synthetic request-local refusal for a call whose texts
	// together exceed this byte bound, before any inference. Zero leaves the
	// fake unbounded; real tokenizer budget splitting is tested in guard.
	budget int
}

func (f *fakeGuardDetector) FindContext(ctx context.Context, text string) ([]guard.Span, error) {
	f.mu.Lock()
	f.calls++
	f.texts = append(f.texts, text)
	gate := f.gate
	wait := f.wait
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if wait != nil {
		if err := wait(ctx, text); err != nil {
			return nil, err
		}
	}
	if f.spans == nil {
		return nil, nil
	}
	return f.spans(text)
}

func (f *fakeGuardDetector) FindBatchContextStop(ctx context.Context, texts []string, stop func() error) ([][]guard.Span, []bool, error) {
	spans := make([][]guard.Span, len(texts))
	done := make([]bool, len(texts))
	var budget int
	var budgetLeft int
	budgetResolved := false
	f.mu.Lock()
	budget = f.budget
	f.batches = append(f.batches, len(texts))
	f.mu.Unlock()
	for i, text := range texts {
		if stop != nil {
			if err := stop(); err != nil {
				return spans, done, err
			}
		}
		if budget > 0 {
			if !budgetResolved {
				budgetLeft = budget
				budgetResolved = true
			}
			// The real tokenizer's budget is shared by one call. This fake has
			// no token count, so raw bytes stand in only inside its own batch;
			// the production splitter is tested separately.
			if len(text) > budgetLeft {
				return spans, done, guard.ErrTextTooLarge
			}
			budgetLeft -= len(text)
		}
		got, err := f.FindContext(ctx, text)
		if err != nil {
			return spans, done, err
		}
		spans[i] = got
		done[i] = true
	}
	return spans, done, nil
}

func (f *fakeGuardDetector) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeGuardDetector) seenTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.texts))
	copy(out, f.texts)
	return out
}

func (f *fakeGuardDetector) seenBatches() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, len(f.batches))
	copy(out, f.batches)
	return out
}

// guardFixtureKit is one installed synthetic artifact set plus the backend
// closed over the production guard layers.
type guardFixtureKit struct {
	fixture  *guardFixture
	detector *fakeGuardDetector
	loader   *int
	backend  *GuardBackend
}

func newGuardBackendFixture(t *testing.T) *guardFixtureKit {
	t.Helper()
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)

	detector := &fakeGuardDetector{}
	loaderCalls := 0
	loader := func(ctx context.Context, credential *guardCredential, installer *guardInstaller) (guardDetector, error) {
		loaderCalls++
		return detector, nil
	}
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest, loader)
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

// pinGuardCallBudget restores one-piece call planning for tests whose
// sequencing observes exact call boundaries. Production guardCallBytes is
// scaled by Cores(); these tests verify resume/ownership semantics, not the
// calibrated size. Call it before creating the backend: its cleanup then stops
// the backend before this restores the shared function.
func pinGuardCallBudget(t *testing.T, n int) {
	t.Helper()
	was := guardCallBytes
	guardCallBytes = func() int { return n }
	t.Cleanup(func() { guardCallBytes = was })
}

func (k *guardFixtureKit) find(t *testing.T, ctx context.Context, texts []string) ([][]privacy.Found, error) {
	t.Helper()
	result, err := k.backend.Find(ctx, texts, privacy.RequestPriority, k.backend.ArtifactIdentity())
	return result.Matches, err
}

func waitGuardInference(t *testing.T, detector *fakeGuardDetector) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for detector.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("guard inference did not start")
		}
		time.Sleep(time.Millisecond)
	}
}

func waitGuardIdle(t *testing.T, backend *GuardBackend) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		backend.mu.Lock()
		active := backend.active
		backend.mu.Unlock()
		if active == nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("case=guard-worker-never-settled")
}

func TestGuardBackendIdentityAndStatus(t *testing.T) {
	kit := newGuardBackendFixture(t)
	identity := kit.backend.ArtifactIdentity()
	if identity != kit.fixture.manifest.Identity() {
		t.Fatalf("case=guard-identity-mismatch model_sha_len=%d detector=%s", len(identity.ModelSHA256), identity.DetectorVersion)
	}
	if identity.ModelSHA256 == "" || identity.HelperArchiveSHA256 != "" || identity.DetectorVersion != guardVersion {
		t.Fatalf("case=guard-identity-shape model_sha_len=%d helper_sha_len=%d detector=%s", len(identity.ModelSHA256), len(identity.HelperArchiveSHA256), identity.DetectorVersion)
	}
	// A newly opened backend has not verified the set yet; after the first
	// detection the installer's verified state is visible.
	before := kit.backend.Status()
	if before.ModelID != guardModelID || before.Size != kit.fixture.manifest.Size() || before.Running {
		t.Fatalf("case=guard-status-before installed=%t running=%t size=%d", before.Installed, before.Running, before.Size)
	}
	if _, err := kit.find(t, context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("case=guard-find-failed code=%s", errorCode(err))
	}
	after := kit.backend.Status()
	if !after.Installed || !after.Running || after.Device != privacy.ModelDeviceCPU || after.GPU {
		t.Fatalf("case=guard-status-after installed=%t running=%t cpu=%t", after.Installed, after.Running, after.Device == privacy.ModelDeviceCPU)
	}
}

func TestGuardBackendFindRejectsInvalidInput(t *testing.T) {
	kit := newGuardBackendFixture(t)
	identity := kit.backend.ArtifactIdentity()
	for _, c := range []struct {
		name     string
		ctx      context.Context
		texts    []string
		priority privacy.Priority
		expected privacy.ModelIdentity
		want     string
	}{
		{"nil context", nil, []string{"x"}, privacy.RequestPriority, identity, privacy.CodeInvalid},
		{"bad priority", context.Background(), []string{"x"}, privacy.Priority(9), identity, privacy.CodeInvalid},
		{"other identity", context.Background(), []string{"x"}, privacy.RequestPriority, privacy.ModelIdentity{}, privacy.CodeConfigurationUnavailable},
		{"invalid utf8", context.Background(), []string{"\xff"}, privacy.RequestPriority, identity, privacy.CodeInvalid},
	} {
		result, err := kit.backend.Find(c.ctx, c.texts, c.priority, c.expected)
		if got := findCode(err); got != c.want {
			t.Fatalf("case=%s code=%s want=%s", c.name, got, c.want)
		}
		if len(result.Matches) != 0 || result.ModelArtifact != c.expected {
			t.Fatalf("case=%s matches=%d artifact_sha_len=%d", c.name, len(result.Matches), len(result.ModelArtifact.ModelSHA256))
		}
	}
	if kit.detector.callCount() != 0 || *kit.loader != 0 {
		t.Fatal("case=guard-invalid-input-reached-model")
	}
}

func TestGuardBackendBudgetErrorDoesNotReturnPartialMatchesOrBackOff(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if text == "over budget" {
			return nil, guard.ErrTextTooLarge
		}
		return []guard.Span{{Start: 0, End: 5, Label: "private_person", Score: 0.99}}, nil
	}
	ctx := context.Background()
	if matches, err := kit.find(t, ctx, []string{"hello", "over budget"}); matches != nil || findCode(err) != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-budget-refusal matches=%d code=%s", len(matches), findCode(err))
	}
	if matches, err := kit.find(t, ctx, []string{"hello"}); err != nil || len(matches) != 1 || *kit.loader != 1 {
		t.Fatalf("case=guard-budget-next-find matches=%d loads=%d code=%s", len(matches), *kit.loader, findCode(err))
	}
}

// A request whose texts together exceed the model's fixed per-call tokenizer
// bound is a long, ordinary agent request: the guard path reads it in bounded
// pieces instead of refusing the whole request. Without an adapter every one of
// these was a 413, and the engine reported it as privacy_configuration_
// unavailable.
func TestGuardBackendReadsTextsOverOneCallBound(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.budget = guardCallBytes()
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if at := strings.Index(text, "bob@example.com"); at >= 0 {
			return []guard.Span{{Start: at, End: at + len("bob@example.com"), Label: "email", Score: 0.95}}, nil
		}
		return nil, nil
	}
	// 30 KiB of mixed realistic tool output: far over one call, well under the
	// guard's 256 KiB per-request byte bound.
	var text strings.Builder
	for i := 0; text.Len() < 30<<10; i++ {
		text.WriteString("2026-11-23T12:00:00Z INFO step ")
		text.WriteString(strconv.Itoa(i))
		text.WriteString(" completed: 中文输出 ok\n")
	}
	text.WriteString("contact bob@example.com\n")
	long := text.String()

	matches, err := kit.find(t, context.Background(), []string{"short", long})
	if err != nil {
		t.Fatalf("case=guard-long-text-refused code=%s", findCode(err))
	}
	if len(matches) != 2 {
		t.Fatalf("case=guard-long-text-shape matches=%d", len(matches))
	}
	if len(matches[0]) != 0 {
		t.Fatalf("case=guard-short-text-spans matches=%d", len(matches[0]))
	}
	if len(matches[1]) != 1 {
		t.Fatalf("case=guard-long-text-spans matches=%d", len(matches[1]))
	}
	span := matches[1][0]
	if got := long[span.Start:span.End]; got != "bob@example.com" || span.Label != "private_email" {
		t.Fatalf("case=guard-long-text-span label_len=%d span_len=%d", len(span.Label), span.End-span.Start)
	}
	// The request was read in more than one call and never backed off: a later
	// request is answered at once by the same loaded model.
	if kit.detector.callCount() < 2 {
		t.Fatalf("case=guard-long-text-calls calls=%d", kit.detector.callCount())
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-long-text-backoff fails=%d", guardFailures(kit.backend))
	}
	if _, err := kit.find(t, context.Background(), []string{"after"}); err != nil {
		t.Fatalf("case=guard-after-long-text code=%s", findCode(err))
	}
	if *kit.loader != 1 {
		t.Fatalf("case=guard-long-text-reloaded loads=%d", *kit.loader)
	}
}

// A refusal about the input itself is not a broken detector: it fails that one
// request, leaves the model and any concurrent request alone, and never starts
// the crash backoff.
func TestGuardBackendInputRefusalKeepsModelAndNoBackoff(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if text == "cannot read this" {
			return nil, guard.ErrTextTooLarge
		}
		return nil, nil
	}
	if _, err := kit.find(t, context.Background(), []string{"cannot read this"}); findCode(err) != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-input-refusal code=%s", findCode(err))
	}
	if status := kit.backend.Status(); !status.Running || status.ErrorCode != privacy.CodePayloadTooLarge || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-input-refusal-status running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if guardFailures(kit.backend) != 0 {
		t.Fatalf("case=guard-input-refusal-backoff fails=%d", guardFailures(kit.backend))
	}
	if _, err := kit.find(t, context.Background(), []string{"fine"}); err != nil {
		t.Fatalf("case=guard-input-refusal-next code=%s", findCode(err))
	}
	if status := kit.backend.Status(); status.ErrorCode != "" || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-input-refusal-cleared code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if *kit.loader != 1 {
		t.Fatalf("case=guard-input-refusal-reloaded loads=%d", *kit.loader)
	}
}

func TestGuardBackendMapsLabelsAndThreshold(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if text == "mail bob@example.com" {
			return []guard.Span{
				{Start: 5, End: 20, Label: "email", Score: 0.9},
				{Start: 0, End: 4, Label: "private_person", Score: guard.MinScore - 0.01},
				{Start: 5, End: 20, Label: "phone", Score: 0.7},
			}, nil
		}
		return []guard.Span{
			{Start: 0, End: 1, Label: "account", Score: 0.95},
			{Start: 1, End: 2, Label: "payment_card", Score: 0.95},
			{Start: 2, End: 3, Label: "common_secret", Score: 0.95},
			{Start: 3, End: 4, Label: "url", Score: 0.95},
			{Start: 4, End: 5, Label: "ip_address", Score: 0.95},
			{Start: 5, End: 6, Label: "private_date", Score: 0.95},
		}, nil
	}
	matches, err := kit.find(t, context.Background(), []string{"mail bob@example.com", "abcdef"})
	if err != nil {
		t.Fatalf("case=guard-find-failed code=%s", errorCode(err))
	}
	if want := [][]privacy.Found{{{Start: 5, End: 20, Label: "private_email"}}, {
		{Start: 0, End: 1, Label: "account_number"},
		{Start: 1, End: 2, Label: "account_number"},
		{Start: 2, End: 3, Label: "secret"},
		{Start: 3, End: 4, Label: "private_url"},
		{Start: 4, End: 5, Label: "private_url"},
		{Start: 5, End: 6, Label: "private_date"},
	}}; !reflect.DeepEqual(matches, want) {
		t.Errorf("case=guard-mapped-mismatch got_count=%d want_count=%d", len(matches), len(want))
	}
}

func TestGuardBackendFailsWholeTextOnUnknownLabelOrBadSpan(t *testing.T) {
	for _, c := range []struct {
		name  string
		spans []guard.Span
	}{
		{"unknown label", []guard.Span{{Start: 0, End: 3, Label: "mystery", Score: 0.99}}},
		{"span past text", []guard.Span{{Start: 0, End: 9, Label: "email", Score: 0.99}}},
		{"span mid rune", []guard.Span{{Start: 2, End: 4, Label: "email", Score: 0.99}}},
		{"reversed span", []guard.Span{{Start: 2, End: 1, Label: "email", Score: 0.99}}},
		{"nonfinite score", []guard.Span{{Start: 0, End: 1, Label: "email", Score: math.NaN()}}},
		{"score out of range", []guard.Span{{Start: 0, End: 1, Label: "email", Score: 1.1}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			kit := newGuardBackendFixture(t)
			kit.detector.spans = func(string) ([]guard.Span, error) { return c.spans, nil }
			matches, err := kit.find(t, context.Background(), []string{"aébc"})
			if got := findCode(err); got != privacy.CodeConfigurationUnavailable {
				t.Fatalf("case=guard-bad-span-code code=%s", got)
			}
			if matches != nil {
				t.Fatalf("case=guard-bad-span-partial matches=%d", len(matches))
			}
		})
	}
}

func TestGuardBackendCachesOnlyValidatedSpans(t *testing.T) {
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)
	detector := &fakeGuardDetector{spans: func(string) ([]guard.Span, error) {
		return []guard.Span{{Start: 5, End: 20, Label: "email", Score: 0.9}}, nil
	}}
	keys := &keyHolder{}
	keys.set([]byte("guard-synthetic-session-key-material"))
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{CacheKey: keys.get}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) { return detector, nil })
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	}()
	text := "mail bob@example.com"
	first, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=guard-find-failed code=%s", errorCode(err))
	}
	if want := [][]privacy.Found{{{Start: 5, End: 20, Label: "private_email"}}}; !reflect.DeepEqual(first.Matches, want) {
		t.Fatalf("case=guard-first-mismatch spans=%d", len(first.Matches))
	}
	second, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=guard-cached-find-failed code=%s", errorCode(err))
	}
	if !reflect.DeepEqual(second.Matches, first.Matches) || detector.callCount() != 1 {
		t.Fatalf("case=guard-cache-miss calls=%d", detector.callCount())
	}
	if err := backend.ResetCache(context.Background()); err != nil {
		t.Fatalf("case=guard-reset-failed code=%s", errorCode(err))
	}
	third, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=guard-post-reset-find-failed code=%s", errorCode(err))
	}
	if !reflect.DeepEqual(third.Matches, first.Matches) || detector.callCount() != 2 {
		t.Fatalf("case=guard-reset-not-fenced calls=%d", detector.callCount())
	}
}

// The default detector shares the scheduling queue: while the worker is busy,
// real requests wait instead of being refused at the former bound of eight.
func TestGuardBackendQueuesRequestsBeyondFormerBound(t *testing.T) {
	const waiting = 20
	kit := newGuardBackendFixture(t)
	gate := make(chan struct{})
	kit.detector.gate = gate
	outcomes := make(chan error, waiting+1)
	find := func(text string) {
		go func() {
			_, err := kit.find(t, context.Background(), []string{text})
			outcomes <- err
		}()
	}
	find("active")
	waitGuardInference(t, kit.detector)
	for index := 0; index < waiting; index++ {
		find("queued " + strconv.Itoa(index))
	}
	deadline := time.Now().Add(10 * time.Second)
	for kit.backend.Status().Waiting != waiting {
		if time.Now().After(deadline) {
			t.Fatalf("case=guard-waiting-count got=%d want=%d", kit.backend.Status().Waiting, waiting)
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(gate)
	for index := 0; index <= waiting; index++ {
		select {
		case err := <-outcomes:
			if err != nil {
				t.Fatalf("case=guard-queued-find-failed code=%s", findCode(err))
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=guard-queued-find-stuck")
		}
	}
}

func TestGuardBackendCanceledFindReturnsNoResult(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := make(chan struct{})
	kit.detector.gate = gate
	ctx, cancel := context.WithCancel(context.Background())
	outcome := make(chan error, 1)
	go func() {
		_, err := kit.find(t, ctx, []string{"hello"})
		outcome <- err
	}()
	waitGuardInference(t, kit.detector)
	cancel()
	select {
	case err := <-outcome:
		if got := findCode(err); got != privacy.CodeCanceled {
			t.Fatalf("case=guard-canceled-code code=%s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("case=guard-canceled-find-stuck")
	}
	close(gate)
	waitGuardIdle(t, kit.backend)
	if got := int(*kit.loader); got != 1 {
		t.Fatalf("case=guard-canceled-loader-calls calls=%d", got)
	}
}

func TestGuardBackendLoadFailureBacksOff(t *testing.T) {
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)
	loads := 0
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			loads++
			return nil, codeError(CodeHelperFailed)
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	}()
	for attempt := 0; attempt < 2; attempt++ {
		_, err := backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity())
		if got := findCode(err); got != privacy.CodeConfigurationUnavailable {
			t.Fatalf("case=guard-load-failure-code attempt=%d code=%s", attempt, got)
		}
	}
	if loads != 1 {
		t.Fatalf("case=guard-failure-retried calls=%d", loads)
	}
	if code := backend.Status().ErrorCode; code != CodeHelperFailed {
		t.Fatalf("case=guard-failure-status code=%s", code)
	}
}

func TestGuardBackendVerifyLoadsNothing(t *testing.T) {
	kit := newGuardBackendFixture(t)
	if err := kit.backend.Verify(context.Background()); err != nil {
		t.Fatalf("case=guard-verify-failed code=%s", errorCode(err))
	}
	if *kit.loader != 0 || kit.detector.callCount() != 0 || kit.backend.Status().Running {
		t.Fatal("case=guard-verify-loaded-model")
	}
	if !kit.backend.Status().Installed {
		t.Fatal("case=guard-verify-not-installed")
	}
}

func TestGuardBackendRemoveUnloadsAndRefusesFind(t *testing.T) {
	kit := newGuardBackendFixture(t)
	if _, err := kit.find(t, context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("case=guard-find-failed code=%s", errorCode(err))
	}
	if !kit.backend.Status().Running {
		t.Fatal("case=guard-model-not-running")
	}
	if err := kit.backend.Remove(context.Background()); err != nil {
		t.Fatalf("case=guard-remove-failed code=%s", errorCode(err))
	}
	if status := kit.backend.Status(); status.Installed || status.Running {
		t.Fatalf("case=guard-remove-status installed=%t running=%t", status.Installed, status.Running)
	}
	for _, asset := range kit.fixture.manifest.Files {
		if _, err := os.Lstat(guardAssetPath(kit.fixture.dir, asset)); !os.IsNotExist(err) {
			t.Fatalf("case=guard-remove-left name=%s", asset.Name)
		}
	}
	_, err := kit.find(t, context.Background(), []string{"hello"})
	if got := findCode(err); got != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-removed-find code=%s", got)
	}
}

func TestGuardBackendRemoveCancelsAndJoinsInference(t *testing.T) {
	kit := newGuardBackendFixture(t)
	gate := make(chan struct{})
	defer close(gate)
	kit.detector.gate = gate
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	outcome := make(chan error, 1)
	go func() {
		_, err := kit.find(t, ctx, []string{"hello"})
		outcome <- err
	}()
	waitGuardInference(t, kit.detector)
	if err := kit.backend.Remove(ctx); err != nil {
		t.Fatalf("case=guard-active-remove-failed code=%s", findCode(err))
	}
	select {
	case err := <-outcome:
		if got := findCode(err); got != privacy.CodeCanceled {
			t.Fatalf("case=guard-active-remove-find-code code=%s", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("remove returned before affected inference ended")
	}
}

func TestGuardBackendIdleUnloadsModel(t *testing.T) {
	kit := newGuardBackendFixture(t)
	clock := newTestClock()
	kit.backend.after = clock.After
	if _, err := kit.find(t, context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("case=guard-idle-first-find-failed code=%s", findCode(err))
	}
	deadline := time.Now().Add(time.Second)
	for clock.last() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	timer := clock.last()
	if timer == nil || timer.d != idleTimeout {
		t.Fatal("running model did not arm an idle unload")
	}
	timer.ch <- clock.Now()
	deadline = time.Now().Add(time.Second)
	for kit.backend.Status().Running {
		if time.Now().After(deadline) {
			t.Fatal("model still running after idle timer expired")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := kit.find(t, context.Background(), []string{"hello"}); err != nil || *kit.loader != 2 {
		t.Fatalf("case=guard-idle-reload code=%s loads=%d", findCode(err), *kit.loader)
	}
}

func TestGuardBackendContainsInferencePanic(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.spans = func(string) ([]guard.Span, error) { panic("synthetic private payload") }
	matches, err := kit.find(t, context.Background(), []string{"hello"})
	if matches != nil || findCode(err) != privacy.CodeConfigurationUnavailable {
		t.Fatal("model panic did not return a fixed failure with no matches")
	}
	if status := kit.backend.Status(); status.Running || status.ErrorCode != CodeHelperFailed {
		t.Fatalf("case=guard-panic-not-unloaded running=%t code=%s", status.Running, status.ErrorCode)
	}
}

func TestGuardBackendCloseIsIdempotentAndRefusesFind(t *testing.T) {
	kit := newGuardBackendFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := kit.backend.Close(ctx); err != nil {
		t.Fatalf("case=guard-close-failed code=%s", errorCode(err))
	}
	if err := kit.backend.Close(ctx); err != nil {
		t.Fatalf("case=guard-close-again code=%s", errorCode(err))
	}
	_, err := kit.find(t, context.Background(), []string{"hello"})
	if got := findCode(err); got != privacy.CodeCanceled {
		t.Fatalf("case=guard-find-after-close code=%s", got)
	}
	if *kit.loader != 0 {
		t.Fatalf("case=guard-close-loaded-model calls=%d", *kit.loader)
	}
	if receipt, err := kit.backend.StartDownload(); findCode(err) != privacy.CodeCanceled {
		t.Fatalf("case=guard-download-after-close state=%s code=%s", receipt.State, findCode(err))
	}
}

func TestGuardBackendDownloadDelegation(t *testing.T) {
	f := newGuardFixture(t)
	f.server.mu.Lock()
	f.server.slowPath = "/" + f.manifest.Files[0].RelPath
	f.server.chunkDelay = 5 * time.Millisecond
	f.server.chunk = 4
	f.server.mu.Unlock()
	loads := 0
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			loads++
			return &fakeGuardDetector{}, nil
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	}()
	receipt, err := backend.StartDownload()
	if err != nil || receipt.State != ReceiptDownloading || receipt.OperationID == "" {
		t.Fatalf("case=guard-backend-start state=%s op_len=%d", receipt.State, len(receipt.OperationID))
	}
	if status := backend.Status(); !status.Downloading || status.Installed {
		t.Fatalf("case=guard-backend-downloading downloading=%t installed=%t", status.Downloading, status.Installed)
	}
	part := guardPartPath(f.dir, f.manifest.Files[0])
	deadline := time.Now().Add(10 * time.Second)
	for {
		if info, err := os.Lstat(part); err == nil && info.Size() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("case=guard-backend-no-part")
		}
		time.Sleep(2 * time.Millisecond)
	}
	backend.CancelDownload()
	waitGuardOperation(t, backend.installer)
	if status := backend.Status(); status.Installed || status.Downloading || status.ErrorCode != "" {
		t.Fatalf("case=guard-backend-cancel installed=%t downloading=%t code=%s", status.Installed, status.Downloading, status.ErrorCode)
	}
	// A second StartDownload resumes the retained part and completes the install.
	f.server.mu.Lock()
	f.server.slowPath = ""
	f.server.mu.Unlock()
	if _, err := backend.StartDownload(); err != nil {
		t.Fatalf("case=guard-backend-resume-start code=%s", errorCode(err))
	}
	waitGuardOperation(t, backend.installer)
	if !backend.Status().Installed {
		t.Fatal("case=guard-backend-resume-not-installed")
	}
	if err := backend.Verify(context.Background()); err != nil {
		t.Fatalf("case=guard-backend-verify code=%s", errorCode(err))
	}
	if loads != 0 {
		t.Fatalf("case=guard-backend-download-loaded-model calls=%d", loads)
	}
}

// A missing or unverified asset set is installer state, not a model crash. A
// request that found no model must not start a crash backoff: once the install
// completes, the very next request has to load and answer instead of waiting
// out the 30 second first delay.
func TestGuardBackendMissingAssetsDoNotBackOff(t *testing.T) {
	f := newGuardFixture(t)
	loads := 0
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			loads++
			return &fakeGuardDetector{}, nil
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	}()

	_, err = backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if got := findCode(err); got != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-missing-model-code code=%s", got)
	}
	backend.mu.Lock()
	fails := backend.fails
	backend.mu.Unlock()
	if fails != 0 || loads != 0 {
		t.Fatalf("case=guard-missing-model-backoff fails=%d loads=%d", fails, loads)
	}

	startGuardAndWait(t, backend.installer)
	if !backend.Status().Installed {
		t.Fatalf("case=guard-install-not-complete code=%s", backend.Status().ErrorCode)
	}
	started := time.Now()
	if _, err := backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=guard-installed-find-code code=%s", findCode(err))
	}
	if elapsed := time.Since(started); elapsed >= backoffBase {
		t.Fatalf("case=guard-installed-find-waited elapsed_ns=%d", int64(elapsed))
	}
	if loads != 1 {
		t.Fatalf("case=guard-installed-loads loads=%d", loads)
	}
	backend.mu.Lock()
	fails = backend.fails
	backend.mu.Unlock()
	if fails != 0 {
		t.Fatalf("case=guard-installed-fails fails=%d", fails)
	}
}

func TestGuardBackendInvalidCredentialDoesNotDelayFirstFindAfterInstall(t *testing.T) {
	f := newGuardFixture(t)
	loads := 0
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(ctx context.Context, credential *guardCredential, installer *guardInstaller) (guardDetector, error) {
			loads++
			if loads == 1 {
				// Replace a pinned file between Verify and consume. The real
				// loader must reject the credential before any parser runs.
				if err := os.Remove(guardAssetPath(f.dir, f.manifest.Files[0])); err != nil {
					return nil, err
				}
			}
			if _, err := installer.consume(ctx, credential); err != nil {
				return nil, err
			}
			return &fakeGuardDetector{}, nil
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	t.Cleanup(func() { _ = backend.Close(context.Background()) })
	// Keep time fixed so a genuine backoff cannot expire in this test.
	backend.now = func() time.Time { return time.Unix(1, 0) }
	startGuardAndWait(t, backend.installer)
	find := func() (privacy.FindResult, error) {
		return backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity())
	}
	if result, err := find(); findCode(err) != privacy.CodeConfigurationUnavailable || result.Matches != nil {
		t.Fatalf("case=guard-invalid-credential matches=%d code=%s", len(result.Matches), findCode(err))
	}
	startGuardAndWait(t, backend.installer)
	if status := backend.Status(); !status.Installed {
		t.Fatalf("reinstall did not finish: code=%s", status.ErrorCode)
	}
	if result, err := find(); err != nil || len(result.Matches) != 1 {
		t.Fatalf("case=guard-first-find-after-reinstall matches=%d code=%s", len(result.Matches), findCode(err))
	}
}

func TestGuardBackendCleanupErrorIsReported(t *testing.T) {
	kit := newGuardBackendFixture(t)
	// A removed artifact is reported as a fixed failure, never as success.
	for _, asset := range kit.fixture.manifest.Files {
		if err := os.Remove(guardAssetPath(kit.fixture.dir, asset)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("case=guard-artifact-remove-failed")
		}
	}
	if _, err := kit.find(t, context.Background(), []string{"hello"}); err == nil {
		t.Fatal("case=guard-missing-artifact-detected")
	} else if got := findCode(err); got != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-missing-artifact-code code=%s", got)
	}
}
