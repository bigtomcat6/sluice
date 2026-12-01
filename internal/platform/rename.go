package platform

import (
	"errors"
	"os"
	"path/filepath"
)

// validateRenamePaths rejects aliases, non-directories and existing
// destinations before the OS-specific no-replace rename is attempted.
func validateRenamePaths(from, to string) error {
	if from == "" || to == "" || !filepath.IsAbs(from) || !filepath.IsAbs(to) {
		return platErr(CodeUnsafePath, "rename paths must be absolute")
	}
	from, to = filepath.Clean(from), filepath.Clean(to)
	if from == to {
		return platErr(CodeUnsafePath, "rename source and destination are the same")
	}
	if filepath.Dir(from) == from || filepath.Dir(to) == to {
		return platErr(CodeUnsafePath, "the filesystem root cannot be migrated")
	}
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(from))
	}
	if !info.IsDir() {
		return platErr(CodeUnsafePath, "%s is not a directory", filepath.Base(from))
	}
	if _, err := os.Lstat(to); err == nil {
		return platErr(CodeFileExists, "%s already exists", filepath.Base(to))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
