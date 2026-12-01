package configured

import "testing"

func TestModelCompatibleGraphIgnoresLegacyMembership(t *testing.T) {
	in := routingFixture()
	in.Schema4 = true
	in.Providers[0].Models = map[string]ModelSpec{"m": {Limit: Limit{1000, 100}}, "old": {Limit: Limit{1000, 100}}}
	in.Providers[1].Models = map[string]ModelSpec{"m": {Limit: Limit{1000, 100}}, "old": {Limit: Limit{1000, 100}}}
	in.Endpoints = []EndpointSpec{{ID: "build", Model: "m", Models: []string{"m", "old"}, Providers: []string{"a"}, Default: "a", Upstreams: []Upstream{{"a", "m"}}, Limit: Limit{1000, 100}}}
	g := mustGraph(t, in)
	if _, err := g.Route("build", "b"); err != nil {
		t.Fatal("compatible manual target hidden", err)
	}
	if _, err := g.RouteModel("build", "b", "old"); err != nil {
		t.Fatal("compatible continuation rejected", err)
	}
	delete(in.Providers[1].Models, "old")
	g = mustGraph(t, in)
	if _, err := g.RouteModel("build", "b", "old"); err == nil {
		t.Fatal("removed provider model retained")
	}
}
