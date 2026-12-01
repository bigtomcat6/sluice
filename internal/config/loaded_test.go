package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Schema-3 declaration surface: server + provider-free endpoints. Provider,
// model, credential-reference and upstream validation is owned by the frozen
// catalog and the compiler; see internal/configured and internal/credentials
// relocation tests. This file covers the tree, typed, body and capacity
// boundaries ParseLoaded keeps.
const hotConfig = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
path_prefix = "/deepseek"
model = "deepseek-v4.1-flash"
`

func injectBody(base, body string) string {
	return strings.Replace(base, `model = "deepseek-v4.1-flash"`, `model = "deepseek-v4.1-flash"`+"\n"+body, 1)
}

// Declared limits are fixed at 1,000,000/384,000 regardless of accounts. The
// legacy "minimum across declared upstreams" rule and the per-provider
// reasoning-field default are compiler contracts now:
// configured.TestHotSelectedRouteLimits and configured.TestHotGraphDeepIsolation.
func TestHotConfigLimits(t *testing.T) {
	doc, err := ParseSchema3([]byte(hotConfig))
	if err != nil {
		t.Fatal(err)
	}
	ep, ok := doc.Graph.Endpoint("deepseek")
	if !ok || ep.Limit != DeclarationLimit || ep.Limit.Context != 1000000 || ep.Limit.Output != 384000 {
		t.Fatal("fixed declaration limit", ep)
	}
	if len(doc.Graph.Providers()) != 0 || ep.Default != "" || len(ep.Upstreams) != 0 {
		t.Fatal("schema3 declaration must stay provider-free", ep)
	}
}

// These cases catch accepting old/unknown shapes, decoder coercion, invalid
// scalar types, or an unknown/removed model. Graph/provider/model/credential
// cases relocate to the compiler with the same field diagnostics.
func TestHotStrictSchemaAndGraph(t *testing.T) {
	cases := []struct{ name, old, replacement, path string }{
		{"schema1", "schema_version = 3", "schema_version = 1", "schema_version"},
		{"schema2 rejected", "schema_version = 3", "schema_version = 2", "schema_version"},
		{"schema string", "schema_version = 3", `schema_version = "3"`, "schema_version"},
		{"schema float", "schema_version = 3", "schema_version = 3.0", "schema_version"},
		{"missing schema", "schema_version = 3", "", "schema_version"},
		{"server scalar", `data_addr = "127.0.0.1:8787"`, "data_addr = 8787", "server.data_addr"},
		{"server host", `data_addr = "127.0.0.1:8787"`, `data_addr = "localhost:8787"`, "server.data_addr"},
		{"server same port", `control_addr = "127.0.0.1:8788"`, `control_addr = "127.0.0.1:8787"`, "server.control_addr"},
		{"missing model", `model = "deepseek-v4.1-flash"`, "", "endpoints.deepseek.model"},
		{"model unknown", `model = "deepseek-v4.1-flash"`, `model = "deepseek-flash"`, "endpoints.deepseek.model"},
		{"wire model", `model = "deepseek-v4.1-flash"`, `model = "deepseek/deepseek-v4.1-flash"`, "endpoints.deepseek.model"},
		{"endpoint enabled", `model = "deepseek-v4.1-flash"`, "model = \"deepseek-v4.1-flash\"\nenabled = true", "endpoints.deepseek.enabled"},
		{"decoded endpoint limit", `model = "deepseek-v4.1-flash"`, "model = \"deepseek-v4.1-flash\"\nlimit = {context=1,output=1}", "endpoints.deepseek.limit"},
		{"endpoint default", `model = "deepseek-v4.1-flash"`, "model = \"deepseek-v4.1-flash\"\ndefault = \"a\"", "endpoints.deepseek.default"},
		{"endpoint upstreams", `model = "deepseek-v4.1-flash"`, "model = \"deepseek-v4.1-flash\"\nupstreams = []", "endpoints.deepseek.upstreams"},
		{"endpoint credential", `model = "deepseek-v4.1-flash"`, "model = \"deepseek-v4.1-flash\"\napi_key = \"PRIVATE_SENTINEL\"", "endpoints.deepseek.api_key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(hotConfig, tc.old, tc.replacement, 1)
			if raw == hotConfig {
				t.Fatal("edit did not touch fixture")
			}
			assertLoadedFieldError(t, raw, tc.path)
		})
	}
	// A schema3 declaration requires a server table; the old fixture always had
	// one, so this is asserted directly rather than by an edit.
	if _, err := ParseSchema3([]byte("schema_version = 3\n[endpoints.main]\nmodel = \"deepseek-v4.1-flash\"\n")); err == nil {
		t.Fatal("missing server table accepted")
	}
	for _, key := range []string{"providers", "models", "offerings", "session", "routing", "targets", "prices", "unknown"} {
		t.Run("legacy root table "+key, func(t *testing.T) { assertLoadedFieldError(t, hotConfig+"\n["+key+"]\n", key) })
	}
	for _, tc := range []struct{ table, path string }{
		{"providers.custom", "providers"},
		{"models.custom", "models"},
		{"endpoints.deepseek.unknown", "endpoints.deepseek.unknown"},
		{"server.unknown", "server.unknown"},
	} {
		t.Run("empty unknown "+tc.table, func(t *testing.T) {
			assertLoadedFieldError(t, hotConfig+"\n["+tc.table+"]\n", tc.path)
		})
	}
}

func assertLoadedFieldError(t *testing.T, raw, path string) {
	t.Helper()
	_, err := ParseSchema3([]byte(raw))
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != CodeInvalidSchema || !strings.HasPrefix(ce.Detail, path+": ") {
		t.Fatalf("want safe field error at %s, got %v", path, err)
	}
	if strings.Contains(err.Error(), "PRIVATE_SENTINEL") || strings.Contains(err.Error(), "api_key =") || strings.ContainsAny(err.Error(), "\r\n\x00\x1f\x7f") {
		t.Fatal("unsafe configuration error", err)
	}
}

// Body keys remain unrestricted by diagnosis formatting; quoted paths must
// distinguish their fields and must never emit raw controls or Unicode.
func TestHotDiagnosticKeyPaths(t *testing.T) {
	for _, tc := range []struct{ name, raw, path string }{
		{"empty unknown table", hotConfig + "\n[\"\"]\n", `""`},
		{"dotted unknown table", hotConfig + "\n[\"odd.key\"]\n", `"odd.key"`},
		{"slash body key", injectBody(hotConfig, `body = { "x/slash" = nan }`), `endpoints.deepseek.body."x/slash"`},
		{"dotted body key", injectBody(hotConfig, `body = { "x.dot" = nan }`), `endpoints.deepseek.body."x.dot"`},
		{"nested body dot slash space", injectBody(hotConfig, `body = { "outer.key" = [{ "slash/key" = { "space key" = nan } }] }`), `endpoints.deepseek.body."outer.key"[0]."slash/key"."space key"`},
		{"quote backslash body", injectBody(hotConfig, `body = { "quote\"slash\\" = inf }`), `endpoints.deepseek.body."quote\"slash\\"`},
		{"unicode body", injectBody(hotConfig, `body = { "非ASCII" = nan }`), `endpoints.deepseek.body."\u975eASCII"`},
		{"control body", injectBody(hotConfig, `body = { "bad\n\r\u0000\u001f\u007f" = nan }`), `endpoints.deepseek.body."bad\n\r\x00\x1f\x7f"`},
		{"bare digit body", injectBody(hotConfig, `body = { 0_key- = nan }`), "endpoints.deepseek.body.0_key-"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertLoadedFieldError(t, tc.raw, tc.path) })
	}
}

// Dates and nonfinite numbers must be rejected at their nested endpoint-body
// field, not at a later json.Marshal boundary. Ordinary body keys remain
// unrestricted, and provider/model-level body behaviour relocates to the
// compiler (configured.TestHotHeadersAndProtectedBody).
func TestHotBodyJSONBoundary(t *testing.T) {
	for _, value := range []string{"nan", "+nan", "-nan", "inf", "+inf", "-inf", "2026-10-07", "12:13:14", "2026-10-07T12:13:14", "2026-10-07T12:13:14Z", "2026-10-07T12:13:14+01:00"} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/nested=%t", value, nested), func(t *testing.T) {
				body, suffix := "body = { free = "+value+" }", ".body.free"
				if nested {
					body, suffix = "body = { free = [{ deep = "+value+" }] }", ".body.free[0].deep"
				}
				assertLoadedFieldError(t, injectBody(hotConfig, body), "endpoints.deepseek"+suffix)
			})
		}
	}
	for _, key := range []string{"model", "messages", "stream"} {
		t.Run("protected/"+key, func(t *testing.T) {
			assertLoadedFieldError(t, injectBody(hotConfig, "body = { "+key+" = true }"), "endpoints.deepseek.body."+key)
		})
	}
	for _, value := range []string{"2", "0", "1.0", "\"1\""} {
		t.Run("n="+value, func(t *testing.T) {
			assertLoadedFieldError(t, injectBody(hotConfig, "body = { n = "+value+" }"), "endpoints.deepseek.body.n")
		})
	}
	raw := injectBody(hotConfig, `body = { n=1, free = {model="nested",messages=[],stream=true}, empty={}, array=[1,"s",true], date_text="2026-10-07" }`)
	doc, err := ParseSchema3([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := doc.Graph.Endpoint("deepseek")
	if string(ep.Body["n"]) != "1" || string(ep.Body["free"]) != `{"messages":[],"model":"nested","stream":true}` {
		t.Fatalf("free body or integer-one n lost: %#v", ep.Body)
	}
}

func TestHotSyntaxAndRawBudgetAreSafe(t *testing.T) {
	for _, raw := range []string{`schema_version = 3` + "\napi_key = \"synthetic-secret-sentinel", "#" + strings.Repeat("x", 1<<20)} {
		_, err := ParseSchema3([]byte(raw))
		var ce *Error
		if !errors.As(err, &ce) || strings.Contains(err.Error(), "synthetic-secret-sentinel") || strings.Contains(err.Error(), "api_key") {
			t.Fatalf("unsafe parser/capacity error: %v", err)
		}
	}
	padding := "#" + strings.Repeat("x", (1<<20)-len(hotConfig)-2) + "\n"
	if _, err := ParseSchema3([]byte(hotConfig + padding)); err != nil {
		t.Fatal("exact 1MiB input", err)
	}
}

// C1 restores optional auth paths for explicit migration, never implicit startup.
func TestSchema3StartupRequiresExplicitMigrationWithAuthPath(t *testing.T) {
	const sentinel = "OPENCODE_AUTH_FILE_SENTINEL"
	raw := strings.Replace(hotConfig, "schema_version = 3", "schema_version = 3\nopencode_auth_file = \""+sentinel+"\"", 1)
	_, err := ParseLoaded([]byte(raw))
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != CodeInvalidSchema || !strings.Contains(ce.Detail, "router migrate") {
		t.Fatalf("schema 3 started without explicit migration: %v", err)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("removed field value leaked")
	}
}
