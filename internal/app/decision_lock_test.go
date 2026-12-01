package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/gateway"
)

// TestDecisionLockNotHeldDuringNetwork proves the decision read lock and the
// mutation mutex are released before the upstream call: a stalled RoundTrip
// neither holds the decision lock nor blocks an allowed mutation, and the
// frozen selection carries the View revision observed at decision time. The
// transport is an owned in-process stub; no public network is touched.
func TestDecisionLockNotHeldDuringNetwork(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	transport := hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		once.Do(func() { close(entered) })
		<-release
		return hotResponse(200, hotOK), nil
	})
	d, _, _, _, runtime := hotHarnessRT(t, seams{roundTrip: transport})

	request, err := gateway.ValidateRequest(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if sel.ViewRevision != runtime.Load().Revision() {
		t.Fatalf("decision revision %q != view %q", sel.ViewRevision, runtime.Load().Revision())
	}
	d.router.End(sel, time.Now(), nil, false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- d.DispatchRequest(ctx, httptest.NewRecorder(), hotRC, http.Header{"X-Session-Id": {"lock-session"}}, hotBody)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("dispatch never reached the upstream")
	}

	if !runtime.DecisionRW.TryLock() {
		t.Fatal("decision lock is held across the network call")
	}
	runtime.DecisionRW.Unlock()
	switchDone := make(chan error, 1)
	go func() {
		_, err := d.router.Pin(ctx, "deepseek", "b", "")
		switchDone <- err
	}()
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatalf("switch during a stalled network call: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mutation blocked by the stalled network call")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("stalled dispatch did not finish: %v", err)
	}
}
