//go:build windows && amd64

package decisions

/*
#cgo LDFLAGS: -L${SRCDIR}/../../build/rust-lib/windows-amd64 -lsluice_ffi -lws2_32 -luserenv -lbcrypt -lntdll
#cgo CFLAGS: -I${SRCDIR}
#include "ffi.h"
*/
import "C"