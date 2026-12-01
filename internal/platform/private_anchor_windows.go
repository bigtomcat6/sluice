//go:build windows

package platform

import (
	"os"
	"path/filepath"
	"syscall"
)

// Access rights needed to apply the private owner and DACL. They are declared
// locally because the stdlib syscall package does not export them.
const (
	readControlAccess = 0x00020000
	writeDACAccess    = 0x00040000
	writeOwnerAccess  = 0x00080000
)

// CreatePrivateDirAt creates one directory relative to a pinned root and then
// applies the private owner/DACL through a handle whose identity is checked
// against that anchored object. chmod is never treated as Windows security,
// and the DACL write cannot be redirected by a pathname swap between the check
// and the mutation because it operates on the opened handle.
func CreatePrivateDirAt(root *os.Root, name string) error {
	if root == nil || name == "" || name == "." {
		return platErr(CodeUnsafePath, "invalid anchored directory name")
	}
	if err := root.Mkdir(name, 0o700); err != nil {
		return err
	}
	cleanup := func() { _ = root.Remove(name) }
	want, err := root.Lstat(name)
	if err != nil || want.Mode()&os.ModeSymlink != 0 || !want.IsDir() {
		cleanup()
		return platErr(CodeUnsafePath, "%s is not an anchored directory", filepath.Base(name))
	}
	native, err := extendedNativePath(filepath.Join(root.Name(), name))
	if err != nil {
		cleanup()
		return err
	}
	p, err := syscall.UTF16PtrFromString(native)
	if err != nil {
		cleanup()
		return err
	}
	handle, err := syscall.CreateFile(
		p,
		readControlAccess|writeDACAccess|writeOwnerAccess,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|fileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		cleanup()
		return err
	}
	f := os.NewFile(uintptr(handle), native)
	opened, err := f.Stat()
	if err != nil || !opened.IsDir() || opened.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(want, opened) {
		_ = f.Close()
		cleanup()
		return platErr(CodeUnsafePath, "%s changed during anchored creation", filepath.Base(name))
	}
	if err := applyPrivateHandleDACL(syscall.Handle(handle), true); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := verifyPrivateHandleDACLFor(syscall.Handle(handle), filepath.Base(name), true); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	return nil
}
