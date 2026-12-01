package app

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/store"
)

// Direct handler tests need the same abort boundary that net/http supplies.
// All other panics remain test failures.
func serveHTTPAborted(h http.Handler, w http.ResponseWriter, r *http.Request) (aborted bool) {
	defer func() {
		if value := recover(); value != nil {
			if value != http.ErrAbortHandler {
				panic(value)
			}
			aborted = true
		}
	}()
	h.ServeHTTP(w, r)
	return false
}

func TestStreamTransportSignalsCommittedFailure(t *testing.T) {
	const prefix = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-test\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"\"}}]}}]}\n\n"
	const done = "data: [DONE]\n\n"
	const malformed = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":42}}]}}]}\n\n"
	for _, tc := range []struct {
		name, upstream, wantBody, wantCode string
		wantStatus                         int
		wantReadError, failTelemetry       bool
	}{
		{name: "complete", upstream: prefix + done, wantBody: prefix + done, wantStatus: 200},
		{name: "protocol-after-commit", upstream: prefix + malformed + done, wantBody: prefix, wantCode: gateway.CodeUpstreamProtocolMismatch, wantStatus: 200, wantReadError: true},
		{name: "eof-after-commit", upstream: prefix, wantBody: prefix, wantCode: gateway.CodeStreamTruncated, wantStatus: 200, wantReadError: true},
		{name: "error-after-commit", upstream: prefix + "data: {\"error\":{\"message\":\"private-upstream\"}}\n\n" + done, wantBody: prefix, wantCode: gateway.CodeStreamFailed, wantStatus: 200, wantReadError: true},
		{name: "protocol-before-commit", upstream: malformed + done, wantCode: gateway.CodeUpstreamProtocolMismatch, wantStatus: 502},
		{name: "complete-telemetry-failure", upstream: prefix + done, wantBody: prefix + done, wantStatus: 200, failTelemetry: true},
		{name: "protocol-telemetry-failure", upstream: prefix + malformed, wantBody: prefix, wantCode: gateway.CodeUpstreamProtocolMismatch, wantStatus: 200, wantReadError: true, failTelemetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st, q, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.upstream))}, nil
			})})
			if tc.failTelemetry {
				d.enqueue = func(store.Completion) error { return errors.New("synthetic telemetry failure") }
			}
			h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(1)}
			server := httptest.NewServer(h)
			defer server.Close()
			client := &http.Client{Timeout: 5 * time.Second}
			req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"synthetic"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = h.hostPort
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
			req.Header.Set("X-Session-Id", "synthetic-transport-test")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus || (readErr != nil) != tc.wantReadError {
				t.Fatalf("status=%d readError=%v; want status=%d readError=%v", resp.StatusCode, readErr, tc.wantStatus, tc.wantReadError)
			}
			if tc.wantBody != "" && string(body) != tc.wantBody {
				t.Fatalf("body=%q; want %q", body, tc.wantBody)
			}
			if strings.Contains(string(body), "private-upstream") || tc.wantStatus == 502 && !strings.Contains(string(body), tc.wantCode) {
				t.Fatal("upstream payload leaked or precommit error lost")
			}
			if h.limiter.InFlight() != 0 || !h.ready() {
				t.Fatal("failed response leaked admission or drain accounting")
			}
			for _, observation := range d.router.Observations() {
				if observation.Inflight != 0 {
					t.Fatal("failed response leaked the active routing selection")
				}
			}
			if !tc.failTelemetry {
				hotShutdown(t, q, false)
				record := hotRecord(t, st, 1)
				wantState := "completed"
				if tc.wantCode != "" {
					wantState = "failed"
				}
				if record.Status != wantState || tc.wantCode != "" && (record.ErrorCode == nil || *record.ErrorCode != tc.wantCode) {
					t.Fatalf("completion lost before stream abort: %+v", record)
				}
			}
		})
	}
}
