//go:build darwin && arm64

package supervisor

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// verifiedExecSupported is the effective production capability switch. Darwin
// arm64 has the suspended-spawn proof below; every other build refuses instead
// of gaining a pathname launch that nothing re-proves.
const verifiedExecSupported = true

// The binding is validated only in a local development build: the gate tests
// run in a Go test binary carrying the linker's ad-hoc signature, with
// CGO_ENABLED=0. It is not evidence for a signed release build, for a code
// signature other than that ad-hoc one, or for the macOS 26.0 minimum-system
// target. Those remain unverified.

// POSIX spawn flags from <sys/spawn.h>. START_SUSPENDED is the public
// suspension mechanism: the child completes exec but cannot run user code until
// this process sends SIGCONT. CLOEXEC_DEFAULT closes every descriptor that the
// file actions do not name, so the child never inherits this process's copies
// of the held executable, locks or sockets.
const (
	posixSpawnSetpgroup      = 0x0002
	posixSpawnStartSuspended = 0x0080
	posixSpawnCloexecDefault = 0x4000
)

// Darwin declares posix_spawnattr_t and posix_spawn_file_actions_t as opaque
// void * tokens, so every call below passes a pointer to a Go uintptr holding
// that token. The bindings follow the pinned x/sys/unix Darwin pattern: a
// dynamic import of the public libSystem symbol plus an assembly trampoline,
// which works with CGO_ENABLED=0.
var (
	libc_posix_spawn_trampoline_addr                      uintptr
	libc_posix_spawnattr_init_trampoline_addr             uintptr
	libc_posix_spawnattr_destroy_trampoline_addr          uintptr
	libc_posix_spawnattr_setflags_trampoline_addr         uintptr
	libc_posix_spawnattr_setpgroup_trampoline_addr        uintptr
	libc_posix_spawn_file_actions_init_trampoline_addr    uintptr
	libc_posix_spawn_file_actions_destroy_trampoline_addr uintptr
	libc_posix_spawn_file_actions_adddup2_trampoline_addr uintptr
)

//go:cgo_import_dynamic libc_posix_spawn posix_spawn "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_init posix_spawnattr_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_destroy posix_spawnattr_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setflags posix_spawnattr_setflags "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setpgroup posix_spawnattr_setpgroup "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_init posix_spawn_file_actions_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_destroy posix_spawn_file_actions_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_adddup2 posix_spawn_file_actions_adddup2 "/usr/lib/libSystem.B.dylib"

// syscall6 is package syscall's libc-call wrapper (the same one x/sys/unix
// linknames). syscall.Syscall6 itself is the raw-syscall trampoline on Darwin
// and cannot call a libSystem function pointer.
//
//go:linkname syscall6 syscall.syscall6
func syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// libSystemCall invokes an attr or file-actions function. The caller pins p;
// keep it typed through the wrapper (including deferred calls) and convert
// only at the syscall boundary, as x/sys does. The return value is the error
// number, not errno.
func libSystemCall(fn uintptr, p unsafe.Pointer, a2, a3 uintptr) error {
	r1, _, _ := syscall6(fn, uintptr(p), a2, a3, 0, 0, 0)
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}

// errSpawnRefused reports a launch request that cannot be handed to
// posix_spawn at all. It is raised before any child exists.
var errSpawnRefused = errors.New("supervisor spawn request refused")

// errSpawnOutcomeUnknown reports a posix_spawn return this gate cannot classify
// as "no child exists" (a success that did not report a usable pid). It is never
// a not-created result.
var errSpawnOutcomeUnknown = errors.New("supervisor spawn outcome unknown")

// posixSpawnSuspended starts path with exactly argv/env, redirects the three
// standard descriptors from the supplied files, places the child in its own
// process group and leaves it suspended by POSIX_SPAWN_START_SUSPENDED. No user
// code has run when it returns.
//
// The returned bool is the POSIX contract this gate relies on: error with
// created=false proves no child exists, while created=true with an error means
// a child may exist and the caller must never report not-created.
func posixSpawnSuspended(path string, argv, env []string, stdin, stdout, stderr *os.File) (int, bool, error) {
	if path == "" || len(argv) == 0 || argv[0] != path {
		return 0, false, errSpawnRefused
	}
	if stdin == nil || stdout == nil || stderr == nil {
		return 0, false, errSpawnRefused
	}
	for _, value := range [][]string{[]string{path}, argv, env} {
		for _, entry := range value {
			for i := 0; i < len(entry); i++ {
				if entry[i] == 0 {
					return 0, false, errSpawnRefused
				}
			}
		}
	}

	// Pin all Go memory used by libSystem, including the strings referenced
	// by argv/envp. Register Unpin before either destroy so the pins survive
	// both cleanup calls, including on early return.
	var pins runtime.Pinner
	var attr uintptr
	pins.Pin(&attr)
	defer func() {
		pins.Unpin()
		// The file actions use numeric fds, which do not keep the files alive.
		runtime.KeepAlive(stdin)
		runtime.KeepAlive(stdout)
		runtime.KeepAlive(stderr)
	}()
	if err := libSystemCall(libc_posix_spawnattr_init_trampoline_addr, unsafe.Pointer(&attr), 0, 0); err != nil {
		return 0, false, err
	}
	defer libSystemCall(libc_posix_spawnattr_destroy_trampoline_addr, unsafe.Pointer(&attr), 0, 0)
	if err := libSystemCall(libc_posix_spawnattr_setflags_trampoline_addr, unsafe.Pointer(&attr),
		posixSpawnSetpgroup|posixSpawnStartSuspended|posixSpawnCloexecDefault, 0); err != nil {
		return 0, false, err
	}
	// A zero process group makes the child the leader of a new group whose id
	// is its own pid, matching the previous launch's Setpgid behavior.
	if err := libSystemCall(libc_posix_spawnattr_setpgroup_trampoline_addr, unsafe.Pointer(&attr), 0, 0); err != nil {
		return 0, false, err
	}

	var actions uintptr
	pins.Pin(&actions)
	if err := libSystemCall(libc_posix_spawn_file_actions_init_trampoline_addr, unsafe.Pointer(&actions), 0, 0); err != nil {
		return 0, false, err
	}
	defer libSystemCall(libc_posix_spawn_file_actions_destroy_trampoline_addr, unsafe.Pointer(&actions), 0, 0)
	for _, redirect := range [][2]int{
		{int(stdin.Fd()), 0}, {int(stdout.Fd()), 1}, {int(stderr.Fd()), 2},
	} {
		if err := libSystemCall(libc_posix_spawn_file_actions_adddup2_trampoline_addr, unsafe.Pointer(&actions),
			uintptr(redirect[0]), uintptr(redirect[1])); err != nil {
			return 0, false, err
		}
	}

	pathBytes := append([]byte(path), 0)
	pins.Pin(&pathBytes[0])
	argvPtrs := spawnStringVector(argv, &pins)
	envPtrs := spawnStringVector(env, &pins)
	var pid int32
	pins.Pin(&pid)
	r1, _, _ := syscall6(libc_posix_spawn_trampoline_addr,
		uintptr(unsafe.Pointer(&pid)),
		uintptr(unsafe.Pointer(&pathBytes[0])),
		uintptr(unsafe.Pointer(&actions)),
		uintptr(unsafe.Pointer(&attr)),
		uintptr(unsafe.Pointer(&argvPtrs[0])),
		uintptr(unsafe.Pointer(&envPtrs[0])))
	if r1 != 0 {
		return 0, false, syscall.Errno(r1)
	}
	if pid <= 1 {
		// posix_spawn claimed success without a usable pid. This process cannot
		// own or signal that child, so the outcome is unknown, never absent.
		return int(pid), true, errSpawnOutcomeUnknown
	}
	return int(pid), true, nil
}

// spawnStringVector pins the pointer vector and the single backing allocation
// containing every NUL-terminated string it references.
func spawnStringVector(values []string, pins *runtime.Pinner) []*byte {
	buf := make([]byte, 0, 64)
	offsets := make([]int, len(values))
	for i, value := range values {
		offsets[i] = len(buf)
		buf = append(buf, value...)
		buf = append(buf, 0)
	}
	ptrs := make([]*byte, len(values)+1)
	for i, offset := range offsets {
		ptrs[i] = &buf[offset]
	}
	if len(buf) != 0 {
		pins.Pin(&buf[0])
	}
	pins.Pin(&ptrs[0])
	return ptrs
}
