package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimePathsAtCreatesNothing(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "missing runtime")
	paths, err := RuntimePathsAt(root)
	if err != nil {
		t.Fatal(err)
	}
	if paths.Root != root ||
		paths.VersionsDir != filepath.Join(root, VersionsDirName) ||
		paths.LogsDir != filepath.Join(root, LogsDirName) ||
		paths.ManagerLockPath != filepath.Join(root, ManagerLockName) ||
		paths.ManagerSocketPath != filepath.Join(root, ManagerSocketName) ||
		paths.ManagerStatePath != filepath.Join(root, ManagerStateName) ||
		paths.ManagerLogPath != filepath.Join(root, LogsDirName, ManagerLogName) {
		t.Fatalf("runtime paths = %+v", paths)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RuntimePathsAt created %q: %v", root, err)
	}
	if _, err := os.Lstat(paths.LogsDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RuntimePathsAt created logs: %v", err)
	}
}

func TestRuntimePathsAtRejectsInvalidRoot(t *testing.T) {
	for _, root := range []string{"", "relative/runtime", "."} {
		if _, err := RuntimePathsAt(root); err == nil {
			t.Fatalf("accepted runtime root %q", root)
		} else {
			var perr *Error
			if !errors.As(err, &perr) || perr.Code != CodeRuntimeInvalid {
				t.Fatalf("root %q error = %v", root, err)
			}
		}
	}
}

func TestRuntimePathsForRootCreatesPrivateTree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "private runtime")
	paths, err := runtimePathsForRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{paths.Root, paths.VersionsDir, paths.LogsDir} {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %v", dir, info.Mode())
		}
	}
}
