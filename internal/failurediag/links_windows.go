//go:build windows

package failurediag

import (
	"os"
	"syscall"
)

// hasMultipleLinks reports whether the filesystem object already has another
// directory entry. A Router-owned diagnostics file never shares an inode: a
// hard link to router.db would make SQLite write through to the main database.
func hasMultipleLinks(path string, _ os.FileInfo) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var data syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &data); err != nil {
		return false, err
	}
	return data.NumberOfLinks > 1, nil
}
