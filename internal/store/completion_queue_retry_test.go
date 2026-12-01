package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// recordOrder appends one label under a mutex so worker sequencing can be
// asserted without sleeping on individual attempts.
func recordOrder(mu *sync.Mutex, order *[]string, label string) {
	mu.Lock()
	*order = append(*order, label)
	mu.Unlock()
}

// TestCompletionRetryRunsAfterGatedAndQueuedWork pins the queue's fixed class
// order: a due gate-critical retry first, then already queued terminal work,
// and only then a due non-gating retry.
func TestCompletionRetryRunsAfterGatedAndQueuedWork(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	var mu sync.Mutex
	var order []string
	record := func(label string) { recordOrder(&mu, &order, label) }

	gatedFailed := make(chan struct{})
	var failedOnce sync.Once
	var gatedAttempts atomic.Int32
	gatedID := strings.Repeat("a", 32)
	if err := q.EnqueueFinalization(gatedID, func(context.Context) error {
		switch gatedAttempts.Add(1) {
		case 1:
			record("gated-initial")
			failedOnce.Do(func() { close(gatedFailed) })
			return errors.New("synthetic transient finalization failure")
		default:
			record("gated-retry")
			return nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gatedFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("gated finalization was never attempted")
	}

	// Occupy the one worker long enough for the gated retry to become due.
	entered, release := make(chan struct{}), make(chan struct{})
	blockID := strings.Repeat("b", 32)
	if err := q.EnqueueFinalizationOnce(blockID, func(context.Context) error {
		record("block")
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never took the blocking terminal write")
	}
	time.Sleep(150 * time.Millisecond)

	lowID := strings.Repeat("c", 32)
	if err := q.EnqueueFinalizationRetry(lowID, func(context.Context) error {
		record("non-gating-retry")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{strings.Repeat("d", 32), strings.Repeat("e", 32)} {
		label := fmt.Sprintf("queued-%d", i)
		if err := q.EnqueueFinalizationOnce(id, func(context.Context) error {
			record(label)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	waitCompletionActivityPending(t, q, 0)

	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	want := []string{"gated-initial", "block", "gated-retry", "queued-0", "queued-1", "non-gating-retry"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("completion order = %v, want %v", got, want)
	}
	if attempts := gatedAttempts.Load(); attempts != 2 {
		t.Fatalf("gated attempts = %d, want 2", attempts)
	}
	counts := q.Counts()
	if counts.Written != 5 || counts.Failed != 1 || counts.Discarded != 0 || counts.Pending != 0 {
		t.Fatalf("counts = %+v, want written=5 failed=1 discarded=0 pending=0", counts)
	}
}

// TestCompletionRetryCapIsIndependent proves non-gating retries have their own
// bound and never occupy the ordinary terminal channel.
func TestCompletionRetryCapIsIndependent(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	entered, release := make(chan struct{}), make(chan struct{})
	blockID := strings.Repeat("b", 32)
	if err := q.EnqueueFinalizationOnce(blockID, func(context.Context) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never took the blocking terminal write")
	}

	var evictedMu sync.Mutex
	var evicted []string
	oldestID := fmt.Sprintf("%032x", 1000)
	for i := 0; i < completionRetryCapacity; i++ {
		id := fmt.Sprintf("%032x", 1000+i)
		if err := q.EnqueueFinalizationRetry(id, func(context.Context) error { return nil }, func() {
			evictedMu.Lock()
			evicted = append(evicted, id)
			evictedMu.Unlock()
		}); err != nil {
			t.Fatal(err)
		}
	}
	if counts := q.Counts(); counts.Pending != int64(1+completionRetryCapacity) {
		t.Fatalf("pending before cap overflow = %d, want %d", counts.Pending, 1+completionRetryCapacity)
	}
	extraID := fmt.Sprintf("%032x", 90000)
	if err := q.EnqueueFinalizationRetry(extraID, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	evictedMu.Lock()
	gotEvicted := append([]string(nil), evicted...)
	evictedMu.Unlock()
	if !reflect.DeepEqual(gotEvicted, []string{oldestID}) {
		t.Fatalf("evicted %v, want only oldest %s", gotEvicted, oldestID)
	}
	if counts := q.Counts(); counts.Discarded != 1 || counts.Pending != int64(1+completionRetryCapacity) {
		t.Fatalf("after cap overflow counts = %+v, want discarded=1 pending=%d", counts, 1+completionRetryCapacity)
	}

	// A full non-gating retry backlog must not consume the ordinary channel:
	// every slot stays available for terminal writes.
	for i := 0; i < completionQueueSize; i++ {
		id := fmt.Sprintf("%032x", 100000+i)
		if err := q.EnqueueFinalizationOnce(id, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("ordinary channel slot %d refused behind retry backlog: %v", i, err)
		}
	}
	if queued := len(q.ch); queued != completionQueueSize {
		t.Fatalf("ordinary channel queued = %d, want %d", queued, completionQueueSize)
	}
	if counts := q.Counts(); counts.Pending != int64(1+completionRetryCapacity+completionQueueSize) {
		t.Fatalf("pending with both classes = %d, want %d", counts.Pending, 1+completionRetryCapacity+completionQueueSize)
	}
	requireCode(t, q.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error { return nil }), CodeTelemetryUnavailable)
	if counts := q.Counts(); counts.Discarded != 2 || counts.Pending != int64(1+completionRetryCapacity+completionQueueSize) {
		t.Fatalf("after full-channel drop counts = %+v, want discarded=2", counts)
	}

	close(release)
	waitCompletionActivityPending(t, q, 0)
	counts := q.Counts()
	if counts.Written != int64(1+completionRetryCapacity+completionQueueSize) || counts.Failed != 0 || counts.Discarded != 2 || counts.Pending != 0 {
		t.Fatalf("drained counts = %+v, want all written except two drops", counts)
	}
	// The cap eviction is real metadata loss, so the existing degraded latch
	// stays set even though every accepted item otherwise drained.
	shutdownQueue(t, q, CodeTelemetryDegraded)
}

// TestCompletionRetryShutdownDiscardsIncompleteWork verifies cancellation
// settles active, waiting, retained and queued work in every class exactly once.
func TestCompletionRetryShutdownDiscardsIncompleteWork(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	gatedFailed := make(chan struct{})
	var gatedOnce sync.Once
	var failedAttempts atomic.Int32
	gatedID := strings.Repeat("a", 32)
	if err := q.EnqueueFinalization(gatedID, func(context.Context) error {
		failedAttempts.Add(1)
		gatedOnce.Do(func() { close(gatedFailed) })
		return errors.New("synthetic retryable failure")
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gatedFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("gated finalization was never attempted")
	}

	entered := make(chan struct{})
	blockID := strings.Repeat("b", 32)
	if err := q.EnqueueFinalizationOnce(blockID, func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never took the blocking terminal write")
	}

	for i := range 2 {
		id := fmt.Sprintf("%032x", 200+i)
		if err := q.EnqueueFinalizationRetry(id, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	queuedID := strings.Repeat("c", 32)
	if err := q.EnqueueFinalizationOnce(queuedID, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if pending := q.Activity().Pending; pending != 5 {
		t.Fatalf("pending before shutdown = %d, want 5", pending)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requireCode(t, q.Shutdown(ctx), CodeShutdownTimeout)
	requireWorkerStopped(t, q)

	counts := q.Counts()
	if counts.Pending != 0 || counts.Written != 0 || counts.Discarded != 5 {
		t.Fatalf("shutdown counts = %+v, want pending=0 written=0 discarded=5", counts)
	}
	// The gated writes plus the one blocked active write that observed
	// cancellation each count as a failed attempt; none was retried after close.
	if got := failedAttempts.Load(); counts.Failed != int64(got)+1 {
		t.Fatalf("failed = %d, want gate attempts %d plus the cancelled active write", counts.Failed, got)
	}
	requireCode(t, q.EnqueueFinalizationRetry(strings.Repeat("f", 32), func(context.Context) error { return nil }), CodeTelemetryUnavailable)
	if after := q.Counts(); after != counts {
		t.Fatalf("closed admission changed counts: %+v -> %+v", counts, after)
	}
}

// TestCompletionRetryShutdownCancelsScheduledBackoff covers a retry waiting on
// its long backoff: cancellation must discard it without waiting the timer out.
func TestCompletionRetryShutdownCancelsScheduledBackoff(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	attempted := make(chan struct{})
	if err := q.EnqueueFinalizationRetry(strings.Repeat("a", 32), func(context.Context) error {
		close(attempted)
		return errors.New("synthetic retryable failure")
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempted:
	case <-time.After(5 * time.Second):
		t.Fatal("retry never attempted")
	}
	deadline := time.Now().Add(5 * time.Second)
	for q.Counts().Failed == 0 {
		if time.Now().After(deadline) {
			t.Fatal("failure count never advanced")
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := q.Shutdown(ctx)
	cancel()
	requireCode(t, err, CodeShutdownTimeout)
	requireWorkerStopped(t, q)
	requireCode(t, q.Shutdown(context.Background()), CodeTelemetryDegraded)
	counts := q.Counts()
	if counts.Pending != 0 || counts.Failed != 1 || counts.Discarded != 1 {
		t.Fatalf("backoff shutdown counts = %+v, want failed=1 discarded=1 pending=0", counts)
	}
}

// TestCompletionRetryActiveWriteCancelledOnShutdown covers cancellation of the
// retry class's own in-flight write, not just items waiting for a timer.
func TestCompletionRetryActiveWriteCancelledOnShutdown(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	entered := make(chan struct{})
	if err := q.EnqueueFinalizationRetry(strings.Repeat("a", 32), func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("retry write never started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requireCode(t, q.Shutdown(ctx), CodeShutdownTimeout)
	requireWorkerStopped(t, q)
	counts := q.Counts()
	if counts.Pending != 0 || counts.Written != 0 || counts.Failed != 1 || counts.Discarded != 1 {
		t.Fatalf("active retry shutdown counts = %+v, want failed=1 discarded=1", counts)
	}
}

// TestCompletionRetryTerminalConflictStops pins the terminal disposition:
// a logical terminal conflict is discarded once and never retried.
func TestCompletionRetryTerminalConflictStops(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	var attempts atomic.Int32
	discarded := make(chan struct{})
	if err := q.EnqueueFinalizationRetry(strings.Repeat("a", 32), func(context.Context) error {
		attempts.Add(1)
		return storeErr(CodeCompletionConflict, "synthetic logical conflict")
	}, func() { close(discarded) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-discarded:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal conflict was not discarded")
	}
	waitCompletionActivityPending(t, q, 0)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("terminal conflict attempts = %d, want 1", got)
	}
	counts := q.Counts()
	if counts.Written != 0 || counts.Failed != 1 || counts.Discarded != 1 || counts.Pending != 0 {
		t.Fatalf("terminal conflict counts = %+v, want failed=1 discarded=1", counts)
	}
}

// TestCompletionRetryTransientFailureRetries proves a retryable error is
// rescheduled rather than dropped.
func TestCompletionRetryTransientFailureRetries(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	id := strings.Repeat("a", 32)
	var attempts atomic.Int32
	if err := q.EnqueueFinalizationRetry(id, func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("synthetic transient failure")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for q.Counts().Failed == 0 {
		if time.Now().After(deadline) {
			t.Fatal("transient failure was never attempted")
		}
		time.Sleep(time.Millisecond)
	}
	q.backgroundMu.Lock()
	for _, work := range q.background {
		if work.id == id {
			work.nextAttemptAt = time.Now().Add(-time.Second)
		}
	}
	q.backgroundMu.Unlock()
	q.wakeBackground()
	waitCompletionActivityPending(t, q, 0)
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	counts := q.Counts()
	if counts.Written != 1 || counts.Failed != 1 || counts.Discarded != 0 || counts.Pending != 0 {
		t.Fatalf("transient retry counts = %+v, want written=1 failed=1", counts)
	}
}

// completionClassSnapshot reads the per-class counters under the same lock used
// by admission and settlement.
func completionClassSnapshot(q *CompletionQueue) [completionClassCount]completionClassCounts {
	q.activityMu.Lock()
	defer q.activityMu.Unlock()
	return q.counts
}

// TestCompletionRetryEvictionSettlesBeforeShutdown pins that an evicted retry
// is terminally counted and its loss is latched before admission releases
// Shutdown, even while the caller's discard callback is still blocked.
func TestCompletionRetryEvictionSettlesBeforeShutdown(t *testing.T) {
	degradedEntered := make(chan struct{})
	releaseDegraded := make(chan struct{})
	var degradedOnce sync.Once
	q := NewCompletionQueue(nil, func() {
		degradedOnce.Do(func() { close(degradedEntered) })
		<-releaseDegraded
	})
	cleanupQueue(t, q)
	// Release the callback before the queue cleanup even when an assertion
	// fails, so a failed regression cannot hang the test binary.
	var releaseDegradedOnce sync.Once
	unblockDegraded := func() { releaseDegradedOnce.Do(func() { close(releaseDegraded) }) }
	t.Cleanup(unblockDegraded)

	// Hold the single worker so the retry backlog stays waiting.
	entered, release := make(chan struct{}), make(chan struct{})
	blockID := strings.Repeat("a", 32)
	if err := q.EnqueueFinalizationOnce(blockID, func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never took the blocking terminal write")
	}

	var evictedMu sync.Mutex
	var evicted []string
	for i := 0; i < completionRetryCapacity; i++ {
		id := fmt.Sprintf("%032x", 1000+i)
		if err := q.EnqueueFinalizationRetry(id, func(context.Context) error { return nil }, func() {
			evictedMu.Lock()
			evicted = append(evicted, id)
			evictedMu.Unlock()
		}); err != nil {
			t.Fatal(err)
		}
	}
	extraID := fmt.Sprintf("%032x", 90000)
	enqueueDone := make(chan error, 1)
	go func() {
		enqueueDone <- q.EnqueueFinalizationRetry(extraID, func(context.Context) error { return nil })
	}()
	select {
	case <-degradedEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("cap eviction never latched degraded")
	}

	// The eviction callback is still blocked, but the cap loss is already
	// visible: Shutdown must not report a clean drain with the old item pending.
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requireCode(t, q.Shutdown(ctx), CodeTelemetryDegraded)
	requireWorkerStopped(t, q)
	counts := q.Counts()
	if counts.Pending != 0 || counts.Written != int64(1+completionRetryCapacity) || counts.Discarded != 1 {
		t.Fatalf("shutdown counts pending=%d written=%d discarded=%d, want pending=0 written=%d discarded=1", counts.Pending, counts.Written, counts.Discarded, 1+completionRetryCapacity)
	}
	classes := completionClassSnapshot(q)
	if classes[completionClassBackground].pending != 0 || classes[completionClassBackground].discarded != 1 || classes[completionClassBackground].written != completionRetryCapacity {
		t.Fatalf("background class = %+v, want pending=0 discarded=1 written=%d", classes[completionClassBackground], completionRetryCapacity)
	}

	unblockDegraded()
	if err := <-enqueueDone; err != nil {
		t.Fatal(err)
	}
	evictedMu.Lock()
	gotEvicted := append([]string(nil), evicted...)
	evictedMu.Unlock()
	if !reflect.DeepEqual(gotEvicted, []string{fmt.Sprintf("%032x", 1000)}) {
		t.Fatalf("evicted callbacks = %v, want only the oldest item", gotEvicted)
	}
}

// TestCompletionRetryWakeIsCappedAtWindow pins that a retry failing near the
// 10-minute limit schedules its next wake at the limit, not a full 30s later.
func TestCompletionRetryWakeIsCappedAtWindow(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	id := strings.Repeat("a", 32)
	var attempts atomic.Int32
	secondAttempt := make(chan struct{})
	var secondOnce sync.Once
	if err := q.EnqueueFinalizationRetry(id, func(context.Context) error {
		if attempts.Add(1) >= 2 {
			secondOnce.Do(func() { close(secondAttempt) })
		}
		return errors.New("synthetic transient failure")
	}); err != nil {
		t.Fatal(err)
	}

	// Wait until the first failed attempt is waiting on its backoff.
	waitFor := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal(what)
	}
	waitFor(func() bool {
		q.backgroundMu.Lock()
		defer q.backgroundMu.Unlock()
		return q.backgroundByID[id] != nil && q.Counts().Failed == 1
	}, "first retry failure was not requeued")

	// Reproduce a failure late in the window: the sixth attempt would back off
	// 30s and cross the window end by 10s.
	q.backgroundMu.Lock()
	work := q.backgroundByID[id]
	if work == nil {
		q.backgroundMu.Unlock()
		t.Fatal("retry work disappeared")
	}
	work.admittedAt = time.Now().Add(-completionRetryWindow + 20*time.Second)
	work.attempts = 5
	work.nextAttemptAt = time.Now()
	windowEnd := work.retryDeadline()
	q.backgroundMu.Unlock()
	q.wakeBackground()

	select {
	case <-secondAttempt:
	case <-time.After(5 * time.Second):
		t.Fatal("second retry attempt never ran")
	}
	var next time.Time
	waitFor(func() bool {
		q.backgroundMu.Lock()
		defer q.backgroundMu.Unlock()
		work := q.backgroundByID[id]
		if work == nil || q.Counts().Failed < 2 {
			return false
		}
		next = work.nextAttemptAt
		return true
	}, "second retry failure was not requeued")
	if next.After(windowEnd) {
		t.Fatalf("next wake %s is after window end %s", next, windowEnd)
	}

	// Expiry must now settle the item promptly instead of waiting out the
	// capped wake; force the deadline into the past and let the worker observe it.
	q.backgroundMu.Lock()
	if work := q.backgroundByID[id]; work != nil {
		work.admittedAt = time.Now().Add(-completionRetryWindow - time.Second)
		work.nextAttemptAt = time.Now()
	}
	q.backgroundMu.Unlock()
	q.wakeBackground()
	waitCompletionActivityPending(t, q, 0)
	counts := q.Counts()
	if counts.Discarded != 1 || counts.Pending != 0 {
		t.Fatalf("expired retry counts = %+v, want discarded=1 pending=0", counts)
	}
	classes := completionClassSnapshot(q)
	if classes[completionClassBackground].discarded != 1 || classes[completionClassBackground].pending != 0 {
		t.Fatalf("background class = %+v, want discarded=1 pending=0", classes[completionClassBackground])
	}
}

// TestCompletionRetryExpiresBeforeHigherPriorityWrites pins that an expired
// waiting retry is discarded before the worker selects ordinary terminal work,
// even when its own wake was scheduled far past the window.
func TestCompletionRetryExpiresBeforeHigherPriorityWrites(t *testing.T) {
	q := NewCompletionQueue(nil)
	cleanupQueue(t, q)

	var mu sync.Mutex
	var order []string
	record := func(label string) { recordOrder(&mu, &order, label) }

	entered, release := make(chan struct{}), make(chan struct{})
	if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			record("block")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never took the blocking terminal write")
	}

	id := strings.Repeat("b", 32)
	if err := q.EnqueueFinalizationRetry(id, func(context.Context) error {
		record("retry-write")
		return nil
	}, func() { record("expired") }); err != nil {
		t.Fatal(err)
	}
	q.backgroundMu.Lock()
	work := q.backgroundByID[id]
	if work == nil {
		q.backgroundMu.Unlock()
		t.Fatal("retry work was not waiting")
	}
	work.admittedAt = time.Now().Add(-completionRetryWindow - time.Second)
	work.nextAttemptAt = time.Now().Add(time.Hour)
	q.backgroundMu.Unlock()

	for i := range 2 {
		label := fmt.Sprintf("terminal-%d", i)
		if err := q.EnqueueFinalizationOnce(fmt.Sprintf("%032x", 200+i), func(context.Context) error {
			record(label)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	waitCompletionActivityPending(t, q, 0)

	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	want := []string{"block", "expired", "terminal-0", "terminal-1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	counts := q.Counts()
	if counts.Written != 3 || counts.Discarded != 1 || counts.Failed != 0 || counts.Pending != 0 {
		t.Fatalf("expiry order counts = %+v, want written=3 discarded=1", counts)
	}
}

func TestCompletionRetryExpiresBeforeFirstAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewCompletionQueue(nil)
		cleanupQueue(t, q)

		// Keep the writer occupied for the entire window in synthetic time.
		if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(context.Context) error {
			time.Sleep(10 * time.Minute)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var order []string
		if err := q.EnqueueFinalizationRetry(strings.Repeat("b", 32), func(context.Context) error {
			order = append(order, "background-write")
			return nil
		}, func() { order = append(order, "discard") }); err != nil {
			t.Fatal(err)
		}
		if err := q.EnqueueFinalizationOnce(strings.Repeat("c", 32), func(context.Context) error {
			order = append(order, "terminal-write")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := q.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if want := []string{"discard", "terminal-write"}; !reflect.DeepEqual(order, want) {
			t.Fatalf("completion order = %v, want %v", order, want)
		}
		if got, want := q.Counts(), (CompletionCounts{Written: 2, Discarded: 1}); got != want {
			t.Fatalf("counts = %+v, want %+v", got, want)
		}
	})
}

// TestCompletionQueueClassAccounting pins per-class admission and drop
// attribution for retained gated work, not just the aggregate sum.
func TestCompletionQueueClassAccounting(t *testing.T) {
	t.Run("gated admission", func(t *testing.T) {
		q := NewCompletionQueue(nil)
		cleanupQueue(t, q)

		entered, release := make(chan struct{}), make(chan struct{})
		if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(ctx context.Context) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("worker never took the blocking terminal write")
		}
		if err := q.EnqueueFinalization(strings.Repeat("b", 32), func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		classes := completionClassSnapshot(q)
		close(release)
		if classes[completionClassTerminal].pending != 1 || classes[completionClassGated].pending != 1 {
			t.Fatalf("admitted gated class counts = %+v, want one terminal and one gated pending", classes)
		}
		waitCompletionActivityPending(t, q, 0)
		classes = completionClassSnapshot(q)
		if classes[completionClassTerminal].written != 1 || classes[completionClassGated].written != 1 {
			t.Fatalf("settled gated class counts = %+v, want one written each", classes)
		}
		for class, counts := range classes {
			if counts.pending != 0 {
				t.Fatalf("class %d pending = %d, want 0", class, counts.pending)
			}
		}
	})

	t.Run("full-channel drop", func(t *testing.T) {
		q := NewCompletionQueue(nil)
		cleanupQueue(t, q)

		entered, release := make(chan struct{}), make(chan struct{})
		if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(ctx context.Context) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("worker never took the blocking terminal write")
		}
		for i := 0; i < completionQueueSize; i++ {
			if err := q.EnqueueFinalizationOnce(fmt.Sprintf("%032x", 1000+i), func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		requireCode(t, q.EnqueueFinalization(strings.Repeat("f", 32), func(context.Context) error { return nil }), CodeTelemetryUnavailable)
		classes := completionClassSnapshot(q)
		close(release)
		if classes[completionClassGated].discarded != 1 || classes[completionClassGated].pending != 0 || classes[completionClassTerminal].discarded != 0 {
			t.Fatalf("full-drop class counts = %+v, want gated discarded=1 pending=0 and terminal discarded=0", classes)
		}
		waitCompletionActivityPending(t, q, 0)
		counts := q.Counts()
		if counts.Written != int64(1+completionQueueSize) || counts.Discarded != 1 {
			t.Fatalf("full-drop totals = %+v, want written=%d discarded=1", counts, 1+completionQueueSize)
		}
	})

	t.Run("shutdown discard", func(t *testing.T) {
		q := NewCompletionQueue(nil)
		cleanupQueue(t, q)

		entered := make(chan struct{})
		if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("worker never took the blocking terminal write")
		}
		if err := q.EnqueueFinalization(strings.Repeat("b", 32), func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		requireCode(t, q.Shutdown(ctx), CodeShutdownTimeout)
		requireWorkerStopped(t, q)
		classes := completionClassSnapshot(q)
		if classes[completionClassTerminal].discarded != 1 || classes[completionClassGated].discarded != 1 {
			t.Fatalf("shutdown discard class counts = %+v, want one discarded each", classes)
		}
		for class, counts := range classes {
			if counts.pending != 0 {
				t.Fatalf("class %d pending = %d, want 0", class, counts.pending)
			}
		}
		if counts := q.Counts(); counts.Pending != 0 {
			t.Fatalf("aggregate pending = %d, want 0", counts.Pending)
		}
	})
}

func TestCompletionRetryBackoffAndBudgetAreBounded(t *testing.T) {
	for _, tc := range []struct {
		attempts int
		want     time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{6, 30 * time.Second},
		{20, 30 * time.Second},
	} {
		if got := completionRetryDelay(tc.attempts); got != tc.want {
			t.Fatalf("delay(%d) = %s, want %s", tc.attempts, got, tc.want)
		}
	}
	now := time.Now()
	if completionRetryExhausted(completionRetryMaxAttempts, now.Add(-time.Minute), now) != true {
		t.Fatal("attempt cap not enforced")
	}
	if completionRetryExhausted(completionRetryMaxAttempts-1, now.Add(-time.Minute), now) != false {
		t.Fatal("attempt cap fired early")
	}
	if completionRetryExhausted(1, now.Add(-completionRetryWindow), now) != true {
		t.Fatal("time budget not enforced")
	}
	if completionRetryExhausted(1, now.Add(-completionRetryWindow+time.Second), now) != false {
		t.Fatal("time budget fired early")
	}
}

// TestCompletionCountsOrdinaryWrites covers the ordinary class's contribution
// to the same aggregate counters used by shutdown reporting.
func TestCompletionCountsOrdinaryWrites(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "ok", "s", fixtureTargetGo)
	mustStart(t, s, "bad", "s", fixtureTargetGo)
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)

	if err := q.Enqueue(fixtureCompletion("ok", 1)); err != nil {
		t.Fatal(err)
	}
	bad := fixtureCompletion("bad", 1)
	bad.Status = "not-terminal"
	if err := q.Enqueue(bad); err != nil {
		t.Fatal(err)
	}
	waitCompletionActivityPending(t, q, 0)
	counts := q.Counts()
	if counts.Written != 1 || counts.Failed != 1 || counts.Discarded != 1 || counts.Pending != 0 {
		t.Fatalf("ordinary counts = %+v, want written=1 failed=1 discarded=1 pending=0", counts)
	}
	if activity := q.Activity(); activity.Pending != 0 || !activity.Degraded {
		t.Fatalf("ordinary failure activity = %+v, want pending=0 degraded=true", activity)
	}
	shutdownQueue(t, q, CodeTelemetryDegraded)
}

// TestCompletionRetryConcurrentAdmissionAndClose keeps close admission racing
// with producers; every accepted item must settle exactly once.
func TestCompletionRetryConcurrentAdmissionAndClose(t *testing.T) {
	for round := 0; round < 2; round++ {
		q := NewCompletionQueue(nil)
		var accepted atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				<-start
				for i := 0; i < 500; i++ {
					id := fmt.Sprintf("%032x", round*1000000+worker*1000+i)
					if err := q.EnqueueFinalizationRetry(id, func(context.Context) error { return nil }); err == nil {
						accepted.Add(1)
					}
				}
			}(worker)
		}
		close(start)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := q.Shutdown(ctx)
		cancel()
		wg.Wait()
		if err != nil {
			requireCode(t, err, CodeTelemetryDegraded)
		}
		requireWorkerStopped(t, q)
		counts := q.Counts()
		if counts.Pending != 0 {
			t.Fatalf("round %d pending after join = %d, want 0", round, counts.Pending)
		}
		if counts.Written+counts.Discarded != accepted.Load() {
			t.Fatalf("round %d settled = written %d + discarded %d, accepted %d", round, counts.Written, counts.Discarded, accepted.Load())
		}
		if counts.Failed != 0 {
			t.Fatalf("round %d failed = %d, want 0", round, counts.Failed)
		}
	}
}
