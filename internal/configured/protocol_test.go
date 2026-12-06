package configured

import (
	"errors"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

func protocolGraphFixture() GraphInput {
	rows := []struct{ id, api, wire string }{
		{"chat", "openai-compatible", ""},
		{"responses", "openai-responses", "wire-responses"},
		{"messages", "anthropic-messages", "wire-messages"},
		{"gemini", "gemini", "wire-gemini"},
		{"ollama", "ollama", "wire-ollama"},
	}
	in := GraphInput{DataAddr: "127.0.0.1:18787", ControlAddr: "127.0.0.1:18788"}
	var upstreams []Upstream
	for _, row := range rows {
		in.Providers = append(in.Providers, ProviderSpec{
			ID: row.id, Name: row.id, API: row.api,
			BaseURL:    "https://" + row.id + ".example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_" + strings.ToUpper(row.id)},
			Models:     map[string]ModelSpec{"m": {WireModel: row.wire, Limit: Limit{Context: 1000, Output: 100}}},
		})
		upstreams = append(upstreams, Upstream{Provider: row.id, Model: "m"})
	}
	in.Endpoints = []EndpointSpec{{ID: "main", Default: "chat", Model: "m", Upstreams: upstreams}}
	return in
}

func TestProtocolGraphMixedCandidates(t *testing.T) {
	g := mustGraph(t, protocolGraphFixture())
	apis := map[string]string{
		"chat": "openai-compatible", "responses": "openai-responses",
		"messages": "anthropic-messages", "gemini": "gemini", "ollama": "ollama",
	}
	for provider, api := range apis {
		p, ok := g.Provider(provider)
		if !ok || p.API != api {
			t.Fatalf("provider %s: %+v", provider, p)
		}
		route, err := g.Route("main", provider)
		if err != nil {
			t.Fatalf("route %s: %v", provider, err)
		}
		if route.API != api {
			t.Fatalf("route %s api=%q", provider, route.API)
		}
	}
	fallback, err := g.Route("main", "chat")
	if err != nil || fallback.UpstreamModel != "m" {
		t.Fatalf("upstream fallback: %+v err=%v", fallback, err)
	}
	explicit, err := g.Route("main", "gemini")
	if err != nil || explicit.UpstreamModel != "wire-gemini" {
		t.Fatalf("explicit upstream: %+v err=%v", explicit, err)
	}

	bad := protocolGraphFixture()
	bad.Providers[2].API = "openai-chat"
	if _, err := CompileGraph(bad); err == nil {
		t.Fatal("non-canonical API accepted")
	} else {
		var field *Error
		if !errors.As(err, &field) || field.Path != "providers.messages.api" {
			t.Fatalf("unknown API error: %v", err)
		}
	}
}

func TestSystemOneAPIMapping(t *testing.T) {
	api, ok := APIForProtocol(protocol.SystemOne)
	if !ok || api != "system-one" {
		t.Fatalf("system-one API=%q ok=%v", api, ok)
	}
	id, ok := ProtocolForAPI("system-one")
	if !ok || id != protocol.SystemOne {
		t.Fatalf("system-one maps to %q ok=%v", id, ok)
	}
	for _, alias := range []string{"systemone", "system_one", "System-One", "system-one ", " system-one", "", "decision"} {
		if id, ok := ProtocolForAPI(alias); ok {
			t.Fatalf("unregistered System One alias %q accepted as %q", alias, id)
		}
	}
	for _, row := range []struct {
		id  protocol.ID
		api string
	}{
		{protocol.OpenAIChat, "openai-compatible"},
		{protocol.OpenAIResponses, "openai-responses"},
		{protocol.AnthropicMessages, "anthropic-messages"},
		{protocol.Gemini, "gemini"},
		{protocol.Ollama, "ollama"},
	} {
		api, ok := APIForProtocol(row.id)
		if !ok || api != row.api {
			t.Fatalf("protocol %q API=%q ok=%v want=%q", row.id, api, ok, row.api)
		}
		back, ok := ProtocolForAPI(row.api)
		if !ok || back != row.id {
			t.Fatalf("API %q maps to %q ok=%v want=%q", row.api, back, ok, row.id)
		}
	}
}

func TestSystemOneCompiledProvider(t *testing.T) {
	decision := func(api string) ProviderSpec {
		return ProviderSpec{
			ID: "decisions", Name: "Decisions", API: api,
			BaseURL:    "https://decisions.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_DECISIONS"},
			Models:     map[string]ModelSpec{"decide": {WireModel: "wire-decide", Limit: Limit{Context: 2048, Output: 256}}},
		}
	}
	in := protocolGraphFixture()
	in.Providers = append(in.Providers, decision("system-one"))
	in.Endpoints[0].Upstreams = append(in.Endpoints[0].Upstreams, Upstream{Provider: "decisions", Model: "decide"})
	g := mustGraph(t, in)
	p, ok := g.Provider("decisions")
	if !ok || p.API != "system-one" {
		t.Fatalf("compiled provider: %+v ok=%v", p, ok)
	}
	route, err := g.Route("main", "decisions")
	if err != nil || route.API != "system-one" || route.ModelID != "decide" || route.UpstreamModel != "wire-decide" || route.BaseURL != "https://decisions.example.invalid/v1" {
		t.Fatalf("compiled route: %+v err=%v", route, err)
	}

	bad := protocolGraphFixture()
	bad.Providers = append(bad.Providers, decision("systemone"))
	if _, err := CompileGraph(bad); err == nil {
		t.Fatal("unregistered System One API alias compiled")
	} else {
		var field *Error
		if !errors.As(err, &field) || field.Path != "providers.decisions.api" {
			t.Fatalf("System One alias error: %v", err)
		}
	}
}

func TestDecisionAPIMapping(t *testing.T) {
	for _, row := range []struct {
		id  protocol.ID
		api string
	}{
		{protocol.SystemOne, "system-one"},
		{protocol.OpenAIDecisions, "openai-decisions"},
		{protocol.GeminiDecisions, "gemini-decisions"},
		{protocol.OpenRouterDecisions, "openrouter-decisions"},
	} {
		api, ok := APIForProtocol(row.id)
		if !ok || api != row.api {
			t.Fatalf("%s API=%q ok=%v want=%q", row.id, api, ok, row.api)
		}
		if back, ok := ProtocolForAPI(row.api); !ok || back != row.id {
			t.Fatalf("%q maps to %q ok=%v", row.api, back, ok)
		}
	}
	for _, alias := range []string{"openai-decisions ", "gemini_decisions", "OpenRouter-Decisions", "decision"} {
		if _, ok := ProtocolForAPI(alias); ok {
			t.Fatalf("decision alias %q accepted", alias)
		}
	}
}

func TestProtocolTargetFence(t *testing.T) {
	chatAPI, ok := APIForProtocol(protocol.OpenAIChat)
	if !ok || chatAPI != "openai-compatible" {
		t.Fatalf("chat API=%q ok=%v", chatAPI, ok)
	}
	for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		api, ok := APIForProtocol(id)
		if !ok {
			t.Fatalf("protocol %q has no API", id)
		}
		back, ok := ProtocolForAPI(api)
		if !ok || back != id {
			t.Fatalf("API %q maps to %q ok=%v", api, back, ok)
		}
	}
	for _, api := range []string{"openai-chat", "chat", "unknown", ""} {
		if id, ok := ProtocolForAPI(api); ok {
			t.Fatalf("non-canonical API %q accepted as %q", api, id)
		}
	}
	if _, ok := APIForProtocol(protocol.ID("chat")); ok {
		t.Fatal("unknown protocol has an API")
	}

	base := Route{ProviderID: "chat", API: chatAPI, BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "m", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_CHAT"}}
	for _, id := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		api, _ := APIForProtocol(id)
		changed := base
		changed.API = api
		if SameTarget(base, changed) {
			t.Fatalf("protocol change to %q survived the target fence", id)
		}
	}
	first := mustGraph(t, protocolGraphFixture())
	secondIn := protocolGraphFixture()
	secondIn.Providers[0].Name = "Renamed Chat"
	second := mustGraph(t, secondIn)
	firstRoute, err := first.Route("main", "chat")
	if err != nil {
		t.Fatal(err)
	}
	secondRoute, err := second.Route("main", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if !SameTarget(firstRoute, secondRoute) {
		t.Fatal("display-name edit changed the target identity")
	}

	protocolChange := protocolGraphFixture()
	protocolChange.Providers[0].API = "ollama"
	changed := mustGraph(t, protocolChange)
	if first.PublicRevision() == changed.PublicRevision() || first.PrivateRevision() == changed.PrivateRevision() {
		t.Fatal("protocol change was not revisioned")
	}
}
