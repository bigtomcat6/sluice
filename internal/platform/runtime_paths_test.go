//go:build darwin

package platform_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestRuntimePathsArePrivateAndIsolated(t *testing.T) {
	home := t.TempDir()
	testRoot := filepath.Join(t.TempDir(), "隔离 runtime 中文 空格")
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	paths, err := platform.ResolveRuntimePaths(home, testRoot)
	if err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if paths.Root != canonicalRoot {
		t.Fatalf("root %q, want %q", paths.Root, canonicalRoot)
	}
	for _, dir := range []string{paths.Root, paths.VersionsDir, paths.LogsDir} {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s mode %v", dir, info.Mode())
		}
	}
	if filepath.Dir(paths.ManagerLockPath) != paths.Root ||
		filepath.Dir(paths.ManagerSocketPath) != paths.Root ||
		filepath.Dir(paths.ManagerStatePath) != paths.Root ||
		filepath.Dir(paths.ManagerLogPath) != paths.LogsDir {
		t.Fatalf("runtime layout drifted: %+v", paths)
	}

	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(paths.ManagerLockPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("manager lock mode %v", info.Mode())
	}
	if _, err := platform.AcquireManagerLock(paths); err == nil {
		t.Fatal("acquired the manager lock twice")
	} else {
		var perr *platform.Error
		if !errors.As(err, &perr) || perr.Code != platform.CodeLocked {
			t.Fatalf("second lock error %v", err)
		}
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release2, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := release2(); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimePathsRejectUnsafeTestRoots(t *testing.T) {
	home := t.TempDir()
	t.Run("test root requires test mode", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "")
		if _, err := platform.ResolveRuntimePaths(home, filepath.Join(t.TempDir(), "root")); err == nil {
			t.Fatal("accepted a test root outside test mode")
		}
	})

	t.Run("test root overlaps official trees without writing", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		base := filepath.Join(home, "Library", "Application Support", platform.AppDirNameDarwin)
		for name, root := range map[string]string{
			"runtime":         filepath.Join(base, "runtime"),
			"runtime child":   filepath.Join(base, "runtime", "versions"),
			"state":           filepath.Join(base, "state"),
			"config":          filepath.Join(base, "config.toml"),
			"official parent": filepath.Join(home, "Library", "Application Support"),
			"home":            home,
		} {
			t.Run(name, func(t *testing.T) {
				if _, err := platform.ResolveRuntimePaths(home, root); err == nil {
					t.Fatalf("accepted overlapping test root %q", root)
				}
				if _, err := os.Lstat(filepath.Join(base, "runtime")); !os.IsNotExist(err) {
					t.Fatalf("rejected test root created official runtime state: %v", err)
				}
			})
		}
	})

	t.Run("test root symlink", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		realRoot := filepath.Join(t.TempDir(), "real")
		if err := os.Mkdir(realRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(realRoot, link); err != nil {
			t.Fatal(err)
		}
		if _, err := platform.ResolveRuntimePaths(home, link); err == nil {
			t.Fatal("accepted a symlinked test root")
		}
	})

	t.Run("empty home", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		if _, err := platform.ResolveRuntimePaths("", filepath.Join(t.TempDir(), "root")); err == nil {
			t.Fatal("accepted an empty home")
		}
	})
}

func TestRuntimePathsProductionLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	paths, err := platform.ResolveRuntimePaths(home, "")
	if err != nil {
		t.Fatal(err)
	}
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(canonicalHome, "Library", "Application Support", platform.AppDirNameDarwin, "runtime")
	if paths.Root != want {
		t.Fatalf("root %q, want %q", paths.Root, want)
	}
	if !strings.HasSuffix(paths.ManagerLockPath, string(filepath.Separator)+"manager.lock") {
		t.Fatalf("lock path %q", paths.ManagerLockPath)
	}
}

func TestRuntimePathsRejectCaseInsensitiveHomeAlias(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	alias, ok := caseAlias(t, home)
	if !ok {
		t.Skip("filesystem has no case-insensitive alias for the temp home")
	}
	official := filepath.Join(alias, "Library", "Application Support", platform.AppDirNameDarwin, "runtime")
	if _, err := platform.ResolveRuntimePaths(home, official); err == nil {
		t.Fatalf("accepted case-insensitive HOME alias %q", official)
	}
	if _, err := os.Lstat(filepath.Join(home, "Library", "Application Support", platform.AppDirNameDarwin, "runtime")); !os.IsNotExist(err) {
		t.Fatalf("rejected alias created official runtime state: %v", err)
	}
}

func caseAlias(t *testing.T, path string) (string, bool) {
	t.Helper()
	for _, alias := range []string{strings.ToUpper(path), strings.ToLower(path)} {
		if alias == path {
			continue
		}
		original, err := os.Stat(path)
		if err != nil {
			continue
		}
		other, err := os.Stat(alias)
		if err == nil && os.SameFile(original, other) {
			return alias, true
		}
	}
	return "", false
}

func TestValidateTestRuntimeRootRejectsFormalOverlapAncestorAndAlias(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(home, "Library", "Application Support", platform.AppDirNameDarwin)
	formal := []string{
		filepath.Join(base, "runtime"),
		filepath.Join(base, "state"),
		filepath.Join(base, "config.toml"),
		base,
		home,
	}
	for _, root := range formal {
		if _, err := platform.ValidateTestRuntimeRoot(home, root); err == nil {
			t.Fatalf("formal/ancestor root accepted: %s", root)
		}
	}
	valid, err := os.MkdirTemp("/tmp", "mr7-valid-root-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(valid)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(valid, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := platform.ValidateTestRuntimeRoot(home, alias); err == nil {
		t.Fatal("symlink alias test root accepted")
	}
	resolved, err := platform.ValidateTestRuntimeRoot(home, valid)
	if err != nil || resolved == "" {
		t.Fatalf("isolated root rejected: %s %v", resolved, err)
	}
}
