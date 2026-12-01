//go:build darwin

package requestbudget

import (
	"encoding/binary"
	"math"
	"syscall"
)

// Probe reads the machine's physical memory. macOS exposes it through one
// fixed sysctl call: no dependency, subprocess, configuration or timer.
func Probe() (int64, bool) {
	return probeDarwin(syscall.Sysctl)
}

// probeDarwin is separate from Probe so the decoding and fallback paths can be
// tested without depending on the machine running the test.
func probeDarwin(read func(string) (string, error)) (int64, bool) {
	raw, err := read("hw.memsize")
	if err != nil {
		return 0, false
	}
	return parseMemSize(raw)
}

// parseMemSize decodes hw.memsize, an 8-byte little-endian integer. The
// standard library's sysctl call drops one trailing NUL byte, so a value whose
// top byte is zero (every memory size on a little-endian machine) arrives
// short: 36 GiB is returned as 7 bytes. Restoring the fixed width recovers the
// exact value on darwin, where all supported architectures are little-endian.
func parseMemSize(raw string) (int64, bool) {
	if len(raw) == 0 || len(raw) > 8 {
		return 0, false
	}
	var buf [8]byte
	copy(buf[:], raw)
	n := binary.LittleEndian.Uint64(buf[:])
	if n == 0 || n > math.MaxInt64 {
		return 0, false
	}
	return int64(n), true
}
