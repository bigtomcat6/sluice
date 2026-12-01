package coreruntime

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestReleaseBuildAcceptsExactlyOneCoreKey pins the release-manifest identity:
// each App generation keeps its own complete Core key, and a manifest naming
// more than one generation is ambiguous and refused.
func TestReleaseBuildAcceptsExactlyOneCoreKey(t *testing.T) {
	commit := strings.Repeat("a", 40)
	base := func(binaries map[string]string) map[string]any {
		return map[string]any{
			"version": "0.1.19", "commit": commit, "binary_digest_kind": "unsigned_macho_sha256",
			"verification": map[string]any{"status": "passed", "commit": commit, "source_clean": true},
			"binaries":     binaries,
		}
	}
	for _, tc := range []struct {
		name     string
		binaries map[string]string
		coreKey  string
	}{
		{
			name:     "current Sluice key",
			binaries: map[string]string{"sluice": strings.Repeat("b", 64), "sluice-gui": strings.Repeat("c", 64)},
			coreKey:  "sluice",
		},
		{
			name:     "previous ModelRouter key",
			binaries: map[string]string{"model-router": strings.Repeat("b", 64), "sluice-gui": strings.Repeat("c", 64)},
			coreKey:  "model-router",
		},
		{
			name:     "oldest router key",
			binaries: map[string]string{"router": strings.Repeat("b", 64), "sluice-gui": strings.Repeat("c", 64)},
			coreKey:  "router",
		},
		{
			name: "Sluice and oldest keys",
			binaries: map[string]string{
				"sluice":     strings.Repeat("b", 64),
				"router":     strings.Repeat("d", 64),
				"sluice-gui": strings.Repeat("c", 64),
			},
		},
		{
			name: "ModelRouter and oldest keys",
			binaries: map[string]string{
				"model-router": strings.Repeat("b", 64),
				"router":       strings.Repeat("d", 64),
				"sluice-gui":   strings.Repeat("c", 64),
			},
		},
		{
			name: "Sluice and ModelRouter keys",
			binaries: map[string]string{
				"sluice":       strings.Repeat("b", 64),
				"model-router": strings.Repeat("d", 64),
				"sluice-gui":   strings.Repeat("c", 64),
			},
		},
		{
			name:     "neither key",
			binaries: map[string]string{"sluice-gui": strings.Repeat("c", 64)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(base(tc.binaries))
			if err != nil {
				t.Fatal(err)
			}
			release, err := decodeReleaseBuild(raw)
			if (err == nil) != (tc.coreKey != "") {
				t.Fatalf("decode core key %q: %v", tc.coreKey, err)
			}
			if tc.coreKey != "" && release.coreName != tc.coreKey {
				t.Fatalf("decoded core key %q, want %q", release.coreName, tc.coreKey)
			}
		})
	}
}
