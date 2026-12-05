package configured

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

func routingFixture() GraphInput {
	return GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []ProviderSpec{
			{ID: "a", Name: "A", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_A"}, Headers: map[string]string{"User-Agent": "custom {session} {other}"}, Body: map[string]json.RawMessage{"free": json.RawMessage(`{"model":"nested","array":[1,2]}`)}, Models: map[string]ModelSpec{"deepseek/a": {Limit: Limit{1000000, 393216}, Body: map[string]json.RawMessage{"free": json.RawMessage(`{"replacement":true}`)}}}},
			{ID: "b", Name: "B", API: "openai-compatible", BaseURL: "http://127.0.0.1:19002/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_B"}, ReasoningField: "reasoning", Models: map[string]ModelSpec{"deepseek-b": {Limit: Limit{262144, 32768}}}},
		}, Endpoints: []EndpointSpec{{ID: "deepseek", Default: "a", Upstreams: []Upstream{{"a", "deepseek/a"}, {"b", "deepseek-b"}}, Limit: Limit{1, 1}}},
	}
}

func mustGraph(t *testing.T, in GraphInput) *Graph {
	t.Helper()
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// Task 7 additively accepts a managed_local account reference: an absolute
// private accounts path plus a valid account ID, with no other credential
// fields. Credentials stay references; the compiler never resolves a key.
func TestHotManagedCredentialReference(t *testing.T) {
	accountsPath := filepath.Join(t.TempDir(), "accounts.json")
	good := credentials.Ref{Kind: credentials.KindManagedLocal, Path: accountsPath, ProviderID: "acct-a"}

	in := routingFixture()
	in.Providers[0].Credential = good
	if _, err := CompileGraph(in); err != nil {
		t.Fatalf("valid managed reference rejected: %v", err)
	}

	cases := []struct {
		name string
		edit func(*credentials.Ref)
	}{
		{"relative path", func(r *credentials.Ref) { r.Path = "accounts.json" }},
		{"empty path", func(r *credentials.Ref) { r.Path = "" }},
		{"device path", func(r *credentials.Ref) { r.Path = "/dev/null" }},
		{"empty id", func(r *credentials.Ref) { r.ProviderID = "" }},
		{"uppercase id", func(r *credentials.Ref) { r.ProviderID = "Acct" }},
		{"long id", func(r *credentials.Ref) { r.ProviderID = strings.Repeat("a", 65) }},
		{"stray env", func(r *credentials.Ref) { r.Env = "HOT_A" }},
		{"invalid utf8 path", func(r *credentials.Ref) { r.Path = string([]byte{'/', 't', 'm', 'p', '/', 0xff}) }},
		{"control path", func(r *credentials.Ref) { r.Path = "/tmp/key\x01" }},
		{"oversize path", func(r *credentials.Ref) { r.Path = "/" + strings.Repeat("a", 5000) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := routingFixture()
			ref := good
			tc.edit(&ref)
			in.Providers[0].Credential = ref
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != "providers.a.api_key" {
				t.Fatalf("want providers.a.api_key rejection, got %v", err)
			}
		})
	}
}

// Selected validation uses the selected model, not the external advertisement.
func TestHotSelectedRouteLimits(t *testing.T) {
	g := mustGraph(t, routingFixture())
	ep, _ := g.Endpoint("deepseek")
	if ep.Limit != (Limit{262144, 32768}) {
		t.Fatal("endpoint minimum changed", ep.Limit)
	}
	for _, tc := range []struct {
		provider string
		want     Limit
	}{{"a", Limit{1000000, 393216}}, {"b", Limit{262144, 32768}}} {
		r, err := g.Route("deepseek", tc.provider)
		if err != nil || r.Limit != tc.want {
			t.Fatalf("selected %s: limit=%v want=%v err=%v", tc.provider, r.Limit, tc.want, err)
		}
	}
}

func TestC1DeclarationGraphOrder(t *testing.T) {
	in := routingFixture()
	in.Schema4 = true
	in.Providers[0], in.Providers[1] = in.Providers[1], in.Providers[0]
	in.Endpoints[0].Models = []string{"deepseek/a", "deepseek-b"}
	in.Endpoints[0].Model = "deepseek/a"
	in.Endpoints[0].Limit = Limit{100, 10}
	ep := in.Endpoints[0]
	ep.ID = "aaa"
	in.Endpoints = append(in.Endpoints, ep)
	g := mustGraph(t, in)
	if g.Providers()[0].ID != "b" || g.Endpoints()[0].ID != "deepseek" {
		t.Fatal("declaration order was sorted away")
	}
	if got, _ := g.Endpoint("deepseek"); got.Limit != (Limit{100, 10}) {
		t.Fatal(got.Limit)
	}
}

// Reject malformed direct inputs too: callers need not arrive via TOML.
func TestHotGraphValidation(t *testing.T) {
	cases := []struct {
		name, path string
		edit       func(*GraphInput)
	}{
		{"providers empty", "endpoints.deepseek.upstreams[0].provider", func(i *GraphInput) { i.Providers = nil }},
		{"endpoints empty", "endpoints", func(i *GraphInput) { i.Endpoints = nil }},
		{"provider duplicate", "providers.a", func(i *GraphInput) { i.Providers = append(i.Providers, i.Providers[0]) }},
		{"provider ID", "providers.A", func(i *GraphInput) { i.Providers[0].ID = "A" }},
		{"name empty", "providers.a.name", func(i *GraphInput) { i.Providers[0].Name = "" }},
		{"api", "providers.a.api", func(i *GraphInput) { i.Providers[0].API = "unsupported" }},
		{"models empty", "providers.a.models", func(i *GraphInput) { i.Providers[0].Models = nil }},
		{"bad ref", "providers.a.api_key", func(i *GraphInput) { i.Providers[0].Credential.Env = "bad-name" }},
		{"extraneous ref", "providers.a.api_key", func(i *GraphInput) { i.Providers[0].Credential.Path = "/portable/key" }},
		{"model empty", "providers.a.models", func(i *GraphInput) { i.Providers[0].Models = map[string]ModelSpec{"": {Limit: Limit{1, 1}}} }},
		{"endpoint duplicate", "endpoints.deepseek", func(i *GraphInput) { i.Endpoints = append(i.Endpoints, i.Endpoints[0]) }},
		{"id shape", "endpoints.Upper", func(i *GraphInput) { i.Endpoints[0].ID = "Upper" }},
		{"missing provider index", "endpoints.deepseek.upstreams[1].provider", func(i *GraphInput) { i.Endpoints[0].Upstreams[1].Provider = "missing" }},
		{"missing model index", "endpoints.deepseek.upstreams[1].model", func(i *GraphInput) { i.Endpoints[0].Upstreams[1].Model = "missing" }},
		{"duplicate provider index", "endpoints.deepseek.upstreams[1].provider", func(i *GraphInput) { i.Endpoints[0].Upstreams[1] = i.Endpoints[0].Upstreams[0] }},
		{"empty upstreams", "endpoints.deepseek.default", func(i *GraphInput) { i.Endpoints[0].Upstreams = nil }},
		{"default empty", "endpoints.deepseek.default", func(i *GraphInput) { i.Endpoints[0].Default = "" }},
		{"default outside", "endpoints.deepseek.default", func(i *GraphInput) { i.Endpoints[0].Default = "other" }},
		{"raw JSON invalid", "providers.a.body.free", func(i *GraphInput) { i.Providers[0].Body["free"] = json.RawMessage(`NaN`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := routingFixture()
			tc.edit(&in)
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != tc.path || ce.Reason == "" {
				t.Fatalf("want field %s got %v", tc.path, err)
			}
		})
	}
	for _, id := range []string{"v1", "healthz", "api", "control"} {
		t.Run(id, func(t *testing.T) {
			in := routingFixture()
			in.Endpoints[0].ID = id
			mustGraph(t, in)
		})
	}
	for _, tc := range []struct{ id, path string }{
		{strings.Repeat("m", 257), "providers.a.models." + strings.Repeat("m", 257)},
		{"非ASCII", `providers.a.models."\u975eASCII"`},
		{"bad\x7f", `providers.a.models."bad\x7f"`},
		{"bad\x1f", `providers.a.models."bad\x1f"`},
	} {
		t.Run(fmt.Sprintf("model %q", tc.id), func(t *testing.T) {
			in := routingFixture()
			in.Providers[0].Models = map[string]ModelSpec{tc.id: {Limit: Limit{1, 1}}}
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != tc.path || ce.Reason == "" {
				t.Fatal("invalid model ID accepted or unsafe/inaccurate path", err)
			}
		})
	}
	in := routingFixture()
	id := strings.Repeat("m", 256)
	in.Providers[0].Models = map[string]ModelSpec{id: {Limit: Limit{1 << 40, 1 << 35}}}
	in.Endpoints[0].Upstreams[0].Model = id
	g := mustGraph(t, in)
	r, err := g.Route("deepseek", "a")
	if err != nil || r.UpstreamModel != id || r.Limit != (Limit{1 << 40, 1 << 35}) {
		t.Fatal("ASCII bound or uncapped selected model limit", r, err)
	}
	if ep, _ := g.Endpoint("deepseek"); ep.Limit != (Limit{262144, 32768}) {
		t.Fatal("endpoint minimum", ep.Limit)
	}
}

func TestHotGraphDiagnosticModelPaths(t *testing.T) {
	for _, tc := range []struct{ id, path string }{
		{"v4.1-flash", `providers.b.models."v4.1-flash".limit.context`},
		{"vendor/model", `providers.b.models."vendor/model".limit.context`},
		{"model with space", `providers.b.models."model with space".limit.context`},
		{"m_4-1", "providers.b.models.m_4-1.limit.context"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			in := routingFixture()
			in.Providers[1].Models = map[string]ModelSpec{tc.id: {Limit: Limit{0, 1}}}
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != tc.path || ce.Reason != "must be a positive integer" {
				t.Fatalf("want limit error at %s, got %v", tc.path, err)
			}
		})
	}
}

// Body/header keys remain unrestricted by diagnosis formatting; quoted paths
// must distinguish their fields and must never emit raw controls or Unicode.
func TestHotGraphDiagnosticKeyPaths(t *testing.T) {
	for _, tc := range []struct{ key, bodyPath, headerPath string }{
		{"odd.key", `providers.a.body."odd.key"`, `providers.a.headers."odd.key"`},
		{"slash/key", `providers.a.body."slash/key"`, `providers.a.headers."slash/key"`},
		{"space key", `providers.a.body."space key"`, `providers.a.headers."space key"`},
		{"quote\"slash\\", `providers.a.body."quote\"slash\\"`, `providers.a.headers."quote\"slash\\"`},
		{"非ASCII", `providers.a.body."\u975eASCII"`, `providers.a.headers."\u975eASCII"`},
		{"bad\n\r\x00\x1f\x7f", `providers.a.body."bad\n\r\x00\x1f\x7f"`, `providers.a.headers."bad\n\r\x00\x1f\x7f"`},
		{"", `providers.a.body.""`, `providers.a.headers.""`},
		{"0_key-", "providers.a.body.0_key-", "providers.a.headers.0_key-"},
	} {
		t.Run(fmt.Sprintf("%q", tc.key), func(t *testing.T) {
			for _, level := range []string{"body", "headers"} {
				t.Run(level, func(t *testing.T) {
					in, path := routingFixture(), tc.bodyPath
					if level == "body" {
						in.Providers[0].Body = map[string]json.RawMessage{tc.key: json.RawMessage(`NaN`)}
					} else {
						in.Providers[0].Headers = map[string]string{tc.key: "bad\nvalue"}
						path = tc.headerPath
					}
					_, err := CompileGraph(in)
					var ce *Error
					if !errors.As(err, &ce) || ce.Path != path || ce.Reason == "" {
						t.Fatalf("want field error at %s, got %v", path, err)
					}
					if strings.ContainsAny(err.Error(), "\r\n\x00\x1f\x7f") || strings.Contains(err.Error(), "非ASCII") {
						t.Fatal("unsafe field path", err)
					}
				})
			}
		})
	}
}

func TestHotHeadersAndProtectedBody(t *testing.T) {
	for _, key := range []string{"Authorization", "Host", "Content-Type", "Content-Length", "Accept", "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade", "Proxy-Connection", "Accept-Encoding"} {
		for _, spelling := range []string{key, strings.ToLower(key), strings.ToUpper(key)} {
			t.Run(spelling, func(t *testing.T) {
				in := routingFixture()
				in.Providers[0].Headers = map[string]string{spelling: "synthetic-secret-sentinel"}
				_, err := CompileGraph(in)
				var ce *Error
				if !errors.As(err, &ce) || ce.Path != "providers.a.headers."+spelling || strings.Contains(err.Error(), "synthetic-secret-sentinel") {
					t.Fatal("managed header", err)
				}
			})
		}
	}
	for _, tc := range []struct{ name, value string }{{"bad name", "value"}, {"bad:name", "value"}, {"bad\rname", "value"}, {"X-Test", "bad\r"}, {"X-Test", "bad\n"}, {"X-Test", "bad\x00"}, {"X-Test", "bad\x1f"}, {"X-Test", "bad\x7f"}} {
		t.Run(fmt.Sprintf("%q/%q", tc.name, tc.value), func(t *testing.T) {
			in := routingFixture()
			in.Providers[0].Headers = map[string]string{tc.name: tc.value}
			if _, err := CompileGraph(in); err == nil || strings.ContainsAny(err.Error(), "\r\n\x00") {
				t.Fatal("header injection", err)
			}
		})
	}
	in := routingFixture()
	in.Providers[0].Headers = map[string]string{"X-Test": "1", "x-test": "2"}
	if _, err := CompileGraph(in); err == nil {
		t.Fatal("case duplicate accepted")
	}
	for _, level := range []string{"provider", "model"} {
		for _, key := range []string{"model", "messages", "stream"} {
			t.Run(level+"/"+key, func(t *testing.T) {
				in := routingFixture()
				if level == "provider" {
					in.Providers[0].Body[key] = json.RawMessage(`true`)
				} else {
					in.Providers[0].Models["deepseek/a"].Body[key] = json.RawMessage(`true`)
				}
				if _, err := CompileGraph(in); err == nil {
					t.Fatal("protected body key accepted")
				}
			})
		}
	}
	// n is the single-choice exception (spec §6.5): config may only pin it to 1.
	for _, level := range []string{"provider", "model"} {
		for _, tc := range []struct {
			raw string
			ok  bool
		}{{`1`, true}, {`2`, false}, {`0`, false}, {`-1`, false}, {`1.5`, false}, {`1.0`, false}, {`"1"`, false}, {`null`, false}, {`[1]`, false}} {
			t.Run(level+"/n="+tc.raw, func(t *testing.T) {
				in := routingFixture()
				path := "providers.a.body.n"
				if level == "provider" {
					in.Providers[0].Body["n"] = json.RawMessage(tc.raw)
				} else {
					in.Providers[0].Models["deepseek/a"].Body["n"] = json.RawMessage(tc.raw)
					path = `providers.a.models."deepseek/a".body.n`
				}
				_, err := CompileGraph(in)
				var ce *Error
				if tc.ok != (err == nil) || !tc.ok && (!errors.As(err, &ce) || ce.Path != path) {
					t.Fatal("body n", err)
				}
			})
		}
		in := routingFixture()
		in.Providers[0].Body["free"] = json.RawMessage(`{"n":2}`)
		if _, err := CompileGraph(in); err != nil {
			t.Fatal("nested n must stay free", err)
		}
	}
	g := mustGraph(t, routingFixture())
	r, err := g.Route("deepseek", "a")
	if err != nil || r.Headers["User-Agent"] != "custom {session} {other}" || string(r.ProviderBody["free"]) != `{"model":"nested","array":[1,2]}` {
		t.Fatal("literal headers/nested body lost", r, err)
	}
}

// Each public boundary must isolate maps, nested models and RawMessage bytes.
func TestHotGraphDeepIsolation(t *testing.T) {
	in := routingFixture()
	g := mustGraph(t, in)
	want := Route{
		ModelID:    "deepseek/a",
		Thinking:   "follow",
		EndpointID: "deepseek", ProviderID: "a", UpstreamModel: "deepseek/a",
		API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", ReasoningField: "reasoning_content",
		Credential:          credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_A"},
		Headers:             map[string]string{"User-Agent": "custom {session} {other}"},
		ProviderBody:        map[string]json.RawMessage{"free": json.RawMessage(`{"model":"nested","array":[1,2]}`)},
		ModelBody:           map[string]json.RawMessage{"free": json.RawMessage(`{"replacement":true}`)},
		Limit:             Limit{1000000, 393216},
		Capabilities:      &InstanceSpec{Limit: Limit{1000000, 393216}, Tools: true},
		PreferredProtocol: protocol.OpenAIChat,
	}
	initial, err := g.Route("deepseek", "a")
	if err != nil || !reflect.DeepEqual(initial, want) {
		t.Fatal("incorrect initial route", initial, err)
	}
	private, public := g.PrivateRevision(), g.PublicRevision()
	mutateProvider := func(p ProviderSpec) {
		p.Headers["User-Agent"] = "mutated"
		p.Body["free"][0] = '!'
		p.Models["deepseek/a"].Body["free"][0] = '!'
		delete(p.Models, "deepseek/a")
	}
	mutateProvider(in.Providers[0])
	in.Endpoints[0].Upstreams[0].Model = "mutated"
	in.Providers[0].Name = "mutated"
	p, ok := g.Provider("a")
	if !ok {
		t.Fatal("provider missing")
	}
	mutateProvider(p)
	ps := g.Providers()
	if len(ps) != 2 || ps[0].ID != "a" || ps[1].ID != "b" {
		t.Fatal("providers not sorted")
	}
	mutateProvider(ps[0])
	ps[1] = ProviderSpec{}
	ep, ok := g.Endpoint("deepseek")
	if !ok || ep.Limit != (Limit{262144, 32768}) {
		t.Fatal("computed limit")
	}
	ep.Upstreams[0].Provider = "mutated"
	eps := g.Endpoints()
	eps[0].Upstreams[0].Model = "mutated"
	eps[0].ID = "mutated"
	r, _ := g.Route("deepseek", "a")
	r.Headers["User-Agent"] = "mutated"
	r.ProviderBody["free"][0] = '!'
	r.ModelBody["free"][0] = '!'
	r.Capabilities.Tools = false
	again, err := g.Route("deepseek", "a")
	if err != nil || !reflect.DeepEqual(again, want) || g.PrivateRevision() != private || g.PublicRevision() != public {
		t.Fatal("graph alias escaped", again, err)
	}
	if _, ok := g.Provider("missing"); ok {
		t.Fatal("missing provider")
	}
	if _, ok := g.Endpoint("missing"); ok {
		t.Fatal("missing endpoint")
	}
	for _, tc := range [][2]string{{"missing", "a"}, {"deepseek", "missing"}} {
		if _, err := g.Route(tc[0], tc[1]); err == nil {
			t.Fatal("route fallback")
		}
	}
	in = routingFixture()
	p = in.Providers[0]
	p.ID = "unlisted"
	in.Providers = append(in.Providers, p)
	g = mustGraph(t, in)
	if _, err := g.Route("deepseek", "unlisted"); err == nil {
		t.Fatal("undeclared provider route")
	}
}

func TestHotRevisionProjection(t *testing.T) {
	g := mustGraph(t, routingFixture())
	for _, tc := range []struct {
		name   string
		public bool
		edit   func(*GraphInput)
	}{
		{"reference", false, func(i *GraphInput) { i.Providers[0].Credential.Env = "OTHER" }},
		{"url", false, func(i *GraphInput) { i.Providers[0].BaseURL = "https://other.example.invalid/v1" }},
		{"headers", false, func(i *GraphInput) { i.Providers[0].Headers["User-Agent"] = "other" }},
		{"provider body", false, func(i *GraphInput) { i.Providers[0].Body["free"] = json.RawMessage(`42`) }},
		{"model body", false, func(i *GraphInput) { i.Providers[0].Models["deepseek/a"].Body["free"] = json.RawMessage(`42`) }},
		{"reasoning", false, func(i *GraphInput) { i.Providers[0].ReasoningField = "reasoning" }},
		{"amd display cap", false, func(i *GraphInput) { i.Providers[0].AmdDailyPtsLimit = 500 }},
		{"name", true, func(i *GraphInput) { i.Providers[0].Name = "Changed" }},
		{"id", true, func(i *GraphInput) { i.Endpoints[0].ID = "changed" }},
		{"default", true, func(i *GraphInput) { i.Endpoints[0].Default = "b" }},
		{"limit", true, func(i *GraphInput) {
			m := i.Providers[1].Models["deepseek-b"]
			m.Limit.Output = 123
			i.Providers[1].Models["deepseek-b"] = m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := routingFixture()
			tc.edit(&in)
			h := mustGraph(t, in)
			if h.PrivateRevision() == g.PrivateRevision() || (h.PublicRevision() != g.PublicRevision()) != tc.public {
				t.Fatal("incorrect revision projection")
			}
		})
	}
	in := routingFixture()
	in.Providers[0], in.Providers[1] = in.Providers[1], in.Providers[0]
	in.Providers[1].BaseURL = "https://A.example.invalid:443/v1/"
	h := mustGraph(t, in)
	if h.PrivateRevision() != g.PrivateRevision() || h.PublicRevision() != g.PublicRevision() {
		t.Fatal("input ordering or URL normalization")
	}
}

func TestHotPathRawRequestURI(t *testing.T) {
	for _, tc := range []struct{ uri, resource, code string }{
		{"/v1/models", "models", ""}, {"/v1/chat/completions", "chat", ""},
		{"/deepseek/v1/models", "", "not_found"}, {"/deepseek/v1/chat/completions", "", "not_found"}, {"/deepseek/v1", "", "not_found"}, {"/unknown/v1/models", "", "not_found"}, {"/deepseek/v1/unknown", "", "not_found"},
		{"/deepseek/v1/models?", "", "invalid_path"}, {"/deepseek/v1/models#", "", "invalid_path"}, {"/deepseek/v1/models/", "", "invalid_path"}, {"/deepseek//v1/models", "", "invalid_path"}, {"/deepseek/./v1/models", "", "invalid_path"}, {"/deepseek/../other/v1/models", "", "invalid_path"}, {"/deepseek/v1/%6dodels", "", "invalid_path"}, {"http://evil.invalid/deepseek/v1/models", "", "invalid_path"}, {"//evil.invalid/deepseek/v1/models", "", "invalid_path"}, {"/deepseek\\v1/models", "", "invalid_path"}, {"/déepseek/v1/models", "", "invalid_path"}, {"/deepseek/v1/models\n", "", "invalid_path"}, {"", "", "invalid_path"},
	} {
		t.Run(fmt.Sprintf("%q", tc.uri), func(t *testing.T) {
			rc, err := DataResource(tc.uri)
			if tc.code != "" {
				if err == nil || err.Error() != tc.code {
					t.Fatal(tc.code, err)
				}
			} else {
				want := RequestContext{Resource: tc.resource}
				if tc.resource == "chat" {
					want.Protocol = protocol.OpenAIChat
				}
				if err != nil || rc != want {
					t.Fatal(rc, err)
				}
			}
		})
	}
}

func TestHotGenericURLPolicy(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{{"https://EXAMPLE.invalid:443/v1/", "https://example.invalid/v1"}, {"http://127.0.0.1:19002/v1", "http://127.0.0.1:19002/v1"}, {"http://[::1]:19002/v1/", "http://[::1]:19002/v1"}, {"https://openrouter.ai/anything", "https://openrouter.ai/anything"}} {
		got, err := CanonicalBaseURL(tc.raw)
		if err != nil || got != tc.want {
			t.Fatal(tc, got, err)
		}
	}
	for _, raw := range []string{"http://localhost:19002/v1", "http://127.0.0.2:19002/v1", "http://127.0.0.1/v1", "https://user:synthetic-secret-sentinel@example.invalid/v1", "https://example.invalid/v1?x=1", "https://example.invalid/v1#x", "https://example.invalid/%76/v1", "https://example.invalid/a/../v1", "https://example.invalid//v1", "https://example.invalid\\v1", "https://example.invalid:0443/v1", "https://[::ffff:127.0.0.1]/v1", "https://example.invalid/v1\n"} {
		if _, err := CanonicalBaseURL(raw); err == nil || strings.Contains(err.Error(), "synthetic-secret-sentinel") {
			t.Fatal("unsafe URL accepted/leaked", err)
		}
	}
	in := routingFixture()
	in.Providers[0].Credential = credentials.Ref{Kind: credentials.KindFile, Path: filepath.Join(t.TempDir(), "missing", "key")}
	mustGraph(t, in)
}

func TestHotNoLegacyCardinalityCaps(t *testing.T) {
	in := routingFixture()
	for n := 0; n < 20; n++ {
		p := in.Providers[0]
		p.ID = fmt.Sprintf("p%d", n)
		in.Providers = append(in.Providers, p)
		ep := in.Endpoints[0]
		ep.ID = fmt.Sprintf("e%d", n)
		in.Endpoints = append(in.Endpoints, ep)
	}
	for n := 0; n < 40; n++ {
		in.Providers[0].Models[fmt.Sprintf("model%d", n)] = ModelSpec{Limit: Limit{1, 1}}
	}
	g := mustGraph(t, in)
	if len(g.Providers()) != 22 || len(g.Endpoints()) != 21 {
		t.Fatal("legacy cardinality caps transplanted")
	}
}

func TestSameTargetIgnoresLocalEditsButNotTargetEdits(t *testing.T) {
	base := Route{ProviderID: "p", API: "openai-compatible", BaseURL: "https://p.invalid/v1", UpstreamModel: "vendor/m", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC"}, Headers: map[string]string{"X-Static": "one"}, Limit: Limit{Context: 100, Output: 10}}
	local := base
	local.Limit = Limit{Context: 200, Output: 20}
	local.Thinking = "high"
	local.ModelBody = map[string]json.RawMessage{"temperature": json.RawMessage("0.5")}
	if !SameTarget(base, local) {
		t.Fatal("local limit/template edit revoked the target")
	}
	for name, mutate := range map[string]func(*Route){
		"url":            func(r *Route) { r.BaseURL = "https://replacement.invalid/v1" },
		"protocol":       func(r *Route) { r.API = "anthropic" },
		"upstream_model": func(r *Route) { r.UpstreamModel = "vendor/other" },
		"credential":     func(r *Route) { r.Credential.Env = "ROTATED" },
		"credential_key": func(r *Route) { r.CredentialDigest = "rotated-digest" },
		"header":         func(r *Route) { r.Headers = map[string]string{"X-Static": "two"} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base
			mutate(&changed)
			if SameTarget(base, changed) {
				t.Fatal("target edit survived the fence")
			}
		})
	}
}
