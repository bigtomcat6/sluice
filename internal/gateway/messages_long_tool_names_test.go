package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// Messages clients accept tool names up to 128 bytes while a flat Chat or
// Responses function target keeps the 64-byte name. These fixtures pin the
// exact deterministic alias for an ordinary 73-byte name: the first 46 bytes,
// then "__" and the first 16 lowercase hex digits of SHA256("\x00" + name).
func messagesLongToolName() (name, alias string) {
	return strings.Repeat("a", 72) + "z", strings.Repeat("a", 46) + "__a49d4dcc45867386"
}

type messagesLongToolTarget struct {
	name     string
	api      string
	path     string
	upstream protocol.ID
}

func messagesLongToolTargets() []messagesLongToolTarget {
	return []messagesLongToolTarget{
		{name: "chat", api: "openai-compatible", path: "/chat/completions", upstream: protocol.OpenAIChat},
		{name: "responses", api: "openai-responses", path: "/responses", upstream: protocol.OpenAIResponses},
	}
}

func messagesLongToolTargetStreamBody(upstream protocol.ID, alias string) string {
	if upstream == protocol.OpenAIChat {
		return longNamespaceChatToolStream(alias)
	}
	return `data: {"type":"response.created","response":{"id":"resp_long","model":"wire","status":"in_progress","output":[]}}` + "\n\n" +
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_long","call_id":"call_long","name":"` + alias + `","arguments":"","status":"in_progress"}}` + "\n\n" +
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_long","output_index":0,"delta":"{\"q\":1}"}` + "\n\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_long","call_id":"call_long","name":"` + alias + `","arguments":"{\"q\":1}","status":"completed"}}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_long","model":"wire","status":"completed","output":[{"type":"function_call","id":"fc_long","call_id":"call_long","name":"` + alias + `","arguments":"{\"q\":1}","status":"completed"}]}}` + "\n\n"
}

func messagesLongToolTargetNonStreamBody(upstream protocol.ID, alias string) string {
	if upstream == protocol.OpenAIChat {
		return `{"id":"chatcmpl-long-tool-1","object":"chat.completion","created":1,"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_long","type":"function","function":{"name":"` + alias + `","arguments":"{\"q\":1}"}}]},"finish_reason":"tool_calls"}]}`
	}
	return `{"id":"resp_long","object":"response","created_at":1,"status":"completed","model":"wire","output":[{"type":"function_call","id":"fc_long","call_id":"call_long","name":"` + alias + `","arguments":"{\"q\":1}","status":"completed"}]}`
}

func messagesLongToolTargetDoneBody(upstream protocol.ID) string {
	if upstream == protocol.OpenAIChat {
		return `{"id":"chatcmpl-long-tool-2","object":"chat.completion","created":1,"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	}
	return `{"id":"resp_long_2","object":"response","created_at":1,"status":"completed","model":"wire","output":[{"type":"message","id":"msg_long_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`
}

func messagesLongToolDefinition(longName string) string {
	return `[{"name":"` + longName + `","description":"Synthetic lookup.","input_schema":{"type":"object","properties":{"q":{"type":"integer"}}}}]`
}

// validateMessagesLongToolTargetRequest checks that the selected target body
// carries the flat alias for the definition and, on the replayed turn, for the
// assistant call history. The original long name must never reach the target.
func validateMessagesLongToolTargetRequest(upstream protocol.ID, turn int, stream bool, raw []byte, longName, alias string) error {
	if bytes.Contains(raw, []byte(longName)) {
		return fmt.Errorf("turn %d leaked the original long name: %s", turn, raw)
	}
	switch upstream {
	case protocol.OpenAIChat:
		var request struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			Tools  []struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct {
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return fmt.Errorf("turn %d body is not JSON: %w", turn, err)
		}
		if request.Model != "wire" || request.Stream != stream || len(request.Tools) != 1 ||
			request.Tools[0].Type != "function" || request.Tools[0].Function.Name != alias {
			return fmt.Errorf("turn %d tools did not use the flat alias: %s", turn, raw)
		}
		if turn == 1 {
			if len(request.Messages) != 1 || request.Messages[0].Role != "user" ||
				!bytes.Contains(request.Messages[0].Content, []byte(`"Synthetic question."`)) {
				return fmt.Errorf("first turn shape = %s", raw)
			}
			return nil
		}
		if turn != 2 || stream {
			return fmt.Errorf("unexpected turn %d stream=%t: %s", turn, stream, raw)
		}
		var sawCall, sawResult bool
		for _, message := range request.Messages {
			if message.Role == "assistant" && len(message.ToolCalls) > 0 {
				call := message.ToolCalls[0]
				if sawResult || len(message.ToolCalls) != 1 || call.ID != "call_long" ||
					call.Type != "function" || call.Function.Name != alias || call.Function.Arguments != `{"q":1}` {
					return fmt.Errorf("replayed assistant call = %+v: %s", message, raw)
				}
				sawCall = true
			}
			if message.Role == "tool" {
				var content string
				if sawResult || !sawCall || json.Unmarshal(message.Content, &content) != nil ||
					message.ToolCallID != "call_long" || content != "Synthetic result." {
					return fmt.Errorf("replayed tool result = %+v: %s", message, raw)
				}
				sawResult = true
			}
		}
		if !sawCall || !sawResult {
			return fmt.Errorf("replayed history is incomplete: %s", raw)
		}
		return nil
	case protocol.OpenAIResponses:
		var request struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			Tools  []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tools"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return fmt.Errorf("turn %d body is not JSON: %w", turn, err)
		}
		tools := request.Tools
		if request.Model != "wire" || request.Stream != stream || len(tools) != 1 ||
			tools[0].Type != "function" || tools[0].Name != alias {
			return fmt.Errorf("turn %d tools did not use the flat alias: %s", turn, raw)
		}
		if turn == 1 {
			if !bytes.Contains(request.Input, []byte("Synthetic question.")) {
				return fmt.Errorf("first turn input = %s", request.Input)
			}
			return nil
		}
		if turn != 2 || stream {
			return fmt.Errorf("unexpected turn %d stream=%t: %s", turn, stream, raw)
		}
		var items []struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Output    json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(request.Input, &items); err != nil {
			return fmt.Errorf("replayed input is not an item list: %s", raw)
		}
		var sawCall, sawResult bool
		for _, item := range items {
			switch item.Type {
			case "function_call":
				if sawResult || item.CallID != "call_long" || item.Name != alias || item.Arguments != `{"q":1}` {
					return fmt.Errorf("replayed function call = %+v: %s", item, raw)
				}
				sawCall = true
			case "function_call_output":
				var output string
				if sawResult || !sawCall || item.CallID != "call_long" ||
					json.Unmarshal(item.Output, &output) != nil || output != "Synthetic result." {
					return fmt.Errorf("replayed function output = %+v: %s", item, raw)
				}
				sawResult = true
			}
		}
		if !bytes.Contains(request.Input, []byte("Synthetic question.")) || !sawCall || !sawResult {
			return fmt.Errorf("replayed history is incomplete: %s", raw)
		}
		return nil
	}
	return fmt.Errorf("unsupported target %s", upstream)
}

func messagesStreamToolUse(t *testing.T, wire []byte) (name, input string) {
	t.Helper()
	var nameCount int
	var args strings.Builder
	for _, line := range strings.Split(string(wire), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type         string `json:"type"`
			ContentBlock struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("Messages stream data is not JSON: %v\n%s", err, data)
		}
		if event.Type == "content_block_start" && event.ContentBlock.Type == "tool_use" {
			nameCount++
			name = event.ContentBlock.Name
		}
		if event.Type == "content_block_delta" && event.Delta.Type == "input_json_delta" {
			args.WriteString(event.Delta.PartialJSON)
		}
	}
	if nameCount != 1 {
		t.Fatalf("Messages tool_use starts = %d, want one: %s", nameCount, wire)
	}
	return name, args.String()
}

func messagesNonStreamToolUse(t *testing.T, body []byte) (name string, input map[string]any) {
	t.Helper()
	var message struct {
		Content []struct {
			Type  string         `json:"type"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		t.Fatalf("Messages response is not JSON: %v\n%s", err, body)
	}
	var count int
	for _, block := range message.Content {
		if block.Type != "tool_use" {
			continue
		}
		count++
		name, input = block.Name, block.Input
	}
	if count != 1 {
		t.Fatalf("Messages response tool_use blocks = %d, want one: %s", count, body)
	}
	return name, input
}

func startMessagesLongToolUpstream(t *testing.T, target messagesLongToolTarget, firstIsStream bool, longName, alias string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	streamBody := messagesLongToolTargetStreamBody(target.upstream, alias)
	nonStreamBody := messagesLongToolTargetNonStreamBody(target.upstream, alias)
	doneBody := messagesLongToolTargetDoneBody(target.upstream)
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != target.path {
			http.Error(w, "unexpected target", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		current := int(turn.Add(1))
		if err := validateMessagesLongToolTargetRequest(target.upstream, current, current == 1 && firstIsStream, raw, longName, alias); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if current == 1 {
			if firstIsStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, streamBody)
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, nonStreamBody)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, doneBody)
	}))
	t.Cleanup(srv.Close)
	return srv, &turn
}

// TestMessagesLongOrdinaryToolNameStreamRoundTrip drives a real Messages
// request with a 73-byte ordinary tool name through production selection, a
// strict fake Chat or Responses upstream, the production Messages stream relay
// and a replayed second turn. The upstream sees and echoes the 64-byte alias
// while the client receives the original name as a Messages tool_use block.
func TestMessagesLongOrdinaryToolNameStreamRoundTrip(t *testing.T) {
	longName, alias := messagesLongToolName()
	tools := messagesLongToolDefinition(longName)
	firstBody := []byte(`{"model":"build","max_tokens":1024,"stream":true,` +
		`"messages":[{"role":"user","content":"Synthetic question."}],"tools":` + tools + `}`)

	for _, target := range messagesLongToolTargets() {
		t.Run(target.name, func(t *testing.T) {
			srv, turn := startMessagesLongToolUpstream(t, target, true, longName, alias)
			route := configured.Route{
				ModelID: "build", API: target.api, BaseURL: srv.URL,
				UpstreamModel: "wire", Limit: configured.Limit{Output: 4096},
			}

			first, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.AnthropicMessages}, firstBody)
			if err != nil {
				t.Fatalf("validate first turn: %v", err)
			}
			selected, err := ValidateSelectedRequestResult(first, route)
			if err != nil {
				t.Fatalf("select first turn: %v", err)
			}
			if selected.ToolNames == nil || selected.ToolNames.Len() != 1 {
				t.Fatalf("selected tool name map = %+v, want one alias", selected.ToolNames)
			}
			if gotNamespace, gotName, ok := selected.ToolNames.Restore(alias); !ok || gotNamespace != "" || gotName != longName {
				t.Fatalf("selected alias restore = %q/%q/%v, want empty/%q", gotNamespace, gotName, ok, longName)
			}
			if _, _, custom := selected.ToolNames.RestoreCustom(alias); custom {
				t.Fatalf("ordinary alias was classified as a custom tool: %+v", selected.ToolNames.Entries())
			}

			response := sendLongNamespaceChatRequest(t, srv.Client(), route, selected.Body, true)
			if response.StatusCode != http.StatusOK {
				failure, _ := io.ReadAll(response.Body)
				response.Body.Close()
				t.Fatalf("fake upstream rejected the first turn: %s", failure)
			}
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, response, RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "relay-a",
				ExpectedStream:   true,
				ClientProtocol:   protocol.AnthropicMessages,
				UpstreamProtocol: target.upstream,
				ToolNames:        selected.ToolNames,
			})
			response.Body.Close()
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("first turn relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
			}
			clientWire := recorder.Body.Bytes()
			if bytes.Contains(clientWire, []byte(alias)) {
				t.Fatalf("restored Messages stream leaked the flat alias: %s", clientWire)
			}
			name, input := messagesStreamToolUse(t, clientWire)
			if name != longName || input != `{"q":1}` {
				t.Fatalf("client tool_use = %q input=%q, want %q and %s", name, input, longName, `{"q":1}`)
			}

			history, err := json.Marshal(map[string]any{
				"model": "build", "max_tokens": 1024, "stream": false,
				"messages": []any{
					map[string]any{"role": "user", "content": "Synthetic question."},
					map[string]any{"role": "assistant", "content": []any{map[string]any{
						"type": "tool_use", "id": "call_long", "name": longName, "input": json.RawMessage(`{"q":1}`),
					}}},
					map[string]any{"role": "user", "content": []any{map[string]any{
						"type": "tool_result", "tool_use_id": "call_long", "content": "Synthetic result.",
					}}},
				},
				"tools": json.RawMessage(tools),
			})
			if err != nil {
				t.Fatal(err)
			}
			second, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.AnthropicMessages}, history)
			if err != nil {
				t.Fatalf("validate replayed turn: %v", err)
			}
			secondSelected, err := ValidateSelectedRequestResult(second, route)
			if err != nil {
				t.Fatalf("select replayed turn: %v", err)
			}
			if gotNamespace, gotName, ok := secondSelected.ToolNames.Restore(alias); !ok || gotNamespace != "" || gotName != longName {
				t.Fatalf("replayed alias restore = %q/%q/%v, want empty/%q", gotNamespace, gotName, ok, longName)
			}
			responseSecond := sendLongNamespaceChatRequest(t, srv.Client(), route, secondSelected.Body, false)
			defer responseSecond.Body.Close()
			if responseSecond.StatusCode != http.StatusOK {
				failure, _ := io.ReadAll(responseSecond.Body)
				t.Fatalf("fake upstream rejected the replayed turn: %s", failure)
			}
			if turn.Load() != 2 {
				t.Fatalf("fake upstream turns = %d, want 2", turn.Load())
			}
		})
	}
}

// TestMessagesLongOrdinaryToolNameNonStreamRoundTrip runs the same Messages
// ordinary long name through the production non-stream relay, which decodes
// and encodes through the linked Rust response event codec.
func TestMessagesLongOrdinaryToolNameNonStreamRoundTrip(t *testing.T) {
	longName, alias := messagesLongToolName()
	tools := messagesLongToolDefinition(longName)
	firstBody := []byte(`{"model":"build","max_tokens":1024,"stream":false,` +
		`"messages":[{"role":"user","content":"Synthetic question."}],"tools":` + tools + `}`)

	for _, target := range messagesLongToolTargets() {
		t.Run(target.name, func(t *testing.T) {
			srv, _ := startMessagesLongToolUpstream(t, target, false, longName, alias)
			route := configured.Route{
				ModelID: "build", API: target.api, BaseURL: srv.URL,
				UpstreamModel: "wire", Limit: configured.Limit{Output: 4096},
			}
			first, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.AnthropicMessages}, firstBody)
			if err != nil {
				t.Fatalf("validate turn: %v", err)
			}
			selected, err := ValidateSelectedRequestResult(first, route)
			if err != nil {
				t.Fatalf("select turn: %v", err)
			}
			if selected.ToolNames == nil || selected.ToolNames.Len() != 1 {
				t.Fatalf("selected tool name map = %+v, want one alias", selected.ToolNames)
			}
			if gotNamespace, gotName, ok := selected.ToolNames.Restore(alias); !ok || gotNamespace != "" || gotName != longName {
				t.Fatalf("selected alias restore = %q/%q/%v, want empty/%q", gotNamespace, gotName, ok, longName)
			}

			response := sendLongNamespaceChatRequest(t, srv.Client(), route, selected.Body, false)
			if response.StatusCode != http.StatusOK {
				failure, _ := io.ReadAll(response.Body)
				response.Body.Close()
				t.Fatalf("fake upstream rejected the turn: %s", failure)
			}
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, response, RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "relay-a",
				ExpectedStream:   false,
				ClientProtocol:   protocol.AnthropicMessages,
				UpstreamProtocol: target.upstream,
				ToolNames:        selected.ToolNames,
			})
			response.Body.Close()
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("non-stream relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
			}
			body := recorder.Body.Bytes()
			if bytes.Contains(body, []byte(alias)) {
				t.Fatalf("restored Messages body leaked the flat alias: %s", body)
			}
			name, input := messagesNonStreamToolUse(t, body)
			if name != longName || input["q"] != float64(1) {
				t.Fatalf("client tool_use = %q input=%v, want %q and q=1", name, input, longName)
			}
		})
	}
}

// TestMessagesLongOrdinaryToolNameIsolatedStreamRestoration validates the
// production Messages stream restore path without request conversion. The
// selected map is supplied directly to the relay, so this stays runnable while
// linked Rust request and response components are still being rebuilt.
func TestMessagesLongOrdinaryToolNameIsolatedStreamRestoration(t *testing.T) {
	longName, alias := messagesLongToolName()
	names := protocol.NewToolNameMap([]protocol.ToolName{{
		Alias: alias, Namespace: "", Name: longName,
	}})
	for _, target := range messagesLongToolTargets() {
		t.Run(target.name, func(t *testing.T) {
			body := []byte(messagesLongToolTargetStreamBody(target.upstream, alias))
			recorder := httptest.NewRecorder()
			result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, target.upstream, body, false), RelayOptions{
				RequestID:        testRequestID,
				ProviderID:       "relay-a",
				ExpectedStream:   true,
				ClientProtocol:   protocol.AnthropicMessages,
				UpstreamProtocol: target.upstream,
				ToolNames:        names,
			})
			if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
				t.Fatalf("isolated relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
			}
			wire := recorder.Body.Bytes()
			if bytes.Contains(wire, []byte(alias)) {
				t.Fatalf("isolated Messages stream leaked the flat alias: %s", wire)
			}
			name, input := messagesStreamToolUse(t, wire)
			if name != longName || input != `{"q":1}` {
				t.Fatalf("isolated client tool_use = %q input=%q, want %q and %s", name, input, longName, `{"q":1}`)
			}
		})
	}
}

type toolNameRestoreCapture struct {
	events []protocol.Event
}

func (c *toolNameRestoreCapture) Encode(event protocol.Event) ([]byte, error) {
	c.events = append(c.events, event)
	return nil, nil
}

func (c *toolNameRestoreCapture) End() ([]byte, error)           { return nil, nil }
func (c *toolNameRestoreCapture) Fail(protocol.ErrorInfo) []byte { return nil }

// TestToolNameRestoreEncoderClientClassification pins the exact restore
// boundary: Messages restores only an ordinary empty-namespace name at
// EventToolStart, Responses keeps its namespace and custom classification, and
// other events pass through unchanged.
func TestToolNameRestoreEncoderClientClassification(t *testing.T) {
	longName, alias := messagesLongToolName()
	names := protocol.NewToolNameMap([]protocol.ToolName{
		{Alias: alias, Namespace: "", Name: longName},
		{Alias: "synthetic_namespace__lookup", Namespace: "synthetic_namespace", Name: "lookup"},
		{Alias: "synthetic_custom", Namespace: "", Name: "synthetic_custom", Custom: true},
		{Alias: "synthetic_namespace__synthetic_child", Namespace: "synthetic_namespace", Name: "synthetic_child", Custom: true},
	})
	events := []protocol.Event{
		{Kind: protocol.EventToolStart, Index: 0, ID: "call_1", Name: alias},
		{Kind: protocol.EventToolStart, Index: 1, ID: "call_2", Name: "synthetic_namespace__lookup"},
		{Kind: protocol.EventToolStart, Index: 2, ID: "call_3", Name: "synthetic_custom"},
		{Kind: protocol.EventToolStart, Index: 3, ID: "call_4", Name: "synthetic_namespace__synthetic_child"},
		{Kind: protocol.EventToolStart, Index: 4, ID: "call_5", Name: longName},
		{Kind: protocol.EventToolArgs, Index: 0, Text: alias},
		{Kind: protocol.EventToolArgs, Index: 1, Text: "synthetic_namespace__lookup"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "synthetic_custom"},
	}
	expectations := map[protocol.ID][]protocol.Event{
		protocol.AnthropicMessages: {
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_1", Name: longName},
			{Kind: protocol.EventToolStart, Index: 1, ID: "call_2", Name: "synthetic_namespace__lookup"},
			{Kind: protocol.EventToolStart, Index: 2, ID: "call_3", Name: "synthetic_custom"},
			{Kind: protocol.EventToolStart, Index: 3, ID: "call_4", Name: "synthetic_namespace__synthetic_child"},
			{Kind: protocol.EventToolStart, Index: 4, ID: "call_5", Name: longName},
			{Kind: protocol.EventToolArgs, Index: 0, Text: alias},
			{Kind: protocol.EventToolArgs, Index: 1, Text: "synthetic_namespace__lookup"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "synthetic_custom"},
		},
		protocol.OpenAIResponses: {
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_1", Name: longName},
			{Kind: protocol.EventToolStart, Index: 1, ID: "call_2", Name: "lookup", Namespace: "synthetic_namespace"},
			{Kind: protocol.EventToolStart, Index: 2, ID: "call_3", Name: "synthetic_custom", Custom: true},
			{Kind: protocol.EventToolStart, Index: 3, ID: "call_4", Name: "synthetic_child", Namespace: "synthetic_namespace", Custom: true},
			{Kind: protocol.EventToolStart, Index: 4, ID: "call_5", Name: longName},
			{Kind: protocol.EventToolArgs, Index: 0, Text: alias},
			{Kind: protocol.EventToolArgs, Index: 1, Text: "synthetic_namespace__lookup"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "synthetic_custom"},
		},
	}
	for _, client := range []protocol.ID{protocol.AnthropicMessages, protocol.OpenAIResponses} {
		t.Run(string(client), func(t *testing.T) {
			capture := &toolNameRestoreCapture{}
			encoder := toolNameRestoreEncoder{inner: capture, names: names, client: client}
			for _, event := range events {
				if _, err := encoder.Encode(event); err != nil {
					t.Fatalf("encode event %d: %v", event.Kind, err)
				}
			}
			want := expectations[client]
			if len(capture.events) != len(want) {
				t.Fatalf("captured events = %d, want %d", len(capture.events), len(want))
			}
			for i := range want {
				if !reflect.DeepEqual(capture.events[i], want[i]) {
					t.Fatalf("event %d = %+v, want %+v", i, capture.events[i], want[i])
				}
			}
		})
	}
}

func TestToolNameRestoreEncoderWrapsOnlyResponsesAndMessages(t *testing.T) {
	longName, alias := messagesLongToolName()
	names := protocol.NewToolNameMap([]protocol.ToolName{{Alias: alias, Namespace: "", Name: longName}})
	for _, tc := range []struct {
		client protocol.ID
		wraps  bool
	}{
		{protocol.OpenAIResponses, true},
		{protocol.AnthropicMessages, true},
		{protocol.OpenAIChat, false},
		{protocol.Gemini, false},
	} {
		t.Run(string(tc.client), func(t *testing.T) {
			codec := goNativeStreamCodec{upstream: protocol.OpenAIChat, client: tc.client, toolNames: names}
			encoder, err := codec.NewEncoder()
			if err != nil {
				t.Fatalf("new encoder: %v", err)
			}
			_, wrapped := encoder.(toolNameRestoreEncoder)
			if wrapped != tc.wraps {
				t.Fatalf("%s encoder wrapped=%v, want %v", tc.client, wrapped, tc.wraps)
			}
		})
	}
}
