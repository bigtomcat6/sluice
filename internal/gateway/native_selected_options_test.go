package gateway

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
)

// These fixtures pin the exact seam inputs the Rust request operation must
// reproduce: the frozen intent, the effective max-token choice, the Chat
// reasoning field, the official max-effort grant and the carry restore. Each
// case is expressed as a request plus the route the selected target would
// freeze; the assertions are written by hand, not derived from the output.

func selectedOptionRoute(api, baseURL, model string) configured.Route {
	return configured.Route{
		ModelID:       model,
		UpstreamModel: model,
		API:           api,
		BaseURL:       baseURL,
		Thinking:      "follow",
		Limit:         configured.Limit{Output: 777, Context: 1 << 20},
	}
}

func selectedOptionTarget(t *testing.T, target protocol.ID) configured.Route {
	t.Helper()
	switch target {
	case protocol.OpenAIChat:
		return selectedOptionRoute("openai-compatible", "https://relay-a.example/v1", "wire-chat")
	case protocol.OpenAIResponses:
		return selectedOptionRoute("openai-responses", "https://relay-a.example/v1", "wire-responses")
	case protocol.AnthropicMessages:
		return selectedOptionRoute("anthropic-messages", "https://api.anthropic.com", "claude-opus-4-6")
	case protocol.Gemini:
		return selectedOptionRoute("gemini", "https://generativelanguage.googleapis.com/v1beta", "gemini-2.5-flash")
	case protocol.Ollama:
		return selectedOptionRoute("ollama", "http://127.0.0.1:11434", "gpt-oss:20b")
	}
	t.Fatalf("unknown target %s", target)
	return configured.Route{}
}

func selectedOptionJSONEqual(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("got body is not JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want body is not JSON: %v (%s)", err, want)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("body mismatch\ngot:  %s\nwant: %s", got, want)
	}
}

func selectedOptionBody(t *testing.T, req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64) (json.RawMessage, []string, error) {
	t.Helper()
	var lossy []string
	body, _, _, err := validateSelectedNative(req, route, checkOutputBound, output, nil, &lossy)
	return body, lossy, err
}

func TestSelectedNativeRequestOptionFixtures(t *testing.T) {
	chatSource := func(body string) ValidatedRequest {
		return selectedChatRequest(t, body)
	}
	responsesSource := func(body string) ValidatedRequest {
		return nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
	}

	t.Run("effort across targets", func(t *testing.T) {
		for _, tc := range []struct {
			name, source string
			inbound      protocol.ID
			target       protocol.ID
			want         string
		}{
			{"chat high", `{"model":"build","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high"}`, protocol.OpenAIChat, protocol.OpenAIChat, `{"model":"wire-chat","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","stream":false}`},
			{"messages high", `{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"x"}],"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`, protocol.AnthropicMessages, protocol.AnthropicMessages, `{"model":"claude-opus-4-6","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"stream":false}`},
			{"gemini none", `{"model":"build","input":"x","reasoning":{"effort":"none"}}`, protocol.OpenAIResponses, protocol.Gemini, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`},
			{"ollama high", `{"model":"build","input":"x","reasoning":{"effort":"high"}}`, protocol.OpenAIResponses, protocol.Ollama, `{"model":"gpt-oss:20b","messages":[{"role":"user","content":"x"}],"think":"high","stream":false}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var req ValidatedRequest
				switch tc.inbound {
				case protocol.OpenAIChat:
					req = chatSource(tc.source)
				case protocol.OpenAIResponses:
					req = responsesSource(tc.source)
				case protocol.AnthropicMessages:
					req = nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, tc.source)
				default:
					t.Fatalf("unhandled inbound %s", tc.inbound)
				}
				body, _, err := selectedOptionBody(t, req, selectedOptionTarget(t, tc.target), true, nil)
				if err != nil {
					t.Fatalf("convert: %v", err)
				}
				selectedOptionJSONEqual(t, string(body), tc.want)
			})
		}
	})

	t.Run("max tokens default override zero and overflow", func(t *testing.T) {
		messages := selectedOptionTarget(t, protocol.AnthropicMessages)
		noMax := chatSource(`{"model":"build","messages":[{"role":"user","content":"x"}]}`)

		body, _, err := selectedOptionBody(t, noMax, messages, true, nil)
		if err != nil {
			t.Fatalf("default max tokens: %v", err)
		}
		if got := selectedBodyTop(t, body)["max_tokens"]; string(got) != "777" {
			t.Fatalf("default max_tokens = %s", got)
		}

		override := int64(512)
		body, _, err = selectedOptionBody(t, noMax, messages, false, &override)
		if err != nil {
			t.Fatalf("override max tokens: %v", err)
		}
		if got := selectedBodyTop(t, body)["max_tokens"]; string(got) != "512" {
			t.Fatalf("override max_tokens = %s", got)
		}

		// An explicit zero source value is present and must be rejected as an
		// invalid effective limit, not silently replaced by the default.
		zero := chatSource(`{"model":"build","max_tokens":0,"messages":[{"role":"user","content":"x"}]}`)
		if _, _, err := selectedOptionBody(t, zero, messages, true, nil); err == nil {
			t.Fatal("zero max_tokens admitted")
		} else {
			var ge *Error
			if !errors.As(err, &ge) || ge.Code != CodeInvalidRequest || ge.reason != reasonOutputLimit {
				t.Fatalf("zero max_tokens error = %v", err)
			}
		}

		over := int64(778)
		body, _, err = selectedOptionBody(t, noMax, messages, true, &over)
		if err == nil || body != nil {
			t.Fatalf("overflow override admitted: %s", body)
		}
		var ge *Error
		if !errors.As(err, &ge) || ge.Code != CodeInvalidRequest || ge.reason != reasonOutputLimit {
			t.Fatalf("overflow error = %v", err)
		}

		// The policy view may not know an account limit; a positive placeholder
		// keeps the target shape checkable.
		policy := messages
		policy.Limit.Output = 0
		body, _, err = selectedOptionBody(t, noMax, policy, false, nil)
		if err != nil {
			t.Fatalf("policy max tokens: %v", err)
		}
		if got := selectedBodyTop(t, body)["max_tokens"]; string(got) != "1" {
			t.Fatalf("policy placeholder max_tokens = %s", got)
		}
	})

	t.Run("chat reasoning field follows the exact target", func(t *testing.T) {
		// Responses assistant reasoning history converted to a general Chat
		// target has no exact member: the text is dropped with the fixed
		// thinking loss instead of refusing the whole request.
		history := responsesSource(`{"model":"build","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)
		body, losses, err := selectedOptionBody(t, history, selectedOptionTarget(t, protocol.OpenAIChat), true, nil)
		if err != nil {
			t.Fatalf("general Chat reasoning history: %v", err)
		}
		if strings.Contains(string(body), "reasoning_content") || strings.Contains(string(body), `"plan"`) {
			t.Fatalf("general Chat target carried reasoning history: %s", body)
		}
		if want := []string{protocol.LossThinking}; !reflect.DeepEqual(losses, want) {
			t.Fatalf("general Chat losses = %v, want %v", losses, want)
		}

		// The exact Mistral Chat target owns the reasoning_content field.
		mistral := selectedOptionRoute("openai-compatible", "https://api.mistral.ai/v1", "wire-chat")
		body, losses, err = selectedOptionBody(t, history, mistral, true, nil)
		if err != nil {
			t.Fatalf("mistral reasoning history: %v", err)
		}
		if len(losses) != 0 {
			t.Fatalf("mistral reasoning history losses = %v", losses)
		}
		var top struct {
			Messages []struct {
				Role             string `json:"role"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range top.Messages {
			if m.Role == "assistant" && m.ReasoningContent == "plan" {
				found = true
			}
		}
		if !found {
			t.Fatalf("mistral reasoning_content missing: %s", body)
		}
	})

	t.Run("strict rejects a tool-strict loss", func(t *testing.T) {
		req := chatSource(`{"model":"build","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}},"strict":true}}]}`)
		if _, _, err := selectedOptionBody(t, req, selectedOptionTarget(t, protocol.AnthropicMessages), true, nil); err == nil {
			t.Fatal("strict conversion admitted tool_strict loss")
		} else {
			wantSelectedCode(t, err, CodeUnsupportedFeature)
		}
	})

	t.Run("official max effort grant", func(t *testing.T) {
		official := configured.Route{
			ModelID: "gpt-6.1-terra", UpstreamModel: "gpt-6.1-terra",
			API: "openai-responses", BaseURL: "https://api.openai.com/v1",
			Thinking: "follow", Limit: configured.Limit{Output: 777, Context: 1 << 20},
		}
		req := responsesSource(`{"model":"build","input":"x","reasoning":{"effort":"max"}}`)
		body, _, err := selectedOptionBody(t, req, official, true, nil)
		if err != nil {
			t.Fatalf("official max effort: %v", err)
		}
		if got := string(selectedBodyTop(t, body)["reasoning"]); got != `{"effort":"max"}` {
			t.Fatalf("official effort = %s", got)
		}
	})

	t.Run("carry restore and state mismatch", func(t *testing.T) {
		responses := configured.Route{
			EndpointID: "link-a", ProviderID: "official", ModelID: "gpt-6.1-terra",
			UpstreamModel: "gpt-6.1-terra", API: "openai-responses", BaseURL: "https://api.openai.com/v1",
			Thinking: "follow", Limit: configured.Limit{Output: 777, Context: 1 << 20},
		}
		replacement := "router_replace_aaa"
		record := reasoningcarry.Record{
			Version: 2, Replacement: replacement, Original: "call_original",
			Chain: "same", Model: "link-a", Endpoint: "link-a", Round: "round-1",
			BeforeCall: 0, HasText: true, Phase: "final", HasPhase: true,
			// The record is sealed only for the exact issuer; this is the
			// matching route, so the ciphertext and original IDs must return.
			Issuer: carryIssuer(responses),
			Items: []reasoningcarry.Item{
				{ID: "rs_two", Summary: "second", Ciphertext: "cipher-two"},
				{ID: "rs_one", Summary: "first", Ciphertext: "cipher-one"},
			},
		}
		request := func(id string) ValidatedRequest {
			req := chatSource(`{"model":"link-a","messages":[` +
				`{"role":"user","content":"start"},` +
				`{"role":"assistant","content":"visible","tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
				`{"role":"tool","tool_call_id":"` + id + `","content":"ok"}]}`)
			req.Carry = &ReasoningCarryRequest{records: map[string]reasoningcarry.Record{replacement: record}}
			return req
		}

		body, _, err := selectedOptionBody(t, request(replacement), responses, true, nil)
		if err != nil {
			t.Fatalf("carry restore: %v", err)
		}
		raw := string(body)
		first := strings.Index(raw, `"id":"rs_two"`)
		second := strings.Index(raw, `"id":"rs_one"`)
		call := strings.Index(raw, `"call_original"`)
		visible := strings.Index(raw, `"visible"`)
		if first < 0 || second < 0 || call < 0 || visible < 0 || !(first < second && second < visible && visible < call) {
			t.Fatalf("carry order changed: %s", raw)
		}
		if !strings.Contains(raw, `"phase":"final"`) || !strings.Contains(raw, `"encrypted_content":"cipher-one"`) {
			t.Fatalf("carry metadata changed: %s", raw)
		}

		mismatch := record
		mismatch.BeforeCall = 1
		req := request(replacement)
		req.Carry = &ReasoningCarryRequest{records: map[string]reasoningcarry.Record{replacement: mismatch}}
		if body, _, err := selectedOptionBody(t, req, responses, true, nil); err == nil || len(body) != 0 {
			t.Fatalf("carry position mismatch admitted: %s", body)
		} else {
			wantSelectedCode(t, err, CodeCarryState)
		}
	})
}
