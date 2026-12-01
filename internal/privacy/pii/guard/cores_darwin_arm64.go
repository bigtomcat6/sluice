//go:build darwin && arm64

package guard

import "syscall"

// detectEfficiencyCores reads the perflevel table macOS exposes for Apple
// Silicon. The "Efficiency" name is the hardware's own classification; without
// it there is no supported efficiency-only mode, so the answer is zero.
func detectEfficiencyCores() int {
	return efficiencyCoresFrom(syscall.SysctlUint32, syscall.Sysctl)
}
