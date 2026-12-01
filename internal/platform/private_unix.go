//go:build unix

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// mkdirPrivate retains mkdir followed by chmod so a restrictive umask cannot
// leave a newly created directory short of the exact 0700 policy.
func mkdirPrivate(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	return privatizeNewObject(path, true)
}

// checkPrivateObject verifies a Router-owned object without following a
// symlink: current-user owner, no special mode bits, and exactly mode 0700 for
// a directory or 0600 for a regular file.
func checkPrivateObject(path string, wantDir bool) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := checkPrivateObjectInfo(info, wantDir, filepath.Base(path)); err != nil {
		return nil, err
	}
	return info, nil
}

// checkPrivateObjectInfo applies the Unix privacy policy to an already-obtained
// FileInfo. ReadPrivateFile calls it with an fstat result, so the policy and
// the read always refer to the same descriptor.
func checkPrivateObjectInfo(info os.FileInfo, wantDir bool, name string) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return platErr(CodeUnsafePath, "%s is a symlink", name)
	}
	if info.IsDir() != wantDir {
		return platErr(CodeUnsafePath, "%s is not the expected object type", name)
	}
	if !wantDir && !info.Mode().IsRegular() {
		return platErr(CodeUnsafePath, "%s is not a regular file", name)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return platErr(CodeInsecurePermissions, "%s is not owned by the current user", name)
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return platErr(CodeInsecurePermissions, "%s has special mode bits", name)
	}
	want := os.FileMode(0o600)
	if wantDir {
		want = 0o700
	}
	if info.Mode().Perm() != want {
		return platErr(CodeInsecurePermissions, "%s must be mode %#o", name, want)
	}
	return nil
}

// verifyPrivateHandle applies the private regular-file policy to an already
// opened descriptor, so a pathname replacement cannot redirect the check.
func verifyPrivateHandle(f *os.File, name string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return checkPrivateObjectInfo(info, false, name)
}

// privatizePinnedHandle applies the private mode through an opened descriptor
// created below an os.Root. There is no pathname-based fallback.
func privatizePinnedHandle(f *os.File, isDir bool) error {
	return privatizeNewHandle(f, isDir)
}

// openPrivateFile opens path without following a final symlink and returns the
// descriptor that ReadPrivateFile validates and reads. O_CLOEXEC is part of the
// open so an identity descriptor kept open across staging work cannot be
// inherited by a concurrently started child process. It is the narrow seam
// deterministic replacement tests override; production always uses the OS
// no-follow open, and it is not a general filesystem abstraction.
var openPrivateFile = func(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(path))
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ReadPrivateFile opens path without following a final symlink and validates
// the opened descriptor (regular file, current-user owner, exact 0600, no
// special bits) before reading at most maxBytes bytes from that same
// descriptor. O_NONBLOCK keeps a replaced FIFO from blocking the open, and a
// non-regular replacement is rejected by the descriptor check.
func ReadPrivateFile(path string, maxBytes int64) ([]byte, error) {
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkPrivateObjectInfo(info, false, filepath.Base(path)); err != nil {
		return nil, err
	}
	return readBounded(f, maxBytes)
}

// openFileIdentity captures path's no-follow identity without applying the
// private policy. A regular file is opened non-blocking and its descriptor is
// kept open so a replacement cannot recycle its inode before the caller
// compares identities; a symlink or non-regular object is reported from Lstat
// for the caller's own type check.
func openFileIdentity(path string) (*FileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return &FileIdentity{info: info}, nil
	}
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	held, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(info, held) {
		f.Close()
		return nil, platErr(CodeUnsafePath, "%s changed while being opened", filepath.Base(path))
	}
	if !held.Mode().IsRegular() {
		f.Close()
		return &FileIdentity{info: held}, nil
	}
	return &FileIdentity{info: held, closer: f}, nil
}

// privateFileIdentity opens path without following a final symlink and returns
// the policy-validated identity of that descriptor, keeping the descriptor open
// so the inode cannot be recycled before the caller compares it.
func privateFileIdentity(path string) (*FileIdentity, error) {
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if err := checkPrivateObjectInfo(info, false, filepath.Base(path)); err != nil {
		f.Close()
		return nil, err
	}
	return &FileIdentity{info: info, closer: f}, nil
}

// holdOpenFile duplicates f's descriptor so the unlinked inode stays
// referenced until the caller closes the duplicate. ext4 can otherwise hand
// the just-freed inode number to a replacement created at the same pathname,
// making os.SameFile report two distinct files as equal.
func holdOpenFile(f *os.File) (*os.File, error) {
	fd, err := dupCloseOnExec(int(f.Fd()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// dupCloseOnExec duplicates fd with FD_CLOEXEC set by the kernel in the same
// command. A separate syscall.CloseOnExec after syscall.Dup would leave a
// window in which a concurrent fork/exec could inherit the descriptor. AIX has
// no F_DUPFD_CLOEXEC and aliases it to 0; this package does not build for AIX.
func dupCloseOnExec(fd int) (int, error) {
	dup, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_DUPFD_CLOEXEC), 0)
	if errno != 0 {
		return -1, errno
	}
	return int(dup), nil
}

// createPrivateTemp creates a uniquely named staging file and applies the
// private mode through the held descriptor, so a pathname replacement between
// creation and privatization cannot redirect the operation to another file.
func createPrivateTemp(dir, pattern string) (*os.File, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	if err := privatizeNewHandle(f, false); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// privatizeNewHandle applies the private mode through the opened descriptor
// (fchmod) so a pathname replacement cannot redirect the operation to another
// file. It is a package seam so the creation-time replacement race can be
// exercised deterministically.
var privatizeNewHandle = func(f *os.File, isDir bool) error {
	mode := os.FileMode(0o600)
	if isDir {
		mode = 0o700
	}
	return f.Chmod(mode)
}

// privatizeNewObject applies private permissions to an object this process
// just created.
func privatizeNewObject(path string, isDir bool) error {
	mode := os.FileMode(0o600)
	if isDir {
		mode = 0o700
	}
	return os.Chmod(path, mode)
}

// VerifyPrivateExecutable validates a Router-owned executable as a current-user
// regular file with no symlink, special mode bits or group/other access. Unix
// executables are stored at exactly 0700; 0600 is not executable and a wider
// mode would let another account replace or read the helper.
func VerifyPrivateExecutable(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	name := filepath.Base(path)
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return platErr(CodeUnsafePath, "%s is not a regular file", name)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return platErr(CodeInsecurePermissions, "%s is not owned by the current user", name)
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return platErr(CodeInsecurePermissions, "%s has special mode bits", name)
	}
	if info.Mode().Perm() != 0o700 {
		return platErr(CodeInsecurePermissions, "%s must be mode %#o", name, 0o700)
	}
	return nil
}
