package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// decodeResponsesBody decodes one Responses response in strict mode.
func decodeResponsesBody(t *testing.T, body string) *Response {
	t.Helper()
	resp, _, err := DecodeResponse(OpenAIResponses, []byte(body), ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode response: %v\n%s", err, body)
	}
	return resp
}

// encodeResponsesBody encodes one response to Responses in strict mode.
func encodeResponsesBody(t *testing.T, resp *Response) []byte {
	t.Helper()
	body, _, err := EncodeResponse(OpenAIResponses, resp, ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("encode response: %v", err)
	}
	return body
}

func responsesRawObject(t *testing.T, body []byte, what string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s is not an object: %v\n%s", what, err, body)
	}
	return out
}

// responsesMessagePhase finds the phase member of the first message output
// item. present reports whether the member exists at all; value is nil for an
// explicit JSON null.
func responsesMessagePhase(t *testing.T, body []byte) (value any, present bool) {
	t.Helper()
	top := responsesRawObject(t, body, "response")
	output, _ := top["output"].([]any)
	for _, raw := range output {
		item, _ := raw.(map[string]any)
		if item["type"] != "message" {
			continue
		}
		value, present = item["phase"]
		return value, present
	}
	t.Fatalf("response has no message item: %s", body)
	return nil, false
}

func TestResponsesOfficialEnvelopeAndPartTolerance(t *testing.T) {
	body := `{
		"id":"resp_synthetic_a","object":"response","created_at":1,"status":"completed","model":"m1",
		"access_programs":{"cyber":"standard"},
		"completed_at":1.5,
		"obfuscation":"SYNTHETIC",
		"input_transformations":[{"id":"rs_1","action":"removed","reason":"organization_mismatch","type":"reasoning"}],
		"output":[
			{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ENC_1","status":"completed"},
			{"type":"message","id":"msg_1","status":"completed","role":"assistant","phase":"commentary",
			 "content":[{"type":"output_text","text":"hello","annotations":[],"logprobs":[]}]},
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get","arguments":"{}","status":"completed",
			 "async":false,"caller":{"type":"direct"}}
		],
		"usage":{"input_tokens":3,"output_tokens":4}
	}`
	resp := decodeResponsesBody(t, body)
	if len(resp.Parts) != 3 || resp.Parts[0].Opaque != "ENC_1" ||
		resp.Parts[1].Text != "hello" || !resp.Parts[1].HasPhase || resp.Parts[1].Phase != "commentary" ||
		resp.Parts[2].ID != "call_1" || resp.Parts[2].Name != "get" {
		t.Fatalf("official parts lost: %+v", resp.Parts)
	}
	if len(resp.InputTransformations) != 1 || resp.InputTransformations[0] != "organization_mismatch" {
		t.Fatalf("input transformations = %+v", resp.InputTransformations)
	}

	out := encodeResponsesBody(t, resp)
	redecoded := decodeResponsesBody(t, string(out))
	if len(redecoded.Parts) != 3 || !redecoded.Parts[1].HasPhase || redecoded.Parts[1].Phase != "commentary" ||
		redecoded.Parts[0].Opaque != "ENC_1" || redecoded.Parts[2].ID != "call_1" {
		t.Fatalf("round trip lost official members: %+v\n%s", redecoded.Parts, out)
	}
	if value, present := responsesMessagePhase(t, out); !present || value != "commentary" {
		t.Fatalf("message phase = %v present=%v\n%s", value, present, out)
	}
	if !bytes.Contains(out, []byte(`"summary":[]`)) {
		t.Fatalf("empty reasoning summary is not an empty array: %s", out)
	}

	// Explicit null and absent phase stay distinct through a response.
	for name, tc := range map[string]struct {
		phase string
		want  any
	}{
		"null":    {`"phase":null`, nil},
		"absent":  {``, nil},
		"caption": {`"phase":"final_answer"`, "final_answer"},
		"empty":   {`"phase":""`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			phaseField := tc.phase
			if phaseField != "" {
				phaseField = "," + phaseField
			}
			wire := `{"id":"r","object":"response","status":"completed","model":"m1","output":[{"type":"message","id":"m","status":"completed","role":"assistant"` + phaseField + `,"content":[{"type":"output_text","text":"x","annotations":[]}]}]}`
			r := decodeResponsesBody(t, wire)
			encoded := encodeResponsesBody(t, r)
			value, present := responsesMessagePhase(t, encoded)
			if name == "absent" {
				if present {
					t.Fatalf("absent phase became present: %v\n%s", value, encoded)
				}
				if re := decodeResponsesBody(t, string(encoded)); re.Parts[0].HasPhase {
					t.Fatalf("absent phase gained presence: %+v", re.Parts[0])
				}
				return
			}
			if !present || value != tc.want {
				t.Fatalf("phase = %v present=%v want %v\n%s", value, present, tc.want, encoded)
			}
			re := decodeResponsesBody(t, string(encoded))
			if !re.Parts[0].HasPhase || re.Parts[0].Phase != valueString(tc.want) {
				t.Fatalf("decoded phase = %+v", re.Parts[0])
			}
		})
	}
}

func valueString(v any) string {
	s, _ := v.(string)
	return s
}

func TestResponsesOfficialPartRejections(t *testing.T) {
	base := `{"id":"r","object":"response","status":"completed","model":"m1","output":[%s]}`
	cases := map[string]string{
		"nonempty_logprobs": `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"x","annotations":[],"logprobs":[{"token":"x","logprob":0}]}]}`,
		"async_true":        `{"type":"function_call","call_id":"c","name":"f","arguments":"{}","async":true}`,
		"async_wrong_type":  `{"type":"function_call","call_id":"c","name":"f","arguments":"{}","async":"false"}`,
		"caller_program":    `{"type":"function_call","call_id":"c","name":"f","arguments":"{}","caller":{"type":"program","caller_id":"p"}}`,
		"caller_unknown":    `{"type":"function_call","call_id":"c","name":"f","arguments":"{}","caller":{"type":"other"}}`,
		"item_unknown":      `{"type":"message","id":"m","status":"completed","role":"assistant","private":true,"content":[{"type":"output_text","text":"x","annotations":[]}]}`,
		"item_type_unknown": `{"type":"custom_tool_call","call_id":"c","name":"f","arguments":"{}"}`,
		"part_type_unknown": `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"input_audio","text":"x"}]}`,
		"annotations":       `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"x","annotations":[{"type":"url_citation"}]}]}`,
	}
	for name, item := range cases {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(base, "%s", item, 1)
			if _, _, err := DecodeResponse(OpenAIResponses, []byte(body), ResponseOptions{Strict: true}); err == nil {
				t.Fatalf("unsupported official part accepted: %s", body)
			}
		})
	}
}

func TestResponsesAssistantPhaseRequestRoundTrip(t *testing.T) {
	body := `{"model":"m1","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},
		{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ENC_1"},
		{"type":"message","id":"msg_1","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"a"}]},
		{"type":"message","id":"msg_2","role":"assistant","status":"completed","phase":null,"content":[{"type":"output_text","text":"b"}]},
		{"type":"message","id":"msg_3","role":"assistant","status":"completed","content":[{"type":"output_text","text":"c"}]},
		{"type":"function_call","call_id":"call_1","name":"get","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"result"}
	]}`
	req, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode request: %v", err)
	}
	var assistant []Part
	for _, m := range req.Messages {
		if m.Role == RoleAssistant {
			assistant = append(assistant, m.Parts...)
		}
	}
	if len(assistant) != 5 {
		t.Fatalf("assistant parts = %+v", assistant)
	}
	if assistant[0].Opaque != "ENC_1" || assistant[1].Phase != "commentary" || !assistant[1].HasPhase ||
		assistant[2].Phase != "" || !assistant[2].HasPhase ||
		assistant[3].HasPhase || assistant[4].ID != "call_1" {
		t.Fatalf("assistant phase/reasoning lost: %+v", assistant)
	}

	out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	var decoded struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("encoded request is not JSON: %v\n%s", err, out)
	}
	var messages []map[string]any
	for _, item := range decoded.Input {
		if item["type"] == "message" && item["role"] == "assistant" {
			messages = append(messages, item)
		}
	}
	if len(messages) != 3 {
		t.Fatalf("replayed assistant messages = %+v\n%s", messages, out)
	}
	if messages[0]["phase"] != "commentary" {
		t.Fatalf("commentary phase lost: %+v", messages[0])
	}
	if phase, ok := messages[1]["phase"]; !ok || phase != nil {
		t.Fatalf("null phase lost: %+v", messages[1])
	}
	if _, ok := messages[2]["phase"]; ok {
		t.Fatalf("absent phase became present: %+v", messages[2])
	}
	var reasoning map[string]any
	for _, item := range decoded.Input {
		if item["type"] == "reasoning" {
			reasoning = item
			break
		}
	}
	if reasoning["id"] != "rs_1" || reasoning["encrypted_content"] != "ENC_1" {
		t.Fatalf("reasoning replay = %+v\n%s", reasoning, out)
	}
	if summary, ok := reasoning["summary"].([]any); !ok || len(summary) != 0 {
		t.Fatalf("reasoning summary is not an empty array: %#v", reasoning["summary"])
	}
	for _, item := range decoded.Input {
		if item["type"] == "function_call" {
			// async:false and a direct caller are accepted bookkeeping and are
			// not retained in the shared IR, so they are not replayed.
			if item["call_id"] != "call_1" || item["name"] != "get" {
				t.Fatalf("function call lost: %#v", item)
			}
		}
	}
}

func TestResponsesStreamOfficialToleranceAndPhase(t *testing.T) {
	wire := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"sequence_number\":0,\"obfuscation\":\"SYN\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[],\"access_programs\":{\"cyber\":\"standard\"},\"completed_at\":1.5}}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[]}}\n\n" +
		"event: response.content_part.added\n" +
		"data: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[],\"logprobs\":[]}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hi\",\"logprobs\":[],\"obfuscation\":\"SYN\"}\n\n" +
		"event: response.output_text.done\n" +
		"data: {\"type\":\"response.output_text.done\",\"sequence_number\":4,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"Hi\",\"logprobs\":null}\n\n" +
		"event: response.content_part.done\n" +
		"data: {\"type\":\"response.content_part.done\",\"sequence_number\":5,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[],\"logprobs\":null}}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"sequence_number\":6,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[],\"logprobs\":[]}]}}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"sequence_number\":7,\"output_index\":1,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[]}}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"sequence_number\":8,\"output_index\":1,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[],\"encrypted_content\":\"ENC_1\",\"status\":\"completed\"}}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"sequence_number\":9,\"output_index\":2,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"get\",\"arguments\":\"\",\"status\":\"in_progress\",\"async\":false,\"caller\":{\"type\":\"direct\"}}}\n\n" +
		"event: response.function_call_arguments.delta\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":10,\"item_id\":\"fc_1\",\"output_index\":2,\"delta\":\"{}\"}\n\n" +
		"event: response.function_call_arguments.done\n" +
		"data: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":11,\"item_id\":\"fc_1\",\"output_index\":2,\"arguments\":\"{}\"}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"sequence_number\":12,\"output_index\":2,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"get\",\"arguments\":\"{}\",\"status\":\"completed\",\"async\":false,\"caller\":{\"type\":\"direct\"}}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"sequence_number\":13,\"obfuscation\":\"SYN\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"completed_at\":1.5,\"access_programs\":{\"cyber\":\"standard\"},\"input_transformations\":[{\"id\":\"rs_0\",\"action\":\"removed\",\"reason\":\"turn_boundary\",\"type\":\"reasoning\"}],\"output\":[" +
		"{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[],\"logprobs\":[]}]}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[],\"encrypted_content\":\"ENC_1\",\"status\":\"completed\"}," +
		"{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"get\",\"arguments\":\"{}\",\"status\":\"completed\",\"async\":false,\"caller\":{\"type\":\"direct\"}}]," +
		"\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\n\n"

	d, err := NewDecoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	frames := feedDecoder(t, d, []byte(wire), 5)
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	frames = append(frames, tail...)
	events := eventsOf(frames)
	text, ok := lookEvent(events, EventText)
	if !ok || text.Text != "Hi" || !text.HasPhase || text.Phase != "final_answer" {
		t.Fatalf("text event = %+v", text)
	}
	if opaque, ok := lookEvent(events, EventOpaque); !ok || opaque.Text != "ENC_1" || opaque.ID != "rs_1" {
		t.Fatalf("opaque event = %+v ok=%v", opaque, ok)
	}
	if finish, ok := lookEvent(events, EventFinish); !ok || finish.Finish != FinishToolCalls ||
		len(finish.InputTransformations) != 1 || finish.InputTransformations[0] != "turn_boundary" {
		t.Fatalf("finish event = %+v ok=%v", finish, ok)
	}

	// Re-encode the decoded events and check phase survives, including in the
	// generated message items and final response.
	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, ev := range events {
		wire, err := encoder.Encode(ev)
		if err != nil {
			t.Fatalf("encode %+v: %v", ev, err)
		}
		out = append(out, wire...)
	}
	end, err := encoder.End()
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, end...)
	if !bytes.Contains(out, []byte(`"phase":"final_answer"`)) {
		t.Fatalf("encoded stream lost phase: %s", out)
	}
	if !bytes.Contains(out, []byte(`"summary":[]`)) || !bytes.Contains(out, []byte(`"encrypted_content":"ENC_1"`)) {
		t.Fatalf("encoded stream lost reasoning: %s", out)
	}

	// Explicit null phase is preserved by the encoder.
	nullEncoder, _ := NewEncoder(OpenAIResponses)
	var nullOut []byte
	if wire, err := nullEncoder.Encode(Event{Kind: EventStart, Model: "m1"}); err != nil {
		t.Fatal(err)
	} else {
		nullOut = append(nullOut, wire...)
	}
	if wire, err := nullEncoder.Encode(Event{Kind: EventText, Text: "x", HasPhase: true, PhaseNull: true}); err != nil {
		t.Fatal(err)
	} else {
		nullOut = append(nullOut, wire...)
	}
	if wire, err := nullEncoder.Encode(Event{Kind: EventFinish, Finish: FinishStop}); err != nil {
		t.Fatal(err)
	} else {
		nullOut = append(nullOut, wire...)
	}
	if wire, err := nullEncoder.End(); err != nil {
		t.Fatal(err)
	} else {
		nullOut = append(nullOut, wire...)
	}
	if !bytes.Contains(nullOut, []byte(`"phase":null`)) {
		t.Fatalf("explicit null phase lost: %s", nullOut)
	}
}

func TestResponsesFunctionCallBookkeepingIsResponseOnly(t *testing.T) {
	for name, extra := range map[string]string{
		"async_false":   `"async":false`,
		"caller_null":   `"caller":null`,
		"caller_direct": `"caller":{"type":"direct"}`,
		"both":          `"async":false,"caller":{"type":"direct"}`,
	} {
		t.Run("response "+name, func(t *testing.T) {
			body := `{"id":"r","object":"response","status":"completed","model":"m1","output":[
				{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get","arguments":"{}","status":"completed",` + extra + `}]}`
			resp := decodeResponsesBody(t, body)
			if len(resp.Parts) != 1 || resp.Parts[0].Kind != PartToolCall || resp.Parts[0].ID != "call_1" {
				t.Fatalf("response bookkeeping lost the call: %+v", resp.Parts)
			}
		})

		t.Run("request "+name, func(t *testing.T) {
			body := `{"model":"m1","input":[
				{"type":"function_call","call_id":"call_1","name":"get","arguments":"{}",` + extra + `}]}`
			_, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
			if err == nil {
				t.Fatalf("request bookkeeping was accepted: %s", body)
			}
			assertProtocolCode(t, err, CodeUnsupported)
		})
	}
}

func TestResponsesStreamLogprobRejections(t *testing.T) {
	prefix := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"x\",%s}\n\n"
	for name, field := range map[string]string{
		"nonempty_logprobs": `"logprobs":[{"token":"x","logprob":0}]`,
	} {
		t.Run(name, func(t *testing.T) {
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Feed([]byte(strings.Replace(prefix, "%s", field, 1))); err == nil {
				t.Fatal("non-empty stream logprobs accepted")
			}
		})
	}
}

func TestResponsesStreamReasoningItemIdAndSealedContent(t *testing.T) {
	// One upstream reasoning item carries summary deltas and then its sealed
	// content. The relay must not split it into two differently identified
	// reasoning items.
	wire := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[]}}\n\n" +
		"event: response.reasoning_summary_text.delta\n" +
		"data: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0,\"delta\":\"think\"}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think\"}],\"encrypted_content\":\"ENC_1\",\"status\":\"completed\"}}\n\n" +
		"event: response.output_item.added\n" +
		"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[]}}\n\n" +
		"event: response.content_part.added\n" +
		"data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0,\"delta\":\"Hi\"}\n\n" +
		"event: response.output_text.done\n" +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0,\"text\":\"Hi\"}\n\n" +
		"event: response.content_part.done\n" +
		"data: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[" +
		"{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think\"}],\"encrypted_content\":\"ENC_1\",\"status\":\"completed\"}," +
		"{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}]," +
		"\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"

	d, err := NewDecoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	frames := feedDecoder(t, d, []byte(wire), 7)
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	events := eventsOf(append(frames, tail...))

	var thinking, opaque []Event
	for _, ev := range events {
		switch ev.Kind {
		case EventThinking:
			thinking = append(thinking, ev)
		case EventOpaque:
			opaque = append(opaque, ev)
		}
	}
	if len(thinking) != 1 || thinking[0].ID != "rs_1" || thinking[0].Text != "think" {
		t.Fatalf("thinking events = %+v", thinking)
	}
	if len(opaque) != 1 || opaque[0].ID != "rs_1" {
		t.Fatalf("opaque events = %+v", opaque)
	}

	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, ev := range events {
		wire, err := encoder.Encode(ev)
		if err != nil {
			t.Fatalf("encode %+v: %v", ev, err)
		}
		out = append(out, wire...)
	}
	end, err := encoder.End()
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, end...)

	final := clientStreamFinal(t, out)
	output, _ := final["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("client stream output = %#v\n%s", output, out)
	}
	reasoning, _ := output[0].(map[string]any)
	if reasoning["id"] != "rs_1" || reasoning["encrypted_content"] != "ENC_1" {
		t.Fatalf("client reasoning item = %#v\n%s", reasoning, out)
	}
	if summary, _ := reasoning["summary"].([]any); len(summary) != 1 {
		t.Fatalf("client reasoning summary = %#v", reasoning["summary"])
	}
}

func TestResponsesStreamRetentionBudget(t *testing.T) {
	created := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n"

	t.Run("too many retained items", func(t *testing.T) {
		var wire strings.Builder
		wire.WriteString(created)
		for i := 0; i < maxResponsesRetainedItems+1; i++ {
			fmt.Fprintf(&wire, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":%d,\"item\":{\"type\":\"message\",\"id\":\"msg_%d\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n", i, i)
		}
		wire.WriteString("event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[]}}\n\n")
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed([]byte(wire.String())); err == nil {
			t.Fatal("unbounded per-item retention accepted")
		} else {
			assertProtocolCode(t, err, CodeOutputTooLarge)
		}
	})

	t.Run("retained ids and phases together", func(t *testing.T) {
		var wire strings.Builder
		wire.WriteString(created)
		id, phase := strings.Repeat("i", 320<<10), strings.Repeat("p", 320<<10)
		for i := 0; i < 2; i++ {
			fmt.Fprintf(&wire, "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"id\":\"%s%d\",\"phase\":\"%s\",\"content\":[]}}\n\n", id, i, phase)
		}
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.Feed([]byte(wire.String()))
		assertProtocolCode(t, err, CodeOutputTooLarge)
	})

	t.Run("retained arguments from item done", func(t *testing.T) {
		args := strings.Repeat("x", 600<<10)
		wire := created
		for i := 0; i < 2; i++ {
			wire += fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_%d\",\"call_id\":\"call_%d\",\"name\":\"tool\",\"arguments\":\"%s\"}}\n\n", i, i, args)
		}
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.Feed([]byte(wire))
		assertProtocolCode(t, err, CodeOutputTooLarge)
	})

	t.Run("retained call names and ids", func(t *testing.T) {
		label := strings.Repeat("x", 270<<10)
		wire := created
		for i := 0; i < 2; i++ {
			wire += fmt.Sprintf("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_%d\",\"call_id\":\"%s%d\",\"name\":\"%s\",\"arguments\":\"\"}}\n\n", i, label, i, label)
		}
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.Feed([]byte(wire))
		assertProtocolCode(t, err, CodeOutputTooLarge)
	})

	t.Run("retained bytes", func(t *testing.T) {
		delta := strings.Repeat("x", 600<<10)
		wire := created +
			"event: response.output_text.delta\n" +
			"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"" + delta + "\"}\n\n" +
			"event: response.output_text.delta\n" +
			"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"" + delta + "\"}\n\n"
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed([]byte(wire)); err == nil {
			t.Fatal("unbounded retained text accepted")
		} else {
			assertProtocolCode(t, err, CodeOutputTooLarge)
		}
	})
}

func TestResponsesEncoderPhaseRetentionBudget(t *testing.T) {
	const phaseBytes = 640 << 10
	padding := strings.Repeat("p", phaseBytes-4)
	for _, mode := range []string{"initial", "replaced_on_text", "updated_after_close"} {
		t.Run(mode, func(t *testing.T) {
			e, err := NewEncoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Encode(Event{Kind: EventStart, Model: "m"}); err != nil {
				t.Fatal(err)
			}
			attempt := 0
			charge := func(ev Event) bool {
				t.Helper()
				ev.Phase, ev.HasPhase = fmt.Sprintf("%04d%s", attempt, padding), true
				attempt++
				_, err := e.Encode(ev)
				if attempt*phaseBytes > maxAccumulatedBytes {
					assertProtocolCode(t, err, CodeOutputTooLarge)
					return false
				}
				if err != nil {
					t.Fatalf("phase %d rejected below the budget: %v", attempt, err)
				}
				return true
			}
			for i := 0; i <= maxAccumulatedBytes/phaseBytes; i++ {
				ev := Event{Kind: EventText, Origin: OpenAIResponses, ID: fmt.Sprintf("msg_%d", i), Text: "x"}
				switch mode {
				case "initial", "replaced_on_text":
					if !charge(ev) || (mode == "replaced_on_text" && !charge(ev)) {
						return
					}
				case "updated_after_close":
					if _, err := e.Encode(ev); err != nil {
						t.Fatal(err)
					}
					if _, err := e.Encode(Event{Kind: EventText, Origin: OpenAIResponses, ID: ev.ID + "_next", Text: "y"}); err != nil {
						t.Fatal(err)
					}
					if !charge(Event{Kind: EventPhase, ID: ev.ID}) {
						return
					}
				}
			}
			t.Fatal("phase retention exceeded the encoder budget")
		})
	}
}

func TestResponsesEncoderRejectsClosedSourceID(t *testing.T) {
	for name, events := range map[string][]Event{
		"message": {
			{Kind: EventText, Origin: OpenAIResponses, ID: "msg_1", Text: "a"},
			{Kind: EventText, Origin: OpenAIResponses, ID: "msg_2", Text: "b"},
			{Kind: EventText, Origin: OpenAIResponses, ID: "msg_1", Text: "c"},
		},
		"reasoning": {
			{Kind: EventThinking, Origin: OpenAIResponses, ID: "rs_1", Text: "summary"},
			{Kind: EventOpaque, Origin: OpenAIResponses, ID: "rs_1", Text: "sealed"},
			{Kind: EventThinking, Origin: OpenAIResponses, ID: "rs_1", Text: "more"},
		},
		"duplicate opaque-only reasoning": {
			{Kind: EventOpaque, Origin: OpenAIResponses, ID: "rs_1", Text: "sealed"},
			{Kind: EventOpaque, Origin: OpenAIResponses, ID: "rs_1", Text: "again"},
		},
		"earlier item without an available slot": {
			{Kind: EventText, Origin: OpenAIResponses, ID: "msg_1", ItemIndex: 1, Text: "a"},
			{Kind: EventOpaque, Origin: OpenAIResponses, ID: "rs_1", ItemIndex: 0, Text: "sealed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := NewEncoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range append([]Event{{Kind: EventStart, Model: "m"}}, events[:len(events)-1]...) {
				if _, err := e.Encode(ev); err != nil {
					t.Fatal(err)
				}
			}
			_, err = e.Encode(events[len(events)-1])
			assertProtocolCode(t, err, CodeStreamProtocol)
			_, err = e.End()
			assertProtocolCode(t, err, CodeStreamClosed)
		})
	}
}

func TestResponsesStreamItemStartContentRejectedBeforeRetention(t *testing.T) {
	created := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n"
	completed := "event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[]}}\n\n"
	for name, content := range map[string]string{
		"unknown_part":       `[{"type":"input_audio","text":"x"}]`,
		"unknown_part_field": `[{"type":"output_text","text":"","annotations":[],"private":true}]`,
		"started_text":       `[{"type":"output_text","text":"leaked"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			wire := created +
				"event: response.output_item.added\n" +
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"phase\":\"commentary\",\"content\":" + content + "}}\n\n" +
				completed
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Feed([]byte(wire))
			if err == nil {
				t.Fatal("invalid item-start content accepted")
			}
			want := CodeUnsupported
			if name == "started_text" {
				want = CodeStreamProtocol
			}
			assertProtocolCode(t, err, want)
			stream, ok := d.dec.(*responsesStreamDecoder)
			if !ok {
				t.Fatalf("decoder type = %T", d.dec)
			}
			if len(stream.retained) != 0 || len(stream.phases) != 0 {
				t.Fatalf("state retained before the rejection: retained=%d phases=%d", len(stream.retained), len(stream.phases))
			}
		})
	}
}

func TestResponsesStreamToolStartCannotDiscardArguments(t *testing.T) {
	d, err := NewDecoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Feed([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\"}}\n\n" +
		"data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"fc\",\"call_id\":\"call\",\"name\":\"get\",\"arguments\":\"{\\\"unexpected\\\":1}\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"output\":[]}}\n\n"))
	assertProtocolCode(t, err, CodeStreamProtocol)
}

func TestResponsesStreamLateMessagePhase(t *testing.T) {
	created := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n"
	for name, tc := range map[string]struct {
		donePhase  string
		finalPhase string
		want       any
	}{
		"done string":  {donePhase: `,"phase":"final_answer"`, finalPhase: `,"phase":"final_answer"`, want: "final_answer"},
		"done null":    {donePhase: `,"phase":null`, finalPhase: `,"phase":null`, want: nil},
		"final string": {finalPhase: `,"phase":"commentary"`, want: "commentary"},
		"final null":   {finalPhase: `,"phase":null`, want: nil},
		"final empty":  {finalPhase: `,"phase":""`, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			wire := created +
				"event: response.output_item.added\n" +
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
				"event: response.content_part.added\n" +
				"data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n" +
				"event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hi\"}\n\n" +
				"event: response.output_text.done\n" +
				"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"Hi\"}\n\n" +
				"event: response.content_part.done\n" +
				"data: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}}\n\n"
			wire += "event: response.output_item.done\n" +
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\"" + tc.donePhase + ",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}}\n\n"
			wire += "event: response.completed\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\"" + tc.finalPhase + ",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}]}}\n\n"

			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			frames := feedDecoder(t, d, []byte(wire), 5)
			tail, err := d.Close()
			if err != nil {
				t.Fatalf("close: %v", err)
			}
			events := eventsOf(append(frames, tail...))
			updates := 0
			for _, event := range events {
				if event.Kind == EventPhase {
					updates++
					if event.ID != "msg_1" || !event.HasPhase {
						t.Fatalf("phase update = %+v", event)
					}
				}
			}
			if updates != 1 {
				t.Fatalf("phase updates = %d, events = %+v", updates, events)
			}

			encoder, err := NewEncoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			var out []byte
			for _, event := range events {
				wire, err := encoder.Encode(event)
				if err != nil {
					t.Fatalf("encode %+v: %v", event, err)
				}
				out = append(out, wire...)
			}
			end, err := encoder.End()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, end...)

			final := clientStreamFinal(t, out)
			output, _ := final["output"].([]any)
			if len(output) != 1 {
				t.Fatalf("client stream output = %#v\n%s", output, out)
			}
			message, _ := output[0].(map[string]any)
			if message["type"] != "message" || message["id"] != "msg_1" {
				t.Fatalf("client item = %#v", message)
			}
			phase, present := message["phase"]
			if !present || phase != tc.want {
				t.Fatalf("late phase = %v present=%v want %v\n%s", phase, present, tc.want, out)
			}
		})
	}
}

// clientStreamFinal returns the final response object of an encoded Responses
// stream.
func clientStreamFinal(t *testing.T, wire []byte) map[string]any {
	t.Helper()
	for _, line := range strings.Split(string(wire), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type     string         `json:"type"`
			Response map[string]any `json:"response"`
		}
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		if event.Type == "response.completed" {
			return event.Response
		}
	}
	t.Fatalf("stream has no completed response: %s", wire)
	return nil
}

func TestResponsesStreamFinalPartRejections(t *testing.T) {
	prefix := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"x\"}\n\n"
	cases := map[string]string{
		"nonempty_logprobs":  `{"type":"output_text","text":"x","annotations":[],"logprobs":[{"token":"x","logprob":0}]}`,
		"unknown_part_field": `{"type":"output_text","text":"x","annotations":[],"private":true}`,
		"refusal_logprobs":   `{"type":"refusal","refusal":"x","logprobs":[]}`,
	}
	for name, part := range cases {
		t.Run(name, func(t *testing.T) {
			wire := prefix + "event: response.completed\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[" + part + "]}]}}\n\n"
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Feed([]byte(wire)); err == nil {
				t.Fatal("invalid final content part accepted")
			}
		})
	}
}

func TestResponsesStreamItemFieldRejections(t *testing.T) {
	created := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"m1\",\"output\":[]}}\n\n"
	for name, event := range map[string]string{
		"message_unknown":   "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"m\",\"status\":\"in_progress\",\"role\":\"assistant\",\"private\":true,\"content\":[]}}\n\n",
		"reasoning_unknown": "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs\",\"summary\":[],\"private\":true}}\n\n",
		"call_unknown":      "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc\",\"call_id\":\"c\",\"name\":\"get\",\"arguments\":\"\",\"private\":true}}\n\n",
		"part_unknown":      "event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"m\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[],\"private\":true}}\n\n",
		"done_part_unknown": "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"m\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"x\",\"annotations\":[],\"private\":true}]}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Feed([]byte(created + event)); err == nil {
				t.Fatal("unknown stream item or part field accepted")
			}
		})
	}
}
