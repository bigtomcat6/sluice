//go:build sluice_f2b_rust_response

package gateway

import "context"

// This file is the explicit temporary F2b integration hook. A normal Core and
// every normal test build keep the Go response oracle; only a wrapper built
// with -tags sluice_f2b_rust_response selects the linked Rust response event
// codec. There is no environment variable, configuration member or user-facing
// switch.

func init() {
	nativeResponseCodecFactory = func(r *relayRun) nativeResponseCodec {
		return rustNativeResponseCodec{upstream: r.upstreamID, client: r.clientID, observe: nativeRustObserverFrom(r.ctx)}
	}
}

type nativeRustObserverKey struct{}

// WithNativeResponseRustTrialObserver binds proof to one inbound request, not
// to a listener or to the process. Only the linked codec emits operations.
func WithNativeResponseRustTrialObserver(ctx context.Context, observe func(operation, source, target string)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, nativeRustObserverKey{}, nativeRustObserver(observe))
}

func nativeRustObserverFrom(ctx context.Context) nativeRustObserver {
	if ctx == nil {
		return nil
	}
	observe, _ := ctx.Value(nativeRustObserverKey{}).(nativeRustObserver)
	return observe
}
