//go:build darwin && !arm64

package supervisor

import "os"

// verifiedExecSupported is false outside the released Darwin target: those
// builds keep the explicit refusal instead of gaining an unproven pathname
// launch.
const verifiedExecSupported = false

// posixSpawnSuspended refuses to start a child on a Darwin architecture that
// has no reviewed libSystem binding in this build. created is always false
// because no child can exist.
func posixSpawnSuspended(string, []string, []string, *os.File, *os.File, *os.File) (int, bool, error) {
	return 0, false, errVerifiedExecUnsupported
}
