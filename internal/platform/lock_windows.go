//go:build windows

package platform

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

func (*PinnedDir) LockMigration() (func() error, error) {
	return nil, platErr(CodeUnsupported, "directory migration locking is not supported on Windows")
}

// VerifyMigrationLockRoot has nothing to add on Windows: native directory
// migration is refused before any legacy lock is inspected, and the existing
// current-only correction path does not apply a Unix private-mode policy.
func (*PinnedDir) VerifyMigrationLockRoot(string) error { return nil }

func (p *PinnedDir) LockMigrationRoot(name string) (func() error, error) {
	// Windows never renames legacy roots; retain the existing current-only
	// correction lock behavior.
	switch name {
	case UserLockName:
		return AcquireUserLockAt(p.root.Name())
	case LockName:
		return AcquireLock(p.root.Name())
	default:
		return nil, platErr(CodeUnsupported, "migration lock is unsupported on Windows")
	}
}

// LockFileEx flags from winbase.h.
const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// AcquireLock takes a non-blocking exclusive OS lock on dir, creating the lock
// file if needed. The OS releases the lock when the process exits, so a
// leftover lock pathname never keeps a new owner out. Ownership is never
// inferred from a PID and no other process is ever killed.
func AcquireLock(dir string) (func() error, error) {
	return lockFile(filepath.Join(dir, LockName), false)
}

// acquireInitLock serializes initialization inside the state directory so two
// initializers cannot both generate identity material.
func acquireInitLock(dir string) (func() error, error) {
	return lockFile(filepath.Join(dir, InitLockName), true)
}

func lockFile(path string, block bool) (func() error, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	handle := f.Fd()
	flags := uintptr(lockfileExclusiveLock)
	if !block {
		flags |= lockfileFailImmediately
	}
	var overlapped syscall.Overlapped
	ok, _, callErr := procLockFileEx.Call(
		handle,
		flags,
		0, 1, 0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if ok == 0 {
		f.Close()
		return nil, platErr(CodeLocked, "%s is owned by another router instance: %v", filepath.Base(filepath.Dir(path)), callErr)
	}
	return func() error {
		procUnlockFileEx.Call(handle, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
		return f.Close()
	}, nil
}
