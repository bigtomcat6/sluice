package platform

import (
	"path/filepath"
	"testing"
)

// startupInstanceDir is the user-instance root resolved when this process
// started, before any test could isolate HOME or the XDG variables.
//
// A test that starts serve in a goroutine and fails before cancelling it
// leaves that goroutine running after t.Setenv has restored the real
// environment. Once its listeners bind, it would publish its own identity as
// the real user's instance.json, and the GUI then rejects the running Core as
// an identity mismatch. A test binary may therefore only write a registry
// into a root it isolated after startup.
var startupInstanceDir, _ = UserInstanceDir()

// inTestBinary is replaceable only so the guard itself can be tested.
var inTestBinary = testing.Testing

func refuseUnisolatedTestRegistry(dir string) error {
	if !inTestBinary() || startupInstanceDir == "" {
		return nil
	}
	if filepath.Clean(dir) == filepath.Clean(startupInstanceDir) {
		return platErr(CodeUnsafePath, "a test process may not write the user instance registry it started with")
	}
	return nil
}
