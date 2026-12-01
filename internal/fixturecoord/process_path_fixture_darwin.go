//go:build lifecyclefixture && darwin && cgo

package fixturecoord

/*
#cgo LDFLAGS: -lproc
#include <libproc.h>
*/
import "C"

import (
	"bytes"
	"path/filepath"
	"unsafe"
)

// Public SDK libproc.h proc_pidpath(int,void*,uint32_t). This is never called
// by pure injected-boundary tests; no private syscall ABI or tool is used.
func processExecutablePath(pid int) (string, error) {
	var buffer [4096]byte
	count := int(C.proc_pidpath(C.int(pid), unsafe.Pointer(&buffer[0]), C.uint32_t(len(buffer))))
	if count <= 0 || count > len(buffer) {
		return "", ErrAbort
	}
	end := bytes.IndexByte(buffer[:], 0)
	if end <= 0 || end > count {
		return "", ErrAbort
	}
	path := string(buffer[:end])
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", ErrAbort
	}
	return path, nil
}

func identityAdapterAvailable() bool { return true }
