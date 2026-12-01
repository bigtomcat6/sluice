package credentials

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

const routerV6Fixture = `{
  "version": 6,
  "models": [{"id": "m", "context_limit": 1000, "output_limit": 100}],
  "providers": [
    {"id": "chat", "name": "Chat", "preset": "deepseek", "protocol":"openai-chat",
     "auth": {"type": "env", "env": "FAKE_V6_CHAT"}, "models": [{"model": "m", "upstream": "vendor/m"}]},
    {"id": "messages", "name": "Messages", "preset": null, "base_url": "https://api.anthropic.com",
     "protocol":"anthropic-messages", "auth": {"type": "env", "env": "FAKE_V6_MESSAGES"},
     "models": [{"model": "m"}]}
  ],
  "links": [
    {"id": "build", "models": ["m"], "model": "m", "attempts": 2,
     "route": [{"provider": "chat"}, {"provider": "messages"}]}
  ],
  "retired": {"providers": []}
}`

func TestRouterV6Shape(t *testing.T) {
	t.Run("valid v6 round trips", func(t *testing.T) {
		doc := parseRouterFixture(t, routerV6Fixture)
		if doc.Version != 6 || len(doc.Providers) != 2 {
			t.Fatalf("v6 shape: %+v", doc)
		}
		if doc.Providers[0].Protocol != protocol.OpenAIChat || doc.Providers[1].Protocol != protocol.AnthropicMessages {
			t.Fatalf("provider protocols: %+v", doc.Providers)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"protocol":"anthropic-messages"`) {
			t.Fatalf("v6 protocol not written: %s", raw)
		}
		again := parseRouterFixture(t, string(raw))
		if !reflect.DeepEqual(doc, again) {
			t.Fatal("v6 round trip changed the document")
		}
	})

	t.Run("empty router is v6", func(t *testing.T) {
		doc := EmptyRouter()
		if doc.Version != 6 || len(doc.Providers) != 0 {
			t.Fatalf("empty router: version=%d providers=%d", doc.Version, len(doc.Providers))
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"version":6`) {
			t.Fatalf("empty router not v6: %s", raw)
		}
		if _, err := ParseRouter(raw); err != nil {
			t.Fatalf("empty v6 rejected: %v", err)
		}
	})

	t.Run("v6 requires a canonical protocol", func(t *testing.T) {
		cases := []struct{ name, old, new, path, reason string }{
			{"missing", `"protocol":"anthropic-messages",`, ``, "providers[1].protocol", "required field"},
			{"empty", `"protocol":"anthropic-messages"`, `"protocol":""`, "providers[1].protocol", "unsupported protocol"},
			{"alias", `"protocol":"anthropic-messages"`, `"protocol":"messages"`, "providers[1].protocol", "unsupported protocol"},
			{"case variant", `"protocol":"anthropic-messages"`, `"protocol":"Anthropic-Messages"`, "providers[1].protocol", "unsupported protocol"},
			{"unregistered", `"protocol":"anthropic-messages"`, `"protocol":"codeassist"`, "providers[1].protocol", "unsupported protocol"},
			{"null", `"protocol":"anthropic-messages"`, `"protocol":null`, "router.providers[1].protocol", "null is not permitted"},
			{"wrong type", `"protocol":"anthropic-messages"`, `"protocol":7`, "router.providers[1].protocol", "invalid field type"},
			{"duplicate", `"protocol":"anthropic-messages"`, `"protocol":"anthropic-messages","protocol":"anthropic-messages"`, "router", "must be bounded strict JSON"},
			{"unknown field", `"protocol":"anthropic-messages",`, `"protocol":"anthropic-messages","api":"anthropic-messages",`, "router.providers[1]", "unknown field"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := strings.Replace(routerV6Fixture, tc.old, tc.new, 1)
				_, err := ParseRouter([]byte(raw))
				assertRouterPathReason(t, err, tc.path, tc.reason)
				if err != nil && strings.Contains(err.Error(), "Anthropic-Messages") {
					t.Fatal("protocol value echoed")
				}
			})
		}
	})

	t.Run("v6 provider protocol precision", func(t *testing.T) {
		raw := strings.Replace(routerV6Fixture, `"context_limit": 1000`, `"context_limit": 1000.5`, 1)
		_, err := ParseRouter([]byte(raw))
		assertRouterPathReason(t, err, "router.models[0].context_limit", "invalid field type")
	})

	t.Run("v6 presets are chat only", func(t *testing.T) {
		raw := strings.Replace(routerV6Fixture,
			`"preset": null, "base_url": "https://api.anthropic.com",`,
			`"preset": "deepseek",`, 1)
		_, err := ParseRouter([]byte(raw))
		assertRouterPathReason(t, err, "providers[1].protocol", "preset providers must use openai-chat")
	})

	t.Run("non-chat rejects chat-only fields", func(t *testing.T) {
		raw := strings.Replace(routerV6Fixture, `"protocol":"anthropic-messages",`,
			`"protocol":"anthropic-messages","thinking_style":"deepseek",`, 1)
		_, err := ParseRouter([]byte(raw))
		assertRouterPathReason(t, err, "providers[1].thinking_style", "only openai-chat providers may set thinking_style")

		raw = strings.Replace(routerV6Fixture, `"protocol":"anthropic-messages",`,
			`"protocol":"anthropic-messages","openrouter_quantizations":["fp16"],`, 1)
		_, err = ParseRouter([]byte(raw))
		assertRouterPathReason(t, err, "providers[1].openrouter_quantizations", "only openai-chat providers may set openrouter_quantizations")
	})

	t.Run("old versions reject protocol", func(t *testing.T) {
		v5 := strings.Replace(routerV5Fixture, `{"id": "opendesign2", `,
			`{"id": "opendesign2", "protocol": "openai-chat", `, 1)
		_, err := ParseRouter([]byte(v5))
		assertRouterPathReason(t, err, "providers[0].protocol", "not allowed in version 5")

		v1 := strings.Replace(routerFixture, `{"id":"fake",`, `{"id":"fake","protocol":"openai-chat",`, 1)
		_, err = ParseRouter([]byte(v1))
		assertRouterPathReason(t, err, "providers[0].protocol", "not allowed in version 1")
	})

	t.Run("old providers load as chat without rewriting the version", func(t *testing.T) {
		for _, tc := range []struct{ name, raw string }{
			{"v1", routerFixture},
			{"v5", routerV5Fixture},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc := parseRouterFixture(t, tc.raw)
				for i := range doc.Providers {
					if doc.Providers[i].Protocol != protocol.OpenAIChat {
						t.Fatalf("provider %d protocol: %q", i, doc.Providers[i].Protocol)
					}
				}
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				if strings.Contains(string(raw), `"protocol"`) {
					t.Fatalf("old version gained a protocol field: %s", raw)
				}
				var header struct {
					Version int `json:"version"`
				}
				if err := json.Unmarshal(raw, &header); err != nil || header.Version != doc.Version {
					t.Fatalf("old version header: %d err=%v", header.Version, err)
				}
			})
		}
	})
}
