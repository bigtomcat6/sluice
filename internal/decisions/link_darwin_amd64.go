//go:build darwin && amd64

package decisions

/*
#cgo LDFLAGS: -L${SRCDIR}/../../build/rust-lib/darwin-amd64 -lsluice_ffi
#cgo CFLAGS: -I${SRCDIR}
#include "ffi.h"
*/
import "C"