//go:build sluice_f2b_rust_response

package gateway

import "testing"

func TestRustResponseTrialTagSelectsRustBackend(t *testing.T) {
	codec, ok := nativeResponseCodecFactory(&relayRun{}).(rustNativeResponseCodec)
	if !ok {
		t.Fatalf("trial tag selected %T, want the Rust response event backend", nativeResponseCodecFactory(&relayRun{}))
	}
	if codec.AllowsGoErrorClassification() {
		t.Fatal("Rust response backend claimed the Go raw error classification")
	}
}
