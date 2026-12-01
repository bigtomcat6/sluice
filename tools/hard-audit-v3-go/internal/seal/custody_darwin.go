//go:build darwin && arm64

package seal

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// Fixed XNU openat463 only, under Main's explicit sealer-only Task6 ruling.
// Go1.24.5 syscall.Syscall6 is scheduler-aware (entersyscall/SVC80/exitsyscall).
// Runtime host proof is TestSealCustody/authorized_native_regular_success.
func nativeOpenAt(dir *os.File, name string, kind openKind) (int, error) {
	flags, mode := openFlags(kind)
	nul, e := syscall.ByteSliceFromString(name)
	if e != nil {
		return -1, e
	}
	fd, _, errno := syscall.Syscall6(463, dir.Fd(), uintptr(unsafe.Pointer(&nul[0])), uintptr(flags), uintptr(mode), 0, 0)
	runtime.KeepAlive(nul)
	runtime.KeepAlive(dir)
	if errno != 0 {
		return -1, errno
	}
	if fd > 2147483647 {
		return -1, syscall.ENOSYS
	}
	return int(fd), nil
}
