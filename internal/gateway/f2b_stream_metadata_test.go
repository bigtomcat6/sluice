package gateway

// F2b stream metadata regression cases.
//
// These tests pin the Go baseline for the three event fields the Rust stream
// boundary must carry before the native stream switch: the Responses assistant
// phase (including a late output_item.done and the terminal snapshot), the
// finite InputTransformations observation (which must never reach the client
// wire), and Gemini native part shape/grouping/signature. They deliberately use
// the ordinary Relay entry point with the production Go code provided by the
// test build; they do not select or model a Rust backend.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

// f2bPhase is one Responses assistant-message phase member: absent, explicit
// null, or a string value. Keeping presence separate from the zero string is
// what distinguishes a missing phase from `"phase":""`.
type f2bPhase struct {
	present bool
	null    bool
	value   string
}

func f2bPhaseValue(value string) f2bPhase {
	return f2bPhase{present: true, value: value}
}

func f2bPhaseNull() f2bPhase {
	return f2bPhase{present: true, null: true}
}

func (p f2bPhase) set(item map[string]any) {
	if !p.present {
		return
	}
	if p.null {
		item["phase"] = nil
		return
	}
	item["phase"] = p.value
}

func f2bReadPhase(object map[string]any) f2bPhase {
	raw, ok := object["phase"]
	if !ok {
		return f2bPhase{}
	}
	if raw == nil {
		return f2bPhaseNull()
	}
	value, _ := raw.(string)
	return f2bPhaseValue(value)
}

func (p f2bPhase) String() string {
	switch {
	case !p.present:
		return "absent"
	case p.null:
		return "null"
	default:
		return `"` + p.value + `"`
	}
}

func f2bSSEWire(t *testing.T, events ...map[string]any) []byte {
	t.Helper()
	var wire bytes.Buffer
	for _, event := range events {
		kind, _ := event["type"].(string)
		if kind == "" {
			t.Fatalf("synthetic Responses event has no type: %#v", event)
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal synthetic Responses event %q: %v", kind, err)
		}
		wire.WriteString("event: ")
		wire.WriteString(kind)
		wire.WriteString("\ndata: ")
		wire.Write(data)
		wire.WriteString("\n\n")
	}
	return wire.Bytes()
}

func f2bResponsesMessageItem(phase f2bPhase, text, status string) map[string]any {
	item := map[string]any{
		"type":   "message",
		"id":     "msg_upstream_phase",
		"status": status,
		"role":   "assistant",
		"content": []any{
			map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
		},
	}
	phase.set(item)
	return item
}

// f2bResponsesPhaseWire builds one otherwise identical Responses stream whose
// message item can declare a phase independently at item add, item done and the
// terminal snapshot.
func f2bResponsesPhaseWire(t *testing.T, added, done, terminal f2bPhase) []byte {
	t.Helper()
	addedItem := f2bResponsesMessageItem(added, "", "in_progress")
	addedItem["content"] = []any{}
	return f2bSSEWire(t,
		map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": "resp_upstream_phase", "object": "response", "model": "wire-model",
				"status": "in_progress", "output": []any{},
			},
		},
		map[string]any{
			"type": "response.output_item.added", "output_index": 0, "item": addedItem,
		},
		map[string]any{
			"type": "response.content_part.added", "item_id": "msg_upstream_phase",
			"output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		},
		map[string]any{
			"type": "response.output_text.delta", "item_id": "msg_upstream_phase",
			"output_index": 0, "content_index": 0, "delta": "Hi",
		},
		map[string]any{
			"type": "response.output_text.done", "item_id": "msg_upstream_phase",
			"output_index": 0, "content_index": 0, "text": "Hi",
		},
		map[string]any{
			"type": "response.content_part.done", "item_id": "msg_upstream_phase",
			"output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "Hi", "annotations": []any{}},
		},
		map[string]any{
			"type": "response.output_item.done", "output_index": 0,
			"item": f2bResponsesMessageItem(done, "Hi", "completed"),
		},
		map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp_upstream_phase", "object": "response", "model": "wire-model",
				"status": "completed",
				"output": []any{f2bResponsesMessageItem(terminal, "Hi", "completed")},
				"usage":  map[string]any{"input_tokens": 3, "output_tokens": 4},
			},
		},
	)
}

// f2bPhaseStages reads the three client-visible phase observations from one
// Responses stream: the item as opened, the item as closed, and the completed
// snapshot. The client stream must contain each stage exactly once.
func f2bPhaseStages(t *testing.T, wire []byte) (added, done, final f2bPhase) {
	t.Helper()
	var addedSeen, doneSeen, finalSeen bool
	for _, frame := range strings.Split(string(wire), "\n\n") {
		if strings.TrimSpace(frame) == "" {
			continue
		}
		var data []byte
		for _, line := range strings.Split(frame, "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok {
				data = append(data, payload...)
			}
		}
		if len(data) == 0 {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("client frame is not one JSON object: %v\n%s", err, data)
		}
		kind, _ := event["type"].(string)
		switch kind {
		case "response.output_item.added":
			item, _ := event["item"].(map[string]any)
			added, addedSeen = f2bReadPhase(item), true
		case "response.output_item.done":
			item, _ := event["item"].(map[string]any)
			done, doneSeen = f2bReadPhase(item), true
		case "response.completed":
			response, _ := event["response"].(map[string]any)
			output, _ := response["output"].([]any)
			if len(output) != 1 {
				t.Fatalf("terminal snapshot has %d output items, want one", len(output))
			}
			item, _ := output[0].(map[string]any)
			final, finalSeen = f2bReadPhase(item), true
		}
	}
	if !addedSeen || !doneSeen || !finalSeen {
		t.Fatalf("client stream missing phase stages: added=%t done=%t final=%t\n%s", addedSeen, doneSeen, finalSeen, wire)
	}
	return added, done, final
}

func f2bResponsesRelayWithRestorer(t *testing.T, body []byte, restorer *privacy.Restorer) (RelayResult, []byte) {
	t.Helper()
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
		PrivacyRestorer:  restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("Responses stream terminal=%s err=%v result=%+v\n%s", result.TerminalState, err, result, recorder.Body.String())
	}
	return result, recorder.Body.Bytes()
}

// The phase tri-state must survive the Go event path independently at item add,
// item done and the terminal snapshot. A phase first observed late (item done or
// only the terminal) updates the retained message; the terminal snapshot wins
// when it carries a different tri-state. The restorer can restore a mapping, so
// the test exercises the codec path rather than the raw same-wire bypass.
func TestF2bResponsesStreamPhaseBoundaries(t *testing.T) {
	cases := []struct {
		name                  string
		added, done, terminal f2bPhase
		wantAdded, wantDone   f2bPhase
		wantTerminal          f2bPhase
	}{
		{
			name: "absent everywhere",
		},
		{
			name: "value at item add", added: f2bPhaseValue("commentary"),
			wantAdded: f2bPhaseValue("commentary"), wantDone: f2bPhaseValue("commentary"), wantTerminal: f2bPhaseValue("commentary"),
		},
		{
			name: "null at item add", added: f2bPhaseNull(),
			wantAdded: f2bPhaseNull(), wantDone: f2bPhaseNull(), wantTerminal: f2bPhaseNull(),
		},
		{
			name: "late value at item done", done: f2bPhaseValue("commentary"), terminal: f2bPhaseValue("commentary"),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseValue("commentary"), wantTerminal: f2bPhaseValue("commentary"),
		},
		{
			name: "late null at item done", done: f2bPhaseNull(), terminal: f2bPhaseNull(),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseNull(), wantTerminal: f2bPhaseNull(),
		},
		{
			name: "added value then late null", added: f2bPhaseValue("commentary"), done: f2bPhaseNull(), terminal: f2bPhaseNull(),
			wantAdded: f2bPhaseValue("commentary"), wantDone: f2bPhaseNull(), wantTerminal: f2bPhaseNull(),
		},
		{
			name: "done value then terminal null", done: f2bPhaseValue("commentary"), terminal: f2bPhaseNull(),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseNull(), wantTerminal: f2bPhaseNull(),
		},
		{
			name: "done null then terminal value", done: f2bPhaseNull(), terminal: f2bPhaseValue("final_answer"),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseValue("final_answer"), wantTerminal: f2bPhaseValue("final_answer"),
		},
		{
			name: "terminal only value", terminal: f2bPhaseValue("commentary"),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseValue("commentary"), wantTerminal: f2bPhaseValue("commentary"),
		},
		{
			name: "empty value at item done", done: f2bPhaseValue(""), terminal: f2bPhaseValue(""),
			wantAdded: f2bPhase{}, wantDone: f2bPhaseValue(""), wantTerminal: f2bPhaseValue(""),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPrivacyWordFixture(t, "F2B_PHASE_RESTORER_UNUSED_4c71")
			body := f2bResponsesPhaseWire(t, tc.added, tc.done, tc.terminal)
			_, wire := f2bResponsesRelayWithRestorer(t, body, fixture.restorer)
			added, done, terminal := f2bPhaseStages(t, wire)
			if added != tc.wantAdded || done != tc.wantDone || terminal != tc.wantTerminal {
				t.Fatalf("phase stages added=%s done=%s terminal=%s, want added=%s done=%s terminal=%s\n%s",
					added, done, terminal, tc.wantAdded, tc.wantDone, tc.wantTerminal, wire)
			}
		})
	}
}

// f2bResponsesTransformationWire builds a valid stream whose terminal snapshot
// carries finite transformation reasons plus private server bookkeeping. The
// text also contains a masked placeholder so the relay takes the codec path and
// the restoration really changes bytes.
func f2bResponsesTransformationWire(t *testing.T, text string) []byte {
	t.Helper()
	return f2bSSEWire(t,
		map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": "resp_upstream_private", "object": "response", "model": "wire-model",
				"status": "in_progress", "output": []any{},
			},
		},
		map[string]any{
			"type": "response.output_item.added", "output_index": 0,
			"item": f2bResponsesMessageItem(f2bPhase{}, "", "in_progress"),
		},
		map[string]any{
			"type": "response.output_text.delta", "item_id": "msg_upstream_phase",
			"output_index": 0, "content_index": 0, "delta": text,
		},
		map[string]any{
			"type": "response.output_item.done", "output_index": 0,
			"item": f2bResponsesMessageItem(f2bPhase{}, text, "completed"),
		},
		map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp_upstream_private", "object": "response", "model": "wire-model",
				"status": "completed",
				"output": []any{f2bResponsesMessageItem(f2bPhase{}, text, "completed")},
				"input_transformations": []any{
					map[string]any{
						"id": "rs_private_stream", "action": "removed", "type": "reasoning",
						"reason": "organization_mismatch", "detail": "F2B_PRIVATE_TRANSFORMATION_DETAIL",
					},
					map[string]any{
						"id": "rs_private_unknown", "action": "removed", "type": "reasoning",
						"reason": "F2B_PRIVATE_REASON_TOKEN",
					},
					map[string]any{"reason": ""},
					map[string]any{"reason": "turn_boundary"},
				},
				"usage": map[string]any{"input_tokens": 3, "output_tokens": 4},
			},
		},
	)
}

// The finite InputTransformations reasons stay in the relay observation, but
// neither the reason list nor anything else in the transformation objects may
// reach the client wire. The codec path (forced by a restorable mapping) is
// used so this is not the raw Responses bypass.
func TestF2bResponsesStreamInputTransformationsStayPrivate(t *testing.T) {
	const value = "F2B_RESPONSES_TRANSFORMATION_VALUE_83b2"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	if replacement == "" || replacement == value {
		t.Fatal("privacy fixture did not mask the synthetic value")
	}
	text := "before " + replacement + " after"
	body := f2bResponsesTransformationWire(t, text)
	result, wire := f2bResponsesRelayWithRestorer(t, body, fixture.restorer)

	want := []string{"organization_mismatch", "unknown", "turn_boundary"}
	if !reflect.DeepEqual(result.InputTransformations, want) {
		t.Fatalf("input transformations = %v, want %v", result.InputTransformations, want)
	}
	for _, private := range []string{
		"input_transformations", "organization_mismatch", "turn_boundary",
		"rs_private_stream", "rs_private_unknown", "F2B_PRIVATE_TRANSFORMATION_DETAIL",
		"F2B_PRIVATE_REASON_TOKEN",
	} {
		if bytes.Contains(wire, []byte(private)) {
			t.Fatalf("private transformation detail %q reached the client wire:\n%s", private, wire)
		}
	}
	if !bytes.Contains(wire, []byte(value)) || bytes.Contains(wire, []byte(replacement)) {
		t.Fatalf("restoration did not run on the codec path:\n%s", wire)
	}
	if result.PrivacyRestored[replacement] != 1 {
		t.Fatalf("restored counts = %v, want one %q", result.PrivacyRestored, replacement)
	}
}

// f2bGeminiPartsJSON decodes one exact parts array with json.Number kept so the
// assertion does not normalize a number spelling.
func f2bGeminiPartsJSON(t *testing.T, parts string) []any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(parts))
	decoder.UseNumber()
	var value []any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode synthetic Gemini parts: %v", err)
	}
	return value
}

// f2bGeminiDataPartCount reports how many data frames carry content parts. The
// Go native Gemini encoder writes one source part per frame, including an empty
// `{}` part, so this checks the part boundary was retained rather than merged.
func f2bGeminiDataPartCount(t *testing.T, wire []byte) int {
	t.Helper()
	count := 0
	for _, line := range strings.Split(string(wire), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []json.RawMessage `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("client Gemini frame is not JSON: %v\n%s", err, data)
		}
		if len(chunk.Candidates) != 1 {
			continue
		}
		if parts := len(chunk.Candidates[0].Content.Parts); parts != 0 {
			count += parts
			if parts != 1 {
				t.Fatalf("client Gemini frame merged %d native parts:\n%s", parts, wire)
			}
		}
	}
	return count
}

func f2bGeminiRelay(t *testing.T, body []byte, restorer *privacy.Restorer) (RelayResult, []byte) {
	t.Helper()
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.Gemini, body, false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   protocol.Gemini,
		UpstreamProtocol: protocol.Gemini,
		PrivacyRestorer:  restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("Gemini stream terminal=%s err=%v result=%+v\n%s", result.TerminalState, err, result, recorder.Body.String())
	}
	return result, recorder.Body.Bytes()
}

func f2bGeminiRawPartWire(t *testing.T, parts string) []byte {
	t.Helper()
	return []byte("data: " + geminiPartsChunk(parts) + "\n\n" +
		`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}` + "\n\n")
}

// Same-protocol Gemini keeps every source part as one output part, in order,
// including the parts the semantic response model cannot represent: an empty
// object, an empty text part with an explicit false thought flag, a
// signature-only part, and a thought-only signature. Each signature stays on
// its own part, and the tool call remains a separate part.
func TestF2bGeminiStreamRawPartsSameProtocol(t *testing.T) {
	parts := `[{"text":"signed visible","thoughtSignature":"TEXT_SIG"},` +
		`{"text":"plain"},` +
		`{"text":"","thought":false},` +
		`{},` +
		`{"thoughtSignature":"ONLY_SIG"},` +
		`{"thought":true,"thoughtSignature":"THOUGHT_ONLY_SIG"},` +
		`{"functionCall":{"id":"call_1","name":"lookup","args":{"q":"x"}},"thoughtSignature":"TOOL_SIG"}]`
	want := f2bGeminiPartsJSON(t, parts)
	_, wire := f2bGeminiRelay(t, f2bGeminiRawPartWire(t, parts), nil)
	if got := nativeGeminiOutputParts(t, wire); !reflect.DeepEqual(got, want) {
		t.Fatalf("same-protocol Gemini parts changed: got=%#v want=%#v\n%s", got, want, wire)
	}
	if count := f2bGeminiDataPartCount(t, wire); count != len(want) {
		t.Fatalf("client Gemini parts = %d, want %d\n%s", count, len(want), wire)
	}
}

// A privacy restoration on one visible Gemini text part must not re-group,
// split or strip the adjacent opaque parts, and their signatures must remain on
// the same parts. The signed unchanged part and the tool call are untouched; the
// unsigned placeholder-bearing part is the only changed value.
func TestF2bGeminiStreamRawPartsRestored(t *testing.T) {
	const value = "F2B_GEMINI_RAW_PART_VALUE_6d19"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	if replacement == "" || replacement == value {
		t.Fatal("privacy fixture did not mask the synthetic value")
	}
	// The signature-only parts precede the rewritten text: Go retains their
	// signature domain, and a signature observed after a rewritten part would
	// be an incompatible restoration rather than a shape-preserving change.
	parts := `[{"text":"signed visible","thoughtSignature":"TEXT_SIG"},` +
		`{"text":"","thought":false},` +
		`{},` +
		`{"thoughtSignature":"ONLY_SIG"},` +
		`{"thought":true,"thoughtSignature":"THOUGHT_ONLY_SIG"},` +
		`{"text":"before ` + replacement + ` after"},` +
		`{"functionCall":{"id":"call_1","name":"lookup","args":{"q":"x"}},"thoughtSignature":"TOOL_SIG"}]`
	want := f2bGeminiPartsJSON(t, `[{"text":"signed visible","thoughtSignature":"TEXT_SIG"},`+
		`{"text":"","thought":false},`+
		`{},`+
		`{"thoughtSignature":"ONLY_SIG"},`+
		`{"thought":true,"thoughtSignature":"THOUGHT_ONLY_SIG"},`+
		`{"text":"before `+value+` after"},`+
		`{"functionCall":{"id":"call_1","name":"lookup","args":{"q":"x"}},"thoughtSignature":"TOOL_SIG"}]`)
	result, wire := f2bGeminiRelay(t, f2bGeminiRawPartWire(t, parts), fixture.restorer)
	if got := nativeGeminiOutputParts(t, wire); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored Gemini parts changed shape or grouping: got=%#v want=%#v\n%s", got, want, wire)
	}
	if count := f2bGeminiDataPartCount(t, wire); count != len(want) {
		t.Fatalf("client Gemini parts = %d, want %d\n%s", count, len(want), wire)
	}
	if result.PrivacyRestored[replacement] != 1 {
		t.Fatalf("restored counts = %v, want one %q", result.PrivacyRestored, replacement)
	}
	if bytes.Contains(wire, []byte(replacement)) || !bytes.Contains(wire, []byte(value)) {
		t.Fatalf("restoration did not replace only the visible part:\n%s", wire)
	}
}
