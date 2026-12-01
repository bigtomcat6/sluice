package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// isolatedInstanceDir points every OS's user-instance root into a fresh
// temporary home and returns the resolved, existing root.
func isolatedInstanceDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("APPDATA", filepath.Join(home, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "localappdata"))
	dir, err := UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func setStartupInstanceDir(t *testing.T, dir string) {
	t.Helper()
	previous := startupInstanceDir
	startupInstanceDir = dir
	t.Cleanup(func() { startupInstanceDir = previous })
}

func TestGuardIsArmedInTestBinaries(t *testing.T) {
	if !inTestBinary() {
		t.Fatal("testing.Testing() reported a production binary inside go test")
	}
}

// A goroutine that outlives its test sees the environment the process started
// with; the registry it resolves then is the startup root and must stay
// untouched.
func TestWriteInstanceRefusesStartupRegistryInTestBinary(t *testing.T) {
	dir := isolatedInstanceDir(t)
	setStartupInstanceDir(t, dir)

	cleanup, err := WriteInstance(Instance{PID: 4242, StartedAt: 1, Version: "dev", Commit: "none",
		ControlAddr: "127.0.0.1:1", DataAddr: "127.0.0.1:2", StateDir: filepath.Join(dir, "state")})
	if err == nil {
		cleanup()
		t.Fatal("a test binary wrote the registry root it started with")
	}
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != CodeUnsafePath {
		t.Fatalf("refusal = %v, want %s", err, CodeUnsafePath)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, InstanceName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused write left a registry behind: %v", statErr)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("refused write left files behind: %v", entries)
	}
}

func TestWriteInstanceAllowsIsolatedRegistryAndProductionBinaries(t *testing.T) {
	dir := isolatedInstanceDir(t)
	instance := Instance{PID: 4243, StartedAt: 2, Version: "dev", Commit: "none",
		ControlAddr: "127.0.0.1:1", DataAddr: "127.0.0.1:2", StateDir: filepath.Join(dir, "state")}

	setStartupInstanceDir(t, filepath.Join(t.TempDir(), "elsewhere"))
	cleanup, err := WriteInstance(instance)
	if err != nil {
		t.Fatalf("isolated registry write refused: %v", err)
	}
	cleanup()

	setStartupInstanceDir(t, dir)
	previous := inTestBinary
	inTestBinary = func() bool { return false }
	t.Cleanup(func() { inTestBinary = previous })
	cleanup, err = WriteInstance(instance)
	if err != nil {
		t.Fatalf("production registry write refused: %v", err)
	}
	cleanup()
}
