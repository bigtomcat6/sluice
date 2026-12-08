package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestChatCodecAuditedSemantics(t *testing.T) {
	body := []byte(`{"model":"wire","messages":[{"role":"system","content":"rules"},{"role":"user","content":"hello"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"n\":9007199254740993}"}}]},{"role":"tool","tool_call_id":"c1","content":"answer"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"n":{"const":9007199254740993}},"$ref":"https://invalid.example/not-fetched"}}}],"n":1,"temperature":0.1234567890123456789}`)
	req, loss, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil || len(loss) != 0 {
		t.Fatalf("decode: %v %v", err, loss)
	}
	if len(req.Messages) != 3 || req.Messages[2].Parts[0].CallID != "c1" {
		t.Fatal("tool association lost")
	}
	out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("9007199254740993")) || !bytes.Contains(out, []byte("0.1234567890123456789")) {
		t.Fatal("number precision lost")
	}
	for _, args := range []string{"", "{", "not-json", "123"} {
		wire, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "f", "arguments": args}}}}}})
		r, _, err := DecodeRequest(OpenAIChat, wire, RequestOptions{})
		if err != nil {
			t.Fatalf("native arguments rejected: %v", err)
		}
		out, _, err := EncodeRequest(OpenAIChat, r, RequestOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var check struct {
			Messages []struct {
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
		if err := json.Unmarshal(out, &check); err != nil || check.Messages[0].ToolCalls[0].Function.Arguments != args {
			t.Fatal("arguments repaired or dropped")
		}
	}
	for name, body := range map[string]string{
		"n":            `{"model":"m","messages":[{"role":"user","content":"x"}],"n":2}`,
		"image_role":   `{"model":"m","messages":[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}}]}]}`,
		"builtin":      `{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"web_search"}]}`,
		"orphan":       `{"model":"m","messages":[{"role":"tool","tool_call_id":"missing","content":"x"}]}`,
		"duplicate":    `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
		"null_control": `{"model":"m","messages":[{"role":"user","content":"x"}],"parallel_tool_calls":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("unaudited semantics accepted")
			}
			if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("same-protocol bypass")
			}
		})
	}

	// Unknown siblings on known Chat objects are removed at the request
	// boundary and reported once; they no longer block decode or conversion.
	for name, tc := range map[string]struct {
		body string
		path string
	}{
		"nested":            {`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x","private-extension":true}]}]}`, "/messages/0/content/0/private-extension"},
		"message_extension": {`{"model":"m","messages":[{"role":"user","content":"x","private-extension":true}]}`, "/messages/0/private-extension"},
		"tool_extension":    {`{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","private-extension":true}}]}`, "/tools/0/function/private-extension"},
		"stream_options":    {`{"model":"m","messages":[{"role":"user","content":"x"}],"stream_options":{"unknown":true}}`, "/stream_options/unknown"},
		"format":            {`{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"text","unknown":true}}`, "/response_format/unknown"},
		"choice":            {`{"model":"m","messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"function","function":{"name":"f","unknown":true}}}`, "/tool_choice/function/unknown"},
	} {
		t.Run("stripped_"+name, func(t *testing.T) {
			requireUnknownStripped(t, OpenAIChat, []byte(tc.body), tc.path)
			if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(tc.body), RequestOptions{Strict: true}); err != nil {
				t.Fatalf("same-protocol convert: %v", err)
			}
		})
	}
}

func TestChatCodecResponseAndUsage(t *testing.T) {
	body := []byte(`{"model":"native","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":-1}}`)
	r, loss, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
	if err != nil || r.Parts[0].Text != "ok" || r.Usage.Known() || len(loss) != 1 || loss[0] != LossInvalidUsage {
		t.Fatalf("invalid usage blocked content: %v %v", err, loss)
	}
	out, _, err := EncodeResponse(OpenAIChat, r, ResponseOptions{Strict: true})
	if err != nil || !bytes.Contains(out, []byte(`"model":"native"`)) {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"error":{"message":"private"}}`,
		`{"choices":[{"message":{"content":"x","unknown":true},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"content":"x"},"finish_reason":"unknown"}]}`,
	} {
		if _, err := ConvertResponse(OpenAIChat, OpenAIChat, []byte(body), ResponseOptions{}); err == nil {
			t.Fatal("unsafe response accepted")
		}
	}
}

func TestChatCodecStreamLifecycle(t *testing.T) {
	valid := "data: {\"model\":\"native\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"雪\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"completion_tokens\":-1}}\n\n" + "data: [DONE]\n\n"
	d, _ := NewDecoder(OpenAIChat)
	e, _ := NewEncoder(OpenAIChat)
	var output []byte
	terminals := 0
	for _, b := range []byte(": comment\n\n" + valid) {
		frames, err := d.Feed([]byte{b})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range frames {
			for _, ev := range f.Events {
				wire, err := e.Encode(ev)
				if err != nil {
					t.Fatal(err)
				}
				output = append(output, wire...)
			}
			if f.Terminal {
				terminals++
				wire, err := e.End()
				if err != nil {
					t.Fatal(err)
				}
				output = append(output, wire...)
			}
		}
	}
	if _, err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if terminals != 1 || !bytes.Contains(output, []byte("雪")) || !bytes.HasSuffix(output, []byte("data: [DONE]\n\n")) {
		t.Fatal("missing content/terminal")
	}
	for name, wire := range map[string]string{
		"truncated":      strings.Split(valid, "data: [DONE]")[0],
		"missing_finish": "data: [DONE]\n\n",
		"error":          "data: {\"error\":{\"message\":\"private\"}}\n\n",
		"unknown_event":  "event: unreviewed\ndata: {\"choices\":[]}\n\n",
		"unknown_delta":  "data: {\"choices\":[{\"delta\":{\"unknown\":true}}]}\n\n",
		"after_terminal": valid + "data: {}\n\n",
		"bad_unicode":    "data: {\"choices\":[{\"delta\":{\"content\":\"\\ud800\"}}]}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := NewDecoder(OpenAIChat)
			_, err := d.Feed([]byte(wire))
			if err == nil {
				_, err = d.Close()
			}
			if err == nil {
				t.Fatal("invalid stream succeeded")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatal("diagnostic leaked")
			}
		})
	}
}
