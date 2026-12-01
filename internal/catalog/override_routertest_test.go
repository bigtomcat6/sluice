//go:build routertest

package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/configured"
)

// writeOverride writes a raw override document and points ROUTER_TEST_CATALOG at
// it for the duration of the test.
func writeOverride(t *testing.T, raw string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "catalog-override.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write override: %v", err)
	}
	t.Setenv("ROUTER_TEST_CATALOG", path)
}

// TestRoutertestDropsUncoveredAndNonLoopback pins the test-build catalog overlay:
// only literal 127.0.0.1/[::1] upstreams are accepted, any other host or URL form
// is rejected, uncovered templates are removed, and the frozen provider
// default declaration never falls below 1M/64K.
func TestRoutertestDropsUncoveredAndNonLoopback(t *testing.T) {
	t.Run("loopback-v4-allowed-and-uncovered-removed", func(t *testing.T) {
		writeOverride(t, `{"opencode-go":"http://127.0.0.1:41234/v1/"}`)
		got, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(got) != 1 || got[0].ID != "opencode-go" {
			t.Fatalf("Load returned %+v, want only the covered opencode-go template", ids(got))
		}
		if got[0].BaseURL != "http://127.0.0.1:41234/v1" {
			t.Fatalf("overridden BaseURL = %q, want canonical loopback", got[0].BaseURL)
		}
		// The override may not inject a wire model, headers or body.
		builtin, _ := builtinByID("opencode-go")
		if got[0].WireModel != builtin.WireModel || got[0].Headers["x-opencode-session"] != "{session}" || len(got[0].Body) != 0 {
			t.Fatalf("override altered non-URL fields: %+v", got[0])
		}
	})

	t.Run("loopback-v6-allowed", func(t *testing.T) {
		writeOverride(t, `{"deepseek":"http://[::1]:41234"}`)
		got, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(got) != 1 || got[0].ID != "deepseek" || got[0].BaseURL != "http://[::1]:41234" {
			t.Fatalf("Load returned %+v, want only deepseek at [::1]", ids(got))
		}
	})

	rejected := map[string]string{
		"hostname":     `{"opencode-go":"https://example.invalid/v1"}`,
		"public-ipv4":  `{"opencode-go":"https://192.0.2.1/v1"}`,
		"userinfo":     `{"opencode-go":"https://user:pass@127.0.0.1:41234/v1"}`,
		"loopback-dns": `{"opencode-go":"http://localhost:41234/v1"}`,
	}
	for name, raw := range rejected {
		t.Run("rejects-"+name, func(t *testing.T) {
			writeOverride(t, raw)
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted a non-loopback override: %s", raw)
			}
		})
	}

	t.Run("rejects-unknown-template-without-key", func(t *testing.T) {
		const key = "not-a-provider"
		writeOverride(t, `{"`+key+`":"http://127.0.0.1:41234/v1"}`)
		_, err := Load()
		if err == nil {
			t.Fatal("Load accepted an unknown template id")
		}
		if strings.Contains(err.Error(), key) {
			t.Fatalf("error leaked the offending key: %q", err.Error())
		}
	})

	t.Run("rejects-duplicate-key-without-key", func(t *testing.T) {
		writeOverride(t, `{"opencode-go":"http://127.0.0.1:41234/v1","opencode-go":"http://127.0.0.1:41235/v1"}`)
		_, err := Load()
		if err == nil {
			t.Fatal("Load accepted a duplicate JSON key")
		}
		if strings.Contains(err.Error(), "opencode-go") {
			t.Fatalf("error leaked the offending key: %q", err.Error())
		}
	})

	t.Run("missing-env-fails-closed", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_CATALOG", "")
		if _, err := Load(); err == nil {
			t.Fatal("Load without ROUTER_TEST_CATALOG must fail closed, not serve public URLs")
		}
	})

	t.Run("empty-override-removes-everything", func(t *testing.T) {
		writeOverride(t, `{}`)
		got, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("empty override returned %+v, want no templates", ids(got))
		}
	})

	// The default declared limit comes from the frozen disclosure, not from the
	// filtered overlay, so it never drops when test templates are removed.
	if min := minBuiltinLimit(); min != (configured.Limit{Context: 1_000_000, Output: 65_536}) {
		t.Fatalf("frozen default limit = %+v, want 1000000/65536", min)
	}
}

// TestRoutertestOverrideReadBounds pins the bounded, regular-file-only read of
// the override document. The opened descriptor must be a regular file (a
// directory or a device such as /dev/null is rejected instead of being read),
// and the read must bound the actual bytes rather than trusting a pre-open size:
// a document exactly at the limit is accepted and one byte over is rejected.
func TestRoutertestOverrideReadBounds(t *testing.T) {
	t.Run("rejects-directory-as-non-regular", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_CATALOG", t.TempDir())
		_, err := Load()
		if !errors.Is(err, errOverrideNotRegular) {
			t.Fatalf("Load(directory) error = %v, want errOverrideNotRegular", err)
		}
	})

	t.Run("rejects-non-regular-dev-null", func(t *testing.T) {
		fi, err := os.Stat("/dev/null")
		if err != nil || fi.Mode().IsRegular() {
			t.Skip("/dev/null is unavailable or a regular file on this platform")
		}
		t.Setenv("ROUTER_TEST_CATALOG", "/dev/null")
		if _, err := Load(); !errors.Is(err, errOverrideNotRegular) {
			t.Fatalf("Load(/dev/null) error = %v, want errOverrideNotRegular", err)
		}
	})

	t.Run("exact-limit-accepted", func(t *testing.T) {
		writeOverride(t, paddedOverride(t, maxOverrideReadBytes))
		got, err := Load()
		if err != nil {
			t.Fatalf("Load(exact-limit) error = %v, want acceptance", err)
		}
		if len(got) != 1 || got[0].ID != "opencode-go" {
			t.Fatalf("Load(exact-limit) = %v, want only the covered opencode-go template", ids(got))
		}
	})

	t.Run("over-limit-rejected", func(t *testing.T) {
		writeOverride(t, paddedOverride(t, maxOverrideReadBytes+1))
		if _, err := Load(); err == nil {
			t.Fatal("Load accepted a file one byte past the read bound")
		}
	})
}

// paddedOverride returns a valid override document of exactly n bytes by padding
// the JSON with trailing spaces, which JSON treats as insignificant whitespace.
func paddedOverride(t *testing.T, n int) string {
	t.Helper()
	const base = `{"opencode-go":"http://127.0.0.1:41234/v1"}`
	if n < len(base) {
		t.Fatalf("target %d is smaller than the base document (%d bytes)", n, len(base))
	}
	return base + strings.Repeat(" ", n-len(base))
}

func ids(templates []Template) []string {
	out := make([]string, len(templates))
	for i, tpl := range templates {
		out[i] = tpl.ID
	}
	return out
}

func builtinByID(id string) (Template, bool) {
	for _, tpl := range Builtins() {
		if tpl.ID == id {
			return tpl, true
		}
	}
	return Template{}, false
}
