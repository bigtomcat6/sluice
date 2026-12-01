//go:build unix

package failurediag

import (
	"os"
	"syscall"
)

// hasMultipleLinks reports whether the filesystem object already has another
// directory entry. A Router-owned diagnostics file never shares an inode: a
// hard link to router.db would make SQLite write through to the main database.
func hasMultipleLinks(_ string, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true, nil
	}
	return stat.Nlink > 1, nil
}
