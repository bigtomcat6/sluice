package upstream

import (
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/requestbudget"
)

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
