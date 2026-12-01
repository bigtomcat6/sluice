package opendesign

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestManagerConcurrentLifecycle exercises every manager entry point
// concurrently. Assertions stay at the safety level: no panic, no lost writes
// after Close, and all post-Close calls fail. The race detector is the primary
// check.
func TestManagerConcurrentLifecycle(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	h := newManagerHarness(t, clock, upstream, nil)
	id := managerIdentity("opendesign", 0xab, "cfg")

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)

	var writes atomic.Int32
	originalWrite := managerWriteBindings
	managerWriteBindings = func(ctx context.Context, path string, bindings []Binding) (CommitResult, error) {
		writes.Add(1)
		return originalWrite(ctx, path, bindings)
	}
	t.Cleanup(func() { managerWriteBindings = originalWrite })

	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				_, _ = h.manager.Poll(ctx, id, attemptID)
				_, _ = h.manager.Status(ctx, id)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				_, _ = h.manager.Start(ctx, id)
				_, _ = h.manager.Cancel(ctx, id, attemptID)
				_, _ = h.manager.InvalidateBindings(ctx, []string{id.Provider})
			}
		}()
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				_, _ = h.manager.Confirm(ctx, id, attemptID)
				_, _ = h.manager.Remove(ctx, id, quotaTestRevision)
			}
		}()
	}
	wg.Wait()

	beforeClose := writes.Load()
	h.manager.Close()
	if _, err := h.manager.Status(ctx, id); err == nil {
		t.Fatal("Status succeeded after Close")
	}
	if _, err := h.manager.Confirm(ctx, id, attemptID); err == nil {
		t.Fatal("Confirm succeeded after Close")
	}
	if got := writes.Load(); got != beforeClose {
		t.Fatalf("writes after Close = %d, want %d", got, beforeClose)
	}
}
