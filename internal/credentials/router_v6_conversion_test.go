package credentials

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestRouterV6PureConversion(t *testing.T) {
	doc := parseRouterFixture(t, routerV5Fixture)
	ttl := 60
	doc.Providers[0].CacheTTLSeconds = &ttl
	before, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal v5: %v", err)
	}

	converted, err := ConvertRouterToV6(doc)
	if err != nil {
		t.Fatalf("convert v5 to v6: %v", err)
	}
	if converted.Version != 6 {
		t.Fatalf("version=%d", converted.Version)
	}
	for i := range converted.Providers {
		if converted.Providers[i].Protocol != protocol.OpenAIChat {
			t.Fatalf("provider %d protocol=%q", i, converted.Providers[i].Protocol)
		}
	}
	want := doc
	want.Version = 6
	want.Providers = append([]RouterProvider(nil), doc.Providers...)
	for i := range want.Providers {
		want.Providers[i].Protocol = protocol.OpenAIChat
	}
	if !reflect.DeepEqual(converted, want) {
		t.Fatalf("conversion changed facts:\n got %+v\nwant %+v", converted, want)
	}
	after, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("remarshal input: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("conversion mutated its input")
	}
	raw, err := json.Marshal(converted)
	if err != nil {
		t.Fatalf("marshal v6: %v", err)
	}
	if !strings.Contains(string(raw), `"version":6`) || !strings.Contains(string(raw), `"protocol":"openai-chat"`) {
		t.Fatalf("v6 wire shape: %s", raw)
	}
	if _, err := ParseRouter(raw); err != nil {
		t.Fatalf("converted document rejected: %v", err)
	}

	again, err := ConvertRouterToV6(converted)
	if err != nil {
		t.Fatalf("idempotent v6: %v", err)
	}
	if !reflect.DeepEqual(converted, again) {
		t.Fatal("v6 conversion is not idempotent")
	}

	v1 := parseRouterFixture(t, routerFixture)
	v5, report, err := ConvertRouterToV5(v1, nil, convertTestTime(t, "2026-11-12T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert v1 to v5: %v", err)
	}
	if v5.Version != 5 || report.FromVersion != 1 {
		t.Fatalf("v5 boundary: version=%d report=%d", v5.Version, report.FromVersion)
	}
	fromV5, err := ConvertRouterToV6(v5)
	if err != nil {
		t.Fatalf("convert v1-v5 result to v6: %v", err)
	}
	if fromV5.Version != 6 {
		t.Fatalf("chained v6 version=%d", fromV5.Version)
	}

	if _, err := ConvertRouterToV6(RouterDocument{Version: 4}); err == nil {
		t.Fatal("v4 accepted by the v5-to-v6 conversion")
	} else {
		assertRouterPathReason(t, err, "version", "requires version 5")
	}
	broken := converted
	broken.Providers = append([]RouterProvider(nil), converted.Providers...)
	broken.Providers[0].Protocol = ""
	if _, err := ConvertRouterToV6(broken); err == nil {
		t.Fatal("v6 without protocol accepted")
	} else {
		assertRouterPathReason(t, err, "providers[0].protocol", "required field")
	}
	alias := converted
	alias.Providers = append([]RouterProvider(nil), converted.Providers...)
	alias.Providers[0].Protocol = protocol.ID("chat")
	if _, err := ConvertRouterToV6(alias); err == nil {
		t.Fatal("v6 alias protocol accepted")
	} else {
		assertRouterPathReason(t, err, "providers[0].protocol", "unsupported protocol")
	}
}

func TestRouterV6CandidateKeepsAuth(t *testing.T) {
	t.Run("keep auth and protocol", func(t *testing.T) {
		current := parseRouterFixture(t, routerV6Fixture)
		providers := []RouterProvider{
			{ID: "chat", Preset: current.Providers[0].Preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[0].Models},
			{ID: "messages", BaseURL: current.Providers[1].BaseURL, Protocol: protocol.AnthropicMessages, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[1].Models},
		}
		next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
		if err != nil {
			t.Fatalf("candidate: %v", err)
		}
		if next.Version != 6 {
			t.Fatalf("candidate version=%d", next.Version)
		}
		for i := range next.Providers {
			if next.Providers[i].Auth != current.Providers[i].Auth {
				t.Fatalf("provider %d lost auth", i)
			}
			if next.Providers[i].Protocol != current.Providers[i].Protocol {
				t.Fatalf("provider %d protocol=%q", i, next.Providers[i].Protocol)
			}
		}
		if len(next.Links[0].Route) != 2 || next.Links[0].Attempts != 2 {
			t.Fatalf("route/attempts lost: %+v", next.Links[0])
		}
	})

	t.Run("candidate requires protocol", func(t *testing.T) {
		current := parseRouterFixture(t, routerV6Fixture)
		providers := []RouterProvider{
			{ID: "chat", Preset: current.Providers[0].Preset, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[0].Models},
		}
		_, err := BuildRouterCandidate(current, current.Models, providers, []RouterLink{}, nil, nil, nil)
		assertRouterPathReason(t, err, "providers[0].protocol", "required field")
	})

	t.Run("protocol change rejects inherited chat-only fields", func(t *testing.T) {
		current := parseRouterFixture(t, routerV6Fixture)
		current.Providers[0].Preset = stringPointer("openrouter")
		current.Providers[0].OpenRouterQuantizations = []string{"fp16"}
		providers := []RouterProvider{
			{ID: "chat", BaseURL: "http://127.0.0.1:11434", Protocol: protocol.Ollama, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[0].Models},
			{ID: "messages", BaseURL: current.Providers[1].BaseURL, Protocol: protocol.AnthropicMessages, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[1].Models},
		}
		_, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
		assertRouterPathReason(t, err, "providers[0].openrouter_quantizations", "only openai-chat providers may set openrouter_quantizations")
	})

	t.Run("non-chat explicit chat-only fields are rejected", func(t *testing.T) {
		current := parseRouterFixture(t, routerV6Fixture)
		providers := []RouterProvider{
			{ID: "chat", BaseURL: "http://127.0.0.1:11434", Protocol: protocol.Ollama, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[0].Models, ThinkingStyle: "deepseek"},
			{ID: "messages", BaseURL: current.Providers[1].BaseURL, Protocol: protocol.AnthropicMessages, Auth: RouterAuth{Type: "keep"}, Models: current.Providers[1].Models},
		}
		_, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
		assertRouterPathReason(t, err, "providers[0].thinking_style", "only openai-chat providers may set thinking_style")
	})
}
