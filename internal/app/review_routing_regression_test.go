package app

import (
	"bytes"
	"context"
	"os"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func TestConfigCyclicNewGroupsReturn400WithoutWrite(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", switchForControl(d.router), api)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	revision := currentRevision(t, api)
	for _, mutual := range []bool{false, true} {
		groups := []routepolicy.Group{{ID: "loop", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}}}
		if mutual {
			groups[0].Members[0].Group = "other"
			groups = append(groups, routepolicy.Group{ID: "other", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}})
		}
		w := putControl(t, h, control.ConfigUpdate{BaseRevision: revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Groups: &groups})
		if w.Code != 400 || !bytes.Contains(w.Body.Bytes(), []byte(`"config_invalid"`)) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) || currentRevision(t, api) != revision {
			t.Fatal("rejected cycle changed saved state")
		}
		if got := c2APIRequest(h, "GET", "/api/v3/config", ""); got.Code != 200 {
			t.Fatal("handler did not survive cycle")
		}
	}
}

func TestConfigAssociatedLegacyConversionPersistsOrderModelsSpecsAndCAS(t *testing.T) {
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	groups := []routepolicy.Group{
		{ID: "child", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "fake"}}},
		{ID: "parent", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "child"}}},
	}
	doc.Links[0].Route = []routepolicy.Card{{Group: "parent"}}
	if _, err := api.Put(context.Background(), control.ConfigUpdate{RouterVersion: 6, BaseRevision: currentRevision(t, api), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Groups: &groups}); err != nil {
		t.Fatal(err)
	}
	revision := currentRevision(t, api)
	groups[0].SpecMode, groups[1].SpecMode = routepolicy.SpecModeMin, routepolicy.SpecModeMin
	groups[0].Members = []routepolicy.Card{{Provider: "fake", Model: "small"}, {Provider: "fake", Model: "large"}}
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	update := control.ConfigUpdate{RouterVersion: 7, BaseRevision: revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Groups: &groups}
	if _, err := api.Put(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != 7 || saved.Groups[0].Members[0].Model != "small" || saved.Groups[0].Members[1].Model != "large" || saved.Groups[1].SpecMode != routepolicy.SpecModeMin || saved.Links[0].SpecMode != routepolicy.SpecModeMin {
		t.Fatalf("saved conversion %+v", saved)
	}
	for _, m := range saved.Providers[0].Models {
		if m.Spec == nil {
			t.Fatalf("spec for %s was not materialized", m.Model)
		}
	}
	before, _ := os.ReadFile(path)
	if _, err := api.Put(context.Background(), update); err == nil {
		t.Fatal("stale revision accepted")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("stale conversion wrote data")
	}
}
