package configured

import (
	"errors"
	"slices"

	"sluice/internal/credentials"
)

// AccountMetadata is the key-free account projection the runtime view is built
// from. It carries only validated references and canonical precision values;
// it never carries a resolved credential.
type AccountMetadata struct {
	ID, Provider, AuthType, OpenCodeRef string
	Credential                          credentials.Ref
	OpenRouterQuantizations             []string
}

// View is the single immutable runtime authority: one compiled graph, the
// ordered account metadata it was built from, and a random revision identity.
// It is published once at startup; callers only ever receive deep copies.
type View struct {
	graph    *Graph
	accounts []AccountMetadata
	revision string
}

func (v *View) Graph() *Graph { return v.graph }

// Accounts returns a deep copy of the ordered account metadata.
func (v *View) Accounts() []AccountMetadata {
	if v.accounts == nil {
		return nil
	}
	out := make([]AccountMetadata, len(v.accounts))
	for i, a := range v.accounts {
		a.OpenRouterQuantizations = slices.Clone(a.OpenRouterQuantizations)
		out[i] = a
	}
	return out
}

func (v *View) Revision() string { return v.revision }

// NewView publishes an already compiled, key-free graph without synthesizing
// upstream membership from the legacy account catalog.
func NewView(graph *Graph, accounts []AccountMetadata, revision string) (*View, error) {
	if graph == nil || !hash64(revision) {
		return nil, errors.New("configured: invalid view")
	}
	v := &View{graph: graph, revision: revision, accounts: accounts}
	v.accounts = v.Accounts()
	return v, nil
}

// CompileView instantiates one account-backed ProviderSpec per ordered account
// metadata entry from the key-free template providers in in.Providers (indexed
// by template ID), builds every endpoint's upstream list and default in account
// order, and compiles the final graph. Endpoints with no accounts have no
// upstreams and no default; no fake account or current selection is invented.
func CompileView(in GraphInput, accounts []AccountMetadata, revision string) (*View, error) {
	if !hash64(revision) {
		return nil, errors.New("configured: view revision must be 64 lowercase hex characters")
	}
	templates := make(map[string]ProviderSpec, len(in.Providers))
	for _, p := range in.Providers {
		if _, exists := templates[p.ID]; exists || !credentials.ValidAccountID(p.ID) {
			return nil, errors.New("configured: invalid or duplicate template ID")
		}
		templates[p.ID] = p
	}
	final := GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, MaxConcurrentRequests: in.MaxConcurrentRequests, DefaultLimit: Limit{Context: 1000000, Output: 384000}, ImageEvidence: in.ImageEvidence}
	seen := make(map[string]bool, len(accounts))
	for _, a := range accounts {
		validAuth := false
		switch a.AuthType {
		case credentials.AuthTypeEnv:
			validAuth = a.Credential.Kind == credentials.KindEnv && a.OpenCodeRef == ""
		case credentials.AuthTypeAPI:
			validAuth = a.Credential.Kind == credentials.KindManagedLocal && a.Credential.ProviderID == a.ID && a.OpenCodeRef == ""
		case credentials.AuthTypeOpenCode:
			validAuth = a.Credential.Kind == credentials.KindOpenCode && a.OpenCodeRef == a.Credential.ProviderID && a.OpenCodeRef != ""
		}
		if seen[a.ID] || !credentials.ValidAccountID(a.ID) || !validAuth || !validCredentialRef(a.Credential) || a.Provider != "openrouter" && a.OpenRouterQuantizations != nil {
			return nil, errors.New("configured: invalid account metadata")
		}
		seen[a.ID] = true
		tpl, ok := templates[a.Provider]
		if !ok {
			return nil, errors.New("configured: account references an unknown template")
		}
		p := ProviderSpec{
			ID:                      a.ID,
			TemplateID:              a.Provider,
			CacheTTLSeconds:         tpl.CacheTTLSeconds,
			Name:                    tpl.Name,
			API:                     tpl.API,
			BaseURL:                 tpl.BaseURL,
			ReasoningField:          tpl.ReasoningField,
			OpenRouterQuantizations: slices.Clone(a.OpenRouterQuantizations),
			AmdDailyPtsLimit:        tpl.AmdDailyPtsLimit,
			Credential:              a.Credential,
			Headers:                 tpl.Headers,
			Body:                    tpl.Body,
			Models:                  tpl.Models,
		}
		final.Providers = append(final.Providers, p)
	}
	for _, ep := range in.Endpoints {
		out := EndpointSpec{ID: ep.ID, Model: ep.Model, Models: []string{ep.Model}, Body: ep.Body}
		for _, a := range accounts {
			tpl, ok := templates[a.Provider]
			if !ok {
				return nil, errors.New("configured: account references an unknown template")
			}
			if _, ok := tpl.Models[ep.Model]; !ok {
				return nil, errors.New("configured: endpoint model is not provided by every account template")
			}
			out.Upstreams = append(out.Upstreams, Upstream{Provider: a.ID, Model: ep.Model})
		}
		if len(out.Upstreams) > 0 {
			out.Default = out.Upstreams[0].Provider
		}
		final.Endpoints = append(final.Endpoints, out)
	}
	g, err := CompileGraph(final)
	if err != nil {
		return nil, err
	}
	view := &View{graph: g, revision: revision}
	if accounts != nil {
		view.accounts = make([]AccountMetadata, len(accounts))
		for i, a := range accounts {
			a.OpenRouterQuantizations = slices.Clone(a.OpenRouterQuantizations)
			view.accounts[i] = a
		}
	}
	return view, nil
}

func hash64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, b := range []byte(s) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}
