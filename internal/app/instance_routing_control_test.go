package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// instanceControlFixture publishes one explicit v7 instance route and returns
// the control API built from the same immutable view the data plane serves.
func instanceControlFixture(t *testing.T) (control.ConfigurationAPI, *control.ConfigDocument, *session.Runtime, *Dispatcher, string) {
	t.Helper()
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	other := doc.Providers[0]
	other.ID = "other"
	other.Name = "Other"
	specLarge := credentials.RouterInstanceSpec{ContextLimit: 2000, OutputLimit: 400, Tools: true}
	specSmall := credentials.RouterInstanceSpec{ContextLimit: 800, OutputLimit: 120}
	specOtherSmall := credentials.RouterInstanceSpec{ContextLimit: 1600, OutputLimit: 320, Tools: true}
	doc.Providers[0].Models[0].Spec = &specLarge
	doc.Providers[0].Models[1].Spec = &specSmall
	other.Models = []credentials.RouterProviderModel{{Model: "small", Upstream: "vendor/other-small", Spec: &specOtherSmall}}
	doc.Providers = append(doc.Providers, other)
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "other", Model: "small"}}
	doc.Links[0].Attempts = 4
	doc.Links = append(doc.Links, credentials.RouterLink{ID: "legacy", Model: "large", Models: []string{"large", "small"}, Route: []routepolicy.Card{{Provider: "fake"}}, Attempts: 2})
	schedules := []routepolicy.Schedule{}
	groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMax, Members: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "other", Model: "small"}}}}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &schedules, Groups: &groups}); err != nil {
		t.Fatalf("put instance config: %v", err)
	}
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)
	got, err := api.Get(context.Background())
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	return api, &got, runtime, d, path
}

func TestConfigGetProjectsInstanceSpecModeAndVersion(t *testing.T) {
	_, doc, _, _, _ := instanceControlFixture(t)
	if doc.RouterVersion != credentials.RouterVersionInstances {
		t.Fatalf("router_version = %d", doc.RouterVersion)
	}
	if len(doc.Providers) != 2 || doc.Providers[0].Models[0].Spec == nil {
		t.Fatalf("provider spec missing: %+v", doc.Providers)
	}
	if got := *doc.Providers[0].Models[0].Spec; got.ContextLimit != 2000 || got.OutputLimit != 400 || !got.Tools {
		t.Fatalf("spec = %+v", got)
	}
	if len(doc.Links) != 2 || doc.Links[0].ID != "build" || doc.Links[0].SpecMode != routepolicy.SpecModeMin || len(doc.Links[0].Route) != 2 || doc.Links[0].Route[1].Model != "small" {
		t.Fatalf("link mode/cards = %+v", doc.Links)
	}
	if doc.Links[1].ID != "legacy" || doc.Links[1].SpecMode != routepolicy.SpecModeLegacy {
		t.Fatalf("legacy link mode changed: %+v", doc.Links[1])
	}
}

func TestPublishedInstanceLimitComesFromRealLeaves(t *testing.T) {
	_, _, runtime, _, _ := instanceControlFixture(t)
	ep, ok := runtime.Load().Graph().Endpoint("build")
	if !ok || ep.SpecMode != routepolicy.SpecModeMin || ep.Limit.Context != 1600 || ep.Limit.Output != 320 {
		t.Fatalf("published endpoint = %+v", ep)
	}
	legacy, _ := runtime.Load().Graph().Endpoint("legacy")
	if legacy.SpecMode != routepolicy.SpecModeLegacy || legacy.Limit.Context != 500 || legacy.Limit.Output != 100 {
		t.Fatalf("legacy endpoint declaration changed: %+v", legacy)
	}
}

func TestModelsEndpointPublishesInstanceAggregate(t *testing.T) {
	_, _, runtime, d, _ := instanceControlFixture(t)
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests), telemetryDegraded: d.queue.TelemetryDegraded}
	w := configuredRequest(h, "GET", "/v1/models", testDataTokenSentinel, "")
	if w.Code != http.StatusOK {
		t.Fatalf("models status = %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"id":"build"`) || !strings.Contains(body, `"context":1600`) || !strings.Contains(body, `"output":320`) {
		t.Fatalf("instance aggregate not published: %s", body)
	}
	if !strings.Contains(body, `"id":"legacy"`) || !strings.Contains(body, `"context":500`) {
		t.Fatalf("legacy declaration changed: %s", body)
	}
}

func TestConfigPutPreservesInstanceFieldsOnUnrelatedSave(t *testing.T) {
	api, doc, _, _, path := instanceControlFixture(t)
	current, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	providers := slices.Clone(current.Providers)
	providers[0].Name = "Renamed"
	for i := range providers {
		// The control wire omits the instance spec on an unrelated save.
		providers[i].Models = slices.Clone(providers[i].Models)
		for j := range providers[i].Models {
			providers[i].Models[j].Spec = nil
		}
	}
	links := slices.Clone(current.Links)
	for i := range links {
		// Omitted mode and route keep the saved instance semantics.
		links[i].SpecMode = routepolicy.SpecModeLegacy
		links[i].Route = nil
	}
	if _, err := api.Put(context.Background(), control.ConfigUpdate{RouterVersion: current.Version, BaseRevision: doc.Revision, Models: current.Models, Providers: providers, Links: links}); err != nil {
		t.Fatalf("put: %v", err)
	}
	saved, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != credentials.RouterVersionInstances || saved.Providers[0].Name != "Renamed" {
		t.Fatalf("saved document = %+v", saved)
	}
	if saved.Providers[0].Models[0].Spec == nil || saved.Providers[0].Models[0].Spec.ContextLimit != 2000 {
		t.Fatalf("spec was dropped: %+v", saved.Providers[0].Models[0])
	}
	if saved.Links[0].SpecMode != routepolicy.SpecModeMin || len(saved.Links[0].Route) != 2 || saved.Links[0].Route[1].Model != "small" {
		t.Fatalf("mode/cards were dropped: %+v", saved.Links[0])
	}
}

func TestRoutingPreviewInstancePlanAndModes(t *testing.T) {
	api, _, _, _, _ := instanceControlFixture(t)
	result, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At:      "2026-11-15T12:00:00Z",
		Subject: control.PreviewSubject{Route: ptrString("build")},
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if result.Route == nil || result.Route.SpecMode != routepolicy.SpecModeMin || len(result.Route.Order) != 2 {
		t.Fatalf("route preview = %+v", result.Route)
	}
	if result.Route.Order[0].Provider != "fake" || result.Route.Order[0].Model != "large" || result.Route.Order[1].Model != "small" {
		t.Fatalf("instance order = %+v", result.Route.Order)
	}
	if len(result.Route.Incompatible) != 0 {
		t.Fatalf("instance route reported legacy incompatibility: %+v", result.Route.Incompatible)
	}
	group, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At:      "2026-11-15T12:00:00Z",
		Subject: control.PreviewSubject{Group: ptrString("pool")},
	})
	if err != nil || group.Group == nil || group.Group.SpecMode != routepolicy.SpecModeMax || len(group.Group.Order) != 2 || group.Group.Order[1].Model != "small" {
		t.Fatalf("group preview = %+v err=%v", group.Group, err)
	}
}

func TestRoutingPreviewNewInstanceListDefaultsMin(t *testing.T) {
	api, _, _, _, _ := instanceControlFixture(t)
	result, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At: "2026-11-15T12:00:00Z",
		Draft: control.RoutingDraft{Links: []credentials.RouterLink{{
			ID: "fresh", Model: "large", Models: []string{"large", "small"},
			Route: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "other", Model: "small"}},
		}}},
		Subject: control.PreviewSubject{Route: ptrString("fresh")},
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if result.Route == nil || result.Route.SpecMode != routepolicy.SpecModeMin || len(result.Route.Order) != 2 || result.Route.Order[0].Model != "large" {
		t.Fatalf("new list preview = %+v", result.Route)
	}
}

func TestRoutingPreviewInstanceRouteRejectsLegacyPinAndImplicitConversion(t *testing.T) {
	api, _, _, _, _ := instanceControlFixture(t)
	_, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At:      "2026-11-15T12:00:00Z",
		Subject: control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("fake")},
	})
	configErr, ok := err.(*control.ConfigError)
	if !ok || configErr.Path != "subject.pin" {
		t.Fatalf("instance pin error = %v", err)
	}
	// An existing legacy list does not silently convert just because the draft
	// carries instance cards; the explicit mode is required.
	_, err = api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At: "2026-11-15T12:00:00Z",
		Draft: control.RoutingDraft{Links: []credentials.RouterLink{{
			ID: "legacy", Route: []routepolicy.Card{{Provider: "fake", Model: "large"}},
		}}},
		Subject: control.PreviewSubject{Route: ptrString("legacy")},
	})
	configErr, ok = err.(*control.ConfigError)
	if !ok || configErr.Status != 422 {
		t.Fatalf("implicit conversion error = %v", err)
	}
}
