//go:build routertest

package app

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain gives the routertest build its required synthetic loopback catalog
// when the caller did not supply one. The override interface remains the
// catalog's production-shaped ROUTER_TEST_CATALOG file; no public URL is ever
// reachable from this test binary.
func TestMain(m *testing.M) {
	if os.Getenv("ROUTER_TEST_CATALOG") != "" {
		cleanupEnvironment, err := isolateAppTestEnvironment()
		if err != nil {
			os.Exit(1)
		}
		code := m.Run()
		cleanupFixtureStore()
		cleanupEnvironment()
		os.Exit(code)
	}
	root, err := os.MkdirTemp("", "sluice-routertest-catalog-")
	if err != nil {
		os.Exit(1)
	}
	path := filepath.Join(root, "catalog.json")
	raw := `{"opencode-go":"http://127.0.0.1:19001/v1","commandcode":"http://127.0.0.1:19002/v1","deepseek":"http://127.0.0.1:19003/v1","openrouter":"http://127.0.0.1:19004/v1"}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		_ = os.RemoveAll(root)
		os.Exit(1)
	}
	_ = os.Setenv("ROUTER_TEST_CATALOG", path)
	cleanupEnvironment, err := isolateAppTestEnvironment()
	if err != nil {
		_ = os.RemoveAll(root)
		os.Exit(1)
	}
	code := m.Run()
	cleanupFixtureStore()
	cleanupEnvironment()
	_ = os.RemoveAll(root)
	os.Exit(code)
}
