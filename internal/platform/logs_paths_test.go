package platform

import (
	"path/filepath"
	"runtime"
	"testing"
)

func TestDefaultLogsRootUsesTheProductDirectory(t *testing.T) {
	home := func() (string, error) { return filepath.FromSlash("/home/tester"), nil }
	env := func(string) string { return "" }
	darwinCurrent, err := defaultLogsRoot("darwin", env, home)
	if err != nil {
		t.Fatal(err)
	}
	darwinLegacy, err := defaultLogsRootNamed("darwin", LegacyAppDirNameDarwin, env, home)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(filepath.FromSlash("/home/tester"), "Library", "Logs")
	if darwinCurrent != filepath.Join(base, AppDirNameDarwin) {
		t.Fatalf("current macOS logs root = %q", darwinCurrent)
	}
	if darwinLegacy != filepath.Join(base, LegacyAppDirNameDarwin) {
		t.Fatalf("legacy macOS logs root = %q", darwinLegacy)
	}
	for _, goos := range []string{"linux", "windows"} {
		got, err := defaultLogsRootNamed(goos, "ignored", env, home)
		if err != nil || got != "" {
			t.Fatalf("%s logs root = %q, %v; want empty", goos, got, err)
		}
	}
	if _, err := defaultLogsRootNamed("plan9", "", env, home); err == nil {
		t.Fatal("unsupported OS accepted")
	}
	if runtime.GOOS == "darwin" {
		current, err := DefaultLogsRoot()
		if err != nil || !filepath.IsAbs(current) || filepath.Base(current) != AppDirNameDarwin {
			t.Fatalf("production current logs root = %q, %v", current, err)
		}
		legacy, err := LegacyDefaultLogsRoot()
		if err != nil || !filepath.IsAbs(legacy) || filepath.Base(legacy) != LegacyAppDirNameDarwin {
			t.Fatalf("production legacy logs root = %q, %v", legacy, err)
		}
	} else {
		current, err := DefaultLogsRoot()
		if err != nil || current != "" {
			t.Fatalf("production non-macOS logs root = %q, %v", current, err)
		}
		legacy, err := LegacyDefaultLogsRoot()
		if err != nil || legacy != "" {
			t.Fatalf("production non-macOS legacy logs root = %q, %v", legacy, err)
		}
	}
}
