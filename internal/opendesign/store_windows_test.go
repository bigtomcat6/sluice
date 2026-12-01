//go:build windows

package opendesign

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/platform"
)

// TestStorePrivateReparseTarget proves the Windows writer/reader reject a
// reparse-point destination rather than following it. This is a behavior check,
// not a DACL acceptance run; DACL acceptance still requires a Windows host.
func TestStorePrivateReparseTarget(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "quota-accounts.json")
	decoy := filepath.Join(dir, "decoy.json")
	writeQuotaRaw(t, decoy, quotaDocumentJSON())
	decoyBefore := readQuotaRaw(t, decoy)
	if err := os.Symlink(decoy, path); err != nil {
		t.Skipf("reparse point creation unavailable: %v", err)
	}

	if _, err := ReadBindings(path); err == nil {
		t.Fatal("reparse-point source accepted")
	} else {
		assertFixedStoreError(t, err)
	}
	result, err := WriteBindings(context.Background(), path, sampleQuotaBindings())
	if err == nil || result.Committed {
		t.Fatalf("reparse-point target accepted: %+v, %v", result, err)
	}
	assertFixedStoreError(t, err)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("reparse-point target was followed or replaced")
	}
	if after := readQuotaRaw(t, decoy); !bytes.Equal(decoyBefore, after) {
		t.Fatal("reparse-point decoy was modified")
	}
	assertNoQuotaTemp(t, dir)
}
