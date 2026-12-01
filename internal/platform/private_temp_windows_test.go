//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

// TestCreatePrivateTempNativePolicy is the native Windows creation-time policy
// check for the staging factory. The policy is applied atomically by CreateFile
// with the final security descriptor and CREATE_NEW, so the ordinary
// GENERIC_READ|GENERIC_WRITE handle needs no WRITE_OWNER/WRITE_DAC. This only
// runs on Windows; everywhere else it is NOT_RUN, so a cross-compile is never
// presented as native evidence.
func TestCreatePrivateTempNativePolicy(t *testing.T) {
	// t.TempDir() already exists and carries the test runner's inherited DACL,
	// which EnsurePrivateDir correctly rejects before it can create anything.
	// Use a nonexistent child so mkdirChain builds it with the final native
	// owner and protected DACL at creation.
	dir := filepath.Join(t.TempDir(), "private")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	f, err := CreatePrivateTemp(dir, ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkPrivateObject(f.Name(), false); err != nil {
		f.Close()
		t.Fatalf("native creation did not apply the private policy: %v", err)
	}
	data := []byte("synthetic-staging-payload")
	if _, err := f.Write(data); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPrivateFile(f.Name(), int64(len(data)+1))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatalf("read back = %q, want %q", got, data)
	}
}
