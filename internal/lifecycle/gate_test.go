package lifecycle_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

// testClock is a deterministic monotonic source. It never changes the system
// clock; advancing it preserves the time.Time monotonic reading for real-time
// based values.
type testClock struct {
	mu  sync.Mutex
	now time.Time
	loc *time.Location
}

func newTestClock() *testClock {
	return &testClock{now: time.Now(), loc: time.UTC}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.In(c.loc)
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *testClock) SetLocation(loc *time.Location) {
	c.mu.Lock()
	c.loc = loc
	c.mu.Unlock()
}

func operationID(last byte) lifecycle.OperationID {
	return lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + string(last))
}

func stopRequest(last byte) lifecycle.StopIfIdleRequest {
	return lifecycle.StopIfIdleRequest{
		OperationID:       operationID(last),
		MinIdleSeconds:    30,
		LaunchFingerprint: "sha256:launch",
	}
}

func newRunningGate(clock *testClock) *lifecycle.Gate {
	return lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
}

func TestIdleRequiresThirtyContinuousSeconds(t *testing.T) {
	clock := newTestClock()
	g := newRunningGate(clock)
	lease, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Snapshot().ActiveRequests; got != 1 {
		t.Fatalf("active requests = %d, want 1", got)
	}
	clock.Advance(31 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("active request stopped: %v", err)
	}
	lease.End()
	lease.End() // idempotent End must not decrement twice
	if got := g.Snapshot().ActiveRequests; got != 0 {
		t.Fatalf("active requests after End = %d, want 0", got)
	}
	clock.Advance(29 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("idle too short: %v", err)
	}
	clock.Advance(time.Second)
	result, err := g.TryStopIfIdle(stopRequest('a'))
	if err != nil {
		t.Fatalf("thirty continuous seconds did not become idle: %v", err)
	}
	if result.State != lifecycle.StopStateSubmitted || result.OperationID != operationID('a') {
		t.Fatalf("unexpected stop result: %+v", result)
	}
	if g.Ready() {
		t.Fatal("a committed stop left admission ready")
	}
	if got := g.Phase(); got != lifecycle.PhaseDraining {
		t.Fatalf("phase = %q, want draining", got)
	}
	view := g.Snapshot()
	if view.Phase != lifecycle.PhaseDraining || view.OperationID == nil || *view.OperationID != operationID('a') {
		t.Fatalf("stop was not projected: %+v", view)
	}

	// The same operation is idempotent; a different operation is a conflict.
	if repeated, err := g.TryStopIfIdle(stopRequest('a')); err != nil || repeated.State != lifecycle.StopStateSubmitted {
		t.Fatalf("same operation was not idempotent: %+v %v", repeated, err)
	}
	if _, err := g.TryStopIfIdle(stopRequest('b')); !errors.Is(err, lifecycle.ErrStopConflict) {
		t.Fatalf("different stop operation was accepted: %v", err)
	}
	mismatched := stopRequest('c')
	mismatched.LaunchFingerprint = "sha256:other"
	if _, err := g.TryStopIfIdle(mismatched); !errors.Is(err, lifecycle.ErrStopConflict) {
		t.Fatalf("different launch binding was accepted: %v", err)
	}
	if _, err := g.Enter(lifecycle.Data); err == nil {
		t.Fatal("request admitted after the stop committed")
	}
}

func TestIdleIncludesMutationsAndPersistence(t *testing.T) {
	clock := newTestClock()
	var persistMu sync.Mutex
	persist := lifecycle.PersistenceState{}
	g := lifecycle.NewGate(clock.Now, func() lifecycle.PersistenceState {
		persistMu.Lock()
		defer persistMu.Unlock()
		return persist
	}, lifecycle.Startup{LaunchFingerprint: "sha256:launch"})
	lease, err := g.Enter(lifecycle.Mutation)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(31 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("active mutation stopped: %v", err)
	}
	lease.End()
	if view := g.Snapshot(); view.ActiveMutations != 0 {
		t.Fatalf("active mutations = %d, want 0", view.ActiveMutations)
	}
	clock.Advance(29 * time.Second)

	persistMu.Lock()
	persist.Pending = 1
	persistMu.Unlock()
	clock.Advance(time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("queued or executing completion writes were ignored: %v", err)
	}
	persistMu.Lock()
	persist.Pending = 0
	persist.Degraded = true
	persistMu.Unlock()
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("degraded persistence was ignored: %v", err)
	}
	persistMu.Lock()
	persist.Degraded = false
	persistMu.Unlock()
	if _, err := g.TryStopIfIdle(stopRequest('a')); err != nil {
		t.Fatalf("clean idle state still refused: %v", err)
	}
}

func TestGateLeaseIdentityAndProjection(t *testing.T) {
	clock := newTestClock()
	g := newRunningGate(clock)
	if _, err := g.Enter(lifecycle.ActivityKind("unknown")); !errors.Is(err, lifecycle.ErrInvalidActivity) {
		t.Fatalf("unknown activity kind accepted: %v", err)
	}
	first, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	first.End()
	first.End()
	if view := g.Snapshot(); view.ActiveRequests != 1 {
		t.Fatalf("double End decremented twice: %+v", view)
	}
	second.End()
	clock.Advance(10 * time.Second)
	// Read-only projection is not activity and must not reset the timer.
	for i := 0; i < 50; i++ {
		if !g.Ready() || g.Phase() != lifecycle.PhaseRunning {
			t.Fatal("read-only projection changed readiness")
		}
		if view := g.Snapshot(); view.IdleMS != 10000 {
			t.Fatalf("idle shown as %dms, want 10000ms", view.IdleMS)
		}
	}
	clock.Advance(20 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); err != nil {
		t.Fatalf("read-only projection reset idle: %v", err)
	}
}

func TestIdleIgnoresWallClockDisplayAdjustment(t *testing.T) {
	clock := newTestClock()
	g := newRunningGate(clock)
	clock.Advance(29 * time.Second)
	// A wall-clock/zone correction changes only the displayed wall value; the
	// monotonic instant, and therefore the continuous idle interval, is
	// unchanged.
	clock.SetLocation(time.FixedZone("corrected", 14*60*60))
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("wall correction produced early idle: %v", err)
	}
	clock.Advance(time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); err != nil {
		t.Fatalf("monotonic idle interval was lost after wall correction: %v", err)
	}
}

func TestIdleAdmissionRace(t *testing.T) {
	for i := 0; i < 500; i++ {
		clock := newTestClock()
		g := newRunningGate(clock)
		clock.Advance(30 * time.Second)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var lease *lifecycle.Lease
		var enterErr, stopErr error
		var result lifecycle.StopResult
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			lease, enterErr = g.Enter(lifecycle.Data)
		}()
		go func() {
			defer wg.Done()
			<-start
			result, stopErr = g.TryStopIfIdle(stopRequest('a'))
		}()
		close(start)
		wg.Wait()
		if (enterErr == nil) == (stopErr == nil) {
			t.Fatalf("iteration %d: admission and stop both %v", i, []error{enterErr, stopErr})
		}
		if enterErr == nil {
			if !errors.Is(stopErr, lifecycle.ErrNotIdle) {
				t.Fatalf("iteration %d: request-first stop error = %v", i, stopErr)
			}
			if g.Phase() != lifecycle.PhaseRunning {
				t.Fatalf("iteration %d: request-first stop changed phase", i)
			}
			lease.End()
			continue
		}
		if stopErr != nil || result.State != lifecycle.StopStateSubmitted {
			t.Fatalf("iteration %d: stop-first state = %+v %v", i, result, stopErr)
		}
		if g.Ready() || g.Phase() != lifecycle.PhaseDraining {
			t.Fatalf("iteration %d: stop-first did not close admission", i)
		}
		if !errors.Is(enterErr, lifecycle.ErrNotReady) {
			t.Fatalf("iteration %d: stop-first enter error = %v", i, enterErr)
		}
	}
}

func TestGateActivationBinding(t *testing.T) {
	clock := newTestClock()
	binding := operationID('d')
	g := lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{AwaitActivation: binding, LaunchFingerprint: "sha256:launch"})
	if g.Ready() || g.Phase() != lifecycle.PhaseAwaitingActivation {
		t.Fatalf("candidate admitted before activation: ready=%t phase=%q", g.Ready(), g.Phase())
	}
	if _, err := g.Enter(lifecycle.Data); !errors.Is(err, lifecycle.ErrNotReady) {
		t.Fatalf("data admitted before activation: %v", err)
	}
	if _, err := g.TryStopIfIdle(stopRequest('a')); !errors.Is(err, lifecycle.ErrNotReady) {
		t.Fatalf("idle stop accepted before activation: %v", err)
	}
	view := g.Snapshot()
	if view.OperationID == nil || *view.OperationID != binding || view.ActivatedOperationID != nil {
		t.Fatalf("activation binding not projected: %+v", view)
	}
	if err := g.Activate(operationID('e')); !errors.Is(err, lifecycle.ErrActivationConflict) {
		t.Fatalf("wrong activation id accepted: %v", err)
	}
	if err := g.Activate(binding); err != nil {
		t.Fatal(err)
	}
	if !g.Ready() || g.Phase() != lifecycle.PhaseRunning {
		t.Fatalf("activation did not open admission: ready=%t phase=%q", g.Ready(), g.Phase())
	}
	view = g.Snapshot()
	if view.OperationID != nil || view.ActivatedOperationID == nil || *view.ActivatedOperationID != binding {
		t.Fatalf("activated operation not projected: %+v", view)
	}
	if err := g.Activate(binding); err != nil {
		t.Fatalf("same activation id was not idempotent: %v", err)
	}
	if err := g.Activate(operationID('f')); !errors.Is(err, lifecycle.ErrActivationConflict) {
		t.Fatalf("different activation id accepted: %v", err)
	}
	lease, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
	clock.Advance(30 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); err != nil {
		t.Fatalf("activated idle interval did not start at activation: %v", err)
	}
}
