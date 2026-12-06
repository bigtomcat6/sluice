package app

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"path/filepath"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
	"sluice/internal/platform"
)

// openCodeFragment is the provider fragment for OpenCode custom providers. The
// apiKey value is an OpenCode literal file substitution, never a token.
type openCodeFragment struct {
	Schema    string                      `json:"$schema"`
	Provider  map[string]openCodeProvider `json:"provider,omitempty"`
	Providers map[string]openCodeProvider `json:"providers,omitempty"`
}

type openCodeProvider struct {
	NPM        string                   `json:"npm"`
	Name       string                   `json:"name"`
	Options    openCodeOptions          `json:"options"`
	Models     map[string]openCodeModel `json:"models"`
	modelOrder []string
	v2         bool
}

// Preserve configuration order rather than encoding/json's map-key sorting.
func (p openCodeProvider) MarshalJSON() ([]byte, error) {
	var models bytes.Buffer
	models.WriteByte('{')
	for i, id := range p.modelOrder {
		if i > 0 {
			models.WriteByte(',')
		}
		key, _ := json.Marshal(id)
		value, err := json.Marshal(p.Models[id])
		if err != nil {
			return nil, err
		}
		models.Write(key)
		models.WriteByte(':')
		models.Write(value)
	}
	models.WriteByte('}')
	if p.v2 {
		options := p.Options
		options.Headers = nil
		return json.Marshal(struct {
			Package  string            `json:"package"`
			Name     string            `json:"name"`
			Settings openCodeOptions   `json:"settings"`
			Headers  map[string]string `json:"headers"`
			Models   json.RawMessage   `json:"models"`
		}{openCodeResponsesPackage, p.Name, options, p.Options.Headers, models.Bytes()})
	}
	return json.Marshal(struct {
		NPM     string          `json:"npm"`
		Name    string          `json:"name"`
		Options openCodeOptions `json:"options"`
		Models  json.RawMessage `json:"models"`
	}{p.NPM, p.Name, p.Options, models.Bytes()})
}

type openCodeOptions struct {
	Headers map[string]string `json:"headers,omitempty"`
	BaseURL string            `json:"baseURL"`
	APIKey  string            `json:"apiKey"`
}

type openCodeModel struct {
	Name string `json:"name"`
	// Package is the per-model wire protocol for OpenCode v2. Empty keeps the
	// provider-level package for v1 or a caller that did not choose a protocol.
	Package   string        `json:"package,omitempty"`
	Limit     openCodeLimit `json:"limit"`
	tools     bool
	images    bool
	reasoning bool
	v2        bool
}

const (
	openCodeChatPackage      = "@opencode/ai/providers/openai-compatible"
	openCodeResponsesPackage = "@opencode/ai/providers/openai-compatible/responses"
)

// openCodeRoutePackage selects the OpenCode package whose wire protocol
// matches the route's first target. Responses keeps the native wire shape;
// every other Sluice protocol falls back to Chat because OpenCode's Messages
// package always sends an anthropic-beta header this gateway rejects, and
// Gemini/Ollama are not part of the v2 integration yet.
func openCodeRoutePackage(graph *configured.Graph, endpointID string) string {
	leaves, err := graph.InstanceLeaves(endpointID)
	if err != nil || len(leaves) == 0 {
		return openCodeChatPackage
	}
	provider, ok := graph.Provider(leaves[0].Upstream.Provider)
	if !ok {
		return openCodeChatPackage
	}
	if provider.API == "openai-responses" {
		return openCodeResponsesPackage
	}
	return openCodeChatPackage
}

// openCodeLimit is the same conservative budget object as the control
// snapshot's open_code_limit; input stays absent when no safe prompt budget is
// declared.
type openCodeLimit struct {
	Context int64  `json:"context"`
	Input   *int64 `json:"input,omitempty"`
	Output  int64  `json:"output"`
}

type openCodeModalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

type openCodeCapabilities struct {
	Tools     bool              `json:"tools"`
	Input     []string          `json:"input"`
	Output    []string          `json:"output"`
	Reasoning openCodeReasoning `json:"reasoning"`
}

type openCodeReasoning struct {
	Supported bool `json:"supported"`
}

// MarshalJSON writes the fixed version-specific declaration. Both versions
// state every capability, including false. Output stays text-only. OpenCode 1 uses
// tool_call/reasoning/modalities; OpenCode 2 uses capabilities/reasoning.
func (m openCodeModel) MarshalJSON() ([]byte, error) {
	text := []string{"text"}
	input := text
	if m.images {
		input = []string{"text", "image"}
	}
	if m.v2 {
		return json.Marshal(struct {
			Name         string               `json:"name"`
			Package      string               `json:"package,omitempty"`
			Limit        openCodeLimit        `json:"limit"`
			Capabilities openCodeCapabilities `json:"capabilities"`
		}{m.Name, m.Package, m.Limit, openCodeCapabilities{Tools: m.tools, Input: input, Output: text, Reasoning: openCodeReasoning{Supported: m.reasoning}}})
	}
	return json.Marshal(struct {
		Name       string             `json:"name"`
		Limit      openCodeLimit      `json:"limit"`
		ToolCall   bool               `json:"tool_call"`
		Reasoning  bool               `json:"reasoning"`
		Modalities openCodeModalities `json:"modalities"`
	}{m.Name, m.Limit, m.tools, m.reasoning, openCodeModalities{Input: input, Output: text}})
}

// activateOfflineImageEvidence verifies the stored overlay against each
// provider's currently resolvable credential, exactly like the live refresh's
// activation step. It performs no network I/O; an unavailable credential leaves
// that provider's upstream answer unknown.
func activateOfflineImageEvidence(ctx context.Context, store *imagecapability.Store, view *configured.View) {
	if store == nil || view == nil || view.Graph() == nil {
		return
	}
	for _, provider := range view.Graph().Providers() {
		key, err := credentials.Resolve(ctx, provider.Credential)
		if err != nil || key == "" {
			continue
		}
		store.Activate(imagecapability.IdentityFor(provider), key)
	}
}

// runIntegrate prints the OpenCode fragment. It never writes a file and never
// reads the token bytes it references.
func (e cliEnv) runIntegrate(args []string) int {
	if len(args) == 0 || args[0] != "opencode" {
		fmt.Fprintln(e.stderr, "usage: sluice integrate opencode --print [--opencode-version 1|2]")
		return ExitInput
	}
	fs := flag.NewFlagSet("integrate opencode", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	printOnly := fs.Bool("print", false, "print the fragment; no file is written")
	version := fs.String("opencode-version", "1", "OpenCode configuration version: 1 or 2")
	if err := fs.Parse(args[1:]); err != nil {
		return ExitInput
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice integrate opencode --print [--opencode-version 1|2]")
		return ExitInput
	}
	if *version != "1" && *version != "2" {
		return e.fail(ExitInput, "opencode-version must be 1 or 2")
	}
	if !*printOnly {
		fmt.Fprintln(e.stderr, "integrate opencode requires --print; the router never modifies OpenCode files")
		return ExitInput
	}
	configPath, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the config path")
	}
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		return e.failConfig(err)
	}
	store := imagecapability.NewStore(stateDir)
	if err := store.Load(); err != nil {
		// Unreadable evidence stays unknown; printing never repairs or rewrites
		// private state and never sends a request.
		store = imagecapability.NewStore(stateDir)
	}
	view, err := e.doctorViewWithStore(cfg, stateDir, store)
	if err != nil {
		return e.fail(ExitInput, "router configuration is invalid")
	}
	activateOfflineImageEvidence(e.ctx, store, view)
	cfg.Graph = view.Graph()
	absState, err := ensureAbsPath(stateDir)
	if err != nil {
		return e.fail(ExitInput, "the state directory path is invalid")
	}
	blob, err := openCodeRoutingFragmentJSON(cfg, filepath.Join(absState, platform.SecretDataToken), *version)
	if err != nil {
		return e.fail(ExitUnavailable, "the OpenCode fragment could not be encoded")
	}
	fmt.Fprintln(e.stdout, string(blob))
	fmt.Fprintf(e.stderr, "candidate not activated (public revision %s); restart the router to load this configuration\n", cfg.Graph.PublicRevision())
	return ExitSuccess
}

func openCodeRoutingFragmentJSON(cfg config.Loaded, dataTokenPath, version string) ([]byte, error) {
	abs, err := ensureAbsPath(dataTokenPath)
	if err != nil {
		return nil, err
	}
	p := openCodeProvider{NPM: "@ai-sdk/openai-compatible", Name: "Sluice",
		Options: openCodeOptions{BaseURL: "http://" + cfg.Server.DataAddr + "/v1", APIKey: "{file:" + abs + "}", Headers: map[string]string{clientObservationHeader: "opencode"}},
		Models:  map[string]openCodeModel{}, v2: version == "2"}
	for _, ep := range cfg.Graph.Endpoints() {
		if !cfg.Graph.ServesConversation(ep.ID) {
			continue
		}
		spec, ok := cfg.Graph.AdvertisedSpec(ep.ID)
		if !ok {
			return nil, fmt.Errorf("endpoint %s could not be advertised", ep.ID)
		}
		limit, ok := cfg.Graph.OpenCodeLimit(ep.ID)
		if !ok {
			return nil, fmt.Errorf("endpoint %s could not project an OpenCode limit", ep.ID)
		}
		p.modelOrder = append(p.modelOrder, ep.ID)
		p.Models[ep.ID] = openCodeModel{Name: ep.ID, Package: openCodeRoutePackage(cfg.Graph, ep.ID), Limit: openCodeLimit{Context: limit.Context, Input: cloneInt64Ptr(limit.Input), Output: limit.Output}, tools: spec.Tools, images: spec.Images, reasoning: spec.Reasoning, v2: p.v2}
	}
	fragment := openCodeFragment{Schema: "https://opencode.ai/config.json"}
	if p.v2 {
		fragment.Providers = map[string]openCodeProvider{"sluice": p}
	} else {
		fragment.Provider = map[string]openCodeProvider{"sluice": p}
	}
	return json.MarshalIndent(fragment, "", "  ")
}
