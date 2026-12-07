//go:build sluice_f2b_rust_response

package gateway

// This file is the explicit temporary F2b integration hook. A normal Core and
// every normal test build keep the Go response oracle; only a wrapper built
// with -tags sluice_f2b_rust_response selects the linked Rust response event
// codec. There is no environment variable, configuration member or user-facing
// switch.

func init() {
	nativeResponseCodecFactory = func(r *relayRun) nativeResponseCodec {
		return rustNativeResponseCodec{upstream: r.upstreamID, client: r.clientID}
	}
}

// SetNativeResponseRustTrialObserver installs the candidate wrapper's
// operation observer. It is called only when the Rust boundary was actually
// entered: after every Decode call, and after a successful Encode call. The
// wrapper must use this signal, not the build tag alone, before writing F2b
// evidence.
func SetNativeResponseRustTrialObserver(observer func(operation, source, target string)) {
	nativeResponseRustTrialObserved = observer
}
