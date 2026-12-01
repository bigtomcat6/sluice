package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Real dispatch/relay/queue completions run seq2 before seq1, not a mocked End.
func TestCompletedSeqDispatchBarriers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var releaseOnce, joinOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var calls atomic.Int32
	templates := hotCatalog()
	for i := range templates {
		templates[i].BaseURL = "http://127.0.0.1:1/v1"
	}
	d, st, q, _, _ := hotHarnessCatalogRT(t, seams{roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "127.0.0.1:1" {
			return nil, errors.New("public transport forbidden")
		}
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return hotResponse(503, ""), nil
		}
		return hotResponse(200, hotOK), nil
	})}, templates)
	go func() { done <- hotDispatch(d, httptest.NewRecorder(), hotBody) }()
	var oldErr error
	join := func() {
		joinOnce.Do(func() {
			unblock()
			select {
			case oldErr = <-done:
			case <-ctx.Done():
				t.Error("old dispatch did not join")
			}
		})
	}
	defer join()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("old dispatch barrier not reached")
	}
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	if got := d.router.FinishingSessions("deepseek", "b"); got["a"] != 1 {
		t.Fatal("new binding hid frozen A inflight", got)
	}
	join()
	if oldErr == nil {
		t.Fatal("old upstream failure not relayed")
	}
	obs := d.router.Observations()[0]
	if obs.CompletedSeq != 2 || obs.ResultAccount != "b" || obs.Failed || obs.FinishReason == nil || *obs.FinishReason != "stop" || obs.Inflight != 0 {
		t.Fatal("late A failure overwrote B result", obs)
	}
	if _, err := d.router.Pin(ctx, "deepseek", "a", ""); err != nil {
		t.Fatal(err)
	}
	if err := hotDispatch(d, httptest.NewRecorder(), continuationBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	a, b, cont := hotRecord(t, st, 1), hotRecord(t, st, 2), hotRecord(t, st, 3)
	if a.ProviderID != "a" || a.UpstreamStatus == nil || *a.UpstreamStatus != 503 || b.ProviderID != "b" || cont.ProviderID != "b" || cont.Decision != "turn_continuation" || calls.Load() != 3 {
		t.Fatal("late completion changed SQL decision or retried")
	}
}
