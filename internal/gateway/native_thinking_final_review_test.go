package gateway

import (
	"bytes"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// requireThinkingRefusal requires the typed pre-send refusal, never an ordinary
// strict-payload error.
func requireThinkingRefusal(t *testing.T, err error) *upstream.ThinkingUnsupportedError {
	t.Helper()
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %T %v, want *upstream.ThinkingUnsupportedError", err, err)
	}
	return refusal
}

// TestSelectedMessagesEffortEnablesAdaptive pins repro 1: a selected Required
// requirement may not accompany an effort-only body whose switch was silently
// dropped. The verified Messages spelling for an effort is the adaptive switch
// plus output_config.effort.
func TestSelectedMessagesEffortEnablesAdaptive(t *testing.T) {
	request := matrixRequest(t, protocol.AnthropicMessages,
		`"output_config":{"effort":"medium"}`)
	selected, err := ValidateSelectedRequestResult(request, matrixTargetRoute(protocol.AnthropicMessages, "follow"))
	if err != nil {
		t.Fatal(err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
	}
	requireExactTargetControl(t, protocol.AnthropicMessages, selected.Body,
		`{"output_config":{"effort":"medium"},"thinking":{"type":"adaptive"}}`)
}

// TestSelectedMessagesForcedEffortEnablesAdaptive covers the same contract for
// a route-forced level: the client-intent replacement must enable thinking and
// set the depth in one verified pair.
func TestSelectedMessagesForcedEffortEnablesAdaptive(t *testing.T) {
	request := matrixRequest(t, protocol.OpenAIChat, `"reasoning_effort":"low"`)
	selected, err := ValidateSelectedRequestResult(request, matrixTargetRoute(protocol.AnthropicMessages, "high"))
	if err != nil {
		t.Fatal(err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
	}
	requireExactTargetControl(t, protocol.AnthropicMessages, selected.Body,
		`{"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`)
}

// TestPolicyPreflightKeepsSelectedIntentAndTarget pins repro 2. The policy probe
// must use the exact bound wire target and its resolved level, not reinterpret
// the client's overridden budget against a synthetic follow route.
func TestPolicyPreflightKeepsSelectedIntentAndTarget(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"},
		`{"contents":[{"role":"user","parts":[{"text":"before"}]},{"role":"model","parts":[{"text":"reply"}]}],`+
			`"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}}`)
	route := matrixTargetRoute(protocol.OpenAIChat, "high")
	if err := ValidateSelectedRequestPolicy(request, route); err != nil {
		t.Fatalf("policy preflight rejected the selected target's forced level: %v", err)
	}
}

// TestPolicyPreflightToleratesUnknownThinkingSibling pins the other half of
// repro 2: the probe tolerates an unrelated member of a governed control even
// though the selected level overrides that control's thinking value. The real
// selected body strips the unknown member while preserving the known
// conversation and the forced target level.
func TestPolicyPreflightToleratesUnknownThinkingSibling(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"},
		`{"contents":[{"role":"user","parts":[{"text":"before"}]},{"role":"model","parts":[{"text":"reply"}]}],`+
			`"generationConfig":{"thinkingConfig":{"thinkingBudget":4096,"unknown":true}}}`)
	route := matrixTargetRoute(protocol.OpenAIChat, "high")
	if err := ValidateSelectedRequestPolicy(request, route); err != nil {
		t.Fatalf("policy preflight rejected an unknown thinking sibling: %v", err)
	}
	selected, err := ValidateSelectedRequestResult(request, route)
	if err != nil {
		t.Fatalf("selected request rejected an unknown thinking sibling: %v", err)
	}
	if bytes.Contains(selected.Body, []byte(`"unknown"`)) {
		t.Fatalf("unknown sibling reached the target: %s", selected.Body)
	}
	selectedOptionJSONEqual(t, string(selected.Body),
		`{"messages":[{"content":"before","role":"user"},{"content":"reply","role":"assistant"}],`+
			`"model":"deepseek-v4-1-flash-1017","reasoning_effort":"high","stream":false}`)
}

// TestMistralUnlistedModelIsNotTheEmptyStyleException pins repro 3. The official
// Mistral address has verified field behavior, so a cross-protocol on-without-
// level intent with no exact model row is refused locally instead of guessing a
// Chat switch.
func TestMistralUnlistedModelIsNotTheEmptyStyleException(t *testing.T) {
	route := matrixTargetRoute(protocol.OpenAIChat, "follow")
	route.UpstreamModel = "mistral-large-latest"
	request := matrixRequest(t, protocol.Gemini, `"thinkingConfig":{}`)
	selected, err := ValidateSelectedRequestResult(request, route)
	if err == nil || selected.Body != nil {
		t.Fatalf("cross-protocol bare on admitted: body=%s", selected.Body)
	}
	requireThinkingRefusal(t, err)

	// The same Chat vocabulary is native to a Chat client: following another
	// Chat request keeps the strict controls byte-for-byte.
	chat := matrixRequest(t, protocol.OpenAIChat, `"thinking":{"type":"enabled"}`)
	selected, err = ValidateSelectedRequestResult(chat, route)
	if err != nil {
		t.Fatalf("same-Chat follow was blocked: %v", err)
	}
	if got := selectedBodyTop(t, selected.Body)["thinking"]; string(got) != `{"type":"enabled"}` {
		t.Fatalf("same-Chat follow changed the native control: %s", selected.Body)
	}
}

// TestNativeTargetRulesUseExactIdentity pins repro 4's key: the rule comes from
// protocol + canonical base + configured wire model. A public alias does not
// disturb the exact official target, an unlisted wire model there passes its
// value through, and another protocol gets no protocol-wide guess. A lookalike
// base is an ordinary Responses relay: it never borrows the official address
// policy, and its upstream judges the saved level. The official address policy
// also outranks the legacy gpt-5.2 row, so a Chat source still needs an
// explicit off.
func TestNativeTargetRulesUseExactIdentity(t *testing.T) {
	exact := func() configured.Route {
		route := matrixTargetRoute(protocol.OpenAIResponses, "high")
		route.ModelID = "public-alias"
		return route
	}
	responses := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"x","reasoning":{"effort":"high"}}`)
	selected, err := ValidateSelectedRequestResult(responses, exact())
	if err != nil {
		t.Fatalf("exact target with an unrelated public alias: %v", err)
	}
	requireExactTargetControl(t, protocol.OpenAIResponses, selected.Body, `{"reasoning":{"effort":"high"}}`)

	// A different wire model at the same address is outside the official table,
	// so its level passes through instead of borrowing a narrower row.
	unlisted := exact()
	unlisted.UpstreamModel = "gpt-5.2-mini"
	selected, err = ValidateSelectedRequestResult(responses, unlisted)
	if err != nil {
		t.Fatalf("unlisted exact target refused its own effort: %v", err)
	}
	requireExactTargetControl(t, protocol.OpenAIResponses, selected.Body, `{"reasoning":{"effort":"high"}}`)

	chat := matrixRequest(t, protocol.OpenAIChat, `"reasoning_effort":"high"`)
	selected, err = ValidateSelectedRequestResult(chat, exact())
	if err == nil || selected.Body != nil {
		t.Fatalf("Chat source admitted to the official Responses target: body=%s", selected.Body)
	}
	requireThinkingRefusal(t, err)

	// The official address refused this Chat source above; the relay takes it.
	lookalike := exact()
	lookalike.BaseURL = "https://api.openai.com/v2"
	for _, request := range []ValidatedRequest{responses, chat} {
		selected, err = ValidateSelectedRequestResult(request, lookalike)
		if err != nil {
			t.Fatalf("Responses relay refused a saved level: %v", err)
		}
		requireExactTargetControl(t, protocol.OpenAIResponses, selected.Body, `{"reasoning":{"effort":"high"}}`)
	}

	other := exact()
	other.API, other.BaseURL, other.UpstreamModel = "anthropic-messages", "https://api.openai.com/v1", "gpt-5.2"
	selected, err = ValidateSelectedRequestResult(responses, other)
	if err == nil || selected.Body != nil {
		t.Fatalf("unlisted exact target admitted: body=%s", selected.Body)
	}
	requireThinkingRefusal(t, err)
}

// TestNativeUnknownTargetFollowBoundary pins the official unlisted-model
// boundary: same-protocol controls pass through unchanged, and an explicit
// level is sent as-is so the upstream reports its own model error. A
// cross-protocol intent still has no honest spelling.
func TestNativeUnknownTargetFollowBoundary(t *testing.T) {
	unknown := configured.Route{
		ModelID:       "deepseek-v4.1-flash",
		UpstreamModel: "gpt-5.1",
		API:           "openai-responses",
		BaseURL:       "https://api.openai.com/v1",
		Thinking:      "follow",
		Limit:         configured.Limit{Output: 32768},
	}
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"x","reasoning":{"effort":"minimal"}}`)
	selected, err := ValidateSelectedRequestResult(request, unknown)
	if err != nil {
		t.Fatalf("same-protocol unknown follow was blocked: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("preserved control requirement = %v, want Required", selected.Thinking)
	}
	requireExactTargetControl(t, protocol.OpenAIResponses, selected.Body, `{"reasoning":{"effort":"minimal"}}`)
	top := selectedBodyTop(t, selected.Body)
	if string(top["model"]) != `"gpt-5.1"` || string(top["store"]) != `false` {
		t.Fatalf("preserved body kept the client envelope: %s", selected.Body)
	}

	forced := unknown
	forced.Thinking = "high"
	selected, err = ValidateSelectedRequestResult(request, forced)
	if err != nil {
		t.Fatalf("unlisted official forced level was blocked: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("forced level requirement = %v, want Required", selected.Thinking)
	}
	requireExactTargetControl(t, protocol.OpenAIResponses, selected.Body, `{"reasoning":{"effort":"high"}}`)

	cross := unknown
	cross.API, cross.BaseURL, cross.UpstreamModel = "anthropic-messages", "https://api.anthropic.com", "claude-unknown"
	if selected, err := ValidateSelectedRequestResult(request, cross); err == nil || selected.Body != nil {
		t.Fatalf("unknown cross-protocol intent admitted: body=%s", selected.Body)
	} else {
		requireThinkingRefusal(t, err)
	}
}

// TestOllamaTargetUsesOnlyVerifiedThinkStrings pins the loopback row: only the
// three verified think strings are accepted, including the localhost spelling of
// the same address. A boolean guess and a budget are refusals.
func TestOllamaTargetUsesOnlyVerifiedThinkStrings(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:11434", "http://localhost:11434"} {
		route := configured.Route{
			ModelID:       "deepseek-v4.1-flash",
			UpstreamModel: "gpt-oss:20b",
			API:           "ollama",
			BaseURL:       base,
			Thinking:      "high",
			Limit:         configured.Limit{Output: 32768},
		}
		selected, err := ValidateSelectedRequestResult(matrixRequest(t, protocol.OpenAIChat, ""), route)
		if err != nil {
			t.Fatalf("%s: verified think string rejected: %v", base, err)
		}
		requireExactTargetControl(t, protocol.Ollama, selected.Body, `{"think":"high"}`)
	}

	route := configured.Route{
		ModelID: "deepseek-v4.1-flash", UpstreamModel: "gpt-oss:20b", API: "ollama",
		BaseURL: "http://127.0.0.1:11434", Thinking: "off", Limit: configured.Limit{Output: 32768},
	}
	if selected, err := ValidateSelectedRequestResult(matrixRequest(t, protocol.OpenAIChat, ""), route); err == nil || selected.Body != nil {
		t.Fatalf("Ollama accepted a guessed boolean off: body=%s", selected.Body)
	} else {
		requireThinkingRefusal(t, err)
	}
}
