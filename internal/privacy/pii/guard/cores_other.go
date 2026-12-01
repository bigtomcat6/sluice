//go:build !darwin || !arm64

package guard

// detectEfficiencyCores reports no supported efficiency-only mode outside
// darwin/arm64. The setting falls back to all cores there.
func detectEfficiencyCores() int { return 0 }
