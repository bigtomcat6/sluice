package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/gateway"
)

func fillConcurrencySlots(t *testing.T, h *dataHandler) {
	t.Helper()
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		if !h.limiter.TryAcquire() {
			t.Fatal("could not fill a concurrency slot")
		}
	}
}

// joinQueued cancels and joins every queued request, then releases the
// deliberately TryAcquired slots. Joining first keeps the limiter count exactly
// at the held slots, so cleanup can never race its own Release and mask the
// behavior under test.
func joinQueued(t *testing.T, h *dataHandler, queued ...*queuedChatRequest) {
	t.Helper()
	for _, q := range queued {
		q.cancel()
	}
	for _, q := range queued {
		waitQueuedChat(t, q)
	}
	releaseHeldSlots(t, h)
}

func releaseHeldSlots(t *testing.T, h *dataHandler) {
	t.Helper()
	// Only call this after every queued request has returned: its InFlight count
	// is then exactly the deliberately TryAcquired slots, so each Release pairs
	// with one real acquisition and no grant can race the loop.
	for h.limiter.InFlight() > 0 {
		h.limiter.Release()
	}
	if h.limiter.InFlight() != 0 || h.limiter.Queued() != 0 {
		t.Fatalf("limiter cleanup in-flight=%d queued=%d", h.limiter.InFlight(), h.limiter.Queued())
	}
}

func waitLimiterQueued(t *testing.T, h *dataHandler, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for h.limiter.Queued() != want {
		if time.Now().After(deadline) {
			t.Fatalf("queued requests = %d, want %d", h.limiter.Queued(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

type queuedChatRequest struct {
	rec    *httptest.ResponseRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

func startQueuedChat(h *dataHandler, dataToken string) *queuedChatRequest {
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody))
	req.RequestURI = "/v1/chat/completions"
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "queue-session")
	rec := httptest.NewRecorder()
	q := &queuedChatRequest{rec: rec, done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(q.done)
		h.ServeHTTP(rec, req)
	}()
	return q
}

func waitQueuedChat(t *testing.T, q *queuedChatRequest) {
	t.Helper()
	select {
	case <-q.done:
	case <-time.After(3 * time.Second):
		t.Fatal("queued request did not leave the queue")
	}
}

func queuedChatLog(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) != nil {
			t.Fatalf("request log is not JSON: %s", logs.String())
		}
		events = append(events, event)
	}
	return events
}

func findRequestLog(t *testing.T, events []map[string]any, match func(map[string]any) bool) map[string]any {
	t.Helper()
	for _, event := range events {
		if match(event) {
			return event
		}
	}
	t.Fatalf("no request log matched: %v", events)
	return nil
}

func queueWaitLogInt(t *testing.T, event map[string]any) int64 {
	t.Helper()
	switch value := event["queue_wait_ms"].(type) {
	case float64:
		if value != float64(int64(value)) || value < 0 {
			t.Fatalf("queue_wait_ms is not a non-negative integer: %v", value)
		}
		return int64(value)
	case int64:
		return value
	default:
		t.Fatalf("queue_wait_ms missing or not an integer: %v", event["queue_wait_ms"])
		return 0
	}
}

func requestRows(t *testing.T, h *harness) int64 {
	t.Helper()
	snapshot, err := h.st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.RequestsRetainedTotal
}

// Both the running capacity and the separate wait-queue capacity can be full.
// The next request rejects immediately, dispatches no upstream call, and writes
// no request row.
func TestConcurrencyQueueFullRejectsWithoutUpstream(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	fillConcurrencySlots(t, handler)
	queued := make([]*queuedChatRequest, 0, gateway.MaxQueuedRequests)
	for i := 0; i < gateway.MaxQueuedRequests; i++ {
		queued = append(queued, startQueuedChat(handler, dataToken))
	}
	t.Cleanup(func() {
		joinQueued(t, handler, queued...)
	})
	waitLimiterQueued(t, handler, gateway.MaxQueuedRequests)
	if handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
		t.Fatalf("running requests = %d", handler.limiter.InFlight())
	}

	started := time.Now()
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "queue-overflow",
	})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"router_busy"`) {
		t.Fatalf("queue overflow = %d %s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("queue overflow rejection was not immediate: %s", elapsed)
	}
	if h.rt.callCount() != 0 {
		t.Fatalf("queue overflow dispatched %d upstream requests", h.rt.callCount())
	}
	if rows := requestRows(t, h); rows != 0 {
		t.Fatalf("queue overflow wrote %d request rows", rows)
	}
	overflow := findRequestLog(t, queuedChatLog(t, &logs), func(event map[string]any) bool {
		return event["error_code"] == "router_busy"
	})
	if queueWaitLogInt(t, overflow) != 0 {
		t.Fatal("queue overflow reported a queue wait", overflow)
	}

	for _, q := range queued {
		q.cancel()
	}
	for _, q := range queued {
		waitQueuedChat(t, q)
	}
	if handler.limiter.Queued() != 0 || handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
		t.Fatalf("canceled queue in-flight=%d queued=%d", handler.limiter.InFlight(), handler.limiter.Queued())
	}
}

// A queued request acquires the released slot and completes successfully, with
// the measured queue wait in the existing request log facts.
func TestConcurrencyQueueReleaseGrantsQueuedRequest(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	h.rt.set(jsonResponse(200, hotOK))
	fillConcurrencySlots(t, handler)
	q := startQueuedChat(handler, dataToken)
	t.Cleanup(func() {
		joinQueued(t, handler, q)
	})
	waitLimiterQueued(t, handler, 1)
	// A real queue wait must be measurable in whole milliseconds; keep the
	// release just after registration so the log assertion is deterministic.
	time.Sleep(5 * time.Millisecond)
	handler.limiter.Release()
	waitQueuedChat(t, q)
	if q.rec.Code != http.StatusOK {
		t.Fatalf("granted queued request = %d %s", q.rec.Code, q.rec.Body.String())
	}
	if h.rt.callCount() != 1 {
		t.Fatalf("granted queued request dispatched %d upstream requests", h.rt.callCount())
	}
	waitCompletionIdle(t, h.q)
	if rows := requestRows(t, h); rows != 1 {
		t.Fatalf("granted queued request wrote %d request rows", rows)
	}
	granted := findRequestLog(t, queuedChatLog(t, &logs), func(event map[string]any) bool {
		return event["status"] == "completed"
	})
	if wait := queueWaitLogInt(t, granted); wait <= 0 {
		t.Fatalf("granted queue log wait=%d", wait)
	}
}

func TestConcurrencyQueueWaitTimeoutRejectsWithoutUpstream(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	handler.queueWait = 25 * time.Millisecond
	fillConcurrencySlots(t, handler)
	t.Cleanup(func() { releaseHeldSlots(t, handler) })
	started := time.Now()
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "queue-timeout",
	})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"router_busy"`) {
		t.Fatalf("queue timeout = %d %s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed < handler.queueWait {
		t.Fatalf("queue timeout returned after %s, before its bound", elapsed)
	}
	if h.rt.callCount() != 0 {
		t.Fatalf("queue timeout dispatched %d upstream requests", h.rt.callCount())
	}
	if handler.limiter.Queued() != 0 || handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
		t.Fatalf("timeout cleanup in-flight=%d queued=%d", handler.limiter.InFlight(), handler.limiter.Queued())
	}
	if rows := requestRows(t, h); rows != 0 {
		t.Fatalf("queue timeout wrote %d request rows", rows)
	}
	timeout := findRequestLog(t, queuedChatLog(t, &logs), func(event map[string]any) bool {
		return event["error_code"] == "router_busy"
	})
	if wait := queueWaitLogInt(t, timeout); wait < handler.queueWait.Milliseconds() {
		t.Fatalf("timeout log wait=%d", wait)
	}
}

func TestConcurrencyQueueDrainRejectsQueuedWithoutDispatch(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	fillConcurrencySlots(t, handler)
	q := startQueuedChat(handler, dataToken)
	t.Cleanup(func() { joinQueued(t, handler, q) })
	waitLimiterQueued(t, handler, 1)
	// The logged wait is measured in whole milliseconds.
	time.Sleep(5 * time.Millisecond)
	started := time.Now()
	handler.beginDrain()
	handler.beginDrain()
	waitQueuedChat(t, q)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("drain took %s to wake the queued request", elapsed)
	}
	if q.rec.Code != http.StatusServiceUnavailable || !strings.Contains(q.rec.Body.String(), `"router_draining"`) {
		t.Fatalf("drained queued request = %d %s", q.rec.Code, q.rec.Body.String())
	}
	if h.rt.callCount() != 0 {
		t.Fatalf("drained queued request dispatched %d upstream requests", h.rt.callCount())
	}
	if handler.limiter.Queued() != 0 || handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
		t.Fatalf("drain cleanup in-flight=%d queued=%d", handler.limiter.InFlight(), handler.limiter.Queued())
	}
	if rows := requestRows(t, h); rows != 0 {
		t.Fatalf("drained queued request wrote %d request rows", rows)
	}
	drained := findRequestLog(t, queuedChatLog(t, &logs), func(event map[string]any) bool {
		return event["error_code"] == "router_draining"
	})
	if wait := queueWaitLogInt(t, drained); wait <= 0 {
		t.Fatalf("drained queue log wait=%d", wait)
	}
	handler.drain()
}

func TestConcurrencyQueueCancelExitsWithoutDispatch(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	fillConcurrencySlots(t, handler)
	q := startQueuedChat(handler, dataToken)
	t.Cleanup(func() { joinQueued(t, handler, q) })
	waitLimiterQueued(t, handler, 1)
	// The logged wait is measured in whole milliseconds.
	time.Sleep(5 * time.Millisecond)
	q.cancel()
	waitQueuedChat(t, q)
	if h.rt.callCount() != 0 {
		t.Fatalf("canceled queued request dispatched %d upstream requests", h.rt.callCount())
	}
	if handler.limiter.Queued() != 0 || handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
		t.Fatalf("cancel cleanup in-flight=%d queued=%d", handler.limiter.InFlight(), handler.limiter.Queued())
	}
	if rows := requestRows(t, h); rows != 0 {
		t.Fatalf("canceled queued request wrote %d request rows", rows)
	}
	event := queuedChatLog(t, &logs)[0]
	if wait := queueWaitLogInt(t, event); wait <= 0 {
		t.Fatalf("canceled queue log lost its wait: %v", event)
	}
}

func TestConcurrencyQueueNoWaitLogsZero(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	var logs bytes.Buffer
	h.d.logger = newRequestLogger(&logs)
	h.rt.set(jsonResponse(200, hotOK))
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "queue-no-wait",
	})
	if rec.Code != http.StatusOK || h.rt.callCount() != 1 {
		t.Fatalf("unqueued request = %d calls=%d", rec.Code, h.rt.callCount())
	}
	event := findRequestLog(t, queuedChatLog(t, &logs), func(event map[string]any) bool {
		return event["status"] == "completed"
	})
	if queueWaitLogInt(t, event) != 0 {
		t.Fatal("unqueued request logged a nonzero queue wait", event)
	}
}
