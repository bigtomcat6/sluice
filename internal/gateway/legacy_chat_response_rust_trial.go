//go:build sluice_f2b_rust_response

package gateway

// This file is the explicit temporary F2b integration hook for the legacy
// Chat-to-Chat non-stream relay. A normal Core and every normal test build keep
// the Go oracle; only a wrapper built with -tags sluice_f2b_rust_response
// selects the linked Rust Chat projection and renderer. There is no environment
// variable, configuration member or user-facing switch.

func init() {
	legacyChatResponseRustFactory = func(r *relayRun) legacyChatResponseCodec {
		return rustLegacyChatResponseCodec{
			reasoningField: r.mapping.UpstreamField,
			observe:        nativeRustObserverFrom(r.ctx),
		}
	}
}
