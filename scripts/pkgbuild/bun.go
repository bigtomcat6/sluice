package pkgbuild

import (
	"strconv"
	"strings"
)

// MinimumBunVersion is the oldest Bun the TUI supports. It mirrors the
// engines.bun ">=1.3.0" floor declared by @opentui/core 0.5.11; newer Bun
// releases are accepted. The repository no longer pins one exact Bun.
const MinimumBunVersion = "1.3.0"

// BunVersionSupported reports whether a `bun --version` string is at least
// MinimumBunVersion. It accepts MAJOR.MINOR.PATCH with an optional pre-release
// or build suffix (for example "1.4.3-canary.12+abc") and compares only the
// numeric triple. Anything else, including a leading "v", is rejected.
func BunVersionSupported(version string) bool {
	got, ok := parseBunVersion(version)
	if !ok {
		return false
	}
	floor, _ := parseBunVersion(MinimumBunVersion)
	for i := range got {
		if got[i] != floor[i] {
			return got[i] > floor[i]
		}
	}
	return true
}

func parseBunVersion(version string) ([3]int, bool) {
	var out [3]int
	core := version
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		if part == "" || strings.TrimLeft(part, "0123456789") != "" {
			return out, false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
