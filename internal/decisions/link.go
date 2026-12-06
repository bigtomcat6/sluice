package decisions

/*
#cgo darwin,amd64,!sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/darwin-amd64/libsluice_ffi.a
#cgo darwin,arm64,!sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/darwin-arm64/libsluice_ffi.a
#cgo linux,amd64,!sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/linux-amd64/libsluice_ffi.a
#cgo windows,amd64,!sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/windows-amd64/libsluice_ffi.a

#cgo darwin,amd64,sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/darwin-amd64/alloc-counter/libsluice_ffi.a
#cgo darwin,arm64,sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/darwin-arm64/alloc-counter/libsluice_ffi.a
#cgo linux,amd64,sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/linux-amd64/alloc-counter/libsluice_ffi.a
#cgo windows,amd64,sluice_ffi_alloc_counter LDFLAGS: ${SRCDIR}/../../build/rust-lib/windows-amd64/alloc-counter/libsluice_ffi.a

#cgo linux,amd64 LDFLAGS: -lm -ldl
#cgo windows,amd64 LDFLAGS: -lws2_32 -luserenv -lbcrypt -lntdll

#cgo darwin,amd64 CFLAGS: -DSLUICE_TARGET=darwin_amd64
#cgo darwin,arm64 CFLAGS: -DSLUICE_TARGET=darwin_arm64
#cgo linux,amd64 CFLAGS: -DSLUICE_TARGET=linux_amd64
#cgo windows,amd64 CFLAGS: -DSLUICE_TARGET=windows_amd64
#cgo !sluice_ffi_alloc_counter CFLAGS: -DSLUICE_VARIANT=default
#cgo sluice_ffi_alloc_counter CFLAGS: -DSLUICE_VARIANT=test

#define STAMP_(variant, target) ffi_archive_##variant##_##target.h
#define STAMP(variant, target) STAMP_(variant, target)
#define QUOTE_(name) #name
#define QUOTE(name) QUOTE_(name)
#if !defined(SLUICE_TARGET)
#error "unsupported Core target: no Rust decision static library for this GOOS/GOARCH"
#elif !__has_include(QUOTE(STAMP(SLUICE_VARIANT, SLUICE_TARGET)))
#error "missing Rust decision archive stamp: use 'go run ./scripts/build-ffi --target <GOOS>/<GOARCH>' (add --features alloc-counter for tagged tests)"
#else
#include QUOTE(STAMP(SLUICE_VARIANT, SLUICE_TARGET))

// Go's link cache uses the package content hash, not its compile-input hash.
// Carry the archive digest into the compiled package rather than just including a header.
static const char *archive_sha256(void) { return SLUICE_FFI_ARCHIVE_SHA256; }
#endif
*/
import "C"

func linkedArchiveSHA256() string { return C.GoString(C.archive_sha256()) }
