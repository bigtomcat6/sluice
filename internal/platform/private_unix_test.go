//go:build unix

package platform

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Identity descriptors stay open across staging work, so they must not be
// inheritable by a child process started in the meantime.
func TestIdentityDescriptorsAreCloseOnExec(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openPrivateFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	assertFDCloseOnExec(t, int(f.Fd()))

	hold, err := holdOpenFile(f)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	assertFDCloseOnExec(t, int(hold.Fd()))
}

func assertFDCloseOnExec(t *testing.T, fd int) {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl(F_GETFD) on fd %d: %v", fd, errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("fd %d is inheritable by a child process", fd)
	}
}

func TestPrivateDirectoryChainRestoresModeAfterUmask(t *testing.T) {
	base := t.TempDir()
	old := syscall.Umask(0o777)
	defer syscall.Umask(old)
	path := filepath.Join(base, "测试 parent", "state dir")
	if err := EnsurePrivateDir(path); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Dir(path), path} {
		if _, err := checkPrivateObject(dir, true); err != nil {
			t.Fatalf("new chain component must be exactly 0700 despite umask: %v", err)
		}
	}
}
