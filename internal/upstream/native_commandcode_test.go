package upstream

import (
	"encoding/json"
	"testing"

	"sluice/internal/configured"
)

const (
	syntheticSessionHMAC = "synthetic-session-hmac"
	// account-a and account-b are synthetic provider IDs.
	commandCodeGolden = "eddb0acd908368155d00b3cdcf398480cea65e98eed4b6b6af5d578b94fa6808"
)

func validCommandCodeSession(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func commandCodeRoute(api, base, provider string) configured.Route {
	return configured.Route{API: api, BaseURL: base, UpstreamModel: "wire", ProviderID: provider}
}

func TestCommandCodeSessionHeaderAllWireProtocols(t *testing.T) {
	for _, tc := range []struct {
		name, api, base, body string
		stream                bool
	}{
		{
			name: "chat", api: "openai-compatible",
			base: "https://api.commandcode.ai/provider/v1",
			body: `{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`,
		},
		{
			name: "responses", api: "openai-responses",
			base: "https://API.CommandCode.AI:443/provider/v1",
			body: `{"model":"wire","input":"x","stream":false}`,
		},
		{
			name: "messages", api: "anthropic-messages",
			base: "https://api.commandcode.ai/provider/v1",
			body: `{"model":"wire","max_tokens":10,"messages":[{"role":"user","content":"x"}],"stream":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := PrepareNativeRequest(commandCodeRoute(tc.api, tc.base, "account-a"),
				json.RawMessage(tc.body), tc.stream, syntheticTargetKey, syntheticSessionHMAC)
			if err != nil {
				t.Fatal(err)
			}
			if got := prepared.Header.Get(commandCodeSessionHeader); got != commandCodeGolden {
				t.Fatalf("%s = %q, want stable derived value", commandCodeSessionHeader, got)
			}
		})
	}
}

func TestCommandCodeSessionHeaderStablePerSessionAndProvider(t *testing.T) {
	body := json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`)
	prepare := func(session, provider string) string {
		t.Helper()
		prepared, err := PrepareNativeRequest(commandCodeRoute("openai-compatible", "https://api.commandcode.ai/provider/v1", provider),
			body, false, syntheticTargetKey, session)
		if err != nil {
			t.Fatal(err)
		}
		return prepared.Header.Get(commandCodeSessionHeader)
	}

	first := prepare(syntheticSessionHMAC, "account-a")
	again := prepare(syntheticSessionHMAC, "account-a")
	if first != again {
		t.Fatalf("same session/provider changed value: %q != %q", first, again)
	}
	if first != commandCodeGolden {
		t.Fatalf("derived value = %q", first)
	}
	otherSession := prepare("other-session-hmac", "account-a")
	otherProvider := prepare(syntheticSessionHMAC, "account-b")
	if otherSession == first || otherProvider == first {
		t.Fatalf("value did not depend on session/provider: base=%q session=%q provider=%q", first, otherSession, otherProvider)
	}
	if first == syntheticSessionHMAC || otherSession == syntheticSessionHMAC {
		t.Fatal("sent the internal session HMAC itself")
	}
	for _, value := range []string{first, otherSession, otherProvider} {
		if !validCommandCodeSession(value) {
			t.Fatalf("malformed session ID %q", value)
		}
	}
}

func TestCommandCodeSessionHeaderHostExactMatch(t *testing.T) {
	body := json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`)
	for _, base := range []string{
		"https://fake.invalid/v1",
		"https://api.commandcode.ai.example.invalid/provider/v1",
		"https://evilcommandcode.ai/provider/v1",
		"https://sub.api.commandcode.ai/provider/v1",
	} {
		prepared, err := PrepareNativeRequest(commandCodeRoute("openai-compatible", base, "account-a"),
			body, false, syntheticTargetKey, syntheticSessionHMAC)
		if err != nil {
			t.Fatal(err)
		}
		if got := prepared.Header.Get(commandCodeSessionHeader); got != "" {
			t.Fatalf("%s set for %s: %q", commandCodeSessionHeader, base, got)
		}
	}
}

func TestCommandCodeSessionHeaderRandomWhenSessionEmpty(t *testing.T) {
	body := json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`)
	first, err := PrepareNativeRequest(commandCodeRoute("openai-compatible", "https://api.commandcode.ai/provider/v1", "account-a"),
		body, false, syntheticTargetKey, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := PrepareNativeRequest(commandCodeRoute("openai-compatible", "https://api.commandcode.ai/provider/v1", "account-a"),
		body, false, syntheticTargetKey, "")
	if err != nil {
		t.Fatal(err)
	}
	one, two := first.Header.Get(commandCodeSessionHeader), second.Header.Get(commandCodeSessionHeader)
	if !validCommandCodeSession(one) || !validCommandCodeSession(two) {
		t.Fatalf("missing or malformed fallback: %q, %q", one, two)
	}
	if one == two {
		t.Fatal("fallback session ID repeated across requests")
	}
}
