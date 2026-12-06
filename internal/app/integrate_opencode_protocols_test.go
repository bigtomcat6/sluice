package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
)

func TestOpenCodeV2DeclaresPerRouteProtocolPackage(t *testing.T) {
	credential := func(env string) credentials.Ref {
		return credentials.Ref{Kind: credentials.KindEnv, Env: env}
	}
	models := map[string]configured.ModelSpec{
		"m": {WireModel: "wire", Limit: configured.Limit{Context: 100000, Output: 10000}},
	}
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr:    "127.0.0.1:8787",
		ControlAddr: "127.0.0.1:8788",
		Providers: []configured.ProviderSpec{
			{ID: "chat", Name: "Chat", API: "openai-compatible", BaseURL: "https://chat.invalid/v1", Credential: credential("CHAT_KEY"), Models: models},
			{ID: "responses", Name: "Responses", API: "openai-responses", BaseURL: "https://responses.invalid/v1", Credential: credential("RESPONSES_KEY"), Models: models},
			{ID: "messages", Name: "Messages", API: "anthropic-messages", BaseURL: "https://messages.invalid/v1", Credential: credential("MESSAGES_KEY"), Models: models},
			{ID: "gemini", Name: "Gemini", API: "gemini", BaseURL: "https://gemini.invalid/v1", Credential: credential("GEMINI_KEY"), Models: models},
		},
		Endpoints: []configured.EndpointSpec{
			{ID: "chat-first", Model: "m", Default: "chat", Upstreams: []configured.Upstream{{Provider: "chat", Model: "m"}}, Limit: configured.Limit{Context: 100000, Output: 10000}},
			{ID: "responses-first", Model: "m", Default: "responses", Upstreams: []configured.Upstream{{Provider: "responses", Model: "m"}}, Limit: configured.Limit{Context: 100000, Output: 10000}},
			{ID: "messages-first", Model: "m", Default: "messages", Upstreams: []configured.Upstream{{Provider: "messages", Model: "m"}}, Limit: configured.Limit{Context: 100000, Output: 10000}},
			{ID: "gemini-first", Model: "m", Default: "gemini", Upstreams: []configured.Upstream{{Provider: "gemini", Model: "m"}}, Limit: configured.Limit{Context: 100000, Output: 10000}},
			{ID: "chat-then-responses", Model: "m", Default: "chat", Upstreams: []configured.Upstream{{Provider: "chat", Model: "m"}, {Provider: "responses", Model: "m"}}, Limit: configured.Limit{Context: 100000, Output: 10000}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Loaded{Server: config.Server{DataAddr: "127.0.0.1:8787"}, Graph: graph}
	blob, err := openCodeRoutingFragmentJSON(cfg, "synthetic/state/data-token", "2")
	if err != nil {
		t.Fatal(err)
	}
	var fragment struct {
		Providers map[string]struct {
			Package string `json:"package"`
			Name    string `json:"name"`
			Models  map[string]struct {
				Package string `json:"package"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(blob, &fragment); err != nil {
		t.Fatal(err)
	}
	provider := fragment.Providers["sluice"]
	if provider.Package != "@opencode/ai/providers/openai-compatible/responses" {
		t.Fatalf("provider package = %q", provider.Package)
	}
	// The GUI creates a fresh provider from this same fragment; its display
	// name is part of the parity contract.
	if provider.Name != "Sluice" {
		t.Fatalf("provider name = %q", provider.Name)
	}
	for route, want := range map[string]string{
		"chat-first":          "@opencode/ai/providers/openai-compatible",
		"responses-first":     "@opencode/ai/providers/openai-compatible/responses",
		"messages-first":      "@opencode/ai/providers/openai-compatible",
		"gemini-first":        "@opencode/ai/providers/openai-compatible",
		"chat-then-responses": "@opencode/ai/providers/openai-compatible",
	} {
		if got := provider.Models[route].Package; got != want {
			t.Errorf("%s package = %q, want %q", route, got, want)
		}
	}

	v1, err := openCodeRoutingFragmentJSON(cfg, "synthetic/state/data-token", "1")
	if err != nil {
		t.Fatal(err)
	}
	if json.Valid(v1) && containsJSONField(v1, "package") {
		t.Fatal("v1 fragment declares a v2 package")
	}
}

const openCodeV6ResponsesDocument = `{"version":6,"models":[{"id":"build","context_limit":1000,"output_limit":200}],"providers":[{"id":"fake","name":"Fake","preset":null,"base_url":"http://127.0.0.1:12345/v1","protocol":"openai-responses","auth":{"type":"api","key":"C1_FAKE_SECRET"},"models":[{"model":"build"}]}],"links":[{"id":"build","models":["build"],"model":"build","route":[{"provider":"fake"}],"attempts":1}],"retired":{"providers":[]}}`

// The same generated model object crosses the Go producer and the Rust
// consumer. Core derives the Responses package from the route's first target;
// editor.rs merges that exact object (and must keep the agent references).
func TestIntegrateOpenCodeV2ResponsesModelMatchesRustConsumerFixture(t *testing.T) {
	path, state := c1Files(t, openCodeV6ResponsesDocument)
	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var fragment struct {
		Providers map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &fragment); err != nil {
		t.Fatal(err)
	}
	generated := fragment.Providers["sluice"].Models["build"]
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "model-capabilities", "opencode-v2-responses-model.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(generated, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generated Responses model drifted from the Rust consumer fixture:\ngot  %s\nwant %s", generated, raw)
	}
}

func TestIntegrateOpenCodeV2EmptyProviderMatchesRustConsumerFixture(t *testing.T) {
	const dataAddr = "127.0.0.1:19002"
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr: dataAddr, ControlAddr: "127.0.0.1:19003", Schema4: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Loaded{Server: config.Server{DataAddr: dataAddr}, Graph: graph}
	blob, err := openCodeRoutingFragmentJSON(cfg, "/fixture/state/data-token", "2")
	if err != nil {
		t.Fatal(err)
	}
	var fragment struct {
		Providers map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(blob, &fragment); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "model-capabilities", "opencode-v2-empty-provider.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if got := fragment.Providers["sluice"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("generated empty provider = %#v, want %#v", got, want)
	}
}

func containsJSONField(raw []byte, name string) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch typed := v.(type) {
		case map[string]any:
			if _, ok := typed[name]; ok {
				return true
			}
			for _, child := range typed {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range typed {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(value)
}
