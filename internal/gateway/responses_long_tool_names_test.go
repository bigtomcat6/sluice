package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

type longNamespaceToolItem struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Arguments string `json:"arguments"`
}

// TestResponsesLongNamespaceToolRoundTrip drives a synthetic Responses
// namespace whose flat alias exceeds 64 bytes through production selection, a
// strict Chat fake upstream, the Responses stream relay and a replayed second
// turn. The client must see the original namespace/name and the same alias must
// be reused on the replayed call.
func TestResponsesLongNamespaceToolRoundTrip(t *testing.T) {
	namespace := strings.Repeat("a", 60)
	name := "bcdef"
	alias := strings.Repeat("a", 46) + "__86f606e732a4c3d5"
	if len(alias) != 64 {
		t.Fatalf("synthetic fixture alias length = %d", len(alias))
	}
	tools := `[{"type":"namespace","name":"` + namespace + `","tools":[` +
		`{"type":"function","name":"` + name + `","parameters":{"type":"object"}}]}]`
	firstBody := []byte(`{"model":"build","stream":true,"input":"Synthetic question.","tools":` + tools + `}`)

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			http.Error(w, "unexpected target", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		current := int(turn.Add(1))
		if err := validateLongNamespaceChatTurn(current, raw, namespace, alias); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if current == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, longNamespaceChatToolStream(alias))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-long-tool-2","object":"chat.completion","created":1,"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	route := configured.Route{
		ModelID: "build", API: "openai-compatible", BaseURL: srv.URL,
		UpstreamModel: "wire", Limit: configured.Limit{Output: 4096},
	}
	first, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, firstBody)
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
	if gotNamespace, gotName, ok := selected.ToolNames.Restore(alias); !ok || gotNamespace != namespace || gotName != name {
		t.Fatalf("selected alias restore = %q/%q/%v, want %q/%q", gotNamespace, gotName, ok, namespace, name)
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
		ProviderID:       "synthetic-chat",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIChat,
		ToolNames:        selected.ToolNames,
	})
	response.Body.Close()
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("first turn relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
	}
	clientWire := recorder.Body.Bytes()
	if bytes.Contains(clientWire, []byte(alias)) {
		t.Fatalf("restored Responses stream leaked the flat alias: %s", clientWire)
	}

	added := longNamespaceStreamAddedItem(t, clientWire)
	if added.Type != "function_call" || added.CallID != "call_long" ||
		added.Namespace != namespace || added.Name != name {
		t.Fatalf("client start item = %+v, want namespace/name %q/%q", added, namespace, name)
	}
	output := responsesStreamOutput(t, clientWire)
	if len(output) != 1 {
		t.Fatalf("completed output items = %d, want one", len(output))
	}
	var completed longNamespaceToolItem
	if err := json.Unmarshal(output[0], &completed); err != nil {
		t.Fatalf("decode completed item: %v", err)
	}
	if completed.Type != "function_call" || completed.CallID != "call_long" ||
		completed.Namespace != namespace || completed.Name != name || completed.Arguments != `{"q":1}` {
		t.Fatalf("completed item = %+v, want namespace/name %q/%q", completed, namespace, name)
	}

	history, err := json.Marshal(map[string]any{
		"model":  "build",
		"stream": false,
		"input": []json.RawMessage{
			json.RawMessage(`{"type":"message","role":"user","content":"Synthetic question."}`),
			output[0],
			json.RawMessage(`{"type":"function_call_output","call_id":"call_long","output":"Synthetic result."}`),
		},
		"tools": json.RawMessage(tools),
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, history)
	if err != nil {
		t.Fatalf("validate replayed turn: %v", err)
	}
	secondSelected, err := ValidateSelectedRequestResult(second, route)
	if err != nil {
		t.Fatalf("select replayed turn: %v", err)
	}
	if gotNamespace, gotName, ok := secondSelected.ToolNames.Restore(alias); !ok || gotNamespace != namespace || gotName != name {
		t.Fatalf("replayed alias restore = %q/%q/%v, want %q/%q", gotNamespace, gotName, ok, namespace, name)
	}
	responseSecond := sendLongNamespaceChatRequest(t, srv.Client(), route, secondSelected.Body, false)
	defer responseSecond.Body.Close()
	if responseSecond.StatusCode != http.StatusOK {
		failure, _ := io.ReadAll(responseSecond.Body)
		t.Fatalf("fake upstream rejected the replayed turn: %s", failure)
	}
}

func sendLongNamespaceChatRequest(t *testing.T, client *http.Client, route configured.Route, body json.RawMessage, stream bool) *http.Response {
	t.Helper()
	prepared, err := upstream.PrepareNativeRequest(route, body, stream, "SYNTHETIC_CREDENTIAL", "SYNTHETIC_SESSION_HMAC")
	if err != nil {
		t.Fatalf("prepare synthetic target request: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, prepared.URL, bytes.NewReader(prepared.Body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header = prepared.Header
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("send synthetic target request: %v", err)
	}
	return response
}

func longNamespaceChatToolStream(alias string) string {
	return `data: {"id":"chatcmpl-long-tool-1","object":"chat.completion.chunk","created":1,"model":"wire","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_long","type":"function","function":{"name":"` + alias + `","arguments":"{\"q\":1}"}}]},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"chatcmpl-long-tool-1","object":"chat.completion.chunk","created":1,"model":"wire","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

func validateLongNamespaceChatTurn(turn int, raw []byte, namespace, alias string) error {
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
	if request.Model != "wire" || len(request.Tools) != 1 ||
		request.Tools[0].Type != "function" || request.Tools[0].Function.Name != alias {
		return fmt.Errorf("turn %d tools did not use the flat alias: %s", turn, raw)
	}
	if bytes.Contains(raw, []byte(namespace)) {
		return fmt.Errorf("turn %d Chat body leaked the namespace: %s", turn, raw)
	}
	if turn == 1 {
		if !request.Stream || len(request.Messages) != 1 || request.Messages[0].Role != "user" {
			return fmt.Errorf("first turn shape = %s", raw)
		}
		return nil
	}
	if turn != 2 || request.Stream {
		return fmt.Errorf("unexpected turn %d stream=%t: %s", turn, request.Stream, raw)
	}
	var sawCall, sawResult bool
	for _, message := range request.Messages {
		if message.Role == "assistant" && len(message.ToolCalls) > 0 {
			if sawResult || len(message.ToolCalls) != 1 || message.ToolCalls[0].ID != "call_long" ||
				message.ToolCalls[0].Function.Name != alias || message.ToolCalls[0].Function.Arguments != `{"q":1}` {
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
}

func longNamespaceStreamAddedItem(t *testing.T, wire []byte) longNamespaceToolItem {
	t.Helper()
	added := 0
	var item longNamespaceToolItem
	for _, line := range strings.Split(string(wire), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type string                `json:"type"`
			Item longNamespaceToolItem `json:"item"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("client stream data is not JSON: %v\n%s", err, data)
		}
		if event.Type == "response.output_item.added" {
			added++
			item = event.Item
		}
	}
	if added != 1 {
		t.Fatalf("client stream start items = %d, want one: %s", added, wire)
	}
	return item
}
