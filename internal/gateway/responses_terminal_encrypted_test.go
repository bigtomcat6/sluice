package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// responsesTerminalEncryptedStream omits encrypted_content from every item
// event and carries the sealed reasoning only in the terminal output snapshot.
// This is the shape that forces a reencoding relay to recover the ciphertext
// from response.completed instead of an output_item.done frame.
func responsesTerminalEncryptedStream(sealed string) []byte {
	return []byte("event: response.created\n" +
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_terminal_seal","object":"response","created_at":1,"status":"in_progress","model":"wire-model","output":[]}}` + "\n\n" +
		"event: response.output_item.added\n" +
		`data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs_terminal_seal","summary":[]}}` + "\n\n" +
		"event: response.reasoning_summary_text.delta\n" +
		`data: {"type":"response.reasoning_summary_text.delta","sequence_number":2,"item_id":"rs_terminal_seal","output_index":0,"summary_index":0,"delta":"planning"}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"reasoning","id":"rs_terminal_seal","summary":[{"type":"summary_text","text":"planning"}]}}` + "\n\n" +
		"event: response.output_item.added\n" +
		`data: {"type":"response.output_item.added","sequence_number":4,"output_index":1,"item":{"type":"message","id":"msg_terminal_seal","status":"in_progress","role":"assistant","content":[]}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","sequence_number":5,"item_id":"msg_terminal_seal","output_index":1,"content_index":0,"delta":"answer"}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","sequence_number":6,"output_index":1,"item":{"type":"message","id":"msg_terminal_seal","status":"completed","role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[]}]}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":7,"response":{"id":"resp_terminal_seal","object":"response","created_at":1,"status":"completed","model":"wire-model","output":[{"type":"reasoning","id":"rs_terminal_seal","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"` + sealed + `","status":"completed"},{"type":"message","id":"msg_terminal_seal","status":"completed","role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}` + "\n\n")
}

// terminalReasoningOutput extracts the reasoning item from the client-visible
// terminal snapshot. It is the exact item a second turn would send back.
func terminalReasoningOutput(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) != nil || event.Type != "response.completed" {
			continue
		}
		for _, item := range event.Response.Output {
			var kind struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(item, &kind) == nil && kind.Type == "reasoning" {
				return item
			}
		}
	}
	t.Fatalf("client stream has no terminal reasoning item:\n%s", body)
	return nil
}

func streamEventContains(body []byte, eventType, fragment string) bool {
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type string `json:"type"`
		}
		payload := strings.TrimPrefix(line, "data: ")
		if json.Unmarshal([]byte(payload), &event) == nil && event.Type == eventType &&
			bytes.Contains([]byte(payload), []byte(fragment)) {
			return true
		}
	}
	return false
}

// TestResponsesPrivacyReencodingPreservesTerminalOnlyEncryptedReasoning proves
// that an irrelevant active privacy mapping, which forces the audited reencoder,
// still gives the client the terminal-only sealed reasoning value so the next
// turn can replay it.
func TestResponsesPrivacyReencodingPreservesTerminalOnlyEncryptedReasoning(t *testing.T) {
	const sealed = "SYNTHETIC_TERMINAL_SEALED_REASONING"
	fixture := newPrivacyWordFixture(t, "SYNTHETIC_UNRELATED_PRIVATE_VALUE")
	if !fixture.restorer.CanRestore() {
		t.Fatal("fixture did not establish an active privacy mapping")
	}
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses,
		responsesTerminalEncryptedStream(sealed), false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
		PrivacyRestorer:  fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !streamEventContains(recorder.Body.Bytes(), "response.output_item.done",
		`"encrypted_content":"`+sealed+`"`) {
		t.Fatalf("sealed reasoning missing from the client item.done frame:\n%s", recorder.Body.Bytes())
	}
	reasoning := terminalReasoningOutput(t, recorder.Body.Bytes())
	var item struct {
		ID        string `json:"id"`
		Encrypted string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(reasoning, &item); err != nil {
		t.Fatalf("decode reasoning item: %v", err)
	}
	if item.ID != "rs_terminal_seal" || item.Encrypted != sealed {
		t.Fatalf("terminal reasoning lost its sealed value: %s", reasoning)
	}

	// Second turn: the client replays exactly the item it received.
	request := []byte(`{"model":"build","input":[` + string(reasoning) + `],"stream":true}`)
	validated, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, request)
	if err != nil {
		t.Fatalf("second-turn request rejected: %v", err)
	}
	selected, err := ValidateSelectedRequest(validated, responsesPassthroughRoute())
	if err != nil {
		t.Fatalf("second-turn selected request rejected: %v", err)
	}
	if !bytes.Contains(selected, []byte(`"encrypted_content":"`+sealed+`"`)) {
		t.Fatalf("second-turn request lost the replayed sealed value: %s", selected)
	}
}
