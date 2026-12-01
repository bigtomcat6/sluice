//go:build unix

package platform

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestCreatePrivateTempBindsPolicyToDescriptor (finding 8) replaces the staging
// pathname with a symlink to a decoy at the exact creation->privatization
// boundary. The privacy operation must act on the held descriptor, so the decoy
// keeps its permissions/content and the source descriptor ends up private.
func TestCreatePrivateTempBindsPolicyToDescriptor(t *testing.T) {
	dir := t.TempDir()
	decoy := filepath.Join(dir, "decoy")
	decoyContent := []byte("decoy-content")
	if err := os.WriteFile(decoy, decoyContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(decoy, 0o644); err != nil {
		t.Fatal(err)
	}

	prev := privatizeNewHandle
	replaced := false
	privatizeNewHandle = func(f *os.File, isDir bool) error {
		if !replaced {
			replaced = true
			if err := os.Remove(f.Name()); err != nil {
				return err
			}
			if err := os.Symlink(decoy, f.Name()); err != nil {
				return err
			}
		}
		return prev(f, isDir)
	}
	t.Cleanup(func() { privatizeNewHandle = prev })

	f, err := CreatePrivateTemp(dir, ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !replaced {
		t.Fatal("replacement seam was not exercised")
	}

	info, err := os.Stat(decoy)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("decoy permissions changed to %v through a replacement symlink", info.Mode().Perm())
	}
	after, err := os.ReadFile(decoy)
	if err != nil || !bytes.Equal(after, decoyContent) {
		t.Fatal("decoy content changed")
	}

	sourceInfo, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if sourceInfo.Mode().Perm() != 0o600 {
		t.Fatalf("held descriptor is not private: %v", sourceInfo.Mode().Perm())
	}

	// A later path-based privacy check must reject the replaced pathname.
	if err := VerifyPrivateFile(f.Name()); err == nil {
		t.Fatal("later policy check accepted the replaced staging pathname")
	}
}
