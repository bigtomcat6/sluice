//go:build linux && amd64

package decisions

/*
#cgo LDFLAGS: -L${SRCDIR}/../../build/rust-lib/linux-amd64 -lsluice_ffi -lm -ldl
#cgo CFLAGS: -I${SRCDIR}
#include "ffi.h"
*/
import "C"