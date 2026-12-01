package session

import (
	"testing"
	"time"
)

// Channels establish ordering; this watchdog only diagnoses missing progress.
func mutAwait[T any](t *testing.T, ch <-chan T, stage string) T {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case result := <-ch:
		return result
	case <-timer.C:
		t.Fatalf("stalled waiting for %s", stage)
		var zero T
		return zero
	}
}
