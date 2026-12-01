package app

import (
	"bytes"
	"context"
	"encoding/json"
	"sluice/internal/catalog"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfiguredCandidatePrintDoesNotActivate(t *testing.T) {
	path, state := c1Files(t, c1Document)
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := credentials.ReadRouter(filepath.Join(state, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Links[0].ID = "next"
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	candidate, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	deps := cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) {
		t.Fatal("candidate contacted running Core")
		return nil, nil
	}}
	for _, args := range [][]string{{"config", "check"}, {"integrate", "opencode", "--print"}} {
		var out, stderr bytes.Buffer
		if code := runWithDeps(context.Background(), append([]string{"--config", path, "--state-dir", state}, args...), &out, &stderr, deps); code != 0 {
			t.Fatal(code, stderr.String())
		}
		if strings.Contains(out.String()+stderr.String(), candidate.Graph().PrivateRevision()) || strings.Contains(out.String()+stderr.String(), "C1_FAKE_SECRET") {
			t.Fatal("private revision leaked")
		}
		if args[0] == "integrate" {
			if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"next"`) || !strings.Contains(stderr.String(), "not activated") || !strings.Contains(stderr.String(), candidate.Graph().PublicRevision()) {
				t.Fatal("candidate provenance")
			}
		} else if !strings.Contains(out.String(), candidate.Graph().PublicRevision()) {
			t.Fatal("check public revision")
		}
	}
	ep, _ := loaded.Graph().Endpoint("build")
	if ep.ID != "build" || loaded.Graph().PublicRevision() == candidate.Graph().PublicRevision() {
		t.Fatal("candidate changed loaded graph")
	}
	after, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("offline commands changed router", err)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 1 {
		t.Fatal("offline commands wrote state", err)
	}
	if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !os.IsNotExist(err) {
		t.Fatal("offline commands opened database")
	}
}

func TestConfiguredPrintThreeProvidersWithRouter(t *testing.T) {
	path, state := writeDocumentFixture(t, configuredFixture(t))
	code, out, stderr := runCLI(t, "--config", path, "--state-dir", state, "integrate", "opencode", "--print")
	if code != 0 {
		t.Fatal(code, stderr)
	}
	var f openCodeFragment
	if json.Unmarshal([]byte(out), &f) != nil || len(f.Provider) != 1 {
		t.Fatal("fragment shape")
	}
	for id, limit := range map[string]openCodeLimit{"plan": {Context: 1000000, Output: 384000}, "code": {Context: 1000000, Output: 384000}, "review": {Context: 1000000, Output: 384000}} {
		p := f.Provider["sluice"]
		if p.Name != "Sluice" || p.Models[id].Name != id || p.NPM != "@ai-sdk/openai-compatible" || p.Options.BaseURL != "http://127.0.0.1:8787/v1" || p.Options.APIKey != "{file:"+filepath.Join(state, "data-token")+"}" || len(p.Models) != 3 || p.Models[id].Limit != limit {
			t.Fatal("endpoint fragment", p)
		}
	}
}

func TestOpenCodeRoutingFragmentExamplesAndRelativeToken(t *testing.T) {
	for _, path := range []string{"../../configs/example.toml", "../../configs/example-v2.toml"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := parseDeclarationFixture(raw)
		if err != nil {
			t.Fatal(path, err)
		}
		blob, err := openCodeRoutingFragmentJSON(cfg, "synthetic/state/data-token", "1")
		if err != nil {
			t.Fatal(err)
		}
		var f openCodeFragment
		if json.Unmarshal(blob, &f) != nil {
			t.Fatal("fragment invalid")
		}
		abs, _ := filepath.Abs("synthetic/state/data-token")
		for _, p := range f.Provider {
			if p.Options.APIKey != "{file:"+abs+"}" {
				t.Fatal("nonabsolute token reference")
			}
		}
		if bytes.Contains(blob, []byte("variants")) || bytes.Contains(blob, []byte("display_name")) {
			t.Fatal("obsolete metadata")
		}
	}
}
