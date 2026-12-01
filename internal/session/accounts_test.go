package session

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/store"
)

// In-memory structural fixture for decision/publication tests. There is no
// accounts.json writer or account-mutation API in the running C1 Core.
type mutOptions struct{ now func() time.Time }
type mutHarness struct {
	router  *Router
	runtime *Runtime
	st      *store.Store
	db      *sql.DB
	path    string
}

func mutAPI(key string) credentials.AccountAuth {
	return credentials.AccountAuth{Type: credentials.AuthTypeAPI, Key: key}
}
func mutCompile(path string) func([]credentials.Account, string) (*configured.View, error) {
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", DefaultLimit: configured.Limit{Context: 1000000, Output: 384000}, Endpoints: []configured.EndpointSpec{{ID: "e1", Model: catalog.PublicModel}, {ID: "e2", Model: catalog.PublicModel}}}
	for _, tpl := range catalog.Builtins() {
		in.Providers = append(in.Providers, configured.ProviderSpec{ID: tpl.ID, TemplateID: tpl.ID, Name: tpl.Name, API: "openai-compatible", BaseURL: tpl.BaseURL, ReasoningField: tpl.ReasoningField, Headers: tpl.Headers, Body: tpl.Body, Models: map[string]configured.ModelSpec{catalog.PublicModel: {Limit: tpl.Limit, WireModel: tpl.WireModel}}})
	}
	return func(accounts []credentials.Account, revision string) (*configured.View, error) {
		metas := []configured.AccountMetadata{}
		for _, a := range accounts {
			metas = append(metas, configured.AccountMetadata{ID: a.ID, Provider: a.Provider, AuthType: a.Auth.Type, Credential: credentials.Ref{Kind: credentials.KindManagedLocal, Path: path, ProviderID: a.ID}, OpenRouterQuantizations: a.OpenRouterQuantizations})
		}
		return configured.CompileView(in, metas, revision)
	}
}
func newMutHarness(t *testing.T, doc credentials.AccountFile, opts mutOptions) *mutHarness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.json")
	view, err := mutCompile(path)(doc.Accounts, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(view)
	st, db := hotStore(t)
	if opts.now == nil {
		opts.now = func() time.Time { return hotTime }
	}
	r, err := NewRouter(RouterDeps{Runtime: runtime, Store: st, Now: opts.now, ResolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return &mutHarness{router: r, runtime: runtime, st: st, db: db, path: path}
}
