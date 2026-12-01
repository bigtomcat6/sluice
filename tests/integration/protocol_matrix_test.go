package integration

// Protocol matrix coverage for the five conversation protocols. Fixtures and
// assertions here are handwritten and independent of the production codecs:
// the same test never encodes an expectation with the implementation it is
// checking. Requests enter the real Core data listener and every expectation is
// read from the owned fake upstream's actual wire bytes or the client's native
// envelope.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

const (
	protocolTextSystem = "system alpha"
	protocolTextUser   = "user beta Ω"
	protocolToolPrompt = "use the tools"
	protocolToolFinal  = protocolTextFinal
	protocolTextFinal  = "matrix text Ω"
)

type wireCall struct {
	ID   string
	Name string
	Args string
}

type wireResult struct {
	ID   string
	Name string
	Text string
}

type wireRequestView struct {
	Model   string
	Stream  bool
	System  string
	Text    string
	Tools   []string
	Calls   []wireCall
	Results []wireResult
}

type wireResponseView struct {
	Model    string
	Text     string
	Calls    []wireCall
	UsageIn  *int64
	UsageOut *int64
	Finish   string
	Terminal bool
}

// TestProtocolCoreMatrix covers all 25 conversation inbound/outbound pairs
// with the four required scenarios. No pair is skipped. System One is a
// decision protocol with no conversion codec, so it is excluded here and has
// its own native-only Core scenarios.
func TestProtocolCoreMatrix(t *testing.T) {
	for _, inDesc := range protocolConversationDescriptors() {
		for _, outDesc := range protocolConversationDescriptors() {
			in, out := inDesc.ID, outDesc.ID
			t.Run(string(in)+"/"+string(out), func(t *testing.T) {
				f := newProtocolCore(t, in, out)
				for _, scenario := range []string{"text_json", "tools_json", "text_stream", "tools_stream"} {
					t.Run(scenario, func(t *testing.T) {
						before := len(f.Upstream.Sends())
						switch scenario {
						case "text_json":
							testProtocolTextJSON(t, f, in, out, before)
						case "tools_json":
							testProtocolToolsJSON(t, f, in, out, before)
						case "text_stream":
							testProtocolTextStream(t, f, in, out, before)
						case "tools_stream":
							testProtocolToolsStream(t, f, in, out, before)
						}
					})
				}
			})
		}
	}
}

// protocolAssertCellHistory proves the five successful requests in one matrix
// cell each produced one completed attempt row naming the actual target.
func protocolAssertHistory(t *testing.T, f *protocolCoreFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	var page control.HistoryPage
	for time.Now().Before(deadline) {
		status, raw := f.Control(t, "POST", control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":10}`))
		if status != http.StatusOK {
			t.Fatalf("history query status=%d body=%s", status, raw)
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("history page: %v %s", err, raw)
		}
		ready := len(page.Items) >= want
		for i := 0; ready && i < want; i++ {
			ready = page.Items[i].Status == "completed" && page.Items[i].CommitState == "yes" &&
				page.Items[i].FinishedAt != nil && page.Items[i].EffectiveProvider != nil
		}
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(page.Items) < want {
		t.Fatalf("history retained %d matrix requests, want at least %d", len(page.Items), want)
	}
	for _, item := range page.Items[:want] {
		if item.Status != "completed" || item.AttemptCount != 1 || item.Provider != "target" ||
			item.EffectiveProvider == nil || *item.EffectiveProvider != "target" || item.CommitState != "yes" {
			t.Fatalf("matrix request projection=%+v", item)
		}
		status, raw := f.Control(t, "GET", "/api/v3/history/requests/"+item.RequestID, nil)
		if status != http.StatusOK {
			t.Fatalf("history detail status=%d body=%s", status, raw)
		}
		var detail control.HistoryDetail
		if err := json.Unmarshal(raw, &detail); err != nil {
			t.Fatalf("history detail: %v %s", err, raw)
		}
		if len(detail.Attempts) != 1 {
			t.Fatalf("attempt rows=%+v", detail.Attempts)
		}
		attempt := detail.Attempts[0]
		if attempt.Number != 1 || attempt.Provider != "target" || attempt.UpstreamModel != protocolWireModel ||
			attempt.Status != "completed" || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
			attempt.CommitState != "yes" || attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
			t.Fatalf("matrix attempt row=%+v", attempt)
		}
	}
}

func testProtocolTextJSON(t *testing.T, f *protocolCoreFixture, in, out protocol.ID, before int) {
	setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
	status, header, raw := f.SendClient(t, in, false, protocolSessionID, protocolTextRequest(in, false))
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)
	view := protocolResponseView(t, in, raw)
	requireText(t, view.Text, protocolTextFinal)
	if view.Model != protocolWireModel {
		t.Fatalf("client model=%q want %q", view.Model, protocolWireModel)
	}
	requireUsage(t, view, 11, 7)
	sends := f.Upstream.Sends()
	if len(sends) != before+1 {
		t.Fatalf("sends=%d want=%d", len(sends), before+1)
	}
	send := sends[before]
	requireTargetURL(t, out, send.URL, false)
	requireTargetAuth(t, out, send.Header)
	req := protocolRequestView(t, out, send.Body)
	requireTargetModel(t, out, send.URL, req.Model)
	if req.Stream {
		t.Fatal("nonstream request reached upstream as stream")
	}
	if !strings.Contains(req.System, protocolTextSystem) || !strings.Contains(req.Text, protocolTextUser) {
		t.Fatalf("source text not converted to target: %+v body=%s", req, send.Body)
	}
	if len(req.Tools) != 0 || len(req.Calls) != 0 || len(req.Results) != 0 {
		t.Fatalf("text request carried tool content: %+v", req)
	}
	protocolAssertHistory(t, f, 1)
}

func testProtocolToolsJSON(t *testing.T, f *protocolCoreFixture, in, out protocol.ID, before int) {
	setJSONReply(t, f, protocolUpstreamResponse(out, true, false))
	status, _, raw := f.SendClient(t, in, false, protocolSessionID, protocolToolsRequest(in, false))
	requireClientSuccess(t, status, raw)
	first := protocolResponseView(t, in, raw)
	requireToolCalls(t, first.Calls)
	requireUsage(t, first, 11, 7)

	calls := first.Calls
	results := protocolToolResults()
	setJSONReply(t, f, protocolUpstreamResponseText(out, false, false, protocolToolFinal))
	status, _, raw = f.SendClient(t, in, false, protocolSessionID, protocolFollowupRequest(in, false, calls, results, in == protocol.Gemini))
	requireClientSuccess(t, status, raw)
	final := protocolResponseView(t, in, raw)
	requireText(t, final.Text, protocolToolFinal)

	sends := f.Upstream.Sends()
	if len(sends) != before+2 {
		t.Fatalf("sends=%d want=%d", len(sends), before+2)
	}
	req := protocolRequestView(t, out, sends[before+1].Body)
	requireTargetModel(t, out, sends[before+1].URL, req.Model)
	if req.Stream {
		t.Fatal("follow-up nonstream request reached upstream as stream")
	}
	if !sameStrings(req.Tools, []string{"read_file", "list_dir"}) {
		t.Fatalf("tool declarations=%v body=%s", req.Tools, sends[before+1].Body)
	}
	requireExactTools(t, req.Calls, calls)
	requireToolResults(t, req.Calls, req.Results, results, in == protocol.Gemini)
	protocolAssertHistory(t, f, 2)
}

func testProtocolTextStream(t *testing.T, f *protocolCoreFixture, in, out protocol.ID, before int) {
	setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
	status, header, raw := f.SendClient(t, in, true, protocolSessionID, protocolTextRequest(in, true))
	requireClientSuccess(t, status, raw)
	requireStreamMedia(t, in, header)
	view := protocolStreamView(t, in, raw)
	requireText(t, view.Text, protocolTextFinal)
	if view.Model != protocolWireModel {
		t.Fatalf("stream model=%q want %q", view.Model, protocolWireModel)
	}
	requireUsage(t, wireResponseView{UsageIn: view.UsageIn, UsageOut: view.UsageOut}, 11, 7)
	if !view.Terminal {
		t.Fatalf("client stream has no native terminal: %s", raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != before+1 {
		t.Fatalf("sends=%d want=%d", len(sends), before+1)
	}
	send := sends[before]
	requireTargetURL(t, out, send.URL, true)
	requireTargetAuth(t, out, send.Header)
	requireTargetStream(t, out, send.Body, true)
	req := protocolRequestView(t, out, send.Body)
	requireTargetModel(t, out, send.URL, req.Model)
	protocolAssertHistory(t, f, 1)
}

func testProtocolToolsStream(t *testing.T, f *protocolCoreFixture, in, out protocol.ID, before int) {
	setStreamReply(t, f, protocolUpstreamResponse(out, true, true), out)
	status, _, raw := f.SendClient(t, in, true, protocolSessionID, protocolToolsRequest(in, true))
	requireClientSuccess(t, status, raw)
	first := protocolStreamView(t, in, raw)
	requireToolCalls(t, first.Calls)
	requireUsage(t, wireResponseView{UsageIn: first.UsageIn, UsageOut: first.UsageOut}, 11, 7)
	if !first.Terminal {
		t.Fatalf("tool stream has no native terminal: %s", raw)
	}

	calls := first.Calls
	results := protocolToolResults()
	setStreamReply(t, f, protocolUpstreamResponseText(out, false, true, protocolToolFinal), out)
	status, _, raw = f.SendClient(t, in, true, protocolSessionID, protocolFollowupRequest(in, true, calls, results, in == protocol.Gemini))
	requireClientSuccess(t, status, raw)
	final := protocolStreamView(t, in, raw)
	requireText(t, final.Text, protocolToolFinal)
	if !final.Terminal {
		t.Fatalf("follow-up stream has no native terminal: %s", raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != before+2 {
		t.Fatalf("sends=%d want=%d", len(sends), before+2)
	}
	requireTargetStream(t, out, sends[before+1].Body, true)
	req := protocolRequestView(t, out, sends[before+1].Body)
	requireTargetModel(t, out, sends[before+1].URL, req.Model)
	if !sameStrings(req.Tools, []string{"read_file", "list_dir"}) {
		t.Fatalf("tool declarations=%v body=%s", req.Tools, sends[before+1].Body)
	}
	requireExactTools(t, req.Calls, calls)
	requireToolResults(t, req.Calls, req.Results, results, in == protocol.Gemini)
	protocolAssertHistory(t, f, 2)
}

func protocolToolResults() []wireResult {
	return []wireResult{
		{Name: "read_file", Text: "alpha file contents"},
		{Name: "list_dir", Text: "beta directory listing"},
	}
}

func requireClientSuccess(t *testing.T, status int, raw []byte) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("client status=%d body=%s", status, raw)
	}
	if len(raw) == 0 {
		t.Fatal("empty client body")
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		// A streamed body is checked by its native parser.
		return
	}
	if errValue, exists := envelope["error"]; exists && string(errValue) != "null" {
		t.Fatalf("client received an error instead of a success payload: %s", raw)
	}
}

func requireJSONMedia(t *testing.T, header http.Header) {
	t.Helper()
	if got := header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type=%q want application/json", got)
	}
}

func requireStreamMedia(t *testing.T, in protocol.ID, header http.Header) {
	t.Helper()
	d, _ := protocol.Lookup(in)
	if got := header.Get("Content-Type"); got != d.StreamContentType {
		t.Fatalf("Content-Type=%q want %q", got, d.StreamContentType)
	}
}

func requireText(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("text=%q want %q", got, want)
	}
}

func requireUsage(t *testing.T, view wireResponseView, in, out int64) {
	t.Helper()
	if view.UsageIn == nil || *view.UsageIn != in || view.UsageOut == nil || *view.UsageOut != out {
		t.Fatalf("usage in=%s out=%s want %d/%d", intPtrText(view.UsageIn), intPtrText(view.UsageOut), in, out)
	}
}

func intPtrText(v *int64) string {
	if v == nil {
		return "null"
	}
	return strconv.FormatInt(*v, 10)
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func requireToolCalls(t *testing.T, calls []wireCall) {
	t.Helper()
	if len(calls) != 2 {
		t.Fatalf("tool calls=%+v want two", calls)
	}
	if calls[0].Name != "read_file" || calls[1].Name != "list_dir" {
		t.Fatalf("tool names=%+v", calls)
	}
	if !sameArgs(calls[0].Args, `{"path":"alpha.txt"}`) || !sameArgs(calls[1].Args, `{"path":"/"}`) {
		t.Fatalf("tool args=%+v", calls)
	}
	if calls[0].ID == "" || calls[1].ID == "" || calls[0].ID == calls[1].ID {
		t.Fatalf("tool ids=%+v", calls)
	}
}

func sameArgs(got, want string) bool {
	var a, b any
	if json.Unmarshal([]byte(got), &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return got == want
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}

func requireExactTools(t *testing.T, got, want []wireCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("converted calls=%+v want=%+v", got, want)
	}
	for i := range want {
		if got[i].Name != want[i].Name || !sameArgs(got[i].Args, want[i].Args) {
			t.Fatalf("converted call[%d]=%+v want=%+v", i, got[i], want[i])
		}
	}
}

func requireToolResults(t *testing.T, calls []wireCall, got []wireResult, want []wireResult, allowGeneratedIDs bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("converted results=%+v want=%+v", got, want)
	}
	for i := range want {
		if got[i].Text != want[i].Text {
			t.Fatalf("converted result[%d]=%+v want=%+v", i, got[i], want[i])
		}
		if got[i].Name != "" && got[i].Name != want[i].Name {
			t.Fatalf("converted result name[%d]=%q want=%q", i, got[i].Name, want[i].Name)
		}
		if got[i].ID != "" && got[i].ID != calls[i].ID {
			t.Fatalf("converted result id[%d]=%q call id=%q", i, got[i].ID, calls[i].ID)
		}
		if !allowGeneratedIDs && got[i].ID == "" {
			t.Fatalf("converted result[%d] lost its call id", i)
		}
	}
}

// ---------------------------------------------------------------------------
// Client request fixtures (test-owned JSON, no production encoder)
// ---------------------------------------------------------------------------

func protocolTextRequest(in protocol.ID, stream bool) []byte {
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128,
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": protocolTextUser},
			}})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_output_tokens": 128,
			"instructions": protocolTextSystem,
			"input": []any{map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": protocolTextUser}}}}})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128,
			"system":   protocolTextSystem,
			"messages": []any{map[string]any{"role": "user", "content": protocolTextUser}}})
	case protocol.Gemini:
		return wireJSON(map[string]any{
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": protocolTextUser}}}},
			"generationConfig":  map[string]any{"maxOutputTokens": 128}})
	case protocol.Ollama:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream,
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": protocolTextUser},
			},
			"options": map[string]any{"num_predict": 128}})
	}
	return nil
}

func protocolToolDefinitions(in protocol.ID) []any {
	read := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
	list := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
	switch in {
	case protocol.OpenAIChat, protocol.Ollama:
		return []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "description": "Read a file", "parameters": read}},
			map[string]any{"type": "function", "function": map[string]any{"name": "list_dir", "description": "List a directory", "parameters": list}},
		}
	case protocol.OpenAIResponses:
		return []any{
			map[string]any{"type": "function", "name": "read_file", "description": "Read a file", "parameters": read},
			map[string]any{"type": "function", "name": "list_dir", "description": "List a directory", "parameters": list},
		}
	case protocol.AnthropicMessages:
		return []any{
			map[string]any{"name": "read_file", "description": "Read a file", "input_schema": read},
			map[string]any{"name": "list_dir", "description": "List a directory", "input_schema": list},
		}
	case protocol.Gemini:
		return []any{map[string]any{"functionDeclarations": []any{
			map[string]any{"name": "read_file", "description": "Read a file", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"path": map[string]any{"type": "STRING"}}}},
			map[string]any{"name": "list_dir", "description": "List a directory", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"path": map[string]any{"type": "STRING"}}}},
		}}}
	}
	return nil
}

func protocolToolsRequest(in protocol.ID, stream bool) []byte {
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128, "tools": protocolToolDefinitions(in),
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": protocolToolPrompt},
			}})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_output_tokens": 128, "tools": protocolToolDefinitions(in),
			"instructions": protocolTextSystem,
			"input": []any{map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": protocolToolPrompt}}}}})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128, "tools": protocolToolDefinitions(in),
			"system":   protocolTextSystem,
			"messages": []any{map[string]any{"role": "user", "content": protocolToolPrompt}}})
	case protocol.Gemini:
		return wireJSON(map[string]any{"tools": protocolToolDefinitions(in),
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": protocolToolPrompt}}}},
			"generationConfig":  map[string]any{"maxOutputTokens": 128}})
	case protocol.Ollama:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "tools": protocolToolDefinitions(in),
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": protocolToolPrompt},
			},
			"options": map[string]any{"num_predict": 128}})
	}
	return nil
}

func protocolFollowupRequest(in protocol.ID, stream bool, calls []wireCall, results []wireResult, omitIDs bool) []byte {
	if len(calls) != 2 || len(results) != 2 {
		panic("followup requires two calls and results")
	}
	switch in {
	case protocol.OpenAIChat:
		messages := []any{
			map[string]any{"role": "system", "content": protocolTextSystem},
			map[string]any{"role": "user", "content": protocolToolPrompt},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": calls[0].ID, "type": "function", "function": map[string]any{"name": calls[0].Name, "arguments": calls[0].Args}},
				map[string]any{"id": calls[1].ID, "type": "function", "function": map[string]any{"name": calls[1].Name, "arguments": calls[1].Args}},
			}},
			map[string]any{"role": "tool", "tool_call_id": calls[0].ID, "content": results[0].Text},
			map[string]any{"role": "tool", "tool_call_id": calls[1].ID, "content": results[1].Text},
			map[string]any{"role": "user", "content": "finish"},
		}
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128, "tools": protocolToolDefinitions(in), "messages": messages})
	case protocol.OpenAIResponses:
		items := []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": protocolToolPrompt}}},
			map[string]any{"type": "function_call", "call_id": calls[0].ID, "name": calls[0].Name, "arguments": calls[0].Args},
			map[string]any{"type": "function_call", "call_id": calls[1].ID, "name": calls[1].Name, "arguments": calls[1].Args},
			map[string]any{"type": "function_call_output", "call_id": calls[0].ID, "output": results[0].Text},
			map[string]any{"type": "function_call_output", "call_id": calls[1].ID, "output": results[1].Text},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "finish"}}},
		}
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_output_tokens": 128, "tools": protocolToolDefinitions(in), "instructions": protocolTextSystem, "input": items})
	case protocol.AnthropicMessages:
		content := []any{
			map[string]any{"type": "tool_use", "id": calls[0].ID, "name": calls[0].Name, "input": json.RawMessage(calls[0].Args)},
			map[string]any{"type": "tool_use", "id": calls[1].ID, "name": calls[1].Name, "input": json.RawMessage(calls[1].Args)},
		}
		resultsContent := []any{
			map[string]any{"type": "tool_result", "tool_use_id": calls[0].ID, "content": results[0].Text},
			map[string]any{"type": "tool_result", "tool_use_id": calls[1].ID, "content": results[1].Text},
			map[string]any{"type": "text", "text": "finish"},
		}
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "max_tokens": 128, "tools": protocolToolDefinitions(in), "system": protocolTextSystem,
			"messages": []any{
				map[string]any{"role": "user", "content": protocolToolPrompt},
				map[string]any{"role": "assistant", "content": content},
				map[string]any{"role": "user", "content": resultsContent},
			}})
	case protocol.Gemini:
		id0, id1 := calls[0].ID, calls[1].ID
		call0 := map[string]any{"name": calls[0].Name, "args": json.RawMessage(calls[0].Args)}
		call1 := map[string]any{"name": calls[1].Name, "args": json.RawMessage(calls[1].Args)}
		res0 := map[string]any{"name": calls[0].Name, "response": map[string]any{"output": results[0].Text}}
		res1 := map[string]any{"name": calls[1].Name, "response": map[string]any{"output": results[1].Text}}
		if !omitIDs {
			call0["id"] = id0
			call1["id"] = id1
			res0["id"] = id0
			res1["id"] = id1
		}
		return wireJSON(map[string]any{"tools": protocolToolDefinitions(in),
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": protocolToolPrompt}}},
				map[string]any{"role": "model", "parts": []any{
					map[string]any{"functionCall": call0},
					map[string]any{"functionCall": call1},
				}},
				map[string]any{"role": "user", "parts": []any{
					map[string]any{"functionResponse": res0},
					map[string]any{"functionResponse": res1},
					map[string]any{"text": "finish"},
				}},
			},
			"generationConfig": map[string]any{"maxOutputTokens": 128}})
	case protocol.Ollama:
		return wireJSON(map[string]any{"model": protocolRouteID, "stream": stream, "tools": protocolToolDefinitions(in),
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": protocolToolPrompt},
				map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
					map[string]any{"id": calls[0].ID, "function": map[string]any{"name": calls[0].Name, "arguments": json.RawMessage(calls[0].Args)}},
					map[string]any{"id": calls[1].ID, "function": map[string]any{"name": calls[1].Name, "arguments": json.RawMessage(calls[1].Args)}},
				}},
				map[string]any{"role": "tool", "tool_name": calls[0].Name, "tool_call_id": calls[0].ID, "content": results[0].Text},
				map[string]any{"role": "tool", "tool_name": calls[1].Name, "tool_call_id": calls[1].ID, "content": results[1].Text},
				map[string]any{"role": "user", "content": "finish"},
			},
			"options": map[string]any{"num_predict": 128}})
	}
	return nil
}

// ---------------------------------------------------------------------------
// Test-owned upstream fixtures
// ---------------------------------------------------------------------------

func setJSONReply(t *testing.T, f *protocolCoreFixture, body []byte) {
	t.Helper()
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

func setStreamReply(t *testing.T, f *protocolCoreFixture, body []byte, out protocol.ID) {
	t.Helper()
	d, _ := protocol.Lookup(out)
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", d.StreamContentType)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		// Deliberately split frames, JSON tokens, separators and UTF-8 bytes
		// across network writes; the Core must reassemble its source framing.
		for start := 0; start < len(body); start += 7 {
			end := start + 7
			if end > len(body) {
				end = len(body)
			}
			_, _ = w.Write(body[start:end])
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
}

func protocolUpstreamResponse(out protocol.ID, tools, stream bool) []byte {
	return protocolUpstreamResponseText(out, tools, stream, protocolTextFinal)
}

func protocolUpstreamResponseText(out protocol.ID, tools, stream bool, text string) []byte {
	if tools {
		text = ""
	}
	if !stream {
		switch out {
		case protocol.OpenAIChat:
			message := map[string]any{"role": "assistant", "content": nil}
			finish := "stop"
			choices := []any{}
			if tools {
				message["tool_calls"] = []any{
					map[string]any{"id": "call_a", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"alpha.txt"}`}},
					map[string]any{"id": "call_b", "type": "function", "function": map[string]any{"name": "list_dir", "arguments": `{"path":"/"}`}},
				}
				finish = "tool_calls"
			} else {
				message["content"] = text
			}
			choices = append(choices, map[string]any{"index": 0, "message": message, "finish_reason": finish})
			return wireJSON(map[string]any{"id": "chatcmpl-up", "object": "chat.completion", "created": 1, "model": protocolWireModel, "choices": choices,
				"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7}})
		case protocol.OpenAIResponses:
			var output []any
			if tools {
				output = []any{
					map[string]any{"type": "function_call", "id": "fc_a", "call_id": "call_a", "name": "read_file", "arguments": `{"path":"alpha.txt"}`, "status": "completed"},
					map[string]any{"type": "function_call", "id": "fc_b", "call_id": "call_b", "name": "list_dir", "arguments": `{"path":"/"}`, "status": "completed"},
				}
			} else {
				output = []any{map[string]any{"type": "message", "id": "msg_up", "status": "completed", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}}
			}
			return wireJSON(map[string]any{"id": "resp_up", "object": "response", "created_at": 1, "status": "completed", "model": protocolWireModel, "output": output,
				"usage": map[string]any{"input_tokens": 11, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 7}})
		case protocol.AnthropicMessages:
			var content []any
			stop := "end_turn"
			if tools {
				content = []any{
					map[string]any{"type": "tool_use", "id": "call_a", "name": "read_file", "input": map[string]any{"path": "alpha.txt"}},
					map[string]any{"type": "tool_use", "id": "call_b", "name": "list_dir", "input": map[string]any{"path": "/"}},
				}
				stop = "tool_use"
			} else {
				content = []any{map[string]any{"type": "text", "text": text}}
			}
			return wireJSON(map[string]any{"id": "msg_up", "type": "message", "role": "assistant", "model": protocolWireModel, "content": content,
				"stop_reason": stop, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 11, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 7}})
		case protocol.Gemini:
			var parts []any
			if tools {
				parts = []any{
					map[string]any{"functionCall": map[string]any{"id": "call_a", "name": "read_file", "args": map[string]any{"path": "alpha.txt"}}},
					map[string]any{"functionCall": map[string]any{"id": "call_b", "name": "list_dir", "args": map[string]any{"path": "/"}}},
				}
			} else {
				parts = []any{map[string]any{"text": text}}
			}
			return wireJSON(map[string]any{"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": parts}, "finishReason": "STOP", "index": 0}},
				"usageMetadata": map[string]any{"promptTokenCount": 11, "candidatesTokenCount": 7, "thoughtsTokenCount": 0}, "modelVersion": protocolWireModel, "responseId": "gemini_up"})
		case protocol.Ollama:
			message := map[string]any{"role": "assistant", "content": text}
			reason := "stop"
			if tools {
				message["content"] = ""
				message["tool_calls"] = []any{
					map[string]any{"id": "call_a", "function": map[string]any{"name": "read_file", "arguments": map[string]any{"path": "alpha.txt"}}},
					map[string]any{"id": "call_b", "function": map[string]any{"name": "list_dir", "arguments": map[string]any{"path": "/"}}},
				}
			}
			return wireJSON(map[string]any{"model": protocolWireModel, "created_at": "2026-01-01T00:00:00Z", "message": message,
				"done": true, "done_reason": reason, "prompt_eval_count": 11, "eval_count": 7})
		}
	}
	switch out {
	case protocol.OpenAIChat:
		var chunks []string
		chunks = append(chunks, `data: {"id":"chatcmpl-up","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`+"\n\n")
		if tools {
			chunks = append(chunks,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"al"}}]},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"pha.txt\"}"}}]},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\"/\"}"}}]},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			chunks = append(chunks,
				`data: {"choices":[{"index":0,"delta":{"content":"matrix "},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{"content":"text "},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{"content":"Ω"},"finish_reason":null}]}`+"\n\n",
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		}
		chunks = append(chunks,
			`data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}`+"\n\n",
			"data: [DONE]\n\n")
		return []byte(strings.Join(chunks, ""))
	case protocol.OpenAIResponses:
		head := `event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"resp_up","object":"response","model":"wire-large","status":"in_progress","output":[]}}` + "\n\n"
		if tools {
			body := head +
				`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read_file","arguments":"","status":"in_progress"}}` + "\n\n" +
				`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"path\":\""}` + "\n\n" +
				`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"alpha.txt\"}"}` + "\n\n" +
				`event: response.function_call_arguments.done` + "\n" + `data: {"type":"response.function_call_arguments.done","item_id":"fc_a","output_index":0,"arguments":"{\"path\":\"alpha.txt\"}"}` + "\n\n" +
				`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read_file","arguments":"{\"path\":\"alpha.txt\"}","status":"completed"}}` + "\n\n" +
				`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"list_dir","arguments":"","status":"in_progress"}}` + "\n\n" +
				`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_b","output_index":1,"delta":"{\"path\":\"/\"}"}` + "\n\n" +
				`event: response.function_call_arguments.done` + "\n" + `data: {"type":"response.function_call_arguments.done","item_id":"fc_b","output_index":1,"arguments":"{\"path\":\"/\"}"}` + "\n\n" +
				`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"list_dir","arguments":"{\"path\":\"/\"}","status":"completed"}}` + "\n\n" +
				`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_up","object":"response","status":"completed","model":"wire-large","output":[{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read_file","arguments":"{\"path\":\"alpha.txt\"}","status":"completed"},{"type":"function_call","id":"fc_b","call_id":"call_b","name":"list_dir","arguments":"{\"path\":\"/\"}","status":"completed"}],"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}}` + "\n\n"
			return []byte(body)
		}
		body := head +
			`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_up","status":"in_progress","role":"assistant","content":[]}}` + "\n\n" +
			`event: response.content_part.added` + "\n" + `data: {"type":"response.content_part.added","item_id":"msg_up","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}` + "\n\n" +
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","item_id":"msg_up","output_index":0,"content_index":0,"delta":"matrix "}` + "\n\n" +
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","item_id":"msg_up","output_index":0,"content_index":0,"delta":"text "}` + "\n\n" +
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","item_id":"msg_up","output_index":0,"content_index":0,"delta":"Ω"}` + "\n\n" +
			`event: response.output_text.done` + "\n" + `data: {"type":"response.output_text.done","item_id":"msg_up","output_index":0,"content_index":0,"text":"matrix text Ω"}` + "\n\n" +
			`event: response.content_part.done` + "\n" + `data: {"type":"response.content_part.done","item_id":"msg_up","output_index":0,"content_index":0,"part":{"type":"output_text","text":"matrix text Ω","annotations":[]}}` + "\n\n" +
			`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_up","status":"completed","role":"assistant","content":[{"type":"output_text","text":"matrix text Ω","annotations":[]}]}}` + "\n\n" +
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_up","object":"response","status":"completed","model":"wire-large","output":[{"type":"message","id":"msg_up","status":"completed","role":"assistant","content":[{"type":"output_text","text":"matrix text Ω","annotations":[]}]}],"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}}` + "\n\n"
		return []byte(body)
	case protocol.AnthropicMessages:
		head := `event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_up","model":"wire-large","role":"assistant","content":[],"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}}` + "\n\n"
		if tools {
			body := head +
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_a","name":"read_file","input":{}}}` + "\n\n" +
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\""}}` + "\n\n" +
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"alpha.txt\"}"}}` + "\n\n" +
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_b","name":"list_dir","input":{}}}` + "\n\n" +
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"/\"}"}}` + "\n\n" +
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":1}` + "\n\n" +
				`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}` + "\n\n" +
				`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n"
			return []byte(body)
		}
		body := head +
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"matrix "}}` + "\n\n" +
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"text "}}` + "\n\n" +
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Ω"}}` + "\n\n" +
			`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}` + "\n\n" +
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n"
		return []byte(body)
	case protocol.Gemini:
		var parts []string
		if tools {
			parts = append(parts,
				`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"read_file","args":{"path":"alpha.txt"}}}]},"index":0}],"modelVersion":"wire-large"}`+"\n\n",
				`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"list_dir","args":{"path":"/"}}}]},"index":0}],"modelVersion":"wire-large"}`+"\n\n")
		} else {
			parts = append(parts,
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"matrix "}]},"index":0}],"modelVersion":"wire-large"}`+"\n\n",
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"text "}]},"index":0}],"modelVersion":"wire-large"}`+"\n\n",
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Ω"}]},"index":0}],"modelVersion":"wire-large"}`+"\n\n")
		}
		parts = append(parts, `data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":7,"thoughtsTokenCount":0},"modelVersion":"wire-large"}`+"\n\n")
		return []byte(strings.Join(parts, ""))
	case protocol.Ollama:
		lines := []string{}
		if tools {
			lines = append(lines, `{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_a","function":{"name":"read_file","arguments":{"path":"alpha.txt"}}},{"id":"call_b","function":{"name":"list_dir","arguments":{"path":"/"}}}]},"done":false}`)
		} else {
			lines = append(lines,
				`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"matrix "},"done":false}`,
				`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"text "},"done":false}`,
				`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"Ω"},"done":false}`)
		}
		lines = append(lines, `{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":7}`)
		return []byte(strings.Join(lines, "\n") + "\n")
	}
	return nil
}

func wireJSON(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

// ---------------------------------------------------------------------------
// Test-owned target request views
// ---------------------------------------------------------------------------

func protocolRequestView(t *testing.T, id protocol.ID, raw []byte) wireRequestView {
	t.Helper()
	var view wireRequestView
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s target request is not JSON: %v\n%s", id, err, raw)
	}
	switch id {
	case protocol.OpenAIChat:
		view.Model, view.Stream = jsonString(doc["model"]), jsonBool(doc["stream"])
		var messages []struct {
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
		}
		_ = json.Unmarshal(doc["messages"], &messages)
		for _, message := range messages {
			switch message.Role {
			case "system":
				view.System += jsonString(message.Content)
			case "user":
				view.Text += jsonString(message.Content)
			case "tool":
				view.Results = append(view.Results, wireResult{ID: message.ToolCallID, Text: jsonString(message.Content)})
			}
			for _, call := range message.ToolCalls {
				view.Calls = append(view.Calls, wireCall{ID: call.ID, Name: call.Function.Name, Args: call.Function.Arguments})
			}
		}
		view.Tools = chatToolNames(doc["tools"])
	case protocol.OpenAIResponses:
		view.Model, view.Stream = jsonString(doc["model"]), jsonBool(doc["stream"])
		view.System = jsonString(doc["instructions"])
		var items []json.RawMessage
		_ = json.Unmarshal(doc["input"], &items)
		for _, rawItem := range items {
			var item struct {
				Type      string          `json:"type"`
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments string          `json:"arguments"`
				Output    json.RawMessage `json:"output"`
			}
			_ = json.Unmarshal(rawItem, &item)
			switch item.Type {
			case "message":
				if item.Role == "user" {
					view.Text += responsesText(item.Content)
				}
			case "function_call":
				view.Calls = append(view.Calls, wireCall{ID: item.CallID, Name: item.Name, Args: item.Arguments})
			case "function_call_output":
				view.Results = append(view.Results, wireResult{ID: item.CallID, Text: rawText(item.Output)})
			}
		}
		view.Tools = responsesToolNames(doc["tools"])
	case protocol.AnthropicMessages:
		view.Model, view.Stream = jsonString(doc["model"]), jsonBool(doc["stream"])
		view.System = compactJSONString(doc["system"])
		var messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(doc["messages"], &messages)
		for _, message := range messages {
			var blocks []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			}
			if json.Unmarshal(message.Content, &blocks) != nil {
				view.Text += jsonString(message.Content)
				continue
			}
			for _, block := range blocks {
				switch block.Type {
				case "text":
					view.Text += block.Text
				case "tool_use":
					view.Calls = append(view.Calls, wireCall{ID: block.ID, Name: block.Name, Args: compactJSONString(block.Input)})
				case "tool_result":
					view.Results = append(view.Results, wireResult{ID: block.ToolUseID, Text: rawText(block.Content)})
				}
			}
		}
		view.Tools = messagesToolNames(doc["tools"])
	case protocol.Gemini:
		view.System = geminiText(doc["systemInstruction"])
		var contents []struct {
			Role  string          `json:"role"`
			Parts json.RawMessage `json:"parts"`
		}
		_ = json.Unmarshal(doc["contents"], &contents)
		for _, content := range contents {
			var parts []struct {
				Text         string `json:"text"`
				FunctionCall *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
				FunctionResponse *struct {
					ID       string          `json:"id"`
					Name     string          `json:"name"`
					Response json.RawMessage `json:"response"`
				} `json:"functionResponse"`
			}
			_ = json.Unmarshal(content.Parts, &parts)
			for _, part := range parts {
				if part.Text != "" {
					view.Text += part.Text
				}
				if part.FunctionCall != nil {
					view.Calls = append(view.Calls, wireCall{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Args: compactJSONString(part.FunctionCall.Args)})
				}
				if part.FunctionResponse != nil {
					view.Results = append(view.Results, wireResult{ID: part.FunctionResponse.ID, Name: part.FunctionResponse.Name, Text: geminiResponseOutput(part.FunctionResponse.Response)})
				}
			}
		}
		view.Tools = geminiToolNames(doc["tools"])
	case protocol.Ollama:
		view.Model, view.Stream = jsonString(doc["model"]), jsonBool(doc["stream"])
		var messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolName  string          `json:"tool_name"`
			ToolID    string          `json:"tool_call_id"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		_ = json.Unmarshal(doc["messages"], &messages)
		for _, message := range messages {
			switch message.Role {
			case "system":
				view.System += jsonString(message.Content)
			case "user":
				view.Text += jsonString(message.Content)
			case "tool":
				view.Results = append(view.Results, wireResult{ID: message.ToolID, Name: message.ToolName, Text: jsonString(message.Content)})
			}
			for _, call := range message.ToolCalls {
				view.Calls = append(view.Calls, wireCall{ID: call.ID, Name: call.Function.Name, Args: compactJSONString(call.Function.Arguments)})
			}
		}
		view.Tools = chatToolNames(doc["tools"])
	}
	return view
}

func chatToolNames(raw json.RawMessage) []string {
	var tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	_ = json.Unmarshal(raw, &tools)
	out := []string{}
	for _, tool := range tools {
		out = append(out, tool.Function.Name)
	}
	return out
}

func responsesToolNames(raw json.RawMessage) []string {
	var tools []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &tools)
	out := []string{}
	for _, tool := range tools {
		if tool.Type == "function" {
			out = append(out, tool.Name)
		}
	}
	return out
}

func messagesToolNames(raw json.RawMessage) []string {
	var tools []struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &tools)
	out := []string{}
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return out
}

func geminiToolNames(raw json.RawMessage) []string {
	var groups []struct {
		Declarations []struct {
			Name string `json:"name"`
		} `json:"functionDeclarations"`
	}
	_ = json.Unmarshal(raw, &groups)
	out := []string{}
	for _, group := range groups {
		for _, decl := range group.Declarations {
			out = append(out, decl.Name)
		}
	}
	return out
}

func responsesText(raw json.RawMessage) string {
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, part := range parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

func geminiText(raw json.RawMessage) string {
	var instruction struct {
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	}
	_ = json.Unmarshal(raw, &instruction)
	var b strings.Builder
	for _, part := range instruction.Parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

func geminiResponseOutput(raw json.RawMessage) string {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		if output, ok := object["output"]; ok {
			return jsonString(output)
		}
		if len(object) == 1 {
			for _, value := range object {
				if text := jsonString(value); text != "" {
					return text
				}
			}
		}
	}
	return rawText(raw)
}

func rawText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	if text := jsonString(raw); text != "" || trimmed[0] == '"' {
		return text
	}
	return string(trimmed)
}

func compactJSONString(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var out bytes.Buffer
	if json.Compact(&out, raw) == nil {
		return out.String()
	}
	return string(raw)
}

func jsonString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func jsonBool(raw json.RawMessage) bool {
	var value bool
	_ = json.Unmarshal(raw, &value)
	return value
}

// ---------------------------------------------------------------------------
// Test-owned client response views
// ---------------------------------------------------------------------------

func protocolResponseView(t *testing.T, id protocol.ID, raw []byte) wireResponseView {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s client response is not JSON: %v\n%s", id, err, raw)
	}
	var view wireResponseView
	switch id {
	case protocol.OpenAIChat:
		view.Model = jsonString(doc["model"])
		var choices []struct {
			Message struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		}
		_ = json.Unmarshal(doc["choices"], &choices)
		if len(choices) == 1 {
			view.Text = jsonString(choices[0].Message.Content)
			view.Finish = choices[0].Finish
			for _, call := range choices[0].Message.ToolCalls {
				view.Calls = append(view.Calls, wireCall{ID: call.ID, Name: call.Function.Name, Args: call.Function.Arguments})
			}
		}
		view.UsageIn, view.UsageOut = usageChat(doc["usage"])
	case protocol.OpenAIResponses:
		view.Model = jsonString(doc["model"])
		var output []struct {
			Type      string          `json:"type"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Content   json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(doc["output"], &output)
		for _, item := range output {
			switch item.Type {
			case "message":
				view.Text += responsesText(item.Content)
			case "function_call":
				view.Calls = append(view.Calls, wireCall{ID: item.CallID, Name: item.Name, Args: item.Arguments})
			}
		}
		view.UsageIn, view.UsageOut = usageResponses(doc["usage"])
		view.Finish = jsonString(doc["status"])
	case protocol.AnthropicMessages:
		view.Model = jsonString(doc["model"])
		var blocks []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(doc["content"], &blocks)
		for _, block := range blocks {
			switch block.Type {
			case "text":
				view.Text += block.Text
			case "tool_use":
				view.Calls = append(view.Calls, wireCall{ID: block.ID, Name: block.Name, Args: compactJSONString(block.Input)})
			}
		}
		view.UsageIn, view.UsageOut = usageMessages(doc["usage"])
		view.Finish = jsonString(doc["stop_reason"])
	case protocol.Gemini:
		view.Model = jsonString(doc["modelVersion"])
		var candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						ID   string          `json:"id"`
						Name string          `json:"name"`
						Args json.RawMessage `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
			Finish string `json:"finishReason"`
		}
		_ = json.Unmarshal(doc["candidates"], &candidates)
		if len(candidates) == 1 {
			view.Finish = candidates[0].Finish
			for _, part := range candidates[0].Content.Parts {
				view.Text += part.Text
				if part.FunctionCall != nil {
					view.Calls = append(view.Calls, wireCall{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Args: compactJSONString(part.FunctionCall.Args)})
				}
			}
		}
		view.UsageIn, view.UsageOut = usageGemini(doc["usageMetadata"])
	case protocol.Ollama:
		view.Model = jsonString(doc["model"])
		var message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		_ = json.Unmarshal(doc["message"], &message)
		view.Text = message.Content
		for _, call := range message.ToolCalls {
			view.Calls = append(view.Calls, wireCall{ID: call.ID, Name: call.Function.Name, Args: compactJSONString(call.Function.Arguments)})
		}
		view.UsageIn, view.UsageOut = usageOllama(doc)
		view.Finish = jsonString(doc["done_reason"])
	}
	return view
}

func protocolStreamView(t *testing.T, id protocol.ID, raw []byte) wireResponseView {
	t.Helper()
	var view wireResponseView
	switch id {
	case protocol.OpenAIChat:
		text, calls, finish, usageIn, usageOut, terminal, model := parseChatStream(t, raw)
		view = wireResponseView{Model: model, Text: text, Calls: calls, Finish: finish, UsageIn: usageIn, UsageOut: usageOut, Terminal: terminal}
	case protocol.OpenAIResponses:
		text, calls, finish, usageIn, usageOut, terminal, model := parseResponsesStream(t, raw)
		view = wireResponseView{Model: model, Text: text, Calls: calls, Finish: finish, UsageIn: usageIn, UsageOut: usageOut, Terminal: terminal}
	case protocol.AnthropicMessages:
		text, calls, finish, usageIn, usageOut, terminal, model := parseMessagesStream(t, raw)
		view = wireResponseView{Model: model, Text: text, Calls: calls, Finish: finish, UsageIn: usageIn, UsageOut: usageOut, Terminal: terminal}
	case protocol.Gemini:
		text, calls, finish, usageIn, usageOut, terminal, model := parseGeminiStream(t, raw)
		view = wireResponseView{Model: model, Text: text, Calls: calls, Finish: finish, UsageIn: usageIn, UsageOut: usageOut, Terminal: terminal}
	case protocol.Ollama:
		text, calls, finish, usageIn, usageOut, terminal, model := parseOllamaStream(t, raw)
		view = wireResponseView{Model: model, Text: text, Calls: calls, Finish: finish, UsageIn: usageIn, UsageOut: usageOut, Terminal: terminal}
	}
	return view
}

type sseFrame struct {
	event string
	data  string
}

func parseSSE(t *testing.T, raw []byte) []sseFrame {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var frames []sseFrame
	var event string
	var data []string
	flush := func() {
		if event != "" || len(data) > 0 {
			frames = append(frames, sseFrame{event: event, data: strings.Join(data, "\n")})
		}
		event, data = "", nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return frames
}

func parseChatStream(t *testing.T, raw []byte) (string, []wireCall, string, *int64, *int64, bool, string) {
	t.Helper()
	var text strings.Builder
	calls := map[int]*wireCall{}
	order := []int{}
	var finish, model string
	var usageIn, usageOut *int64
	terminal := false
	for _, frame := range parseSSE(t, raw) {
		if strings.TrimSpace(frame.data) == "[DONE]" {
			terminal = true
			continue
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal([]byte(frame.data), &chunk) != nil {
			continue
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
			if choice.Finish != "" {
				finish = choice.Finish
			}
			for _, delta := range choice.Delta.ToolCalls {
				call := calls[delta.Index]
				if call == nil {
					call = &wireCall{}
					calls[delta.Index] = call
					order = append(order, delta.Index)
				}
				if delta.ID != "" {
					call.ID = delta.ID
				}
				if delta.Function.Name != "" {
					call.Name = delta.Function.Name
				}
				call.Args += delta.Function.Arguments
			}
		}
		if len(chunk.Usage) > 0 {
			usageIn, usageOut = usageChat(chunk.Usage)
		}
	}
	out := make([]wireCall, 0, len(order))
	for _, index := range order {
		out = append(out, *calls[index])
	}
	return text.String(), out, finish, usageIn, usageOut, terminal, model
}

func parseResponsesStream(t *testing.T, raw []byte) (string, []wireCall, string, *int64, *int64, bool, string) {
	t.Helper()
	var text strings.Builder
	calls := map[int]*wireCall{}
	order := []int{}
	var finish, model string
	var usageIn, usageOut *int64
	terminal := false
	for _, frame := range parseSSE(t, raw) {
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Model  string          `json:"model"`
				Status string          `json:"status"`
				Usage  json.RawMessage `json:"usage"`
			} `json:"response"`
			OutputIndex int             `json:"output_index"`
			Delta       string          `json:"delta"`
			Arguments   string          `json:"arguments"`
			Item        json.RawMessage `json:"item"`
		}
		if json.Unmarshal([]byte(frame.data), &event) != nil {
			continue
		}
		if event.Response.Model != "" {
			model = event.Response.Model
		}
		switch event.Type {
		case "response.created":
		case "response.output_item.added":
			var item struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			}
			_ = json.Unmarshal(event.Item, &item)
			if item.Type == "function_call" {
				calls[event.OutputIndex] = &wireCall{ID: item.CallID, Name: item.Name}
				order = append(order, event.OutputIndex)
			}
		case "response.output_text.delta":
			text.WriteString(event.Delta)
		case "response.function_call_arguments.delta":
			if call := calls[event.OutputIndex]; call != nil {
				call.Args += event.Delta
			}
		case "response.function_call_arguments.done":
			if call := calls[event.OutputIndex]; call != nil {
				call.Args = event.Arguments
			}
		case "response.completed", "response.incomplete":
			terminal = true
			finish = event.Response.Status
			usageIn, usageOut = usageResponses(event.Response.Usage)
		}
	}
	out := make([]wireCall, 0, len(order))
	for _, index := range order {
		out = append(out, *calls[index])
	}
	return text.String(), out, finish, usageIn, usageOut, terminal, model
}

func parseMessagesStream(t *testing.T, raw []byte) (string, []wireCall, string, *int64, *int64, bool, string) {
	t.Helper()
	var text strings.Builder
	calls := map[int]*wireCall{}
	order := []int{}
	var finish, model string
	var usageIn, usageOut *int64
	terminal := false
	for _, frame := range parseSSE(t, raw) {
		var event struct {
			Type    string `json:"type"`
			Message struct {
				Model string          `json:"model"`
				Usage json.RawMessage `json:"usage"`
			} `json:"message"`
			Index        int `json:"index"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal([]byte(frame.data), &event) != nil {
			continue
		}
		if event.Message.Model != "" {
			model = event.Message.Model
			usageIn, usageOut = usageMessages(event.Message.Usage)
		}
		switch event.Type {
		case "content_block_start":
			if event.ContentBlock.Type == "tool_use" {
				calls[event.Index] = &wireCall{ID: event.ContentBlock.ID, Name: event.ContentBlock.Name}
				order = append(order, event.Index)
			}
		case "content_block_delta":
			switch event.Delta.Type {
			case "text_delta":
				text.WriteString(event.Delta.Text)
			case "input_json_delta":
				if call := calls[event.Index]; call != nil {
					call.Args += event.Delta.PartialJSON
				}
			}
		case "message_delta":
			finish = event.Delta.StopReason
			if in, out := usageMessages(event.Usage); in != nil || out != nil {
				if in != nil {
					usageIn = in
				}
				if out != nil {
					usageOut = out
				}
			}
		case "message_stop":
			terminal = true
		}
	}
	out := make([]wireCall, 0, len(order))
	for _, index := range order {
		out = append(out, *calls[index])
	}
	return text.String(), out, finish, usageIn, usageOut, terminal, model
}

func parseGeminiStream(t *testing.T, raw []byte) (string, []wireCall, string, *int64, *int64, bool, string) {
	t.Helper()
	var text strings.Builder
	var calls []wireCall
	var finish, model string
	var usageIn, usageOut *int64
	terminal := false
	for _, frame := range parseSSE(t, raw) {
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text         string `json:"text"`
						FunctionCall *struct {
							ID   string          `json:"id"`
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
				Finish string `json:"finishReason"`
			} `json:"candidates"`
			UsageMetadata json.RawMessage `json:"usageMetadata"`
			ModelVersion  string          `json:"modelVersion"`
		}
		if json.Unmarshal([]byte(frame.data), &chunk) != nil {
			continue
		}
		if chunk.ModelVersion != "" {
			model = chunk.ModelVersion
		}
		for _, candidate := range chunk.Candidates {
			if candidate.Finish != "" {
				finish, terminal = candidate.Finish, true
			}
			for _, part := range candidate.Content.Parts {
				text.WriteString(part.Text)
				if part.FunctionCall != nil {
					calls = append(calls, wireCall{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Args: compactJSONString(part.FunctionCall.Args)})
				}
			}
		}
		if len(chunk.UsageMetadata) > 0 {
			usageIn, usageOut = usageGemini(chunk.UsageMetadata)
		}
	}
	return text.String(), calls, finish, usageIn, usageOut, terminal, model
}

func parseOllamaStream(t *testing.T, raw []byte) (string, []wireCall, string, *int64, *int64, bool, string) {
	t.Helper()
	var text strings.Builder
	var calls []wireCall
	var finish, model string
	var usageIn, usageOut *int64
	terminal := false
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var chunk struct {
			Model   string `json:"model"`
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			Done       bool   `json:"done"`
			DoneReason string `json:"done_reason"`
			Prompt     *int64 `json:"prompt_eval_count"`
			Eval       *int64 `json:"eval_count"`
		}
		if json.Unmarshal(line, &chunk) != nil {
			continue
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		text.WriteString(chunk.Message.Content)
		for _, call := range chunk.Message.ToolCalls {
			calls = append(calls, wireCall{ID: call.ID, Name: call.Function.Name, Args: compactJSONString(call.Function.Arguments)})
		}
		if chunk.Done {
			terminal = true
			finish = chunk.DoneReason
		}
		if chunk.Prompt != nil || chunk.Eval != nil {
			usageIn, usageOut = chunk.Prompt, chunk.Eval
		}
	}
	return text.String(), calls, finish, usageIn, usageOut, terminal, model
}

func usageChat(raw json.RawMessage) (*int64, *int64) {
	var usage struct {
		Prompt     *int64 `json:"prompt_tokens"`
		Completion *int64 `json:"completion_tokens"`
	}
	_ = json.Unmarshal(raw, &usage)
	return usage.Prompt, usage.Completion
}

func usageResponses(raw json.RawMessage) (*int64, *int64) {
	var usage struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	}
	_ = json.Unmarshal(raw, &usage)
	return usage.Input, usage.Output
}

func usageMessages(raw json.RawMessage) (*int64, *int64) {
	var usage struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	}
	_ = json.Unmarshal(raw, &usage)
	return usage.Input, usage.Output
}

func usageGemini(raw json.RawMessage) (*int64, *int64) {
	var usage struct {
		Input  *int64 `json:"promptTokenCount"`
		Output *int64 `json:"candidatesTokenCount"`
		Reason *int64 `json:"thoughtsTokenCount"`
	}
	_ = json.Unmarshal(raw, &usage)
	out := usage.Output
	if usage.Reason != nil {
		var total int64
		if out != nil {
			total = *out
		}
		total += *usage.Reason
		out = &total
	}
	return usage.Input, out
}

func usageOllama(doc map[string]json.RawMessage) (*int64, *int64) {
	var usage struct {
		Prompt *int64 `json:"prompt_eval_count"`
		Eval   *int64 `json:"eval_count"`
	}
	raw, _ := json.Marshal(doc)
	_ = json.Unmarshal(raw, &usage)
	return usage.Prompt, usage.Eval
}

// ---------------------------------------------------------------------------
// Target wire assertions
// ---------------------------------------------------------------------------

func requireTargetURL(t *testing.T, out protocol.ID, got string, stream bool) {
	t.Helper()
	want := ""
	switch out {
	case protocol.OpenAIChat:
		want = "/v1/chat/completions"
	case protocol.OpenAIResponses:
		want = "/v1/responses"
	case protocol.AnthropicMessages:
		want = "/v1/messages"
	case protocol.Gemini:
		if stream {
			want = "/v1beta/models/" + protocolWireModel + ":streamGenerateContent?alt=sse"
		} else {
			want = "/v1beta/models/" + protocolWireModel + ":generateContent"
		}
	case protocol.Ollama:
		want = "/api/chat"
	}
	if got != want {
		t.Fatalf("%s upstream URL=%q want %q", out, got, want)
	}
}

func requireTargetAuth(t *testing.T, out protocol.ID, header http.Header) {
	t.Helper()
	switch out {
	case protocol.AnthropicMessages:
		if header.Get("x-api-key") != protocolProviderKey || header.Get("anthropic-version") != "2023-06-01" {
			t.Fatalf("Messages auth headers=%v", header)
		}
	case protocol.Gemini:
		if header.Get("x-goog-api-key") != protocolProviderKey {
			t.Fatalf("Gemini auth headers=%v", header)
		}
	default:
		if header.Get("Authorization") != "Bearer "+protocolProviderKey {
			t.Fatalf("%s auth headers=%v", out, header)
		}
	}
}

func requireTargetModel(t *testing.T, out protocol.ID, url, bodyModel string) {
	t.Helper()
	if out == protocol.Gemini {
		if bodyModel != "" {
			t.Fatalf("Gemini body declared model %q", bodyModel)
		}
		if !strings.Contains(url, "/models/"+protocolWireModel+":") {
			t.Fatalf("Gemini URL lost wire model: %q", url)
		}
		return
	}
	if bodyModel != protocolWireModel {
		t.Fatalf("%s body model=%q want %q", out, bodyModel, protocolWireModel)
	}
}

func requireTargetStream(t *testing.T, out protocol.ID, body []byte, stream bool) {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("%s target body: %v", out, err)
	}
	switch out {
	case protocol.Gemini:
		if _, exists := doc["stream"]; exists {
			t.Fatalf("Gemini body contains stream: %s", body)
		}
	default:
		if got := jsonBool(doc["stream"]); got != stream {
			t.Fatalf("%s body stream=%v want %v: %s", out, got, stream, body)
		}
	}
}

// TestProtocolCoreGeminiModes proves both Gemini target paths from all five
// inbound protocols, both Gemini inbound paths to all five targets, and a
// frozen-mode mismatch that fails before commit without another attempt.
func TestProtocolCoreGeminiModes(t *testing.T) {
	for _, inDesc := range protocolConversationDescriptors() {
		in := inDesc.ID
		t.Run("to-gemini/"+string(in), func(t *testing.T) {
			f := newProtocolCore(t, in, protocol.Gemini)
			for _, stream := range []bool{false, true} {
				name := "generate"
				if stream {
					name = "stream"
				}
				t.Run(name, func(t *testing.T) {
					before := len(f.Upstream.Sends())
					if stream {
						setStreamReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, true), protocol.Gemini)
					} else {
						setJSONReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, false))
					}
					status, header, raw := f.SendClient(t, in, stream, protocolSessionID, protocolTextRequest(in, stream))
					requireClientSuccess(t, status, raw)
					var view wireResponseView
					if stream {
						view = protocolStreamView(t, in, raw)
						if !view.Terminal {
							t.Fatalf("client stream terminal missing: %s", raw)
						}
						requireStreamMedia(t, in, header)
					} else {
						view = protocolResponseView(t, in, raw)
						requireJSONMedia(t, header)
					}
					requireText(t, view.Text, protocolTextFinal)
					sends := f.Upstream.Sends()
					if len(sends) != before+1 {
						t.Fatalf("sends=%d want=%d", len(sends), before+1)
					}
					requireTargetURL(t, protocol.Gemini, sends[before].URL, stream)
					requireTargetAuth(t, protocol.Gemini, sends[before].Header)
					if got := sends[before].Header.Get("Accept"); got != map[bool]string{false: "application/json", true: "text/event-stream"}[stream] {
						t.Fatalf("Gemini Accept=%q stream=%v", got, stream)
					}
					req := protocolRequestView(t, protocol.Gemini, sends[before].Body)
					if _, exists := jsonObjectMap(t, sends[before].Body)["stream"]; exists {
						t.Fatalf("Gemini target body contains stream: %s", sends[before].Body)
					}
					if !strings.Contains(req.Text, protocolTextUser) {
						t.Fatalf("Gemini target body lost text: %s", sends[before].Body)
					}
				})
			}
		})
	}

	for _, outDesc := range protocolConversationDescriptors() {
		out := outDesc.ID
		t.Run("from-gemini/"+string(out), func(t *testing.T) {
			f := newProtocolCore(t, protocol.Gemini, out)
			for _, stream := range []bool{false, true} {
				name := "generate"
				if stream {
					name = "stream"
				}
				t.Run(name, func(t *testing.T) {
					before := len(f.Upstream.Sends())
					if stream {
						setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
					} else {
						setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
					}
					status, header, raw := f.SendClient(t, protocol.Gemini, stream, protocolSessionID, protocolTextRequest(protocol.Gemini, stream))
					requireClientSuccess(t, status, raw)
					var view wireResponseView
					if stream {
						view = protocolStreamView(t, protocol.Gemini, raw)
						if !view.Terminal {
							t.Fatalf("Gemini client stream terminal missing: %s", raw)
						}
						requireStreamMedia(t, protocol.Gemini, header)
					} else {
						view = protocolResponseView(t, protocol.Gemini, raw)
						requireJSONMedia(t, header)
					}
					requireText(t, view.Text, protocolTextFinal)
					sends := f.Upstream.Sends()
					if len(sends) != before+1 {
						t.Fatalf("sends=%d want=%d", len(sends), before+1)
					}
					requireTargetURL(t, out, sends[before].URL, stream)
					requireTargetStream(t, out, sends[before].Body, stream)
					req := protocolRequestView(t, out, sends[before].Body)
					requireTargetModel(t, out, sends[before].URL, req.Model)
					if !strings.Contains(req.Text, protocolTextUser) {
						t.Fatalf("%s body lost Gemini text: %s", out, sends[before].Body)
					}
				})
			}
		})
	}

	t.Run("ollama-default-stream", func(t *testing.T) {
		f := newProtocolCore(t, protocol.Ollama, protocol.Ollama)
		setStreamReply(t, f, protocolUpstreamResponse(protocol.Ollama, false, true), protocol.Ollama)
		var body map[string]any
		if err := json.Unmarshal(protocolTextRequest(protocol.Ollama, false), &body); err != nil {
			t.Fatal(err)
		}
		delete(body, "stream")
		before := len(f.Upstream.Sends())
		status, header, raw := f.SendClient(t, protocol.Ollama, false, protocolSessionID, wireJSON(body))
		requireClientSuccess(t, status, raw)
		requireStreamMedia(t, protocol.Ollama, header)
		view := protocolStreamView(t, protocol.Ollama, raw)
		requireText(t, view.Text, protocolTextFinal)
		if !view.Terminal {
			t.Fatalf("Ollama default stream has no terminal: %s", raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("sends=%d", len(sends)-before)
		}
		if !jsonBool(jsonObjectMap(t, sends[before].Body)["stream"]) {
			t.Fatalf("Ollama default stream was downgraded upstream: %s", sends[before].Body)
		}
	})

	t.Run("frozen-mode-mismatch", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Configure(t, func(doc *credentials.RouterDocument) { doc.Links[0].Attempts = 2 })
		before := len(f.Upstream.Sends())
		// The frozen request is a stream, but the upstream answers a complete
		// JSON body. The Core must fail before commit and must not try the backup.
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
		if status != http.StatusBadGateway {
			t.Fatalf("frozen-mode mismatch status=%d want 502 body=%s", status, raw)
		}
		if !bytes.Contains(raw, []byte("upstream_protocol_mismatch")) {
			t.Fatalf("frozen-mode mismatch lost its stable category: %s", raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("frozen-mode mismatch attempted %d sends, want 1", len(sends)-before)
		}
		if bytes.Contains(raw, []byte("matrix text")) {
			t.Fatalf("mismatched upstream body reached the client: %s", raw)
		}
	})
}

func jsonObjectMap(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("target body is not JSON: %v\n%s", err, raw)
	}
	return doc
}
