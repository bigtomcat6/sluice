package app

import (
	"bytes"
	"context"
	"encoding/json"
	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"os"
	"strings"
	"testing"
	"time"
)

func TestInstanceControlCoexistsWithAllocationAndPreservesWriters(t *testing.T) {
	d, runtime, _, path, producer := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	groups := []routepolicy.Group{
		{ID: "alloc", Name: "Allocation", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "fake"}}},
		{ID: "child", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMax, Members: []routepolicy.Card{{Provider: "fake", Model: "small"}, {Provider: "fake", Model: "large"}}},
		{ID: "parent", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Group: "child"}}},
	}
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Group: "parent"}}
	doc.Links = append(doc.Links, credentials.RouterLink{ID: "allocated", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Group: "alloc"}}, Attempts: 2})
	base := runtime.Load().Revision()
	_, err = api.Put(context.Background(), control.ConfigUpdate{RouterVersion: 7, BaseRevision: base, Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Groups: &groups})
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.RouterVersion != 7 || got.Links[0].SpecMode != "min" || got.Groups[0].Mode != "sequential" || got.Providers[0].Models[0].Spec == nil {
		t.Fatalf("GET lost fields: %+v", got)
	}
	preview, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: "2026-11-16T12:00:00Z", Subject: control.PreviewSubject{Route: ptrString("build")}})
	if err != nil || preview.Route.SpecMode != "min" || len(preview.Route.Order) != 2 || preview.Route.Order[0].Model != "small" || len(preview.Route.Incompatible) != 0 {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	allocated, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: "2026-11-16T12:00:00Z", Subject: control.PreviewSubject{Route: ptrString("allocated")}})
	if err != nil || allocated.Route.Allocation == nil || len(allocated.Route.Order) != 0 || len(allocated.Route.NextOrder) != 0 {
		t.Fatalf("allocation preview=%+v err=%v", allocated, err)
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := upgradeRouterDocument(context.Background(), path, nil, time.Now(), nil, nil); err != nil || changed {
		t.Fatalf("v7 startup rewrite=%v err=%v", changed, err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("v7 startup changed bytes")
	}
	_, err = api.Put(context.Background(), control.ConfigUpdate{RouterVersion: 6, BaseRevision: got.Revision, Models: saved.Models, Providers: saved.Providers, Links: saved.Links})
	if e, ok := err.(*control.ConfigError); !ok || e.Status != 409 {
		t.Fatalf("old writer err=%v", err)
	}
	for i := range saved.Providers {
		for j := range saved.Providers[i].Models {
			saved.Providers[i].Models[j].Spec = nil
		}
	}
	for i := range saved.Groups {
		saved.Groups[i].SpecMode = ""
	}
	saved.Links[0].SpecMode = ""
	saved.Links[0].Route = nil
	_, err = api.Put(context.Background(), control.ConfigUpdate{RouterVersion: 7, BaseRevision: got.Revision, Models: saved.Models, Providers: saved.Providers, Links: saved.Links, Groups: &saved.Groups})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := credentials.ReadRouter(path)
	if err != nil || kept.Groups[1].SpecMode != "max" || kept.Links[0].SpecMode != "min" || kept.Providers[0].Models[0].Spec == nil {
		t.Fatalf("omission lost identity: %+v err=%v", kept, err)
	}
	revision := runtime.Load().Revision()
	before, _ = os.ReadFile(path)
	h := control.NewConfigurationHandler(producer, "fake-control", "127.0.0.1:8788", switchForControl(d.router), api)
	for _, bad := range []string{"cycle", "mixed", "media", "decision"} {
		candidate := kept
		candidate.Groups = append([]routepolicy.Group(nil), kept.Groups...)
		candidate.Links = append([]credentials.RouterLink(nil), kept.Links...)
		candidate.Providers = append([]credentials.RouterProvider(nil), kept.Providers...)
		switch bad {
		case "cycle":
			candidate.Groups = append(candidate.Groups, routepolicy.Group{ID: "loop", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}})
		case "mixed":
			candidate.Links[0].Route = []routepolicy.Card{{Group: "parent"}, {Group: "alloc"}}
		case "media":
			candidate.Links[0].Body = map[string]json.RawMessage{"input": json.RawMessage(`[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/a.png"}]}]`)}
		case "decision":
			candidate.Providers[0].Protocol = "system-one"
		}
		raw, _ := json.Marshal(control.ConfigUpdate{RouterVersion: 7, BaseRevision: revision, Models: candidate.Models, Providers: candidate.Providers, Links: candidate.Links, Groups: &candidate.Groups})
		w := c2APIRequest(h, "PUT", "/api/v3/config", string(raw))
		if w.Code != 400 {
			t.Fatalf("%s status=%d body=%s", bad, w.Code, w.Body)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) || runtime.Load().Revision() != revision {
			t.Fatalf("%s changed bytes/revision", bad)
		}
		if w := c2APIRequest(h, "GET", "/api/v3/config", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"spec_mode":"min"`) {
			t.Fatalf("GET after rejection=%d %s", w.Code, w.Body)
		}
		if bad != "cycle" {
			_, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: "2026-11-16T12:00:00Z", Subject: control.PreviewSubject{Route: ptrString("build")}, Draft: control.RoutingDraft{Links: candidate.Links, Groups: &candidate.Groups}})
			if err == nil && bad != "decision" {
				t.Fatalf("preview accepted %s", bad)
			}
		}
	}
}
