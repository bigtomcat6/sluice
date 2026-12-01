package protocol

import (
	"bytes"
	"strings"
	"testing"
)

func TestOllamaCodecNDJSON(t *testing.T) {
	req, lossy, err := DecodeRequest(Ollama, []byte(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`), RequestOptions{Strict: true})
	if err != nil || len(lossy) != 0 || !req.Stream {
		t.Fatalf("default stream: %v %v %+v", err, lossy, req)
	}
	req, _, err = DecodeRequest(Ollama, []byte(`{"model":"m1","stream":false,"messages":[{"role":"user","content":"x"}]}`), RequestOptions{})
	if err != nil || req.Stream {
		t.Fatalf("explicit stream false: %v %+v", err, req)
	}

	body := []byte(`{"model":"m1","messages":[
		{"role":"user","content":"List."},
		{"role":"assistant","content":"","tool_calls":[{"function":{"name":"ls","arguments":{"n":9007199254740993}}}]},
		{"role":"tool","tool_name":"ls","content":"ok"},
		{"role":"user","content":"Thanks."}],
		"tools":[{"type":"function","function":{"name":"ls","description":"List","parameters":{"type":"object","properties":{"n":{"type":"integer"}}}}}],
		"options":{"temperature":0.1,"top_k":40,"num_predict":512},"think":"high"}`)
	req, lossy, err = DecodeRequest(Ollama, body, RequestOptions{Strict: true})
	if err != nil || len(lossy) != 0 {
		t.Fatalf("decode: %v %v", err, lossy)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 512 || req.TopK == nil || *req.TopK != 40 ||
		req.Temperature != "0.1" || req.Reasoning == nil || req.Reasoning.Effort != "high" {
		t.Fatalf("options lost: %+v", req)
	}
	var call, result Part
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case PartToolCall:
				call = p
			case PartToolResult:
				result = p
			}
		}
	}
	if call.ID == "" || result.CallID != call.ID || result.Name != "ls" || string(call.Args) != `{"n":9007199254740993}` {
		t.Fatalf("tool association: %+v %+v", call, result)
	}

	rejected := map[string]string{
		"keep_alive":     `{"model":"m1","keep_alive":"1h","messages":[{"role":"user","content":"x"}]}`,
		"unknown_option": `{"model":"m1","messages":[{"role":"user","content":"x"}],"options":{"num_ctx":1}}`,
		"bad_format":     `{"model":"m1","messages":[{"role":"user","content":"x"}],"format":"xml"}`,
		"images":         `{"model":"m1","messages":[{"role":"user","content":"x","images":["AA"]}]}`,
		"unknown_msg":    `{"model":"m1","messages":[{"role":"user","content":"x","private-extension":true}]}`,
		"orphan":         `{"model":"m1","messages":[{"role":"tool","tool_name":"missing","content":"x"}]}`,
		"bad_args":       `{"model":"m1","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":[]}}]}]}`,
		"builtin_tool":   `{"model":"m1","messages":[{"role":"user","content":"x"}],"tools":[{"type":"web_search"}]}`,
		"unknown_top":    `{"model":"m1","messages":[{"role":"user","content":"x"}],"private-extension":true}`,
	}
	for name, raw := range rejected {
		t.Run("reject_"+name, func(t *testing.T) {
			if _, _, err := DecodeRequest(Ollama, []byte(raw), RequestOptions{}); err == nil {
				t.Fatal("unaudited Ollama request accepted")
			}
		})
	}

	// The encoder writes objects for tool arguments, never strings.
	out := mustConvertRequest(t, OpenAIChat, Ollama, chatBasic, RequestOptions{})
	if !bytes.Contains(out.Body, []byte(`"arguments":{"path":"/"}`)) || !bytes.Contains(out.Body, []byte(`"stream":false`)) {
		t.Fatalf("ollama request shape: %s", out.Body)
	}
	forced := `{"model":"m1","tool_choice":{"type":"function","function":{"name":"ls"}},"messages":[{"role":"user","content":"Q"}]}`
	if _, err := ConvertRequest(OpenAIChat, Ollama, []byte(forced), RequestOptions{Strict: true}); err == nil {
		t.Fatal("forced tool choice accepted")
	}

	// A complete response must be done; a tool call makes the shared finish
	// tool_calls even when Ollama says stop.
	respRaw := []byte(`{"model":"m1","message":{"role":"assistant","content":"Hi","tool_calls":[{"function":{"name":"get","arguments":{"x":1}}}]},"done":true,"done_reason":"stop","prompt_eval_count":3,"eval_count":4}`)
	resp, _, err := DecodeResponse(Ollama, respRaw, ResponseOptions{})
	if err != nil || resp.Finish != FinishToolCalls {
		t.Fatalf("response: %v %+v", err, resp)
	}
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 3 || resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 4 {
		t.Fatalf("usage: %+v", resp.Usage)
	}
	for _, p := range resp.Parts {
		if p.Kind == PartToolCall && p.ID == "" {
			t.Fatal("response tool call has no client ID")
		}
	}
	for name, raw := range map[string]string{
		"done_missing": `{"model":"m1","message":{"role":"assistant","content":"Hi"}}`,
		"done_false":   `{"model":"m1","message":{"role":"assistant","content":"Hi"},"done":false}`,
		"error":        `{"error":"private"}`,
		"unknown":      `{"model":"m1","message":{"role":"assistant","content":"Hi"},"done":true,"done_reason":"sparkle"}`,
	} {
		t.Run("response_reject_"+name, func(t *testing.T) {
			_, _, err := DecodeResponse(Ollama, []byte(raw), ResponseOptions{})
			if err == nil {
				t.Fatal("invalid Ollama response accepted")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("diagnostic leaked: %v", err)
			}
		})
	}

	const valid = "{\"model\":\"m1\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"Hé\"},\"done\":false}\n" +
		"{\"model\":\"m1\",\"message\":{\"role\":\"assistant\",\"content\":\"llo\"},\"done\":false}\n" +
		"{\"model\":\"m1\",\"message\":{\"role\":\"assistant\",\"content\":\"\",\"tool_calls\":[{\"id\":\"call_a\",\"function\":{\"name\":\"get\",\"arguments\":{\"x\":1}}}]},\"done\":false}\n" +
		"{\"model\":\"m1\",\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":3,\"eval_count\":4}\n"
	for _, step := range []int{0, 1, 9} {
		d, err := NewDecoder(Ollama)
		if err != nil {
			t.Fatal(err)
		}
		frames := feedDecoder(t, d, []byte(valid), step)
		tail, err := d.Close()
		if err != nil {
			t.Fatalf("close: %v", err)
		}
		frames = append(frames, tail...)
		events := eventsOf(frames)
		if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
			t.Fatalf("content: %q %q", joinedText(events), joinedToolArgs(events))
		}
		if finish, ok := lookEvent(events, EventFinish); !ok || finish.Finish != FinishToolCalls {
			t.Fatalf("finish: %+v", finish)
		}
		usage := mergedUsage(events)
		if usage.InputTokens == nil || *usage.InputTokens != 3 || usage.OutputTokens == nil || *usage.OutputTokens != 4 {
			t.Fatalf("usage: %+v", usage)
		}
		if terminalCount(frames) != 1 {
			t.Fatalf("terminal count %d", terminalCount(frames))
		}
	}

	bad := map[string]string{
		"no_done":      strings.TrimSuffix(valid, "{\"model\":\"m1\",\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":3,\"eval_count\":4}\n"),
		"after_done":   valid + "{\"model\":\"m1\",\"message\":{\"role\":\"assistant\",\"content\":\"more\"},\"done\":false}\n",
		"error":        "{\"error\":\"private\"}\n",
		"unknown_line": "{\"model\":\"m1\",\"private-extension\":true}\n",
		"bad_usage":    strings.Replace(valid, `"eval_count":4`, `"eval_count":-4`, 1),
	}
	for name, wire := range bad {
		t.Run("stream_reject_"+name, func(t *testing.T) {
			d, err := NewDecoder(Ollama)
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
				t.Fatal("invalid Ollama stream succeeded")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("diagnostic leaked: %v", err)
			}
		})
	}

	// The encoder writes NDJSON with one terminal done line.
	e, err := NewEncoder(Ollama)
	if err != nil {
		t.Fatal(err)
	}
	var streamOut []byte
	for _, ev := range []Event{
		{Kind: EventStart, Model: "m1"},
		{Kind: EventText, Text: "Hé"},
		{Kind: EventText, Text: "llo"},
		{Kind: EventToolStart, Index: 2, ID: "call_a", Name: "get"},
		{Kind: EventToolArgs, Index: 2, Text: `{"x":1}`},
		{Kind: EventUsage, Usage: Usage{InputTokens: int64p(3), OutputTokens: int64p(4)}},
		{Kind: EventFinish, Finish: FinishToolCalls},
	} {
		wire, err := e.Encode(ev)
		if err != nil {
			t.Fatal(err)
		}
		streamOut = append(streamOut, wire...)
	}
	wire, err := e.End()
	if err != nil {
		t.Fatal(err)
	}
	streamOut = append(streamOut, wire...)
	if !bytes.HasSuffix(streamOut, []byte("\n")) || !bytes.Contains(streamOut, []byte(`"done":true`)) {
		t.Fatalf("terminal line: %s", streamOut)
	}
	d, _ := NewDecoder(Ollama)
	frames := feedDecoder(t, d, streamOut, 4)
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("encoded stream: %v\n%s", err, streamOut)
	}
	events := eventsOf(append(frames, tail...))
	if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
		t.Fatalf("round trip: %q %q", joinedText(events), joinedToolArgs(events))
	}

	unrepresentable := Response{Parts: []Part{{Kind: PartText, Text: "no"}}, Finish: FinishContentFilter}
	if _, _, err := EncodeResponse(Ollama, &unrepresentable, ResponseOptions{}); err == nil {
		t.Fatal("Ollama invented a done reason for a content-filtered answer")
	}
	if wire := EncodeError(Ollama, 429, ErrorInfo{Type: "rate_limit", Message: "safe"}); string(wire) != `{"error":"safe"}` {
		t.Fatalf("error envelope: %s", wire)
	}
}
