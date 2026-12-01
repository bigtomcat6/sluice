package app

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestOpenCodeFragmentUsesSluiceProvider proves both CLI integration
// versions write only the current provider key. The old prefix remains readable
// by the native OpenCode integration for existing entries, but a new
// integration must not emit it.
func TestOpenCodeFragmentUsesSluiceProvider(t *testing.T) {
	path, state := c1Files(t, c1Document)
	for _, version := range []string{"1", "2"} {
		t.Run(version, func(t *testing.T) {
			code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", version)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			key := "provider"
			if version == "2" {
				key = "providers"
			}
			var fragment map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &fragment); err != nil {
				t.Fatal(err)
			}
			var providers map[string]json.RawMessage
			if err := json.Unmarshal(fragment[key], &providers); err != nil {
				t.Fatal(err)
			}
			if len(providers) != 1 {
				t.Fatalf("version %s provider count = %d: %s", version, len(providers), out)
			}
			if _, ok := providers["sluice"]; !ok {
				t.Fatalf("version %s is missing the sluice provider: %s", version, out)
			}
			if strings.Contains(out, legacyProviderPrefix) {
				t.Fatalf("version %s emitted the pre-rename provider: %s", version, out)
			}
		})
	}
}
