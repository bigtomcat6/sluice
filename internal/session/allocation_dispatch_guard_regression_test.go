package session

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/capacity"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

// TestReviewFixAllocationOrdinaryAttemptEpochGate covers the pre-send window
// before any attempt row exists: a material allocation rule change refuses the
// ordinary attempt even though the leaf provider target is byte-identical.
func TestReviewFixAllocationOrdinaryAttemptEpochGate(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("3", 64))
	ctx := context.Background()
	a, err := h.r.PrepareAllocation(ctx, "beta", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	pick, ticket, err := h.r.runtime.Capacity().SelectAcquire(
		capacity.Holder{Session: a.sessionHash, Route: a.endpointID}, a.CapacityTree(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Finish(capacity.Finish{})
	sel, _, err := h.r.CommitAllocation(ctx, a, pick)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(sel, h.now, nil, true)
	path := sel.AllocationPath()
	if path == nil || len(path.Nodes) != 1 || path.Nodes[0].GroupID != "other" {
		t.Fatalf("initial allocation path = %+v", path)
	}

	next := allocationConfigDocument()
	allocationConfigGroup(&next, "other").Mode = "balanced"
	h.mustPut(t, next)
	epoch, ok := h.r.AllocationEpoch("beta", "other")
	if !ok || epoch.Epoch == path.Nodes[0].RuleEpoch {
		t.Fatalf("probe did not advance the allocation epoch: %+v", epoch)
	}

	lease, _, err := h.r.BeginAttempt(ctx, sel, pick.Want.Provider)
	if lease != nil {
		lease.End()
	}
	if err == nil || lease != nil {
		t.Fatalf("revoked epoch %d -> %d still issued a lease for %s: %v", path.Nodes[0].RuleEpoch, epoch.Epoch, pick.Want.Provider, err)
	}
	var rows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, sel.RequestID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("revoked ordinary attempt wrote %d attempt rows", rows)
	}
	if h.r.attemptSendAllowed(sel, pick.Want.Provider) || h.r.AttemptTargetAllowed(sel, pick.Want.Provider) {
		t.Fatalf("shared pre-send gate still accepted the revoked allocation path: path=%+v target=%v", sel.AllocationPath(), h.r.AttemptTargetAllowed(sel, pick.Want.Provider))
	}
}

// TestReviewFixAllocationEpochGateKeepsCosmeticAndLegacy proves the new gate
// is scoped to a confirmed path's rule epoch: a rename does not invalidate it,
// and a pure legacy selection has no allocation provenance to check.
func TestReviewFixAllocationEpochGateKeepsCosmeticAndLegacy(t *testing.T) {
	doc := allocationConfigDocument()
	doc.Links = append(doc.Links, credentials.RouterLink{
		ID: "legacy", Model: "m1", Models: []string{"m1"}, Attempts: 2,
		Route: []routepolicy.Card{{Provider: "a"}},
	})
	h := newAllocationConfigHarness(t, doc, strings.Repeat("4", 64))
	ctx := context.Background()

	legacy, _, err := h.r.Begin(ctx, "legacy", strings.Repeat("b", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := h.r.BeginAttempt(ctx, legacy, "a")
	if err != nil || lease == nil {
		t.Fatalf("pure legacy attempt was rejected by the allocation gate: lease=%v err=%v", lease, err)
	}
	lease.End()
	h.r.End(legacy, h.now, nil, false)

	a, err := h.r.PrepareAllocation(ctx, "beta", strings.Repeat("c", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	pick, ticket, err := h.r.runtime.Capacity().SelectAcquire(
		capacity.Holder{Session: a.sessionHash, Route: a.endpointID}, a.CapacityTree(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Finish(capacity.Finish{})
	sel, _, err := h.r.CommitAllocation(ctx, a, pick)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(sel, h.now, nil, true)
	before, ok := h.r.AllocationEpoch("beta", "other")
	if !ok {
		t.Fatal("no allocation epoch for beta/other")
	}

	renamed := doc
	renamed.Groups = append([]routepolicy.Group(nil), doc.Groups...)
	for i := range renamed.Groups {
		if renamed.Groups[i].ID == "other" {
			renamed.Groups[i].Name = "Other renamed"
		}
	}
	h.mustPut(t, renamed)
	after, ok := h.r.AllocationEpoch("beta", "other")
	if !ok || after.Epoch != before.Epoch {
		t.Fatalf("cosmetic rename changed the epoch: %d -> %d", before.Epoch, after.Epoch)
	}
	if !h.r.AttemptAllowed(sel) || !h.r.AttemptTargetAllowed(sel, pick.Want.Provider) {
		t.Fatal("cosmetic publication invalidated the confirmed allocation path")
	}
	lease, _, err = h.r.BeginAttempt(ctx, sel, pick.Want.Provider)
	if err != nil || lease == nil {
		t.Fatalf("cosmetic publication rejected the ordinary attempt: lease=%v err=%v", lease, err)
	}
	lease.End()
}
