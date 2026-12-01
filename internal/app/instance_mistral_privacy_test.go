package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/mistralkey"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// TestInstanceMistralPrivacyFirstSendAndFailover pins the send-side contract
// around the new admission path: the first send and one failover both receive
// the same Mistral reasoning rewrite and privacy masking produced by the
// unchanged preparation pipeline. The admission body is only an input; it is
// never treated as the final wire body.
func TestInstanceMistralPrivacyFirstSendAndFailover(t *testing.T) {
	var bodies []string
	calls := 0
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
		doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(raw))
		calls++
		if calls == 1 {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK("vendor/small"), nil
	}))
	svc, _ := privacyFixture(t, d, true, "")
	mediaAppUpdatePrivacy(t, svc, func(settings *privacy.Settings) {
		settings.Words = append(settings.Words, "PRIVATE_TOKEN")
	})
	raw := `{"model":"build","messages":[{"role":"assistant","reasoning_content":"PRIVATE_TOKEN think","content":"answer"},{"role":"user","content":"follow up"}],"store":false,"max_tokens":100}`
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"mistral-a3"}}, json.RawMessage(raw))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if len(bodies) != 2 {
		t.Fatalf("upstream sends=%d, want 2", len(bodies))
	}
	for i, body := range bodies {
		if strings.Contains(body, "PRIVATE_TOKEN") {
			t.Fatalf("send %d retained unmasked text: %s", i, body)
		}
		if !strings.Contains(body, `"type":"thinking"`) {
			t.Fatalf("send %d lost the Mistral thinking rewrite: %s", i, body)
		}
		if strings.Contains(body, `"store"`) || strings.Contains(body, `"reasoning_content"`) {
			t.Fatalf("send %d retained a Mistral-rejected field: %s", i, body)
		}
	}
	if !strings.Contains(bodies[0], `"model":"vendor/large"`) || !strings.Contains(bodies[1], `"model":"vendor/small"`) {
		t.Fatalf("send targets differ:\n first=%s\n second=%s", bodies[0], bodies[1])
	}
}

// TestInstanceMistralVibeAttributionPrivacy pins the instance path's generated
// provenance: the same four metadata values survive an active literal rule,
// while the user's identical literal is still masked.
func TestInstanceMistralVibeAttributionPrivacy(t *testing.T) {
	const key = "{{SECRET_7q7nbyrshfybnqgya6mmc3ro5y}}"
	restoreLookup := mistralkey.SetLookup(func(context.Context, string) (string, error) { return mistralkey.Chat, nil })
	t.Cleanup(func() { mistralkey.SetLookup(restoreLookup) })
	var bodies []string
	d, _ := instanceDispatchFixtureDocument(t, 1, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
		doc.Providers[0].Auth = credentials.RouterAuth{Type: "api", Key: key}
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(raw))
		return instanceOK("vendor/large"), nil
	}))
	svc, _ := privacyFixture(t, d, true, "")
	mediaAppUpdatePrivacy(t, svc, func(settings *privacy.Settings) {
		settings.Rules = []privacy.Rule{{Kind: "CUSTOM", Regex: `^vibe_code$`}}
		settings.Actions["CUSTOM"] = "mask"
	})
	raw := `{"model":"build","messages":[{"role":"user","content":"vibe_code"}],"max_tokens":100}`
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"mistral-vibe-instance"}}, json.RawMessage(raw))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if len(bodies) != 1 {
		t.Fatalf("upstream sends=%d, want 1", len(bodies))
	}
	top, metadata := mistralBodyMetadata(t, bodies[0])
	const want = `{"version":"3.2.0","call_type":"main_call","call_source":"vibe_code","host_kind":"local"}`
	if metadata != want {
		t.Fatalf("metadata = %s, want %s", metadata, want)
	}
	if strings.Contains(string(top["messages"]), "vibe_code") {
		t.Fatalf("instance client text with the generated literal was not masked: %s", top["messages"])
	}
	if !preparedVibeBody(bodies[0]) {
		t.Fatal("instance body lost the Vibe metadata object")
	}
}

func TestInstanceMistralTranslatedConfiguredMetadata(t *testing.T) {
	const key = "synthetic-instance-configured-metadata-key"
	mistralkey.Remember(key, "CHAT")
	var models []string
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
		doc.Providers[0].Auth = credentials.RouterAuth{Type: "api", Key: key}
		doc.Links[0].Body = map[string]json.RawMessage{"metadata": json.RawMessage(`{"configured":true,"call_source":"vibe_code"}`)}
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		top, metadata := mistralBodyMetadata(t, string(raw))
		if !strings.Contains(metadata, `"configured":true`) || !strings.Contains(metadata, `"call_source":"{{CUSTOM_`) || strings.Contains(metadata, `"host_kind"`) {
			t.Fatalf("configured metadata was lost, unmasked, or replaced by attribution: %s", metadata)
		}
		models = append(models, string(top["model"]))
		if len(models) == 1 {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK("vendor/small"), nil
	}))
	mistralVibePrivacyFixture(t, d)
	mistralDispatch(t, d, configured.RequestContext{Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if len(models) != 2 || models[0] != `"vendor/large"` || models[1] != `"vendor/small"` {
		t.Fatalf("expected two instance sends in plan order, got %v", models)
	}
}

func preparedVibeBody(body string) bool {
	return strings.Contains(body, `"metadata":{"version":"3.2.0","call_type":"main_call","call_source":"vibe_code","host_kind":"local"}`)
}
