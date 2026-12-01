package app

import (
	"strings"
	"testing"
)

// TestQuotaRevisionCurrentFencesCapturedPublication proves the pre- and
// post-read revision fence accepts only the publication the provider spec was
// captured from, and never holds the routing lock beyond the short check.
func TestQuotaRevisionCurrentFencesCapturedPublication(t *testing.T) {
	f := newTask6ControlFixture(t)
	captured := f.runtime.Load().Revision()
	if !quotaRevisionCurrent(f.runtime, captured) {
		t.Fatal("current publication rejected")
	}
	if quotaRevisionCurrent(f.runtime, strings.Repeat("f", 64)) {
		t.Fatal("unknown publication accepted")
	}
	if !f.runtime.DecisionRW.TryLock() {
		t.Fatal("revision fence held the routing lock")
	}
	f.runtime.DecisionRW.Unlock()
}
