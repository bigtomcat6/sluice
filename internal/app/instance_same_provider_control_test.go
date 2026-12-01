package app

import (
	"context"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// A v7 route may list two real models of the same provider. The candidate
// snapshot used by the config write gate must accept that plan and publish both
// instance identities; the previous provider-only dedupe rejected the save with
// "candidate snapshot budget is unavailable".
func TestSameProviderModelsConfigPutAndSnapshotPlan(t *testing.T) {
	d, runtime, _, path, producer := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionInstances
	large := credentials.RouterInstanceSpec{ContextLimit: 1000, OutputLimit: 200, Tools: true}
	small := credentials.RouterInstanceSpec{ContextLimit: 500, OutputLimit: 100, Tools: true}
	for i := range doc.Providers[0].Models {
		switch doc.Providers[0].Models[i].Model {
		case "large":
			doc.Providers[0].Models[i].Spec = &large
		case "small":
			doc.Providers[0].Models[i].Spec = &small
		}
	}
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	doc.Links[0].Attempts = 2
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatalf("same-provider instance config PUT: %v", err)
	}
	plan, err := runtime.Load().Graph().Plan("build", time.Now())
	if err != nil || len(plan.Items) != 2 || plan.Items[0].Provider != "fake" || plan.Items[0].Model != "large" || plan.Items[1].Provider != "fake" || plan.Items[1].Model != "small" {
		t.Fatalf("published plan = %+v err=%v", plan, err)
	}
	snap := producer.routingStaticSnapshot(time.Now())
	if len(snap.Selections) != 1 || snap.Selections[0].Routing == nil || len(snap.Selections[0].Routing.Plan) != 2 {
		t.Fatalf("snapshot routing plan = %+v", snap.Selections)
	}
	if got := snap.Selections[0].Routing.Plan[1]; got.Provider != "fake" || got.Model != "small" {
		t.Fatalf("snapshot second instance = %+v", got)
	}
}
