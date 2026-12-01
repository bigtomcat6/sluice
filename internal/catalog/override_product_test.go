//go:build !routertest

package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProductIgnoresTestCatalog proves the normal product build never consults
// ROUTER_TEST_CATALOG: a valid override file and a missing path are both ignored,
// and Load returns the frozen public catalog unchanged.
func TestProductIgnoresTestCatalog(t *testing.T) {
	dir := t.TempDir()
	override := filepath.Join(dir, "override.json")
	if err := os.WriteFile(override, []byte(`{"opencode-go":"http://127.0.0.1:41234/v1"}`), 0o600); err != nil {
		t.Fatalf("write override: %v", err)
	}

	for _, env := range []string{override, filepath.Join(dir, "does-not-exist.json")} {
		t.Setenv("ROUTER_TEST_CATALOG", env)
		got, err := Load()
		if err != nil {
			t.Fatalf("Load() with ROUTER_TEST_CATALOG=%q: unexpected error %v", env, err)
		}
		want := Builtins()
		if len(got) != len(want) {
			t.Fatalf("Load() returned %d templates, want the frozen %d", len(got), len(want))
		}
		for i := range want {
			if got[i].BaseURL != want[i].BaseURL {
				t.Fatalf("Load()[%d].BaseURL = %q, want public %q (product must ignore the test catalog)", i, got[i].BaseURL, want[i].BaseURL)
			}
		}
	}
}
