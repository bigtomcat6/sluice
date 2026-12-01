package credentials

import (
	"encoding/json"
	"testing"

	"sluice/internal/routepolicy"
)

func TestModelCompatibleCandidateDropsLegacyFieldsAndWritesV5(t *testing.T) {
	d := failoverDoc()
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d.Links[0].Attempts = 2
	next, err := BuildRouterCandidate(d, d.Models, d.Providers, d.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Version int
		Links   []map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Version != RouterVersionCurrent || wire.Links[0]["providers"] != nil || wire.Links[0]["failover"] != nil || wire.Links[0]["target_group"] != nil {
		t.Fatalf("new document retained legacy fields: %s", raw)
	}
	if _, err := ParseRouter(raw); err != nil {
		t.Fatal("new format cannot round trip", err)
	}
}

func TestModelCompatibleRouteChecksEveryPlanItemForCurrentModel(t *testing.T) {
	d := failoverDoc()
	d.Models = append(d.Models, RouterModel{ID: "other", ContextLimit: 100, OutputLimit: 10})
	d.Providers[0].Models = append(d.Providers[0].Models, RouterProviderModel{Model: "other"})
	d.Providers[1].Models = append(d.Providers[1].Models, RouterProviderModel{Model: "other"})
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d.Links[0].Attempts = 2
	if _, err := BuildRouterCandidate(d, d.Models, d.Providers, d.Links, nil, nil, nil); err != nil {
		t.Fatalf("current model rejected: %v", err)
	}
	d.Providers[1].Models = d.Providers[1].Models[:1]
	d.Links[0].Models = append(d.Links[0].Models, "other")
	d.Links[0].Model = "other"
	if _, err := BuildRouterCandidate(d, d.Models, d.Providers, d.Links, nil, nil, nil); err == nil {
		t.Fatal("plan item that cannot serve the new model was accepted")
	}
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}}
	if _, err := BuildRouterCandidate(d, d.Models, d.Providers, d.Links, nil, nil, nil); err != nil {
		t.Fatalf("compatible plan for the new model rejected: %v", err)
	}
}
