//go:build (darwin && arm64) || (linux && amd64)

package seal

import (
	"hard-audit-v3-go/internal/contract"
	"os"
	"strings"
	"syscall"
)

type openKind uint8

const (
	openSource openKind = iota
	openCreatedDirectory
	openCreatedFile
)

// Main's explicit Task6 ruling authorizes only this descriptor-relative opener.
// The descriptor is retained and checked; names and flags are closed. No
// AT_FDCWD, path fallback, general trap API or os.Root FD extraction exists.
func openDescriptor(dir *os.File, identity Identity, name string, kind openKind) (*os.File, error) {
	live, c := fileIdentity(dir)
	if c != "" || !sameObject(live, identity) || !directory(live, false) || !allowedOpen(name, kind) {
		return nil, syscall.EPERM
	}
	fd, e := nativeOpenAt(dir, name, kind)
	if e != nil {
		return nil, e
	}
	return os.NewFile(uintptr(fd), name), nil
}

func allowedOpen(name string, kind openKind) bool {
	switch kind {
	case openSource:
		return contract.RoleTable()[name][0] != ""
	case openCreatedFile:
		return contract.RoleTable()[name][0] != "" || name == "manifest.json" || name == "bundle.cj2"
	case openCreatedDirectory:
		if len(name) != 69 || !strings.HasPrefix(name, "root-") {
			return false
		}
		for _, c := range name[5:] {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
		return true
	}
	return false
}

func openFlags(kind openKind) (int, uint32) {
	flags := syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	switch kind {
	case openSource:
		return flags | os.O_RDONLY, 0
	case openCreatedDirectory:
		return flags | os.O_RDONLY | syscall.O_DIRECTORY, 0
	case openCreatedFile:
		return flags | os.O_RDWR | os.O_CREATE | os.O_EXCL, 0600
	}
	return 0, 0 // unreachable after allowedOpen; not a caller-supplied flag route
}

func statIdentity(s os.FileInfo) (Identity, Code) {
	u, ok := s.Sys().(*syscall.Stat_t)
	if !ok {
		return Identity{}, contract.EArchitectureFailure
	}
	return Identity{uint64(u.Dev), uint64(u.Ino), s.Size(), s.ModTime().UnixNano(), u.Uid, uint32(u.Mode), uint64(u.Nlink)}, ""
}
func fileIdentity(f *os.File) (Identity, Code) {
	if f == nil {
		return Identity{}, contract.ELink
	}
	s, e := f.Stat()
	if e != nil {
		return Identity{}, contract.ELink
	}
	return statIdentity(s)
}
func pathIdentity(p string) (Identity, Code) {
	s, e := os.Lstat(p)
	if e != nil {
		return Identity{}, contract.ELink
	}
	return statIdentity(s)
}
func sameObject(a, b Identity) bool {
	return a.Device == b.Device && a.Inode == b.Inode && a.UID == b.UID && a.Mode == b.Mode
}
func directory(a Identity, private bool) bool {
	return a.Mode&syscall.S_IFMT == syscall.S_IFDIR && a.Mode&0022 == 0 &&
		(a.UID == 0 || a.UID == uint32(os.Getuid())) && (!private || a.Mode&0777 == 0700 && a.UID == uint32(os.Getuid()))
}

func sourceFile(a Identity) bool {
	return a.Mode&syscall.S_IFMT == syscall.S_IFREG && a.Mode&07777 == 0600 && a.Nlink == 1 && a.UID == uint32(os.Getuid())
}
