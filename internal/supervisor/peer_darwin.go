//go:build darwin

package supervisor

import (
	"encoding/binary"
	"net"
	"syscall"
	"unsafe"
)

// peerUID reads LOCAL_PEERCRED from the connected Unix socket. The kernel
// supplies the effective UID; no request field is trusted.
func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var callErr error
	if err := raw.Control(func(fd uintptr) {
		// Darwin local peer credential values are stable ABI: SOL_LOCAL=0,
		// LOCAL_PEERCRED=0x001, and xucred.cr_uid follows cr_version.
		var buffer [64]byte
		length := uint32(len(buffer))
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			0,
			0x001,
			uintptr(unsafe.Pointer(&buffer[0])),
			uintptr(unsafe.Pointer(&length)),
			0,
		)
		if errno != 0 {
			callErr = errno
			return
		}
		if length < 8 {
			callErr = syscall.EINVAL
			return
		}
		uid = binary.LittleEndian.Uint32(buffer[4:8])
	}); err != nil {
		return 0, err
	}
	return uid, callErr
}
