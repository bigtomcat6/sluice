//go:build linux

package requestbudget

import (
	"math"
	"strconv"
	"strings"
)

// Probe reads the smallest reliable process memory bound: the machine's
// MemTotal and, when the process runs in a cgroup, the smallest limit on its
// own group and every ancestor in each memory hierarchy it belongs to. A
// container or service limit below the host's memory is the real bound on this
// process. Files are read once at startup; there is no sampling, timer or
// dependency.
func Probe() (int64, bool) {
	known := false
	var smallest int64
	consider := func(n int64) {
		if n <= 0 {
			return
		}
		if !known || n < smallest {
			smallest, known = n, true
		}
	}
	consider(procMemTotal("/proc/meminfo"))
	consider(cgroupMemoryBound("/proc/self/cgroup", "/proc/self/mountinfo"))
	return smallest, known
}

func procMemTotal(name string) int64 {
	raw, ok := readSmallFile(name)
	if !ok {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemTotal:" {
			continue
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || kib == 0 || kib > math.MaxInt64/1024 {
			return 0
		}
		return int64(kib) * 1024
	}
	return 0
}
