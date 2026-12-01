package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func TestOpenCodeVersionsPrintOffline(t *testing.T) {
	path, state := c1Files(t, c1Document)
	before, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1", "2"} {
		t.Run(version, func(t *testing.T) {
			code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", version)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			var fragment map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &fragment); err != nil {
				t.Fatal(err)
			}
			key, other, runtime, options := "provider", "providers", "npm", "options"
			wantPackage := "@ai-sdk/openai-compatible"
			if version == "2" {
				key, other, runtime, options = "providers", "provider", "package", "settings"
				wantPackage = "@opencode/ai/providers/openai-compatible/responses"
			}
			if len(fragment[other]) != 0 {
				t.Fatalf("mixed schemas: %s", out)
			}
			var providers map[string]map[string]json.RawMessage
			if err := json.Unmarshal(fragment[key], &providers); err != nil || len(providers) != 1 {
				t.Fatalf("wrong provider map: %s (%v)", out, err)
			}
			p := providers["sluice"]
			var pkg string
			if json.Unmarshal(p[runtime], &pkg) != nil || pkg != wantPackage {
				t.Fatalf("wrong runtime: %s", out)
			}
			var settings openCodeOptions
			if json.Unmarshal(p[options], &settings) != nil || settings.BaseURL != "http://127.0.0.1:18787/v1" || settings.APIKey != "{file:"+filepath.Join(state, "data-token")+"}" {
				t.Fatalf("wrong connection: %s", out)
			}
			var rawSettings map[string]json.RawMessage
			if json.Unmarshal(p[options], &rawSettings) != nil {
				t.Fatalf("wrong settings: %s", out)
			}
			if version == "2" {
				if string(rawSettings["include"]) != "[]" {
					t.Fatalf("v2 must suppress encrypted-reasoning include: %s", out)
				}
				var compatibility struct {
					SupportsPromptCacheKey *bool `json:"supportsPromptCacheKey"`
				}
				if json.Unmarshal(p["compatibility"], &compatibility) != nil ||
					compatibility.SupportsPromptCacheKey == nil || *compatibility.SupportsPromptCacheKey {
					t.Fatalf("v2 must disable the provider prompt cache key: %s", out)
				}
			} else if _, exists := p["compatibility"]; exists {
				t.Fatalf("v1 provider changed: %s", out)
			}
			var models map[string]openCodeModel
			if json.Unmarshal(p["models"], &models) != nil || len(models) != 1 || models["build"].Name != "build" || models["build"].Limit != (openCodeLimit{Context: 500, Output: 100}) {
				t.Fatalf("wrong declared routes: %s", out)
			}
			if strings.Contains(out+stderr, "C1_FAKE_SECRET") || !strings.Contains(stderr, "not activated") {
				t.Fatal("secret/provenance boundary")
			}
			if version == "1" {
				_, original, _ := c1CLI(path, state, "integrate", "opencode", "--print")
				if out != original {
					t.Fatal("default output changed")
				}
			}
		})
	}
	after, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("printing changed router config", err)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 1 {
		t.Fatal("printing opened database or wrote secrets", err)
	}
}

func TestOpenCodeVersionRejectsUnknownBeforeLoadingConfig(t *testing.T) {
	for _, version := range []string{"", "0", "3", "v2", "2.0"} {
		code, out, stderr := c1CLI("/missing/config.toml", "/missing/state", "integrate", "opencode", "--print", "--opencode-version="+version)
		if code != ExitInput || out != "" || !strings.Contains(stderr, "must be 1 or 2") {
			t.Fatalf("version %q: %d %q %q", version, code, out, stderr)
		}
	}
}

func TestOpenCodeVersionsPreserveDeclaredRouteOrder(t *testing.T) {
	path, state := c1Files(t, c1Document)
	document, err := credentials.ReadRouter(filepath.Join(state, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	link := document.Links[0]
	document.Links = []credentials.RouterLink{link, link, link}
	for i, id := range []string{"zebra", "build", "alpha"} {
		document.Links[i].ID = id
	}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), document); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1", "2"} {
		code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", version)
		if code != 0 {
			t.Fatal(code, stderr)
		}
		zebra, build, alpha := strings.Index(out, `"zebra":`), strings.Index(out, `"build":`), strings.Index(out, `"alpha":`)
		if zebra < 0 || build <= zebra || alpha <= build {
			t.Fatalf("version %s reordered routes: %s", version, out)
		}
	}
}
