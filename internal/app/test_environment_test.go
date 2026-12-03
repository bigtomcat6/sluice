package app

import (
	"os"
	"path/filepath"
)

// isolateAppTestEnvironment points every OS default-path lookup at a throwaway
// HOME/XDG/AppData tree. In-package tests exercise the production CLI entry and
// its legacy-directory migration, so without this boundary a test could inspect
// or migrate the developer's real Sluice installation. The returned
// function restores the previous environment and removes the temporary tree.
func isolateAppTestEnvironment() (func(), error) {
	disableStartupImageRefreshForTest = true
	disableStartupCatalogRefreshForTest = true
	base, err := os.MkdirTemp("", "sluice-app-test-environment-")
	if err != nil {
		return nil, err
	}
	values := map[string]string{
		"HOME":            filepath.Join(base, "home"),
		"USERPROFILE":     filepath.Join(base, "home"),
		"XDG_CONFIG_HOME": filepath.Join(base, "xdg-config"),
		"XDG_STATE_HOME":  filepath.Join(base, "xdg-state"),
		"APPDATA":         filepath.Join(base, "appdata"),
		"LOCALAPPDATA":    filepath.Join(base, "localappdata"),
	}
	saved := make(map[string]*string, len(values))
	for name, value := range values {
		if err := os.MkdirAll(value, 0o700); err != nil {
			return nil, err
		}
		if previous, ok := os.LookupEnv(name); ok {
			saved[name] = &previous
		} else {
			saved[name] = nil
		}
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
	}
	return func() {
		for name, previous := range saved {
			if previous == nil {
				_ = os.Unsetenv(name)
			} else {
				_ = os.Setenv(name, *previous)
			}
		}
		_ = os.RemoveAll(base)
	}, nil
}
