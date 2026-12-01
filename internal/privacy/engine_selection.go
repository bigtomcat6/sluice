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

// ModelEnginePreselector is implemented by a detector that can answer which
// engine it would use before any cache lookup or queue admission. The engine
// request comes from the frozen policy; the detector reports the live breaker
// state and never starts or loads anything here.
type ModelEnginePreselector interface {
	PreselectModelEngine(expected ModelIdentity, engine string, threads int) (string, int)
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
	engine  string
	threads int
}

type modelEngineKey struct{}

// WithModelEngine marks the detector attempt an Engine is about to make. The
// selected detector reads it to choose its cache and engine without changing
// the frozen policy identity passed separately.
func WithModelEngine(ctx context.Context, engine string, threads int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if engine != ModelEngineORT {
		engine = ModelEngineGo
	}
	return context.WithValue(ctx, modelEngineKey{}, modelEngineContext{engine: engine, threads: threads})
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
