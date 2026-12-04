package privacy

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

// engineFinder is a deterministic detector double. It records every engine it
// was asked for, so a test can prove which cache and forward path a fallback
// used. The production detector boundaries are covered by the pii package.
type engineFinder struct {
	mu      sync.Mutex
	ortErr  error
	ortWait time.Duration
	goCalls [][]string
	ortFind [][]string
	ortHit  map[string][]Found
	// cachedFirstHit is returned only by the first cache-only read, so a test
	// can make the first attempt appear partially settled before it fails.
	cachedFirstHit map[string][]Found
	cachedCalls    int
	// ortSequence overrides ortErr per Find call.
	ortSequence []error
	trial       bool
	cacheModes  []string
	findModes   []string
	goHit       map[string][]Found
	actual      ModelIdentity
	presel      string
}

func (f *engineFinder) Find(ctx context.Context, texts []string, _ Priority, expected ModelIdentity) (FindResult, error) {
	engine, _, _ := ModelEngineFromContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if engine == ModelEngineORT {
		f.findModes = append(f.findModes, ortTestMode(ctx))
		call := len(f.ortFind)
		f.ortFind = append(f.ortFind, append([]string(nil), texts...))
		if f.ortSequence != nil && call < len(f.ortSequence) {
			if err := f.ortSequence[call]; err != nil {
				return FindResult{ModelArtifact: expected, Wait: f.ortWait}, err
			}
		} else if f.ortErr != nil {
			return FindResult{ModelArtifact: expected, Wait: f.ortWait}, f.ortErr
		}
		out := make([][]Found, len(texts))
		for i, text := range texts {
			out[i] = f.goHit[text]
		}
		return FindResult{Matches: out, ModelArtifact: expected, ActualModelArtifact: f.actual}, nil
	}
	f.goCalls = append(f.goCalls, append([]string(nil), texts...))
	out := make([][]Found, len(texts))
	for i, text := range texts {
		out[i] = f.goHit[text]
	}
	return FindResult{Matches: out, ModelArtifact: expected}, nil
}

func (f *engineFinder) FindCached(ctx context.Context, texts []string, expected ModelIdentity) (CachedFindResult, error) {
	engine, _, _ := ModelEngineFromContext(ctx)
	result := CachedFindResult{ModelArtifact: expected, Hits: make([]bool, len(texts)), Matches: make([][]Found, len(texts))}
	if engine != ModelEngineORT {
		return result, nil
	}
	f.cacheModes = append(f.cacheModes, ortTestMode(ctx))
	hits := f.ortHit
	if f.cachedFirstHit != nil {
		if f.cachedCalls == 0 {
			hits = f.cachedFirstHit
		} else {
			hits = nil
		}
	}
	f.cachedCalls++
	for i, text := range texts {
		if spans, ok := hits[text]; ok {
			result.Hits[i] = true
			result.Matches[i] = spans
			result.ActualModelArtifact = f.actual
		}
	}
	return result, nil
}

func (f *engineFinder) PreselectModelEngine(ModelIdentity, string, int) (string, int) {
	if f.presel == "" {
		return ModelEngineORT, 2
	}
	return f.presel, 2
}

func (f *engineFinder) PreselectModelEngineVariant(expected ModelIdentity, engine string, threads int) (string, int, bool) {
	engine, threads = f.PreselectModelEngine(expected, engine, threads)
	return engine, threads, f.trial
}

func ortTestMode(ctx context.Context) string {
	fp16, exact := ModelEngineFP16FromContext(ctx)
	if !exact {
		return "unspecified"
	}
	if fp16 {
		return "fp16"
	}
	return "int8"
}

func ortTestPolicy(engine string) Policy {
	settings := Settings{
		Enabled:            true,
		Secrets:            true,
		ModelEnabled:       true,
		ModelID:            ModelAstrLinkGuard,
		ModelEngine:        engine,
		ModelEngineThreads: 2,
	}
	return Policy{
		data:  &policyData{settings: settings},
		model: ModelIdentity{ModelSHA256: "model", DetectorVersion: "guard-test", Target: "test-arm64"},
	}
}

func TestEngineDiscardsORTMixedBatchAndRetriesOriginalTextsOnGo(t *testing.T) {
	actual := ModelIdentity{ModelSHA256: "model", DetectorVersion: "guard-test", Target: "test-arm64", Engine: ModelEngineORT}
	finder := &engineFinder{
		ortErr: fallbackError(&Error{Code: CodeConfigurationUnavailable}),
		ortHit: map[string][]Found{
			// A valid ORT empty hit must not stand in for the Go result of the
			// same text after the batch falls back.
			"a": nil,
		},
		goHit: map[string][]Found{
			"a": {{Start: 0, End: 1, Label: "private_person"}},
			"b": {{Start: 1, End: 2, Label: "private_email"}},
		},
		actual: actual,
	}
	e := NewEngine(nil, finder)
	batch, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a", "b"}, RequestPriority)
	if err != nil {
		t.Fatalf("case=engine-fallback-failed code=%d", StatusCode(err))
	}
	if len(finder.ortFind) != 1 || len(finder.goCalls) != 1 {
		t.Fatalf("case=engine-fallback-calls ort=%d go=%d", len(finder.ortFind), len(finder.goCalls))
	}
	if !reflect.DeepEqual(finder.goCalls[0], []string{"a", "b"}) {
		t.Fatalf("case=engine-fallback-texts count=%d", len(finder.goCalls[0]))
	}
	if len(batch.matches) != 2 || len(batch.matches[0]) != 1 || batch.matches[0][0].Label != "private_person" {
		t.Fatalf("case=engine-fallback-mixed matches=%d", len(batch.matches))
	}
	if batch.actual != (ModelIdentity{}) {
		t.Fatalf("case=engine-fallback-actual zero=%t", batch.actual == (ModelIdentity{}))
	}
}

func fallbackError(err error) error {
	return errors.Join(ErrDetectorFallback, err)
}

func fp16FallbackError(err error) error {
	return errors.Join(ErrDetectorFP16Fallback, err)
}

func TestEngineRetriesOriginalTextsOnSignedINT8AfterFP16Failure(t *testing.T) {
	actual := ModelIdentity{ModelSHA256: "model", DetectorVersion: "guard-test", Target: "test-arm64", Engine: ModelEngineORT}
	finder := &engineFinder{
		trial:       true, // Still enabled when the first attempt returns an error.
		ortSequence: []error{fp16FallbackError(&Error{Code: CodeConfigurationUnavailable}), nil},
		// The failed attempt happened to settle "a" from a cache-like hit. It
		// must not mask the signed attempt from receiving the original order.
		cachedFirstHit: map[string][]Found{"a": nil},
		ortHit:         map[string][]Found{"b": {{Start: 1, End: 2, Label: "private_email"}}},
		actual:         actual,
	}
	e := NewEngine(nil, finder)
	batch, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a", "b"}, RequestPriority)
	if err != nil {
		t.Fatalf("case=fp16-int8 code=%d", StatusCode(err))
	}
	if len(finder.ortFind) != 2 {
		t.Fatalf("case=fp16-int8 ort_calls=%d", len(finder.ortFind))
	}
	wantModes := []string{"fp16", "int8"}
	if !reflect.DeepEqual(finder.cacheModes, wantModes) || !reflect.DeepEqual(finder.findModes, wantModes) {
		t.Fatalf("variant changed or was not frozen: cache=%v find=%v", finder.cacheModes, finder.findModes)
	}
	if got := finder.ortFind[1]; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("case=fp16-int8 retry_texts=%d", len(got))
	}
	if len(finder.goCalls) != 0 {
		t.Fatalf("case=fp16-int8 go_calls=%d", len(finder.goCalls))
	}
	if batch.actual != actual {
		t.Fatalf("case=fp16-int8 actual=%s", batch.actual.Engine)
	}
}

func TestEngineRetriesOriginalTextsOnGoAfterFP16AndSignedFailures(t *testing.T) {
	finder := &engineFinder{
		trial:       true,
		ortSequence: []error{fp16FallbackError(&Error{Code: CodeConfigurationUnavailable}), fallbackError(&Error{Code: CodeConfigurationUnavailable})},
		goHit: map[string][]Found{
			"a": {{Start: 0, End: 1, Label: "private_person"}},
			"b": {{Start: 1, End: 2, Label: "private_email"}},
		},
	}
	e := NewEngine(nil, finder)
	batch, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a", "b"}, RequestPriority)
	if err != nil {
		t.Fatalf("case=fp16-go code=%d", StatusCode(err))
	}
	if len(finder.ortFind) != 2 || len(finder.goCalls) != 1 {
		t.Fatalf("case=fp16-go ort=%d go=%d", len(finder.ortFind), len(finder.goCalls))
	}
	if got := finder.goCalls[0]; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("case=fp16-go go_texts=%d", len(got))
	}
	if len(batch.matches) != 2 || len(batch.matches[0]) != 1 || batch.actual != (ModelIdentity{}) {
		t.Fatalf("case=fp16-go result matches=%d actual=%t", len(batch.matches), batch.actual != (ModelIdentity{}))
	}
}

func TestEngineDoesNotFallbackOnCanceledParent(t *testing.T) {
	finder := &engineFinder{ortErr: fallbackError(&Error{Code: CodeConfigurationUnavailable})}
	e := NewEngine(nil, finder)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.detectTexts(ctx, ortTestPolicy(ModelEngineORT), []string{"a"}, RequestPriority); err == nil || StatusCode(err) != 499 {
		t.Fatalf("case=engine-canceled status=%d", StatusCode(err))
	}
	if len(finder.goCalls) != 0 {
		t.Fatalf("case=engine-canceled-fallback calls=%d", len(finder.goCalls))
	}
}

func TestEngineDoesNotFallbackOnPolicyOrAdmissionRefusal(t *testing.T) {
	finder := &engineFinder{ortErr: &Error{Code: CodeConfigurationUnavailable}}
	e := NewEngine(nil, finder)
	if _, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a"}, RequestPriority); err == nil || errors.Is(err, ErrDetectorFallback) {
		t.Fatalf("case=engine-nonfallback fallback=%t", errors.Is(err, ErrDetectorFallback))
	}
	if len(finder.goCalls) != 0 {
		t.Fatalf("case=engine-nonfallback-calls calls=%d", len(finder.goCalls))
	}
}

func TestEnginePreselectGoSkipsORTAttemptEntirely(t *testing.T) {
	finder := &engineFinder{presel: ModelEngineGo, goHit: map[string][]Found{"a": {{0, 1, "private_person"}}}}
	e := NewEngine(nil, finder)
	batch, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a"}, RequestPriority)
	if err != nil || len(batch.matches[0]) != 1 {
		t.Fatalf("case=engine-preselect err_code=%d matches=%d", StatusCode(err), len(batch.matches))
	}
	if len(finder.ortFind) != 0 || len(finder.goCalls) != 1 {
		t.Fatalf("case=engine-preselect-calls ort=%d go=%d", len(finder.ortFind), len(finder.goCalls))
	}
}

func TestEngineActualIdentityOnORTCachedHit(t *testing.T) {
	actual := ModelIdentity{ModelSHA256: "model", DetectorVersion: "guard-test", Target: "test-arm64", Engine: ModelEngineORT}
	finder := &engineFinder{
		ortHit: map[string][]Found{"a": {{0, 1, "private_person"}}},
		actual: actual,
	}
	e := NewEngine(nil, finder)
	batch, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineORT), []string{"a"}, RequestPriority)
	if err != nil || len(batch.matches[0]) != 1 {
		t.Fatalf("case=engine-ort-cache err_code=%d matches=%d", StatusCode(err), len(batch.matches))
	}
	if batch.actual != actual {
		t.Fatalf("case=engine-ort-cache-actual equal=%t", batch.actual == actual)
	}
	// The frozen policy identity is unchanged: only the actual result carries
	// the engine discriminator.
	if got := ortTestPolicy(ModelEngineORT).ModelArtifact(); got.Engine != "" {
		t.Fatalf("case=engine-policy-identity engine_len=%d", len(got.Engine))
	}
}

func TestEngineGoPolicyNeverAttemptsORT(t *testing.T) {
	finder := &engineFinder{goHit: map[string][]Found{"a": {{0, 1, "private_person"}}}}
	e := NewEngine(nil, finder)
	if _, err := e.detectTexts(context.Background(), ortTestPolicy(ModelEngineGo), []string{"a"}, RequestPriority); err != nil {
		t.Fatalf("case=engine-go err_code=%d", StatusCode(err))
	}
	if len(finder.ortFind) != 0 {
		t.Fatalf("case=engine-go-calls ort=%d", len(finder.ortFind))
	}
}

// engineDeadlineContext reports a deadline already in the past while its Err
// still reads nil.
type engineDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c engineDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

// A fallback-marked ORT failure racing a caller deadline that has not yet
// published Err must not start the Go retry: the request's own bound won.
func TestEngineDoesNotFallbackWhenDeadlineElapsedBeforeErr(t *testing.T) {
	finder := &engineFinder{ortErr: fallbackError(context.DeadlineExceeded)}
	e := NewEngine(nil, finder)
	ctx := engineDeadlineContext{Context: context.Background(), deadline: time.Now().Add(-time.Second)}
	if _, err := e.detectTexts(ctx, ortTestPolicy(ModelEngineORT), []string{"a"}, RequestPriority); err == nil || StatusCode(err) != 504 {
		t.Fatalf("case=engine-deadline status=%d", StatusCode(err))
	}
	if len(finder.goCalls) != 0 {
		t.Fatalf("case=engine-deadline-fallback calls=%d", len(finder.goCalls))
	}
}
