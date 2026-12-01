//go:build unix

package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
)

// maxRSS reports a finished child's peak resident set size.
func maxRSS(state *os.ProcessState) string {
	if state == nil {
		return "unknown"
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return "unknown"
	}
	bytes := int64(usage.Maxrss) * 1024 // Linux reports KiB
	if runtime.GOOS == "darwin" {
		bytes = int64(usage.Maxrss) // macOS reports bytes
	}
	return fmt.Sprintf("%d MiB", bytes>>20)
}
