package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// TestOpenCodeLimitSnapshotAndFragmentAgree proves that the control snapshot
// and the CLI OpenCode fragment publish one identical conservative budget from
// the same compiled graph, including an omitted input limit for a mixed route.
func TestOpenCodeLimitSnapshotAndFragmentAgree(t *testing.T) {
	d, runtime, cfg, path, producer := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	largeInput, smallInput := int64(800), int64(300)
	doc.Providers[0].Models[0].Spec = &credentials.RouterInstanceSpec{ContextLimit: 1000, OutputLimit: 200, InputLimit: &largeInput}
	doc.Providers[0].Models[1].Spec = &credentials.RouterInstanceSpec{ContextLimit: 500, OutputLimit: 100, InputLimit: &smallInput}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "plain", ContextLimit: 2000, OutputLimit: 300})
	doc.Providers[0].Models = append(doc.Providers[0].Models, credentials.RouterProviderModel{Model: "plain"})
	doc.Links = []credentials.RouterLink{
		{ID: "build", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMin, Attempts: 2,
			Route: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}},
		{ID: "mixed", Models: []string{"large", "plain"}, Model: "large", SpecMode: routepolicy.SpecModeMin, Attempts: 2,
			Route: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "plain"}}},
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	// The saved document keeps the optional declaration through the control wire.
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if spec := saved.Providers[0].Models[0].Spec; spec == nil || spec.InputLimit == nil || *spec.InputLimit != largeInput {
		t.Fatalf("saved input limit lost: %+v", spec)
	}
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	got, err := api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if spec := got.Providers[0].Models[0].Spec; spec == nil || spec.InputLimit == nil || *spec.InputLimit != largeInput {
		t.Fatalf("control GET input limit lost: %+v", spec)
	}

	cfg.Graph = runtime.Load().Graph()
	now := producer.now()
	snapshot := producer.routingStaticSnapshot(now)
	if err := validateRoutingSnapshotMetadata(cfg, runtime.Load(), producer.configPath, snapshot); err != nil {
		t.Fatalf("snapshot validation: %v", err)
	}
	blob, err := openCodeRoutingFragmentJSON(cfg, filepath.Join(t.TempDir(), "data-token"), "1")
	if err != nil {
		t.Fatal(err)
	}
	var fragment openCodeFragment
	if err := json.Unmarshal(blob, &fragment); err != nil {
		t.Fatal(err)
	}
	models := fragment.Provider["sluice"].Models
	want := map[string]configured.OpenCodeLimit{
		"build": {Context: 500, Input: &smallInput, Output: 100},
		"mixed": {Context: 1000, Output: 200},
	}
	for _, ep := range snapshot.Endpoints {
		limit, ok := cfg.Graph.OpenCodeLimit(ep.ID)
		if !ok || ep.OpenCodeLimit == nil || ep.OpenCodeLimit.Context != limit.Context || ep.OpenCodeLimit.Output != limit.Output || !equalInt64Pointers(ep.OpenCodeLimit.Input, limit.Input) {
			t.Fatalf("%s: snapshot %+v does not match graph %+v", ep.ID, ep.OpenCodeLimit, limit)
		}
		if model, ok := models[ep.ID]; !ok || model.Limit.Context != limit.Context || model.Limit.Output != limit.Output || !equalInt64Pointers(model.Limit.Input, limit.Input) {
			t.Fatalf("%s: CLI fragment %+v does not match graph %+v", ep.ID, model.Limit, limit)
		}
		wantLimit, ok := want[ep.ID]
		if !ok || limit.Context != wantLimit.Context || limit.Output != wantLimit.Output || !equalInt64Pointers(limit.Input, wantLimit.Input) {
			t.Fatalf("%s: projected %+v, want %+v", ep.ID, limit, wantLimit)
		}
	}
	// The mixed route must omit input in both wire forms, never send null.
	var mixed *control.EndpointConfig
	for i := range snapshot.Endpoints {
		if snapshot.Endpoints[i].ID == "mixed" {
			mixed = &snapshot.Endpoints[i]
		}
	}
	if mixed == nil {
		t.Fatal("mixed endpoint missing from the snapshot")
	}
	raw, err := json.Marshal(mixed.OpenCodeLimit)
	if err != nil || string(raw) != `{"context":1000,"output":200}` {
		t.Fatalf("mixed snapshot limit = %s err=%v", raw, err)
	}
	if raw, err := json.Marshal(models["mixed"].Limit); err != nil || string(raw) != `{"context":1000,"output":200}` {
		t.Fatalf("mixed fragment limit = %s err=%v", raw, err)
	}
	// The current producer must emit the object; only an older producer's
	// snapshot may omit it.
	tampered := cloneSnapshot(snapshot)
	tampered.Endpoints[0].OpenCodeLimit = nil
	if err := validateRoutingSnapshotMetadata(cfg, runtime.Load(), producer.configPath, tampered); err == nil {
		t.Fatal("missing open_code_limit accepted from the current producer")
	}
}

func equalInt64Pointers(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
