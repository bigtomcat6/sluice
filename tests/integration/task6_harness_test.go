package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// integrationOpenCodeAuthPath mirrors the production OpenCode auth.json path
// resolution (XDG_DATA_HOME or ~/.local/share). It never reads a file and never
// touches a real user credential.
func integrationOpenCodeAuthPath() string {
	home := os.Getenv("XDG_DATA_HOME")
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(userHome, ".local", "share")
		}
	}
	if home == "" {
		return ""
	}
	path := filepath.Join(home, "opencode", "auth.json")
	if !credentials.ValidReferenceText(path, 4096) || credentials.CredentialPathReason(path, runtime.GOOS == "windows") != "" {
		return ""
	}
	return path
}

// This file holds the shared Task-6 integration test seams. Every harness
// composes exactly one immutable View from the frozen key-free product catalog
// plus a private, strict version-1 accounts document, and exactly one
// session.Runtime. No test constructs a second runtime graph and no test reads
// a real user credential: every account uses a sentinel environment name.

// envAccount is one ordered env-auth account entry. The ID becomes the runtime
// provider ID; the provider names the frozen catalog template.
type envAccount struct {
	ID       string
	Template string
	Env      string
}

// envAccountsDoc builds an ordered version-1 private accounts document from env
// accounts only. No api/opencode/file source is embedded here.
func envAccountsDoc(entries ...envAccount) credentials.AccountFile {
	doc := credentials.AccountFile{Version: 1, Accounts: make([]credentials.Account, 0, len(entries)), Retired: []string{}}
	for _, e := range entries {
		doc.Accounts = append(doc.Accounts, credentials.Account{
			ID:       e.ID,
			Provider: e.Template,
			Auth:     credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: e.Env},
		})
	}
	return doc
}

// protocolForFixture returns the explicit v6 protocol only for a current
// document. Versions 1-5 reject the field, so the legacy fixture must omit it.
func protocolForFixture(version int) protocol.ID {
	if version >= credentials.RouterVersionCurrent {
		return protocol.OpenAIChat
	}
	return ""
}

// writeAccountsFile writes the private accounts document at the fixed accounts
// path inside stateDir. It performs no key resolution and no network I/O.
func writeAccountsFile(t testing.TB, stateDir string, doc credentials.AccountFile) string {
	t.Helper()
	path := filepath.Join(stateDir, "router.json")
	router, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	router.Providers = router.Providers[:0]
	router.Retired.Providers = doc.Retired
	ids := []string{}
	for _, a := range doc.Accounts {
		preset := a.Provider
		wire, name := "", ""
		for _, tpl := range catalog.Builtins() {
			if tpl.ID == preset {
				wire, name = tpl.WireModel, tpl.Name
			}
		}
		router.Providers = append(router.Providers, credentials.RouterProvider{ID: a.ID, Name: name, Protocol: protocolForFixture(router.Version), Preset: &preset, Auth: credentials.RouterAuth{Type: a.Auth.Type, Key: a.Auth.Key, Env: a.Auth.Env, Ref: a.Auth.Ref}, Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: wire}}, OpenRouterQuantizations: a.OpenRouterQuantizations})
		ids = append(ids, a.ID)
	}
	if router.Version >= credentials.RouterVersionCurrent {
		// Simulate an external account edit: rewrite provider declarations
		// without repairing existing route references. Load tolerates a dangling
		// provider; a save would still reject it. The initial v6 fixture has no
		// route, so seed it with the declared accounts in order, matching the
		// legacy provider list and preserving each route's single dispatch.
		for i := range router.Links {
			if len(router.Links[i].Route) != 0 {
				continue
			}
			for _, id := range ids {
				router.Links[i].Route = append(router.Links[i].Route, routepolicy.Card{Provider: id})
			}
		}
		raw, err := json.Marshal(router)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for i := range router.Links {
		router.Links[i].Providers = ids
	}
	if _, err := credentials.WriteRouter(path, router); err != nil {
		t.Fatal(err)
	}
	return path
}

// Translate historical scenario declarations into real schema-4 startup files.
// The old TOML is test input only; Core and managed credentials read router.json.
func writeScenarioConfig(t testing.TB, path, state string, raw []byte, accounts credentials.AccountFile) config.Loaded {
	t.Helper()
	cfg, err := config.ParseSchema3(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc := credentials.EmptyRouter()
	// These scenarios reproduce the version-1 fixture they have always used.
	// Startup conversion derives each link route from the durable seeded
	// selection; inheriting EmptyRouter's current version would instead make
	// the harness fabricate history and change the selected provider.
	doc.Version = 1
	doc.Models = append(doc.Models, credentials.RouterModel{ID: catalog.PublicModel, ContextLimit: 1_000_000, OutputLimit: 384_000})
	for _, ep := range cfg.Graph.Endpoints() {
		doc.Links = append(doc.Links, credentials.RouterLink{ID: ep.ID, Models: []string{ep.Model}, Model: ep.Model, Providers: []string{}, Body: ep.Body})
	}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	writeAccountsFile(t, state, accounts)
	server := fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", cfg.Server.DataAddr, cfg.Server.ControlAddr)
	if err := os.WriteFile(path, []byte(server), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.SchemaVersion = 4
	return cfg
}

// scenarioLegacyRouter loads the shared scenario document as the exact legacy
// version a test owns. Tests that exercise v1-v4 startup conversion must state
// their original input version explicitly rather than passing a current
// document off as history.
func scenarioLegacyRouter(t testing.TB, stateDir string, version int) credentials.RouterDocument {
	t.Helper()
	if version >= credentials.RouterVersionCurrent {
		t.Fatalf("scenarioLegacyRouter version %d is not legacy", version)
	}
	doc, err := credentials.ReadRouter(filepath.Join(stateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = version
	ids := make([]string, 0, len(doc.Providers))
	for i := range doc.Providers {
		doc.Providers[i].Protocol = ""
		ids = append(ids, doc.Providers[i].ID)
	}
	for i := range doc.Links {
		doc.Links[i].Route = nil
		doc.Links[i].Attempts = 0
		doc.Links[i].Providers = append([]string{}, ids...)
	}
	return doc
}

// accountsFileName mirrors the production fixed name without importing the
// unexported app constant.
func readScenarioAccounts(state string) (credentials.AccountFile, error) {
	router, err := credentials.ReadRouter(filepath.Join(state, "router.json"))
	if err != nil {
		return credentials.AccountFile{}, err
	}
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: router.Retired.Providers}
	for _, p := range router.Providers {
		doc.Accounts = append(doc.Accounts, credentials.Account{ID: p.ID, Provider: *p.Preset, Auth: credentials.AccountAuth{Type: p.Auth.Type, Key: p.Auth.Key, Env: p.Auth.Env, Ref: p.Auth.Ref}, OpenRouterQuantizations: p.OpenRouterQuantizations})
	}
	return doc, nil
}

// templateProviders translates the frozen catalog into key-free template
// ProviderSpecs indexed by template ID, mirroring internal/app composition. It
// creates no credential and no account instance.
func templateProviders(templates []catalog.Template) []configured.ProviderSpec {
	out := make([]configured.ProviderSpec, 0, len(templates))
	for _, tpl := range templates {
		out = append(out, configured.ProviderSpec{
			ID:             tpl.ID,
			TemplateID:     tpl.ID,
			Name:           tpl.Name,
			API:            "openai-compatible",
			BaseURL:        tpl.BaseURL,
			ReasoningField: tpl.ReasoningField,
			Headers:        tpl.Headers,
			Body:           tpl.Body,
			Models: map[string]configured.ModelSpec{
				catalog.PublicModel: {Limit: tpl.Limit, WireModel: tpl.WireModel},
			},
		})
	}
	return out
}

// accountMetadataList projects the ordered accounts document into key-free
// runtime metadata. Env accounts carry only the sentinel environment name; api
// accounts carry the private accounts path reference. No key is resolved.
func accountMetadataList(doc credentials.AccountFile, accountsPath string) []configured.AccountMetadata {
	out := make([]configured.AccountMetadata, 0, len(doc.Accounts))
	for _, a := range doc.Accounts {
		meta := configured.AccountMetadata{ID: a.ID, Provider: a.Provider, AuthType: a.Auth.Type}
		switch a.Auth.Type {
		case credentials.AuthTypeEnv:
			meta.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: a.Auth.Env}
		case credentials.AuthTypeAPI:
			meta.Credential = credentials.Ref{Kind: credentials.KindManagedLocal, Path: accountsPath, ProviderID: a.ID}
		case credentials.AuthTypeOpenCode:
			meta.OpenCodeRef = a.Auth.Ref
			meta.Credential = credentials.Ref{Kind: credentials.KindOpenCode, Path: integrationOpenCodeAuthPath(), ProviderID: a.Auth.Ref}
		}
		out = append(out, meta)
	}
	return out
}

// integrationView builds the single immutable View for a declaration config from
// the given catalog templates and ordered accounts document. It is the direct
// (non-Core) equivalent of the production app composition used by harnesses that
// construct the dispatcher themselves.
func integrationView(t testing.TB, cfg config.Loaded, templates []catalog.Template, doc credentials.AccountFile, accountsPath string) *session.Runtime {
	t.Helper()
	return integrationViewEndpoints(t, cfg, templates, doc, accountsPath, cfg.Graph.Endpoints())
}

// integrationViewEndpoints is integrationView with an explicit endpoint
// declaration list (used to exercise the schema-3 top-level endpoint body
// overlay where a removed provider body used to live).
func integrationViewEndpoints(t testing.TB, cfg config.Loaded, templates []catalog.Template, doc credentials.AccountFile, accountsPath string, endpoints []configured.EndpointSpec) *session.Runtime {
	t.Helper()
	view, err := configured.CompileView(configured.GraphInput{
		DataAddr:     cfg.Server.DataAddr,
		ControlAddr:  cfg.Server.ControlAddr,
		DefaultLimit: config.DeclarationLimit,
		Providers:    templateProviders(templates),
		Endpoints:    endpoints,
	}, accountMetadataList(doc, accountsPath), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	return session.NewRuntime(view)
}

// seedEndpointSelection persists one endpoint selection row before Core startup.
// Schema 3 removed the endpoint `default` declaration field, so this preserves
// the old per-endpoint default semantics with a real durable selection (never a
// fake binding or request row).
func seedEndpointSelection(t testing.TB, dbPath, endpointID, providerID string) {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{
		EndpointID:   endpointID,
		ProviderID:   providerID,
		Generation:   1,
		SelectedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
}
