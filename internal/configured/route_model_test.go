package configured

import (
	"sluice/internal/credentials"
	"testing"
)

func TestBoundRouteUsesSelectedProviderAndPublicModel(t *testing.T) {
	in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	for _, id := range []string{"a", "b", "outside"} {
		in.Providers = append(in.Providers, ProviderSpec{ID: id, Name: id, API: "openai-compatible", BaseURL: "https://fake.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "FAKE_KEY"}, Models: map[string]ModelSpec{"m1": {WireModel: "wire-one", Limit: Limit{100, 10}}, "m2": {WireModel: "wire-two", Limit: Limit{200, 20}}, "outside": {Limit: Limit{100, 10}}}})
	}
	in.Endpoints = []EndpointSpec{{ID: "build", Model: "m2", Models: []string{"m1", "m2"}, Providers: []string{"a", "b"}, Default: "b", Upstreams: []Upstream{{Provider: "b", Model: "m2"}}, Limit: Limit{100, 10}}}
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	route, err := g.RouteModel("build", "a", "m1")
	if err != nil || route.ModelID != "m1" || route.UpstreamModel != "wire-one" || route.Limit.Output != 10 {
		t.Fatalf("lost pinned route: %+v %v", route, err)
	}
	for _, pair := range [][2]string{{"a", "outside"}, {"missing", "m1"}} {
		if _, err := g.RouteModel("build", pair[0], pair[1]); err == nil {
			t.Fatal("accepted unselected provider/model")
		}
	}
	if _, err := g.RouteModel("build", "outside", "m1"); err != nil {
		t.Fatal("saved compatible provider rejected", err)
	}
	current, err := g.Route("build", "b")
	if err != nil || current.ModelID != "m2" {
		t.Fatal("current route lacks public model")
	}
}
