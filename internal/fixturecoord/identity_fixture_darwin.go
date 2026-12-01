//go:build lifecyclefixture && darwin

package fixturecoord

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

type identityBoundary struct {
	kernel func(int) (Identity, bool, error)
	path   func(int) (string, error)
	raw    func(string) (string, error)
}

func systemIdentityBoundary() identityBoundary {
	return identityBoundary{
		kernel: func(pid int) (Identity, bool, error) {
			info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
			if err != nil {
				return Identity{}, false, ErrAbort
			}
			if int(info.Proc.P_pid) != pid {
				return Identity{}, false, ErrAbort
			}
			value := Identity{PID: pid, Birth: [2]int64{info.Proc.P_starttime.Sec, int64(info.Proc.P_starttime.Usec)}, UID: int(info.Eproc.Ucred.Uid), PPID: int(info.Eproc.Ppid), PGID: int(info.Eproc.Pgid)}
			return value, info.Proc.P_stat == 5, nil
		},
		path: processExecutablePath,
		raw: func(path string) (string, error) {
			fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return "", ErrAbort
			}
			file := os.NewFile(uintptr(fd), "observed executable bytes")
			defer file.Close()
			before, err := file.Stat()
			if err != nil || !before.Mode().IsRegular() {
				return "", ErrAbort
			}
			hash, _, err := rawHash(file)
			if err != nil {
				return "", err
			}
			after, err := file.Stat()
			entry, entryErr := os.Lstat(path)
			if err != nil || entryErr != nil || !os.SameFile(before, after) || !os.SameFile(before, entry) || before.Size() != after.Size() || before.ModTime() != after.ModTime() || entry.Mode()&os.ModeSymlink != 0 {
				return "", ErrAbort
			}
			return hash, nil
		},
	}
}

// Before/after kernel and actual executable observations bind the opened bytes.
// The fixed expected path is compared; it is never substituted as observation.
func observeIdentity(pid int, expected string, b identityBoundary) (Identity, error) {
	if pid <= 0 || !filepath.IsAbs(expected) || filepath.Clean(expected) != expected {
		return Identity{}, ErrAbort
	}
	before, zombie, err := b.kernel(pid)
	if err != nil || zombie || before.PID != pid || before.Birth[0] <= 0 || before.UID < 0 || before.PPID <= 0 || before.PGID <= 0 {
		return Identity{}, ErrAbort
	}
	actual, err := b.path(pid)
	if err != nil || actual != expected {
		return Identity{}, ErrAbort
	}
	hash, err := b.raw(actual)
	if err != nil || !Hex(hash, 64) {
		return Identity{}, ErrAbort
	}
	actualAfter, err := b.path(pid)
	if err != nil || actualAfter != actual {
		return Identity{}, ErrAbort
	}
	after, zombieAfter, err := b.kernel(pid)
	if err != nil || zombieAfter || before != after {
		return Identity{}, ErrAbort
	}
	before.Executable = actual
	before.RawSHA256 = hash
	return before, nil
}
