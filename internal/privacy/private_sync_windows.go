//go:build windows

package privacy

import (
	"os"
	"strings"
	"syscall"
)

// syncRootDirectory opens the pinned directory with write access and flushes
// that exact file object. Windows FlushFileBuffers requires GENERIC_WRITE; the
// former read-only root.Open(".").Sync path could never succeed. The opened
// handle is compared with root.Stat before flushing, so a replaced pathname is
// rejected rather than treated as the pinned directory.
func syncRootDirectory(root *os.Root) error {
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() {
		return unavailableError()
	}
	path := windowsLongPath(root.Name())
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(handle), path)
	if f == nil {
		_ = syscall.CloseHandle(handle)
		return unavailableError()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(rootInfo, info) {
		return unavailableError()
	}
	return f.Sync()
}

func windowsLongPath(path string) string {
	if len(path) < 248 || strings.HasPrefix(path, `\\?\`) ||
		strings.HasPrefix(path, `\??\`) || strings.HasPrefix(path, `\\.\`) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
