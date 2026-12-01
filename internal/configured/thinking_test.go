package configured

import (
	"encoding/json"
	"testing"

	"sluice/internal/credentials"
)

func TestThinkingRoutePriorityPinnedModelAndImmutableGraph(t *testing.T) {
	in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	p := ProviderSpec{ID: "p", Name: "p", API: "openai-compatible", BaseURL: "http://127.0.0.1:9999/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "FAKE"}, Models: map[string]ModelSpec{"m1": {Limit: Limit{100, 10}}, "m2": {Limit: Limit{100, 10}}}}
	m := p.Models["m1"]
	_ = json.Unmarshal([]byte(`{"Thinking":"high"}`), &m)
	p.Models["m1"] = m
	in.Providers = []ProviderSpec{p}
	ep := EndpointSpec{ID: "build", Model: "m2", Models: []string{"m1", "m2"}, Providers: []string{"p"}, Default: "p", Upstreams: []Upstream{{Provider: "p", Model: "m2"}}, Limit: Limit{100, 10}}
	_ = json.Unmarshal([]byte(`{"Thinking":{"m2":"off"}}`), &ep)
	in.Endpoints = []EndpointSpec{ep}
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	check := func(g *Graph, model, want string) {
		t.Helper()
		r, err := g.RouteModel("build", "p", model)
		b, _ := json.Marshal(r)
		var projection map[string]any
		_ = json.Unmarshal(b, &projection)
		if err != nil || projection["Thinking"] != want {
			t.Fatalf("%s: thinking=%v want %s (%v)", model, projection["Thinking"], want, err)
		}
	}
	check(g, "m1", "high") // Not the link's currently selected m2/off.
	check(g, "m2", "off")
	_ = json.Unmarshal([]byte(`{"Thinking":{"m1":"follow","m2":"max"}}`), &in.Endpoints[0])
	check(g, "m1", "high")
	check(g, "m2", "off")
	changed, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	check(changed, "m1", "follow")
	check(changed, "m2", "max")
	if changed.PrivateRevision() == g.PrivateRevision() {
		t.Fatal("local thinking missing from revision")
	}
	copy, _ := changed.Endpoint("build")
	_ = json.Unmarshal([]byte(`{"Thinking":{"m1":"off"}}`), &copy)
	check(changed, "m1", "follow")
	providers := changed.Providers()
	m = providers[0].Models["m1"]
	_ = json.Unmarshal([]byte(`{"Thinking":"low"}`), &m)
	providers[0].Models["m1"] = m
	in.Providers = providers
	global, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	if global.PrivateRevision() == changed.PrivateRevision() {
		t.Fatal("global thinking missing from revision")
	}
	_ = json.Unmarshal([]byte(`{"Thinking":null}`), &in.Endpoints[0])
	global, err = CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	check(global, "m1", "low")
	check(global, "m2", "follow")
}
