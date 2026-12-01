//go:build linux

package processrss

import (
	"math"
	"os"
	"strconv"
	"strings"
)

// Read samples the current RSS of one known PID from its procfs statm file.
func Read(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || pages == 0 {
		return 0, false
	}
	page := uint64(os.Getpagesize())
	if page == 0 || pages > math.MaxInt64/page {
		return 0, false
	}
	return int64(pages * page), true
}
