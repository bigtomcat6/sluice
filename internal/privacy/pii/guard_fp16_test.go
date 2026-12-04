package pii

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guardort"
)

func syntheticFP16Config(t *testing.T, backend *GuardBackend, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), guardFP16ModelName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	backend.mu.Lock()
	backend.fp16 = &guardFP16Config{path: path, size: int64(len(raw)), sha: hex.EncodeToString(sum[:])}
	backend.fp16Gone = false
	backend.mu.Unlock()
	return path
}

func TestGuardFP16StagesVerifiedBytesAndKeepsNoCache(t *testing.T) {
	f := newGuardFixture(t)
	useSyntheticORTTokenizer(t, f)
	backend := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, nil)

	raw := []byte("synthetic pinned fp16 model bytes")
	syntheticFP16Config(t, backend, raw)

	var staged []byte
	var launchedFP16 bool
	var inferred atomic.Int32
	backend.startORT = func(_ context.Context, _ guardort.Artifact, modelDir string, _ int, fp16 bool) (guardORTProcess, error) {
		launchedFP16 = fp16
		var err error
		staged, err = os.ReadFile(filepath.Join(modelDir, guardFP16ModelName))
		if err != nil {
			return nil, guardort.ErrUnavailable
		}
		return &observedORTProcess{fakeORTProcess: &fakeORTProcess{}, onInfer: func([]int) { inferred.Add(1) }}, nil
	}

	result, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"x"}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=fp16-find code=%s", errorCode(err))
	}
	if !launchedFP16 || !strings.EqualFold(string(staged), string(raw)) {
		t.Fatalf("case=fp16-staging launched=%t bytes=%d", launchedFP16, len(staged))
	}
	if result.ActualModelArtifact != backend.fp16Identity || result.ActualModelArtifact.Engine != privacy.ModelEngineORT ||
		result.ActualModelArtifact.ModelSHA256 != guardFP16ModelSHA256 {
		t.Fatalf("case=fp16-actual engine=%s model=%s", result.ActualModelArtifact.Engine, result.ActualModelArtifact.ModelSHA256)
	}
	if backend.attachedORTCache() != nil {
		t.Fatal("case=fp16-cache an INT8 cache was created")
	}
	if _, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"x"}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=fp16-second-find code=%s", errorCode(err))
	}
	if got := inferred.Load(); got != 2 {
		t.Fatalf("case=fp16-cache infer_calls=%d", got)
	}
	if cache := backend.engineCache(guardEngineORTFP16); cache != nil {
		t.Fatal("case=fp16-cache engine returned a cache")
	}
	if key, ok := backend.cacheKeyForEngine(guardEngineORTFP16); ok {
		t.Fatalf("case=fp16-cache derived a cache key tag=%d", len(key.tag))
	}
	if backend.engineClaims(guardEngineORTFP16) == backend.engineClaims(guardEngineORT) {
		t.Fatal("case=fp16-claims shared the INT8 claim scope")
	}
	cached, err := backend.FindCached(guardEngineContext(privacy.ModelEngineORT, 2), []string{"x"}, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=fp16-cached code=%s", errorCode(err))
	}
	if len(cached.Hits) != 1 || cached.Hits[0] {
		t.Fatal("case=fp16-cached read a persistent result")
	}
}

func TestGuardFP16BadPinDisablesTrialThenSignedInt8Runs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
		sha   string
	}{
		{name: "missing", write: false},
		{name: "corrupt", write: true, sha: strings.Repeat("0", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuardFixture(t)
			useSyntheticORTTokenizer(t, f)
			detector := &fakeGuardDetector{}
			backend := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, detector)

			raw := []byte("synthetic fp16 bytes")
			path := filepath.Join(t.TempDir(), guardFP16ModelName)
			if tc.write {
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sum := sha256.Sum256(raw)
			if tc.sha == "" {
				tc.sha = hex.EncodeToString(sum[:])
			}
			backend.mu.Lock()
			backend.fp16 = &guardFP16Config{path: path, size: int64(len(raw)), sha: tc.sha}
			backend.mu.Unlock()
			backend.startORT = func(context.Context, guardort.Artifact, string, int, bool) (guardORTProcess, error) {
				return &fakeORTProcess{}, nil
			}

			_, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity())
			if err == nil || !errors.Is(err, privacy.ErrDetectorFP16Fallback) {
				t.Fatalf("case=fp16-bad-pin err_code=%s fallback=%t", errorCode(err), errors.Is(err, privacy.ErrDetectorFP16Fallback))
			}
			if backend.fp16Active() {
				t.Fatal("case=fp16-bad-pin trial stayed active")
			}
			backend.mu.Lock()
			ortFails := backend.ortFails
			backend.mu.Unlock()
			if ortFails != 0 {
				t.Fatalf("case=fp16-bad-pin int8_breaker=%d", ortFails)
			}

			result, err := backend.Find(guardEngineContext(privacy.ModelEngineORT, 2), []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity())
			if err != nil {
				t.Fatalf("case=fp16-bad-pin-int8 code=%s", errorCode(err))
			}
			if result.ActualModelArtifact != backend.ortIdentity {
				t.Fatalf("case=fp16-bad-pin-int8-actual engine=%s", result.ActualModelArtifact.Engine)
			}
		})
	}
}

func TestGuardFP16CancellationDoesNotDisableTrial(t *testing.T) {
	f := newGuardFixture(t)
	useSyntheticORTTokenizer(t, f)
	backend := newGuardEngineFixtureAt(t, f, &fakeGuardDetector{}, nil)
	syntheticFP16Config(t, backend, []byte("synthetic fp16 bytes"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = privacy.WithModelEngine(ctx, privacy.ModelEngineORT, 2)
	if _, err := backend.Find(ctx, []string{"abcd"}, privacy.RequestPriority, backend.ArtifactIdentity()); err == nil || privacy.StatusCode(err) != 499 {
		t.Fatalf("case=fp16-canceled status=%d", privacy.StatusCode(err))
	}
	if !backend.fp16Active() {
		t.Fatal("case=fp16-canceled disabled the trial")
	}
}

func TestGuardFP16RetirementReleasesQueuedJobWithoutReload(t *testing.T) {
	backend := newGuardEngineFixture(t, &fakeGuardDetector{}, &fakeGuardDetector{})
	syntheticFP16Config(t, backend, []byte("synthetic fp16 bytes"))
	entered, fail := make(chan struct{}), make(chan struct{})
	var loads atomic.Int32
	backend.loadORTFP16 = func(ctx context.Context, _ *guardCredential, _ *guardInstaller, _ int) (*guardModel, error) {
		if loads.Add(1) == 1 {
			close(entered)
			select {
			case <-fail:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, guardort.ErrUnavailable
	}
	engine, threads, fp16 := backend.PreselectModelEngineVariant(backend.ArtifactIdentity(), privacy.ModelEngineORT, 2)
	if engine != privacy.ModelEngineORT || !fp16 {
		t.Fatalf("expected trial preselection, got engine=%s fp16=%t", engine, fp16)
	}
	ctx, cancel := context.WithTimeout(privacy.WithModelEngineVariant(context.Background(), engine, threads, fp16), 5*time.Second)
	defer cancel()
	identity := backend.ArtifactIdentity()
	texts := []string{"shared FP16 text"}
	signedCtx := privacy.WithModelEngineVariant(ctx, engine, threads, false)
	if result, err := backend.Find(signedCtx, texts, privacy.RequestPriority, identity); err != nil || result.ActualModelArtifact != backend.ortIdentity {
		t.Fatalf("case=fp16-force-int8 code=%s signed=%t", errorCode(err), result.ActualModelArtifact == backend.ortIdentity)
	}
	first, queued := make(chan error, 1), make(chan error, 1)
	run := func(priority privacy.Priority, done chan<- error) {
		_, err := backend.Find(ctx, texts, priority, identity)
		done <- err
	}
	go run(privacy.RequestPriority, first)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("FP16 load did not start")
	}
	go run(privacy.PreviewPriority, queued)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if _, previews := backend.queue.counts(); previews == 1 {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("second FP16 job was not queued")
		}
	}
	close(fail)
	for _, done := range []<-chan error{first, queued} {
		select {
		case err := <-done:
			if !errors.Is(err, privacy.ErrDetectorFP16Fallback) || privacy.StatusCode(err) != 503 {
				t.Fatalf("case=fp16-retired-job status=%d retry=%t", privacy.StatusCode(err), errors.Is(err, privacy.ErrDetectorFP16Fallback))
			}
		case <-ctx.Done():
			t.Fatal("FP16 job was not released")
		}
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("retired FP16 was loaded %d times, want 1", got)
	}
	if cached, err := backend.FindCached(ctx, texts, identity); err != nil || len(cached.Hits) != 1 || cached.Hits[0] {
		t.Fatalf("case=fp16-retired-cache code=%s hits_len=%d", errorCode(err), len(cached.Hits))
	}
	if _, err := backend.Find(ctx, texts, privacy.RequestPriority, identity); !errors.Is(err, privacy.ErrDetectorFP16Fallback) {
		t.Fatalf("case=fp16-retired-admission code=%s", errorCode(err))
	}
	if cached, err := backend.FindCached(signedCtx, texts, identity); err != nil || len(cached.Hits) != 1 || !cached.Hits[0] {
		t.Fatalf("case=int8-warm-cache code=%s hits_len=%d", errorCode(err), len(cached.Hits))
	}
}

func TestGuardFP16LoadRefusalsDoNotRequestFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"capacity", guardort.ErrCapacity, 503},
		{"canceled", context.Canceled, 499},
		{"deadline", context.DeadlineExceeded, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newGuardEngineFixture(t, &fakeGuardDetector{}, nil)
			syntheticFP16Config(t, backend, []byte("synthetic fp16 bytes"))
			backend.loadORTFP16 = func(context.Context, *guardCredential, *guardInstaller, int) (*guardModel, error) {
				return nil, tc.err
			}
			ctx := privacy.WithModelEngineVariant(context.Background(), privacy.ModelEngineORT, 2, true)
			_, err := backend.Find(ctx, []string{"synthetic"}, privacy.RequestPriority, backend.ArtifactIdentity())
			if privacy.StatusCode(err) != tc.status || errors.Is(err, privacy.ErrDetectorFP16Fallback) || errors.Is(err, privacy.ErrDetectorFallback) {
				t.Fatalf("case=fp16-local-refusal want=%d status=%d", tc.status, privacy.StatusCode(err))
			}
			if !backend.fp16Active() {
				t.Fatal("request-local refusal disabled the trial")
			}
		})
	}
}
