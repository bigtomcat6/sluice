package coreruntime

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReleaseVerificationExternalRegression(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for _, test := range []struct {
		name  string
		proof map[string]any
		valid bool
	}{
		{"legacy passed", map[string]any{"status": "passed"}, true},
		{"external not run", map[string]any{"status": "not_run", "scope": "external", "gates": []any{}}, true},
		{"missing scope", map[string]any{"status": "not_run", "gates": []any{}}, false},
		{"wrong scope", map[string]any{"status": "not_run", "scope": "cloud", "gates": []any{}}, false},
		{"missing gates", map[string]any{"status": "not_run", "scope": "external"}, false},
		{"null gates", map[string]any{"status": "not_run", "scope": "external", "gates": nil}, false},
		{"nonempty gates", map[string]any{"status": "not_run", "scope": "external", "gates": []any{map[string]any{"name": "go-fast", "exit": 0}}}, false},
		{"failed", map[string]any{"status": "failed", "scope": "external", "gates": []any{}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.proof["commit"] = commit
			test.proof["source_clean"] = true
			release := map[string]any{
				"version": "0.1.19", "commit": commit, "binary_digest_kind": "unsigned_macho_sha256",
				"verification": test.proof,
				"binaries":     map[string]string{"router": strings.Repeat("b", 64), "sluice-gui": strings.Repeat("c", 64)},
			}
			check := func(valid bool) {
				t.Helper()
				raw, err := json.Marshal(release)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := decodeReleaseBuild(raw); (err == nil) != valid {
					t.Fatalf("decode valid=%v: %v", valid, err)
				}
			}
			check(test.valid)
			test.proof["commit"] = strings.Repeat("d", 40)
			check(false)
			test.proof["commit"] = commit
			test.proof["source_clean"] = false
			check(false)
		})
	}
}
