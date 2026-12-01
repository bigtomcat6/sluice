//go:build windows

package platform

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func renameDirNoReplaceAt(int, string, int, string) error {
	return platErr(CodeUnsupported, "anchored directory migration is not supported on Windows")
}

// RenameDirNoReplace atomically renames one directory when the destination does
// not exist. MOVEFILE_COPY_ALLOWED is deliberately absent, so a cross-volume
// request fails instead of becoming copy-and-delete.
func RenameDirNoReplace(from, to string) error {
	if err := validateRenamePaths(from, to); err != nil {
		return err
	}
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(fromPtr, toPtr, 0); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return platErr(CodeFileExists, "%s already exists", filepath.Base(to))
		}
		return err
	}
	return nil
}
