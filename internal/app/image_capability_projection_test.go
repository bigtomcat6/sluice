package app

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
)

func TestProviderModelCapabilitiesUsesEffectiveAndVerifiedUpstreamEvidence(t *testing.T) {
	base := "https://api.example.invalid/v1"
	store := imagecapability.NewStore(filepath.Join(t.TempDir(), "state"))
	if err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	graph, err := configured.CompileGraph(configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []configured.ProviderSpec{{
			ID: "p", Name: "p", API: "openai-compatible", BaseURL: base,
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "IMAGE_PROJECTION_KEY"},
			Models: map[string]configured.ModelSpec{
				"m": {WireModel: "upstream-m", Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	provider := graph.Providers()[0]
	identity := imagecapability.IdentityFor(provider)
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	yes := true
	const syntheticKey = "sk-synthetic-echo-0123456789"
	// The provider echoes its credential and a raw media type in the list.
	modalities := imagecapability.NormalizeModalities(&[]string{"text", "image/jpeg", syntheticKey})
	if err := store.ApplySuccess(identity, "key-value", map[string]imagecapability.ModelEvidence{
		"upstream-m": {Image: &yes, InputModalities: modalities},
	}, at); err != nil {
		t.Fatal(err)
	}
	model := providerModelCapabilities(provider, provider.Models["m"], store)
	if model == nil || !model.Tools || !model.Images || model.Reasoning || model.ImageUpstream == nil || !*model.ImageUpstream {
		t.Fatalf("projection = %+v", model)
	}
	if model.RefreshedAt == nil || *model.RefreshedAt != at.UTC().Format(time.RFC3339Nano) || model.InputModalities == nil || !slices.Contains(*model.InputModalities, "image") {
		t.Fatalf("evidence projection = %+v", model)
	}
	// The projection exposes only the finite vocabulary, never upstream media
	// type text or an echoed credential.
	if slices.Contains(*model.InputModalities, "image/jpeg") {
		t.Fatalf("raw upstream modality reached the wire: %+v", *model.InputModalities)
	}
	wire, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), syntheticKey) || strings.Contains(string(wire), "image/jpeg") {
		t.Fatalf("provider text reached the WebView payload: %s", wire)
	}
	// A nil store is an older/focused composition and never invents the field.
	if got := providerModelCapabilities(provider, provider.Models["m"], nil); got != nil {
		t.Fatalf("nil store projection = %+v", got)
	}
	// A credential value change invalidates the row before projection.
	if err := store.ApplyFailure(identity, "other-key", "HTTP 401", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	model = providerModelCapabilities(provider, provider.Models["m"], store)
	if model == nil || model.ImageUpstream != nil || model.FailedAt == nil || model.Images {
		t.Fatalf("changed-identity projection = %+v", model)
	}
}

// The configuration digest must cover only facts that decide which upstream
// rows belong to this provider incarnation. Editing a numeric limit or a
// capability keeps verified evidence; changing the template, address or the
// public-to-wire model mapping invalidates it.
func TestImageCapabilityConfigDigestTracksOnlyEvidenceIdentity(t *testing.T) {
	compile := func(t *testing.T, mutate func(*configured.ProviderSpec)) configured.ProviderSpec {
		t.Helper()
		provider := configured.ProviderSpec{
			ID: "p", TemplateID: "deepseek", Name: "p", API: "openai-compatible", BaseURL: "https://api.deepseek.com",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "IMAGE_DIGEST_KEY"},
			Models: map[string]configured.ModelSpec{
				"m": {WireModel: "deepseek-chat", Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
			},
		}
		mutate(&provider)
		graph, err := configured.CompileGraph(configured.GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: []configured.ProviderSpec{provider}})
		if err != nil {
			t.Fatal(err)
		}
		return graph.Providers()[0]
	}
	base := imagecapability.IdentityFor(compile(t, func(*configured.ProviderSpec) {}))
	if base.ConfigDigest == "" || base.Protocol != "openai-chat" {
		t.Fatalf("base identity = %+v", base)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*configured.ProviderSpec)
	}{
		{"numeric limit", func(p *configured.ProviderSpec) {
			m := p.Models["m"]
			m.Limit = configured.Limit{Context: 200, Output: 20}
			m.Spec = &configured.InstanceSpec{Limit: m.Limit, Tools: true}
			p.Models["m"] = m
		}},
		{"capability flag", func(p *configured.ProviderSpec) {
			m := p.Models["m"]
			spec := *m.Spec
			spec.Images = true
			m.Spec = &spec
			p.Models["m"] = m
		}},
		{"display name", func(p *configured.ProviderSpec) { p.Name = "renamed" }},
	} {
		t.Run("keeps evidence: "+tc.name, func(t *testing.T) {
			if got := imagecapability.IdentityFor(compile(t, tc.mutate)); got.ConfigDigest != base.ConfigDigest {
				t.Fatalf("identity changed: %+v", got)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*configured.ProviderSpec)
	}{
		{"template", func(p *configured.ProviderSpec) { p.TemplateID = "openrouter" }},
		{"address", func(p *configured.ProviderSpec) { p.BaseURL = "https://api.openrouter.ai/api/v1" }},
		{"wire model", func(p *configured.ProviderSpec) {
			m := p.Models["m"]
			m.WireModel = "deepseek-reasoner"
			p.Models["m"] = m
		}},
	} {
		t.Run("invalidates evidence: "+tc.name, func(t *testing.T) {
			if got := imagecapability.IdentityFor(compile(t, tc.mutate)); got.ConfigDigest == base.ConfigDigest {
				t.Fatalf("identity did not change: %+v", got)
			}
		})
	}
}

// A configuration publication that removes one provider must invalidate only
// that provider's persisted evidence. The other provider keeps its verified
// history across a process restart, and the removed provider cannot revive it
// when the same id is configured again.
func TestImageCapabilityReconcileInvalidatesOnlyChangedProviders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	compile := func(t *testing.T, providers ...configured.ProviderSpec) *configured.View {
		t.Helper()
		graph, err := configured.CompileGraph(configured.GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: providers})
		if err != nil {
			t.Fatal(err)
		}
		view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	spec := func(id, template, base, wire string) configured.ProviderSpec {
		return configured.ProviderSpec{
			ID: id, TemplateID: template, Name: id, API: "openai-compatible", BaseURL: base,
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: strings.ToUpper(id) + "_KEY"},
			Models: map[string]configured.ModelSpec{
				"m": {WireModel: wire, Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
			},
		}
	}
	kept := spec("deepseek", "deepseek", "https://api.deepseek.com", "deepseek-chat")
	removed := spec("openrouter", "openrouter", "https://openrouter.ai/api/v1", "vendor/m")
	yes := true
	store := imagecapability.NewStore(dir)
	for _, p := range compile(t, kept, removed).Graph().Providers() {
		if err := store.ApplySuccess(imagecapability.IdentityFor(p), p.ID+"-key", map[string]imagecapability.ModelEvidence{"m": {Image: &yes}}, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Reconcile(compile(t, kept)); err != nil {
		t.Fatal(err)
	}
	if record, found := store.Use(imagecapability.IdentityFor(compile(t, kept).Graph().Providers()[0])); !found || record.SuccessAt == "" {
		t.Fatal("the still-configured provider lost its evidence")
	}
	if _, ok := store.Use(imagecapability.IdentityFor(compile(t, removed).Graph().Providers()[0])); ok {
		t.Fatal("the removed provider kept its evidence")
	}

	// Restart: the removal is durable and the recreated provider starts
	// unknown, while the kept provider's rows survive.
	restarted := imagecapability.NewStore(dir)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Reconcile(compile(t, kept, removed)); err != nil {
		t.Fatal(err)
	}
	again := compile(t, removed).Graph().Providers()[0]
	if restarted.Activate(imagecapability.IdentityFor(again), "openrouter-key") {
		t.Fatal("the recreated provider revived deleted evidence")
	}
	if !restarted.Activate(imagecapability.IdentityFor(compile(t, kept).Graph().Providers()[0]), "deepseek-key") {
		t.Fatal("the other provider's verified history was lost")
	}
}
