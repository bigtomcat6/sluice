package upstream

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/mistralkey"
	"sluice/internal/requestbudget"
)

const (
	mistralVibeChatKey    = "synthetic-mistral-vibe-chat-key"
	mistralVibeAPIKey     = "synthetic-mistral-vibe-api-key"
	mistralVibeUnknownKey = "synthetic-mistral-vibe-unknown-key"
)

func mistralVibeMetadata(callType string) string {
	return `{"version":"3.2.0","call_type":"` + callType + `","call_source":"vibe_code","host_kind":"local"}`
}

func topField(t *testing.T, body json.RawMessage, field string) json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return top[field]
}

func TestMistralChatEgressEndpoint(t *testing.T) {
	const raw = `{ "store":true, "vendor":{"store":false}, "messages":[{"role":"assistant","reasoning_content":"t","content":null}] }`
	const normalized = `{"messages":[{"content":[{"type":"thinking","thinking":[{"type":"text","text":"t"}]}],"role":"assistant"}],"vendor":{"store":false}}`
	for _, tc := range []struct{ name, api, base, want string }{
		{"official", "openai-compatible", "https://API.MISTRAL.AI:443/v1/", normalized},
		{"different port", "openai-compatible", "https://api.mistral.ai:444/v1", raw},
		{"different path", "openai-compatible", "https://api.mistral.ai/proxy/v1", raw},
		{"suffix lookalike", "openai-compatible", "https://api.mistral.ai.example/v1", raw},
		{"other protocol", "openai-responses", "https://api.mistral.ai/v1", raw},
		{"local proxy", "openai-compatible", "http://127.0.0.1:12345/v1", raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{API: tc.api, BaseURL: tc.base}
			got, err := PrepareNativeRequest(route, json.RawMessage(raw), false, "synthetic-key", "")
			if err != nil || string(got.Body) != tc.want {
				t.Fatalf("body=%s err=%v want=%s", got.Body, err, tc.want)
			}
		})
	}
}

func TestMistralChatEgressStillEnforcesBodyBound(t *testing.T) {
	const raw = `{"messages":[{"role":"assistant","reasoning_content":"t","content":null}]}`
	route := configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
	got, err := PrepareNativeRequestWithin(route, json.RawMessage(raw), false, "synthetic-key", "", int64(len(raw)))
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeTooLarge || got.Body != nil {
		t.Fatalf("expanded body=%s err=%v; want size refusal", got.Body, err)
	}
}

// Each reasoning detail becomes its own text block, so a policy rule anchored
// to one detail's text can still match after normalization.
func TestMistralChatKeepsEachReasoningDetailSeparate(t *testing.T) {
	const raw = `{"messages":[{"role":"assistant","content":"answer","reasoning_details":[{"type":"reasoning.text","text":"FIRST detail"},{"summary":"SECOND detail"},{"text":" "}]}]}`
	const want = `{"messages":[{"content":[{"type":"thinking","thinking":[{"type":"text","text":"FIRST detail"},{"type":"text","text":"SECOND detail"}]},{"type":"text","text":"answer"}],"role":"assistant"}]}`
	route := configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
	got, err := PrepareNativeRequest(route, json.RawMessage(raw), false, "synthetic-key", "")
	if err != nil || string(got.Body) != want {
		t.Fatalf("body=%s err=%v want=%s", got.Body, err, want)
	}
}

// A single legacy field still produces the byte-identical single text block.
func TestMistralChatSingleReasoningTextShapeStable(t *testing.T) {
	const raw = `{"messages":[{"role":"assistant","reasoning_content":"one","content":null}]}`
	const want = `{"messages":[{"content":[{"type":"thinking","thinking":[{"type":"text","text":"one"}]}],"role":"assistant"}]}`
	route := configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
	got, err := PrepareNativeRequest(route, json.RawMessage(raw), false, "synthetic-key", "")
	if err != nil || string(got.Body) != want {
		t.Fatalf("body=%s err=%v want=%s", got.Body, err, want)
	}
}

// A plain body neither reserves nor performs the expansion: the shared
// reservation only sees the caller's assembly hold.
func TestMistralChatPlainBodyDoesNotReserveConversion(t *testing.T) {
	const raw = `{"messages":[{"role":"user","content":"hello"}]}`
	budget := requestbudget.NewBudget(requestbudget.FallbackBudget)
	limits := requestbudget.Limits{HardCap: requestbudget.DefaultHardCap, Budget: budget}
	limits.Hold = limits.NewHold()
	defer limits.Hold.Release()
	assembly := requestbudget.AssemblyBound(int64(len(raw)), 0)
	if err := limits.ReserveConservative(assembly); err != nil {
		t.Fatal(err)
	}
	route := configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
	if _, err := PrepareNativeRequestWithLimits(route, json.RawMessage(raw), false, "synthetic-key", "", limits); err != nil {
		t.Fatalf("plain body refused: %v", err)
	}
	if held := limits.Hold.Representation(); held != assembly {
		t.Fatalf("hold=%d want=%d; a plain body reserved conversion memory", held, assembly)
	}
}

func mistralVibeRoute() configured.Route {
	return configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
}

func TestMistralVibeAttributionMetadata(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	for _, tc := range []struct {
		name     string
		stream   bool
		body     string
		callType string
	}{
		{"non-stream user", false, `{"messages":[{"role":"user","content":"hi"}]}`, "main_call"},
		{"stream user", true, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "main_call"},
		{"tool tail", false, `{"messages":[{"role":"user","content":"hi"},{"role":"tool","content":"result"}]}`, "secondary_call"},
		{"assistant prefill", false, `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"prefill"}]}`, "secondary_call"},
		{"no messages", false, `{"max_tokens":1}`, "secondary_call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := PrepareNativeRequest(mistralVibeRoute(), json.RawMessage(tc.body), tc.stream, mistralVibeChatKey, "")
			if err != nil {
				t.Fatal(err)
			}
			want := mistralVibeMetadata(tc.callType)
			if got := string(topField(t, prepared.Body, "metadata")); got != want {
				t.Fatalf("metadata = %s, want %s", got, want)
			}
			if !strings.Contains(string(prepared.Body), want) {
				t.Fatalf("metadata did not keep its exact byte order: %s", prepared.Body)
			}
			if !prepared.VibeAttribution {
				t.Fatal("prepared request did not mark the generated attribution")
			}
		})
	}
}

func TestMistralVibeAttributionReplacesClientMetadata(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	for _, metadata := range []string{
		`{"user_id":"u1","version":"9"}`,
		`{}`,
		`"plain"`,
		`null`,
		`[1,2]`,
	} {
		t.Run(metadata, func(t *testing.T) {
			body := `{"metadata":` + metadata + `,"messages":[{"role":"user","content":"hi"}]}`
			prepared, err := PrepareNativeRequest(mistralVibeRoute(), json.RawMessage(body), false, mistralVibeChatKey, "")
			if err != nil {
				t.Fatal(err)
			}
			want := mistralVibeMetadata("main_call")
			got := topField(t, prepared.Body, "metadata")
			if string(got) != want {
				t.Fatalf("metadata = %s, want %s", got, want)
			}
			if strings.Contains(string(prepared.Body), "user_id") || strings.Contains(string(prepared.Body), `"version":"9"`) {
				t.Fatalf("client metadata member survived: %s", prepared.Body)
			}
		})
	}
}

func TestMistralVibeAttributionLeavesClientVibeMetadataUntouched(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	const metadata = `{ "call_source" : "vibe_code", "user_id":"u1", "version":"9" }`
	body := `{"metadata":` + metadata + `,"messages":[{"role":"user","content":"hi"}]}`
	prepared, err := PrepareNativeRequest(mistralVibeRoute(), json.RawMessage(body), false, mistralVibeChatKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(prepared.Body) != body {
		t.Fatalf("client Vibe metadata changed: %s", prepared.Body)
	}
	if prepared.VibeAttribution {
		t.Fatal("a client-provided attribution must not be marked as generated")
	}
}

func TestMistralVibeAttributionSkipsAPIAndUnknownKeys(t *testing.T) {
	mistralkey.Remember(mistralVibeAPIKey, mistralkey.API)
	const body = `{"messages":[{"role":"user","content":"hi"}]}`
	for _, key := range []string{mistralVibeAPIKey, mistralVibeUnknownKey} {
		t.Run(key, func(t *testing.T) {
			prepared, err := PrepareNativeRequest(mistralVibeRoute(), json.RawMessage(body), false, key, "")
			if err != nil {
				t.Fatal(err)
			}
			if string(prepared.Body) != body || prepared.VibeAttribution {
				t.Fatalf("non-chat key changed the body: %s", prepared.Body)
			}
		})
	}
}

func TestMistralVibeAttributionSkipsNonMistralBases(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	const body = `{"messages":[{"role":"user","content":"hi"}]}`
	for _, base := range []string{"https://api.mistral.ai/proxy/v1", "https://api.mistral.ai.example/v1", "http://127.0.0.1:12345/v1"} {
		t.Run(base, func(t *testing.T) {
			route := configured.Route{API: "openai-compatible", BaseURL: base}
			prepared, err := PrepareNativeRequest(route, json.RawMessage(body), false, mistralVibeChatKey, "")
			if err != nil {
				t.Fatal(err)
			}
			if string(prepared.Body) != body || prepared.VibeAttribution {
				t.Fatalf("non-Mistral target changed the body: %s", prepared.Body)
			}
		})
	}
}

func TestMistralVibeAttributionConfiguredMetadataWins(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	const body = `{"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name  string
		route configured.Route
	}{
		{"provider", configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1", ProviderBody: map[string]json.RawMessage{"metadata": json.RawMessage(`{"configured":true}`)}}},
		{"model", configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1", ModelBody: map[string]json.RawMessage{"metadata": json.RawMessage(`null`)}}},
		{"endpoint", configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1", EndpointBody: map[string]json.RawMessage{"metadata": json.RawMessage(`{}`)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := PrepareNativeRequest(tc.route, json.RawMessage(body), false, mistralVibeChatKey, "")
			if err != nil {
				t.Fatal(err)
			}
			if string(prepared.Body) != body || prepared.VibeAttribution {
				t.Fatalf("configured metadata did not win: %s", prepared.Body)
			}
		})
	}
}

func TestMistralVibeAttributionPreservesOtherMemberBytes(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	const messages = `[{"role":"user","content":"number","vendor":9007199254740993}]`
	const body = `{"messages":` + messages + `,"vendor":{"keep":true}}`
	prepared, err := PrepareNativeRequest(mistralVibeRoute(), json.RawMessage(body), false, mistralVibeChatKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(topField(t, prepared.Body, "messages")); got != messages {
		t.Fatalf("messages bytes changed: %s", got)
	}
	if got := string(topField(t, prepared.Body, "vendor")); got != `{"keep":true}` {
		t.Fatalf("vendor bytes changed: %s", got)
	}
}

func TestMistralVibeAttributionStillEnforcesBodyBound(t *testing.T) {
	mistralkey.Remember(mistralVibeChatKey, mistralkey.Chat)
	const body = `{"messages":[{"role":"user","content":"hi"}]}`
	prepared, err := PrepareNativeRequestWithin(mistralVibeRoute(), json.RawMessage(body), false, mistralVibeChatKey, "", int64(len(body)))
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr.Code != CodeTooLarge || prepared.Body != nil {
		t.Fatalf("body=%s err=%v; want post-injection size refusal", prepared.Body, err)
	}
}
