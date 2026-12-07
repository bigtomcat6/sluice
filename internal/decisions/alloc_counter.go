//go:build sluice_ffi_alloc_counter

package decisions

/*
#include "ffi.h"
int64_t sluice_ffi_alloc_current(void);
uint64_t sluice_ffi_alloc_total(void);
uint64_t sluice_ffi_alloc_peak(void);
uint32_t sluice_ffi_test_panic(SluiceOutput *out);
*/
import "C"

// Go only supports cgo in ordinary package files, not in _test.go files.
func ffiTestLiveBytes() int64   { return int64(C.sluice_ffi_alloc_current()) }
func ffiTestTotalBytes() uint64 { return uint64(C.sluice_ffi_alloc_total()) }
func ffiTestPeakBytes() uint64  { return uint64(C.sluice_ffi_alloc_peak()) }

func ffiTestPanic() (Result, error) {
	var out C.SluiceOutput
	transport := C.sluice_ffi_test_panic(&out)
	defer release(&out)
	return classify(transport, &out, &Result{})
}

func ffiTestOversizedOutput() (Result, error) {
	out := C.SluiceOutput{status: 200, len: ^C.size_t(0)}
	return classify(C.SLUICE_FFI_STATUS_OK, &out, &Result{})
}
