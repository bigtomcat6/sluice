package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/gateway"
	"sluice/internal/lifecycle"
	"sluice/internal/store"
)

type admissionClock struct {
	mu  sync.Mutex
	now time.Time
}

func newAdmissionClock() *admissionClock {
	return &admissionClock{now: time.Now()}
}

func (c *admissionClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *admissionClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func admissionStopRequest() lifecycle.StopIfIdleRequest {
	return lifecycle.StopIfIdleRequest{
		OperationID:       lifecycle.OperationID(strings.Repeat("a", 32)),
		MinIdleSeconds:    30,
		LaunchFingerprint: "sha256:launch",
	}
}

func newAdmissionGate(clock *admissionClock, q *store.CompletionQueue) *lifecycle.Gate {
	return lifecycle.NewGate(clock.Now, completionPersistence(q), lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
}

func newAdmissionHandler(t *testing.T, gate *lifecycle.Gate) (*dataHandler, *harness) {
	t.Helper()
	cfg := hotConfig(t)
	rt := &recordingTransport{}
	d, st, q, _, runtime := hotHarnessRT(t, seams{roundTrip: rt})
	rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	return &dataHandler{
		runtime:           runtime,
		hostPort:          cfg.Server.DataAddr,
		token:             testDataTokenSentinel,
		dispatcher:        d,
		limiter:           gateway.NewLimiter(gateway.MaxConcurrentRequests),
		processCtx:        context.Background(),
		telemetryDegraded: q.TelemetryDegraded,
		gate:              gate,
	}, &harness{t: t, d: d, st: st, q: q, rt: rt}
}

func admissionChatRequest(body io.Reader, contentLength int64) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", body)
	req.RequestURI = "/v1/chat/completions"
	req.ContentLength = contentLength
	req.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "admission-session")
	return req
}

func waitAdmission(t testing.TB, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitCompletionIdle(t testing.TB, q *store.CompletionQueue) {
	t.Helper()
	// main c096499 finishRequest uses non-blocking enqueue. Tests that inspect
	// successful terminal metadata wait here, never on the response path (R4).
	waitAdmission(t, "completion queue drain", func() bool { return q.Activity().Pending == 0 })
}

// blockingAdmissionBody holds the first Read until release. The handler must
// already have admitted the request (and therefore acquired its lease) before
// Read is called.
type blockingAdmissionBody struct {
	data    []byte
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	sent    bool
}

func newBlockingAdmissionBody(data string) *blockingAdmissionBody {
	return &blockingAdmissionBody{data: []byte(data), entered: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingAdmissionBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sent {
		return 0, io.EOF
	}
	b.sent = true
	return copy(p, b.data), nil
}

func (b *blockingAdmissionBody) Close() error { return nil }

func (b *blockingAdmissionBody) unblock() { close(b.release) }

type countingAdmissionBody struct {
	mu    sync.Mutex
	reads int
}

func (b *countingAdmissionBody) Read([]byte) (int, error) {
	b.mu.Lock()
	b.reads++
	b.mu.Unlock()
	return 0, io.EOF
}

func (b *countingAdmissionBody) Close() error { return nil }

func (b *countingAdmissionBody) readCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// blockingAdmissionWriter holds response bytes until release. It models a slow
// downstream consumer; the request lease must remain held until the write and
// all dispatch cleanup finish.
type blockingAdmissionWriter struct {
	rec     *httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingAdmissionWriter() *blockingAdmissionWriter {
	return &blockingAdmissionWriter{rec: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
}

func (w *blockingAdmissionWriter) Header() http.Header { return w.rec.Header() }

func (w *blockingAdmissionWriter) WriteHeader(status int) { w.rec.WriteHeader(status) }

func (w *blockingAdmissionWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return w.rec.Write(p)
}

// flush is available for the non-streaming fixture only; it never blocks on a
// second write barrier.
func (w *blockingAdmissionWriter) Flush() { w.rec.Flush() }

func (w *blockingAdmissionWriter) unblock() { close(w.release) }

func TestIdleCountsSlowBodyAndDownstream(t *testing.T) {
	bodyText := `{"model":"deepseek","messages":[{"role":"user","content":"slow body"}]}`
	t.Run("body-before-read", func(t *testing.T) {
		clock := newAdmissionClock()
		handler, h := newAdmissionHandler(t, nil)
		handler.gate = newAdmissionGate(clock, h.q)
		body := newBlockingAdmissionBody(bodyText)
		req := admissionChatRequest(body, int64(len(bodyText)))
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(rec, req)
			close(done)
		}()
		select {
		case <-body.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("slow body was never read")
		}
		if view := handler.gate.Snapshot(); view.ActiveRequests != 1 {
			t.Fatalf("body was read before admission: %+v", view)
		}
		if h.rt.callCount() != 0 {
			t.Fatal("request dispatched before its body was available")
		}
		clock.Advance(31 * time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("slow body was not counted as active: %v", err)
		}
		body.unblock()
		<-done
		if rec.Code != http.StatusOK {
			t.Fatalf("slow body status = %d: %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 1 {
			t.Fatalf("slow body dispatched %d upstream requests, want 1", h.rt.callCount())
		}
		waitCompletionIdle(t, h.q)
		clock.Advance(29 * time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("body completion did not reset the idle clock: %v", err)
		}
		clock.Advance(time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); err != nil {
			t.Fatalf("body completion never became idle: %v", err)
		}
	})

	t.Run("downstream-write", func(t *testing.T) {
		clock := newAdmissionClock()
		handler, h := newAdmissionHandler(t, nil)
		handler.gate = newAdmissionGate(clock, h.q)
		req := admissionChatRequest(strings.NewReader(bodyText), int64(len(bodyText)))
		writer := newBlockingAdmissionWriter()
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(writer, req)
			close(done)
		}()
		select {
		case <-writer.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("downstream response write was never reached")
		}
		if h.rt.callCount() != 1 {
			t.Fatalf("upstream dispatch count = %d, want 1", h.rt.callCount())
		}
		clock.Advance(31 * time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("blocked downstream write was not counted as active: %v", err)
		}
		writer.unblock()
		<-done
		if writer.rec.Code != http.StatusOK {
			t.Fatalf("downstream status = %d: %s", writer.rec.Code, writer.rec.Body.String())
		}
		if h.rt.callCount() != 1 {
			t.Fatalf("downstream barrier dispatched %d upstream requests, want 1", h.rt.callCount())
		}
		waitCompletionIdle(t, h.q)
		clock.Advance(29 * time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("response completion did not reset the idle clock: %v", err)
		}
		clock.Advance(time.Second)
		if _, err := handler.gate.TryStopIfIdle(admissionStopRequest()); err != nil {
			t.Fatalf("response completion never became idle: %v", err)
		}
	})
}

func TestIdleAdmissionStopRejectsUpstream(t *testing.T) {
	clock := newAdmissionClock()
	handler, h := newAdmissionHandler(t, nil)
	gate := newAdmissionGate(clock, h.q)
	handler.gate = gate
	clock.Advance(30 * time.Second)
	if _, err := gate.TryStopIfIdle(admissionStopRequest()); err != nil {
		t.Fatal(err)
	}
	body := &countingAdmissionBody{}
	req := admissionChatRequest(body, 0)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "router_draining") {
		t.Fatalf("post-stop admission = %d %s", rec.Code, rec.Body.String())
	}
	if body.readCount() != 0 {
		t.Fatal("maintenance-window request read its body")
	}
	if h.rt.callCount() != 0 {
		t.Fatalf("maintenance-window request dispatched %d upstream requests", h.rt.callCount())
	}
	if _, err := gate.Enter(lifecycle.Data); err == nil {
		t.Fatal("stop and admission did not share the same gate")
	}
}

func TestIdleReadOnlyHealthDoesNotReset(t *testing.T) {
	clock := newAdmissionClock()
	handler, h := newAdmissionHandler(t, nil)
	gate := newAdmissionGate(clock, h.q)
	handler.gate = gate
	clock.Advance(29 * time.Second)
	for i := 0; i < 20; i++ {
		rec := httptest.NewRecorder()
		health := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/healthz", nil)
		health.RequestURI = "/healthz"
		handler.ServeHTTP(rec, health)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ready":true`) {
			t.Fatalf("health read %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("health reads reset or satisfied the idle clock: %v", err)
	}
	clock.Advance(time.Second)
	if _, err := gate.TryStopIfIdle(admissionStopRequest()); err != nil {
		t.Fatalf("health reads lost the continuous idle interval: %v", err)
	}
}

func TestIdleMutationLeaseBeforeMutationMu(t *testing.T) {
	t.Run("configuration-put", func(t *testing.T) {
		clock := newAdmissionClock()
		gate := lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
		_, _, _, _, runtime := hotHarnessRT(t, seams{})
		api := withMutationLease(control.ConfigurationAPI{Put: func(context.Context, control.ConfigUpdate) (control.ConfigResult, error) {
			runtime.MutationMu.Lock()
			defer runtime.MutationMu.Unlock()
			return control.ConfigResult{}, fmt.Errorf("blocked configuration put")
		}}, gate)
		runtime.MutationMu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := api.Put(context.Background(), control.ConfigUpdate{})
			done <- err
		}()
		waitAdmission(t, "put mutation lease", func() bool { return gate.Snapshot().ActiveMutations == 1 })
		clock.Advance(31 * time.Second)
		if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("PUT waiting for MutationMu was not counted: %v", err)
		}
		runtime.MutationMu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("PUT did not finish after MutationMu was released")
		}
		waitAdmission(t, "put lease release", func() bool { return gate.Snapshot().ActiveMutations == 0 })
	})

	t.Run("configuration-switch-model", func(t *testing.T) {
		clock := newAdmissionClock()
		gate := lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
		_, _, _, _, runtime := hotHarnessRT(t, seams{})
		api := withMutationLease(control.ConfigurationAPI{SwitchModel: func(context.Context, string, string) (control.ModelResult, error) {
			runtime.MutationMu.Lock()
			defer runtime.MutationMu.Unlock()
			return control.ModelResult{}, fmt.Errorf("blocked configuration mutation")
		}}, gate)
		runtime.MutationMu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := api.SwitchModel(context.Background(), "missing", "m")
			done <- err
		}()
		waitAdmission(t, "mutation lease", func() bool { return gate.Snapshot().ActiveMutations == 1 })
		clock.Advance(31 * time.Second)
		if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("mutation waiting for MutationMu was not counted: %v", err)
		}
		runtime.MutationMu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("mutation did not finish after MutationMu was released")
		}
		waitAdmission(t, "mutation lease release", func() bool { return gate.Snapshot().ActiveMutations == 0 })
		clock.Advance(29 * time.Second)
		if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("mutation completion did not reset the idle clock: %v", err)
		}
		clock.Advance(time.Second)
		if _, err := gate.TryStopIfIdle(admissionStopRequest()); err != nil {
			t.Fatalf("mutation completion never became idle: %v", err)
		}
	})

	t.Run("selection", func(t *testing.T) {
		clock := newAdmissionClock()
		gate := lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
		_, _, _, _, runtime := hotHarnessRT(t, seams{})
		next := selectionPinnerFuncs{pin: func(context.Context, string, string, string) (control.SelectionResult, error) {
			runtime.MutationMu.Lock()
			defer runtime.MutationMu.Unlock()
			return control.SelectionResult{}, fmt.Errorf("blocked selection")
		}}
		switcher := withSelectionMutationLease(gate, next)
		runtime.MutationMu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := switcher.Pin(context.Background(), "missing", "provider", "")
			done <- err
		}()
		waitAdmission(t, "selection mutation lease", func() bool { return gate.Snapshot().ActiveMutations == 1 })
		clock.Advance(31 * time.Second)
		if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
			t.Fatalf("selection waiting for MutationMu was not counted: %v", err)
		}
		runtime.MutationMu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("selection did not finish after MutationMu was released")
		}
		waitAdmission(t, "selection lease release", func() bool { return gate.Snapshot().ActiveMutations == 0 })
	})
}
