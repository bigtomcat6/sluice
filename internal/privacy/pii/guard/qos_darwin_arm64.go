//go:build darwin && arm64

package guard

import (
	"syscall"
	_ "unsafe"
)

// The binding follows the repository's verified cgo-free libSystem pattern
// (internal/supervisor/libsystem_spawn_darwin_arm64.go): a dynamic import of
// the public libSystem symbol plus an assembly trampoline. CGO_ENABLED=0
// release builds use it; no Core-wide priority is changed, only the thread that
// computes one window.
var (
	libc_pthread_set_qos_class_self_np_trampoline_addr uintptr
	libc_qos_class_self_trampoline_addr                uintptr
)

//go:cgo_import_dynamic libc_pthread_set_qos_class_self_np pthread_set_qos_class_self_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_qos_class_self qos_class_self "/usr/lib/libSystem.B.dylib"

// syscall6 is package syscall's libc-call wrapper (the same one x/sys/unix
// linknames). syscall.Syscall6 itself is the raw-syscall trampoline on Darwin
// and cannot call a libSystem function pointer.
//
//go:linkname syscall6 syscall.syscall6
func syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// platformReadThreadQoS is the calling thread's current QoS class. The caller
// has already locked the goroutine to its OS thread.
func platformReadThreadQoS() (qosClass, error) {
	r1, _, _ := syscall6(libc_qos_class_self_trampoline_addr, 0, 0, 0, 0, 0, 0)
	return qosClass(uint32(r1)), nil
}

// platformWriteThreadQoS sets the calling thread's QoS class. The caller has
// already locked the goroutine to its OS thread.
func platformWriteThreadQoS(q qosClass) error {
	r1, _, _ := syscall6(libc_pthread_set_qos_class_self_np_trampoline_addr, uintptr(q), 0, 0, 0, 0, 0)
	if int32(r1) != 0 {
		return syscall.Errno(int32(r1))
	}
	return nil
}
