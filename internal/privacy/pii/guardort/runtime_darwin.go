//go:build darwin

package guardort

import (
	"encoding/binary"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"sluice/internal/platform"
)

// AuthorizedRuntimePaths resolves the real account's existing runtime layout.
// Neither HOME nor the lifecycle fixture's test-root flags grant ORT authority.
func AuthorizedRuntimePaths() (platform.RuntimePaths, error) {
	if os.Geteuid() != os.Getuid() {
		return platform.RuntimePaths{}, ErrArtifactInvalid
	}
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || !filepath.IsAbs(account.HomeDir) {
		return platform.RuntimePaths{}, ErrArtifactInvalid
	}
	return platform.RuntimePathsAt(filepath.Join(account.HomeDir, "Library", "Application Support", platform.AppDirNameDarwin, platform.RuntimeDirName))
}

// VerifyRuntimeVersion binds an official build to its authorized versions tree.
func VerifyRuntimeVersion(paths platform.RuntimePaths, versionDir string) error {
	id := filepath.Base(versionDir)
	if !filepath.IsAbs(paths.Root) || filepath.Clean(paths.Root) != paths.Root ||
		paths.VersionsDir != filepath.Join(paths.Root, platform.VersionsDirName) ||
		versionDir != filepath.Join(paths.VersionsDir, id) || len(id) != 105 || id[40] != '-' ||
		!lowerHex(id[:40]) || !hex64(id[41:]) {
		return ErrArtifactInvalid
	}
	// Walk from / down, so each lookup is protected by the already-checked
	// parent. A system sticky directory may hold a trusted owner's child;
	// any other group/world-writable ancestor can replace a private subtree.
	var ancestors []string
	for path := versionDir; ; path = filepath.Dir(path) {
		ancestors = append(ancestors, path)
		if path == "/" {
			break
		}
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		info, err := os.Lstat(ancestors[i])
		if err != nil || !info.IsDir() || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			return ErrArtifactInvalid
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && stat.Uid != uint32(os.Getuid())) ||
			(info.Mode().Perm()&0o022 != 0 && (stat.Uid != 0 || info.Mode()&os.ModeSticky == 0)) || !noACLGrants(ancestors[i]) {
			return ErrArtifactInvalid
		}
	}
	for _, dir := range []string{paths.Root, paths.VersionsDir, versionDir} {
		if platform.VerifyRuntimeDir(dir) != nil {
			return ErrArtifactInvalid
		}
	}
	return nil
}

// macOS can grant access beyond the BSD mode via a kauth_filesec ACL. Accept
// only deny entries (in particular the standard macOS home "deny delete").
func noACLGrants(path string) bool {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	attrs := struct {
		count, reserved                 uint16
		common, volume, dir, file, fork uint32
	}{count: 5, common: unix.ATTR_CMN_EXTENDED_SECURITY}
	const header, ace = 44, 24 // kauth_filesec fixed header and kauth_ace
	var reply [12 + header + 128*ace]byte
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), unix.FSOPT_REPORT_FULLSIZE, 0)
	u32 := binary.NativeEndian.Uint32
	total, offset, size := int(u32(reply[0:4])), int(int32(u32(reply[4:8])))+4, int(u32(reply[8:12]))
	if errno != 0 || total < 12 || total > len(reply) {
		return false
	}
	if size == 0 {
		return true
	}
	if size < header || offset < 12 || offset > total || size > total-offset {
		return false
	}
	acl := reply[offset : offset+size]
	count := u32(acl[36:40])
	if u32(acl[:4]) != 0x012cc16d { // KAUTH_FILESEC_MAGIC
		return false
	}
	if count == ^uint32(0) { // KAUTH_FILESEC_NOACL
		return size == header
	}
	if count > 128 || size != header+int(count)*ace {
		return false
	}
	for i := header; i < size; i += ace {
		if u32(acl[i+16:i+20])&0xf != 2 { // KAUTH_ACE_KINDMASK / KAUTH_ACE_DENY
			return false
		}
	}
	return true
}
