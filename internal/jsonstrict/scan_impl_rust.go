//go:build sluice_jsonstrict_rust

package jsonstrict

/*
#cgo CFLAGS: -I${SRCDIR}/../../crates/jsonstrict-ffi/include
#cgo LDFLAGS: -L${SRCDIR}/../../crates/jsonstrict-ffi/target/release -lsluice_jsonstrict_ffi
#cgo linux LDFLAGS: -ldl -lpthread -lm
#cgo windows LDFLAGS: -lws2_32 -luserenv -lbcrypt -lntdll -ldbghelp -lsynchronization
#include "sluice_jsonstrict.h"
*/
import "C"

import "unsafe"

// rustBackend lets the tagged tests prove the Rust implementation, rather than
// the pure-Go fallback, is the one that got linked.
const rustBackend = true

// Result codes mirror include/sluice_jsonstrict.h. The C enum is intentionally
// repeated here because cgo does not expose every enum spelling reliably.
const (
	rustResultOK            = 0
	rustResultDuplicateKey  = 1
	rustResultTooDeep       = 2
	rustResultTooLarge      = 3
	rustResultTrailingValue = 4
	rustResultSyntax        = 5
)

// checkNoDuplicateKeys passes the request buffer directly to Rust. The pointer
// is borrowed only for the duration of the call, so no Go copy is made.
func checkNoDuplicateKeys(raw []byte, limits scanLimits) error {
	return rustCheck(raw, limits)
}

func rustCheck(raw []byte, limits scanLimits) error {
	var pointer *C.uint8_t
	if len(raw) > 0 {
		pointer = (*C.uint8_t)(unsafe.Pointer(&raw[0]))
	}
	result := uint32(C.sluice_jsonstrict_check(
		pointer,
		C.size_t(len(raw)),
		C.size_t(limits.depth),
		C.size_t(limits.members),
		C.size_t(limits.tokens),
	))
	switch result {
	case rustResultOK:
		return nil
	case rustResultDuplicateKey:
		return ErrDuplicateKey
	case rustResultTooDeep:
		return ErrTooDeep
	case rustResultTooLarge:
		return ErrTooLarge
	case rustResultTrailingValue:
		return errTrailingValue
	default:
		return errSyntax
	}
}

func rustABIVersion() uint32 {
	return uint32(C.sluice_jsonstrict_abi_version())
}

// rustNoOp measures only the Go-to-C transition.
func rustNoOp() {
	C.sluice_jsonstrict_noop()
}

// rustResetAllocStats starts a new single-threaded Rust-heap measurement.
func rustResetAllocStats() {
	C.sluice_jsonstrict_alloc_reset()
}

func rustAllocTotal() uint64 {
	return uint64(C.sluice_jsonstrict_alloc_total())
}

func rustAllocPeak() uint64 {
	return uint64(C.sluice_jsonstrict_alloc_peak())
}
