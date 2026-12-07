//go:build sluice_f2b_rust_response

package gateway

// The temporary F2b integration tag selects the linked Rust response codec.
// That backend cannot use the Go error reader, so its complete bounded failure
// units take the typed projection path instead. This changes no ordinary build
// and no configured behavior; it only keeps the tagged candidate's finite
// evidence aligned with the Go oracle.
func init() {
	nativeFailureProjectionFor = withNativeFailureProjection
}
