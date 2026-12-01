package session

// A same-target allocation success may commit its terminal transaction and
// still fail the post-commit read/confirm. That case is already durable: it
// must not reopen the session gate, and its retry may only redo the read and
// confirmation, never the terminal write.

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/store"
)

func TestAllocationCommittedReadbackFailureDoesNotGateOrRewrite(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("f3", 32)
	initial := h.prepare(t, "slotep", hash)
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(context.Background(), initial, pick)
	if err != nil {
		finishTicket(t, ticket)
		t.Fatal(err)
	}
	finishTicket(t, ticket)
	provider := pick.Want.Provider
	first := t16Attempt(t, h, sel, provider)
	out := t16Outcome(t, h, sel, first.Number, "completed", "yes", "")
	f := t16Finalization(sel, out, provider, first.Route.UpstreamModel, "completed", "yes", "")
	f.State = "not_needed"
	h.r.End(sel, h.now, nil, false)
	job, err := h.r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil || job == nil || job.facts == nil {
		t.Fatalf("prepare same-target allocation finalization: %+v %v", job, err)
	}

	// The terminal transaction commits, then its readback is canceled. The
	// accepted facts are already durable.
	ctx, cancel := context.WithCancel(context.Background())
	h.r.afterFinalizeStore = cancel
	if _, err := h.r.FinalizeCommittedOnce(ctx, job); err == nil {
		t.Fatal("canceled post-commit read unexpectedly succeeded")
	}
	cancel()
	h.r.afterFinalizeStore = nil
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("post-commit readback failure reopened the session gate")
	}

	// B may advance while A's read confirmation is still outstanding.
	b := h.prepare(t, "slotep", hash)
	bPick, bTicket := admissionPick(t, h.r, b)
	bSel, _, err := h.r.CommitAllocation(context.Background(), b, bPick)
	finishTicket(t, bTicket)
	if err != nil {
		t.Fatalf("next allocation turn after committed readback failure: %v", err)
	}
	h.r.End(bSel, h.now, nil, false)

	// The retry redoes only the readback. A second terminal transaction would
	// be a new commit, which the plan forbids after a committed write.
	writes := 0
	h.r.afterFinalizeStore = func() { writes++ }
	if err := h.r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatalf("committed readback retry: %v", err)
	}
	h.r.afterFinalizeStore = nil
	if writes != 0 {
		t.Fatal("post-commit readback retry re-ran the terminal transaction")
	}
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("post-commit readback retry reopened the session gate")
	}

	request, err := h.st.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil || request.Status != "completed" || request.FinalizationHash == nil {
		t.Fatalf("committed readback retry did not settle A: %+v %v", request, err)
	}
	attempts, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil || len(attempts) != 1 || attempts[0].Status != "completed" {
		t.Fatalf("committed readback retry rewrote A's attempt: %+v %v", attempts, err)
	}
	record, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 1 {
		t.Fatalf("committed readback retry rewrote A's allocation record: %+v %v", record, err)
	}
	state, err := h.st.LoadAllocationState(context.Background(), hash, "slotep")
	if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != bSel.RequestID {
		t.Fatalf("readback retry moved B's allocation head: %+v %v", state.HeadRequestID, err)
	}
	for _, binding := range state.Bindings {
		if binding.GroupID == "slot" && binding.Member != (store.AllocationMember{Kind: "provider", ID: provider}) {
			t.Fatalf("readback retry moved B's allocation binding: %+v", binding)
		}
	}
}
