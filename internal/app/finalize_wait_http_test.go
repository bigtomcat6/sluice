package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/routepolicy"
)

func blockCompletionWorker(t *testing.T, d *Dispatcher) func() {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("e", 32), func(context.Context) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	t.Cleanup(unblock)
	return unblock
}

func finalizeWaitHTTPServer(t *testing.T, d *Dispatcher, sessionID string, raw json.RawMessage) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = d.DispatchRequest(r.Context(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{sessionID}}, raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

var finalizeWaitContinuation = json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"},{"role":"assistant","content":"allocation"}],"stream":false}`)

func postFinalizeWait(t *testing.T, srv *httptest.Server) (int, string, time.Duration, error) {
	t.Helper()
	start := time.Now()
	resp, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		return 0, "", time.Since(start), err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), time.Since(start), readErr
}

func waitFinalizeClockArmed(t *testing.T, clock *capacityClock) {
	t.Helper()
	select {
	case <-clock.armed:
	case <-time.After(2 * time.Second):
		t.Fatal("gate wait did not arm its deadline")
	}
}

func allocationFallbackFixture(t *testing.T, options ...func(*seams)) *allocationAppFixture {
	t.Helper()
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{
		ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}},
	}}, 2)
	f := newAllocationAppFixture(t, doc, time.Second, options...)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusUnauthorized, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	return f
}

// The target-group production entrance must wait for its own allocation
// continuation barrier and then issue the request instead of returning 503.
func TestFinalizePendingWaitTargetGroupContinuationHTTP(t *testing.T) {
	f := allocationFallbackFixture(t)
	release := blockCompletionWorker(t, f.d)
	w, err := f.dispatch("finalize-wait-target")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("first fallback turn: status=%d err=%v", w.Code, err)
	}
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("first fallback sends = %v", f.transport.hosts)
	}
	srv := finalizeWaitHTTPServer(t, f.d, "finalize-wait-target", finalizeWaitContinuation)
	time.AfterFunc(2*time.Second, release)
	status, body, elapsed, err := postFinalizeWait(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || strings.Contains(body, "session_finalize_pending") {
		t.Fatalf("continuation waited but returned status=%d body=%s", status, body)
	}
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("continuation did not wait for the pending barrier: %s", elapsed)
	}
	if f.transport.count("b.invalid") != 2 || f.transport.count("a.invalid") != 1 {
		t.Fatalf("continuation did not continue on the bound provider: %v", f.transport.hosts)
	}
	detail := f.history("finalize-wait-target")
	if detail.Allocation == nil {
		t.Fatal("continuation bypassed the allocation entrance")
	}
	if ready, timeout, cancelled := f.d.TakeFinalizeGateWaits(); ready != 1 || timeout != 0 || cancelled != 0 {
		t.Fatalf("gate window = ready %d timeout %d cancelled %d, want one ready", ready, timeout, cancelled)
	}
}

// The legacy client-session production entrance must use the same budget.
func TestFinalizePendingWaitLegacyContinuationHTTP(t *testing.T) {
	calls := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(http.StatusUnauthorized, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	release := blockCompletionWorker(t, d)
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("first fallback turn: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"},{"role":"assistant","content":"OK"}],"stream":false}`)
	srv := finalizeWaitHTTPServer(t, d, "synthetic-failover-session", raw)
	time.AfterFunc(2*time.Second, release)
	status, body, elapsed, err := postFinalizeWait(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || strings.Contains(body, "session_finalize_pending") {
		t.Fatalf("legacy continuation waited but returned status=%d body=%s", status, body)
	}
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("legacy continuation did not wait for the pending barrier: %s", elapsed)
	}
	if calls != 3 {
		t.Fatalf("legacy continuation sends=%d, want the one bound-provider send", calls)
	}
	if ready, timeout, cancelled := d.TakeFinalizeGateWaits(); ready != 1 || timeout != 0 || cancelled != 0 {
		t.Fatalf("legacy gate window = ready %d timeout %d cancelled %d, want one ready", ready, timeout, cancelled)
	}
}

// An occupied entrance wait holds no global decision lock: another session can
// finish admission and reply while the first request is still waiting.
func TestFinalizePendingWaitDoesNotBlockOtherSessions(t *testing.T) {
	f := allocationFallbackFixture(t)
	release := blockCompletionWorker(t, f.d)
	if w, err := f.dispatch("finalize-wait-holder"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("holder first turn: status=%d err=%v", w.Code, err)
	}
	f.clock.drainArmed()
	srv := finalizeWaitHTTPServer(t, f.d, "finalize-wait-holder", finalizeWaitContinuation)
	result := make(chan struct {
		status  int
		elapsed time.Duration
		err     error
	}, 1)
	go func() {
		start := time.Now()
		resp, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader(`{}`))
		if err != nil {
			result <- struct {
				status  int
				elapsed time.Duration
				err     error
			}{elapsed: time.Since(start), err: err}
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		result <- struct {
			status  int
			elapsed time.Duration
			err     error
		}{status: resp.StatusCode, elapsed: time.Since(start)}
	}()
	waitFinalizeClockArmed(t, f.clock)

	start := time.Now()
	other, err := f.dispatch("finalize-wait-other")
	otherElapsed := time.Since(start)
	if err != nil || other.Code != http.StatusOK {
		t.Fatalf("other session while gate wait was active: status=%d err=%v", other.Code, err)
	}
	if otherElapsed > time.Second {
		t.Fatalf("other session waited %s behind the gate wait", otherElapsed)
	}

	release()
	select {
	case got := <-result:
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("holder continuation: status=%d err=%v", got.status, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder continuation never returned")
	}
}

// One absolute 5 s budget: a later entrance re-entry cannot turn it into two.
func TestFinalizePendingWaitTimeoutReturnsOne503BudgetHTTP(t *testing.T) {
	f := allocationFallbackFixture(t)
	release := blockCompletionWorker(t, f.d)
	if w, err := f.dispatch("finalize-wait-timeout"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first fallback turn: status=%d err=%v", w.Code, err)
	}
	srv := finalizeWaitHTTPServer(t, f.d, "finalize-wait-timeout", finalizeWaitContinuation)
	f.clock.drainArmed()
	type response struct {
		status int
		body   string
		err    error
	}
	done := make(chan response, 1)
	go func() {
		status, body, _, err := postFinalizeWait(t, srv)
		done <- response{status: status, body: body, err: err}
	}()
	waitFinalizeClockArmed(t, f.clock)
	f.clock.advance(5 * time.Second)
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, "session_finalize_pending") {
			t.Fatalf("expired gate wait = status %d body %s", got.status, got.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gate wait opened a second 5 s window instead of returning 503")
	}
	if f.transport.count("b.invalid") != 1 {
		t.Fatalf("timed-out wait still sent upstream: %v", f.transport.hosts)
	}
	if ready, timeout, cancelled := f.d.TakeFinalizeGateWaits(); ready != 0 || timeout != 1 || cancelled != 0 {
		t.Fatalf("timeout gate window = ready %d timeout %d cancelled %d, want one timeout", ready, timeout, cancelled)
	}
	release()
}

func TestFinalizePendingWaitDrainReturnsWithoutSend(t *testing.T) {
	f := allocationFallbackFixture(t)
	release := blockCompletionWorker(t, f.d)
	if w, err := f.dispatch("finalize-wait-drain"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first fallback turn: status=%d err=%v", w.Code, err)
	}
	drain := make(chan struct{})
	f.d.drainWake = drain
	srv := finalizeWaitHTTPServer(t, f.d, "finalize-wait-drain", finalizeWaitContinuation)
	f.clock.drainArmed()
	type response struct {
		status int
		body   string
		err    error
	}
	done := make(chan response, 1)
	go func() {
		status, body, _, err := postFinalizeWait(t, srv)
		done <- response{status: status, body: body, err: err}
	}()
	waitFinalizeClockArmed(t, f.clock)
	close(drain)
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, "router_draining") {
			t.Fatalf("drained gate wait = status %d body %s", got.status, got.body)
		}
	case <-time.After(time.Second):
		t.Fatal("drain did not interrupt the gate wait")
	}
	if f.transport.count("b.invalid") != 1 {
		t.Fatalf("drained wait still sent upstream: %v", f.transport.hosts)
	}
	if ready, timeout, cancelled := f.d.TakeFinalizeGateWaits(); ready != 0 || timeout != 0 || cancelled != 1 {
		t.Fatalf("drain gate window = ready %d timeout %d cancelled %d, want one cancel", ready, timeout, cancelled)
	}
	release()
}

func TestFinalizePendingWaitDrainBeforeReady(t *testing.T) {
	drain := make(chan struct{})
	// On a slow host the wait can stop more than one finalizePendingWait
	// timer; a second close would panic and take down the whole package.
	closeDrain := sync.OnceFunc(func() { close(drain) })
	var checkingReady atomic.Bool
	f := allocationFallbackFixture(t, func(s *seams) {
		now, after := s.now, s.afterFunc
		s.afterFunc = func(d time.Duration, fn func()) func() {
			stop := after(d, fn)
			return func() {
				stop()
				if d == finalizePendingWait {
					checkingReady.Store(true)
				}
			}
		}
		s.now = func() time.Time {
			// The barrier wake stopped its timer. Close the real drain at
			// the final clock read, after the router's context check.
			if checkingReady.Swap(false) {
				closeDrain()
			}
			return now()
		}
	})
	f.d.drainWake = drain
	release := blockCompletionWorker(t, f.d)
	const id = "finalize-wait-drain-before-ready"
	if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first fallback turn: status=%d err=%v", w.Code, err)
	}
	f.clock.drainArmed()
	done := f.dispatchAsync(context.Background(), id)
	waitFinalizeClockArmed(t, f.clock)
	release()
	select {
	case got := <-done:
		if got.w.Code != http.StatusServiceUnavailable || !strings.Contains(got.w.Body.String(), "router_draining") {
			t.Errorf("drain lost to Ready: status=%d body=%s err=%v", got.w.Code, got.w.Body, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drained admission did not return")
	}
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Errorf("drained admission sent upstream: %v", f.transport.hosts)
	}
	if ready, timeout, cancelled := f.d.TakeFinalizeGateWaits(); ready != 0 || timeout != 0 || cancelled != 1 {
		t.Errorf("gate window = ready %d timeout %d cancelled %d, want one cancel", ready, timeout, cancelled)
	}
}

func TestFinalizePendingWaitClientCancelReturnsWithoutSend(t *testing.T) {
	f := allocationFallbackFixture(t)
	release := blockCompletionWorker(t, f.d)
	if w, err := f.dispatch("finalize-wait-cancel"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first fallback turn: status=%d err=%v", w.Code, err)
	}
	handlerCancel := make(chan context.CancelFunc, 1)
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatchCtx, cancelDispatch := context.WithCancel(r.Context())
		handlerCancel <- cancelDispatch
		_ = f.d.DispatchRequest(dispatchCtx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{"finalize-wait-cancel"}}, finalizeWaitContinuation)
		close(handlerDone)
	}))
	t.Cleanup(srv.Close)
	f.clock.drainArmed()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		result <- err
	}()
	waitFinalizeClockArmed(t, f.clock)
	var cancelDispatch context.CancelFunc
	select {
	case cancelDispatch = <-handlerCancel:
	case <-time.After(time.Second):
		t.Fatal("cancel test handler did not start")
	}
	cancel()
	cancelDispatch()
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("canceled dispatch did not return from the gate wait")
	}
	select {
	case <-result:
		// A canceled request can still observe the dispatcher's refusal (or
		// the server's implicit empty 200) when that write wins the transport
		// race. The no-send and gate-outcome assertions below are the actual
		// contract; requiring a client-side error would only test scheduling.
	case <-time.After(time.Second):
		t.Fatal("client cancellation did not interrupt the gate wait")
	}
	if f.transport.count("b.invalid") != 1 {
		t.Fatalf("cancelled wait still sent upstream: %v", f.transport.hosts)
	}
	if ready, timeout, cancelled := f.d.TakeFinalizeGateWaits(); ready != 0 || timeout != 0 || cancelled != 1 {
		t.Fatalf("cancel gate window = ready %d timeout %d cancelled %d, want one cancel", ready, timeout, cancelled)
	}
	release()
}
