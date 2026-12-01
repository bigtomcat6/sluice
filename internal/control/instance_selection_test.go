package control

import (
	"encoding/json"
	"testing"

	"sluice/internal/routepolicy"
)

// One provider may serve several real model instances. The published plan is
// ordered by attempt target, not by provider; the same rule applies to legacy
// provider-only items, which keep their old provider identity.
func TestValidSelectionRoutingDedupesByInstance(t *testing.T) {
	source := []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}
	for _, tc := range []struct {
		name string
		plan []routepolicy.PlanItem
		want bool
	}{
		{"same provider different models", []routepolicy.PlanItem{{Provider: "p", Model: "large", Source: source}, {Provider: "p", Model: "small", Source: source}}, true},
		{"same provider same model", []routepolicy.PlanItem{{Provider: "p", Model: "large", Source: source}, {Provider: "p", Model: "large", Source: source}}, false},
		{"legacy duplicate provider", []routepolicy.PlanItem{{Provider: "p", Source: source}, {Provider: "p", Source: source}}, false},
		{"legacy and instance are distinct identities", []routepolicy.PlanItem{{Provider: "p", Source: source}, {Provider: "p", Model: "large", Source: source}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routing := &SelectionRouting{
				Plan:           tc.plan,
				Attempts:       4,
				Primary:        RoutingPrimary{Provider: "p", By: "plan"},
				Unavailable:    []RoutingUnavailable{},
				ScheduleErrors: []routepolicy.ScheduleError{},
			}
			if got := ValidSelectionRouting(routing); got != tc.want {
				t.Fatalf("ValidSelectionRouting = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDecodeSnapshotAcceptsSameProviderDifferentInstances(t *testing.T) {
	source := []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}
	for _, tc := range []struct {
		name string
		plan []routepolicy.PlanItem
		want bool
	}{
		{"same provider different models", []routepolicy.PlanItem{{Provider: "a", Model: "large", Source: source}, {Provider: "a", Model: "small", Source: source}}, true},
		{"legacy duplicate provider", []routepolicy.PlanItem{{Provider: "a", Source: source}, {Provider: "a", Source: source}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := staticSnapshot()
			s.Selections[0].Current = "a"
			s.Selections[0].Routing = &SelectionRouting{
				Plan:           tc.plan,
				Attempts:       4,
				Primary:        RoutingPrimary{Provider: "a", By: "plan"},
				Unavailable:    []RoutingUnavailable{},
				ScheduleErrors: []routepolicy.ScheduleError{},
			}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeSnapshot(raw, s.CoreBuild)
			if tc.want {
				if err != nil || len(got.Selections[0].Routing.Plan) != 2 || got.Selections[0].Routing.Plan[1].Model != "small" {
					t.Fatalf("decode = %+v, err = %v", got.Selections[0].Routing, err)
				}
				return
			}
			if err == nil {
				t.Fatal("legacy provider duplicate was accepted")
			}
		})
	}
}
