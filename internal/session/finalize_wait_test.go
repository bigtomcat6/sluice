package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/store"
)

func pendingWaitFixture(t *testing.T) (*configHarness, *RequestSelection, *PendingFinalization) {
	t.Helper()
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	f, _ := failoverTerminal(t, h, sel, "b")
	if _, err := h.db.Exec(`CREATE TRIGGER fail_wait_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.db.Exec(`DROP TRIGGER IF EXISTS fail_wait_terminal`) })
	pending, err := h.r.FinalizeFailover(context.Background(), sel, f, nil)
	if err == nil || pending == nil {
		t.Fatalf("failed terminal write did not retain a pending barrier: pending=%v err=%v", pending, err)
	}
	h.r.End(sel, h.now, nil, true)
	return h, sel, pending
}

// Direct session callers have no production budget marker. They must keep the
// existing immediate refusal even while a barrier is live.
func TestWaitFinalizePendingRequiresProductionBudget(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)

	started := time.Now()
	outcome, err := h.r.WaitFinalizePending(context.Background(), "build", sel.SessionHMAC)
	if err != nil || outcome != FinalizeWaitNotRequested {
		t.Fatalf("direct wait = outcome %v err %v", outcome, err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("direct wait blocked for %s without a budget marker", elapsed)
	}
	if _, _, err := h.r.Begin(context.Background(), "build", sel.SessionHMAC, hotRequest(t, "assistant"), h.now); err == nil {
		t.Fatal("direct Begin ignored the pending barrier")
	} else {
		var sessionErr *Error
		if !errors.As(err, &sessionErr) || sessionErr.Code != CodeFinalizePending {
			t.Fatalf("direct Begin error = %v", err)
		}
	}
}

// The waiter must wake on the exact pending removal and must not hold the
// decision authority or the per-session mutex while it blocks.
func TestWaitFinalizePendingWakesWithoutHoldingDecisionOrSessionLocks(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	state := h.r.sessionState(sel.SessionHMAC, "build")
	if state == nil {
		t.Fatal("pending barrier has no turn state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithFinalizeWaitDeadline(ctx, h.now.Add(5*time.Second))
	type waitResult struct {
		outcome FinalizeWaitOutcome
		err     error
	}
	done := make(chan waitResult, 1)
	go func() {
		outcome, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
		done <- waitResult{outcome: outcome, err: err}
	}()
	// The wake channel is already published by markPending; give the waiter a
	// chance to enter its lock-free select before proving the locks are free.
	time.Sleep(20 * time.Millisecond)
	select {
	case got := <-done:
		t.Fatalf("wait returned while the barrier was still pending: %+v", got)
	default:
	}

	stateLocked := make(chan struct{})
	go func() {
		state.mu.Lock()
		close(stateLocked)
		state.mu.Unlock()
	}()
	select {
	case <-stateLocked:
	case <-time.After(time.Second):
		t.Fatal("gate wait held the per-session mutex")
	}
	decisionLocked := make(chan struct{})
	go func() {
		h.r.runtime.DecisionRW.RLock()
		close(decisionLocked)
		h.r.runtime.DecisionRW.RUnlock()
	}()
	select {
	case <-decisionLocked:
	case <-time.After(time.Second):
		t.Fatal("gate wait held the decision authority")
	}
	mapLocked := make(chan struct{})
	go func() {
		h.r.mapMu.Lock()
		close(mapLocked)
		h.r.mapMu.Unlock()
	}()
	select {
	case <-mapLocked:
	case <-time.After(time.Second):
		t.Fatal("gate wait held the session registry lock")
	}

	if _, err := h.db.Exec(`DROP TRIGGER fail_wait_terminal`); err != nil {
		t.Fatal(err)
	}
	if err := h.r.RetryFinalizeFailover(context.Background(), pending); err != nil {
		t.Fatalf("settle pending barrier: %v", err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.outcome != FinalizeWaitReady {
			t.Fatalf("woken wait = outcome %v err %v", got.outcome, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait did not wake when the barrier cleared")
	}
}

func TestWaitFinalizePendingUsesOneAbsoluteDeadline(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)
	deadline := h.now.Add(20 * time.Millisecond)
	ctx := WithFinalizeWaitDeadline(context.Background(), deadline)

	started := time.Now()
	outcome, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
	if err != nil || outcome != FinalizeWaitTimeout {
		t.Fatalf("timeout wait = outcome %v err %v", outcome, err)
	}
	if elapsed := time.Since(started); elapsed < 15*time.Millisecond || elapsed > time.Second {
		t.Fatalf("timeout wait elapsed %s, want the remaining absolute deadline", elapsed)
	}

	// Re-entering the same entrance cannot open a second window: this request's
	// one waiter budget is consumed, so the original check remains the authority.
	started = time.Now()
	outcome, err = h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
	if err != nil || outcome != FinalizeWaitNotRequested {
		t.Fatalf("second wait = outcome %v err %v", outcome, err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("second wait extended the spent budget by %s", elapsed)
	}
}

func TestWaitFinalizePendingCancelsWithContext(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithFinalizeWaitDeadline(ctx, h.now.Add(5*time.Second))
	done := make(chan error, 1)
	go func() {
		_, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait did not observe cancellation")
	}
}

type finalizeWaitResult struct {
	outcome FinalizeWaitOutcome
	err     error
}

func waitFinalizeBudgetUsed(t *testing.T, ctx context.Context) {
	t.Helper()
	budget, ok := ctx.Value(finalizeWaitDeadlineKey{}).(*finalizeWaitBudget)
	if !ok || budget == nil {
		t.Fatal("test context has no finalize wait budget")
	}
	deadline := time.Now().Add(time.Second)
	for !budget.used.Load() {
		if time.Now().After(deadline) {
			t.Fatal("waiter never consumed its one finalize wait budget")
		}
		time.Sleep(time.Millisecond)
	}
}

// A legacy SQLite admission can hold state.mu across store IO. The wake
// publication must be readable without that lock, otherwise a cleared barrier
// can leave the waiter behind the store for the whole write.
func TestWaitFinalizePendingDoesNotReacquireAdmissionLockOnWake(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)
	state := h.r.sessionState(sel.SessionHMAC, "build")
	if state == nil {
		t.Fatal("pending barrier has no turn state")
	}
	ctx := WithFinalizeWaitDeadline(context.Background(), h.now.Add(5*time.Second))
	done := make(chan finalizeWaitResult, 1)
	go func() {
		outcome, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
		done <- finalizeWaitResult{outcome: outcome, err: err}
	}()
	waitFinalizeBudgetUsed(t, ctx)

	state.mu.Lock()
	state.removePendingLocked(pending.RequestID())
	select {
	case got := <-done:
		state.mu.Unlock()
		if got.err != nil || got.outcome != FinalizeWaitReady {
			t.Fatalf("lock-free wake = outcome %v err %v", got.outcome, got.err)
		}
	case <-time.After(250 * time.Millisecond):
		state.mu.Unlock()
		t.Fatal("cleared barrier waited for the session admission lock")
	}
}

// If the process only gets to finish the waiter after cancellation, the wait
// must not turn the already-cleared barrier into Ready. The old path woke on
// the channel, blocked on state.mu, and then skipped the context check.
func TestWaitFinalizePendingDoesNotReportReadyAfterCancelDuringAdmissionLock(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)
	state := h.r.sessionState(sel.SessionHMAC, "build")
	if state == nil {
		t.Fatal("pending barrier has no turn state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithFinalizeWaitDeadline(ctx, h.now.Add(5*time.Second))
	done := make(chan finalizeWaitResult, 1)
	go func() {
		outcome, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
		done <- finalizeWaitResult{outcome: outcome, err: err}
	}()
	waitFinalizeBudgetUsed(t, ctx)

	state.mu.Lock()
	state.removePendingLocked(pending.RequestID())
	select {
	case got := <-done:
		// The lock-free implementation may legitimately finish before this
		// test cancels; that is not a Ready after cancellation.
		state.mu.Unlock()
		if got.err != nil || got.outcome != FinalizeWaitReady {
			t.Fatalf("pre-cancel wake = outcome %v err %v", got.outcome, got.err)
		}
		return
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	state.mu.Unlock()
	got := <-done
	if got.outcome == FinalizeWaitReady {
		t.Fatal("cleared barrier reported Ready after the request was cancelled")
	}
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled wake error = %v", got.err)
	}
}

// The same stale-ready path must not outlive the one absolute deadline when a
// slow admission lock delays the post-wake check.
func TestWaitFinalizePendingDoesNotReportReadyAfterDeadlineDuringAdmissionLock(t *testing.T) {
	h, sel, pending := pendingWaitFixture(t)
	defer h.r.clearPending(pending)
	state := h.r.sessionState(sel.SessionHMAC, "build")
	if state == nil {
		t.Fatal("pending barrier has no turn state")
	}
	base := h.now
	var offset atomic.Int64
	originalNow := h.r.now
	h.r.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { h.r.now = originalNow })
	ctx := WithFinalizeWaitDeadline(context.Background(), base.Add(5*time.Second))
	done := make(chan finalizeWaitResult, 1)
	go func() {
		outcome, err := h.r.WaitFinalizePending(ctx, "build", sel.SessionHMAC)
		done <- finalizeWaitResult{outcome: outcome, err: err}
	}()
	waitFinalizeBudgetUsed(t, ctx)

	state.mu.Lock()
	state.removePendingLocked(pending.RequestID())
	select {
	case got := <-done:
		// A lock-free finish before the virtual deadline is a valid Ready.
		state.mu.Unlock()
		if got.err != nil || got.outcome != FinalizeWaitReady {
			t.Fatalf("pre-deadline wake = outcome %v err %v", got.outcome, got.err)
		}
		return
	case <-time.After(50 * time.Millisecond):
	}
	offset.Store(int64(time.Minute))
	state.mu.Unlock()
	got := <-done
	if got.outcome != FinalizeWaitTimeout {
		t.Fatalf("deadline recheck after lock wait = outcome %v err %v; want timeout", got.outcome, got.err)
	}
}

// The per-session wake is an event, not a poll: adders keep the current channel
// open, each remover closes it and installs a fresh open channel while barriers
// remain, and the last remover leaves none for the next barrier.
func TestTurnStatePendingWakeClosesOnEveryRemoval(t *testing.T) {
	h := &Router{}
	state := &turnState{}
	job := func(id string) *PendingFinalization {
		return &PendingFinalization{final: store.FailoverFinalization{Completion: store.Completion{RequestID: id}}, state: state}
	}
	first, second, third := job("1"), job("2"), job("3")
	h.markPending(first)
	wake := state.pendingWake
	if wake == nil {
		t.Fatal("first pending did not publish a wake channel")
	}
	h.markPending(second)
	if state.pendingWake != wake {
		t.Fatal("second pending replaced an open wake channel")
	}
	h.clearPending(first)
	select {
	case <-wake:
	default:
		t.Fatal("removing a pending barrier did not wake waiters")
	}
	replacement := state.pendingWake
	if replacement == nil || replacement == wake {
		t.Fatal("remaining pending barrier did not install a fresh wake channel")
	}
	h.clearPending(second)
	select {
	case <-replacement:
	default:
		t.Fatal("removing the last pending barrier did not wake")
	}
	if state.pendingWake != nil {
		t.Fatal("empty pending set retained a wake channel")
	}
	h.markPending(third)
	if state.pendingWake == nil || state.pendingWake == replacement {
		t.Fatal("a later barrier reused the closed wake channel")
	}
	h.clearPending(third)
}
