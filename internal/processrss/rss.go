// Package processrss reads one already-known process's current resident set
// size. It is a bounded observation, not a process scanner: callers supply the
// PID they own, no process table is searched and no history is retained.
package processrss

import (
	"math"
	"strconv"
	"strings"
)

// parsePSRSS converts the single KiB column printed by `ps -o rss=` to bytes.
// ps reports zero for a vanished process; that is unavailable, not a reading.
func parsePSRSS(raw string) (int64, bool) {
	fields := strings.Fields(raw)
	if len(fields) != 1 {
		return 0, false
	}
	kib, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || kib == 0 || kib > math.MaxInt64/1024 {
		return 0, false
	}
	return int64(kib) * 1024, true
}

// parseFootprint converts `footprint -f bytes` output to the process's current
// phys_footprint. The summary header carries one "Footprint: <bytes> B" field;
// a missing, repeated or malformed field is unavailable rather than a guess.
func parseFootprint(raw string) (int64, bool) {
	const marker = "Footprint:"
	index := strings.Index(raw, marker)
	if index < 0 {
		return 0, false
	}
	fields := strings.Fields(raw[index+len(marker):])
	if len(fields) < 1 {
		return 0, false
	}
	bytes, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || bytes == 0 || bytes > math.MaxInt64 {
		return 0, false
	}
	if strings.Index(raw[index+len(marker):], marker) >= 0 {
		return 0, false
	}
	return int64(bytes), true
}
