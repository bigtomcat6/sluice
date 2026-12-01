package coreruntime

import (
	"context"
	"testing"
)

var EnsureGuardAttachmentForTest = ensureGuardAttachment

// A plain go build has no embedded guard pins, so the repair entry is a no-op
// even when called with paths that would otherwise fail closed.
func TestEnsureGuardAttachmentWithoutPinsIsNoop(t *testing.T) {
	attached, err := EnsureGuardAttachment(context.Background(), "/nonexistent/Sluice.app", "/nonexistent/versions/id")
	if err != nil || attached {
		t.Fatalf("attached = %v, err = %v", attached, err)
	}
}
