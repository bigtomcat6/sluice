//go:build !darwin && !linux

package processrss

// Read is explicitly unavailable on platforms without a reviewed local RSS
// source. It never substitutes model bytes, heap accounting or a peak value.
func Read(int) (int64, bool) { return 0, false }
