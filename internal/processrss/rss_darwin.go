//go:build darwin

package processrss

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

// Read samples the current RSS of one known PID. macOS has no public Go
// syscall for current RSS (rusage is a peak), so this uses the fixed system ps
// with a bounded one-line output and a short deadline.
func Read(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || ctx.Err() != nil {
		return 0, false
	}
	return parsePSRSS(string(out))
}
