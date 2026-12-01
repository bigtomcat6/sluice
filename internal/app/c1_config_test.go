package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/config"
	"sluice/internal/credentials"
)

const c1Server = "schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:18787\"\ncontrol_addr = \"127.0.0.1:18788\"\n"
const c1Document = `{"version":5,"models":[{"id":"large","context_limit":1000,"output_limit":200},{"id":"small","context_limit":500,"output_limit":100}],"providers":[{"id":"fake","name":"Fake","preset":null,"base_url":"http://127.0.0.1:12345/v1","auth":{"type":"api","key":"C1_FAKE_SECRET"},"models":[{"model":"large","upstream":"vendor/large"},{"model":"small"}]}],"links":[{"id":"build","models":["large","small"],"model":"large","route":[{"provider":"fake"}],"attempts":2}],"retired":{"providers":[]}}`

func c1Files(t *testing.T, document string) (string, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	isolateTestHome(t, home)
	path := filepath.Join(home, "config.toml")
	state := filepath.Join(home, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(c1Server), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "router.json"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	return path, state
}

func c1CLI(path, state string, args ...string) (int, string, string) {
	var out, stderr bytes.Buffer
	code := Run(context.Background(), append([]string{"--config", path, "--state-dir", state}, args...), &out, &stderr)
	return code, out.String(), stderr.String()
}

func TestC1Schema4ConfigurationAndDeclaredLimits(t *testing.T) {
	path, state := c1Files(t, c1Document)
	if code, _, stderr := c1CLI(path, state, "config", "check"); code != 0 {
		t.Fatalf("check=%d: %s", code, stderr)
	}
	for _, current := range []string{"large", "small"} {
		doc := strings.Replace(c1Document, `"model":"large","route"`, `"model":"`+current+`","route"`, 1)
		if err := os.WriteFile(filepath.Join(state, "router.json"), []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.ParseLoaded([]byte(c1Server))
		if err != nil {
			t.Fatal(err)
		}
		view, err := (cliEnv{deps: productionCLIDeps()}).doctorView(cfg, state)
		if err != nil {
			t.Fatal(err)
		}
		ep, ok := view.Graph().Endpoint("build")
		if !ok || ep.Limit.Context != 500 || ep.Limit.Output != 100 || ep.Model != current {
			t.Fatalf("declared limits/current: %+v", ep)
		}
		route, err := view.Graph().Route("build", "fake")
		if err != nil || route.BaseURL != "http://127.0.0.1:12345/v1" {
			t.Fatalf("route=%+v %v", route, err)
		}
		want := current
		if current == "large" {
			want = "vendor/large"
		}
		if route.UpstreamModel != want {
			t.Fatalf("upstream=%q", route.UpstreamModel)
		}
		key, err := credentials.Resolve(context.Background(), route.Credential)
		if err != nil || key != "C1_FAKE_SECRET" {
			t.Fatalf("credential resolution failed: %v", err)
		}
	}
}

func TestC1RejectsInvalidRouterDocuments(t *testing.T) {
	cases := map[string]func(map[string]any){
		"model id":           func(d map[string]any) { d["models"].([]any)[0].(map[string]any)["id"] = "Bad" },
		"duplicate model":    func(d map[string]any) { d["models"] = append(d["models"].([]any), d["models"].([]any)[0]) },
		"limit zero":         func(d map[string]any) { d["models"].([]any)[0].(map[string]any)["context_limit"] = 0 },
		"limit fraction":     func(d map[string]any) { d["models"].([]any)[0].(map[string]any)["output_limit"] = 1.5 },
		"output too large":   func(d map[string]any) { d["models"].([]any)[0].(map[string]any)["output_limit"] = 1001 },
		"provider id":        func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["id"] = "Bad" },
		"duplicate provider": func(d map[string]any) { d["providers"] = append(d["providers"].([]any), d["providers"].([]any)[0]) },
		"unknown provider model": func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["models"] = []any{map[string]any{"model": "missing"}}
		},
		"duplicate provider model": func(d map[string]any) {
			p := d["providers"].([]any)[0].(map[string]any)
			p["models"] = append(p["models"].([]any), p["models"].([]any)[0])
		},
		"preset base url": func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["preset"] = "deepseek" },
		"unknown preset": func(d map[string]any) {
			p := d["providers"].([]any)[0].(map[string]any)
			p["preset"] = "missing"
			delete(p, "base_url")
		},
		"remote http": func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["base_url"] = "http://example.com/v1"
		},
		"ipv6 http": func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["base_url"] = "http://[::1]:1234/v1"
		},
		"ttl negative":             func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["cache_ttl_seconds"] = -1 },
		"ttl too large":            func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["cache_ttl_seconds"] = 86401 },
		"ttl fraction":             func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["cache_ttl_seconds"] = 0.5 },
		"ttl string":               func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["cache_ttl_seconds"] = "300" },
		"ttl null":                 func(d map[string]any) { d["providers"].([]any)[0].(map[string]any)["cache_ttl_seconds"] = nil },
		"link name":                func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["id"] = "bad.name" },
		"invalid link":             func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["id"] = "Api" },
		"duplicate link":           func(d map[string]any) { d["links"] = append(d["links"].([]any), d["links"].([]any)[0]) },
		"empty models":             func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["models"] = []any{} },
		"duplicate link models":    func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["models"] = []any{"large", "large"} },
		"unknown link model":       func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["models"] = []any{"large", "missing"} },
		"current outside models":   func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["model"] = "missing" },
		"unknown link provider":    func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["providers"] = []any{"missing"} },
		"duplicate link providers": func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["providers"] = []any{"fake", "fake"} },
		"retired reuse":            func(d map[string]any) { d["retired"] = map[string]any{"providers": []any{"fake"}} },
		"unknown field":            func(d map[string]any) { d["C1_FAKE_SECRET"] = "secret" },
		"invalid auth": func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["auth"] = map[string]any{"type": "keep"}
		},
		"managed body": func(d map[string]any) {
			d["links"].([]any)[0].(map[string]any)["body"] = map[string]any{"model": "secret"}
		},
		"multiple choices": func(d map[string]any) { d["links"].([]any)[0].(map[string]any)["body"] = map[string]any{"n": 2} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var doc map[string]any
			_ = json.Unmarshal([]byte(c1Document), &doc)
			mutate(doc)
			raw, _ := json.Marshal(doc)
			path, state := c1Files(t, string(raw))
			code, out, stderr := c1CLI(path, state, "config", "check")
			if code != ExitInput {
				t.Fatalf("invalid config accepted: %d %s %s", code, out, stderr)
			}
			if strings.Contains(out+stderr, "C1_FAKE_SECRET") {
				t.Fatal("secret echoed")
			}
		})
	}
}

func TestC1EmptyInitAndObsoleteCommands(t *testing.T) {
	path, state := c1Files(t, c1Document)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, "router.json")); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLIWithPrivacyContainer(t, filepath.Dir(path), "--config", path, "--state-dir", state, "init"); code != 0 {
		t.Fatalf("init=%d %s", code, stderr)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "schema_version = 4") {
		t.Fatal("init did not write schema 4")
	}
	if code, _, stderr := c1CLI(path, state, "config", "check"); code != 0 {
		t.Fatalf("empty check=%d %s", code, stderr)
	}
	if code, out, stderr := c1CLI(path, state, "doctor", "--json"); code != 0 || !strings.Contains(out, `"targets": []`) {
		t.Fatalf("empty doctor=%d %s %s", code, out, stderr)
	}
	if code, _, _ := c1CLI(path, state, "endpoint", "list"); code != ExitInput {
		t.Fatal("obsolete endpoint list accepted")
	}
	if code, out, stderr := c1CLI(path, state, "provider", "list", "--json"); code != 0 || !strings.Contains(out, "deepseek") {
		t.Fatalf("presets=%d %s %s", code, out, stderr)
	}
}
