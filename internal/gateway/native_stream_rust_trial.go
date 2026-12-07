//go:build sluice_f2b_rust_response

package gateway

// This temporary F2b hook deliberately installs no stream backend. The build
// tag currently leaves nativeStreamCodecFactory at its Go oracle default, so
// default and tagged builds share one streaming policy, request path and commit
// timing. The first tagged stream must not record a Rust stream operation.
//
// The linked Rust coupled event codec remains available as the standalone
// rustNativeStreamCodec adapter and is still exercised directly through the
// ordinary codec seam by its own probes and differential tests. Selecting it
// here is a separate cutover decision: it cannot encode requests with reasoning
// carry and does not consume the typed facts for Responses phases/input
// transformations or Gemini provenance.
