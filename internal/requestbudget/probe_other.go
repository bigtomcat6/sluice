//go:build !darwin && !linux

package requestbudget

// Probe is explicitly unavailable on platforms without a reviewed local
// memory source. The fallback budget applies; it is never a false claim about
// the machine.
func Probe() (int64, bool) { return 0, false }
