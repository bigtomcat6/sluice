//go:build unix

package app

import (
	"errors"
	"os"
	"syscall"

	"sluice/internal/platform"
)

const (
	migrationLockAbsent = "absent"
	migrationLockHeld   = "held"
)

// probeMigrationLock reports whether an existing owner lock file is held. It
// never creates the lock file: a missing file is reported absent, so the
// read-only preflight cannot leave a lock behind. An existing lock is opened
// without following a symlink and validated against the pinned directory
// before a non-blocking shared probe. Only the owners take an exclusive flock,
// so a shared probe reports a held owner without competing with another
// preflight, and it is released immediately: it never becomes ownership.
func probeMigrationLock(dir *platform.PinnedDir, path, name string) (string, error) {
	if dir == nil {
		return migrationLockAbsent, nil
	}
	want, err := dir.LstatAny(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return migrationLockAbsent, nil
		}
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock is unsafe; nothing was changed", name)
	}
	if !want.Mode().IsRegular() || want.Mode().Perm() != 0o600 {
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock is unsafe; nothing was changed", name)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EINVAL) {
			return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock is unsafe; nothing was changed", name)
		}
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock could not be inspected; nothing was changed", name)
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock could not be inspected; nothing was changed", name)
	}
	if !os.SameFile(want, info) || !info.Mode().IsRegular() || migrationOwner(info) != os.Getuid() ||
		info.Mode().Perm() != 0o600 || migrationLinkCount(info) != 1 {
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock is unsafe; nothing was changed", name)
	}
	if err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return migrationLockHeld, nil
		}
		return "", migrationFailure(platform.CodeMigrationFailed, "the %s lock could not be inspected; nothing was changed", name)
	}
	_ = syscall.Flock(fd, syscall.LOCK_UN)
	return migrationLockAbsent, nil
}

func migrationOwner(info os.FileInfo) int {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(stat.Uid)
	}
	return -1
}

func migrationLinkCount(info os.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Nlink)
	}
	return 0
}
