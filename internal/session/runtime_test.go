package session

import (
	"strings"
	"testing"
	"time"
)

func TestRuntimeInitialViewIdentity(t *testing.T) {
	v := hotView(t, hotInput())
	r := NewRuntime(v)
	if r.Load() != v || r.Load() != r.Load() {
		t.Fatal("initial view identity lost")
	}
	if NewRuntime(nil).Load() != nil {
		t.Fatal("nil view became a fake authority")
	}
}

// TestRuntimePublicationLockDiscipline proves the write lock is what makes a
// publication atomic against an in-flight decision: a candidate cannot replace
// the view while a decision holds the read lock, and takes effect once it is
// released.
func TestRuntimePublicationLockDiscipline(t *testing.T) {
	first := hotView(t, hotInput())
	second := hotView(t, hotInput())
	r := NewRuntime(first)

	r.DecisionRW.RLock()
	done := make(chan struct{})
	go func() {
		r.MutationMu.Lock()
		r.publishCandidate(second)
		r.MutationMu.Unlock()
		close(done)
	}()
	// Let the publisher reach the write lock; it must not have published.
	for i := 0; i < 100 && r.Load() == first; i++ {
		time.Sleep(time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("published while a decision read lock was held")
	default:
	}
	if r.Load() != first {
		t.Fatal("view changed without the write lock")
	}
	r.DecisionRW.RUnlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publication did not complete after the read lock was released")
	}
	if r.Load() != second {
		t.Fatal("published view not visible")
	}
	// The revision identity follows the published view and carries no key.
	if len(second.Revision()) != 64 || strings.Trim(second.Revision(), "0123456789abcdef") != "" {
		t.Fatalf("invalid published revision %q", second.Revision())
	}
}
