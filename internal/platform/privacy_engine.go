package platform

import "runtime"

// PrivacyORTEngineSupported reports whether this Core build may run the
// optional ORT CPU detector engine. The saved model_engine preference is not an
// enable signal by itself: every caller must also require this capability, and
// Core advertises it read-only so the GUI never has to guess from a user agent.
// The Go engine remains the fallback on every other target.
func PrivacyORTEngineSupported() bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"
}
