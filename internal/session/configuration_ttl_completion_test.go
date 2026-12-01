package session

import (
	"context"
	"testing"
	"time"

	"sluice/internal/store"
)

// C2 §3.2 measures cache age from admission, not completion. Exercise a real
// completion so finish-based binding updates cannot silently extend the TTL.
func TestC2CacheTTLUsesAdmissionDespiteCompletion(t *testing.T) {
	doc := c2Document()
	ttl := 1
	doc.Providers[0].CacheTTLSeconds = &ttl
	h := newConfigHarness(t, doc)
	first := h.begin(t, "user")
	if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
		t.Fatal(err)
	}
	finishedMS := h.now.Add(500 * time.Millisecond).UnixMilli()
	if err := h.st.Complete(context.Background(), store.Completion{RequestID: first.RequestID, FinishedAtMS: &finishedMS, Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}
	h.r.End(first, time.UnixMilli(finishedMS), nil, false)
	h.now = h.now.Add(time.Second + time.Millisecond)
	next := h.begin(t, "assistant")
	if next.Decision != "cache_expired" || next.Route.ModelID != "m2" {
		t.Fatalf("completion extended the admission-based TTL: decision=%s model=%s; want cache_expired/m2", next.Decision, next.Route.ModelID)
	}
}

// The automatic-target source must reuse the same admission-anchored TTL. A
// completion half a second after admission cannot move the one-second window.
