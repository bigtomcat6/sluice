package configured

import (
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

func multiProtocolRoute(primary protocol.ID, additional ...protocol.ID) Route {
	api, _ := APIForProtocol(primary)
	return Route{
		ModelID: "m", EndpointID: "build", ProviderID: "p", UpstreamModel: "gpt-6.2-sol",
		API: api, PreferredProtocol: primary, AdditionalProtocols: additional,
		BaseURL: "https://proxy.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC"},
	}
}

func TestEffectiveProtocolPrefersInboundThenPrimary(t *testing.T) {
	route := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	for _, tc := range []struct {
		name     string
		inbound  protocol.ID
		tools    bool
		expected protocol.ID
	}{
		{"chat inbound", protocol.OpenAIChat, false, protocol.OpenAIChat},
		{"responses inbound", protocol.OpenAIResponses, false, protocol.OpenAIResponses},
		{"responses with tools", protocol.OpenAIResponses, true, protocol.OpenAIResponses},
		{"undeclared inbound converts to primary", protocol.AnthropicMessages, false, protocol.OpenAIChat},
		{"empty inbound is chat", "", false, protocol.OpenAIChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := route.EffectiveProtocol(tc.inbound, tc.tools); got != tc.expected {
				t.Fatalf("effective = %s, want %s", got, tc.expected)
			}
		})
	}

	// A single-protocol provider keeps converting to its one wire.
	single := multiProtocolRoute(protocol.OpenAIResponses)
	if got := single.EffectiveProtocol(protocol.OpenAIChat, true); got != protocol.OpenAIResponses {
		t.Fatalf("single effective = %s", got)
	}
}

func TestEffectiveProtocolOfficialChatToolsOnlyWhenDeclared(t *testing.T) {
	official := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	official.BaseURL = "https://api.openai.com/v1"
	if got := official.EffectiveProtocol(protocol.OpenAIChat, true); got != protocol.OpenAIResponses {
		t.Fatalf("official tool request = %s, want responses", got)
	}
	if got := official.EffectiveProtocol(protocol.OpenAIChat, false); got != protocol.OpenAIChat {
		t.Fatalf("official text request = %s, want chat", got)
	}
	// Only the table's Chat-incompatible models switch; a model outside the
	// table keeps its declared Chat wire.
	official.UpstreamModel = "some-unlisted-model"
	if got := official.EffectiveProtocol(protocol.OpenAIChat, true); got != protocol.OpenAIChat {
		t.Fatalf("unlisted model = %s, want chat", got)
	}
	// The table's tool-capable rows keep Chat too.
	official.UpstreamModel = "gpt-4o"
	if got := official.EffectiveProtocol(protocol.OpenAIChat, true); got != protocol.OpenAIChat {
		t.Fatalf("tool-capable model = %s, want chat", got)
	}
	// Without a declared Responses protocol the target never silently switches.
	chatOnly := multiProtocolRoute(protocol.OpenAIChat)
	chatOnly.BaseURL = "https://api.openai.com/v1"
	if got := chatOnly.EffectiveProtocol(protocol.OpenAIChat, true); got != protocol.OpenAIChat {
		t.Fatalf("undeclared responses = %s, want chat", got)
	}
}

func TestEffectiveProtocolResponsesOnlyOverridesInbound(t *testing.T) {
	route := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	route.ResponsesOnly = true
	for _, tc := range []struct {
		name    string
		inbound protocol.ID
		tools   bool
	}{
		{"chat inbound", protocol.OpenAIChat, false},
		{"chat inbound with tools", protocol.OpenAIChat, true},
		{"responses inbound", protocol.OpenAIResponses, false},
		{"messages inbound", protocol.AnthropicMessages, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := route.EffectiveProtocol(tc.inbound, tc.tools); got != protocol.OpenAIResponses {
				t.Fatalf("effective = %s, want responses", got)
			}
		})
	}
	// A model can require Responses when Responses is the primary protocol.
	primaryResponses := multiProtocolRoute(protocol.OpenAIResponses)
	primaryResponses.ResponsesOnly = true
	if got := primaryResponses.EffectiveProtocol(protocol.OpenAIChat, false); got != protocol.OpenAIResponses {
		t.Fatalf("primary responses = %s", got)
	}
}

func TestCompileGraphResponsesOnlyRequiresDeclaredResponses(t *testing.T) {
	base := func() GraphInput {
		return GraphInput{
			DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
			Providers: []ProviderSpec{{ID: "p", Name: "P", API: "openai-compatible", BaseURL: "https://example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_KEY"},
				Models:     map[string]ModelSpec{"m": {Limit: Limit{1000, 100}, ResponsesOnly: true}}}},
			Endpoints: []EndpointSpec{{ID: "build", Models: []string{"m"}, Model: "m"}},
		}
	}
	ok := base()
	ok.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	if _, err := CompileGraph(ok); err != nil {
		t.Fatalf("declared Responses rejected: %v", err)
	}
	primary := base()
	primary.Providers[0].API = "openai-responses"
	if _, err := CompileGraph(primary); err != nil {
		t.Fatalf("primary Responses rejected: %v", err)
	}
	if _, err := CompileGraph(base()); err == nil {
		t.Fatal("responses_only compiled without a declared Responses protocol")
	}
}

func TestWithWireProtocolPreservesDeclaration(t *testing.T) {
	route := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	wired, ok := route.WithWireProtocol(protocol.OpenAIResponses)
	if !ok {
		t.Fatal("declared protocol rejected")
	}
	if wired.API != "openai-responses" || wired.PreferredProtocol != protocol.OpenAIChat {
		t.Fatalf("wired route = %+v", wired)
	}
	if !wired.DeclaresProtocol(protocol.OpenAIChat) || !wired.DeclaresProtocol(protocol.OpenAIResponses) {
		t.Fatal("wired route lost a declaration")
	}
	if _, ok := route.WithWireProtocol(protocol.AnthropicMessages); ok {
		t.Fatal("undeclared protocol accepted")
	}
	// SameTarget fences the frozen wire against the live declaration rather
	// than the live preference.
	live := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	if !SameTarget(wired, live) {
		t.Fatal("declared wire was rejected as a changed target")
	}
	swapped := multiProtocolRoute(protocol.OpenAIResponses, protocol.OpenAIChat)
	if !SameTarget(wired, swapped) {
		t.Fatal("a preference swap that still declares the wire is the same target")
	}
	removed := multiProtocolRoute(protocol.OpenAIChat)
	if SameTarget(wired, removed) {
		t.Fatal("removing the frozen wire kept the target alive")
	}
	moved := multiProtocolRoute(protocol.OpenAIChat, protocol.OpenAIResponses)
	moved.BaseURL = "https://other.example.invalid/v1"
	if SameTarget(wired, moved) {
		t.Fatal("a different destination kept the target alive")
	}
}

func TestCompileGraphValidatesAdditionalProtocols(t *testing.T) {
	base := func() GraphInput {
		return GraphInput{
			DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
			Providers: []ProviderSpec{{ID: "p", Name: "P", API: "openai-compatible", BaseURL: "https://example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_KEY"},
				Models:     map[string]ModelSpec{"m": {Limit: Limit{1000, 100}}}}},
			Endpoints: []EndpointSpec{{ID: "build", Models: []string{"m"}, Model: "m"}},
		}
	}
	ok := base()
	ok.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	if _, err := CompileGraph(ok); err != nil {
		t.Fatalf("valid additional protocols rejected: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*ProviderSpec)
	}{
		{"duplicate primary", func(p *ProviderSpec) { p.AdditionalProtocols = []protocol.ID{protocol.OpenAIChat} }},
		{"duplicate entry", func(p *ProviderSpec) {
			p.AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses, protocol.OpenAIResponses}
		}},
		{"decision protocol", func(p *ProviderSpec) { p.AdditionalProtocols = []protocol.ID{protocol.SystemOne} }},
		{"preset", func(p *ProviderSpec) {
			p.TemplateID = "deepseek"
			p.AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
		}},
		{"system-one primary", func(p *ProviderSpec) {
			p.API = "system-one"
			p.AdditionalProtocols = []protocol.ID{protocol.OpenAIChat}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base()
			tc.edit(&in.Providers[0])
			if _, err := CompileGraph(in); err == nil {
				t.Fatal("invalid additional protocols compiled")
			}
		})
	}
}
