//go:build windows

package platform

import (
	"errors"
	"os"
	"syscall"
)

// SyncDirectory flushes a directory entry so a rename, link or removal in it
// survives a crash. Windows FlushFileBuffers requires GENERIC_WRITE, so the
// directory is opened with write access rather than through os.Open's
// read-only handle. The opened object is compared with the pathname snapshot
// before flushing, so a replaced directory is rejected.
func SyncDirectory(dir string) error {
	want, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !want.IsDir() {
		return &os.PathError{Op: "sync", Path: dir, Err: errors.New("not a directory")}
	}
	nativePath, err := extendedNativePath(dir)
	if err != nil {
		return err
	}
	p, err := syscall.UTF16PtrFromString(nativePath)
	if err != nil {
		return err
	}
	handle, err := syscall.CreateFile(
		p,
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
	f := os.NewFile(uintptr(handle), dir)
	if f == nil {
		_ = syscall.CloseHandle(handle)
		return errors.New("directory handle could not be wrapped")
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil || !os.SameFile(want, got) {
		return errors.New("directory changed while opening it for sync")
	}
	return f.Sync()
}
