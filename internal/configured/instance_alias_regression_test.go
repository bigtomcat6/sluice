package configured

import (
	"testing"

	"sluice/internal/routepolicy"
)

// Same values/order as the GUI alias regression matrix.
func TestInstanceAliasPublishedFirstRepresentative(t *testing.T) {
	for _, mode := range []routepolicy.SpecMode{routepolicy.SpecModeMin, routepolicy.SpecModeMax} {
		for _, shape := range []string{"flat", "nested", "branches"} {
			t.Run(string(mode)+"/"+shape, func(t *testing.T) {
				in := instanceFixture()
				first, later := Limit{10000, 500}, Limit{4000, 100}
				if mode == routepolicy.SpecModeMax {
					first, later = later, first
				}
				in.Providers[0].Models = map[string]ModelSpec{
					"big":   {Limit: first, Spec: &InstanceSpec{Limit: first}},
					"small": {WireModel: "big", Limit: later, Spec: &InstanceSpec{Limit: later}},
				}
				cards := []routepolicy.Card{{Provider: "a", Model: "big"}, {Provider: "a", Model: "small"}}
				child := routepolicy.Group{ID: "child", Kind: routepolicy.KindFailover, SpecMode: mode, Members: cards}
				if shape == "branches" {
					child = routepolicy.Group{ID: "child", Kind: routepolicy.KindRules, SpecMode: mode, Rules: []routepolicy.Rule{{ID: "r1", If: "always", Then: cards[0]}}, Else: &cards[1]}
				}
				in.Policy.Groups = []routepolicy.Group{child, {ID: "parent", Kind: routepolicy.KindFailover, SpecMode: mode, Members: []routepolicy.Card{{Group: "child"}}}}
				in.Endpoints = []EndpointSpec{{ID: "route", Model: "big", Models: []string{"big", "small"}, Limit: first, SpecMode: mode, Attempts: 2, Route: cards}}
				if shape != "flat" {
					in.Endpoints[0].Route = []routepolicy.Card{{Group: "parent"}}
				}
				g, err := CompileGraph(in)
				if err != nil {
					t.Fatal(err)
				}
				ep, _ := g.Endpoint("route")
				if ep.Limit != first {
					t.Fatalf("published=%+v want=%+v", ep.Limit, first)
				}
			})
		}
	}
}
