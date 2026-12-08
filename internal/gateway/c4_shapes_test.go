package gateway

import (
	"bytes"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// TestC4RequestsThroughNativeSelection exercises the C4 source shapes on the
// real admission, tools preflight and selected-body paths. Every body is
// synthetic. Same-protocol Responses keeps the raw declaration placement and
// message ids; a foreign target receives the Rust conversion with the resolved
// thinking intent and no presentation hint or history-control leak.
func TestC4RequestsThroughNativeSelection(t *testing.T) {
	t.Run("responses same-wire raw and tools preflight", func(t *testing.T) {
		const body = `{"model":"build","max_output_tokens":128,"reasoning":{"effort":"high","context":"all_turns"},"input":[` +
			`{"type":"message","role":"developer","content":"Synthetic instructions."},` +
			`{"type":"additional_tools","role":"developer","id":"at_01","tools":[{"type":"function","name":"extra","parameters":{"type":"object"}}]},` +
			`{"type":"message","role":"user","id":"msg_user","content":"Synthetic question."}],` +
			`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
		if _, err := FreezeRequestBudget(req, 1000); err != nil {
			t.Fatalf("budget: %v", err)
		}
		needs, err := CandidateSourceNeedsTools(req, responsesPassthroughRoute())
		if err != nil || !needs {
			t.Fatalf("tools=%v err=%v", needs, err)
		}
		selected, err := ValidateSelectedRequestResult(req, responsesPassthroughRoute())
		if err != nil {
			t.Fatalf("selected: %v", err)
		}
		for _, want := range []string{`"additional_tools"`, `"id":"msg_user"`, `"context":"all_turns"`, "Synthetic question."} {
			if !bytes.Contains(selected.Body, []byte(want)) {
				t.Fatalf("same-wire raw body lost %s: %s", want, selected.Body)
			}
		}
		if len(selected.Lossy) != 0 {
			t.Fatalf("same-wire losses = %v", selected.Lossy)
		}

		// A declaration after an assistant answer is history, not new user text.
		pure := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
			`{"model":"build","input":[{"type":"message","role":"assistant","content":"Synthetic answer."},`+
				`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"extra","parameters":{"type":"object"}}]}]}`)
		if pure.TurnKind != "continuation" {
			t.Fatalf("declaration turn = %s", pure.TurnKind)
		}

		for name, raw := range map[string]string{
			"role":     `{"model":"build","input":[{"type":"additional_tools","role":"user","tools":[]},{"role":"user","content":"q"}]}`,
			"tools":    `{"model":"build","input":[{"type":"additional_tools","role":"developer"},{"role":"user","content":"q"}]}`,
			"context":  `{"model":"build","reasoning":{"context":"sometimes"},"input":"q"}`,
			"message":  `{"model":"build","input":[{"type":"message","role":"user","id":7,"content":"q"}]}`,
			"sequence": `{"model":"build","input":[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"additional_tools","role":"developer","tools":[]},{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`,
		} {
			t.Run("reject "+name, func(t *testing.T) {
				if _, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(raw)); err == nil {
					t.Fatal("invalid C4 Responses admission accepted")
				}
			})
		}
	})

	const messagesBody = `{"model":"build","max_tokens":128,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"},` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":true},{"name":"plain","input_schema":{"type":"object"}}],` +
		`"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},` +
		`"messages":[{"role":"user","content":"Synthetic question."}]}`

	t.Run("messages same-wire keeps the history control", func(t *testing.T) {
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, messagesBody)
		if _, err := FreezeRequestBudget(req, 1000); err != nil {
			t.Fatalf("budget: %v", err)
		}
		needs, err := CandidateSourceNeedsTools(req, selectedOptionTarget(t, protocol.AnthropicMessages))
		if err != nil || !needs {
			t.Fatalf("tools=%v err=%v", needs, err)
		}
		selected, err := ValidateSelectedRequestResult(req, selectedOptionTarget(t, protocol.AnthropicMessages))
		if err != nil {
			t.Fatalf("selected: %v", err)
		}
		raw := string(selected.Body)
		if strings.Contains(raw, "defer_loading") || strings.Contains(raw, `"display"`) {
			t.Fatalf("hint leaked to same-wire target: %s", raw)
		}
		for _, want := range []string{`"thinking":{"type":"adaptive"}`, `"output_config":{"effort":"high"}`, `"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`, "Synthetic question."} {
			if !strings.Contains(raw, want) {
				t.Fatalf("same-wire body lost %s: %s", want, selected.Body)
			}
		}
	})

	t.Run("messages cross-wire drops hints and keeps intent", func(t *testing.T) {
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, messagesBody)
		selected, err := ValidateSelectedRequestResult(req, selectedOptionTarget(t, protocol.OpenAIChat))
		if err != nil {
			t.Fatalf("Chat selected: %v", err)
		}
		raw := string(selected.Body)
		for _, unwanted := range []string{"defer_loading", `"display"`, "context_management"} {
			if strings.Contains(raw, unwanted) {
				t.Fatalf("Chat leaked %s: %s", unwanted, selected.Body)
			}
		}
		for _, want := range []string{"Synthetic question.", `"reasoning_effort":"high"`} {
			if !strings.Contains(raw, want) {
				t.Fatalf("Chat lost %s: %s", want, selected.Body)
			}
		}
		if !strings.Contains(strings.Join(selected.Lossy, ","), protocol.LossHintField) {
			t.Fatalf("Chat dropped-hint observation = %v", selected.Lossy)
		}
	})

	t.Run("messages cross-wire display provenance reaches responses", func(t *testing.T) {
		const body = `{"model":"build","max_tokens":128,"thinking":{"type":"disabled","display":"omitted"},` +
			`"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":true}],` +
			`"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},` +
			`"messages":[{"role":"user","content":"Synthetic question."}]}`
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, body)
		selected, err := ValidateSelectedRequestResult(req, officialGatewayRoute("openai-responses", "gpt-5.2", "follow"))
		if err != nil {
			t.Fatalf("Responses selected: %v", err)
		}
		raw := string(selected.Body)
		for _, unwanted := range []string{"defer_loading", `"display"`, "context_management"} {
			if strings.Contains(raw, unwanted) {
				t.Fatalf("Responses leaked %s: %s", unwanted, selected.Body)
			}
		}
		if !strings.Contains(raw, "Synthetic question.") {
			t.Fatalf("Responses lost the user turn: %s", selected.Body)
		}
		if len(selected.Lossy) == 0 {
			t.Fatalf("Responses published no dropped-hint observation: %s", selected.Body)
		}
	})

	t.Run("responses cross-wire drops ids and placement", func(t *testing.T) {
		const body = `{"model":"build","max_output_tokens":128,"reasoning":{"effort":"high","context":"all_turns"},"input":[` +
			`{"type":"additional_tools","role":"developer","id":"at_01","tools":[{"type":"function","name":"extra","parameters":{"type":"object"}}]},` +
			`{"type":"message","role":"user","id":"msg_user","content":"Synthetic question."}]}`
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
		selected, err := ValidateSelectedRequestResult(req, selectedOptionTarget(t, protocol.OpenAIChat))
		if err != nil {
			t.Fatalf("selected: %v", err)
		}
		raw := string(selected.Body)
		for _, unwanted := range []string{"additional_tools", "msg_user", "at_01", `"context":"all_turns"`} {
			if strings.Contains(raw, unwanted) {
				t.Fatalf("converted body leaked %s: %s", unwanted, selected.Body)
			}
		}
		if !strings.Contains(raw, "Synthetic question.") || !strings.Contains(raw, "extra") {
			t.Fatalf("converted body lost content: %s", selected.Body)
		}
	})

	t.Run("messages invalid hints stay refused", func(t *testing.T) {
		for name, raw := range map[string]string{
			"display": `{"model":"build","max_tokens":64,"thinking":{"type":"adaptive","display":"loud"},"messages":[{"role":"user","content":"q"}]}`,
			"defer":   `{"model":"build","max_tokens":64,"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":"yes"}],"messages":[{"role":"user","content":"q"}]}`,
			"context": `{"model":"build","max_tokens":64,"context_management":{"edits":[]},"messages":[{"role":"user","content":"q"}]}`,
		} {
			t.Run(name, func(t *testing.T) {
				req, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.AnthropicMessages}, []byte(raw))
				if err == nil {
					_, err = FreezeRequestBudget(req, 1000)
				}
				if err == nil {
					_, err = CandidateSourceNeedsTools(req, selectedOptionTarget(t, protocol.AnthropicMessages))
				}
				if err == nil {
					t.Fatal("invalid C4 Messages shape accepted")
				}
			})
		}
	})
}
