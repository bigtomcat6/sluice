package usage

import (
	"encoding/json"
	"testing"

	"sluice/internal/protocol"
)

func ptr(v int64) *int64 { return &v }

func ptrValue(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func TestAnswerTPSUsageReasoning(t *testing.T) {
	t.Run("native five protocols carry reasoning", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			id           protocol.ID
			raw          string
			output, want *int64
		}{
			{"chat", protocol.OpenAIChat, `{"usage":{"prompt_tokens":10,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":0}}}`, ptr(1), ptr(0)},
			{"chat missing", protocol.OpenAIChat, `{"usage":{"prompt_tokens":10,"completion_tokens":1}}`, ptr(1), nil},
			{"chat null", protocol.OpenAIChat, `{"usage":{"prompt_tokens":10,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":null}}}`, ptr(1), nil},
			{"chat reasoning over output", protocol.OpenAIChat, `{"usage":{"prompt_tokens":10,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":9}}}`, ptr(1), ptr(9)},
			{"responses", protocol.OpenAIResponses, `{"response":{"usage":{"input_tokens":5,"output_tokens":4,"output_tokens_details":{"reasoning_tokens":0}}}}`, ptr(4), ptr(0)},
			{"responses missing", protocol.OpenAIResponses, `{"response":{"usage":{"input_tokens":5,"output_tokens":4}}}`, ptr(4), nil},
			{"anthropic no reasoning", protocol.AnthropicMessages, `{"message":{"usage":{"input_tokens":3,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":2}}}`, ptr(2), nil},
			{"gemini", protocol.Gemini, `{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"thoughtsTokenCount":0}}`, ptr(2), ptr(0)},
			{"gemini missing thoughts", protocol.Gemini, `{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`, nil, nil},
			{"ollama no reasoning", protocol.Ollama, `{"prompt_eval_count":5,"eval_count":4}`, ptr(4), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				observation := NormalizeNative(tc.id, json.RawMessage(tc.raw))
				if observation.State == UsageInvalid {
					t.Fatalf("valid usage became invalid: %+v", observation)
				}
				if !ptrEqual(observation.Usage.OutputTokens, tc.output) || !ptrEqual(observation.Usage.ReasoningTokens, tc.want) {
					t.Fatalf("output=%v reasoning=%v, want output=%v reasoning=%v", ptrValue(observation.Usage.OutputTokens), ptrValue(observation.Usage.ReasoningTokens), ptrValue(tc.output), ptrValue(tc.want))
				}
			})
		}
	})

	t.Run("chat normalize carries reasoning leniently", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			raw       string
			state     UsageState
			reasoning *int64
		}{
			{"known zero", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`, UsageComplete, ptr(0)},
			{"missing", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}`, UsageComplete, nil},
			{"null", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":null}}`, UsageComplete, nil},
			// A malformed new count must not turn the legacy record invalid.
			{"negative", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":-1}}`, UsageComplete, nil},
			{"oversize", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":9223372036854775808}}`, UsageComplete, nil},
			{"wrong type", `{"prompt_tokens":1,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":"3"}}`, UsageComplete, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				u, state, err := NormalizeChat(json.RawMessage(tc.raw))
				if err != nil || state != tc.state || !ptrEqual(u.ReasoningTokens, tc.reasoning) {
					t.Fatalf("state=%s reasoning=%v err=%v, want %s %v", state, ptrValue(u.ReasoningTokens), err, tc.state, ptrValue(tc.reasoning))
				}
			})
		}
	})

	t.Run("merge keeps cumulative reasoning and sticky invalid", func(t *testing.T) {
		first := NormalizeNative(protocol.OpenAIChat, json.RawMessage(`{"usage":{"prompt_tokens":10,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":0}}}`))
		later := NormalizeNative(protocol.OpenAIChat, json.RawMessage(`{"usage":{"completion_tokens":4}}`))
		merged := MergeNative(first, later)
		if merged.State == UsageInvalid || merged.Usage.OutputTokens == nil || *merged.Usage.OutputTokens != 4 ||
			merged.Usage.ReasoningTokens == nil || *merged.Usage.ReasoningTokens != 0 {
			t.Fatalf("merge lost a cumulative count: %+v", merged)
		}
		invalid := NormalizeNative(protocol.OpenAIChat, json.RawMessage(`{"usage":{"completion_tokens":-1}}`))
		merged = MergeNative(merged, invalid)
		if merged.State != UsageInvalid || merged.Usage.PromptTokens != nil || merged.Usage.OutputTokens != nil || merged.Usage.ReasoningTokens != nil {
			t.Fatalf("invalid was not sticky or retained counts: %+v", merged)
		}
	})

	t.Run("legacy three-counter state is unchanged", func(t *testing.T) {
		// Reasoning alone never completes the old record, and a lone reasoning
		// count keeps the old missing state rather than inventing partial usage.
		observation := NormalizeNative(protocol.Gemini, json.RawMessage(`{"usageMetadata":{"thoughtsTokenCount":0}}`))
		if observation.State != UsageMissing {
			t.Fatalf("lone reasoning changed legacy state: %+v", observation)
		}
		observation = NormalizeNative(protocol.Gemini, json.RawMessage(`{"usageMetadata":{"candidatesTokenCount":3,"thoughtsTokenCount":0}}`))
		if observation.State != UsagePartial {
			t.Fatalf("legacy partial state = %s, want partial", observation.State)
		}
	})

	t.Run("invalid reasoning keeps the existing native invalid behavior", func(t *testing.T) {
		// protocol.ReadUsage already invalidated this report before this package
		// existed; the new metric must not add a leniency path for native usage.
		for _, raw := range []string{
			`{"usage":{"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":9223372036854775808}}}`,
			`{"usage":{"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":-1}}}`,
			`{"usage":{"completion_tokens":1,"completion_tokens_details":[]}}`,
		} {
			observation := NormalizeNative(protocol.OpenAIChat, json.RawMessage(raw))
			if observation.State != UsageInvalid || observation.Usage.ReasoningTokens != nil || observation.Usage.OutputTokens != nil {
				t.Fatalf("%s: %+v", raw, observation)
			}
		}
	})

	t.Run("invalid native counts keep old invalid semantics", func(t *testing.T) {
		for _, raw := range []string{`{"usage":{"prompt_tokens":-1}}`, `{"usage":{"prompt_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}`} {
			observation := NormalizeNative(protocol.OpenAIChat, json.RawMessage(raw))
			if observation.State != UsageInvalid || observation.Usage.ReasoningTokens != nil {
				t.Fatalf("%s: %+v", raw, observation)
			}
		}
	})
}
