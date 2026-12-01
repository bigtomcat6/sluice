//go:build linux

package supervisor

import (
	"encoding/binary"
	"net"
	"syscall"
	"unsafe"
)

// peerUID reads SO_PEERCRED from the connected Unix socket.
func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var callErr error
	if err := raw.Control(func(fd uintptr) {
		// struct ucred is {pid int32, uid uint32, gid uint32}.
		var buffer [12]byte
		length := uint32(len(buffer))
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			syscall.SOL_SOCKET,
			syscall.SO_PEERCRED,
			uintptr(unsafe.Pointer(&buffer[0])),
			uintptr(unsafe.Pointer(&length)),
			0,
		)
		if errno != 0 {
			callErr = errno
			return
		}
		if length < 12 {
			callErr = syscall.EINVAL
			return
		}
		uid = binary.LittleEndian.Uint32(buffer[4:8])
	}); err != nil {
		return 0, err
	}
	return uid, callErr
}
