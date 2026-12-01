package integration

// Legacy Chat compatibility through the real Core. Chat-to-Chat keeps the raw
// assembled body: illegal function arguments are not repaired, numeric values
// keep their source bytes, legal overlays determine the effective limits that
// are sent, and the upstream stream_options merge remains observable.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

func TestProtocolMatrixLegacyChat(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	f.Configure(t, func(doc *credentials.RouterDocument) {
		doc.Links[0].Body = map[string]json.RawMessage{
			"max_tokens":  json.RawMessage("128"),
			"temperature": json.RawMessage("0.25"),
		}
	})

	t.Run("raw_arguments_and_effective_limits", func(t *testing.T) {
		body := legacyChatBody(t, false)
		setJSONReply(t, f, legacyChatTextResponse())
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		if status != http.StatusOK {
			t.Fatalf("client status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("sends=%d", len(sends)-before)
		}
		send := sends[before]
		if send.URL != "/v1/chat/completions" {
			t.Fatalf("upstream URL=%q", send.URL)
		}
		top := jsonObjectMap(t, send.Body)

		// The endpoint overlay is effective; the oversized client limit is not
		// rejected before the overlay can legally replace it.
		if got := string(top["max_tokens"]); got != "128" {
			t.Fatalf("effective max_tokens=%q body=%s", got, send.Body)
		}
		if got := string(top["temperature"]); got != "0.25" {
			t.Fatalf("overlaid temperature=%q body=%s", got, send.Body)
		}
		// Values outside float64 precision and null reasoning history keep their
		// exact bytes; the raw compatibility path never decodes them in the IR.
		if !bytes.Contains(send.Body, []byte(`"seed":9007199254740993`)) {
			t.Fatalf("numeric precision changed: %s", send.Body)
		}
		if !bytes.Contains(send.Body, []byte(`"reasoning_content":null`)) {
			t.Fatalf("null reasoning was rewritten: %s", send.Body)
		}
		var messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				got = append(got, call.Function.Arguments)
			}
		}
		want := []string{"", "{", "not-json"}
		if len(got) != len(want) {
			t.Fatalf("raw arguments=%q want %q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("raw argument[%d]=%q want %q", i, got[i], want[i])
			}
		}
	})

	t.Run("stream_options_merge", func(t *testing.T) {
		body := legacyChatStreamBody(t)
		setStreamReply(t, f, []byte(
			`data: {"id":"chatcmpl-legacy","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`+"\n\n"+
				`data: {"choices":[{"index":0,"delta":{"content":"legacy stream"},"finish_reason":null}]}`+"\n\n"+
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3}}`+"\n\n"+
				"data: [DONE]\n\n"), protocol.OpenAIChat)
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, body)
		if status != http.StatusOK {
			t.Fatalf("client status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("sends=%d", len(sends)-before)
		}
		top := jsonObjectMap(t, sends[before].Body)
		if string(top["stream"]) != "true" {
			t.Fatalf("stream=%s", top["stream"])
		}
		var options map[string]json.RawMessage
		if json.Unmarshal(top["stream_options"], &options) != nil || string(options["include_usage"]) != "true" {
			t.Fatalf("stream_options=%s", top["stream_options"])
		}
	})

	t.Run("bad_arguments_response_passthrough", func(t *testing.T) {
		response := `{"id":"chatcmpl-raw","object":"chat.completion","created":1,"model":"wire-large","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[` +
			`{"id":"call_empty","type":"function","function":{"name":"read_file","arguments":""}},` +
			`{"id":"call_half","type":"function","function":{"name":"read_file","arguments":"{"}}]},` +
			`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":6}}`
		setJSONReply(t, f, []byte(response))
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, legacyChatBody(t, false))
		if status != http.StatusOK {
			t.Fatalf("client status=%d body=%s", status, raw)
		}
		if !bytes.Contains(raw, []byte(`"arguments":""`)) || !bytes.Contains(raw, []byte(`"arguments":"{"`)) {
			t.Fatalf("raw response arguments changed: %s", raw)
		}
		if bytes.Contains(raw, []byte("upstream response cannot be represented")) {
			t.Fatalf("legacy response was converted instead of passed through: %s", raw)
		}
	})
	t.Run("restart_keeps_configuration", func(t *testing.T) {
		f.Restart(t)
		setJSONReply(t, f, legacyChatTextResponse())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, legacyChatBody(t, false))
		if status != http.StatusOK {
			t.Fatalf("request after restart status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		top := jsonObjectMap(t, sends[len(sends)-1].Body)
		if string(top["max_tokens"]) != "128" {
			t.Fatalf("restart lost the published endpoint overlay: %s", sends[len(sends)-1].Body)
		}
	})

}

func legacyChatBody(t *testing.T, stream bool) []byte {
	t.Helper()
	return wireJSON(map[string]any{
		"model":       protocolRouteID,
		"stream":      stream,
		"max_tokens":  999999,
		"temperature": 0.9876543210987654,
		"seed":        json.RawMessage("9007199254740993"),
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}}},
		},
		"messages": []any{
			map[string]any{"role": "system", "content": "legacy system"},
			map[string]any{
				"role": "assistant", "content": "", "reasoning_content": nil,
				"tool_calls": []any{
					map[string]any{"id": "call_empty", "type": "function", "function": map[string]any{"name": "read_file", "arguments": ""}},
					map[string]any{"id": "call_half", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{"}},
					map[string]any{"id": "call_text", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "not-json"}},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_empty", "content": "empty result"},
			map[string]any{"role": "tool", "tool_call_id": "call_half", "content": "half result"},
			map[string]any{"role": "tool", "tool_call_id": "call_text", "content": "text result"},
			map[string]any{"role": "user", "content": "continue"},
		},
	})
}

func legacyChatStreamBody(t *testing.T) []byte {
	t.Helper()
	body := map[string]any{
		"model":          protocolRouteID,
		"stream":         true,
		"max_tokens":     4096,
		"stream_options": map[string]any{},
		"messages": []any{
			map[string]any{"role": "user", "content": "stream legacy"},
		},
	}
	return wireJSON(body)
}

func legacyChatTextResponse() []byte {
	return []byte(`{"id":"chatcmpl-legacy","object":"chat.completion","created":1,"model":"wire-large","choices":[{"index":0,"message":{"role":"assistant","content":"legacy final"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3}}`)
}
