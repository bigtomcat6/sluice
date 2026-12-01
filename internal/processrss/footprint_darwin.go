//go:build darwin

package processrss

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

// Footprint samples the current phys_footprint of one known PID from the fixed
// system footprint tool. macOS has no public Go syscall for this metric, and
// the observation is read-only. A missing tool, malformed output or a vanished
// process is unavailable, never a zero reading.
func Footprint(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/footprint", "-p", strconv.Itoa(pid), "-f", "bytes").Output()
	if err != nil || ctx.Err() != nil {
		return 0, false
	}
	return parseFootprint(string(out))
}
