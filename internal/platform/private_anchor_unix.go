//go:build unix

package platform

import (
	"os"
	"path/filepath"
)

// CreatePrivateDirAt creates one directory relative to a pinned root and
// applies the exact 0700 policy through the same anchored namespace. mkdirat
// and chmodat cannot follow a parent replaced after a caller's check, and the
// restrictive-umask repair uses no absolute path operation.
func CreatePrivateDirAt(root *os.Root, name string) error {
	if root == nil || name == "" || name == "." {
		return platErr(CodeUnsafePath, "invalid anchored directory name")
	}
	if err := root.Mkdir(name, 0o700); err != nil {
		return err
	}
	if err := root.Chmod(name, 0o700); err != nil {
		_ = root.Remove(name)
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		_ = root.Remove(name)
		return err
	}
	if err := checkPrivateObjectInfo(info, true, filepath.Base(name)); err != nil {
		_ = root.Remove(name)
		return err
	}
	return nil
}
