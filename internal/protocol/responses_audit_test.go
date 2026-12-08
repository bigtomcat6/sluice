package protocol

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func assertProtocolCode(t *testing.T, err error, code string) {
	t.Helper()
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// feedDecoder feeds wire to d in step-sized pieces and returns every frame.
func feedDecoder(t *testing.T, d *Decoder, wire []byte, step int) []Frame {
	t.Helper()
	if step <= 0 {
		step = len(wire)
	}
	var frames []Frame
	for start := 0; start < len(wire); start += step {
		end := start + step
		if end > len(wire) {
			end = len(wire)
		}
		more, err := d.Feed(wire[start:end])
		if err != nil {
			t.Fatalf("feed: %v", err)
		}
		frames = append(frames, more...)
	}
	return frames
}

func eventsOf(frames []Frame) []Event {
	var out []Event
	for _, f := range frames {
		out = append(out, f.Events...)
	}
	return out
}

func terminalCount(frames []Frame) int {
	n := 0
	for _, f := range frames {
		if f.Terminal {
			n++
		}
	}
	return n
}

func joinedText(events []Event) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Kind == EventText {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func joinedToolArgs(events []Event) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Kind == EventToolArgs {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func mergedUsage(events []Event) Usage {
	var u Usage
	for _, ev := range events {
		if ev.Kind == EventUsage {
			u = u.merge(ev.Usage)
		}
	}
	return u
}

func lookEvent(events []Event, kind EventKind) (Event, bool) {
	for _, ev := range events {
		if ev.Kind == kind {
			return ev, true
		}
	}
	return Event{}, false
}

func TestResponsesCodecStateless(t *testing.T) {
	full := []byte(`{"model":"m1","max_output_tokens":512,"instructions":"Be brief.","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"List files."}]},
		{"type":"function_call","call_id":"call_1","name":"ls","arguments":"{\"path\":\"/\"}"},
		{"type":"function_call_output","call_id":"call_1","output":"a.txt"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"Thanks."}]}],
		"tools":[{"type":"function","name":"ls","description":"List","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}],
		"tool_choice":"auto","parallel_tool_calls":true,"temperature":0.5,"top_p":0.9}`)
	req, lossy, err := DecodeRequest(OpenAIResponses, full, RequestOptions{Strict: true})
	if err != nil || len(lossy) != 0 {
		t.Fatalf("decode: %v %v", err, lossy)
	}
	if textOf(req.System, "\n") != "Be brief." || len(req.Messages) != 4 {
		t.Fatalf("system/messages lost: %+v", req)
	}
	if req.Messages[1].Role != RoleAssistant || req.Messages[1].Parts[0].Kind != PartToolCall ||
		req.Messages[1].Parts[0].ID != "call_1" || string(req.Messages[1].Parts[0].Args) != `{"path":"/"}` {
		t.Fatalf("tool call association lost: %+v", req.Messages[1])
	}
	if req.Messages[2].Parts[0].Kind != PartToolResult || req.Messages[2].Parts[0].CallID != "call_1" {
		t.Fatalf("tool result association lost: %+v", req.Messages[2])
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "ls" || req.ToolChoice == nil || req.ToolChoice.Mode != ToolChoiceAuto {
		t.Fatalf("tools/choice lost: %+v %+v", req.Tools, req.ToolChoice)
	}
	out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`"store":false`)) {
		t.Fatalf("converted request is not explicitly stateless: %s", out)
	}
	if bytes.Contains(out, []byte("previous_response_id")) || bytes.Contains(out, []byte("conversation")) {
		t.Fatalf("converted request carries server state: %s", out)
	}

	// The accepted optional envelope members.
	for name, body := range map[string]string{
		"store_false":      `{"model":"m1","store":false,"input":"hi"}`,
		"store_true":       `{"model":"m1","store":true,"input":"hi"}`,
		"background_false": `{"model":"m1","background":false,"input":"hi"}`,
		"include_empty":    `{"model":"m1","include":[],"input":"hi"}`,
		"include_member":   `{"model":"m1","include":["reasoning.encrypted_content"],"input":"hi"}`,
		"stream_options":   `{"model":"m1","stream_options":{},"input":"hi"}`,
		"summary":          `{"model":"m1","reasoning":{"effort":"high","summary":"auto"},"input":"hi"}`,
		"verbosity":        `{"model":"m1","text":{"format":{"type":"text"},"verbosity":"high"},"input":"hi"}`,
	} {
		t.Run("accept_"+name, func(t *testing.T) {
			if _, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{}); err != nil {
				t.Fatalf("rejected: %v", err)
			}
		})
	}

	// Rejected state or unrepresentable request semantics.
	rejected := map[string]string{
		"store_string":      `{"model":"m1","store":"false","input":"hi"}`,
		"store_null":        `{"model":"m1","store":null,"input":"hi"}`,
		"previous_id":       `{"model":"m1","previous_response_id":"r1","input":"hi"}`,
		"previous_null":     `{"model":"m1","previous_response_id":null,"input":"hi"}`,
		"conversation":      `{"model":"m1","conversation":"c1","input":"hi"}`,
		"prompt":            `{"model":"m1","prompt":{"id":"p"},"input":"hi"}`,
		"item_reference":    `{"model":"m1","input":[{"type":"item_reference","id":"x"}]}`,
		"background_true":   `{"model":"m1","background":true,"input":"hi"}`,
		"background_string": `{"model":"m1","background":"false","input":"hi"}`,
		"include_other":     `{"model":"m1","include":["reasoning.summary_text"],"input":"hi"}`,
		"include_null":      `{"model":"m1","include":null,"input":"hi"}`,
		"stream_options":    `{"model":"m1","stream_options":{"include_usage":true},"input":"hi"}`,
		"builtin_tool":      `{"model":"m1","input":"hi","tools":[{"type":"web_search"}]}`,
		"image":             `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":{"url":"https://x"}}]}]}`,
	}
	for name, body := range rejected {
		t.Run("reject_"+name, func(t *testing.T) {
			if _, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("stateful or unaudited request accepted")
			}
		})
	}

	// Unknown siblings of known Responses objects are stripped and reported;
	// the known content still decodes.
	for name, tc := range map[string]struct {
		body string
		path string
	}{
		"unknown":       {`{"model":"m1","input":"hi","private-extension":true}`, "/private-extension"},
		"message_field": {`{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"x","private-extension":true}]}]}`, "/input/0/content/0/private-extension"},
	} {
		t.Run("stripped_"+name, func(t *testing.T) {
			requireUnknownStripped(t, OpenAIResponses, []byte(tc.body), tc.path)
		})
	}

	// The 2.2.5 Responses builder replays assistant text as a completed input
	// message with an optional server item id. These shapes mirror the real
	// builder output checked in at tests/fixtures/wire/opencode-v2, which the
	// integration test decodes directly. Non-assistant message ids are replay
	// bookkeeping too: they are validated and dropped without a loss.
	for name, body := range map[string]string{
		"assistant_id_status": `{"model":"m1","input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"q1"}]},
			{"type":"message","id":"msg_builder_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"a1"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"q2"}]}]}`,
		"assistant_status_only": `{"model":"m1","input":[
			{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"a1"}]}]}`,
	} {
		t.Run("accept_"+name, func(t *testing.T) {
			req, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{})
			if err != nil {
				t.Fatalf("rejected: %v", err)
			}
			var text []string
			for _, m := range req.Messages {
				if m.Role == RoleAssistant {
					text = append(text, textOf(m.Parts, ""))
				}
			}
			if len(text) != 1 || text[0] != "a1" {
				t.Fatalf("assistant text lost: %+v", req.Messages)
			}
		})
	}
	// Stateless metadata must stay bounded: state references, non-completed
	// assistant status and non-string ids are still rejected.
	for name, body := range map[string]string{
		"assistant_incomplete":   `{"model":"m1","input":[{"type":"message","role":"assistant","status":"in_progress","content":[{"type":"output_text","text":"x"}]}]}`,
		"assistant_bad_id":       `{"model":"m1","input":[{"type":"message","role":"assistant","id":7,"status":"completed","content":[{"type":"output_text","text":"x"}]}]}`,
		"assistant_bad_status":   `{"model":"m1","input":[{"type":"message","role":"assistant","status":true,"content":[{"type":"output_text","text":"x"}]}]}`,
		"assistant_empty_status": `{"model":"m1","input":[{"type":"message","role":"assistant","status":"","content":[{"type":"output_text","text":"x"}]}]}`,
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			if _, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("out-of-scope assistant metadata accepted")
			}
		})
	}

	// A private sibling and an unrecognized replay reference on an assistant
	// message are unknown siblings: the boundary strips and reports them, so
	// the assistant text still decodes.
	for name, tc := range map[string]struct {
		body string
		path string
	}{
		"assistant_unknown_field": {`{"model":"m1","input":[{"type":"message","role":"assistant","id":"m","status":"completed","private-extension":true,"content":[{"type":"output_text","text":"x"}]}]}`, "/input/0/private-extension"},
		"assistant_reference":     {`{"model":"m1","input":[{"type":"message","role":"assistant","ref":"item_1","content":[{"type":"output_text","text":"x"}]}]}`, "/input/0/ref"},
	} {
		t.Run("stripped_"+name, func(t *testing.T) {
			requireUnknownStripped(t, OpenAIResponses, []byte(tc.body), tc.path)
		})
	}

	// A Chat source converted to Responses is also explicitly stateless.
	chat := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	converted, err := ConvertRequest(OpenAIChat, OpenAIResponses, chat, RequestOptions{Strict: true})
	if err != nil || !bytes.Contains(converted.Body, []byte(`"store":false`)) {
		t.Fatalf("chat->responses: %v %s", err, converted.Body)
	}
}

// TestResponsesNonAssistantMessageIDIsDropped pins the C4 replay-id shape on a
// non-assistant message: the text stays, the server item id never enters the
// shared conversation, and a non-string id is still rejected.
func TestResponsesNonAssistantMessageIDIsDropped(t *testing.T) {
	body := []byte(`{"model":"m1","input":[{"type":"message","role":"user","id":"msg_user_1","content":[{"type":"input_text","text":"Synthetic question."}]}]}`)
	req, losses, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("user message id refused: %v", err)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != RoleUser || req.Messages[0].Parts[0].Text != "Synthetic question." {
		t.Fatalf("user message changed: %+v", req.Messages)
	}
	if req.Messages[0].Parts[0].ID != "" {
		t.Fatalf("user message id retained: %+v", req.Messages[0].Parts[0])
	}
	if len(losses) != 0 {
		t.Fatalf("user message id losses = %v", losses)
	}

	invalid := []byte(`{"model":"m1","input":[{"type":"message","role":"user","id":7,"content":"Synthetic question."}]}`)
	if _, _, err := DecodeRequest(OpenAIResponses, invalid, RequestOptions{}); err == nil {
		t.Fatal("non-string user message id accepted")
	}
}

const responsesValidStream = "event: response.created\n" +
	"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"model\":\"m1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
	"event: response.in_progress\n" +
	"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"model\":\"m1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
	"event: response.output_item.added\n" +
	"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
	"event: response.content_part.added\n" +
	"data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n" +
	"event: response.output_text.delta\n" +
	"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hé\"}\n\n" +
	"event: response.output_text.delta\n" +
	"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"llo\"}\n\n" +
	"event: response.output_text.done\n" +
	"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"Héllo\"}\n\n" +
	"event: response.content_part.done\n" +
	"data: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"Héllo\",\"annotations\":[]}}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Héllo\",\"annotations\":[]}]}}\n\n" +
	"event: response.output_item.added\n" +
	"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"\",\"status\":\"in_progress\"}}\n\n" +
	"event: response.function_call_arguments.delta\n" +
	"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"x\\\":1}\"}\n\n" +
	"event: response.function_call_arguments.done\n" +
	"data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":1,\"arguments\":\"{\\\"x\\\":1}\"}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"{\\\"x\\\":1}\",\"status\":\"completed\"}}\n\n" +
	"event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[" +
	"{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Héllo\",\"annotations\":[]}]}," +
	"{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"{\\\"x\\\":1}\",\"status\":\"completed\"}]," +
	"\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\n\n"

func TestResponsesCodecTypedTerminal(t *testing.T) {
	for _, step := range []int{0, 1, 7} {
		t.Run("byte_split", func(t *testing.T) {
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			frames := feedDecoder(t, d, []byte(responsesValidStream), step)
			tail, err := d.Close()
			if err != nil {
				t.Fatalf("close: %v", err)
			}
			frames = append(frames, tail...)
			events := eventsOf(frames)
			if got := joinedText(events); got != "Héllo" {
				t.Fatalf("text got %q", got)
			}
			if got := joinedToolArgs(events); got != `{"x":1}` {
				t.Fatalf("args got %q", got)
			}
			start, ok := lookEvent(events, EventStart)
			if !ok || start.ID != "resp_1" || start.Model != "m1" {
				t.Fatalf("start: %+v %v", start, ok)
			}
			finish, ok := lookEvent(events, EventFinish)
			if !ok || finish.Finish != FinishToolCalls {
				t.Fatalf("finish: %+v %v", finish, ok)
			}
			usage, ok := lookEvent(events, EventUsage)
			if !ok || usage.Usage.InputTokens == nil || *usage.Usage.InputTokens != 3 ||
				usage.Usage.OutputTokens == nil || *usage.Usage.OutputTokens != 4 {
				t.Fatalf("usage: %+v %v", usage, ok)
			}
			if terminalCount(frames) != 1 {
				t.Fatalf("terminal count %d", terminalCount(frames))
			}
		})
	}

	bad := map[string]string{
		"event_mismatch":     replaceOnce(responsesValidStream, "event: response.completed", "event: response.created"),
		"annotation":         replaceOnce(responsesValidStream, "event: response.output_text.done", "event: response.output_text.annotation.added\ndata: {\"type\":\"response.output_text.annotation.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"annotation_index\":0,\"annotation\":{\"type\":\"url_citation\"}}\n\nevent: response.output_text.done"),
		"failed":             "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"x\",\"message\":\"private\"}}}\n\n",
		"error":              "event: error\ndata: {\"type\":\"error\",\"code\":\"x\",\"message\":\"private\"}\n\n",
		"text_mismatch":      replaceOnce(responsesValidStream, `"text":"Héllo"`, `"text":"Hullo"`),
		"args_mismatch":      replaceOnce(responsesValidStream, "\"arguments\":\"{\\\"x\\\":1}\"", "\"arguments\":\"{\\\"x\\\":2}\""),
		"final_mismatch":     replaceLast(responsesValidStream, `"text":"Héllo"`, `"text":"Hullo"`),
		"incomplete_unknown": "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"wat\"},\"model\":\"m1\",\"output\":[]}}\n\n",
		"after_terminal":     responsesValidStream + "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"more\"}\n\n",
	}
	for name, wire := range bad {
		t.Run(name, func(t *testing.T) {
			d, err := NewDecoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Feed([]byte(wire))
			if err == nil {
				_, err = d.Close()
			}
			if err == nil {
				t.Fatal("invalid typed stream succeeded")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("diagnostic leaked: %v", err)
			}
		})
	}

	// Invalid usage is telemetry only: the content and terminal still decode.
	t.Run("invalid_usage", func(t *testing.T) {
		wire := replaceOnce(responsesValidStream, `"usage":{"input_tokens":3,"output_tokens":4}`, `"usage":{"input_tokens":-1,"output_tokens":4}`)
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		frames, err := d.Feed([]byte(wire))
		if err != nil {
			t.Fatalf("invalid usage failed content: %v", err)
		}
		tail, err := d.Close()
		if err != nil {
			t.Fatal(err)
		}
		events := eventsOf(append(frames, tail...))
		if joinedText(events) != "Héllo" || terminalCount(append(frames, tail...)) != 1 {
			t.Fatal("content lost with invalid usage")
		}
	})

	// The Responses encoder writes typed events and a final response object
	// that agrees with the deltas it already sent.
	t.Run("encoder", func(t *testing.T) {
		e, err := NewEncoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		var out []byte
		for _, ev := range []Event{
			{Kind: EventStart, Model: "m1"},
			{Kind: EventText, Text: "Hé"},
			{Kind: EventText, Text: "llo"},
			{Kind: EventToolStart, Index: 3, ID: "call_a", Name: "get"},
			{Kind: EventToolArgs, Index: 3, Text: `{"x":1}`},
			{Kind: EventUsage, Usage: Usage{InputTokens: int64p(3), OutputTokens: int64p(4)}},
			{Kind: EventFinish, Finish: FinishToolCalls},
		} {
			wire, err := e.Encode(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, wire...)
		}
		wire, err := e.End()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, wire...)
		if !bytes.Contains(out, []byte("event: response.completed")) {
			t.Fatalf("no completed event: %s", out)
		}
		d, _ := NewDecoder(OpenAIResponses)
		frames := feedDecoder(t, d, out, 3)
		tail, err := d.Close()
		if err != nil {
			t.Fatalf("encoded stream is not decodable: %v\n%s", err, out)
		}
		events := eventsOf(append(frames, tail...))
		if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
			t.Fatalf("encoded content round trip: %q %q", joinedText(events), joinedToolArgs(events))
		}
		if finish, ok := lookEvent(events, EventFinish); !ok || finish.Finish != FinishToolCalls {
			t.Fatalf("encoded finish: %+v", finish)
		}
	})

	t.Run("fail_frame", func(t *testing.T) {
		e, _ := NewEncoder(OpenAIResponses)
		wire := e.Fail(ErrorInfo{Type: "server_error", Message: "safe"})
		if !bytes.Contains(wire, []byte("event: error")) || !bytes.Contains(wire, []byte(`"code":"server_error"`)) {
			t.Fatalf("error frame: %s", wire)
		}
	})

	if wire := EncodeError(OpenAIResponses, 429, ErrorInfo{Type: "rate_limit", Message: "safe"}); !bytes.Contains(wire, []byte(`"error"`)) || !bytes.Contains(wire, []byte(`"rate_limit"`)) {
		t.Fatalf("error envelope: %s", wire)
	}
}

func replaceOnce(s, old, new string) string {
	if !strings.Contains(s, old) {
		return s
	}
	return strings.Replace(s, old, new, 1)
}

func replaceLast(s, old, new string) string {
	i := strings.LastIndex(s, old)
	if i < 0 {
		return s
	}
	return s[:i] + new + s[i+len(old):]
}
