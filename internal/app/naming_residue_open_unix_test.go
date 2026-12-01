//go:build unix

package app

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Each open uses the previously opened directory, not a fresh path lookup.
func openResidueFile(root *os.File, name string) (*os.File, error) {
	rootFD := int(root.Fd())
	parent := rootFD
	for rest := name; ; {
		part, tail, isDir := strings.Cut(rest, "/")
		// O_NONBLOCK prevents a FIFO replacement from blocking before fstat.
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if isDir {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(parent, part, flags, 0)
		if parent != rootFD {
			unix.Close(parent)
		}
		if err != nil {
			return nil, &os.PathError{Op: "openat without following symlinks", Path: part, Err: err}
		}
		if !isDir {
			return os.NewFile(uintptr(fd), name), nil
		}
		parent, rest = fd, tail
	}
}
