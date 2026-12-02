package configured

import (
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func conversationFixture() GraphInput {
	credential := func(env string) credentials.Ref {
		return credentials.Ref{Kind: credentials.KindEnv, Env: env}
	}
	model := func(wire string) map[string]ModelSpec {
		return map[string]ModelSpec{"m": {WireModel: wire, Limit: Limit{1000, 100}}}
	}
	return GraphInput{
		DataAddr:    "127.0.0.1:8787",
		ControlAddr: "127.0.0.1:8788",
		Policy: routepolicy.Policy{Groups: []routepolicy.Group{
			{ID: "chat-group", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "chat"}}},
			{ID: "decision-group", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "decision"}}},
		}},
		Providers: []ProviderSpec{
			{ID: "chat", Name: "Chat", API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", Credential: credential("CONVERSATION_CHAT"), Models: model("chat-m")},
			{ID: "decision", Name: "Decision", API: "system-one", BaseURL: "https://decision.example.invalid/v1", Credential: credential("CONVERSATION_DECISION"), Models: model("decision-m")},
		},
		Endpoints: []EndpointSpec{
			{ID: "chat-upstream", Model: "m", Models: []string{"m"}, Default: "chat", Upstreams: []Upstream{{Provider: "chat", Model: "m"}}, Limit: Limit{1000, 100}},
			{ID: "decision-upstream", Model: "m", Models: []string{"m"}, Default: "decision", Upstreams: []Upstream{{Provider: "decision", Model: "m"}}, Limit: Limit{1000, 100}},
			{ID: "mixed-upstream", Model: "m", Models: []string{"m"}, Default: "chat", Upstreams: []Upstream{{Provider: "chat", Model: "m"}, {Provider: "decision", Model: "m"}}, Limit: Limit{1000, 100}},
			{ID: "empty", Model: "m", Models: []string{"m"}, Limit: Limit{1000, 100}},
			{ID: "chat-route", Model: "m", Models: []string{"m"}, Attempts: 1, Route: []routepolicy.Card{{Provider: "chat"}}, Limit: Limit{1000, 100}},
			{ID: "decision-route", Model: "m", Models: []string{"m"}, Attempts: 1, Route: []routepolicy.Card{{Provider: "decision"}}, Limit: Limit{1000, 100}},
			{ID: "mixed-route", Model: "m", Models: []string{"m"}, Attempts: 2, Route: []routepolicy.Card{{Provider: "chat"}, {Provider: "decision"}}, Limit: Limit{1000, 100}},
			{ID: "chat-group-route", Model: "m", Models: []string{"m"}, Attempts: 1, Route: []routepolicy.Card{{Group: "chat-group"}}, Limit: Limit{1000, 100}},
			{ID: "decision-group-route", Model: "m", Models: []string{"m"}, Attempts: 1, Route: []routepolicy.Card{{Group: "decision-group"}}, Limit: Limit{1000, 100}},
			{ID: "missing-provider-route", Model: "m", Models: []string{"m"}, Attempts: 2, Route: []routepolicy.Card{{Provider: "decision"}, {Provider: "missing"}}, Limit: Limit{1000, 100}},
			{ID: "chat-instance", Model: "m", Models: []string{"m"}, Attempts: 1, SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Provider: "chat", Model: "m"}}, Limit: Limit{1000, 100}},
		},
	}
}

func TestServesConversationKeepsMixedAndUnknownDeclarations(t *testing.T) {
	g, err := CompileGraph(conversationFixture())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, tc := range []struct {
		endpoint string
		want     bool
	}{
		{"chat-upstream", true},
		{"decision-upstream", false},
		{"mixed-upstream", true},
		{"empty", true},
		{"chat-route", true},
		{"decision-route", false},
		{"mixed-route", true},
		{"chat-group-route", true},
		{"decision-group-route", false},
		{"missing-provider-route", true},
		{"chat-instance", true},
		{"missing", true},
	} {
		if got := g.ServesConversation(tc.endpoint); got != tc.want {
			t.Errorf("ServesConversation(%q) = %t, want %t", tc.endpoint, got, tc.want)
		}
	}
}

// A schema-4 endpoint projects every declared provider as compatible. The
// conversation answer must follow the model-scoped mapping instead: only
// providers that actually declare the endpoint's public model are reachable.
func TestServesConversationUsesModelCompatibleSchema4Leaves(t *testing.T) {
	credential := func(env string) credentials.Ref {
		return credentials.Ref{Kind: credentials.KindEnv, Env: env}
	}
	g, err := CompileGraph(GraphInput{
		Schema4:     true,
		DataAddr:    "127.0.0.1:8787",
		ControlAddr: "127.0.0.1:8788",
		Providers: []ProviderSpec{
			{ID: "chat", Name: "Chat", API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", Credential: credential("SCHEMA4_CHAT"), Models: map[string]ModelSpec{
				"chat-model": {Limit: Limit{1000, 100}},
				"shared":     {Limit: Limit{1000, 100}},
			}},
			{ID: "decision", Name: "Decision", API: "system-one", BaseURL: "https://decision.example.invalid/v1", Credential: credential("SCHEMA4_DECISION"), Models: map[string]ModelSpec{
				"decision-model": {Limit: Limit{1000, 100}},
				"shared":         {Limit: Limit{1000, 100}},
			}},
		},
		Endpoints: []EndpointSpec{
			{ID: "chat-only", Model: "chat-model", Models: []string{"chat-model"}, Limit: Limit{1000, 100}},
			{ID: "decision-only", Model: "decision-model", Models: []string{"decision-model"}, Limit: Limit{1000, 100}},
			{ID: "decision-primary-with-chat-alias", Model: "decision-model", Models: []string{"decision-model", "chat-model"}, Limit: Limit{1000, 100}},
			{ID: "shared", Model: "shared", Models: []string{"shared"}, Limit: Limit{1000, 100}},
		},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !g.ServesConversation("chat-only") || g.ServesConversation("decision-only") || !g.ServesConversation("shared") {
		t.Fatalf("schema-4 conversation reachability = chat:%t decision:%t shared:%t",
			g.ServesConversation("chat-only"), g.ServesConversation("decision-only"), g.ServesConversation("shared"))
	}
	// A legacy continuation may bind the chat alias even though the endpoint's
	// primary model is served only by System One.
	if !g.ServesConversation("decision-primary-with-chat-alias") {
		t.Fatal("chat-reachable legacy continuation model was hidden")
	}
}
