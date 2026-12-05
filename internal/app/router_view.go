package app

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"sluice/internal/capacity"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func routerView(cfg config.Loaded, stateDir string, templates []catalog.Template) (*configured.View, error) {
	store := imagecapability.NewStore(stateDir)
	// Offline commands read the same verified overlay as the live Core. A
	// missing or unusable file stays unknown; Load never resolves a credential
	// or writes state.
	_ = store.Load()
	return routerViewWithStore(cfg, stateDir, templates, store)
}

// routerViewWithStore compiles the startup/offline view against the caller's
// verified image overlay. A nil store leaves the upstream answer unknown.
func routerViewWithStore(cfg config.Loaded, stateDir string, templates []catalog.Template, store *imagecapability.Store) (*configured.View, error) {
	path, err := ensureAbsPath(filepath.Join(stateDir, "router.json"))
	if err != nil {
		return nil, err
	}
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		return nil, err
	}
	revision, err := randomViewRevision()
	if err != nil {
		return nil, err
	}
	return compileRouterDocumentWithStore(cfg, path, templates, doc, revision, store)
}

// compileRouterDocument is the same pure compiler for startup and the session
// mutation callback. It accepts an explicit random identity, never rereads disk.
func compileRouterDocument(cfg config.Loaded, path string, templates []catalog.Template, doc credentials.RouterDocument, revision string) (*configured.View, error) {
	return compileRouterDocumentWithStore(cfg, path, templates, doc, revision, nil)
}

// compileRouterDocumentWithStore attaches the read-only verified image overlay
// to the compiled graph. The overlay changes only the resolved image
// declaration; it enters no revision and never writes configuration.
func compileRouterDocumentWithStore(cfg config.Loaded, path string, templates []catalog.Template, doc credentials.RouterDocument, revision string, store *imagecapability.Store) (*configured.View, error) {
	in := configured.GraphInput{DataAddr: cfg.Server.DataAddr, ControlAddr: cfg.Server.ControlAddr, Schema4: true, MaxConcurrentRequests: doc.EffectiveMaxConcurrentRequests(), UpstreamAccountExclusive: doc.EffectiveUpstreamAccountExclusive()}
	models := map[string]credentials.RouterModel{}
	for _, m := range doc.Models {
		models[m.ID] = m
	}
	presets := map[string]catalog.Template{}
	for _, p := range templates {
		presets[p.ID] = p
	}
	in.Policy = routepolicy.Policy{Schedules: doc.Schedules, Groups: doc.Groups}
	authPath := cfg.OpenCodeAuthFile
	if authPath == "" {
		authPath = opencodeAuthPath()
	}
	metadata := []configured.AccountMetadata{}
	for i, p := range doc.Providers {
		base := p.BaseURL
		name := p.Name
		if name == "" {
			name = p.ID
		}
		spec := configured.ProviderSpec{ID: p.ID, Name: name, Models: map[string]configured.ModelSpec{}, CacheTTLSeconds: 300, SystemOneUpstreamFormat: p.SystemOneUpstreamFormat}
		api, ok := configured.APIForProtocol(p.Protocol)
		if !ok {
			return nil, &credentials.RouterValidationError{Path: fmt.Sprintf("providers[%d].protocol", i), Reason: "unsupported protocol"}
		}
		spec.API = api
		if p.CacheTTLSeconds != nil {
			spec.CacheTTLSeconds = *p.CacheTTLSeconds
		}
		if p.Preset != nil {
			t, ok := presets[*p.Preset]
			if !ok {
				return nil, &credentials.RouterValidationError{Path: fmt.Sprintf("providers[%d].preset", i), Reason: "unknown preset"}
			}
			base = t.BaseURL
			spec.TemplateID = t.ID
			spec.Headers = t.Headers
			spec.Body = t.Body
			spec.ReasoningField = t.ReasoningField
			spec.ThinkingStyle = t.ThinkingStyle
		} else {
			u, err := url.Parse(base)
			if err != nil || u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
				return nil, &credentials.RouterValidationError{Path: fmt.Sprintf("providers[%d].base_url", i), Reason: "requires HTTPS or loopback HTTP"}
			}
		}
		spec.BaseURL = base
		// A custom provider owns its thinking wire style; a preset provider
		// inherits the template's style unless the document overrides it.
		if p.ThinkingStyle != "" {
			spec.ThinkingStyle = p.ThinkingStyle
		}
		a := credentials.Account{ID: p.ID, Provider: spec.TemplateID, Auth: credentials.AccountAuth{Type: p.Auth.Type, Key: p.Auth.Key, Ref: p.Auth.Ref, Env: p.Auth.Env}, OpenRouterQuantizations: p.OpenRouterQuantizations}
		spec.Credential = accountCredentialRef(a, path, authPath)
		if p.Auth.Type == credentials.AuthTypeAPI {
			// A managed key rotation keeps the reference constant; the digest
			// lets target revalidation notice the value change without reading
			// the credential before a send.
			spec.CredentialDigest = credentials.CredentialDigest(p.Auth.Key)
		}
		spec.OpenRouterQuantizations = p.OpenRouterQuantizations
		spec.AdditionalProtocols = append([]protocol.ID(nil), p.AdditionalProtocols...)
		if p.AmdDailyPtsLimit != nil {
			spec.AmdDailyPtsLimit = *p.AmdDailyPtsLimit
		}
		spec.Capacity = capacityLimits(p.Limits)
		metadata = append(metadata, accountMetadata([]credentials.Account{a}, path, authPath)...)
		for _, m := range p.Models {
			spec.ModelOrder = append(spec.ModelOrder, m.Model)
			definition := models[m.Model]
			wire := m.Upstream
			if wire == "" {
				wire = m.Model
			}
			effective, ok := doc.EffectiveInstanceSpec(p.ID, m.Model)
			if !ok {
				return nil, &credentials.RouterValidationError{Path: fmt.Sprintf("providers[%d].models", i), Reason: "unknown instance model"}
			}
			resolved := configured.ModelSpec{WireModel: wire, Thinking: definition.Thinking, Limit: configured.Limit{Context: effective.ContextLimit, Output: effective.OutputLimit}, Capacity: capacityLimits(m.Limits), ResponsesOnly: m.EffectiveResponsesOnly()}
			imageSetting := credentials.ImageSetting(definition.Capabilities, m.Spec)
			resolved.ImageSetting = imageSetting
			// This is a read-only resolved view; it never materializes a raw spec.
			// The static Images member carries only the user answer; verified
			// startup evidence is applied by the graph resolver and the imported
			// catalog snapshot is never an instance image fallback.
			if m.Spec != nil || effective.InputLimit != nil || effective.Tools != true || effective.Reasoning {
				resolved.Spec = &configured.InstanceSpec{Limit: resolved.Limit, Input: effective.InputLimit, Tools: effective.Tools, Images: imageSetting.Resolve(nil), Reasoning: effective.Reasoning}
			}
			spec.Models[m.Model] = resolved
		}
		in.Providers = append(in.Providers, spec)
	}
	for _, l := range doc.Links {
		ep := configured.EndpointSpec{ID: l.ID, Models: l.Models, Model: l.Model, Body: l.Body, Thinking: l.Thinking,
			Route: append([]routepolicy.Card(nil), l.Route...), Attempts: l.Attempts, SpecMode: l.SpecMode}
		for i, id := range l.Models {
			m := models[id]
			if i == 0 {
				ep.Limit = configured.Limit{Context: m.ContextLimit, Output: m.OutputLimit}
			} else {
				ep.Limit.Context = min(ep.Limit.Context, m.ContextLimit)
				ep.Limit.Output = min(ep.Limit.Output, m.OutputLimit)
			}
		}
		in.Endpoints = append(in.Endpoints, ep)
	}
	if store != nil {
		// One identity per provider: deriving it per lookup would re-hash the
		// whole configured model list on every route resolution. The overlay is
		// read at resolution time, so a completed refresh applies to later
		// requests without republishing or changing the revision.
		identities := make(map[string]imagecapability.Identity, len(in.Providers))
		for _, p := range in.Providers {
			identities[p.ID] = imagecapability.IdentityFor(p)
		}
		in.ImageEvidence = func(providerID, wireModel string) *bool {
			identity, ok := identities[providerID]
			if !ok {
				return nil
			}
			return store.ImageFor(identity, wireModel)
		}
	}
	g, err := configured.CompileGraph(in)
	if err != nil {
		return nil, routerCompileError(doc, err)
	}
	return configured.NewView(g, metadata, revision)
}

// capacityLimits converts the private document's optional limits object into
// the typed capacity declaration. A nil object has no limit. The stored slice
// is copied so the graph never shares rate backing storage with the document.
func capacityLimits(limits *credentials.RouterLimits) capacity.Limits {
	if limits == nil {
		return capacity.Limits{}
	}
	out := capacity.Limits{}
	if limits.Concurrency != nil {
		out.Concurrency = *limits.Concurrency
	}
	if len(limits.Rates) > 0 {
		out.Rates = make([]capacity.Rate, 0, len(limits.Rates))
		for _, rate := range limits.Rates {
			out.Rates = append(out.Rates, capacity.Rate{Unit: capacity.Unit(rate.Unit), Per: capacity.Window(rate.Per), Limit: rate.Limit})
		}
	}
	return out
}

// Graph errors may carry arbitrary body keys in their paths. Project only fixed
// schema fields and array indices to the mutation boundary; never echo a key.
func routerCompileError(doc credentials.RouterDocument, err error) error {
	path, reason := "router", "candidate routing configuration is invalid"
	if e, ok := err.(*configured.Error); ok {
		for i, p := range doc.Providers {
			for _, id := range []string{p.ID, strconv.QuoteToASCII(p.ID)} {
				prefix := "providers." + id + "."
				if !strings.HasPrefix(e.Path, prefix) {
					continue
				}
				path = fmt.Sprintf("providers[%d]", i)
				for _, field := range []string{"name", "base_url", "models", "body", "openrouter_quantizations", "system_one_upstream_format"} {
					if strings.HasPrefix(strings.TrimPrefix(e.Path, prefix), field) {
						path += "." + field
						break
					}
				}
			}
		}
		for i, l := range doc.Links {
			if strings.HasPrefix(e.Path, "endpoints."+l.ID+".") {
				path = fmt.Sprintf("links[%d]", i)
				switch {
				case strings.HasPrefix(e.Path, "endpoints."+l.ID+".route"):
					path += ".route"
				case strings.HasPrefix(e.Path, "endpoints."+l.ID+".body"):
					path += ".body"
				}
			}
		}
	}
	return &credentials.RouterValidationError{Path: path, Reason: reason}
}
