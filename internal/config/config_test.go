package config

import (
	"errors"
	"os"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func readFixture(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	var ce *Error
	if err == nil || !errors.As(err, &ce) {
		t.Fatalf("expected a config error, got %v", err)
	}
	return ce.Code
}

func TestUnknownConfigKeyRejected(t *testing.T) {
	if _, err := ParseSchema3([]byte("schema_version = 3\nunknown_feature = true\n")); err == nil {
		t.Fatal("unknown configuration keys must fail")
	}
}

// The declaration file is closed at tree and typed level. Provider/model
// credential contracts no longer live here: they are validated by the frozen
// catalog and the credentials reference parser (see internal/credentials and
// internal/configured relocation tests).
func TestValidationErrorCategories(t *testing.T) {
	valid := readFixture(t, "testdata/config-valid.toml")
	for _, tc := range []struct{ name, path, old, replacement string }{
		{"unknown key", "unknown_feature", "schema_version = 3", "schema_version = 3\nunknown_feature = true"},
		{"unknown resource section", "limits", "schema_version = 3", "schema_version = 3\n[limits]\nmax_concurrent_requests = 999"},
		{"old price section", "prices", "schema_version = 3", "schema_version = 3\n[prices.other]"},
		{"non-loopback address", "server.data_addr", `data_addr = "127.0.0.1:8787"`, `data_addr = "0.0.0.0:8787"`},
		{"duplicate port", "server.control_addr", `control_addr = "127.0.0.1:8788"`, `control_addr = "127.0.0.1:8787"`},
		{"privileged port", "server.data_addr", `data_addr = "127.0.0.1:8787"`, `data_addr = "127.0.0.1:80"`},
		{"endpoint unknown field", "endpoints.deepseek.enabled", `model = "deepseek-v4.1-flash"`, `model = "deepseek-v4.1-flash"` + "\nenabled = true"},
		{"endpoint unknown model", "endpoints.deepseek.model", `model = "deepseek-v4.1-flash"`, `model = "deepseek-flash"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(valid, tc.old, tc.replacement, 1)
			if raw == valid {
				t.Fatal("edit did not touch fixture")
			}
			_, err := ParseSchema3([]byte(raw))
			if codeOf(t, err) != CodeInvalidSchema || !strings.Contains(err.Error(), tc.path) {
				t.Fatal("field error differs", err)
			}
		})
	}
}

// The old schema-2 "unsupported api" rejection is a provider contract now owned
// by configured.CompileGraph; see TestRelocatedConfigGraphValidation.
func TestParseValidFixture(t *testing.T) {
	cfg := mustParse(t, readFixture(t, "testdata/config-valid.toml"))
	if cfg.SchemaVersion != 3 || cfg.Server.DataAddr != "127.0.0.1:8787" || cfg.Server.ControlAddr != "127.0.0.1:8788" || cfg.Graph == nil {
		t.Fatal("loaded config differs")
	}
	if len(cfg.Graph.Providers()) != 0 {
		t.Fatal("schema3 declarations must not carry providers")
	}
	ep, ok := cfg.Graph.Endpoint("deepseek")
	if !ok || ep.Model != "deepseek-v4.1-flash" || cfg.LegacyPathPrefixes["deepseek"] != "/deepseek" || ep.Default != "" || len(ep.Upstreams) != 0 || ep.Limit != DeclarationLimit {
		t.Fatal("endpoint or fixed declaration limit differs", ep)
	}
	if string(ep.Body["temperature"]) != "0.2" || string(ep.Body["top_p"]) != "0.9" {
		t.Fatal("endpoint body lost", ep.Body)
	}
	code, ok := cfg.Graph.Endpoint("code")
	if !ok || code.Model != "deepseek-v4.1-flash" || cfg.LegacyPathPrefixes["code"] != "/code" || code.Limit != DeclarationLimit {
		t.Fatal("second endpoint differs", code)
	}
}

func TestParseExampleConfig(t *testing.T) {
	for _, path := range []string{"../../configs/example.toml", "../../configs/example-v2.toml"} {
		if _, err := ParseSchema3([]byte(readFixture(t, path))); err != nil {
			t.Fatalf("example config must parse: %v", err)
		}
	}
}

func mustParse(t *testing.T, raw string) Loaded {
	t.Helper()
	cfg, err := ParseSchema3([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cfg
}

func TestRevisionIgnoresTOMLKeyOrder(t *testing.T) {
	valid := readFixture(t, "testdata/config-valid.toml")
	reordered := strings.Replace(valid, "body = { temperature = 0.2, top_p = 0.9 }", "body = { top_p = 0.9, temperature = 0.2 }", 1)
	if reordered == valid {
		t.Fatal("test setup failed to reorder body keys")
	}
	reordered = strings.Replace(reordered, "data_addr = \"127.0.0.1:8787\"\ncontrol_addr = \"127.0.0.1:8788\"", "control_addr = \"127.0.0.1:8788\"\ndata_addr = \"127.0.0.1:8787\"", 1)
	a, b := mustParse(t, valid), mustParse(t, reordered)
	if a.Graph.PublicRevision() != b.Graph.PublicRevision() || a.Graph.PrivateRevision() != b.Graph.PrivateRevision() {
		t.Fatal("reordering keys changed revision")
	}
}

func TestFixedResourceLimits(t *testing.T) {
	if MaxConcurrentRequests != 32 || credentials.DefaultMaxConcurrentRequests != 32 || MaxRequestBodyBytes != 512<<20 || MaxRequestHeaderBytes != 32<<10 || MaxJSONDepth != 64 || MaxSSEEventBytes != 1<<20 || MaxNonStreamResponseBytes != 32<<20 {
		t.Fatal("fixed resource limits changed")
	}
}
