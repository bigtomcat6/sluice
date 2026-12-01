//go:build unix

package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// ResolveRuntimePaths derives the private runtime tree. The production layout
// is macOS Application Support; testRoot is accepted only under the existing
// ROUTER_TEST_INSTANCE isolation convention.
func ResolveRuntimePaths(home, testRoot string) (RuntimePaths, error) {
	if runtime.GOOS != "darwin" {
		return RuntimePaths{}, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	canonicalHome, err := canonicalRuntimeHome(home)
	if err != nil {
		return RuntimePaths{}, err
	}
	root := productionRuntimeRoot(canonicalHome)
	if testRoot != "" {
		root, err = validatedRuntimeTestRoot(canonicalHome, testRoot)
		if err != nil {
			return RuntimePaths{}, err
		}
	}
	return runtimePathsForRoot(root)
}

// ManagerLockMaxWait is the bounded budget for waiting on manager.lock. It
// reuses the existing handoff wait budget; a longer request is a caller error,
// never an unbounded wait.
const ManagerLockMaxWait = 10 * time.Second

// managerLockPollInterval is the retry spacing while another manager owns the
// lock. Polling keeps the wait cancellable and avoids a second coordination
// primitive.
const managerLockPollInterval = 25 * time.Millisecond

// AcquireManagerLock takes a non-blocking exclusive lock on the fixed private
// manager.lock path. The lock file is opened without following a symlink and is
// verified as a current-user 0600 regular file before the lock is attempted.
// The OS releases the lock if the process exits.
func AcquireManagerLock(paths RuntimePaths) (func() error, error) {
	return AcquireManagerLockUntil(context.Background(), paths, 0)
}

// AcquireManagerLockUntil takes an exclusive lock on the fixed private
// manager.lock path, retrying for at most wait when another manager owns it.
// wait must be within [0, ManagerLockMaxWait]; zero keeps the non-blocking
// behavior of AcquireManagerLock. A busy budget returns CodeLocked, while a
// cancelled context returns its own error so an interrupted start is
// distinguishable from a live owner.
//
// The descriptor is close-on-exec at creation, so no Core, tool or successor
// child inherits manager authority. The lock file is opened once and the flock
// is retried on that descriptor; after the lock is held the descriptor is
// compared with the current path, so a path replaced while waiting is never
// reported as owned. Every unsuccessful attempt closes only its own reference
// and never unlocks another owner's lock.
func AcquireManagerLockUntil(ctx context.Context, paths RuntimePaths, wait time.Duration) (func() error, error) {
	if runtime.GOOS != "darwin" {
		return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if wait < 0 || wait > ManagerLockMaxWait {
		return nil, platErr(CodeRuntimeInvalid, "manager lock wait is outside the supported budget")
	}
	if err := EnsurePrivateDir(paths.Root); err != nil {
		return nil, err
	}
	if filepath.Dir(paths.ManagerLockPath) != paths.Root || filepath.Base(paths.ManagerLockPath) != ManagerLockName {
		return nil, platErr(CodeRuntimeInvalid, "manager lock path is outside the runtime root")
	}
	f, info, err := openManagerLockFile(paths)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd())
	giveUp := func(lockErr error) (func() error, error) {
		_ = f.Close()
		return nil, lockErr
	}
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return giveUp(err)
		}
		lockErr := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			current, statErr := os.Lstat(paths.ManagerLockPath)
			if statErr != nil || !os.SameFile(info, current) {
				// This descriptor owns an inode that is no longer the fixed
				// path. Release only what this descriptor holds and refuse.
				_ = syscall.Flock(fd, syscall.LOCK_UN)
				return giveUp(platErr(CodeLocked, "manager.lock was replaced while waiting"))
			}
			if err := checkPrivateObjectInfo(current, false, ManagerLockName); err != nil {
				_ = syscall.Flock(fd, syscall.LOCK_UN)
				return giveUp(err)
			}
			var once sync.Once
			var releaseErr error
			return func() error {
				once.Do(func() {
					if err := syscall.Flock(fd, syscall.LOCK_UN); err != nil {
						releaseErr = err
						_ = f.Close()
						return
					}
					releaseErr = f.Close()
				})
				return releaseErr
			}, nil
		}
		if errors.Is(lockErr, syscall.EINTR) {
			// A signal interrupted the attempt; it says nothing about ownership,
			// so it must not be reported as a busy or failed acquisition. It
			// also must not extend the wait budget.
			if err := ctx.Err(); err != nil {
				return giveUp(err)
			}
			if !time.Now().Before(deadline) {
				return giveUp(platErr(CodeLocked, "manager.lock is owned by another manager"))
			}
			continue
		}
		if !errors.Is(lockErr, syscall.EWOULDBLOCK) && !errors.Is(lockErr, syscall.EAGAIN) {
			// A real lock failure is not contention. Returning it verbatim keeps
			// it distinguishable from a live owner's busy result.
			return giveUp(lockErr)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return giveUp(platErr(CodeLocked, "manager.lock is owned by another manager"))
		}
		pause := managerLockPollInterval
		if remaining < pause {
			pause = remaining
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return giveUp(ctx.Err())
		case <-timer.C:
		}
	}
}

// openManagerLockFile opens the fixed manager lock path once with an atomic
// close-on-exec open and applies the existing private-object policy to the
// descriptor before any lock is attempted.
func openManagerLockFile(paths RuntimePaths) (*os.File, os.FileInfo, error) {
	if _, err := os.Lstat(paths.ManagerLockPath); err == nil {
		if _, err := checkPrivateObject(paths.ManagerLockPath, false); err != nil {
			return nil, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	// O_CLOEXEC is atomic with the open so there is no window in which another
	// goroutine could exec with the descriptor published.
	fd, err := syscall.Open(paths.ManagerLockPath,
		syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, nil, err
	}
	// Belt and braces for platforms where the open flag is advisory.
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), paths.ManagerLockPath)
	fail := func(err error) (*os.File, os.FileInfo, error) {
		_ = f.Close()
		return nil, nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		return fail(err)
	}
	info, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if err := checkPrivateObjectInfo(info, false, ManagerLockName); err != nil {
		return fail(err)
	}
	return f, info, nil
}

// AcquireTestManagerLock serializes one test manager per explicit runtime root.
// It is independent of manager.lock and of the Core-owned test instance lock.
func AcquireTestManagerLock(paths RuntimePaths) (func() error, error) {
	if runtime.GOOS != "darwin" {
		return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	if err := EnsurePrivateDir(paths.Root); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(paths.Root, TestManagerLockName), false)
}

// AcquireTestCoreLock is the Core-owned single-instance lock for one explicit
// test runtime root. It is independent of the manager and state locks.
func AcquireTestCoreLock(root string) (func() error, error) {
	if runtime.GOOS != "darwin" {
		return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	if root == "" || !filepath.IsAbs(root) {
		return nil, platErr(CodeRuntimeInvalid, "test runtime root must be absolute")
	}
	if err := EnsurePrivateDir(root); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(root, TestCoreLockName), false)
}

// TestCoreLockHeld probes the Core-owned explicit test root lock without
// retaining it. A free lock is acquired and immediately released; a held lock
// proves a Core/owner may still exist even when the registry is missing.
func TestCoreLockHeld(root string) (bool, error) {
	release, err := AcquireTestCoreLock(root)
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return true, nil
		}
		return false, err
	}
	if err := release(); err != nil {
		return false, err
	}
	return false, nil
}

// WriteTestInstance atomically publishes the test-only instance projection
// under the explicit runtime root. It never reads or writes formal
// instance.json.
func WriteTestInstance(root string, instance Instance) (func(), error) {
	if root == "" || !filepath.IsAbs(root) {
		return nil, platErr(CodeRuntimeInvalid, "test runtime root must be absolute")
	}
	if err := EnsurePrivateDir(root); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(instance)
	if err != nil {
		return nil, err
	}
	f, err := CreatePrivateTemp(root, ".test-instance-*")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	path := filepath.Join(root, TestInstanceName)
	if err := os.Rename(name, path); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

// ReadTestInstance reads only the explicit test registry under the selected
// runtime root. It never reads formal instance.json.
func ReadTestInstance(root string) (Instance, error) {
	var instance Instance
	if root == "" || !filepath.IsAbs(root) {
		return instance, platErr(CodeRuntimeInvalid, "test runtime root must be absolute")
	}
	raw, err := ReadPrivateFile(filepath.Join(root, TestInstanceName), 16384)
	if err != nil {
		return instance, err
	}
	if json.Unmarshal(raw, &instance) != nil || !instance.Test {
		return Instance{}, platErr(CodeRuntimeInvalid, "test instance invalid")
	}
	return instance, nil
}

// RemoveTestInstanceExact removes only the full captured Core-owned test
// instance after proving the root/state locks and captured ports are free.
// Replacement or foreign registries are preserved.
func RemoveTestInstanceExact(root string, expected Instance) (bool, error) {
	if root == "" || !filepath.IsAbs(root) || expected.PID <= 0 || !expected.Test ||
		expected.StartedAt <= 0 || expected.StateDir == "" {
		return false, nil
	}
	release, err := AcquireTestCoreLock(root)
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = release() }()
	stateRelease, err := AcquireLock(expected.StateDir)
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return false, nil
		}
		return false, err
	}
	if err := stateRelease(); err != nil {
		return false, err
	}
	for _, addr := range []string{expected.ControlAddr, expected.DataAddr} {
		if addr == "" {
			return false, nil
		}
		listener, err := net.Listen("tcp4", addr)
		if err != nil {
			return false, nil
		}
		if err := listener.Close(); err != nil {
			return false, err
		}
	}
	path := filepath.Join(root, TestInstanceName)
	f, err := openPrivateFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := checkPrivateObjectInfo(info, false, TestInstanceName); err != nil {
		return false, err
	}
	raw, err := readBounded(f, 16384)
	if err != nil {
		return false, err
	}
	var current Instance
	if json.Unmarshal(raw, &current) != nil || current != expected {
		return false, nil
	}
	if testBeforeTestInstanceRemove != nil {
		testBeforeTestInstanceRemove()
	}
	currentInfo, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, currentInfo) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}

var testBeforeTestInstanceRemove func()

// RemoveFormalInstanceExact removes only the full captured Core-owned formal
// instance.json after proving the user-instance lock, the captured state lock
// and both captured ports are free. Foreign or replacement registries are
// preserved. The caller supplies the exact registry it captured from verified
// Core facts; no PID-only cleanup is possible.
func RemoveFormalInstanceExact(expected Instance) (bool, error) {
	if expected.PID <= 0 || expected.StartedAt <= 0 || expected.StateDir == "" || expected.Test ||
		expected.ControlAddr == "" || expected.DataAddr == "" {
		return false, nil
	}
	dir, err := UserInstanceDir()
	if err != nil {
		return false, err
	}
	release, err := AcquireUserLock()
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = release() }()
	stateRelease, err := AcquireLock(expected.StateDir)
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return false, nil
		}
		return false, err
	}
	if err := stateRelease(); err != nil {
		return false, err
	}
	for _, addr := range []string{expected.ControlAddr, expected.DataAddr} {
		listener, err := net.Listen("tcp4", addr)
		if err != nil {
			return false, nil
		}
		if err := listener.Close(); err != nil {
			return false, err
		}
	}
	path := filepath.Join(dir, InstanceName)
	f, err := openPrivateFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := checkPrivateObjectInfo(info, false, InstanceName); err != nil {
		return false, err
	}
	raw, err := readBounded(f, 16384)
	if err != nil {
		return false, err
	}
	var current Instance
	if json.Unmarshal(raw, &current) != nil || current != expected || current.Test {
		return false, nil
	}
	if testBeforeFormalInstanceRemove != nil {
		testBeforeFormalInstanceRemove()
	}
	currentInfo, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, currentInfo) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}

var testBeforeFormalInstanceRemove func()

// TCPAddrListening probes one canonical loopback address without binding it.
// A refused connection means free; any accepting listener or timeout is
// conservatively treated as busy/unknown.
func TCPAddrListening(addr string) (bool, error) {
	if addr == "" {
		return false, nil
	}
	conn, err := net.DialTimeout("tcp4", addr, 150*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return true, nil
	}
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true, nil
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if errors.Is(opErr.Err, syscall.ECONNREFUSED) {
			return false, nil
		}
	}
	return false, err
}

// VerifyRuntimeDir re-validates an existing private directory without creating
// or repairing it.
func VerifyRuntimeDir(path string) error {
	if runtime.GOOS != "darwin" {
		return platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	_, err := checkPrivateObject(path, true)
	return err
}

// VerifyRuntimeExecutable requires an already-published runtime executable:
// current-user owner, no symlink or special bits, and exactly mode 0700.
func VerifyRuntimeExecutable(path string) error {
	if runtime.GOOS != "darwin" {
		return platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return platErr(CodeUnsafePath, "%s is not a regular file", filepath.Base(path))
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return platErr(CodeInsecurePermissions, "%s is not owned by the current user", filepath.Base(path))
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || info.Mode().Perm() != 0o700 {
		return platErr(CodeInsecurePermissions, "%s must be mode 0700", filepath.Base(path))
	}
	return nil
}

// OpenRegularNoFollow opens a readable non-directory object without following
// a final symlink. It is the source-file boundary used by runtime staging; the
// caller still applies the source permission policy to the returned handle.
func OpenRegularNoFollow(path string) (*os.File, error) {
	if runtime.GOOS != "darwin" {
		return nil, platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(path))
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, platErr(CodeUnsafePath, "%s is not a regular file", filepath.Base(path))
	}
	return f, nil
}
