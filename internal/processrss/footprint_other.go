//go:build !darwin

package processrss

// Footprint is unavailable on platforms without a reviewed local
// phys_footprint source. It never substitutes RSS or another metric.
func Footprint(int) (int64, bool) { return 0, false }
