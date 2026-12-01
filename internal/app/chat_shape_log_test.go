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
)

// Synthetic upstream wire, not a captured production failure. It proves that a
// committed tool identity conflict reaches the existing request log with only
// finite structural fields and no observed values.
func TestHotLogChatShapeDiagnosticAttribution(t *testing.T) {
	const idSentinel = "SYNTHETIC_ID_SENTINEL"
	const nameSentinel = "SYNTHETIC_NAME_SENTINEL"
	const argSentinel = `{\"SYNTHETIC_ARG_SENTINEL\":`
	prefix := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"` + idSentinel + `","type":"function","function":{"name":"` + nameSentinel + `","arguments":"` + argSentinel + `"}}]}}]}` + "\n\n"
	conflict := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"SYNTHETIC_CONFLICT_TOOL","arguments":"1}"}}]}}]}` + "\n\n"
	wire := prefix + conflict + "data: [DONE]\n\n"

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
		event["chat_shape_reason"] != "tool_identity_name_conflict" ||
		event["chat_shape_stage"] != "stream" ||
		event["chat_shape_committed"] != true ||
		event["chat_shape_choice_index"] != float64(0) ||
		event["chat_shape_tool_index"] != float64(0) ||
		event["chat_shape_field"] != "name" ||
		event["chat_shape_field_present"] != true ||
		event["chat_shape_field_null"] != false {
		t.Fatalf("shape attribution missing or changed: %s", logs.String())
	}
	if rec.status != 200 || rec.body.String() != prefix {
		t.Fatalf("committed prefix must remain the only downstream bytes: status=%d body=%q", rec.status, rec.body.String())
	}
	for _, sentinel := range []string{idSentinel, nameSentinel, "SYNTHETIC_ARG_SENTINEL", "SYNTHETIC_CONFLICT_TOOL", "synthetic-prompt", "synthetic-token"} {
		if strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
			t.Errorf("private input persisted/logged: %q", sentinel)
		}
	}
}

// Synthetic scan failures, not a captured production failure. The strict JSON
// scanner also rejects malformed JSON, a second complete value and excessive
// depth; each must reach the request log as its own fixed reason instead of
// duplicate_key, and must never reflect the scanner's own message.
func TestHotLogChatShapeStrictScanAttribution(t *testing.T) {
	const leakSentinel = "SYNTHETIC_SCAN_SENTINEL"
	for _, tc := range []struct {
		name    string
		payload string
		reason  string
	}{
		{"malformed-json", `{"choices":[{"` + leakSentinel + `":`, "invalid_json"},
		{"trailing-json-value", `{"choices":[]}{"` + leakSentinel + `":1}`, "invalid_json"},
		{"excessive-depth", strings.Repeat(`{"x":`, 65) + `"` + leakSentinel + `"` + strings.Repeat(`}`, 65), "json_depth_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return hotResponse(200, tc.payload), nil
			})})
			var logs bytes.Buffer
			d.logger = newRequestLogger(&logs)
			h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
			req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}]}`))
			req.RequestURI = req.URL.RequestURI()
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer synthetic-token")
			req.Header.Set("X-Session-Id", "synthetic-session")
			w := httptest.NewRecorder()
			serveHTTPAborted(h, w, req)
			hotShutdown(t, q, false)

			var event map[string]any
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
				t.Fatalf("log is not one JSON event: %v %s", err, logs.String())
			}
			if event["status"] != "failed" || event["error_code"] != "upstream_protocol_mismatch" ||
				event["chat_shape_reason"] != tc.reason ||
				event["chat_shape_stage"] != "nonstream" ||
				event["chat_shape_committed"] != false ||
				event["chat_shape_choice_index"] != float64(-1) ||
				event["chat_shape_tool_index"] != float64(-1) {
				t.Fatalf("scan attribution missing or changed: %s", logs.String())
			}
			if rec := w.Code; rec != 502 || strings.Contains(w.Body.String(), leakSentinel) {
				t.Fatalf("scan failure leaked or changed status: %d %q", rec, w.Body.String())
			}
			for _, sentinel := range []string{leakSentinel, "synthetic-prompt", "synthetic-token", "invalid character", "unexpected EOF", "after the first value", "maximum nesting depth"} {
				if strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
					t.Errorf("private input or scanner text logged/persisted: %q", sentinel)
				}
			}
		})
	}
}
