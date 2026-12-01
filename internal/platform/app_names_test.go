package platform

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestApplicationDirectoryNames(t *testing.T) {
	// Assemble the retired spellings from fragments so this test does not
	// itself become a tracked copy of the residue PR1 scans for.
	legacyDarwin := "Local" + "LLMRouter"
	legacyLinux := "local-llm-" + "router"
	cases := []struct {
		goos    string
		current string
		legacy  string
	}{
		{"darwin", "Sluice", legacyDarwin},
		{"linux", "sluice", legacyLinux},
		{"windows", "Sluice", legacyDarwin},
		{"freebsd", "", ""},
	}
	for _, tc := range cases {
		if got := appDirNameForOS(tc.goos); got != tc.current {
			t.Errorf("%s current directory = %q, want %q", tc.goos, got, tc.current)
		}
		if got := legacyAppDirNameForOS(tc.goos); got != tc.legacy {
			t.Errorf("%s legacy directory = %q, want %q", tc.goos, got, tc.legacy)
		}
	}
	if got := ApplicationDirName(); got != appDirNameForOS(runtime.GOOS) {
		t.Fatalf("ApplicationDirName() = %q, want the %s name", got, runtime.GOOS)
	}
	if CoreExecutableName != "sluice" || LegacyCoreExecutableName != "router" {
		t.Fatalf("core executable names = %q/%q", CoreExecutableName, LegacyCoreExecutableName)
	}
	if GUISettingsDirName != "local.sluice.gui" || GUISettingsFileName != "gui-settings.json" {
		t.Fatalf("GUI settings names = %q/%q", GUISettingsDirName, GUISettingsFileName)
	}
}

func TestLegacyDefaultPathsUseOnlyLegacyNames(t *testing.T) {
	home := func() (string, error) { return filepath.FromSlash("/home/tester"), nil }
	env := func(name string) string {
		switch name {
		case "XDG_CONFIG_HOME":
			return filepath.FromSlash("/xdg/config")
		case "XDG_STATE_HOME":
			return filepath.FromSlash("/xdg/state")
		case "APPDATA":
			return filepath.FromSlash("/roaming")
		case "LOCALAPPDATA":
			return filepath.FromSlash("/local")
		default:
			return ""
		}
	}

	darwin, err := legacyDefaultPaths("darwin", env, home)
	if err != nil {
		t.Fatal(err)
	}
	darwinBase := filepath.Join(filepath.FromSlash("/home/tester"), "Library", "Application Support", LegacyAppDirNameDarwin)
	if darwin.ConfigPath != filepath.Join(darwinBase, "config.toml") || darwin.StateDir != filepath.Join(darwinBase, "state") {
		t.Fatalf("darwin legacy paths = %+v", darwin)
	}

	linux, err := legacyDefaultPaths("linux", env, home)
	if err != nil {
		t.Fatal(err)
	}
	if linux.ConfigPath != filepath.Join("/xdg/config", LegacyAppDirNameLinux, "config.toml") ||
		linux.StateDir != filepath.Join("/xdg/state", LegacyAppDirNameLinux) {
		t.Fatalf("linux legacy paths = %+v", linux)
	}

	windows, err := legacyDefaultPaths("windows", env, home)
	if err != nil {
		t.Fatal(err)
	}
	if windows.ConfigPath != filepath.Join("/roaming", LegacyAppDirNameWindows, "config.toml") ||
		windows.StateDir != filepath.Join("/local", LegacyAppDirNameWindows, "state") {
		t.Fatalf("windows legacy paths = %+v", windows)
	}

	if _, err := legacyDefaultPaths("plan9", env, home); err == nil {
		t.Fatal("unsupported OS accepted")
	}
}

func TestDefaultGUISettingsPathIsIndependentOfProductDirectory(t *testing.T) {
	home := func() (string, error) { return filepath.FromSlash("/home/tester"), nil }
	env := func(name string) string {
		switch name {
		case "XDG_CONFIG_HOME":
			return filepath.FromSlash("/xdg/config")
		case "APPDATA":
			return filepath.FromSlash("/roaming")
		default:
			return ""
		}
	}
	cases := map[string]string{
		"darwin":  filepath.Join("/home/tester", "Library", "Application Support", GUISettingsDirName, GUISettingsFileName),
		"linux":   filepath.Join("/xdg/config", GUISettingsDirName, GUISettingsFileName),
		"windows": filepath.Join("/roaming", GUISettingsDirName, GUISettingsFileName),
	}
	for goos, want := range cases {
		got, err := defaultGUISettingsPath(goos, env, home)
		if err != nil || got != want {
			t.Errorf("%s GUI settings path = %q, %v; want %q", goos, got, err, want)
		}
	}
	if _, err := defaultGUISettingsPath("plan9", env, home); err == nil {
		t.Fatal("unsupported OS accepted")
	}
	production, err := DefaultGUISettingsPath()
	if err != nil || !strings.HasSuffix(production, filepath.Join(GUISettingsDirName, GUISettingsFileName)) {
		t.Fatalf("production GUI settings path = %q, %v", production, err)
	}
}

func TestLayoutForCurrentOS(t *testing.T) {
	base := t.TempDir()
	paths := Paths{
		ConfigPath: filepath.Join(base, "config-root", "config.toml"),
		StateDir:   filepath.Join(base, "state-root"),
	}
	layout := LayoutFor(paths)
	if layout.ConfigRoot != filepath.Join(base, "config-root") || layout.StateDir != paths.StateDir {
		t.Fatalf("layout = %+v", layout)
	}
	switch runtime.GOOS {
	case "darwin":
		if layout.StateRoot != base || layout.UserRoot != base ||
			layout.RuntimeRoot != filepath.Join(base, RuntimeDirName) {
			t.Fatalf("darwin layout = %+v", layout)
		}
	case "windows":
		if layout.StateRoot != base || layout.UserRoot != base || layout.RuntimeRoot != "" {
			t.Fatalf("windows layout = %+v", layout)
		}
	case "linux":
		if layout.StateRoot != paths.StateDir || layout.UserRoot != paths.StateDir || layout.RuntimeRoot != "" {
			t.Fatalf("linux layout = %+v", layout)
		}
	default:
		if layout.StateRoot != paths.StateDir || layout.UserRoot != paths.StateDir || layout.RuntimeRoot != "" {
			t.Fatalf("fallback layout = %+v", layout)
		}
	}
	if entries, err := filepath.Glob(filepath.Join(base, "*")); err != nil || len(entries) != 0 {
		t.Fatalf("LayoutFor created entries %v, %v", entries, err)
	}
}
