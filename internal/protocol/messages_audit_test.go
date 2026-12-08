package protocol

import (
	"bytes"
	"strings"
	"testing"
)

func TestMessagesCodecStreamItemIdentity(t *testing.T) {
	const wire = `data: {"type":"message_start","message":{"id":"m","model":"m","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"a"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"b","signature":"start"}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"c"}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"delta"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_a","name":"f","input":{}}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}

data: {"type":"message_stop"}

`
	d, err := NewDecoder(AnthropicMessages)
	if err != nil {
		t.Fatal(err)
	}
	frames := feedDecoder(t, d, []byte(wire), 5)
	if _, err := d.Close(); err != nil {
		t.Fatal(err)
	}
	var content []Event
	for _, ev := range eventsOf(frames) {
		switch ev.Kind {
		case EventText, EventThinking, EventSignature, EventToolStart, EventToolArgs:
			content = append(content, ev)
		}
	}
	want := []int{0, 1, 1, 1, 1, 2, 2}
	if len(content) != len(want) {
		t.Fatalf("content events=%d", len(content))
	}
	for i, ev := range content {
		if ev.ItemIndex != want[i] {
			t.Fatalf("event %d item=%d want=%d", i, ev.ItemIndex, want[i])
		}
		if (ev.Kind == EventToolStart || ev.Kind == EventToolArgs) && ev.Index != 0 {
			t.Fatalf("tool index conflated with block identity: %+v", ev)
		}
	}
}

func TestMessagesCodecBlocksAndTools(t *testing.T) {
	body := []byte(`{"model":"m1","max_tokens":512,"system":"Be brief.","messages":[
		{"role":"user","content":"List files."},
		{"role":"assistant","content":[
			{"type":"tool_use","id":"call_1","name":"ls","input":{"path":"/"}},
			{"type":"tool_use","id":"call_2","name":"pwd","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"call_1","content":"a.txt"},
			{"type":"tool_result","tool_use_id":"call_2","content":"/"}]},
		{"role":"user","content":"Thanks."}],
		"tools":[{"name":"ls","description":"List","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
			{"name":"pwd","description":"Where","input_schema":{"type":"object","properties":{}}}],
		"tool_choice":{"type":"auto"},"temperature":0.7,"top_k":40,"stop_sequences":["S"]}`)
	req, lossy, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
	if err != nil || len(lossy) != 0 {
		t.Fatalf("decode: %v %v", err, lossy)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 512 || textOf(req.System, "\n") != "Be brief." {
		t.Fatalf("shape lost: %+v", req)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("messages: %+v", req.Messages)
	}
	if req.Messages[1].Role != RoleAssistant || len(req.Messages[1].Parts) != 2 ||
		req.Messages[1].Parts[1].ID != "call_2" || string(req.Messages[1].Parts[0].Args) != `{"path":"/"}` {
		t.Fatalf("tool calls: %+v", req.Messages[1])
	}
	results := req.Messages[2]
	for _, p := range results.Parts {
		if p.Kind != PartToolResult {
			t.Fatalf("tool-result-only container produced user content: %+v", results)
		}
	}
	if results.Parts[0].CallID != "call_1" || results.Parts[1].CallID != "call_2" {
		t.Fatalf("tool result association: %+v", results)
	}
	out, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"max_tokens":512`, `"system":"Be brief."`, `"type":"tool_use"`, `"type":"tool_result"`, `"stop_sequences":["S"]`} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
	round, _, err := DecodeRequest(AnthropicMessages, out, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("round trip: %v\n%s", err, out)
	}
	if len(round.Messages) != 3 || round.Messages[2].Parts[0].CallID != "call_1" ||
		round.Messages[2].Parts[2].Text != "Thanks." {
		t.Fatalf("round trip association: %+v", round.Messages)
	}

	// Messages requires a positive output limit.
	if _, _, err := DecodeRequest(AnthropicMessages, []byte(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`), RequestOptions{}); err == nil {
		t.Fatal("missing max_tokens accepted")
	}
	for _, n := range []string{"0", "-1", `"5"`} {
		raw := `{"model":"m1","max_tokens":` + n + `,"messages":[{"role":"user","content":"x"}]}`
		if _, _, err := DecodeRequest(AnthropicMessages, []byte(raw), RequestOptions{}); err == nil {
			t.Fatalf("max_tokens %s accepted", n)
		}
	}
	chat := []byte(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`)
	if _, err := ConvertRequest(OpenAIChat, AnthropicMessages, chat, RequestOptions{}); err == nil {
		t.Fatal("conversion without an output limit invented one")
	}
	converted, err := ConvertRequest(OpenAIChat, AnthropicMessages, chat, RequestOptions{DefaultMaxTokens: 64})
	if err != nil || !bytes.Contains(converted.Body, []byte(`"max_tokens":64`)) {
		t.Fatalf("default output limit: %v %s", err, converted.Body)
	}
}

const messagesValidStream = "event: message_start\n" +
	"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"cache_creation_input_tokens\":1,\"cache_read_input_tokens\":1}}}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hé\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"llo\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"TH\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"SIG\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_a\",\"name\":\"get\",\"input\":{}}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"x\\\":\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"1}\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":2}\n\n" +
	"event: message_delta\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":4}}\n\n" +
	"event: message_stop\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

func TestMessagesCodecStreamLifecycle(t *testing.T) {
	for _, step := range []int{0, 1, 11} {
		d, err := NewDecoder(AnthropicMessages)
		if err != nil {
			t.Fatal(err)
		}
		frames := feedDecoder(t, d, []byte(messagesValidStream), step)
		tail, err := d.Close()
		if err != nil {
			t.Fatalf("close: %v", err)
		}
		frames = append(frames, tail...)
		events := eventsOf(frames)
		if got := joinedText(events); got != "Héllo" {
			t.Fatalf("text %q", got)
		}
		if got := joinedToolArgs(events); got != `{"x":1}` {
			t.Fatalf("args %q", got)
		}
		sig, ok := lookEvent(events, EventSignature)
		if !ok || sig.Signature != "SIG" || sig.Origin != AnthropicMessages {
			t.Fatalf("signature: %+v %v", sig, ok)
		}
		finish, ok := lookEvent(events, EventFinish)
		if !ok || finish.Finish != FinishToolCalls {
			t.Fatalf("finish: %+v", finish)
		}
		usage := mergedUsage(events)
		if usage.InputTokens == nil || *usage.InputTokens != 3 ||
			usage.CachedTokens == nil || *usage.CachedTokens != 1 ||
			usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 1 ||
			usage.OutputTokens == nil || *usage.OutputTokens != 4 {
			t.Fatalf("usage: %+v", usage)
		}
		if terminalCount(frames) != 1 {
			t.Fatalf("terminal count %d", terminalCount(frames))
		}
	}

	bad := map[string]string{
		"delta_without_start":  "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n",
		"start_out_of_order":   replaceOnce(messagesValidStream, `"index":1,"content_block":{"type":"thinking"`, `"index":3,"content_block":{"type":"thinking"`),
		"delta_wrong_block":    replaceOnce(messagesValidStream, `"index":1,"delta":{"type":"thinking_delta"`, `"index":1,"delta":{"type":"text_delta"`),
		"unknown_event":        "event: content_block_note\ndata: {\"type\":\"content_block_note\",\"index\":0}\n\n",
		"name_mismatch":        "event: message_delta\ndata: {\"type\":\"message_stop\"}\n\n",
		"stop_without_reason":  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[]}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		"content_after_reason": replaceOnce(messagesValidStream, "event: message_stop", "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":3,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: message_stop"),
		"tool_result_block":    "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[]}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_result\",\"tool_use_id\":\"x\"}}\n\n",
		"image_block":          "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[]}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"image\",\"source\":{\"type\":\"url\",\"url\":\"x\"}}}\n\n",
		"truncated":            strings.Split(messagesValidStream, "event: message_stop")[0],
		"bad_usage":            replaceOnce(messagesValidStream, `"usage":{"output_tokens":4}`, `"usage":{"output_tokens":-4}`),
	}
	for name, wire := range bad {
		t.Run(name, func(t *testing.T) {
			d, err := NewDecoder(AnthropicMessages)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Feed([]byte(wire))
			if err == nil {
				_, err = d.Close()
			}
			if name == "bad_usage" {
				if err != nil {
					t.Fatalf("invalid usage failed the stream: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid stream succeeded")
			}
			if strings.Contains(err.Error(), "SIG") {
				t.Fatalf("diagnostic leaked: %v", err)
			}
		})
	}

	// The encoder produces the same block lifecycle and a decodable stream.
	e, err := NewEncoder(AnthropicMessages)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, ev := range []Event{
		{Kind: EventStart, Model: "m1"},
		{Kind: EventText, Text: "Hé"},
		{Kind: EventText, Text: "llo"},
		{Kind: EventThinking, Text: "TH", Origin: AnthropicMessages},
		{Kind: EventSignature, Signature: "SIG", Origin: AnthropicMessages},
		{Kind: EventToolStart, Index: 7, ID: "call_a", Name: "get"},
		{Kind: EventToolArgs, Index: 7, Text: `{"x":1}`},
		{Kind: EventUsage, Usage: Usage{InputTokens: int64p(3), CachedTokens: int64p(1), CacheWriteTokens: int64p(1), OutputTokens: int64p(4)}},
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
	if !bytes.Contains(out, []byte("event: message_start")) || !bytes.HasSuffix(out, []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")) {
		t.Fatalf("lifecycle: %s", out)
	}
	d, _ := NewDecoder(AnthropicMessages)
	frames := feedDecoder(t, d, out, 5)
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("encoded stream: %v\n%s", err, out)
	}
	events := eventsOf(append(frames, tail...))
	if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
		t.Fatalf("round trip: %q %q", joinedText(events), joinedToolArgs(events))
	}
	if sig, ok := lookEvent(events, EventSignature); !ok || sig.Signature != "SIG" {
		t.Fatalf("signature round trip: %+v", sig)
	}
}

func TestMessagesCodecRejectsLoss(t *testing.T) {
	// Request-side unsupported semantics are hard errors even when not strict.
	rejected := map[string]string{
		"server_tool":                 `{"model":"m1","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"x","name":"web_search","input":{}}]}]}`,
		"document_missing_media_type": `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","data":"x"}}]}]}`,
		"unknown_block":               `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"audio","source":{}}]}]}`,
		"thinking_zero":               `{"model":"m1","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":0},"messages":[{"role":"user","content":"x"}]}`,
		"thinking_kind":               `{"model":"m1","max_tokens":64,"thinking":{"type":"mystery"},"messages":[{"role":"user","content":"x"}]}`,
		"choice_type":                 `{"model":"m1","max_tokens":64,"tool_choice":{"type":"mystery"},"messages":[{"role":"user","content":"x"}]}`,
		"orphan_result":               `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"missing","content":"x"}]}]}`,
		"duplicate":                   `{"model":"m1","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}},{"type":"tool_use","id":"c","name":"g","input":{}}]}]}`,
	}
	for name, body := range rejected {
		t.Run(name, func(t *testing.T) {
			if _, _, err := DecodeRequest(AnthropicMessages, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("unaudited Messages request accepted")
			}
		})
	}

	// Unknown siblings are stripped at the boundary and reported once; they
	// are no longer request-side unsupported semantics.
	for name, tc := range map[string]struct {
		body string
		path string
	}{
		"nested":       {`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"x","private-extension":true}]}]}`, "/messages/0/content/0/private-extension"},
		"choice_extra": {`{"model":"m1","max_tokens":64,"tool_choice":{"type":"auto","private-extension":true},"messages":[{"role":"user","content":"x"}]}`, "/tool_choice/private-extension"},
		"unknown_top":  {`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":"x"}],"private-extension":true}`, "/private-extension"},
	} {
		t.Run("stripped_"+name, func(t *testing.T) {
			requireUnknownStripped(t, AnthropicMessages, []byte(tc.body), tc.path)
		})
	}

	// A user top-level image with a legal base64 source is representable. The
	// source, role and detail boundaries live in TestMediaMessagesImage.
	imageBody := messagesImageBody(messagesUserImageMessage(`{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `"}`))
	imageReq, loss, err := DecodeRequest(AnthropicMessages, imageBody, RequestOptions{Strict: true})
	if err != nil || len(loss) != 0 {
		t.Fatalf("audited image decode: %v %v", err, loss)
	}
	if parts := imageReq.Messages[0].Parts; len(parts) != 1 || parts[0].Kind != PartImage || parts[0].Data != messagesPNG {
		t.Fatalf("audited image shape: %+v", parts)
	}

	// Signed thinking history is dropped when it leaves Messages: its
	// signature is only valid for Anthropic, and a failover target must still
	// receive the conversation. A Chat route with a reasoning field keeps the
	// text and reports only the signature loss.
	signed := []byte(`{"model":"m1","max_tokens":64,"messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"TH","signature":"SIG"}]},
		{"role":"user","content":"Q"}]}`)
	crossed, err := ConvertRequest(AnthropicMessages, OpenAIResponses, signed, RequestOptions{})
	if err != nil {
		t.Fatalf("signed thinking history was refused: %v", err)
	}
	if bytes.Contains(crossed.Body, []byte("SIG")) || bytes.Contains(crossed.Body, []byte("TH")) {
		t.Fatalf("signed thinking crossed protocols: %s", crossed.Body)
	}
	eqStrings(t, "responses signed thinking loss", crossed.Lossy, []string{LossThinking, LossThinkingSignature})
	withField, err := ConvertRequest(AnthropicMessages, OpenAIChat, signed, RequestOptions{ChatReasoningField: "reasoning_content"})
	if err != nil {
		t.Fatalf("signed thinking history into Chat was refused: %v", err)
	}
	if !bytes.Contains(withField.Body, []byte(`"reasoning_content":"TH"`)) || bytes.Contains(withField.Body, []byte("SIG")) {
		t.Fatalf("Chat reasoning history was not preserved: %s", withField.Body)
	}
	eqStrings(t, "chat signed thinking loss", withField.Lossy, []string{LossThinkingSignature})
	if _, err := ConvertResponse(AnthropicMessages, OpenAIChat,
		[]byte(`{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"thinking","thinking":"TH","signature":"SIG"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":1,"cache_read_input_tokens":1,"output_tokens":1}}`),
		ResponseOptions{}); err == nil {
		t.Fatal("signed response thinking crossed into Chat")
	}
	if _, err := ConvertResponse(AnthropicMessages, OpenAIResponses,
		[]byte(`{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"thinking","thinking":"TH","signature":"SIG"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":1,"cache_read_input_tokens":1,"output_tokens":1}}`),
		ResponseOptions{}); err == nil {
		t.Fatal("signed response thinking crossed protocols")
	}
	sealed := Response{Parts: []Part{{Kind: PartThinking, Opaque: "SEALED", Origin: OpenAIResponses}}, Finish: FinishStop}
	if _, _, err := EncodeResponse(AnthropicMessages, &sealed, ResponseOptions{}); err == nil {
		t.Fatal("sealed reasoning crossed protocols")
	}

	// Effort and budget keep exact target spellings; they are never
	// approximated into the other protocol's control.
	chatEffort := []byte(`{"model":"m1","reasoning_effort":"high","messages":[{"role":"user","content":"Q"}]}`)
	exact, err := ConvertRequest(OpenAIChat, AnthropicMessages, chatEffort, RequestOptions{Strict: true, DefaultMaxTokens: 16384})
	if err != nil || !bytes.Contains(exact.Body, []byte(`"output_config":{"effort":"high"}`)) {
		t.Fatalf("Chat effort was not expressed as the exact Messages control: %v %s", err, exact.Body)
	}
	anthropicBudget := []byte(`{"model":"m1","max_tokens":32768,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"Q"}]}`)
	if _, err := ConvertRequest(AnthropicMessages, OpenAIChat, anthropicBudget, RequestOptions{Strict: true}); err == nil {
		t.Fatal("budget was approximated into an effort")
	}

	if wire := EncodeError(AnthropicMessages, 429, ErrorInfo{Type: "rate_limit", Message: "safe"}); !bytes.Contains(wire, []byte(`"type":"error"`)) || !bytes.Contains(wire, []byte(`"rate_limit_error"`)) {
		t.Fatalf("error envelope: %s", wire)
	}

	// A Messages stream cannot interleave two tool blocks.
	e, err := NewEncoder(AnthropicMessages)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventStart, Model: "m1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventToolStart, Index: 0, ID: "a", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventToolStart, Index: 1, ID: "b", Name: "two"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventToolArgs, Index: 0, Text: `{}`}); err == nil {
		t.Fatal("interleaved tool arguments were written into the wrong block")
	}
}
