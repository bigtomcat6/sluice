package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestC1IntegrateFixedMinimumIndependentOfCurrentModel(t *testing.T) {
	var first string
	path, state := c1Files(t, c1Document)
	for _, model := range []string{"large", "small"} {
		doc := strings.Replace(c1Document, `"model":"large","providers"`, `"model":"`+model+`","providers"`, 1)
		if err := os.WriteFile(filepath.Join(state, "router.json"), []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(filepath.Join(state, "router.json"))
		if err != nil {
			t.Fatal(err)
		}
		code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print")
		if code != 0 {
			t.Fatal(code, stderr)
		}
		var fragment openCodeFragment
		if err := json.Unmarshal([]byte(out), &fragment); err != nil {
			t.Fatal(err)
		}
		provider, ok := fragment.Provider["sluice"]
		if !ok || provider.Options.BaseURL != "http://127.0.0.1:18787/v1" || provider.Models["build"].Limit.Context != 500 || provider.Models["build"].Limit.Output != 100 {
			t.Fatal("wrong fixed declaration", out)
		}
		if first != "" && out != first {
			t.Fatal("current model changed OpenCode declaration")
		}
		first = out
		after, err := os.ReadFile(filepath.Join(state, "router.json"))
		if err != nil || string(after) != string(before) {
			t.Fatal("print mutated router configuration", err)
		}
	}
}
