package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Unlike the existing 0500 case, denying traversal forces the non-mutating
// preflight to observe a real OS denial rather than SQLite's lazy WAL setup.
func TestRegistryPermissionDeniedTraversalPreservesFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("NOT_RUN: Unix directory mode oracle")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "router.db")
	s := openRawTestStore(t, path)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := readFileBytes(t, path)
	if err := os.Chmod(dir, 0000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	f, err := os.Open(path)
	if err == nil {
		f.Close()
		t.Skip("NOT_RUN: effective identity bypasses traversal denial")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal("probe was not OS permission denial")
	}
	opened, err := Open(path)
	if opened != nil {
		opened.Close()
	}
	if err == nil {
		t.Fatal("permission-denied preflight opened store")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readFileBytes(t, path)) {
		t.Fatal("OS-denied open changed original file")
	}
}
