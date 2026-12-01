//go:build linux && amd64

package seal

import (
	"os"
	"runtime"
	"syscall"
)

func nativeOpenAt(dir *os.File, name string, kind openKind) (int, error) {
	flags, mode := openFlags(kind)
	fd, e := syscall.Openat(int(dir.Fd()), name, flags, mode)
	runtime.KeepAlive(dir)
	return fd, e
}
