package protocol

import (
	"bytes"
	"testing"
)

const responsesSealedHistoryRequest = `{"model":"m1","max_output_tokens":128,"input":[
 {"type":"message","role":"user","content":"one"},
 {"type":"reasoning","id":"rs_prior","summary":[{"type":"summary_text","text":"private thought"}],"encrypted_content":"SYNTHETIC_SEALED_REASONING"},
 {"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},
 {"type":"message","role":"user","content":"two"}]}`

const messagesSignedHistoryRequest = `{"model":"m1","max_tokens":128,"messages":[
 {"role":"user","content":"one"},
 {"role":"assistant","content":[{"type":"thinking","thinking":"private thought","signature":"SYNTHETIC_THINKING_SIGNATURE"},{"type":"text","text":"answer"}]},
 {"role":"user","content":"two"}]}`

// TestRequestHistoricalThinkingDropsAcrossProtocols names the break where a
// candidate is skipped because an earlier turn's sealed or signed reasoning can
// only be replayed to the protocol that issued it. A target without the field
// drops that history, keeps whatever text it can carry, and reports the loss
// instead of refusing the whole request.
func TestRequestHistoricalThinkingDropsAcrossProtocols(t *testing.T) {
	cases := []struct {
		name           string
		from, to       ID
		body           string
		reasoningField string
		wantLoss       []string
		contains       []string
		absent         []string
	}{
		{
			name: "responses sealed reasoning to chat without a reasoning field",
			from: OpenAIResponses, to: OpenAIChat,
			body:     responsesSealedHistoryRequest,
			wantLoss: []string{LossThinking, LossThinkingSignature},
			contains: []string{`"content":"answer"`},
			absent:   []string{"private thought", "SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "responses sealed reasoning to chat with a reasoning field keeps the summary",
			from: OpenAIResponses, to: OpenAIChat,
			body:           responsesSealedHistoryRequest,
			reasoningField: "reasoning_content",
			wantLoss:       []string{LossThinkingSignature},
			contains:       []string{`"reasoning_content":"private thought"`},
			absent:         []string{"SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "responses sealed reasoning to messages",
			from: OpenAIResponses, to: AnthropicMessages,
			body:     responsesSealedHistoryRequest,
			wantLoss: []string{LossThinking, LossThinkingSignature},
			contains: []string{`"text":"answer"`, `"max_tokens":128`},
			absent:   []string{"private thought", "SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "responses sealed reasoning to gemini",
			from: OpenAIResponses, to: Gemini,
			body:     responsesSealedHistoryRequest,
			wantLoss: []string{LossThinking, LossThinkingSignature},
			contains: []string{`"text":"answer"`},
			absent:   []string{"private thought", "SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "responses sealed reasoning to ollama keeps the summary",
			from: OpenAIResponses, to: Ollama,
			body:     responsesSealedHistoryRequest,
			wantLoss: []string{LossThinkingSignature},
			contains: []string{`"thinking":"private thought"`},
			absent:   []string{"SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "messages signed thinking to chat without a reasoning field",
			from: AnthropicMessages, to: OpenAIChat,
			body:     messagesSignedHistoryRequest,
			wantLoss: []string{LossThinking, LossThinkingSignature},
			contains: []string{`"content":"answer"`},
			absent:   []string{"private thought", "SYNTHETIC_THINKING_SIGNATURE"},
		},
		{
			name: "messages signed thinking to ollama keeps the text",
			from: AnthropicMessages, to: Ollama,
			body:     messagesSignedHistoryRequest,
			wantLoss: []string{LossThinkingSignature},
			contains: []string{`"thinking":"private thought"`},
			absent:   []string{"SYNTHETIC_THINKING_SIGNATURE"},
		},
		{
			name: "responses sealed reasoning stays with responses",
			from: OpenAIResponses, to: OpenAIResponses,
			body:     responsesSealedHistoryRequest,
			contains: []string{"private thought", "SYNTHETIC_SEALED_REASONING"},
		},
		{
			name: "messages signed thinking stays with messages",
			from: AnthropicMessages, to: AnthropicMessages,
			body:     messagesSignedHistoryRequest,
			contains: []string{"private thought", "SYNTHETIC_THINKING_SIGNATURE"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Strict is the selected-target mode. Dropping historical reasoning is
			// allowed and recorded; it must not become a strict conversion error.
			opts := RequestOptions{Model: "wire-large", Strict: true, ChatReasoningField: tc.reasoningField}
			res, err := ConvertRequest(tc.from, tc.to, []byte(tc.body), opts)
			if err != nil {
				t.Fatalf("%s->%s: %v", tc.from, tc.to, err)
			}
			if len(res.Lossy) != len(tc.wantLoss) {
				t.Fatalf("loss labels = %v, want %v; body=%s", res.Lossy, tc.wantLoss, res.Body)
			}
			for i := range tc.wantLoss {
				if res.Lossy[i] != tc.wantLoss[i] {
					t.Fatalf("loss labels = %v, want %v; body=%s", res.Lossy, tc.wantLoss, res.Body)
				}
			}
			for _, want := range tc.contains {
				if !bytes.Contains(res.Body, []byte(want)) {
					t.Fatalf("body does not contain %q: %s", want, res.Body)
				}
			}
			for _, absent := range tc.absent {
				if bytes.Contains(res.Body, []byte(absent)) {
					t.Fatalf("body leaks dropped reasoning %q: %s", absent, res.Body)
				}
			}
		})
	}
}

// TestRequestStrictStillRejectsOtherLosses guards the boundary of the
// historical-thinking relaxation: signed non-thinking content and ordinary
// strict losses keep their existing refusal.
func TestRequestStrictStillRejectsOtherLosses(t *testing.T) {
	signedCall := &Request{
		Model: "m1",
		Messages: []Message{{
			Role:  RoleAssistant,
			Parts: []Part{{Kind: PartToolCall, ID: "call_1", Name: "read_file", ArgsText: `{}`, Signature: "SYNTHETIC_TOOL_SIGNATURE", Origin: Gemini}},
		}},
	}
	if _, _, err := EncodeRequest(OpenAIChat, signedCall, RequestOptions{Strict: true}); err == nil {
		t.Fatal("a signed non-thinking part was dropped")
	} else if _, ok := err.(*Error); !ok || err.(*Error).Code != CodeUnsupported {
		t.Fatalf("signed non-thinking part error = %v, want unsupported", err)
	}

	chatStop := []byte(`{"model":"m1","messages":[{"role":"user","content":"one"}],"stop":["STOP"]}`)
	if _, err := ConvertRequest(OpenAIChat, OpenAIResponses, chatStop, RequestOptions{Strict: true}); err == nil {
		t.Fatal("an unrelated strict loss was allowed")
	}
}
