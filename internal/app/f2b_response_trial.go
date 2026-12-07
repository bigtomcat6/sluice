//go:build sluice_f2b_rust_response

package app

import (
	"context"
	"net/http"

	"sluice/internal/gateway"
)

type f2bEvidenceKey struct{}
type f2bEvidenceBinder func(*http.Request) func(operation, source, target string)

// WithF2bResponseEvidence is the strict-loop wrapper's tagged, in-process hook.
func WithF2bResponseEvidence(ctx context.Context, bind func(*http.Request) func(operation, source, target string)) context.Context {
	return context.WithValue(ctx, f2bEvidenceKey{}, f2bEvidenceBinder(bind))
}

func f2bRequestBase(ctx context.Context) context.Context {
	// Copy only the hook, not the serve context's cancellation or other values.
	if bind, ok := ctx.Value(f2bEvidenceKey{}).(f2bEvidenceBinder); ok {
		return context.WithValue(context.Background(), f2bEvidenceKey{}, bind)
	}
	return context.Background()
}

func f2bBindRequest(ctx context.Context, r *http.Request) context.Context {
	if bind, ok := ctx.Value(f2bEvidenceKey{}).(f2bEvidenceBinder); ok {
		return gateway.WithNativeResponseRustTrialObserver(ctx, bind(r))
	}
	return ctx
}
