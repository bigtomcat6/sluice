//go:build darwin && arm64

package decisions

/*
#cgo LDFLAGS: -L${SRCDIR}/../../build/rust-lib/darwin-arm64 -lsluice_ffi
#cgo CFLAGS: -I${SRCDIR}
#include "ffi.h"
*/
import "C"