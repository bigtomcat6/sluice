//go:build windows

package privacy

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPrivacyWindowsDirectorySyncUsesWritableHandle is a native Windows
// regression. The old implementation opened the directory read-only and called
// File.Sync, which reaches FlushFileBuffers without the required GENERIC_WRITE
// access and fails closed on every publication.
func TestPrivacyWindowsDirectorySyncUsesWritableHandle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "测试 state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal("create directory fixture")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal("open root fixture")
	}
	defer root.Close()
	if err := syncRootDirectory(root); err != nil {
		t.Fatalf("writable directory sync failed: %v", err)
	}
}
