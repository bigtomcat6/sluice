package configured

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func fixture() GraphInput {
	return GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []ProviderSpec{{ID: "p", Name: "Provider", API: "openai-compatible", BaseURL: "https://example.invalid/v1", Credential: credentials.Ref{Kind: "env", Env: "SYNTHETIC_KEY"}, Models: map[string]ModelSpec{"example/model:v1": {Limit: Limit{65536, 8192}}}}},
		Endpoints: []EndpointSpec{{ID: "plan", Default: "p", Upstreams: []Upstream{{"p", "example/model:v1"}}}}}
}

func TestCompileValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*GraphInput)
	}{
		{"provider id", func(i *GraphInput) { i.Providers[0].ID = strings.Repeat("a", 65) }},
		{"provider text", func(i *GraphInput) { i.Providers[0].Name = "bad\u0085" }},
		{"provider empty", func(i *GraphInput) { i.Providers[0].Name = "" }},
		{"provider ref", func(i *GraphInput) { i.Providers[0].Credential.Env = "bad-name" }},
		{"none credential", func(i *GraphInput) { i.Providers[0].Credential = credentials.Ref{Kind: "none"} }},
		{"loopback lookalike", func(i *GraphInput) { i.Providers[0].BaseURL = "http://localhost:8787/v1" }},
		{"model controls", func(i *GraphInput) {
			i.Providers[0].Models = map[string]ModelSpec{"bad\u007f": {Limit: Limit{65536, 8192}}}
		}},
		{"model utf8", func(i *GraphInput) { i.Providers[0].Models = map[string]ModelSpec{"\xff": {Limit: Limit{65536, 8192}}} }},
		{"model zero", func(i *GraphInput) { i.Providers[0].Models["example/model:v1"] = ModelSpec{Limit: Limit{65536, 0}} }},
		{"model order", func(i *GraphInput) { i.Providers[0].Models["example/model:v1"] = ModelSpec{Limit: Limit{65536, 65537}} }},
		{"missing provider", func(i *GraphInput) { i.Endpoints[0].Upstreams[0].Provider = "missing" }},
		{"missing model", func(i *GraphInput) { i.Endpoints[0].Upstreams[0].Model = "missing" }},
		{"upstream controls", func(i *GraphInput) {
			i.Providers[0].Models = map[string]ModelSpec{"bad\u009f": {Limit: Limit{65536, 8192}}}
		}},
		{"upstream length", func(i *GraphInput) {
			i.Providers[0].Models = map[string]ModelSpec{strings.Repeat("x", 257): {Limit: Limit{65536, 8192}}}
		}},
		{"duplicate upstream provider", func(i *GraphInput) {
			i.Endpoints[0].Upstreams = append(i.Endpoints[0].Upstreams, i.Endpoints[0].Upstreams[0])
		}},
		{"duplicate id", func(i *GraphInput) { i.Endpoints = append(i.Endpoints, i.Endpoints[0]) }},
		{"id shape", func(i *GraphInput) { i.Endpoints[0].ID = "Upper" }},
		{"id length", func(i *GraphInput) { i.Endpoints[0].ID = strings.Repeat("a", 33) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := fixture()
			tc.edit(&i)
			_, err := CompileGraph(i)
			var ce *Error
			if !errors.As(err, &ce) || ce.Code != "config_invalid_schema" || ce.Path == "" || ce.Reason == "" {
				t.Fatal("invalid graph accepted or missing field diagnostic", err)
			}
		})
	}
}

func TestDeclaredRouteRetainsUnselectedProvider(t *testing.T) {
	i := fixture()
	g := mustGraph(t, i)
	a, err := g.Route("plan", "p")
	if err != nil {
		t.Fatal(err)
	}
	p := i.Providers[0]
	p.ID, p.BaseURL = "other", "https://other.example.invalid/v1"
	i.Providers = append(i.Providers, p)
	i.Endpoints[0].Upstreams = append(i.Endpoints[0].Upstreams, Upstream{"other", "example/model:v1"})
	i.Endpoints[0].Default = "other"
	h := mustGraph(t, i)
	declared, err := h.Route("plan", "p")
	if err != nil || !reflect.DeepEqual(declared, a) {
		t.Fatal("default or path overwrote declaration", err)
	}
	declared.UpstreamModel = "mutated"
	again, err := h.Route("plan", "p")
	if err != nil || !reflect.DeepEqual(again, a) {
		t.Fatal("route mutation", err)
	}
}

func TestGraphCopiesAndSortsAllValues(t *testing.T) {
	i := fixture()
	p := i.Providers[0]
	p.ID = "z"
	i.Providers = append(i.Providers, p)
	g := mustGraph(t, i)
	i.Providers[0].Credential.Env = "mutated"
	i.Providers[0].Models["example/model:v1"] = ModelSpec{Limit: Limit{0, 0}}
	i.Endpoints[0].Default = "mutated"
	providers, endpoints := g.Providers(), g.Endpoints()
	providers[0].Credential.Env = "mutated"
	providers[0].Models["example/model:v1"] = ModelSpec{}
	endpoints[0].Upstreams[0].Provider = "mutated"
	endpoints[0].ID = "mutated"
	actual := g.Providers()
	ep, _ := g.Endpoint("plan")
	if len(actual) != 2 || actual[0].ID != "p" || actual[1].ID != "z" || actual[0].Credential.Env != "SYNTHETIC_KEY" || actual[0].Models["example/model:v1"].Limit.Output != 8192 || ep.ID != "plan" || ep.Default != "p" || ep.Upstreams[0].Provider != "p" {
		t.Fatal("values not isolated/sorted")
	}
}

func TestGraphRevisionNormalization(t *testing.T) {
	i := fixture()
	g := mustGraph(t, i)
	i.Providers[0].BaseURL = "https://EXAMPLE.invalid:443/v1/"
	h := mustGraph(t, i)
	if h.PrivateRevision() != g.PrivateRevision() {
		t.Fatal("normalization revision")
	}
	i.Providers[0].Credential.Env = "OTHER_KEY"
	h = mustGraph(t, i)
	if h.PrivateRevision() == g.PrivateRevision() || h.PublicRevision() != g.PublicRevision() {
		t.Fatal("reference revision privacy")
	}
	i.Providers[0].Name = "Changed provider"
	h = mustGraph(t, i)
	if h.PublicRevision() == g.PublicRevision() {
		t.Fatal("public metadata revision")
	}
}

func TestUnselectedProviderStillValidated(t *testing.T) {
	i := fixture()
	p := i.Providers[0]
	p.ID, p.BaseURL = "local", "https://[::1]/v1"
	i.Providers = append(i.Providers, p)
	mustGraph(t, i)
	i.Providers[1].BaseURL = "http://localhost:8787/v1"
	if _, err := CompileGraph(i); err == nil {
		t.Fatal("unselected provider escaped validation")
	}
}

func TestTextAndIDExactBounds(t *testing.T) {
	i := fixture()
	i.Providers[0].ID = strings.Repeat("p", 64)
	i.Endpoints[0].Default = i.Providers[0].ID
	i.Endpoints[0].Upstreams[0].Provider = i.Providers[0].ID
	i.Providers[0].Name = strings.Repeat("界", 85) + "a"
	mid := strings.Repeat("m", 256)
	i.Providers[0].Models = map[string]ModelSpec{mid: {Limit: Limit{65536, 8192}}}
	i.Endpoints[0].Upstreams[0].Model = mid
	i.Endpoints[0].ID = strings.Repeat("a", 32)
	mustGraph(t, i)
	i.Providers[0].Name += "a"
	if _, err := CompileGraph(i); err == nil {
		t.Fatal("text byte cap")
	}
}

func TestEndpointIdentityUsesStableIDNotPath(t *testing.T) {
	i := fixture()
	ep := i.Endpoints[0]
	ep.ID = "code"
	i.Endpoints = append(i.Endpoints, ep)
	g := mustGraph(t, i)
	a, _ := g.Route("plan", "p")
	b, _ := g.Route("code", "p")
	if a.EndpointID == b.EndpointID {
		t.Fatal("endpoint namespaces shared identity")
	}
	i.Endpoints[0].Default = "p"
	h := mustGraph(t, i)
	r, err := h.Route("plan", "p")
	if err != nil || !reflect.DeepEqual(r, a) || h.PublicRevision() != g.PublicRevision() {
		t.Fatal("stable identity changed", err)
	}
	if _, err := h.Route("missing", "p"); err == nil {
		t.Fatal("route fell back")
	}
}
