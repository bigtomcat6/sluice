//go:build unix

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// LockMigration serializes the Linux migration using the stable parent of
// both state roots. It neither creates a lock file nor touches a Core lock.
func (p *PinnedDir) LockMigration() (func() error, error) {
	f, err := p.root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, platErr(CodeLocked, "another directory migration is running")
		}
		return nil, err
	}
	return f.Close, nil
}

// VerifyMigrationLockRoot applies the same private-directory policy that
// LockMigrationRoot enforces before it opens an owner lock, without creating,
// locking or changing anything. The read-only migration preflight calls it so
// an unsafe manager or user root is refused before a legacy manager is retired,
// not only later when the real migration takes the lock.
func (p *PinnedDir) VerifyMigrationLockRoot(name string) error {
	if name != UserLockName && name != LockName && name != ManagerLockName {
		return platErr(CodeUnsafePath, "invalid migration lock name")
	}
	if name == LockName {
		return nil
	}
	dir, err := p.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return checkMigrationLockDir(dir, name)
}

func checkMigrationLockDir(dir *os.File, name string) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	return checkPrivateObjectInfo(info, true, name)
}

// LockMigrationRoot uses the existing owners' lock names, but opens them
// relative to the already verified directory, without changing their modes.
func (p *PinnedDir) LockMigrationRoot(name string) (func() error, error) {
	if name != UserLockName && name != LockName && name != ManagerLockName {
		return nil, platErr(CodeUnsafePath, "invalid migration lock name")
	}
	dir, err := p.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if name != LockName {
		if err := checkMigrationLockDir(dir, name); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	fail := func(err error) (func() error, error) { _ = f.Close(); return nil, err }
	info, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if err := checkPrivateObjectInfo(info, false, name); err != nil {
		return fail(err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			err = platErr(CodeLocked, "%s is owned by another router instance", name)
		}
		return fail(err)
	}
	current, err := p.LstatAny(name)
	if err != nil || !os.SameFile(info, current) {
		return fail(platErr(CodeUnsafePath, "migration lock changed while opening"))
	}
	return f.Close, nil
}

// AcquireLock takes a non-blocking exclusive flock on dir, creating the lock
// file if needed. The kernel releases the lock when the process exits, so a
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
	how := syscall.LOCK_EX
	if !block {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, platErr(CodeLocked, "%s is owned by another router instance", filepath.Base(filepath.Dir(path)))
	}
	return func() error {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}, nil
}
