package privacy

import (
	"context"
	"errors"
)

// ErrDetectorFallback marks a detector attempt that failed before producing a
// complete result and may be retried on the legacy in-process engine while the
// caller's own bound is still live. It is an internal boundary marker: the
// existing typed privacy code remains in the error chain and is what a caller
// sees if the fallback also fails.
var ErrDetectorFallback = errors.New("privacy detector fallback")

// ErrDetectorFP16Fallback marks a failed experimental FP16 CoreML session
// attempt. The parent engine retries the original texts on the signed INT8
// helper before its existing Go fallback. It is internal and never a wire
// value.
var ErrDetectorFP16Fallback = errors.New("privacy detector fp16 fallback")

// ModelEnginePreselector is implemented by a detector that can answer which
// engine it would use before any cache lookup or queue admission. The engine
// request comes from the frozen policy; the detector reports the live breaker
// state and never starts or loads anything here.
type ModelEnginePreselector interface {
	PreselectModelEngine(expected ModelIdentity, engine string, threads int) (string, int)
}

// ModelEngineVariantPreselector freezes which helper variant an "ort" attempt
// will use before the first cache lookup. The returned bool is true for the
// experimental FP16 CoreML session and false for the signed INT8 helper. A
// detector that implements this must decide once per attempt; later retirement
// cannot silently turn the same queued attempt into another variant.
type ModelEngineVariantPreselector interface {
	PreselectModelEngineVariant(expected ModelIdentity, engine string, threads int) (string, int, bool)
}

// ModelEngine returns the frozen policy's requested engine. The optional
// engine is only meaningful for AstrLink Guard; every other selection is Go.
func (p Policy) ModelEngine() string {
	if p.data == nil || !p.data.settings.ModelEnabled || p.data.settings.ModelID != ModelAstrLinkGuard {
		return ModelEngineGo
	}
	return p.data.settings.EffectiveModelEngine()
}

// ModelEngineThreads returns the frozen policy's requested worker count with
// the legacy zero value mapped to the documented default. The detector still
// clamps it to its own core budget.
func (p Policy) ModelEngineThreads() int {
	if p.data == nil {
		return DefaultModelEngineThreads
	}
	return p.data.settings.EffectiveModelEngineThreads()
}

// modelEngineContext is the request-local engine an Engine attempt selected.
// It is never persisted and never read from a wire value.
type modelEngineContext struct {
	engine       string
	threads      int
	fp16         bool
	exactVariant bool
}

type modelEngineKey struct{}

// WithModelEngine marks the detector attempt an Engine is about to make. The
// selected detector reads it to choose its cache and engine without changing
// the frozen policy identity passed separately.
func WithModelEngine(ctx context.Context, engine string, threads int) context.Context {
	return withModelEngine(ctx, engine, threads, false, false)
}

// WithModelEngineVariant pins the helper used by this attempt: FP16 when true,
// or signed INT8 when false. It has no effect on the Go engine.
func WithModelEngineVariant(ctx context.Context, engine string, threads int, fp16 bool) context.Context {
	return withModelEngine(ctx, engine, threads, fp16, engine == ModelEngineORT)
}

func withModelEngine(ctx context.Context, engine string, threads int, fp16, exactVariant bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if engine != ModelEngineORT {
		engine = ModelEngineGo
	}
	return context.WithValue(ctx, modelEngineKey{}, modelEngineContext{engine: engine, threads: threads, fp16: fp16, exactVariant: exactVariant})
}

// ModelEngineFromContext reports the attempt-local engine and requested
// threads. ok is false for a direct detector caller, which keeps the legacy Go
// path exactly as before.
func ModelEngineFromContext(ctx context.Context) (engine string, threads int, ok bool) {
	if ctx == nil {
		return ModelEngineGo, 0, false
	}
	value, ok := ctx.Value(modelEngineKey{}).(modelEngineContext)
	if !ok {
		return ModelEngineGo, 0, false
	}
	return value.engine, value.threads, true
}

// ModelEngineFP16FromContext reports the frozen helper variant for this attempt.
// ok is false when the variant was unspecified at admission, so the live runtime
// choice may still apply.
func ModelEngineFP16FromContext(ctx context.Context) (fp16 bool, ok bool) {
	if ctx == nil {
		return false, false
	}
	value, _ := ctx.Value(modelEngineKey{}).(modelEngineContext)
	return value.fp16 && value.exactVariant, value.exactVariant
}
