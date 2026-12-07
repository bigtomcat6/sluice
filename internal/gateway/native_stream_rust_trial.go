//go:build sluice_f2b_rust_response

package gateway

// This file is the explicit temporary F2b stream integration hook. A normal
// Core and every normal test build keep the Go stream oracle; only a wrapper
// built with -tags sluice_f2b_rust_response selects the linked Rust coupled
// event codec for the pilot Chat/Messages cross pairs. There is no environment
// variable, configuration member or user-facing switch.
//
// Reasoning carry is the one policy path this pilot cannot encode: the Rust
// handle must encode one retained record per decoded record, while carry
// intentionally filters or replaces events. The pilot also does not consume the
// typed facts for Responses phases/input transformations or Gemini provenance.
// The trial therefore keeps the Go codec for those paths so the shared policy
// stays exact; the wrapper records no Rust stream operation for them. That is a
// deliberate pre-cutover fallback, not a Rust parity claim.

func init() {
	nativeStreamCodecFactory = func(r *relayRun) nativeStreamCodec {
		if r.carry != nil || !rustNativeStreamPairSupported(r.upstreamID, r.clientID) {
			return goNativeStreamCodec{upstream: r.upstreamID, client: r.clientID, classifier: r.classifier}
		}
		return &rustNativeStreamCodec{
			upstream:   r.upstreamID,
			client:     r.clientID,
			responseID: r.requestID,
			classifier: r.classifier,
			observe:    nativeRustObserverFrom(r.ctx),
		}
	}
}
