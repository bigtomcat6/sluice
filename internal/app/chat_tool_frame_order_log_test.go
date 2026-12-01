package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/gateway"
	"sluice/internal/strictselection"
)

// Synthetic upstream wire, not a captured production failure. It proves that a
// committed late meaningful tool delta reaches the existing request log as
// finite per-side structural facts and never as payload, tool identity or
// arguments.
func TestHotLogChatToolFrameOrderBothSides(t *testing.T) {
	const idSentinel = "SYNTHETIC_FRAME_ID_SENTINEL"
	const nameSentinel = "SYNTHETIC_FRAME_NAME_SENTINEL"
	const argSentinel = "SYNTHETIC_FRAME_ARG_SENTINEL"
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"" + idSentinel + "\",\"type\":\"function\",\"function\":{\"name\":\"" + nameSentinel + "\",\"arguments\":\"" + argSentinel + "\"}}]}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"

	d, _, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
	})})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
	req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer synthetic-token")
	req.Header.Set("X-Session-Id", "synthetic-session")
	rec := &hotFlushWriter{header: make(http.Header)}
	serveHTTPAborted(h, rec, req)
	hotShutdown(t, q, false)

	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("log is not one JSON event: %v %s", err, logs.String())
	}
	if event["request_id"] != "00000000000000000000000000000001" {
		t.Fatalf("log lacks the fixture request ID: %s", logs.String())
	}
	for _, side := range []string{"ingress", "egress"} {
		prefix := "chat_tool_frame_order_" + side + "_"
		if event[prefix+"anomaly"] != true ||
			event[prefix+"complete"] != true ||
			event[prefix+"choice_index"] != float64(0) ||
			event[prefix+"finish_frame"] != float64(1) ||
			event[prefix+"late_frame"] != float64(2) ||
			event[prefix+"field"] != "id" ||
			event[prefix+"finish_reason"] != "tool_calls" {
			t.Fatalf("%s frame-order attribution missing or changed: %s", side, logs.String())
		}
	}
	if rec.status != 200 || rec.body.String() != wire {
		t.Fatalf("diagnostic changed emitted bytes: status=%d body=%q", rec.status, rec.body.String())
	}
	for _, sentinel := range []string{idSentinel, nameSentinel, argSentinel, "synthetic-prompt", "synthetic-token"} {
		if strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
			t.Errorf("private input persisted/logged: %q", sentinel)
		}
	}
}

func TestHotLogChatToolFrameOrderStrictDataEdge(t *testing.T) {
	const id = "SYNTHETIC_STRICT_TOOL_ID"
	const name = "SYNTHETIC_STRICT_TOOL_NAME"
	const arg = "SYNTHETIC_STRICT_TOOL_ARGUMENT"
	tool := `"tool_calls":[{"index":0,"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":"` + arg + `"}}]`
	for _, tc := range []struct {
		name, frames string
		late         bool
	}{
		{"late", `data: {"choices":[{"index":0,"delta":{"content":"first"},"finish_reason":"tool_calls"}]}` + "\n\n" +
			`data: {"choices":[{"index":0,"delta":{` + tool + `}}]}` + "\n\n", true},
		{"same-frame", `data: {"choices":[{"index":0,"delta":{` + tool + `},"finish_reason":"tool_calls"}]}` + "\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := tc.frames + "data: [DONE]\n\n"
			calls := 0
			d, _, _, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("X-ModelRouter-Strict-Handle") != "" {
					t.Error("strict handle reached upstream")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
			})})
			var logs bytes.Buffer
			d.logger = newRequestLogger(&logs)
			a := strictselection.NewAuthority()
			pair, err := a.Register("synthetic-opencode", "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
				t.Fatal(err)
			}
			claimed := strictClaim(t, a, pair, "prompt-1", d)
			h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8), strict: a}
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"synthetic-prompt"}]}`))
			req.Host = h.hostPort
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer synthetic-token")
			req.Header.Set("X-Session-Affinity", "strict-session")
			req.Header.Set("X-ModelRouter-Strict-Handle", claimed.Handle)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if calls != 1 || rec.Code != http.StatusOK || rec.Body.String() != wire {
				t.Fatalf("strict relay changed: calls=%d status=%d body=%q", calls, rec.Code, rec.Body.String())
			}
			var event map[string]any
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
				t.Fatalf("strict request log is not one JSON record: %v", err)
			}
			if elapsed, ok := event["duration_ms"].(float64); !ok || elapsed < 0 {
				t.Fatalf("strict request log lacks numeric elapsed duration: %s", logs.String())
			}
			for _, side := range []string{"ingress", "egress"} {
				prefix := "chat_tool_frame_order_" + side + "_"
				if !tc.late {
					if _, exists := event[prefix+"anomaly"]; exists {
						t.Fatalf("legal strict response produced a diagnostic: %s", logs.String())
					}
					continue
				}
				if event["request_id"] != "00000000000000000000000000000001" || event[prefix+"anomaly"] != true || event[prefix+"complete"] != true ||
					event[prefix+"choice_index"] != float64(0) || event[prefix+"finish_frame"] != float64(1) || event[prefix+"late_frame"] != float64(2) ||
					event[prefix+"field"] != "id" || event[prefix+"finish_reason"] != "tool_calls" {
					t.Fatalf("strict %s attribution missing or changed: %s", side, logs.String())
				}
			}
			durable := readDurableBytes(t, path)
			for _, sentinel := range []string{id, name, arg, "synthetic-prompt", "synthetic-token", claimed.Handle} {
				if strings.Contains(logs.String(), sentinel) || bytes.Contains(durable, []byte(sentinel)) {
					t.Error("strict log or durable data contains private input")
				}
			}
		})
	}
}

// A rejected late custom tool call is observed at ingress but never emitted.
// The log must distinguish "no egress anomaly" from "egress fully observed".
func TestHotLogChatToolFrameOrderRejectedEgressUnobserved(t *testing.T) {
	const sentinel = "SYNTHETIC_FRAME_CUSTOM_SENTINEL"
	prefix := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"},\"finish_reason\":\"tool_calls\"}]}\n\n"
	wire := prefix + `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"custom","custom":{"name":"late","input":"` + sentinel + `"}}]}}]}` + "\n\ndata: [DONE]\n\n"

	d, _, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
	})})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
	req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer synthetic-token")
	req.Header.Set("X-Session-Id", "synthetic-session")
	rec := &hotFlushWriter{header: make(http.Header)}
	serveHTTPAborted(h, rec, req)
	hotShutdown(t, q, false)

	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("log is not one JSON event: %v %s", err, logs.String())
	}
	if event["status"] != "failed" || event["error_code"] != "upstream_protocol_mismatch" ||
		event["chat_tool_frame_order_ingress_anomaly"] != true ||
		event["chat_tool_frame_order_ingress_complete"] != false ||
		event["chat_tool_frame_order_ingress_field"] != "custom_input" ||
		event["chat_tool_frame_order_egress_anomaly"] != false ||
		event["chat_tool_frame_order_egress_complete"] != false {
		t.Fatalf("unemitted egress or ingress attribution missing: %s", logs.String())
	}
	if rec.status != 200 || rec.body.String() != prefix {
		t.Fatalf("rejected frame changed committed bytes: status=%d body=%q", rec.status, rec.body.String())
	}
	if strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
		t.Errorf("private input persisted/logged: %q", sentinel)
	}
}
