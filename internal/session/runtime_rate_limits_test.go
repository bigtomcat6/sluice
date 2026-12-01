package session

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/ratelimit"
)

func TestRateLimitRuntimeOnce(t *testing.T) {
	r := NewRuntime(nil)
	var calls atomic.Int32
	factory := func() (*ratelimit.Store, error) {
		calls.Add(1)
		return ratelimit.NewStore()
	}
	const workers = 16
	results := make([]*ratelimit.Store, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index] = r.rateLimitsWith(factory)
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("factory calls = %d, want 1", calls.Load())
	}
	for _, store := range results {
		if store == nil || store != results[0] {
			t.Fatal("accessor returned different stores")
		}
	}
	r.DecisionRW.RLock()
	done := make(chan *ratelimit.Store, 1)
	go func() { done <- r.rateLimitsWith(factory) }()
	select {
	case store := <-done:
		if store != results[0] {
			t.Fatal("nested accessor replaced the store")
		}
	case <-time.After(time.Second):
		t.Fatal("accessor blocked while DecisionRW was held")
	}
	r.DecisionRW.RUnlock()
}

func TestRateLimitRuntimeInitFailure(t *testing.T) {
	r := NewRuntime(hotView(t, hotInput()))
	var calls atomic.Int32
	factory := func() (*ratelimit.Store, error) {
		calls.Add(1)
		return nil, errors.New("synthetic init failure")
	}
	if store := r.rateLimitsWith(factory); store != nil {
		t.Fatal("failed factory produced a store")
	}
	if store := r.rateLimitsWith(factory); store != nil {
		t.Fatal("failed initialization was retried into a store")
	}
	if calls.Load() != 1 {
		t.Fatalf("factory calls = %d, want 1", calls.Load())
	}
	next := hotViewRevision(t, hotInput(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	r.MutationMu.Lock()
	r.publishCandidate(next)
	r.MutationMu.Unlock()
	if r.Load() != next {
		t.Fatal("runtime publication stopped after observation init failure")
	}
}

func TestRateLimitRuntimePublication(t *testing.T) {
	oldView := hotViewRevision(t, hotInput(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	newView := hotViewRevision(t, hotInput(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	r := NewRuntime(oldView)
	store := r.RateLimits()
	if store == nil || r.RateLimits() != store {
		t.Fatal("accessor did not retain one store")
	}
	now := time.Date(2026, 11, 14, 16, 0, 0, 0, time.UTC)
	req := rateLimitRuntimeRequest(t)
	oldTarget := ratelimit.Target{Revision: oldView.Revision(), ProviderID: "a", UpstreamModel: "wire"}
	handle := store.Prepare(oldTarget, req)
	store.Observe(handle, ratelimit.Observation{ObservedAt: now, Requests: ratelimit.Window{ResetAt: now.Add(time.Minute)}})
	if _, ok := store.Snapshot(oldTarget, req, now); !ok {
		t.Fatal("old revision was not observable before publication")
	}
	r.MutationMu.Lock()
	r.publishCandidate(newView)
	r.MutationMu.Unlock()
	if r.RateLimits() != store {
		t.Fatal("publication rebuilt the observation store")
	}
	newTarget := ratelimit.Target{Revision: newView.Revision(), ProviderID: "a", UpstreamModel: "wire"}
	if _, ok := store.Snapshot(newTarget, req, now); ok {
		t.Fatal("new revision inherited an old observation")
	}
	store.Observe(handle, ratelimit.Observation{ObservedAt: now, Requests: ratelimit.Window{ResetAt: now.Add(time.Minute)}})
	if _, ok := store.Snapshot(newTarget, req, now); ok {
		t.Fatal("old handle filled the new revision")
	}
}

func rateLimitRuntimeRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer synthetic")
	return req
}
