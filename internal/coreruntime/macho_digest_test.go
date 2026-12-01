package coreruntime_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"sluice/internal/coreruntime"
)

const (
	goldenUnsignedCodeSHA256 = "f9bc2802fe6082c068dc9ff1d5e8f117bac8c89d859f4ac3618c3d0200a3341e"
	goldenSignedCodeSHA256   = "f9bc2802fe6082c068dc9ff1d5e8f117bac8c89d859f4ac3618c3d0200a3341e"
	testCommit               = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func digestFixture(t *testing.T, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "macho", name)
}

func TestCodeSHA256RejectsNonMachO(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "not-macho-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("not a Mach-O binary")); err != nil {
		t.Fatal(err)
	}
	if _, err := coreruntime.CodeSHA256(f); err == nil {
		t.Fatal("accepted non-Mach-O input")
	}
}
