package configured

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func TestViewImmutableAndEmptyAccounts(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	in := GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", DefaultLimit: Limit{1000000, 384000},
		Providers: []ProviderSpec{{ID: "openrouter", Name: "OpenRouter", API: "openai-compatible", BaseURL: "http://127.0.0.1:19001/v1", Headers: map[string]string{"X-Test": "original"}, Body: map[string]json.RawMessage{"free": json.RawMessage(`{"a":1}`)}, Models: map[string]ModelSpec{model: {WireModel: "deepseek/" + model, Limit: Limit{1048576, 943718}, Body: map[string]json.RawMessage{"temperature": json.RawMessage(`0.5`)}}}}},
		Endpoints: []EndpointSpec{{ID: "main", Model: model, Body: map[string]json.RawMessage{"free": json.RawMessage(`{"endpoint":true}`)}}}}
	accounts := []AccountMetadata{{ID: "z-first", Provider: "openrouter", AuthType: "env", Credential: credentials.Ref{Kind: "env", Env: "VIEW_SENTINEL"}, OpenRouterQuantizations: []string{"fp8"}}, {ID: "a-second", Provider: "openrouter", AuthType: "env", Credential: credentials.Ref{Kind: "env", Env: "VIEW_SENTINEL"}}}
	v, err := CompileView(in, accounts, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	before, err := v.Graph().Route("main", "z-first")
	if err != nil || before.UpstreamModel != "deepseek/"+model {
		t.Fatal(before, err)
	}
	// CompileGraph must not insert WireModel defaults into a caller's model map.
	if _, err := CompileGraph(GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, Providers: []ProviderSpec{{ID: "p", Name: "P", API: "openai-compatible", BaseURL: "http://127.0.0.1:19001/v1", Credential: accounts[0].Credential, Models: in.Providers[0].Models}}, Endpoints: []EndpointSpec{{ID: "main", Default: "p", Upstreams: []Upstream{{Provider: "p", Model: model}}}}}); err != nil {
		t.Fatal(err)
	}
	in.Providers[0].Headers["X-Test"] = "changed"
	in.Providers[0].Body["free"][0] = '!'
	in.Providers[0].Models[model].Body["temperature"][0] = '!'
	in.Endpoints[0].Body["free"][0] = '!'
	accounts[0].OpenRouterQuantizations[0] = "fp16"
	for _, p := range v.Graph().Providers() {
		p.Headers["X-Test"] = "changed"
		p.Body["free"][0] = '!'
		p.Models[model].Body["temperature"][0] = '!'
	}
	out := v.Accounts()
	out[0].OpenRouterQuantizations[0] = "int8"
	after, _ := v.Graph().Route("main", "z-first")
	if !reflect.DeepEqual(before, after) || v.Accounts()[0].OpenRouterQuantizations[0] != "fp8" || v.Accounts()[1].OpenRouterQuantizations != nil {
		t.Fatal("view ownership lost")
	}
	ep, _ := v.Graph().Endpoint("main")
	if ep.Default != "z-first" || ep.ID != "main" || ep.Limit != (Limit{1000000, 384000}) || ep.Upstreams[0].Provider != "z-first" || ep.Upstreams[1].Provider != "a-second" {
		t.Fatal(ep)
	}
	for _, count := range []int{0, 1, 2} {
		fresh := GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, DefaultLimit: in.DefaultLimit, Providers: v.Graph().Providers(), Endpoints: []EndpointSpec{{ID: "main", Model: model}}}
		fresh.Providers[0].ID = "openrouter"
		fresh.Providers = fresh.Providers[:1]
		view, err := CompileView(fresh, v.Accounts()[:count], strings.Repeat("b", 64))
		if err != nil {
			t.Fatal(err)
		}
		e, _ := view.Graph().Endpoint("main")
		if e.Limit != (Limit{1000000, 384000}) || len(e.Upstreams) != count || count == 0 && e.Default != "" {
			t.Fatal(e)
		}
		if count == 0 {
			if _, err := view.Graph().Route("main", ""); err == nil {
				t.Fatal("invented empty account route")
			}
		}
	}
	t.Run("compile does not mutate input models", func(t *testing.T) {
		in := routingFixture()
		if in.Providers[0].Models["deepseek/a"].WireModel != "" {
			t.Fatal("invalid setup")
		}
		if _, err := CompileGraph(in); err != nil {
			t.Fatal(err)
		}
		if in.Providers[0].Models["deepseek/a"].WireModel != "" {
			t.Fatal("compiler mutated caller-owned model map")
		}
	})
	t.Run("empty custom quantization is not default", func(t *testing.T) {
		fresh := GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, DefaultLimit: in.DefaultLimit, Providers: v.Graph().Providers(), Endpoints: []EndpointSpec{{ID: "main", Model: model}}}
		fresh.Providers[0].ID = "openrouter"
		fresh.Providers = fresh.Providers[:1]
		a := v.Accounts()[:1]
		a[0].OpenRouterQuantizations = []string{}
		if _, err := CompileView(fresh, a, strings.Repeat("c", 64)); err == nil {
			t.Fatal("empty custom precision accepted as default")
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*GraphInput, *[]AccountMetadata)
	}{
		{"duplicate template", func(in *GraphInput, a *[]AccountMetadata) { in.Providers = append(in.Providers, in.Providers[0]) }},
		{"auth union disagrees with ref", func(in *GraphInput, a *[]AccountMetadata) { (*a)[0].AuthType = "api" }},
		{"precision belongs only to OpenRouter", func(in *GraphInput, a *[]AccountMetadata) {
			in.Providers[0].ID = "deepseek"
			(*a)[0].Provider = "deepseek"
		}},
		{"OpenCode ref outside its union", func(in *GraphInput, a *[]AccountMetadata) { (*a)[0].OpenCodeRef = "entry" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, DefaultLimit: in.DefaultLimit, Providers: v.Graph().Providers()[:1], Endpoints: []EndpointSpec{{ID: "main", Model: model}}}
			fresh.Providers[0].ID = "openrouter"
			a := v.Accounts()[:1]
			tc.edit(&fresh, &a)
			if _, err := CompileView(fresh, a, strings.Repeat("c", 64)); err == nil {
				t.Fatal("invalid metadata accepted")
			}
		})
	}
	t.Run("fixed declaration ignores caller minima", func(t *testing.T) {
		fresh := GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, DefaultLimit: Limit{1, 1}, Endpoints: []EndpointSpec{{ID: "main", Model: model}}}
		v, err := CompileView(fresh, nil, strings.Repeat("d", 64))
		if err != nil {
			t.Fatal(err)
		}
		ep, _ := v.Graph().Endpoint("main")
		if ep.Limit != (Limit{1000000, 384000}) {
			t.Fatal(ep.Limit)
		}
	})
}

func TestEndpointRawBodyStrictCompile(t *testing.T) {
	for _, value := range []json.RawMessage{json.RawMessage(`{"x":1,"x":2}`), json.RawMessage([]byte{'"', 0xff, '"'})} {
		in := routingFixture()
		in.Endpoints[0].Body = map[string]json.RawMessage{"free": value}
		if _, err := CompileGraph(in); err == nil {
			t.Fatal("unsafe raw JSON survived compile")
		}
	}
}
