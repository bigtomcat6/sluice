package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
)

func TestReasoningCarrySelectedTargetAndExplicitChainChange(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	store, err := reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{EndpointID: "issuer-link", ProviderID: "issuer", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 100}}
	id, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(reasoningcarry.Record{Version: 1, Replacement: id, Original: "call_original", Chain: "case:issuer-link", Endpoint: "issuer-link", Model: "issuer-link", Round: "synthetic-round", Issuer: carryIssuer(route), Items: []reasoningcarry.Item{{ID: "rs_origin", Ciphertext: strings.Repeat("s", 4096)}}}); err != nil {
		t.Fatal(err)
	}
	owner := func(route string) (string, error) { return "case:" + route, nil }
	makeReq := func(model string) ValidatedRequest {
		req, err := ValidateRequest([]byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"u"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, model, id, id)))
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	req := makeReq("issuer-link")
	if err := AdmitReasoningCarry(&req, store, route.EndpointID, owner); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*configured.Route)
	}{
		{"fall back to Chat", func(r *configured.Route) {
			r.ProviderID = "other"
			r.API = "openai-compatible"
			r.BaseURL = "https://alternate.invalid/v1"
		}},
		{"model remap", func(r *configured.Route) { r.UpstreamModel = "gpt-5.4" }},
		{"provider remap", func(r *configured.Route) { r.ProviderID = "other" }},
		{"address remap", func(r *configured.Route) { r.BaseURL = "https://alternate.invalid/v1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := route
			tc.edit(&r)
			got, err := ValidateSelectedRequestResult(req, r)
			if err != nil {
				t.Fatalf("foreign target refused the replay: %v", err)
			}
			if strings.Contains(string(got.Body), "rs_origin") || strings.Contains(string(got.Body), "call_original") || strings.Contains(string(got.Body), "synthetic-ciphertext") {
				t.Fatalf("foreign target received sealed history: %s", got.Body)
			}
			if !slices.Contains(got.Lossy, protocol.LossThinkingSignature) {
				t.Fatalf("foreign target did not record the sealed loss: %v", got.Lossy)
			}
		})
	}
	selected, err := ValidateSelectedRequestResult(req, route)
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Carry.CheckContext(route, selected.Body, 0); err == nil {
		t.Fatal("context did not charge large ciphertext")
	}
	other := route
	other.EndpointID = "new-link"
	other.ProviderID = "other"
	other.API = "openai-compatible"
	other.BaseURL = "https://alternate.invalid/v1"
	newReq := makeReq("new-link")
	if err := AdmitReasoningCarry(&newReq, store, other.EndpointID, owner); err != nil {
		t.Fatal(err)
	}
	got, err := ValidateSelectedRequestResult(newReq, other)
	if err != nil || strings.Contains(string(got.Body), "call_original") || strings.Contains(string(got.Body), "rs_origin") || strings.Count(string(got.Body), id) != 2 {
		t.Fatal("explicit route change must preserve both replacement IDs and omit all old sealed material", err)
	}
}

func TestReasoningCarryRestoresOnlyMatchingIssuerRecords(t *testing.T) {
	routeA := configured.Route{EndpointID: "link", ProviderID: "account-a", API: "openai-responses", BaseURL: thinking.OpenAIResponsesBaseURL, ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2"}
	routeB := routeA
	routeB.ProviderID = "account-b"
	c := &ReasoningCarryRequest{endpoint: "link", records: map[string]reasoningcarry.Record{
		"repl-a": {Endpoint: "link", Round: "round", BeforeCall: 0, Issuer: carryIssuer(routeA), Items: []reasoningcarry.Item{{ID: "rs-a", Ciphertext: "sealed-a", Summary: "thought-a"}}},
		"repl-b": {Endpoint: "link", Round: "round", BeforeCall: 1, Issuer: carryIssuer(routeB), Items: []reasoningcarry.Item{{ID: "rs-b", Ciphertext: "sealed-b", Summary: "thought-b"}}},
	}}
	req := &protocol.Request{Messages: []protocol.Message{{
		Role: protocol.RoleAssistant,
		Parts: []protocol.Part{
			{Kind: protocol.PartToolCall, ID: "repl-a", Name: "first"},
			{Kind: protocol.PartToolCall, ID: "repl-b", Name: "second"},
		},
	}}}
	losses, err := c.restore(req, routeB)
	if err != nil {
		t.Fatal(err)
	}
	if len(losses) != 1 || losses[0] != protocol.LossThinkingSignature {
		t.Fatalf("losses = %v", losses)
	}
	var restored []protocol.Part
	for _, part := range req.Messages[0].Parts {
		if part.Kind == protocol.PartThinking {
			restored = append(restored, part)
		}
	}
	if len(restored) != 2 || restored[0].ID != "rs-a" || restored[0].Opaque != "" || restored[1].ID != "rs-b" || restored[1].Opaque != "sealed-b" {
		t.Fatalf("restored parts = %+v", restored)
	}
}

func TestReasoningCarryRawAlternateRecordsSummaryLoss(t *testing.T) {
	store := testCarryStore(t)
	issuer := configured.Route{EndpointID: "issuer-link", ProviderID: "issuer", API: "openai-responses", BaseURL: thinking.OpenAIResponsesBaseURL, ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 100}}
	id, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(reasoningcarry.Record{Version: 1, Replacement: id, Original: "call_original", Chain: "case:issuer-link", Endpoint: "issuer-link", Model: "issuer-link", Round: "r", Issuer: carryIssuer(issuer), Items: []reasoningcarry.Item{{ID: "rs_origin", Ciphertext: "sealed", Summary: "private thought"}}}); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"model":"issuer-link","messages":[{"role":"user","content":"u"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	req, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&req, store, issuer.EndpointID, func(string) (string, error) { return "case:issuer-link", nil }); err != nil {
		t.Fatal(err)
	}
	alternate := configured.Route{EndpointID: "issuer-link", ProviderID: "other", API: "openai-compatible", BaseURL: "https://alternate.invalid/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 100}}
	selected, err := ValidateSelectedRequestResult(req, alternate)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(selected.Lossy, protocol.LossThinkingSignature) || !slices.Contains(selected.Lossy, protocol.LossThinking) {
		t.Fatalf("raw alternate losses = %v", selected.Lossy)
	}
	if strings.Contains(string(selected.Body), "private thought") || strings.Contains(string(selected.Body), "call_original") {
		t.Fatalf("raw alternate leaked sealed material: %s", selected.Body)
	}
}

func TestReasoningCarryRejectsMixedTurnsWithSameSession(t *testing.T) {
	store := testCarryStore(t)
	route := configured.Route{EndpointID: "one", ProviderID: "official", API: "openai-responses", BaseURL: "https://api.openai.com/v1", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16}}
	owner := func(string) (string, error) { return "shared", nil }
	var ids [2]string
	for i := range ids {
		req := ValidatedRequest{Model: "one", Body: json.RawMessage(`{"messages":[]}`)}
		if err := AdmitReasoningCarry(&req, store, "one", owner); err != nil {
			t.Fatal(err)
		}
		capture, _, err := req.Carry.ForSend(route, []byte(`{"include":["reasoning.encrypted_content"]}`))
		if err != nil {
			t.Fatal(err)
		}
		capture.record.BeforeCall = i
		if err := capture.opaque(fmt.Sprintf("rs_%d", i), "opaque", ""); err != nil {
			t.Fatal(err)
		}
		ids[i], err = capture.call(fmt.Sprintf("original_%d", i))
		if err != nil {
			t.Fatal(err)
		}
	}
	input := fmt.Sprintf(`{"model":"one","messages":[{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"f","arguments":"{}"}},{"id":%q,"type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"one"},{"role":"tool","tool_call_id":%q,"content":"two"}]}`, ids[0], ids[1], ids[0], ids[1])
	req, err := ValidateRequest([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&req, store, "one", owner); err != nil {
		t.Fatal(err)
	}
	if selected, err := ValidateSelectedRequestResult(req, route); err == nil || len(selected.Body) != 0 {
		t.Fatal("mixed turns sharing a session received a replay body")
	}
}

func testCarryStore(t *testing.T) *reasoningcarry.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(path); err != nil {
		t.Fatal(err)
	}
	store, err := reasoningcarry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestReasoningCarryWriteFailureStopsBeforeReplacementID(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			store := testCarryStore(t)
			capture := &ReasoningCarryResponse{store: store}
			if err := os.Remove(store.Dir()); err != nil {
				t.Fatal(err)
			}
			body, typ := carryTestResponse(1, stream)
			w := httptest.NewRecorder()
			res, err := Relay(context.Background(), w, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(body))}, RelayOptions{RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: stream, Carry: capture})
			out := w.Body.String()
			if err == nil || res.BusinessSuccess || res.ErrorCode != CodeCarryUnavailable || strings.Contains(out, "sealed_") || strings.Contains(out, "old_") || strings.Contains(out, reasoningcarry.Prefix) || strings.Contains(out, "[DONE]") || !strings.Contains(out, CodeCarryUnavailable) {
				t.Fatalf("invalid carry write terminal: status=%d code=%q err=%v", w.Code, res.ErrorCode, err)
			}
			if !stream && w.Code != 502 || stream && w.Code != 200 {
				t.Fatalf("wrong commit semantics: status=%d", w.Code)
			}
		})
	}
}

func TestReasoningCarryReportedReplayDropFails(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			item := `{"type":"message","id":"msg_test","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}`
			response := `{"id":"resp_test","model":"gpt-5.2","status":"completed","output":[` + item + `],"input_transformations":[{"reason":"could_not_decrypt","id":"private"}]}`
			typ := "application/json"
			if stream {
				typ = "text/event-stream"
				response = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_test\",\"model\":\"gpt-5.2\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + item + "}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"
			}
			w := httptest.NewRecorder()
			res, err := Relay(context.Background(), w, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(response))}, RelayOptions{RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: stream, ReplayedCarry: true})
			if err == nil || res.BusinessSuccess || res.ErrorCode != "reasoning_carry_rejected" || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("carry drop reported as success: %v,%v", res.ErrorCode, err)
			}
		})
	}
}

func TestReasoningCarryThreeTurns(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			if err := platform.EnsurePrivateDir(state); err != nil {
				t.Fatal(err)
			}
			route := configured.Route{EndpointID: "chat-link", ProviderID: "official", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 4096}}
			owner := func(route string) (string, error) { return "test-owner:" + route, nil }
			messages := []json.RawMessage{json.RawMessage(`{"role":"user","content":"test"}`)}
			for turn := 1; turn <= 3; turn++ {
				// Reopen every turn: nothing in the originating relay is available.
				store, err := reasoningcarry.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				history, _ := json.Marshal(messages)
				req, err := ValidateRequest([]byte(fmt.Sprintf(`{"model":"chat-link","stream":%t,"reasoning_effort":"high","messages":%s}`, stream, history)))
				if err != nil {
					t.Fatal(err)
				}
				if err := AdmitReasoningCarry(&req, store, route.EndpointID, owner); err != nil {
					t.Fatal(err)
				}
				selected, err := ValidateSelectedRequestResult(req, route)
				if err != nil {
					t.Fatal(err)
				}
				var wire struct {
					Include   []string
					Reasoning struct{ Effort string }
					Input     []struct {
						Type, ID, Phase string
						Ciphertext      string `json:"encrypted_content"`
						CallID          string `json:"call_id"`
					}
				}
				if err := json.Unmarshal(selected.Body, &wire); err != nil || len(wire.Include) != 1 || wire.Include[0] != "reasoning.encrypted_content" || wire.Reasoning.Effort != "high" {
					t.Fatalf("missing internal singleton include or effort: %v", err)
				}
				if len(wire.Input) != 1+(turn-1)*7 {
					t.Fatalf("turn %d: wrong input count: %d", turn, len(wire.Input))
				}
				for prev := 1; prev < turn; prev++ {
					x := wire.Input[1+(prev-1)*7:]
					firstCall, text, secondReasoning := 2, 1, 3
					if prev == 2 {
						firstCall, text, secondReasoning = 1, 3, 2
					}
					if x[0].Type != "reasoning" || x[0].ID != fmt.Sprintf("rs_%d_a", prev) || x[0].Ciphertext != fmt.Sprintf("sealed_%d_a", prev) ||
						x[text].Type != "message" || x[text].Phase != "commentary" || x[firstCall].CallID != fmt.Sprintf("old_%d_a", prev) ||
						x[secondReasoning].Type != "reasoning" || x[secondReasoning].Ciphertext != fmt.Sprintf("sealed_%d_b", prev) || x[4].CallID != fmt.Sprintf("old_%d_b", prev) || x[5].CallID != x[firstCall].CallID || x[6].CallID != x[4].CallID {
						t.Fatalf("turn %d: sealed replay or ordering mismatch", turn)
					}
				}
				capture, _, err := req.Carry.ForSend(route, selected.Body)
				if err != nil || capture == nil {
					t.Fatalf("carry not prepared: %v", err)
				}
				response, typ := carryTestResponse(turn, stream)
				w := httptest.NewRecorder()
				result, err := Relay(context.Background(), w, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(response))}, RelayOptions{
					RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: stream, ThinkingRequirement: selected.Thinking, Carry: capture,
				})
				if err != nil || !result.BusinessSuccess || result.Thinking != ThinkingObserved || strings.Contains(w.Body.String(), "sealed_") || strings.Contains(w.Body.String(), "old_") {
					t.Fatalf("turn %d: carry relay failed: %v status=%d thinking=%v", turn, err, w.Code, result.Thinking)
				}
				var ids []string
				for _, token := range strings.Split(w.Body.String(), `"`) {
					if reasoningcarry.ValidID(token) {
						ids = append(ids, token)
					}
				}
				if len(ids) != 2 || ids[0] == ids[1] {
					t.Fatal("two distinct checksummed IDs were not returned")
				}
				messages = append(messages, json.RawMessage(fmt.Sprintf(`{"role":"assistant","content":"working","tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}},{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]}`, ids[0], ids[1])),
					json.RawMessage(fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":"result a"}`, ids[0])), json.RawMessage(fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":"result b"}`, ids[1])))
			}
		})
	}
}

func TestReasoningCarryInterruptedStreamReplaysSummaries(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	store, err := reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{EndpointID: "chat-link", ProviderID: "official", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16}}
	owner := func(route string) (string, error) { return "test-owner:" + route, nil }
	const original = "call_stream_original"

	second := make(chan []byte, 1)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("fake upstream request = %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			t.Errorf("read fake upstream request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		calls++
		if calls == 1 {
			if err := checkCarryFirstWire(raw); err != nil {
				t.Errorf("first upstream request: %v", err)
				http.Error(w, "bad first request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for _, frame := range []string{
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.2\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_alpha\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"alpha plan\"}],\"encrypted_content\":\"sealed_alpha\"}}\n\n",
				"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_beta\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"beta plan\"}],\"encrypted_content\":\"sealed_beta\"}}\n\n",
				"data: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"type\":\"function_call\",\"id\":\"fc_stream\",\"call_id\":\"" + original + "\",\"name\":\"look\",\"arguments\":\"{}\",\"status\":\"completed\"}}\n\n",
			} {
				if _, err := io.WriteString(w, frame); err != nil {
					t.Errorf("write partial stream: %v", err)
					return
				}
			}
			w.(http.Flusher).Flush()
			// The upstream dies after committing a replacement ID downstream.
			panic(http.ErrAbortHandler)
		}
		if err := checkCarryReplayWire(raw, original); err != nil {
			t.Errorf("replayed upstream request: %v", err)
			http.Error(w, "bad replay request", http.StatusBadRequest)
			return
		}
		second <- append([]byte(nil), raw...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_2","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_final","summary":[{"type":"summary_text","text":"final plan"}]},{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`)
	}))
	defer server.Close()

	first, err := ValidateRequest([]byte(`{"model":"chat-link","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&first, store, route.EndpointID, owner); err != nil {
		t.Fatal(err)
	}
	selected, err := ValidateSelectedRequestResult(first, route)
	if err != nil {
		t.Fatal(err)
	}
	capture, _, err := first.Carry.ForSend(route, selected.Body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(server.URL+"/v1/responses", "application/json", bytes.NewReader(selected.Body))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	result, relayErr := Relay(context.Background(), w, resp, RelayOptions{RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: true, ThinkingRequirement: selected.Thinking, Carry: capture})
	resp.Body.Close()
	out := w.Body.String()
	if relayErr == nil || result.BusinessSuccess || result.TerminalState == TerminalCompleted || !strings.Contains(out, reasoningcarry.Prefix) || strings.Contains(out, "sealed_") || strings.Contains(out, original) || strings.Contains(out, "[DONE]") {
		t.Fatalf("interrupted stream was not a committed failure: err=%v state=%s body=%q", relayErr, result.TerminalState, out)
	}
	var id string
	for _, token := range strings.Split(out, `"`) {
		if reasoningcarry.ValidID(token) {
			id = token
			break
		}
	}
	if id == "" {
		t.Fatal("interrupted stream did not deliver a replacement ID")
	}

	// Reopen before the next attempt: only the durable record can carry the
	// summary identity, order and sealed content forward.
	reopened, err := reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	record, err := reopened.Load(id)
	if err != nil || record.Original != original || record.BeforeCall != 0 || record.Model != "chat-link" || len(record.Items) != 2 ||
		record.Items[0] != (reasoningcarry.Item{ID: "rs_alpha", Summary: "alpha plan", Ciphertext: "sealed_alpha"}) ||
		record.Items[1] != (reasoningcarry.Item{ID: "rs_beta", Summary: "beta plan", Ciphertext: "sealed_beta"}) {
		t.Fatalf("durable record after interruption = %+v, err=%v", record, err)
	}

	history := fmt.Sprintf(`{"model":"chat-link","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"start"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	next, err := ValidateRequest([]byte(history))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&next, reopened, route.EndpointID, owner); err != nil {
		t.Fatal(err)
	}
	selectedNext, err := ValidateSelectedRequestResult(next, route)
	if err != nil {
		t.Fatal(err)
	}
	captureNext, _, err := next.Carry.ForSend(route, selectedNext.Body)
	if err != nil {
		t.Fatal(err)
	}
	respNext, err := http.Post(server.URL+"/v1/responses", "application/json", bytes.NewReader(selectedNext.Body))
	if err != nil {
		t.Fatal(err)
	}
	wNext := httptest.NewRecorder()
	nextResult, relayErr := Relay(context.Background(), wNext, respNext, RelayOptions{RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: false, ThinkingRequirement: selectedNext.Thinking, Carry: captureNext})
	respNext.Body.Close()
	if relayErr != nil || !nextResult.BusinessSuccess || !strings.Contains(wNext.Body.String(), "done") || strings.Contains(wNext.Body.String(), "sealed_") || strings.Contains(wNext.Body.String(), original) {
		t.Fatalf("replayed attempt failed: err=%v result=%+v body=%q", relayErr, nextResult, wNext.Body.String())
	}
	select {
	case raw := <-second:
		if bytes.Contains(raw, []byte(id)) {
			t.Fatal("replayed wire leaked the replacement ID")
		}
	default:
		t.Fatal("fake upstream did not receive the replay")
	}
}

func checkCarryFirstWire(raw []byte) error {
	var wire struct {
		Model     string
		Stream    bool
		Include   []string
		Reasoning struct{ Effort string }
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.Model != "gpt-5.2" || !wire.Stream || wire.Reasoning.Effort != "high" || len(wire.Include) != 1 || wire.Include[0] != "reasoning.encrypted_content" {
		return fmt.Errorf("unexpected first request controls: %s", raw)
	}
	for _, forbidden := range []string{reasoningcarry.Prefix, "sealed_", "call_stream_original"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			return fmt.Errorf("first request contains %q", forbidden)
		}
	}
	return nil
}

func checkCarryReplayWire(raw []byte, original string) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return err
	}
	keys := []string{"include", "input", "model", "reasoning", "store", "stream"}
	if len(top) != len(keys) {
		return fmt.Errorf("unexpected replay top-level fields: %s", raw)
	}
	for _, key := range keys {
		if _, ok := top[key]; !ok {
			return fmt.Errorf("missing replay field %q: %s", key, raw)
		}
	}
	var wire struct {
		Model     string
		Stream    bool
		Store     bool
		Include   []string
		Reasoning struct{ Effort string }
		Input     []json.RawMessage
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.Model != "gpt-5.2" || wire.Stream || wire.Store || wire.Reasoning.Effort != "high" || len(wire.Include) != 1 || wire.Include[0] != "reasoning.encrypted_content" {
		return fmt.Errorf("unexpected replay controls: %s", raw)
	}
	if len(wire.Input) != 5 {
		return fmt.Errorf("replay input count = %d", len(wire.Input))
	}
	var user struct {
		Type, Role string
		Content    []struct{ Type, Text string }
	}
	if err := json.Unmarshal(wire.Input[0], &user); err != nil || user.Type != "message" || user.Role != "user" || len(user.Content) != 1 || user.Content[0].Type != "input_text" || user.Content[0].Text != "start" {
		return fmt.Errorf("replay user item = %s", wire.Input[0])
	}
	wantReasoning := []struct {
		ID, Summary, Ciphertext string
	}{
		{"rs_alpha", "alpha plan", "sealed_alpha"},
		{"rs_beta", "beta plan", "sealed_beta"},
	}
	for i, want := range wantReasoning {
		var item struct {
			Type       string
			ID         string
			Summary    []struct{ Type, Text string }
			Ciphertext string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(wire.Input[1+i], &item); err != nil || item.Type != "reasoning" || item.ID != want.ID || item.Ciphertext != want.Ciphertext || len(item.Summary) != 1 || item.Summary[0].Type != "summary_text" || item.Summary[0].Text != want.Summary {
			return fmt.Errorf("replay reasoning item %d = %s", i, wire.Input[1+i])
		}
	}
	var call struct {
		Type      string
		CallID    string `json:"call_id"`
		Name      string
		Arguments string
	}
	if err := json.Unmarshal(wire.Input[3], &call); err != nil || call.Type != "function_call" || call.CallID != original || call.Name != "look" || call.Arguments != "{}" {
		return fmt.Errorf("replay call item = %s", wire.Input[3])
	}
	var output struct {
		Type   string
		CallID string `json:"call_id"`
		Output string
	}
	if err := json.Unmarshal(wire.Input[4], &output); err != nil || output.Type != "function_call_output" || output.CallID != original || output.Output != "ok" {
		return fmt.Errorf("replay result item = %s", wire.Input[4])
	}
	if bytes.Contains(raw, []byte(reasoningcarry.Prefix)) || bytes.Count(raw, []byte(original)) != 2 {
		return fmt.Errorf("replay wire has the wrong call identity: %s", raw)
	}
	return nil
}

func carryTestResponse(turn int, stream bool) (string, string) {
	items := []string{
		fmt.Sprintf(`{"type":"reasoning","id":"rs_%d_a","summary":[],"encrypted_content":"sealed_%d_a"}`, turn, turn),
		`{"type":"message","id":"msg_work","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"working","annotations":[]}]}`,
		fmt.Sprintf(`{"type":"function_call","id":"fc_a","call_id":"old_%d_a","name":"look","arguments":"{}","status":"completed"}`, turn),
		fmt.Sprintf(`{"type":"reasoning","id":"rs_%d_b","summary":[],"encrypted_content":"sealed_%d_b"}`, turn, turn),
		fmt.Sprintf(`{"type":"function_call","id":"fc_b","call_id":"old_%d_b","name":"look","arguments":"{}","status":"completed"}`, turn),
	}
	if turn == 2 {
		items[1], items[2], items[3] = items[2], items[3], items[1]
	}
	end := `{"id":"resp_7","model":"gpt-5.2","status":"completed","output":[` + strings.Join(items, ",") + `]}`
	if !stream {
		return end, "application/json"
	}
	var out strings.Builder
	fmt.Fprint(&out, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_7\",\"model\":\"gpt-5.2\",\"status\":\"in_progress\",\"output\":[]}}\n\n")
	for i, item := range items {
		fmt.Fprintf(&out, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item)
	}
	fmt.Fprintf(&out, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", end)
	return out.String(), "text/event-stream"
}
