package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
)

// This file holds the shared Task-6 app test seams. Every harness builds exactly
// one immutable View from key-free injected catalog templates plus a private,
// strict accounts document, and exactly one session.Runtime that the router,
// dispatcher, snapshot producer and data edge reuse. No test constructs a
// second runtime graph or smuggles providers through config.Loaded.

// hotCatalog is the synthetic key-free catalog shared by the migrated app tests.
// It mirrors the old hot fixtures: provider "a" advertises wire model "model-a"
// and provider "b" advertises "model-b", each with its own base URL, reasoning
// field and header overlay. Template IDs are test-only; the product catalog is
// never changed.
func hotCatalog() []catalog.Template {
	return []catalog.Template{
		{
			ID: "prof-a", Name: "Alpha",
			BaseURL:        "https://a.example.invalid/v1",
			WireModel:      "model-a",
			ReasoningField: "reasoning",
			Headers:        map[string]string{"X-Session": "{session}"},
			Limit:          config.DeclarationLimit,
		},
		{
			ID: "prof-b", Name: "Beta",
			BaseURL:        "https://b.example.invalid/v1",
			WireModel:      "model-b",
			ReasoningField: "reasoning",
			Limit:          config.DeclarationLimit,
		},
	}
}

// hotAccounts is the ordered accounts document matching hotCatalog. Account IDs
// become the runtime provider IDs ("a" and "b").
func hotAccounts() credentials.AccountFile {
	return credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "prof-a", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_TEST_A"}},
		{ID: "b", Provider: "prof-b", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_TEST_B"}},
	}, Retired: []string{}}
}

// Historical declaration literals are fixture inputs, never startup files.
func parseDeclarationFixture(raw []byte) (config.Loaded, error) {
	cfg, err := config.ParseSchema3(raw)
	cfg.SchemaVersion = 4
	return cfg, err
}

// schema3Config adapts historical provider-free declarations into a schema-4
// test fixture; production startup accepts server-only schema 4 plus router.json.
func schema3Config(t *testing.T, dataAddr, controlAddr string, endpoints ...configured.EndpointSpec) config.Loaded {
	t.Helper()
	g, err := configured.CompileGraph(configured.GraphInput{
		DataAddr:     dataAddr,
		ControlAddr:  controlAddr,
		DefaultLimit: config.DeclarationLimit,
		Endpoints:    endpoints,
	})
	if err != nil {
		t.Fatal(err)
	}
	return config.Loaded{SchemaVersion: 4, Server: config.Server{DataAddr: dataAddr, ControlAddr: controlAddr}, Graph: g}
}

// oneEndpoint returns the common single-endpoint declaration used by the hot
// fixtures ("deepseek" with the sole public model).
func oneEndpoint(id string) configured.EndpointSpec {
	return configured.EndpointSpec{ID: id, Model: catalog.PublicModel}
}

// testViewFromProviders builds the single Runtime from explicit key-free
// template ProviderSpecs plus account metadata for tests that need a bespoke
// one-provider-per-endpoint shape. It still goes through the product
// configured.CompileView, so it creates one immutable view and no second graph.
func testViewFromProviders(t *testing.T, cfg config.Loaded, templates []configured.ProviderSpec, accounts []configured.AccountMetadata) *session.Runtime {
	t.Helper()
	view, err := configured.CompileView(configured.GraphInput{
		DataAddr:     cfg.Server.DataAddr,
		ControlAddr:  cfg.Server.ControlAddr,
		DefaultLimit: config.DeclarationLimit,
		Providers:    templates,
		Endpoints:    cfg.Graph.Endpoints(),
	}, accounts, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	return session.NewRuntime(view)
}

// testRuntimeFor builds the single View for a config from injected templates and
// a private strict accounts document and returns the one Runtime plus the
// accounts path. The accounts file is written inside the provided root.
func testRuntimeFor(t *testing.T, root string, cfg config.Loaded, templates []catalog.Template, doc credentials.AccountFile) (*session.Runtime, string) {
	t.Helper()
	writeTestRouter(t, root, cfg, templates, doc)
	// Generic dispatcher tests inject provider-specific limits/bodies independently
	// of schema-4's model library; credentials still reread the sole router store.
	view, err := buildView(cfg, templates, doc, filepath.Join(root, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	return session.NewRuntime(view), filepath.Join(root, "router.json")
}

func writeTestRouter(t *testing.T, state string, cfg config.Loaded, templates []catalog.Template, accounts credentials.AccountFile) {
	t.Helper()
	doc := credentials.EmptyRouter()
	// This fixture writes the pre-v5 legacy shape with link provider lists and
	// no route attempts. Keep that version explicit instead of letting
	// EmptyRouter make the old format look current.
	doc.Version = 1
	doc.Retired.Providers = accounts.Retired
	doc.Models = append(doc.Models, credentials.RouterModel{ID: catalog.PublicModel, ContextLimit: config.DeclarationLimit.Context, OutputLimit: config.DeclarationLimit.Output})
	ids := []string{}
	for _, a := range accounts.Accounts {
		for _, tpl := range templates {
			if tpl.ID != a.Provider {
				continue
			}
			preset := tpl.ID
			doc.Providers = append(doc.Providers, credentials.RouterProvider{ID: a.ID, Name: tpl.Name, Preset: &preset, Auth: credentials.RouterAuth{Type: a.Auth.Type, Key: a.Auth.Key, Env: a.Auth.Env, Ref: a.Auth.Ref}, Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: tpl.WireModel}}, OpenRouterQuantizations: a.OpenRouterQuantizations})
			ids = append(ids, a.ID)
		}
	}
	for _, ep := range cfg.Graph.Endpoints() {
		doc.Links = append(doc.Links, credentials.RouterLink{ID: ep.ID, Model: ep.Model, Models: []string{ep.Model}, Providers: ids, Body: ep.Body})
	}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
}

// hotRuntime builds the shared Runtime for the hot declaration config.
func hotRuntime(t *testing.T) (*session.Runtime, string) {
	t.Helper()
	return testRuntimeFor(t, t.TempDir(), hotConfig(t), hotCatalog(), hotAccounts())
}

// hotCLIAccounts is the same synthetic key-free accounts with the HOT_CLI_*
// environment names the CLI/doctor fixtures set. Provider IDs "a"/"b" remain.
func hotCLIAccounts() credentials.AccountFile {
	return credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "prof-a", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_A"}},
		{ID: "b", Provider: "prof-b", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_B"}},
	}, Retired: []string{}}
}

// productAccountsDoc is the ordered accounts document for fixtures that run
// against the frozen product catalog (two real templates with the public model).
func productAccountsDoc() credentials.AccountFile {
	return credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "deepseek", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_A"}},
		{ID: "b", Provider: "commandcode", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_B"}},
	}, Retired: []string{}}
}

// seedAccounts creates the private state directory (if needed) and writes the
// ordered accounts document at the fixed private accounts path. It performs no
// key resolution and no network I/O.
func seedAccounts(t *testing.T, stateDir string, doc credentials.AccountFile) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSchema3([]byte(hotCLIConfig))
	if err != nil {
		t.Fatal(err)
	}
	// Keep the historical fixture's link list when replacing only credentials.
	if existing, err := credentials.ReadRouter(filepath.Join(stateDir, "router.json")); err == nil {
		endpoints := []configured.EndpointSpec{}
		for _, l := range existing.Links {
			endpoints = append(endpoints, configured.EndpointSpec{ID: l.ID, Model: l.Model, Body: l.Body})
		}
		cfg = schema3Config(t, cfg.Server.DataAddr, cfg.Server.ControlAddr, endpoints...)
	}
	templates := append(catalog.Builtins(), hotCatalog()...)
	writeTestRouter(t, stateDir, cfg, templates, doc)
}
