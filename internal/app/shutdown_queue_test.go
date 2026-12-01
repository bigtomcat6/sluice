package app

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/lifecycle"
)

// TestConcurrencyQueueDrainDecisionWakesQueuedWithoutDispatch is the real
// serveRuntime shutdown regression: 32 requests hold the running slots and one
// waits in the queue. The Core commits its drain decision (Gate phase becomes
// draining) and is paused in afterDrainDecision, before handler beginDrain
// runs. Only then is one running slot released. The queued request must wake
// from the authoritative drain decision, never dispatch upstream, and answer
// 503 router_draining.
func TestConcurrencyQueueDrainDecisionWakesQueuedWithoutDispatch(t *testing.T) {
	committed := make(chan struct{})
	resumeDrain := make(chan struct{})
	releaseActive := make(chan struct{})
	var resumeOnce, releaseOnce sync.Once
	f := startLifecycleCore(t, lifecycleCoreOptions{afterDrainDecision: func() {
		close(committed)
		<-resumeDrain
	}})
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: 8 * time.Second}
	var requests sync.WaitGroup
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseActive) })
		resumeOnce.Do(func() { close(resumeDrain) })
		requests.Wait()
		transport.CloseIdleConnections()
	})
	f.rt.set(func(req *http.Request, n int) (*http.Response, error) {
		if n <= gateway.MaxConcurrentRequests {
			select {
			case <-releaseActive:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return hotResponse(200, hotOK), nil
	})
	request := func() (int, error) {
		resp, err := postChatWithClient(client, f.dataAddr, string(f.data))
		if err != nil {
			return 0, err
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode, err
	}
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		requests.Add(1)
		go func() { defer requests.Done(); _, _ = request() }()
	}
	waitAdmission(t, "all running slots", func() bool { return f.rt.callCount() == gateway.MaxConcurrentRequests })
	queuedResult := make(chan int, 1)
	requests.Add(1)
	go func() {
		defer requests.Done()
		status, err := request()
		if err != nil {
			status = -1
		}
		queuedResult <- status
	}()
	waitAdmission(t, "queued business admission", func() bool { return f.lifecycle().ActiveRequests == gateway.MaxConcurrentRequests+1 })
	select {
	case status := <-queuedResult:
		t.Fatalf("queued request returned before drain/release: %d", status)
	case <-time.After(50 * time.Millisecond):
	}
	f.cancel() // The real serveRuntime shutdown path, not direct handler mutation.
	select {
	case <-committed:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not commit its drain decision")
	}
	if phase := f.lifecycle().Phase; phase != lifecycle.PhaseDraining {
		t.Fatalf("phase=%s, want draining", phase)
	}
	releaseOnce.Do(func() { close(releaseActive) })
	select {
	case status := <-queuedResult:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("queued request dispatched after committed drain: status=%d calls=%d, want 503 and %d upstream calls", status, f.rt.callCount(), gateway.MaxConcurrentRequests)
		}
		if calls := f.rt.callCount(); calls != gateway.MaxConcurrentRequests {
			t.Fatalf("queued request reached upstream during committed drain: calls=%d, want %d", calls, gateway.MaxConcurrentRequests)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("queued request failed to wake during committed drain: %v", context.DeadlineExceeded)
	}
	// The queued request has left admission bookkeeping: the 33rd lease is gone,
	// so only the (possibly already finished) 32 running requests may remain.
	if active := f.lifecycle().ActiveRequests; active > gateway.MaxConcurrentRequests {
		t.Fatalf("queued request lease was not refunded: active=%d", active)
	}
}
