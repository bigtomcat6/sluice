//go:build windows

package platform

import (
	"context"
	"os"
	"time"
)

// ResolveRuntimePaths and the manager lock entries are explicit unsupported
// stubs so the existing router CLI still cross-compiles. Windows supervisor
// support is outside this delivery; a bounded wait is not silently emulated.
func ResolveRuntimePaths(home, testRoot string) (RuntimePaths, error) {
	return RuntimePaths{}, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func AcquireManagerLock(paths RuntimePaths) (func() error, error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func AcquireManagerLockUntil(ctx context.Context, paths RuntimePaths, wait time.Duration) (func() error, error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

// ManagerLockMaxWait mirrors the Unix ceiling so callers can validate a budget
// before dispatching to an unsupported platform.
const ManagerLockMaxWait = 10 * time.Second

func AcquireTestManagerLock(RuntimePaths) (func() error, error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func AcquireTestCoreLock(string) (func() error, error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func TestCoreLockHeld(string) (bool, error) {
	return false, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func WriteTestInstance(string, Instance) (func(), error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func TCPAddrListening(string) (bool, error) {
	return false, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func RemoveTestInstanceExact(string, Instance) (bool, error) {
	return false, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func RemoveFormalInstanceExact(Instance) (bool, error) {
	return false, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func ReadTestInstance(string) (Instance, error) {
	return Instance{}, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func VerifyRuntimeDir(path string) error {
	return platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func VerifyRuntimeExecutable(path string) error {
	return platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}

func OpenRegularNoFollow(path string) (*os.File, error) {
	return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
}
