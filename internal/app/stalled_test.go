package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
)

type dispatchStallTimer struct {
	at      time.Time
	fn      func()
	stopped bool
}

type headerOnlyBarrier struct {
	*stallWriter
	entered, resume chan struct{}
}

// Only Header's first invocation blocks, before delegation to the writer.
type actualHeaderPreparationBarrier struct {
	mu                        sync.Mutex
	recorder                  *httptest.ResponseRecorder
	writer                    http.ResponseWriter
	calls                     atomic.Int32
	entered, resume, returned chan struct{}
	owned                     chan bool
	active                    atomic.Int32
	unsafe                    atomic.Bool
	handlerReturned           atomic.Bool
	statuses                  []int
}

// A synchronous Header call must still be on the dispatch/handler call stack.
// This positive acknowledgement catches an orphan even if it returns quickly.
func dispatchOwnsWriterCall() bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if frame.Function == "sluice/internal/app.(*Dispatcher).DispatchRequest" {
			return true
		}
		if !more {
			return false
		}
	}
}

func (w *actualHeaderPreparationBarrier) begin() func() {
	if w.active.Add(1) != 1 || w.handlerReturned.Load() || !dispatchOwnsWriterCall() {
		w.unsafe.Store(true)
	}
	return func() { w.active.Add(-1) }
}

func (w *actualHeaderPreparationBarrier) Header() http.Header {
	defer w.begin()()
	if w.calls.Add(1) == 1 {
		w.owned <- dispatchOwnsWriterCall()
		close(w.entered)
		<-w.resume
		defer close(w.returned)
	}
	if w.handlerReturned.Load() {
		w.unsafe.Store(true)
	}
	if w.writer != nil {
		return w.writer.Header()
	}
	return w.recorder.Header()
}
func (w *actualHeaderPreparationBarrier) WriteHeader(status int) {
	defer w.begin()()
	w.mu.Lock()
	w.statuses = append(w.statuses, status)
	w.mu.Unlock()
	if w.writer != nil {
		w.writer.WriteHeader(status)
		return
	}
	w.recorder.WriteHeader(status)
}
func (w *actualHeaderPreparationBarrier) Write(p []byte) (int, error) {
	defer w.begin()()
	if w.writer != nil {
		return w.writer.Write(p)
	}
	return w.recorder.Write(p)
}
func (w *actualHeaderPreparationBarrier) Flush() {
	defer w.begin()()
	if w.writer != nil {
		w.writer.(http.Flusher).Flush()
		return
	}
	w.recorder.Flush()
}
func (w *actualHeaderPreparationBarrier) assertResponse(t *testing.T, cancelled bool) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if cancelled {
		if len(w.statuses) != 0 || w.recorder.Body.Len() != 0 || len(w.recorder.Header()) != 0 {
			t.Fatal("client cancellation wrote a response")
		}
		return
	}
	if len(w.statuses) != 1 || w.statuses[0] != 504 || w.recorder.Code != 504 || w.recorder.Header().Get("Content-Type") != "application/json" || len(w.recorder.Header()) != 1 {
		t.Fatalf("not one clean JSON 504: statuses=%v headers=%v", w.statuses, w.recorder.Header())
	}
	var envelope map[string]map[string]string
	if json.Unmarshal(w.recorder.Body.Bytes(), &envelope) != nil || len(envelope) != 1 || envelope["error"]["code"] != "upstream_timeout" || envelope["error"]["request_id"] != "00000000000000000000000000000001" || envelope["error"]["message"] != "the upstream timed out" {
		t.Fatal("unsafe/mixed/uncorrelated timeout body")
	}
}

// Moving TryCommit before Header would strand a switched-away request here;
// abandoning Header would escape the handler and corrupt the native writer.
func TestDispatchStalledActualHeaderPreparationBarrier(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, mode := range []string{"nonstream", "stream", "local429", "clientCancelled", "originalDeadline", "localDeadline"} {
			backend := "recorder/"
			if native {
				backend = "native/"
			}
			t.Run(backend+mode, func(t *testing.T) {
				clock := &dispatchStallClock{at: time.Unix(1000, 0)}
				templates := hotCatalog()
				for i := range templates {
					templates[i].BaseURL = "http://127.0.0.1:1/v1"
				}
				var calls, closes atomic.Int32
				upstream := make(chan context.Context, 1)
				d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "127.0.0.1:1" {
						return nil, errors.New("public dispatch forbidden")
					}
					if calls.Add(1) > 1 {
						return hotResponse(200, hotOK), nil
					}
					upstream <- req.Context()
					resp := hotResponse(200, hotOK)
					if mode == "stream" {
						resp.Header.Set("Content-Type", "text/event-stream")
						resp.Body = io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\ndata: [DONE]\n\n"))
					}
					if mode == "local429" || mode == "localDeadline" {
						resp = hotResponse(429, `{"error":{"message":"synthetic-provider-error"}}`)
					}
					resp.Header.Set("Retry-After", "9")
					resp.Header.Set("X-Request-Id", "synthetic-upstream-id")
					resp.Header.Set("Set-Cookie", "synthetic-cookie")
					resp.Body = &headerPreparationBody{ReadCloser: resp.Body, closes: &closes}
					return resp, nil
				})}, templates)
				w := &actualHeaderPreparationBarrier{recorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{}), returned: make(chan struct{}), owned: make(chan bool, 1)}
				ctx, cancel := context.WithCancel(context.Background())
				deadline := mode == "originalDeadline" || mode == "localDeadline"
				if deadline {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				}
				done := make(chan error, 1)
				var release sync.Once
				resume := func() { release.Do(func() { close(w.resume) }) }
				joined := false
				t.Cleanup(func() {
					cancel()
					resume()
					if !joined {
						<-done
					}
					<-w.returned
				})
				body := hotBody
				if mode == "stream" {
					body = json.RawMessage(`{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"synthetic-prompt"}]}`)
				}
				type wireResult struct {
					response *http.Response
					body     []byte
					err      error
				}
				wire := make(chan wireResult, 1)
				dispatch := func() {
					err := d.DispatchRequest(ctx, w, hotRC, sessionHeader("header-preparation"), body)
					if w.active.Load() != 0 {
						w.unsafe.Store(true)
					}
					w.handlerReturned.Store(true)
					done <- err
				}
				if native {
					server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
						w.writer = writer // real *net/http.response; no recorder delegation
						dispatch()
					}))
					wireExited := make(chan struct{})
					defer func() { server.Close(); <-wireExited }()
					// Always release/join before closing the server, including failure paths.
					defer func() {
						cancel()
						resume()
						if !joined {
							<-done
							joined = true
						}
						<-w.returned
					}()
					client := server.Client()
					client.Timeout = 5 * time.Second
					client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
					go func() {
						defer close(wireExited)
						resp, err := client.Get(server.URL)
						var data []byte
						if err == nil {
							data, err = io.ReadAll(resp.Body)
							_ = resp.Body.Close()
						}
						wire <- wireResult{resp, data, err}
					}()
				} else {
					go dispatch()
				}
				upstreamCtx := <-upstream
				select {
				case <-w.entered:
				case <-time.After(3 * time.Second):
					t.Fatal("actual Header barrier missing")
				}
				if !<-w.owned {
					t.Error("Header acquisition is not owned by the dispatch/HTTP handler stack")
				}
				if !deadline {
					if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
						t.Fatal(err)
					}
				}
				cancelled := mode == "clientCancelled"
				if cancelled {
					cancel()
				}
				clock.advance(29999 * time.Millisecond)
				if !cancelled && upstreamCtx.Err() != nil {
					t.Fatal("aborted before 30 seconds")
				}
				clock.advance(time.Millisecond)
				// Observe cancellation before allowing Header to delegate, then join the
				// physically uncancellable method before expecting a local response.
				select {
				case <-upstreamCtx.Done():
				case <-time.After(3 * time.Second):
					t.Fatal("pre-header cancellation did not win")
				}
				if w.handlerReturned.Load() || w.active.Load() != 1 {
					t.Error("handler did not retain ownership of blocked Header after cancellation")
				}
				resume()
				<-w.returned
				var err error
				select {
				case err = <-done:
					joined = true
				case <-time.After(3 * time.Second):
					t.Fatal("dispatch did not finish after owned Header returned")
				}
				want := "upstream_timeout"
				if cancelled {
					want = "cancelled"
				}
				assertAppCode(t, err, want)
				stallCause := !cancelled && !deadline
				if errors.Is(err, session.ErrStalledAfterSwitch) != stallCause || errors.Is(context.Cause(upstreamCtx), session.ErrStalledAfterSwitch) != stallCause {
					t.Fatal("wrong internal cause")
				}
				if w.unsafe.Load() || w.active.Load() != 0 {
					t.Error("writer operation overlapped Header or escaped handler lifetime/ownership")
				}
				if native {
					result := <-wire
					if result.err != nil {
						t.Fatal("native loopback response failed")
					}
					for _, name := range []string{"Retry-After", "X-Request-Id", "Set-Cookie"} {
						if result.response.Header.Get(name) != "" {
							t.Fatal("native response leaked prepared/private headers")
						}
					}
					if cancelled {
						if len(w.statuses) != 0 || len(result.body) != 0 || result.response.Header.Get("Content-Type") != "" {
							t.Fatal("client cancellation wrote native output")
						}
					} else {
						if len(w.statuses) != 1 || w.statuses[0] != 504 || result.response.StatusCode != 504 || result.response.Header.Get("Content-Type") != "application/json" {
							t.Fatal("not one native JSON 504")
						}
						var envelope map[string]map[string]string
						if json.Unmarshal(result.body, &envelope) != nil || len(envelope) != 1 || len(envelope["error"]) != 3 || envelope["error"]["code"] != "upstream_timeout" || envelope["error"]["request_id"] != "00000000000000000000000000000001" || envelope["error"]["message"] != "the upstream timed out" {
							t.Fatal("native response leaked/mixed upstream body or lost correlation")
						}
					}
				} else {
					w.assertResponse(t, cancelled)
				}
				obs := d.router.Observations()
				if len(obs) != 1 || obs[0].Failed == cancelled || obs[0].Inflight != 0 || obs[0].CompletedSeq != 1 || obs[0].ResultAccount != "a" || closes.Load() != 1 || calls.Load() != 1 || clock.active() != 0 {
					t.Fatal("trace/cleanup/completion ownership lost")
				}
				if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, sessionHeader("header-preparation"), continuationBody); err != nil {
					t.Fatal(err)
				}
				hotShutdown(t, q, false)
				if !native {
					w.assertResponse(t, cancelled)
				}
				first, second := hotRecord(t, st, 1), hotRecord(t, st, 2)
				if mode == "local429" || mode == "localDeadline" {
					assertStalled429Attempt(t, st, first.RequestID)
				}
				status, decision, account := "failed", "follow_after_failure", "b"
				if cancelled {
					status, decision, account = "cancelled", "turn_continuation", "a"
				}
				if deadline {
					decision, account = "turn_continuation", "a"
				}
				if first.Status != status || first.CommitState != "no" || first.ErrorCode == nil || *first.ErrorCode != want || second.Decision != decision || second.ProviderID != account || calls.Load() != 2 || q.TelemetryDegraded() || clock.active() != 0 {
					t.Fatalf("failed/cancelled follow trace wrong: first=%+v second=%+v", first, second)
				}
			})
		}
	}
}

type headerPreparationBody struct {
	io.ReadCloser
	closes *atomic.Int32
}

func (b *headerPreparationBody) Close() error { b.closes.Add(1); return b.ReadCloser.Close() }

func (w *headerOnlyBarrier) WriteHeader(status int) {
	w.stallWriter.WriteHeader(status)
	close(w.entered)
	<-w.resume
}

func TestDispatchStalledCommittedHeadersAndOriginalTimeout(t *testing.T) {
	t.Run("actual headers no body yet", func(t *testing.T) {
		clock := &dispatchStallClock{at: time.Unix(1000, 0)}
		templates := hotCatalog()
		for i := range templates {
			templates[i].BaseURL = "http://127.0.0.1:1/v1"
		}
		var calls atomic.Int32
		d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "127.0.0.1:1" {
				return nil, errors.New("public dispatch forbidden")
			}
			calls.Add(1)
			return hotResponse(200, hotOK), nil
		})}, templates)
		w := &headerOnlyBarrier{stallWriter: &stallWriter{ResponseRecorder: httptest.NewRecorder()}, entered: make(chan struct{}), resume: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- hotDispatch(d, w, hotBody) }()
		<-w.entered
		if w.Body.Len() != 0 {
			t.Fatal("body reached writer before header barrier")
		}
		if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
			close(w.resume)
			<-done
			t.Fatal(err)
		}
		clock.advance(time.Minute)
		close(w.resume)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		hotShutdown(t, q, false)
		row := hotRecord(t, st, 1)
		if w.statuses != 1 || w.Code != 200 || row.CommitState != "yes" || row.Status != "completed" || d.router.Observations()[0].Failed || calls.Load() != 1 || clock.active() != 0 {
			t.Fatal("headers-only commit was aborted/rewritten")
		}
	})
	for _, clientCancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "no switch original deadline", true: "client cancel not failure"}[clientCancel], func(t *testing.T) {
			clock := &dispatchStallClock{at: time.Unix(1000, 0)}
			rt := &stalledRoundTrip{entered: make(chan context.Context, 1)}
			templates := hotCatalog()
			for i := range templates {
				templates[i].BaseURL = "http://127.0.0.1:1/v1"
			}
			d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: rt}, templates)
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			w := &stallWriter{ResponseRecorder: httptest.NewRecorder()}
			done := make(chan error, 1)
			go func() { done <- d.DispatchRequest(ctx, w, hotRC, sessionHeader("stall-client"), hotBody) }()
			upstreamCtx := <-rt.entered
			if clientCancel {
				if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
					cancel()
					<-done
					t.Fatal(err)
				}
				cancel()
			}
			clock.advance(time.Minute)
			err := <-done
			want := "upstream_timeout"
			if clientCancel {
				want = "cancelled"
			}
			assertAppCode(t, err, want)
			if errors.Is(context.Cause(upstreamCtx), session.ErrStalledAfterSwitch) || errors.Is(err, session.ErrStalledAfterSwitch) {
				t.Fatal("client/deadline misclassified as internal abort")
			}
			if clientCancel && (w.Body.Len() != 0 || w.statuses != 0 || d.router.Observations()[0].Failed) {
				t.Fatal("client cancel marked failed/wrote response")
			}
			if !clientCancel && (w.Code != 504 || w.statuses != 1) {
				t.Fatal("original deadline response changed")
			}
			hotShutdown(t, q, false)
			row := hotRecord(t, st, 1)
			if row.ErrorCode == nil || *row.ErrorCode != want || rt.calls.Load() != 1 || clock.active() != 0 {
				t.Fatal("original timeout/cancel completion changed")
			}
		})
	}
}

func TestDispatchStalledSameInstantSingleCompletion(t *testing.T) {
	for i := 0; i < 30; i++ {
		clock := &dispatchStallClock{at: time.Unix(1000, 0)}
		reader, writer := io.Pipe()
		entered := make(chan struct{})
		body := &stallBody{reader: reader, entered: entered}
		templates := hotCatalog()
		for j := range templates {
			templates[j].BaseURL = "http://127.0.0.1:1/v1"
		}
		var calls atomic.Int32
		d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "127.0.0.1:1" {
				return nil, errors.New("public dispatch forbidden")
			}
			calls.Add(1)
			resp := hotResponse(200, "")
			resp.Body = body
			return resp, nil
		})}, templates)
		w := &stallWriter{ResponseRecorder: httptest.NewRecorder()}
		done := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		go func() { done <- d.DispatchRequest(ctx, w, hotRC, sessionHeader("stall-race"), hotBody) }()
		<-entered
		if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		var switchErr error
		go func() { defer wg.Done(); <-start; clock.advance(30 * time.Second) }()
		go func() {
			defer wg.Done()
			<-start
			_, switchErr = d.router.Pin(context.Background(), "deepseek", "a", "")
		}()
		go func() { defer wg.Done(); <-start; _, _ = writer.Write([]byte(hotOK)); _ = writer.Close() }()
		close(start)
		wg.Wait()
		err := <-done
		cancel()
		reader.Close()
		writer.Close()
		if switchErr != nil {
			t.Fatal(switchErr)
		}
		if err != nil {
			assertAppCode(t, err, gateway.CodeUpstreamTimeout)
		}
		hotShutdown(t, q, false)
		row := hotRecord(t, st, 1)
		obs := d.router.Observations()
		if w.statuses != 1 || (w.Code != 200 && w.Code != 504) || calls.Load() != 1 || q.TelemetryDegraded() || len(obs) != 1 || obs[0].Inflight != 0 || obs[0].CompletedSeq != 1 || body.closed.Load() != 1 || clock.active() != 0 {
			t.Fatal("switch/commit/timeout emitted duplicate status/completion or leaked lifetime")
		}
		if w.Code == 504 && (row.Status != "failed" || row.CommitState != "no" || !obs[0].Failed) || w.Code == 200 && (row.Status != "completed" || row.CommitState != "yes" || obs[0].Failed) {
			t.Fatal("winner and completion disagree")
		}
		var decoded map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &decoded) != nil {
			t.Fatal("mixed downstream body")
		}
	}
}

type dispatchStallClock struct {
	mu     sync.Mutex
	at     time.Time
	timers []*dispatchStallTimer
}

func (c *dispatchStallClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *dispatchStallClock) after(d time.Duration, fn func()) func() {
	c.mu.Lock()
	timer := &dispatchStallTimer{at: c.at.Add(d), fn: fn}
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	return func() { c.mu.Lock(); timer.stopped = true; c.mu.Unlock() }
}
func (c *dispatchStallClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	var due []func()
	for _, timer := range c.timers {
		if !timer.stopped && !timer.at.After(c.at) {
			timer.stopped = true
			due = append(due, timer.fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}
func (c *dispatchStallClock) active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, timer := range c.timers {
		if !timer.stopped {
			n++
		}
	}
	return n
}

type stalledRoundTrip struct {
	entered chan context.Context
	calls   atomic.Int32
	relay   bool
	body    *stallBody
}

func (rt *stalledRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "127.0.0.1:1" {
		return nil, errors.New("unexpected public dispatch")
	}
	if rt.calls.Add(1) > 1 {
		return hotResponse(200, hotOK), nil
	}
	if rt.relay {
		resp := hotResponse(200, "")
		resp.Body = rt.body
		rt.entered <- req.Context()
		return resp, nil
	}
	rt.entered <- req.Context()
	<-req.Context().Done()
	return nil, req.Context().Err()
}

type stallBody struct {
	reader  *io.PipeReader
	entered chan struct{}
	once    sync.Once
	closed  atomic.Int32
}

func (b *stallBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	return b.reader.Read(p)
}
func (b *stallBody) Close() error { b.closed.Add(1); return b.reader.Close() }

type stallWriter struct {
	*httptest.ResponseRecorder
	statuses int
}

func (w *stallWriter) WriteHeader(status int) { w.statuses++; w.ResponseRecorder.WriteHeader(status) }

// Without watch/cause normalization the real RoundTrip and real Relay both hang
// until the client cancels, lose failure-follow, and cannot produce a safe 504.
func TestDispatchStalledAfterSwitch504(t *testing.T) {
	for _, relay := range []bool{false, true} {
		name := "RoundTrip"
		if relay {
			name = "relay before first commit"
		}
		t.Run(name, func(t *testing.T) {
			clock := &dispatchStallClock{at: time.Unix(1000, 0)}
			rt := &stalledRoundTrip{entered: make(chan context.Context, 1), relay: relay}
			if relay {
				reader, writer := io.Pipe()
				defer writer.Close()
				rt.body = &stallBody{reader: reader, entered: make(chan struct{})}
				defer reader.Close()
			}
			templates := hotCatalog()
			for i := range templates {
				templates[i].BaseURL = "http://127.0.0.1:1/v1"
			}
			d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: rt}, templates)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &stallWriter{ResponseRecorder: httptest.NewRecorder()}
			done := make(chan error, 1)
			go func() { done <- d.DispatchRequest(ctx, w, hotRC, sessionHeader("stall-session"), hotBody) }()
			upstreamCtx := <-rt.entered
			if relay {
				<-rt.body.entered
			}
			clock.advance(10 * time.Second)
			if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
				cancel()
				<-done
				t.Fatal(err)
			}
			clock.advance(29999 * time.Millisecond)
			if upstreamCtx.Err() != nil {
				t.Error("aborted before 30s")
			}
			clock.advance(time.Millisecond)
			select {
			case <-upstreamCtx.Done():
			case <-time.After(time.Second):
				cancel()
				<-done
				t.Fatal("actual request did not abort at 30s")
			}
			err := <-done
			assertAppCode(t, err, "upstream_timeout")
			if !errors.Is(err, session.ErrStalledAfterSwitch) {
				t.Error("safe error lost inner diagnostic")
			}
			if !errors.Is(context.Cause(upstreamCtx), session.ErrStalledAfterSwitch) {
				t.Error("lost distinct internal cause")
			}
			if w.Code != 504 || w.statuses != 1 || strings.Count(w.Body.String(), `"error"`) != 1 || strings.Contains(w.Body.String(), "stalled_after_switch") || rt.calls.Load() != 1 {
				t.Error("not one safe 504 / one upstream")
			}
			obs := d.router.Observations()
			if len(obs) != 1 || !obs[0].Failed || obs[0].Inflight != 0 || obs[0].CompletedSeq != 1 || obs[0].ResultAccount != "a" {
				t.Fatal("stall did not complete/fail own account exactly once")
			}
			if clock.active() != 0 || relay && rt.body.closed.Load() != 1 {
				t.Error("watch/timer/body lifetime leaked")
			}
			if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, sessionHeader("stall-session"), continuationBody); err != nil {
				t.Fatal(err)
			}
			hotShutdown(t, q, false)
			first, second := hotRecord(t, st, 1), hotRecord(t, st, 2)
			if first.ErrorCode == nil || *first.ErrorCode != "upstream_timeout" || first.Status != "failed" || first.CommitState != "no" || second.ProviderID != "b" || second.Decision != "follow_after_failure" || rt.calls.Load() != 2 || q.TelemetryDegraded() {
				t.Fatal("completion/follow not retained")
			}
		})
	}
}

// abortWinningWatch fixes the instant the real watch passes between aborting
// the commit gate and publishing its cause: the abort happens at registration,
// and release performs the publication its join guarantees. A terminal path
// must settle the watch before reading the cause, or it classifies a stalled
// attempt as its transport/upstream failure.
func abortWinningWatch(t *testing.T, gate session.StalledCommitGate, cancel context.CancelCauseFunc) func() {
	t.Helper()
	if !gate.TryAbort() {
		t.Fatal("stall watch did not find an open commit gate")
	}
	return func() { cancel(session.ErrStalledAfterSwitch) }
}

func TestDispatchStalledTransportErrorSettlesCauseFirst(t *testing.T) {
	clock := &dispatchStallClock{at: time.Unix(1000, 0)}
	templates := hotCatalog()
	for i := range templates {
		templates[i].BaseURL = "http://127.0.0.1:1/v1"
	}
	var calls atomic.Int32
	d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("synthetic transport failure")
	})}, templates)
	d.stallWatch = func(_ context.Context, _ *session.RequestSelection, gate session.StalledCommitGate, cancel context.CancelCauseFunc) func() {
		return abortWinningWatch(t, gate, cancel)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &stallWriter{ResponseRecorder: httptest.NewRecorder()}
	err := d.DispatchRequest(ctx, w, hotRC, sessionHeader("stall-transport"), hotBody)
	assertAppCode(t, err, gateway.CodeUpstreamTimeout)
	if !errors.Is(err, session.ErrStalledAfterSwitch) {
		t.Error("stall cause lost")
	}
	if w.Code != 504 || w.statuses != 1 || calls.Load() != 1 {
		t.Error("wire status does not match the stall winner")
	}
	hotShutdown(t, q, false)
	row := hotRecord(t, st, 1)
	if row.ErrorCode == nil || *row.ErrorCode != gateway.CodeUpstreamTimeout || row.Status != "failed" || row.CommitState != "no" {
		t.Fatal("persisted attempt disagrees with the stall winner")
	}
}

func TestDispatchStalledNon2xxSettlesCauseFirst(t *testing.T) {
	clock := &dispatchStallClock{at: time.Unix(1000, 0)}
	templates := hotCatalog()
	for i := range templates {
		templates[i].BaseURL = "http://127.0.0.1:1/v1"
	}
	var calls atomic.Int32
	d, st, q, _, _ := hotHarnessCatalogRT(t, seams{now: clock.now, afterFunc: clock.after, roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusTooManyRequests, `{"error":{"message":"synthetic-provider-error"}}`), nil
	})}, templates)
	d.stallWatch = func(_ context.Context, _ *session.RequestSelection, gate session.StalledCommitGate, cancel context.CancelCauseFunc) func() {
		return abortWinningWatch(t, gate, cancel)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &stallWriter{ResponseRecorder: httptest.NewRecorder()}
	err := d.DispatchRequest(ctx, w, hotRC, sessionHeader("stall-non2xx"), hotBody)
	assertAppCode(t, err, gateway.CodeUpstreamTimeout)
	if !errors.Is(err, session.ErrStalledAfterSwitch) {
		t.Error("stall cause lost")
	}
	if w.Code != 504 || w.statuses != 1 || calls.Load() != 1 {
		t.Error("wire status does not match the stall winner")
	}
	hotShutdown(t, q, false)
	row := hotRecord(t, st, 1)
	if row.ErrorCode == nil || *row.ErrorCode != gateway.CodeUpstreamTimeout || row.Status != "failed" || row.CommitState != "no" {
		t.Fatal("persisted attempt disagrees with the stall winner")
	}
}

func TestDispatchStalledRetryable429SettlesBeforePersisting(t *testing.T) {
	calls := 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		resp := hotResponse(http.StatusTooManyRequests, `{"error":{"message":"synthetic-provider-error"}}`)
		resp.Header.Set("Retry-After", "9")
		return resp, nil
	}))
	d.stallWatch = func(_ context.Context, _ *session.RequestSelection, gate session.StalledCommitGate, cancel context.CancelCauseFunc) func() {
		// Leave the gate open for canFallback, then model expiry winning
		// just before the watch is released and joined.
		return func() { abortWinningWatch(t, gate, cancel)() }
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if w.Code != 504 || !errors.Is(err, session.ErrStalledAfterSwitch) || calls != 1 || w.Header().Get("Retry-After") != "" {
		t.Errorf("stall must win over retry: wire=%d err=%v cause=%v calls=%d headers=%v", w.Code, err, errors.Is(err, session.ErrStalledAfterSwitch), calls, w.Header())
	}
	hotShutdown(t, d.queue, false)
	assertStalled429Attempt(t, st, "00000000000000000000000000000001")
}

func assertStalled429Attempt(t *testing.T, st *store.Store, requestID string) {
	t.Helper()
	attempts, err := st.ReadAttempts(context.Background(), requestID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("expected exactly one attempt: rows=%+v err=%v", attempts, err)
	}
	a := attempts[0]
	if a.Status != "failed" || a.CommitState != "no" || a.UpstreamStatus == nil || *a.UpstreamStatus != 429 || a.ErrorCode == nil {
		t.Fatalf("wrong stalled attempt facts: %+v", a)
	}
	if *a.ErrorCode != gateway.CodeUpstreamTimeout {
		t.Fatalf("attempt error code = %q, want upstream_timeout", *a.ErrorCode)
	}
	observedBool(t, a.DispatchStarted, true)
}
