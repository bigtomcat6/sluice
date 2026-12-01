package compatibility

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/control"
)

const (
	controlledStreamRequest = `{"model":"chat","messages":[{"role":"user","content":"synthetic controlled stream"}],"stream":true}`
	controlledJSONRequest   = `{"model":"chat","messages":[{"role":"user","content":"synthetic controlled json"}]}`
	controlledFirstFrame    = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"prefix\"},\"finish_reason\":null}]}\n\n"
	controlledStreamTail    = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	controlledJSONResponse  = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
)

// ControlledUpstream is a Go callback, never a fixture script or URL. The
// handler may block on channels or the request context to model cancellation;
// the driver only counts calls and owns the loopback listener.
type ControlledUpstream struct {
	Handler func(w http.ResponseWriter, r *http.Request)
}

// StreamScenario is the test-only controlled composition for failures,
// cancellation, limits and routing. Observe may read only a prefix, perform a
// control switch, cancel the request, and then finish reading. All timing
// barriers are channels owned by the test; no fixture sleep or arbitrary URL is
// accepted.
type StreamScenario struct {
	Name      string
	Request   []byte
	Headers   map[string]string
	Upstreams []ControlledUpstream
	Observe   func(t *testing.T, resp *http.Response, cancel context.CancelFunc, client *ControlledClient) ([]byte, error)
}

// ControlledClient exposes only the real data/control endpoints of this
// isolated Core. It is not a production interface.
type ControlledClient struct {
	controlBase  string
	controlToken string
	http         *http.Client
}

// runControlledStream drives one real app.Run Core and fake upstreams through a
// Go-callback scenario. The Core is stopped and joined before the actual durable
// row is read, exactly like the fixture harness.
func runControlledStream(t *testing.T, scenario *StreamScenario) Outcome {
	t.Helper()
	if scenario == nil {
		t.Fatal("controlled scenario is nil")
	}
	if len(scenario.Request) == 0 {
		t.Fatal("controlled scenario has no request")
	}
	if len(scenario.Upstreams) == 0 {
		t.Fatal("controlled scenario has no upstream")
	}
	calls := make([]atomic.Int64, len(scenario.Upstreams))
	urls := make([]string, len(scenario.Upstreams))
	for index := range scenario.Upstreams {
		index := index
		upstream := scenario.Upstreams[index]
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls[index].Add(1)
			if upstream.Handler != nil {
				upstream.Handler(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		urls[index] = server.URL
		t.Cleanup(server.Close)
	}
	env := startCompatibilityEnvironment(t, compatibilityRouterDocument(urls))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.base+compatDataPath, bytes.NewReader(scenario.Request))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+compatDataToken)
	req.Header.Set("X-Session-ID", compatSession)
	for name, value := range scenario.Headers {
		req.Header.Set(name, value)
	}
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("%s: request: %v", scenario.Name, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	controlled := &ControlledClient{
		controlBase: "http://" + env.controlAddr, controlToken: compatControlToken,
		http: env.client,
	}
	body, readErr := []byte(nil), error(nil)
	if scenario.Observe != nil {
		body, readErr = scenario.Observe(t, resp, cancel, controlled)
	} else {
		body, readErr = io.ReadAll(resp.Body)
	}
	closeErr := resp.Body.Close()
	_, ordered, tail := observeDownstream(resp.Header.Get("Content-Type"), body)
	totalCalls := joinedSample(env.stop, func() int {
		total := 0
		for index := range calls {
			total += int(calls[index].Load())
		}
		return total
	})
	record, found := readCompatibilityRecord(t, env.stateDir)
	out := Outcome{
		LocalStatus:           resp.StatusCode,
		OrderedSemanticEvents: ordered,
		UpstreamCalls:         totalCalls,
		HTTPErrorCode:         safeResponseErrorCode(body),
		DownstreamBody:        string(body),
		BodyReadErr:           readErr,
		CloseErr:              closeErr,
		SSETail:               tail,
	}
	if found {
		populateDurableOutcome(&out, record)
	}
	return out
}

func controlledSSE(body string) ControlledUpstream {
	return ControlledUpstream{Handler: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}}
}

func controlledJSON(body string) ControlledUpstream {
	return ControlledUpstream{Handler: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}}
}

// selectProvider switches one endpoint on the real control API. It has no CLI
// or test-only production path.
func (c *ControlledClient) selectProvider(t *testing.T, endpoint, provider string) control.SelectionResult {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"provider": provider})
	if err != nil {
		t.Fatal(err)
	}
	post, err := http.NewRequest(http.MethodPost, c.controlBase+"/api/v3/endpoints/"+endpoint+"/selection", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Authorization", "Bearer "+c.controlToken)
	post.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("control selection POST: status=%d read=%v close=%v body=%s", resp.StatusCode, readErr, closeErr, raw)
	}
	var result control.SelectionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("control selection result: %v %s", err, raw)
	}
	return result
}

func readExactPrefix(t *testing.T, r io.Reader, want string) []byte {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil {
		t.Fatalf("read prefix: %v", err)
	}
	if !bytes.Equal(got, []byte(want)) {
		t.Fatalf("prefix = %q, want %q", got, want)
	}
	return got
}

func assertNoFakeDone(t *testing.T, got Outcome) {
	t.Helper()
	if strings.Contains(got.DownstreamBody, "[DONE]") {
		t.Fatalf("downstream body contains [DONE]: %q", got.DownstreamBody)
	}
}

func assertDurableOutcome(t *testing.T, got Outcome, terminal, commit, usage, code string) {
	t.Helper()
	if !got.DurableObserved {
		t.Fatal("expected a durable request row, none exists")
	}
	if got.TerminalState != terminal || got.CommitState != commit || got.UsageState != usage || got.ErrorCode != code {
		t.Fatalf("durable outcome = %q/%q/%q/%q, want %q/%q/%q/%q",
			got.TerminalState, got.CommitState, got.UsageState, got.ErrorCode, terminal, commit, usage, code)
	}
}

func assertNilCounters(t *testing.T, got Outcome) {
	t.Helper()
	if got.PromptTokens != nil || got.CachedTokens != nil || got.OutputTokens != nil {
		t.Fatalf("token counters = %v/%v/%v, want all NULL", got.PromptTokens, got.CachedTokens, got.OutputTokens)
	}
}

func assertCleanTransport(t *testing.T, got Outcome) {
	t.Helper()
	if got.BodyReadErr != nil || got.CloseErr != nil {
		t.Fatalf("transport error = read %v / close %v, want no read or close error", got.BodyReadErr, got.CloseErr)
	}
}

func assertClientCancelledTransport(t *testing.T, got Outcome) {
	t.Helper()
	if !requestCancelledByClient(got.BodyReadErr) {
		t.Fatalf("body read error = %T %v, want context.Canceled from the client cancel", got.BodyReadErr, got.BodyReadErr)
	}
	if got.CloseErr != nil {
		t.Fatalf("response close error = %v, want nil after the context cancellation", got.CloseErr)
	}
}

func TestChatStreamErrorBeforeAndAfterCommit(t *testing.T) {
	const privatePayload = "PRIVATE_STREAM_ERROR_PAYLOAD"
	firstFrame := controlledFirstFrame
	t.Run("json-200-error-envelope", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:      "json-200-error-envelope",
			Request:   []byte(controlledJSONRequest),
			Upstreams: []ControlledUpstream{controlledJSON(`{"error":{"message":"` + privatePayload + `"}}`)},
		})
		if got.LocalStatus != http.StatusBadGateway || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 502/1", got.LocalStatus, got.UpstreamCalls)
		}
		if got.BodyReadErr != nil || got.CloseErr != nil {
			t.Fatalf("transport error = %v/%v", got.BodyReadErr, got.CloseErr)
		}
		if !slices.Equal(got.OrderedSemanticEvents, []string{"error"}) {
			t.Fatalf("events = %#v, want a safe local error", got.OrderedSemanticEvents)
		}
		if got.HTTPErrorCode != "upstream_protocol_mismatch" {
			t.Fatalf("HTTP error code = %q", got.HTTPErrorCode)
		}
		if strings.Contains(got.DownstreamBody, privatePayload) {
			t.Fatal("upstream 200 error payload leaked downstream")
		}
		assertDurableOutcome(t, got, "failed", "yes", "missing", "upstream_protocol_mismatch")
		assertNilCounters(t, got)
	})

	t.Run("sse-error-before-commit", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:    "sse-error-before-commit",
			Request: []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{controlledSSE(
				"data: {\"error\":{\"message\":\"" + privatePayload + "\"}}\n\ndata: [DONE]\n\n")},
		})
		if got.LocalStatus != http.StatusBadGateway || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 502/1", got.LocalStatus, got.UpstreamCalls)
		}
		if got.BodyReadErr != nil || got.CloseErr != nil {
			t.Fatalf("transport error = %v/%v", got.BodyReadErr, got.CloseErr)
		}
		if !slices.Equal(got.OrderedSemanticEvents, []string{"error"}) {
			t.Fatalf("events = %#v", got.OrderedSemanticEvents)
		}
		if got.HTTPErrorCode != "stream_failed" || strings.Contains(got.DownstreamBody, privatePayload) {
			t.Fatalf("safe local error = %q body=%q", got.HTTPErrorCode, got.DownstreamBody)
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "yes", "missing", "stream_failed")
		assertNilCounters(t, got)
	})

	t.Run("sse-error-after-prefix", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:    "sse-error-after-prefix",
			Request: []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{controlledSSE(
				firstFrame + "data: {\"error\":{\"message\":\"" + privatePayload + "\"}}\n\ndata: [DONE]\n\n")},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		if !expectedHTTP1Abort(got.BodyReadErr, got.CloseErr) {
			t.Fatalf("transport error = %v/%v, want a typed committed abort", got.BodyReadErr, got.CloseErr)
		}
		if got.DownstreamBody != firstFrame {
			t.Fatalf("partial body = %q, want the exact committed prefix", got.DownstreamBody)
		}
		if !slices.Equal(got.OrderedSemanticEvents, []string{"role:assistant", "content:prefix"}) {
			t.Fatalf("events = %#v", got.OrderedSemanticEvents)
		}
		if strings.Contains(got.DownstreamBody, privatePayload) || got.HTTPErrorCode != "" {
			t.Fatalf("committed failure exposed an error payload/code: %q/%q", got.DownstreamBody, got.HTTPErrorCode)
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "yes", "missing", "stream_failed")
		assertNilCounters(t, got)
	})

	t.Run("truncated-before-commit", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:      "truncated-before-commit",
			Request:   []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{controlledSSE("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"prefix\"}}]}")},
		})
		if got.LocalStatus != http.StatusBadGateway || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 502/1", got.LocalStatus, got.UpstreamCalls)
		}
		assertCleanTransport(t, got)
		if !slices.Equal(got.OrderedSemanticEvents, []string{"error"}) || got.HTTPErrorCode != "stream_truncated" {
			t.Fatalf("events/code = %#v/%q", got.OrderedSemanticEvents, got.HTTPErrorCode)
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "no", "missing", "stream_truncated")
		assertNilCounters(t, got)
	})

	t.Run("truncated-after-prefix", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:    "truncated-after-prefix",
			Request: []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{controlledSSE(
				firstFrame + "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tail\"}}]}")},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		if !expectedHTTP1Abort(got.BodyReadErr, got.CloseErr) {
			t.Fatalf("transport error = %v/%v, want a typed committed abort", got.BodyReadErr, got.CloseErr)
		}
		if got.DownstreamBody != firstFrame {
			t.Fatalf("partial body = %q, want the exact committed prefix", got.DownstreamBody)
		}
		if !slices.Equal(got.OrderedSemanticEvents, []string{"role:assistant", "content:prefix"}) {
			t.Fatalf("events = %#v", got.OrderedSemanticEvents)
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "yes", "missing", "stream_truncated")
		assertNilCounters(t, got)
	})
}

func TestChatCancelledNeverReplays(t *testing.T) {
	firstSent := make(chan struct{})
	upstreamClosed := make(chan struct{})
	got := runControlledStream(t, &StreamScenario{
		Name:    "cancel-after-commit",
		Request: []byte(controlledStreamRequest),
		Upstreams: []ControlledUpstream{{Handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, controlledFirstFrame)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			close(firstSent)
			<-r.Context().Done()
			close(upstreamClosed)
		}}},
		Observe: func(t *testing.T, resp *http.Response, cancel context.CancelFunc, _ *ControlledClient) ([]byte, error) {
			prefix := readExactPrefix(t, resp.Body, controlledFirstFrame)
			select {
			case <-firstSent:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream never reached the post-prefix gate")
			}
			cancel()
			select {
			case <-upstreamClosed:
			case <-time.After(3 * time.Second):
				t.Fatal("client cancellation did not close the upstream request")
			}
			rest, err := io.ReadAll(resp.Body)
			return append(prefix, rest...), err
		},
	})
	if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
		t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
	}
	assertClientCancelledTransport(t, got)
	if got.DownstreamBody != controlledFirstFrame {
		t.Fatalf("partial body = %q, want the exact committed prefix", got.DownstreamBody)
	}
	if !slices.Equal(got.OrderedSemanticEvents, []string{"role:assistant", "content:prefix"}) {
		t.Fatalf("events = %#v", got.OrderedSemanticEvents)
	}
	assertNoFakeDone(t, got)
	assertDurableOutcome(t, got, "cancelled", "yes", "missing", "cancelled")
	assertNilCounters(t, got)
	if got.ProviderID != "compat" || got.UpstreamModel != compatWireModel || got.SelectionGeneration != 1 {
		t.Fatalf("frozen route = %q/%q/%d, want compat/%q/1", got.ProviderID, got.UpstreamModel, got.SelectionGeneration, compatWireModel)
	}
}

func TestChatOversizeBounds(t *testing.T) {
	oversizedEvent := "data: " + strings.Repeat("a", config.MaxSSEEventBytes+1) + "\n\n"
	t.Run("event-too-large-before-commit", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:      "event-too-large-before-commit",
			Request:   []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{controlledSSE(oversizedEvent)},
		})
		if got.LocalStatus != http.StatusBadGateway || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 502/1", got.LocalStatus, got.UpstreamCalls)
		}
		assertCleanTransport(t, got)
		if got.HTTPErrorCode != "sse_event_too_large" {
			t.Fatalf("HTTP error code = %q", got.HTTPErrorCode)
		}
		if strings.Contains(got.DownstreamBody, strings.Repeat("a", 64)) {
			t.Fatal("oversized upstream event leaked downstream")
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "no", "missing", "sse_event_too_large")
		assertNilCounters(t, got)
	})

	t.Run("event-too-large-after-prefix", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:    "event-too-large-after-prefix",
			Request: []byte(controlledStreamRequest),
			Upstreams: []ControlledUpstream{{Handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, controlledFirstFrame)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				_, _ = io.WriteString(w, oversizedEvent)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}}},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		if !expectedHTTP1Abort(got.BodyReadErr, got.CloseErr) {
			t.Fatalf("transport error = %v/%v, want a typed committed abort", got.BodyReadErr, got.CloseErr)
		}
		if got.DownstreamBody != controlledFirstFrame {
			t.Fatalf("partial body = %q, want the exact committed prefix", got.DownstreamBody)
		}
		assertNoFakeDone(t, got)
		assertDurableOutcome(t, got, "failed", "yes", "missing", "sse_event_too_large")
		assertNilCounters(t, got)
	})

	t.Run("nonstream-body-too-large-before-commit", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name:    "nonstream-body-too-large-before-commit",
			Request: []byte(controlledJSONRequest),
			Upstreams: []ControlledUpstream{{Handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.CopyN(w, repeatedByteReader('x'), int64(config.MaxNonStreamResponseBytes)+1)
			}}},
		})
		if got.LocalStatus != http.StatusBadGateway || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 502/1", got.LocalStatus, got.UpstreamCalls)
		}
		if got.HTTPErrorCode != "nonstream_response_too_large" {
			t.Fatalf("HTTP error code = %q", got.HTTPErrorCode)
		}
		if int64(len(got.DownstreamBody)) >= config.MaxNonStreamResponseBytes {
			t.Fatal("oversized upstream body was forwarded downstream")
		}
		if got.BodyReadErr != nil || got.CloseErr != nil {
			t.Fatalf("transport error = %v/%v", got.BodyReadErr, got.CloseErr)
		}
		assertDurableOutcome(t, got, "failed", "no", "missing", "nonstream_response_too_large")
		assertNilCounters(t, got)
	})
}

type repeatedByteReader byte

func (r repeatedByteReader) Read(p []byte) (int, error) {
	for index := range p {
		p[index] = byte(r)
	}
	return len(p), nil
}

func TestChatInvalidInputNoDispatch(t *testing.T) {
	// The isolated Core may pin a small request hard cap so the oversize case
	// stays cheap; production uses the fixed 512 MiB cap.
	t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "65536")
	const sentinel = "PRIVATE_INVALID_INPUT"
	cases := []struct {
		name       string
		request    []byte
		headers    map[string]string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "duplicate-field",
			request:    []byte(`{"model":"chat","model":"chat","messages":[{"role":"user","content":"` + sentinel + `"}]}`),
			wantStatus: http.StatusBadRequest,
			wantCode:   "duplicate_field",
		},
		{
			name:       "invalid-utf8",
			request:    append([]byte(`{"model":"chat","messages":[{"role":"user","content":"`), append([]byte{0xff}, []byte(`"}]}`)...)...),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_json",
		},
		{
			name:       "orphan-tool-history",
			request:    []byte(`{"model":"chat","messages":[{"role":"tool","tool_call_id":"` + sentinel + `","content":"x"}]}`),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_tool_history",
		},
		{
			name:       "unsupported-content-part",
			request:    []byte(`{"model":"chat","messages":[{"role":"user","content":[{"type":"unsupported_test_part","text":"` + sentinel + `"}]}]}`),
			wantStatus: http.StatusBadRequest,
			wantCode:   "unsupported_content",
		},
		{
			name:       "malformed-image-url",
			request:    []byte(`{"model":"chat","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + sentinel + `"}}]}]}`),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_messages",
		},
		{
			name:       "http-content-type",
			request:    []byte(controlledJSONRequest),
			headers:    map[string]string{"Content-Type": "text/plain"},
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   "unsupported_media_type",
		},
		{
			name:       "request-body-too-large",
			request:    bytes.Repeat([]byte("x"), 65537),
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   "request_too_large",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runControlledStream(t, &StreamScenario{
				Name:      tc.name,
				Request:   tc.request,
				Headers:   tc.headers,
				Upstreams: []ControlledUpstream{controlledJSON("{}")},
			})
			if got.LocalStatus != tc.wantStatus {
				t.Fatalf("status = %d, want %d", got.LocalStatus, tc.wantStatus)
			}
			if got.UpstreamCalls != 0 {
				t.Fatalf("invalid input reached upstream %d times", got.UpstreamCalls)
			}
			if got.DurableObserved {
				t.Fatalf("invalid input created a durable row: %q/%q/%q", got.TerminalState, got.CommitState, got.UsageState)
			}
			if got.HTTPErrorCode != tc.wantCode {
				t.Fatalf("HTTP error code = %q, want %q", got.HTTPErrorCode, tc.wantCode)
			}
			if !slices.Equal(got.OrderedSemanticEvents, []string{"error"}) {
				t.Fatalf("events = %#v, want a safe local error", got.OrderedSemanticEvents)
			}
			if got.BodyReadErr != nil || got.CloseErr != nil {
				t.Fatalf("transport error = %v/%v", got.BodyReadErr, got.CloseErr)
			}
			if tc.name != "request-body-too-large" && tc.name != "invalid-utf8" && strings.Contains(got.DownstreamBody, sentinel) {
				t.Fatal("invalid input sentinel leaked into the local error")
			}
		})
	}
}

func TestChatUsageObservations(t *testing.T) {
	t.Run("missing-all-null", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name: "usage-missing", Request: []byte(controlledJSONRequest),
			Upstreams: []ControlledUpstream{controlledJSON(controlledJSONResponse)},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		assertCleanTransport(t, got)
		assertDurableOutcome(t, got, "completed", "yes", "missing", "")
		assertNilCounters(t, got)
		if got.HTTPErrorCode != "" {
			t.Fatalf("HTTP error code = %q", got.HTTPErrorCode)
		}
	})

	t.Run("literal-zero-complete", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name: "usage-zero", Request: []byte(controlledJSONRequest),
			Upstreams: []ControlledUpstream{controlledJSON(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`)},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		assertCleanTransport(t, got)
		assertDurableOutcome(t, got, "completed", "yes", "complete", "")
		if got.PromptTokens == nil || *got.PromptTokens != 0 || got.CachedTokens == nil || *got.CachedTokens != 0 || got.OutputTokens == nil || *got.OutputTokens != 0 {
			t.Fatalf("counters = %v/%v/%v, want known zeros", got.PromptTokens, got.CachedTokens, got.OutputTokens)
		}
	})

	t.Run("invalid-all-null", func(t *testing.T) {
		got := runControlledStream(t, &StreamScenario{
			Name: "usage-invalid", Request: []byte(controlledJSONRequest),
			Upstreams: []ControlledUpstream{controlledJSON(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":900}}}`)},
		})
		if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
			t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
		}
		assertCleanTransport(t, got)
		assertDurableOutcome(t, got, "completed", "yes", "invalid", "")
		assertNilCounters(t, got)
	})
}

func TestChatRouteFrozenAcrossSwitch(t *testing.T) {
	firstSent := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)
	var secondCalls atomic.Int64

	got := runControlledStream(t, &StreamScenario{
		Name:    "route-frozen-across-switch",
		Request: []byte(controlledStreamRequest),
		Upstreams: []ControlledUpstream{
			{Handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, controlledFirstFrame)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				close(firstSent)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, controlledStreamTail)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}},
			{Handler: func(w http.ResponseWriter, r *http.Request) {
				secondCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"message":"unexpected second provider"}}`)
			}},
		},
		Observe: func(t *testing.T, resp *http.Response, _ context.CancelFunc, client *ControlledClient) ([]byte, error) {
			defer releaseFirst()
			prefix := readExactPrefix(t, resp.Body, controlledFirstFrame)
			select {
			case <-firstSent:
			case <-time.After(3 * time.Second):
				t.Fatal("first provider never reached the stream gate")
			}
			result := client.selectProvider(t, compatModel, "compat-1")
			if result.Endpoint != compatModel || result.Previous != "compat" || result.Current != "compat-1" ||
				!result.Changed || result.Generation != 2 {
				t.Fatalf("control switch result = %+v", result)
			}
			releaseFirst()
			rest, err := io.ReadAll(resp.Body)
			return append(prefix, rest...), err
		},
	})

	// runControlledStream has stopped and joined the Core before returning.
	secondCallsAfterJoin := secondCalls.Load()
	if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 || secondCallsAfterJoin != 0 {
		t.Fatalf("status/calls/second = %d/%d/%d, want old route only", got.LocalStatus, got.UpstreamCalls, secondCallsAfterJoin)
	}
	if got.DownstreamBody != controlledFirstFrame+controlledStreamTail {
		t.Fatalf("old target body = %q, want the exact old-target stream", got.DownstreamBody)
	}
	if strings.Count(got.DownstreamBody, "[DONE]") != 1 {
		t.Fatalf("old target DONE count = %d, want exactly one", strings.Count(got.DownstreamBody, "[DONE]"))
	}
	if !slices.Equal(got.OrderedSemanticEvents, []string{"role:assistant", "content:prefix", "finish:stop", "done"}) {
		t.Fatalf("events = %#v", got.OrderedSemanticEvents)
	}
	if got.BodyReadErr != nil || got.CloseErr != nil {
		t.Fatalf("transport error = %v/%v", got.BodyReadErr, got.CloseErr)
	}
	assertDurableOutcome(t, got, "completed", "yes", "missing", "")
	assertNilCounters(t, got)
	if got.ProviderID != "compat" || got.ModelID != compatModel || got.UpstreamModel != compatWireModel || got.SelectionGeneration != 1 {
		t.Fatalf("frozen route = %q/%q/%q/%d, want compat/%q/%q/1",
			got.ProviderID, got.ModelID, got.UpstreamModel, got.SelectionGeneration, compatModel, compatWireModel)
	}
}
