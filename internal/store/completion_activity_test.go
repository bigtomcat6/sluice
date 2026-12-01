package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func waitCompletionActivityPending(t *testing.T, q *CompletionQueue, want int64) CompletionActivity {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if activity := q.Activity(); activity.Pending == want {
			return activity
		}
		time.Sleep(2 * time.Millisecond)
	}
	activity := q.Activity()
	t.Fatalf("pending=%d want=%d degraded=%v queued=%d", activity.Pending, want, activity.Degraded, len(q.ch))
	return CompletionActivity{}
}

// A write already taken by the worker but blocked on the real SQLite writer
// must stay pending even though the channel is empty.
func TestCompletionActivityIncludesBlockedWorker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustStart(t, s, "r", "s", fixtureTargetGo)
	release := acquireWriteLock(t, path)
	defer release()
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)
	if err := q.Enqueue(fixtureCompletion("r", 1)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		activity := q.Activity()
		if activity.Pending == 1 && len(q.ch) == 0 {
			if activity.Degraded {
				t.Fatal("blocked write latched degraded")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker never took blocked write: pending=%d queued=%d", activity.Pending, len(q.ch))
		}
		time.Sleep(2 * time.Millisecond)
	}
	release()
	if activity := waitCompletionActivityPending(t, q, 0); activity.Degraded {
		t.Fatal("clean blocked write degraded")
	}
	record, err := loadTestRequest(s, "r")
	if err != nil || record.Status != "completed" {
		t.Fatal("blocked write did not complete", err)
	}
	shutdownQueue(t, q, "")
	if activity := q.Activity(); activity.Pending != 0 || activity.Degraded {
		t.Fatal("post-shutdown activity changed", activity)
	}
}

func TestCompletionActivityQueueFull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	for i := range completionQueueSize + 2 {
		mustStart(t, s, fmt.Sprint(i), "s", fixtureTargetGo)
	}
	release := acquireWriteLock(t, path)
	defer release()
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)
	if err := q.Enqueue(fixtureCompletion("0", 1)); err != nil {
		t.Fatal(err)
	}
	accepted := 1
	// The writer lock blocks Store.Complete, not the worker's channel receive.
	// Wait until the worker has taken the first item and is stuck in Complete,
	// so every remaining channel slot is deterministically occupied.
	deadline := time.Now().Add(10 * time.Second)
	for {
		activity := q.Activity()
		if activity.Pending == 1 && len(q.ch) == 0 {
			if activity.Degraded {
				t.Fatal("blocked first write latched degraded")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not take first write: pending=%d queued=%d", activity.Pending, len(q.ch))
		}
		time.Sleep(2 * time.Millisecond)
	}
	for i := 1; i <= completionQueueSize; i++ {
		if err := q.Enqueue(fixtureCompletion(fmt.Sprint(i), 1)); err != nil {
			t.Fatalf("queue slot %d refused before full: %v", i, err)
		}
		accepted++
	}
	requireCode(t, q.Enqueue(fixtureCompletion(fmt.Sprint(accepted), 1)), CodeTelemetryUnavailable)
	activity := q.Activity()
	if activity.Pending != int64(accepted) {
		t.Fatalf("pending=%d want=%d", activity.Pending, accepted)
	}
	if !activity.Degraded {
		t.Fatal("queue full not latched")
	}
	before := q.Activity().Pending
	requireCode(t, q.Enqueue(fixtureCompletion(fmt.Sprint(accepted), 1)), CodeTelemetryUnavailable)
	if after := q.Activity().Pending; after != before {
		t.Fatalf("failed enqueue changed pending: %d -> %d", before, after)
	}
	release()
	shutdownQueue(t, q, CodeTelemetryDegraded)
	if activity := q.Activity(); activity.Pending != 0 || !activity.Degraded {
		t.Fatal("drained queue activity wrong", activity)
	}
}

func TestCompletionActivityWriteFailure(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	mustStart(t, s, "later", "s", fixtureTargetGo)
	var q *CompletionQueue
	var callbacks atomic.Int32
	observed := make(chan CompletionActivity, 1)
	q = NewCompletionQueue(s, func() {
		callbacks.Add(1)
		observed <- q.Activity()
	})
	cleanupQueue(t, q)
	bad := fixtureCompletion("r", 1)
	bad.Status = "invalid"
	if err := q.Enqueue(bad); err != nil {
		t.Fatal(err)
	}
	select {
	case activity := <-observed:
		if activity.Pending != 1 || !activity.Degraded {
			t.Fatalf("failure callback state pending=%d degraded=%v", activity.Pending, activity.Degraded)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("write failure not observed")
	}
	if activity := waitCompletionActivityPending(t, q, 0); !activity.Degraded {
		t.Fatal("failure did not latch degraded")
	}
	if err := q.Enqueue(fixtureCompletion("later", 1)); err != nil {
		t.Fatal("degraded queue refused future item", err)
	}
	waitCompletionActivityPending(t, q, 0)
	if !q.Activity().Degraded {
		t.Fatal("degraded latch rolled back")
	}
	shutdownQueue(t, q, CodeTelemetryDegraded)
	if callbacks.Load() != 1 {
		t.Fatal("degradation callback not once", callbacks.Load())
	}
	record, err := loadTestRequest(s, "r")
	if err != nil || record.Status != "inflight" {
		t.Fatal("failed item replayed", err)
	}
	record, err = loadTestRequest(s, "later")
	if err != nil || record.Status != "completed" {
		t.Fatal("future item not written", err)
	}
}

func TestCompletionActivityShutdownCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	labels := []string{"a", "b", "c"}
	for _, label := range labels {
		mustStart(t, s, label, "s", fixtureTargetGo)
	}
	release := acquireWriteLock(t, path)
	defer release()
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)
	for _, label := range labels {
		if err := q.Enqueue(fixtureCompletion(label, 1)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		activity := q.Activity()
		if activity.Pending == int64(len(labels)) && len(q.ch) == len(labels)-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not take a write: pending=%d queued=%d", activity.Pending, len(q.ch))
		}
		time.Sleep(2 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	requireCode(t, q.Shutdown(ctx), CodeShutdownTimeout)
	requireWorkerStopped(t, q)
	if activity := q.Activity(); activity.Pending != 0 || !activity.Degraded {
		t.Fatal("cancelled writes not terminally counted", activity)
	}
	for range 4 {
		started := time.Now()
		requireCode(t, q.Shutdown(context.Background()), CodeTelemetryDegraded)
		if time.Since(started) > time.Second {
			t.Fatal("repeated shutdown hung")
		}
		if activity := q.Activity(); activity.Pending != 0 || !activity.Degraded {
			t.Fatal("repeated shutdown changed activity", activity)
		}
	}
	requireCode(t, q.Enqueue(fixtureCompletion("a", 1)), CodeTelemetryUnavailable)
	if activity := q.Activity(); activity.Pending != 0 {
		t.Fatal("post-shutdown enqueue changed pending", activity)
	}
}
