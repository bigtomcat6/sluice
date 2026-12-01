package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/store"
)

func testSecret() []byte { return bytes.Repeat([]byte{0x2a}, 32) }
func mustTime(t *testing.T, raw string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
func chatBody() json.RawMessage { return append(json.RawMessage(nil), hotBody...) }
func streamChatBody() json.RawMessage {
	return json.RawMessage(`{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
}
func sessionHeader(raw string) http.Header { return http.Header{"X-Opencode-Session": {raw}} }
func jsonResponse(status int, body string) func(*http.Request, int) (*http.Response, error) {
	return func(req *http.Request, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}
func sseResponse(status int, body string) func(*http.Request, int) (*http.Response, error) {
	return func(req *http.Request, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) now() time.Time   { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *fakeClock) set(at time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = at }

type seqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *seqIDs) next() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("%032x", s.n), nil
}

type countingBody struct {
	reader io.Reader
	mu     sync.Mutex
	closes int
}

func (b *countingBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *countingBody) Close() error               { b.mu.Lock(); defer b.mu.Unlock(); b.closes++; return nil }
func (b *countingBody) closeCount() int            { b.mu.Lock(); defer b.mu.Unlock(); return b.closes }

type recordingTransport struct {
	mu     sync.Mutex
	reqs   []*http.Request
	bodies [][]byte
	fn     func(*http.Request, int) (*http.Response, error)
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, r.Clone(r.Context()))
	rt.bodies = append(rt.bodies, body)
	index, fn := len(rt.reqs), rt.fn
	rt.mu.Unlock()
	if fn != nil {
		return fn(r, index)
	}
	return nil, errors.New("app_test: no fake round trip configured")
}
func (rt *recordingTransport) set(fn func(*http.Request, int) (*http.Response, error)) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.fn = fn
}
func (rt *recordingTransport) callCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.reqs)
}
func (rt *recordingTransport) request(i int) *http.Request {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.reqs[i]
}
func (rt *recordingTransport) body(i int) []byte {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.bodies[i]
}

type relayRecorder struct {
	mu   sync.Mutex
	ids  []string
	opts []gateway.RelayOptions
}

func (r *relayRecorder) relay(ctx context.Context, w http.ResponseWriter, resp *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
	r.mu.Lock()
	r.ids = append(r.ids, options.RequestID)
	r.opts = append(r.opts, options)
	r.mu.Unlock()
	return gateway.Relay(ctx, w, resp, options)
}
func (r *relayRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}
func (r *relayRecorder) options() []gateway.RelayOptions {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gateway.RelayOptions(nil), r.opts...)
}

type harness struct {
	t     *testing.T
	d     *Dispatcher
	st    *store.Store
	q     *store.CompletionQueue
	rt    *recordingTransport
	relay *relayRecorder
	clk   *fakeClock
	ids   *seqIDs
}

func defaultResolver(_ context.Context, ref credentials.Ref) (string, error) {
	return "KEY-" + ref.Env, nil
}
func newHarness(t *testing.T, cfg config.Loaded, at time.Time, resolve func(context.Context, credentials.Ref) (string, error)) *harness {
	t.Helper()
	return newIntegrationHarness(t, filepath.Join(t.TempDir(), "router.db"), cfg, at, resolve, nil)
}
func (h *harness) terminate(requestID string) store.TurnRequestRecord {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := h.st.LoadTurnRequest(context.Background(), requestID)
		if err == nil && rec.Status != "inflight" {
			return rec
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.t.Fatalf("request %s never reached terminal state", requestID)
	return store.TurnRequestRecord{}
}
func assertAppCode(t *testing.T, err error, want string) {
	t.Helper()
	var ae *Error
	if err == nil || !errors.As(err, &ae) || ae.Code != want {
		t.Fatalf("want app code %s, got %v", want, err)
	}
}
func bodyRequestID(t *testing.T, body []byte) string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var id string
	if raw, ok := top["request_id"]; ok {
		if err := json.Unmarshal(raw, &id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(top["error"], &nested); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(nested["request_id"], &id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCapacityFullMessage(t *testing.T) {
	if got := safeMessage("provider_capacity_full"); got != "the selected providers are at their configured concurrency or rate limit; retry after the indicated delay" {
		t.Fatalf("provider_capacity_full message = %q", got)
	}
}

func TestDispatchClosesUpstreamBodyExactlyOnce(t *testing.T) {
	b := &countingBody{reader: strings.NewReader(hotOK)}
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: b}, nil
	})})
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	if b.closeCount() != 1 || hotRecord(t, st, 1).Status != "completed" {
		t.Fatal("response body not closed once")
	}
}
func TestDispatchSharedUpstreamDeadlineReachesRoundTripAndRelay(t *testing.T) {
	var networkDeadline time.Time
	var parent context.Context
	rt := hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		parent = req.Context()
		var ok bool
		networkDeadline, ok = parent.Deadline()
		if !ok {
			t.Error("network has no total deadline")
		}
		return hotResponse(200, hotOK), nil
	})
	d, _, q, _ := hotHarness(t, seams{roundTrip: rt, relay: func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opts gateway.RelayOptions) (gateway.RelayResult, error) {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.Equal(networkDeadline) || ctx != parent {
			t.Error("Relay has different lifetime")
		}
		return gateway.Relay(ctx, w, resp, opts)
	}})
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	if networkDeadline.IsZero() || parent.Err() != context.Canceled {
		t.Fatal("total request lifetime leaked")
	}
}
