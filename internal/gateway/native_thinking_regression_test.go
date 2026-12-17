package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func requireExactTargetControl(t *testing.T, target protocol.ID, body []byte, want string) {
	t.Helper()
	if got := matrixThinkingControls(t, target, body); got != want {
		t.Fatalf("%s received %s, want %s; body=%s", target, got, want, body)
	}
}

// TestSelectedNativeRequiredThinkingRegressions pins the five must-send cases
// from the provider-compatibility task: their cells are marked must-send in the
// matrix, so any local rejection here is a failure.
func TestSelectedNativeRequiredThinkingRegressions(t *testing.T) {
	t.Run("Gemini budget 4096 follows route high into Chat", func(t *testing.T) {
		request := matrixRequest(t, protocol.Gemini, `"thinkingConfig":{"thinkingBudget":4096}`)
		route := matrixTargetRoute(protocol.OpenAIChat, "high")
		selected, err := ValidateSelectedRequestResult(request, route)
		if err != nil {
			t.Fatalf("must-send cell rejected: %v", err)
		}
		if selected.Thinking != upstream.ThinkingSendRequired {
			t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
		}
		requireExactTargetControl(t, protocol.OpenAIChat, selected.Body, `{"reasoning_effort":"high"}`)
	})

	t.Run("Gemini budget 4096 with route off stays off in Chat", func(t *testing.T) {
		request := matrixRequest(t, protocol.Gemini, `"thinkingConfig":{"thinkingBudget":4096}`)
		route := matrixTargetRoute(protocol.OpenAIChat, "off")
		selected, err := ValidateSelectedRequestResult(request, route)
		if err != nil {
			t.Fatalf("must-send cell rejected: %v", err)
		}
		if selected.Thinking != upstream.ThinkingSendNotRequired {
			t.Fatalf("frozen requirement = %v, want NotRequired", selected.Thinking)
		}
		requireExactTargetControl(t, protocol.OpenAIChat, selected.Body, `{"reasoning_effort":"none"}`)
	})

	t.Run("Gemini budget 0 with route high goes high in Chat", func(t *testing.T) {
		request := matrixRequest(t, protocol.Gemini, `"thinkingConfig":{"thinkingBudget":0}`)
		route := matrixTargetRoute(protocol.OpenAIChat, "high")
		selected, err := ValidateSelectedRequestResult(request, route)
		if err != nil {
			t.Fatalf("must-send cell rejected: %v", err)
		}
		if selected.Thinking != upstream.ThinkingSendRequired {
			t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
		}
		requireExactTargetControl(t, protocol.OpenAIChat, selected.Body, `{"reasoning_effort":"high"}`)
	})

	t.Run("Messages adaptive medium with route high goes high in Chat", func(t *testing.T) {
		request := matrixRequest(t, protocol.AnthropicMessages,
			`"thinking":{"type":"adaptive"},"output_config":{"effort":"medium"}`)
		route := matrixTargetRoute(protocol.OpenAIChat, "high")
		selected, err := ValidateSelectedRequestResult(request, route)
		if err != nil {
			t.Fatalf("must-send cell rejected: %v", err)
		}
		if selected.Thinking != upstream.ThinkingSendRequired {
			t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
		}
		requireExactTargetControl(t, protocol.OpenAIChat, selected.Body, `{"reasoning_effort":"high"}`)
	})

	t.Run("forced high reaches Ollama", func(t *testing.T) {
		// The official Responses target deliberately refuses a non-Responses
		// source, so its forced-high must-send coverage lives in the matrix's
		// Responses-source cells instead.
		request := matrixRequest(t, protocol.OpenAIChat, `"reasoning_effort":"high"`)
		route := matrixTargetRoute(protocol.Ollama, "high")
		selected, err := ValidateSelectedRequestResult(request, route)
		if err != nil {
			t.Fatalf("must-send cell rejected: %v", err)
		}
		if selected.Thinking != upstream.ThinkingSendRequired {
			t.Fatalf("frozen requirement = %v, want Required", selected.Thinking)
		}
		requireExactTargetControl(t, protocol.Ollama, selected.Body, `{"think":"high"}`)
	})
}

// TestSelectedNativeForcedThinkingToleratesUnknownSiblings pins the boundary: a
// forced level replaces only the governed thinking control. Unknown members and
// future variants elsewhere in the request are stripped instead of being
// rejected or misreported as a target thinking refusal. The known conversation
// and forced level survive in the outbound body.
func TestSelectedNativeForcedThinkingToleratesUnknownSiblings(t *testing.T) {
	const crossWireWant = `{"max_tokens":32768,"messages":[{"content":[{"text":"x","type":"text"}],"role":"user"}],` +
		`"model":"claude-opus-4-6","output_config":{"effort":"high"},"stream":false,"thinking":{"type":"adaptive"}}`
	const messagesWant = `{"model":"claude-opus-4-6","max_tokens":32768,` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],` +
		`"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"stream":false}`
	cases := []struct {
		name    string
		context configured.RequestContext
		body    string
		want    string
	}{
		{"responses reasoning sibling",
			configured.RequestContext{Protocol: protocol.OpenAIResponses},
			`{"model":"build","input":"x","reasoning":{"effort":"low","unknown":true}}`,
			crossWireWant},
		// The Chat case uses a future response-format variant that the older
		// strict source conversion rejected, so it exercises the new tolerance
		// rather than a control member the source decoder already ignored.
		{"chat unknown response format sibling",
			configured.RequestContext{Protocol: protocol.OpenAIChat},
			`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"low","response_format":{"type":"future","unknown":true}}`,
			crossWireWant},
		{"messages thinking sibling",
			configured.RequestContext{Protocol: protocol.AnthropicMessages},
			`{"model":"build","max_tokens":32768,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled","budget_tokens":4096,"unknown":true}}`,
			messagesWant},
		{"messages output_config sibling",
			configured.RequestContext{Protocol: protocol.AnthropicMessages},
			`{"model":"build","max_tokens":32768,"messages":[{"role":"user","content":"x"}],"output_config":{"effort":"low","unknown":true}}`,
			messagesWant},
		{"gemini thinking sibling",
			configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"},
			`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":4096,"unknown":true}}}`,
			crossWireWant},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := nativeRequest(t, tc.context, tc.body)
			selected, err := ValidateSelectedRequestResult(request, matrixTargetRoute(protocol.AnthropicMessages, "high"))
			if err != nil {
				t.Fatalf("unknown sibling was rejected: %v", err)
			}
			if bytes.Contains(selected.Body, []byte(`"unknown"`)) {
				t.Fatalf("unknown sibling reached the target: %s", selected.Body)
			}
			selectedOptionJSONEqual(t, string(selected.Body), tc.want)
		})
	}
}

// TestSelectedNativeForcedThinkingRefusesKnownChatReasoningSibling keeps the
// known cross-protocol Chat reasoning field refused even under a forced level.
// It is not an unknown extension, and must not be misreported as a target
// thinking refusal.
func TestSelectedNativeForcedThinkingRefusesKnownChatReasoningSibling(t *testing.T) {
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat},
		`{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning":{"effort":"low","unknown":true}}`)
	selected, err := ValidateSelectedRequestResult(request, matrixTargetRoute(protocol.AnthropicMessages, "high"))
	if err == nil || selected.Body != nil {
		t.Fatalf("known Chat reasoning sibling admitted: body=%s err=%v", selected.Body, err)
	}
	var refusal *upstream.ThinkingUnsupportedError
	if errors.As(err, &refusal) {
		t.Fatalf("known Chat reasoning sibling became a thinking refusal: %v", err)
	}
	wantSelectedCode(t, err, CodeUnsupportedFeature)
}

// TestSelectedNativeThinkingPrecedenceOverlayThenClient pins the selected
// integration order. A forced level wins over an overlay that conflicts with
// it; during follow the overlay owns the intent over the client's control.
func TestSelectedNativeThinkingPrecedenceOverlayThenClient(t *testing.T) {
	base := func() configured.Route {
		return configured.Route{
			ModelID:       "deepseek-v4.1-flash",
			UpstreamModel: "claude-opus-4-6",
			API:           "anthropic-messages",
			BaseURL:       "https://api.anthropic.com",
			Limit:         configured.Limit{Output: 32768},
		}
	}
	request := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":32768,"messages":[{"role":"user","content":"x"}],`+
			`"output_config":{"effort":"high"}}`)

	route := base()
	route.Thinking = "high"
	route.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"disabled"}`)}
	selected, err := ValidateSelectedRequestResult(request, route)
	if err != nil {
		t.Fatalf("forced level lost to overlay: %v", err)
	}
	requireExactTargetControl(t, protocol.AnthropicMessages, selected.Body,
		`{"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`)

	route = base()
	route.Thinking = "follow"
	route.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"disabled"}`)}
	selected, err = ValidateSelectedRequestResult(request, route)
	if err != nil {
		t.Fatalf("overlay intent rejected: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendNotRequired {
		t.Fatalf("overlay off requirement = %v, want NotRequired", selected.Thinking)
	}
	requireExactTargetControl(t, protocol.AnthropicMessages, selected.Body,
		`{"thinking":{"type":"disabled"}}`)
}

// TestEvaluateCandidateCarriesFrozenThinkingRequirement pins the producer
// boundary: the requirement frozen while building the candidate body is part
// of the candidate evaluation, not recomputed by a later relay from the wire.
func TestEvaluateCandidateCarriesFrozenThinkingRequirement(t *testing.T) {
	route := matrixTargetRoute(protocol.OpenAIChat, "high")
	route.Limit.Context = 1 << 20
	request := matrixRequest(t, protocol.Gemini, `"thinkingConfig":{"thinkingBudget":4096}`)

	evaluation, err := EvaluateCandidate(request, route, RequestBudget{Output: route.Limit.Output})
	if err != nil {
		t.Fatalf("EvaluateCandidate: %v", err)
	}
	if evaluation.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("candidate requirement = %v, want Required", evaluation.Thinking)
	}
	requireExactTargetControl(t, protocol.OpenAIChat, evaluation.Body, `{"reasoning_effort":"high"}`)
}

func TestSelectedThinkingRequirementDistinguishesUnset(t *testing.T) {
	chatSource := matrixRequest(t, protocol.OpenAIChat, "")
	unknownChat := configured.Route{
		API:           "openai-compatible",
		BaseURL:       "https://unknown.example.test/v1",
		UpstreamModel: "wire",
		Limit:         configured.Limit{Output: 32768},
	}
	selected, err := ValidateSelectedRequestResult(chatSource, unknownChat)
	if err != nil {
		t.Fatalf("unknown Chat target follow without intent: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendUnset {
		t.Fatalf("unknown Chat default-on = %v, want Unset", selected.Thinking)
	}

	selected, err = ValidateSelectedRequestResult(matrixRequest(t, protocol.OpenAIChat, `"reasoning_effort":"max"`), unknownChat)
	if err != nil {
		t.Fatalf("unknown Chat target raw max: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("unknown Chat target raw max = %v, want Required", selected.Thinking)
	}

	selected, err = ValidateSelectedRequestResult(chatSource, matrixTargetRoute(protocol.OpenAIChat, "follow"))
	if err != nil {
		t.Fatalf("known default-on Chat target: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("known default-on Chat target = %v, want Required", selected.Thinking)
	}

	selected, err = ValidateSelectedRequestResult(matrixRequest(t, protocol.OpenAIChat, `"reasoning_effort":"none"`),
		matrixTargetRoute(protocol.OpenAIChat, "follow"))
	if err != nil {
		t.Fatalf("known Chat target explicit off: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendNotRequired {
		t.Fatalf("known Chat target explicit off = %v, want NotRequired", selected.Thinking)
	}

	selected, err = ValidateSelectedRequestResult(chatSource, matrixTargetRoute(protocol.Gemini, "follow"))
	if err != nil {
		t.Fatalf("native target follow without intent: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendUnset {
		t.Fatalf("native target follow without intent = %v, want Unset", selected.Thinking)
	}

	selected, err = ValidateSelectedRequestResult(matrixRequest(t, protocol.OpenAIResponses, `"reasoning":{"effort":"none"}`),
		matrixTargetRoute(protocol.OpenAIResponses, "follow"))
	if err != nil {
		t.Fatalf("native target explicit off: %v", err)
	}
	if selected.Thinking != upstream.ThinkingSendNotRequired {
		t.Fatalf("native target explicit off = %v, want NotRequired", selected.Thinking)
	}
}
