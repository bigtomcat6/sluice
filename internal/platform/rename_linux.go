//go:build linux

package platform

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// RenameDirNoReplace atomically renames one directory when the destination does
// not exist. It never falls back to copy-and-delete, so a cross-volume request
// fails instead of becoming a non-atomic migration.
func RenameDirNoReplace(from, to string) error {
	if err := validateRenamePaths(from, to); err != nil {
		return err
	}
	return renameDirNoReplaceAt(unix.AT_FDCWD, from, unix.AT_FDCWD, to)
}

func renameDirNoReplaceAt(fromFD int, from string, toFD int, to string) error {
	if err := unix.Renameat2(fromFD, from, toFD, to, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return platErr(CodeFileExists, "%s already exists", filepath.Base(to))
		}
		return err
	}
	return nil
}
