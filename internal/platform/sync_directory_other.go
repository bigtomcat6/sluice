//go:build !windows

package platform

import "os"

// SyncDirectory flushes a directory entry so a rename, link or removal in it
// survives a crash. Callers use it before committing a document that refers to
// the entry.
func SyncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
