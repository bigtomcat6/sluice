package app

import (
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/config"
)

const protocolViewV6Document = `{
  "version": 6,
  "models": [{"id": "m", "context_limit": 1000, "output_limit": 100}],
  "providers": [
    {"id": "chat", "name": "Chat", "preset": null, "base_url": "http://127.0.0.1:19001/v1",
     "protocol": "openai-chat", "auth": {"type": "api", "key": "synthetic-chat"},
     "models": [{"model": "m", "upstream": "vendor/m"}]},
    {"id": "responses", "name": "Responses", "preset": null, "base_url": "http://127.0.0.1:19002/v1",
     "protocol": "openai-responses", "auth": {"type": "api", "key": "synthetic-responses"},
     "models": [{"model": "m"}]},
    {"id": "messages", "name": "Messages", "preset": null, "base_url": "http://127.0.0.1:19003",
     "protocol": "anthropic-messages", "auth": {"type": "api", "key": "synthetic-messages"},
     "models": [{"model": "m"}]},
    {"id": "gemini", "name": "Gemini", "preset": null, "base_url": "http://127.0.0.1:19004/v1beta",
     "protocol": "gemini", "auth": {"type": "api", "key": "synthetic-gemini"},
     "models": [{"model": "m"}]},
    {"id": "ollama", "name": "Ollama", "preset": null, "base_url": "http://127.0.0.1:19005",
     "protocol": "ollama", "auth": {"type": "api", "key": "synthetic-ollama"},
     "models": [{"model": "m"}]}
  ],
  "links": [
    {"id": "build", "models": ["m"], "model": "m", "attempts": 2,
     "route": [{"provider": "chat"}, {"provider": "gemini"}]}
  ],
  "retired": {"providers": []}
}`

func TestProtocolView(t *testing.T) {
	_, state := c1Files(t, protocolViewV6Document)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatalf("compile v6 view: %v", err)
	}
	g := view.Graph()
	apis := map[string]string{
		"chat": "openai-compatible", "responses": "openai-responses",
		"messages": "anthropic-messages", "gemini": "gemini", "ollama": "ollama",
	}
	for provider, api := range apis {
		p, ok := g.Provider(provider)
		if !ok || p.API != api {
			t.Fatalf("provider %s: %+v", provider, p)
		}
		route, err := g.Route("build", provider)
		if err != nil {
			t.Fatalf("route %s: %v", provider, err)
		}
		if route.API != api {
			t.Fatalf("route %s api=%q", provider, route.API)
		}
	}
	chat, err := g.Route("build", "chat")
	if err != nil || chat.UpstreamModel != "vendor/m" {
		t.Fatalf("explicit upstream: %+v err=%v", chat, err)
	}
	fallback, err := g.Route("build", "ollama")
	if err != nil || fallback.UpstreamModel != "m" {
		t.Fatalf("fallback upstream: %+v err=%v", fallback, err)
	}
	endpoint, ok := g.Endpoint("build")
	if !ok || len(endpoint.Upstreams) != len(apis) {
		t.Fatalf("endpoint upstreams: %+v", endpoint.Upstreams)
	}
}
