// Package platform_test verifies the OS privacy boundary from outside the
// platform package: directory and secret modes on Unix, and object safety.
//
// Windows privacy is a native DACL, so DACL enforcement is NOT_RUN on a
// non-Windows host; those subtests skip with that reason instead of hiding the
// whole file behind a build tag.
package platform_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"sluice/internal/platform"
)

func TestEnsurePrivateDirCreatesDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatal("state path is not a directory")
	}
}

func TestPrivateDirAndSecretModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows privacy is a current-user DACL, not a mode; native check is NOT_RUN on this host")
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}
	assertMode(t, stateDir, 0o700)
	for _, name := range []string{
		platform.SecretDataToken,
		platform.SecretControlToken,
		platform.SecretSessionHMACKey,
	} {
		assertMode(t, filepath.Join(stateDir, name), 0o600)
	}
}

func TestEnsurePrivateDirRejectsInsecureExistingDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes do not apply; native DACL check is NOT_RUN on this host")
	}
	dir := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := platform.EnsurePrivateDir(dir)
	var failure *platform.Error
	if !errors.As(err, &failure) || failure.Code != platform.CodeInsecurePermissions {
		t.Fatalf("err = %v, want code %s", err, platform.CodeInsecurePermissions)
	}
	info, statErr := os.Stat(dir)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("an existing directory must be rejected, not chmodded to %#o", info.Mode().Perm())
	}
}

func TestWritePrivateFileDeniedWhenParentNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory denial does not apply; native check is NOT_RUN on this host")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	parent := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := platform.WritePrivateFile(filepath.Join(parent, "secret"), []byte("value")); err == nil {
		t.Fatal("writing into a non-writable directory must fail")
	}
}

func TestEnsurePrivateDirRequiresExactOwnerMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes do not apply; native DACL check is NOT_RUN on this host")
	}
	base := t.TempDir()
	usable := filepath.Join(base, "usable")
	if err := os.Mkdir(usable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := platform.EnsurePrivateDir(usable); err != nil {
		t.Fatalf("an existing 0700 current-user directory must be accepted: %v", err)
	}
	for _, mode := range []os.FileMode{0o600, 0o500, 0o770, 0o777} {
		dir := filepath.Join(base, fmt.Sprintf("mode-%#o", mode))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		err := platform.EnsurePrivateDir(dir)
		var failure *platform.Error
		if !errors.As(err, &failure) || failure.Code != platform.CodeInsecurePermissions {
			t.Fatalf("mode %#o: err = %v, want code %s", mode, err, platform.CodeInsecurePermissions)
		}
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s has mode %#o, want %#o", path, info.Mode().Perm(), want)
	}
}
