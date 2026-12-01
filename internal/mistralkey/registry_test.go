package mistralkey

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not settle")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestEnsureCoalescesConcurrentLookups(t *testing.T) {
	r := newRegistry()
	key := "synthetic-concurrent-key"
	digest := sha256.Sum256([]byte(key))
	var calls atomic.Int32
	release := make(chan struct{})
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		<-release
		return "CHAT", nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Ensure(context.Background(), key)
		}()
	}
	// Every caller joins the same flight before the lookup is released, so the
	// test proves real overlap instead of racing a short lookup.
	waitFor(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		f := r.flights[digest]
		return f != nil && f.waiters == 8
	})
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("whoami calls = %d, want 1", calls.Load())
	}
	if got := r.Kind(key); got != Chat {
		t.Fatalf("kind = %q, want %q", got, Chat)
	}
}

func TestEnsureCallerCancellationLeavesSharedLookupRunning(t *testing.T) {
	r := newRegistry()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		close(started)
		<-release
		return Chat, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Ensure(context.Background(), "synthetic-shared-key")
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Ensure(ctx, "synthetic-shared-key")
	close(release)
	<-done
	if calls.Load() != 1 || r.Kind("synthetic-shared-key") != Chat {
		t.Fatalf("calls=%d kind=%q", calls.Load(), r.Kind("synthetic-shared-key"))
	}
}

func TestEnsureFailureBacksOffTenMinutes(t *testing.T) {
	r := newRegistry()
	now := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return now }
	var calls atomic.Int32
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		return "", errors.New("synthetic-lookup-failure")
	}
	key := "synthetic-failing-key"
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 || r.Kind(key) != "" {
		t.Fatalf("first lookup calls=%d kind=%q", calls.Load(), r.Kind(key))
	}
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 {
		t.Fatalf("backoff did not suppress a second lookup: %d", calls.Load())
	}
	now = now.Add(10 * time.Minute)
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		return API, nil
	}
	r.Ensure(context.Background(), key)
	if calls.Load() != 2 || r.Kind(key) != API {
		t.Fatalf("after backoff calls=%d kind=%q", calls.Load(), r.Kind(key))
	}
}

func TestEnsureTimeoutLeavesKindUnknownAndBacksOff(t *testing.T) {
	r := newRegistry()
	r.timeout = 20 * time.Millisecond
	var calls atomic.Int32
	r.lookup = func(ctx context.Context, _ string) (string, error) {
		calls.Add(1)
		<-ctx.Done()
		return "", ctx.Err()
	}
	key := "synthetic-timeout-key"
	start := time.Now()
	r.Ensure(context.Background(), key)
	if elapsed := time.Since(start); elapsed < 10*time.Millisecond || elapsed > time.Second {
		t.Fatalf("Ensure returned after %s, want the injected bound", elapsed)
	}
	if calls.Load() != 1 || r.Kind(key) != "" {
		t.Fatalf("timeout calls=%d kind=%q", calls.Load(), r.Kind(key))
	}
	waitFor(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.flights) == 0
	})
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 {
		t.Fatalf("timeout did not back off: calls=%d", calls.Load())
	}
}

// TestEnsureLateSuccessStaysUnknownAndBacksOff pins the flight deadline: a
// lookup that ignores its expired context and reports CHAT later must not enter
// the cache after the waiting caller already returned unknown.
func TestEnsureLateSuccessStaysUnknownAndBacksOff(t *testing.T) {
	r := newRegistry()
	r.timeout = 20 * time.Millisecond
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-release
		return Chat, nil
	}
	key := "synthetic-late-success-key"
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Ensure(context.Background(), key)
	}()
	<-started
	<-done
	// The caller has already timed out; this late answer arrives after the
	// flight's single deadline and must be rejected like an error.
	close(release)
	waitFor(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.flights) == 0
	})
	if got := r.Kind(key); got != "" {
		t.Fatalf("late success entered the cache: kind=%q", got)
	}
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 {
		t.Fatalf("late success did not back off: calls=%d", calls.Load())
	}
}

// pendingDeadlineContext models a deadline whose cancellation has not been
// delivered yet, without relying on when the runtime schedules a timer.
type pendingDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c pendingDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestResolveExpiredDeadlineBeforeCancellation(t *testing.T) {
	r := newRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	const key = "synthetic-expired-deadline-key"
	digest := sha256.Sum256([]byte(key))
	ctx := pendingDeadlineContext{Context: context.Background(), deadline: now.Add(-time.Second)}
	wait := &flight{done: make(chan struct{}), ctx: ctx, cancel: func() {}}
	r.flights[digest] = wait
	r.resolve(digest, key, wait, func(context.Context, string) (string, error) { return "CHAT", nil })
	if got := r.Kind(key); got != "" {
		t.Fatalf("expired lookup published kind %q before cancellation arrived", got)
	}
	if retry := r.retryAt[digest]; !retry.Equal(now.Add(failureBackoff)) {
		t.Fatalf("retry = %v, want ten minutes of backoff", retry)
	}
}

func TestEnsureAlreadyCancelledDoesNotStartLookup(t *testing.T) {
	r := newRegistry()
	var calls atomic.Int32
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		return Chat, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Ensure(ctx, "synthetic-cancelled-key")
	if calls.Load() != 0 || r.Kind("synthetic-cancelled-key") != "" {
		t.Fatalf("cancelled Ensure calls=%d kind=%q", calls.Load(), r.Kind("synthetic-cancelled-key"))
	}
}

func TestEnsureUppercaseKindIsLowercased(t *testing.T) {
	r := newRegistry()
	r.lookup = func(context.Context, string) (string, error) { return " CHAT ", nil }
	r.Ensure(context.Background(), "synthetic-uppercase-key")
	if got := r.Kind("synthetic-uppercase-key"); got != Chat {
		t.Fatalf("kind = %q, want %q", got, Chat)
	}
}

func TestRememberWinsOverInFlightLookup(t *testing.T) {
	r := newRegistry()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	r.lookup = func(context.Context, string) (string, error) {
		calls.Add(1)
		close(started)
		<-release
		return Chat, nil
	}
	key := "synthetic-registration-key"
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Ensure(context.Background(), key)
	}()
	<-started
	// The quota reader's successful whoami is authoritative and may land while
	// the registry's own duplicate lookup is still queued.
	r.Remember(key, "API")
	close(release)
	<-done
	if got := r.Kind(key); got != API {
		t.Fatalf("kind = %q, want the registered %q", got, API)
	}
	if calls.Load() != 1 {
		t.Fatalf("lookup calls = %d, want 1", calls.Load())
	}
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 {
		t.Fatalf("known kind performed another lookup: %d", calls.Load())
	}
}

func TestEnsureWithoutLookupDoesNotBackOff(t *testing.T) {
	r := newRegistry()
	key := "synthetic-unwired-key"
	r.Ensure(context.Background(), key)
	if r.Kind(key) != "" {
		t.Fatalf("unwired kind = %q", r.Kind(key))
	}
	var calls atomic.Int32
	r.SetLookup(func(context.Context, string) (string, error) {
		calls.Add(1)
		return API, nil
	})
	r.Ensure(context.Background(), key)
	if calls.Load() != 1 || r.Kind(key) != API {
		t.Fatalf("wired calls=%d kind=%q", calls.Load(), r.Kind(key))
	}
}

func TestRememberIgnoresUnknownKinds(t *testing.T) {
	r := newRegistry()
	r.Remember("synthetic-ignored-key", "unknown")
	if r.Kind("synthetic-ignored-key") != "" {
		t.Fatal("unknown kind was remembered")
	}
	r.Remember("synthetic-ignored-key", "API")
	r.Remember("synthetic-ignored-key", "not-a-kind")
	if got := r.Kind("synthetic-ignored-key"); got != API {
		t.Fatalf("kind = %q, want the earlier %q", got, API)
	}
}
