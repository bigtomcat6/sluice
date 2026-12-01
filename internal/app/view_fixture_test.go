package app

import (
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// Generic graph fixtures retain independent per-provider limits and injected
// headers/bodies. Production startup compiles only router.json via routerView.
func buildView(cfg config.Loaded, templates []catalog.Template, doc credentials.AccountFile, path string) (*configured.View, error) {
	revision, err := randomViewRevision()
	if err != nil {
		return nil, err
	}
	in := configured.GraphInput{DataAddr: cfg.Server.DataAddr, ControlAddr: cfg.Server.ControlAddr, DefaultLimit: config.DeclarationLimit, Endpoints: cfg.Graph.Endpoints()}
	for _, tpl := range templates {
		in.Providers = append(in.Providers, configured.ProviderSpec{CacheTTLSeconds: 300, ID: tpl.ID, TemplateID: tpl.ID, Name: tpl.Name, API: "openai-compatible", BaseURL: tpl.BaseURL, ReasoningField: tpl.ReasoningField, Headers: tpl.Headers, Body: tpl.Body, Models: map[string]configured.ModelSpec{catalog.PublicModel: {Limit: tpl.Limit, WireModel: tpl.WireModel}}})
	}
	return configured.CompileView(in, accountMetadata(doc.Accounts, path, opencodeAuthPath()), revision)
}
