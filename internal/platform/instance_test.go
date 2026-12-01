package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveTestPathsKeepsSymlinkParentMeaning(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "target", "inner"), 0700); err != nil {
		t.Fatal(err)
	}
	jump := filepath.Join(root, "jump")
	if err := os.Symlink(filepath.Join(root, "target", "inner"), jump); err != nil {
		t.Fatal(err)
	}
	defaults := Paths{ConfigPath: filepath.Join(root, "defaults", "config.toml"), StateDir: filepath.Join(root, "defaults", "state")}
	paths, err := ResolveTestPaths(jump+"/../missing/config.toml", jump+"/../missing/state", defaults)
	if err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, "target"))
	if err != nil {
		t.Fatal(err)
	}
	if paths.ConfigPath != filepath.Join(target, "missing", "config.toml") || paths.StateDir != filepath.Join(target, "missing", "state") {
		t.Fatalf("resolved lexical instead of filesystem parent: %+v", paths)
	}
}

func TestResolveTestPathsMissingDefaultsCaseAlias(t *testing.T) {
	root := t.TempDir()
	// Existing-parent identity must protect a default directory not created yet.
	upper, err := os.Stat(strings.ToUpper(root))
	lower, _ := os.Stat(root)
	if err != nil || !os.SameFile(upper, lower) {
		t.Skip("case-sensitive filesystem")
	}
	defaults := Paths{ConfigPath: filepath.Join(root, "DefaultConfig", "config.toml"), StateDir: filepath.Join(root, "DefaultState")}
	for _, paths := range []Paths{
		{filepath.Join(root, "defaultconfig", "new", "config.toml"), filepath.Join(root, "custom-state")},
		{filepath.Join(root, "custom.toml"), filepath.Join(root, "defaultstate", "new")},
	} {
		if _, err := ResolveTestPaths(paths.ConfigPath, paths.StateDir, defaults); err == nil {
			t.Errorf("missing default directory case alias admitted: %+v", paths)
		}
	}
}

func TestResolveTestPathsRefusesUnresolvableTraversal(t *testing.T) {
	root := t.TempDir()
	defaults := Paths{ConfigPath: filepath.Join(root, "defaults", "config.toml"), StateDir: filepath.Join(root, "defaults", "state")}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root + "/missing/../config.toml", root + "/loop/config.toml"} {
		if _, err := ResolveTestPaths(path, filepath.Join(root, "custom-state"), defaults); err == nil {
			t.Errorf("unresolvable path admitted: %s", path)
		}
	}
}
