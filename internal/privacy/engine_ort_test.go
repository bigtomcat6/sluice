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
	goHit   map[string][]Found
	actual  ModelIdentity
	presel  string
}

func (f *engineFinder) Find(ctx context.Context, texts []string, _ Priority, expected ModelIdentity) (FindResult, error) {
	engine, _, _ := ModelEngineFromContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if engine == ModelEngineORT {
		f.ortFind = append(f.ortFind, append([]string(nil), texts...))
		if f.ortErr != nil {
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
	for i, text := range texts {
		if spans, ok := f.ortHit[text]; ok {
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
