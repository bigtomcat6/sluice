package session

// Terminal allocation publication must use the durable session head, not the
// transaction-instant BindingResult. A newer turn can commit its head between
// A's transaction and its in-memory sequence advance; A's old sequence would
// still pass the memory check and overwrite the live observation in that gap.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"sluice/internal/store"
)

func sameTargetFinalization(sel *RequestSelection, out store.AttemptOutcome) store.FailoverFinalization {
	f := t16Finalization(sel, out, "", "", "completed", "yes", "")
	f.State = "not_needed"
	return f
}

// A delivered same-target success proposes no member move, so BindingResult
// Owner is false even though this request is still the durable head. It must
// still publish its terminal live observation.
func TestAllocationSameTargetFinalizePublishesWhenStillHead(t *testing.T) {
	ctx := context.Background()
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("c4", 32))
	hash := strings.Repeat("c4", 32)
	sel, _ := t16ConfigLateEntryB(t, h, hash)
	second, _ := t16ConfigCompleteB(t, h, sel)
	h.r.End(sel, h.now, nil, false)
	before := t16Observation(t, h.r, hash, "slotep")
	job, err := h.r.PrepareFinalizeFailover(sel, sameTargetFinalization(sel, second), nil)
	if err != nil || job == nil || job.facts == nil {
		t.Fatalf("prepare same-target job = %+v, %v", job, err)
	}
	if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
		t.Fatalf("same-target finalization: %v", err)
	}
	if committed, done, result := job.finalizeProgress(); !committed || !done || result.Owner {
		t.Fatalf("fixture must exercise the Owner=false same-target path: committed=%v done=%v result=%+v", committed, done, result)
	}
	after := t16Observation(t, h.r, hash, "slotep")
	if after.AllocationRequestID != sel.RequestID || after.Allocation == nil || after.Allocation.State != "bound" ||
		after.allocationVersion <= before.allocationVersion {
		t.Fatalf("valid same-target success did not publish: before=%+v after=%+v", before, after)
	}
	request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
	if err != nil || request.Status != "completed" || request.FinalizationHash == nil {
		t.Fatalf("same-target terminal did not settle: %+v %v", request, err)
	}
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("same-target success opened a barrier")
	}
}

func TestAllocationFinalizeDoesNotPublishWithNewerReservation(t *testing.T) {
	ctx := context.Background()
	hash := strings.Repeat("c6", 32)
	h := newAllocationConfigHarness(t, t16ConfigDocument(), hash)
	initial, err := h.r.PrepareAllocation(ctx, "slotep", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
	finishTicket(t, ticket)
	if err != nil {
		t.Fatal(err)
	}
	lease := t16ConfigAttempt(t, h, sel, pick.Want.Provider)
	out := t16ConfigOutcome(h, sel, lease.Number, "completed", "yes", "")
	prompt, cached, output := int64(10), int64(0), int64(2)
	out.Usage = store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: t16String("complete")}
	f := t16Finalization(sel, out, lease.Route.ProviderID, lease.Route.UpstreamModel, "completed", "yes", "")
	f.State, f.Completion.Usage = "not_needed", out.Usage
	h.r.End(sel, h.now, nil, false)
	before := t16Observation(t, h.r, hash, "slotep")
	job, err := h.r.PrepareFinalizeFailover(sel, f, t16String("stop"))
	if err != nil {
		t.Fatal(err)
	}

	// Park B at the actual sequence reservation, before its store write. A
	// still reads itself as the durable head, but B could commit immediately
	// after that read without acquiring state.mu again.
	writes := 0
	h.r.afterFinalizeStore = func() {
		writes++
		job.state.mu.Lock()
		seq, err := job.state.reserveTurnSequence()
		next := job.state.nextSeq
		job.state.mu.Unlock()
		if err != nil || seq <= sel.Seq || next != sel.Seq {
			t.Fatalf("newer reservation: seq=%d next=%d A=%d err=%v", seq, next, sel.Seq, err)
		}
	}
	for range 2 {
		if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if committed, done, result := job.finalizeProgress(); !committed || !done || !result.Owner || writes != 1 {
		t.Fatalf("want a single owning terminal transaction: committed=%v done=%v result=%+v writes=%d", committed, done, result, writes)
	}
	detail, err := h.st.ReadHistoryDetail(ctx, sel.RequestID)
	if err != nil || detail.Request.Status != "completed" || detail.Request.FinalizationHash == nil || detail.Request.AttemptCount != 1 ||
		len(detail.Attempts) != 1 || detail.Attempts[0].Status != "completed" || detail.Allocation == nil || len(detail.Allocation.Attempts) != 1 {
		t.Fatalf("A's terminal history did not settle: %+v %v", detail, err)
	}
	if detail.Request.PromptTokens == nil || *detail.Request.PromptTokens != 10 || detail.Request.OutputTokens == nil || *detail.Request.OutputTokens != 2 ||
		detail.Attempts[0].PromptTokens == nil || *detail.Attempts[0].PromptTokens != 10 || detail.Attempts[0].OutputTokens == nil || *detail.Attempts[0].OutputTokens != 2 {
		t.Fatalf("A's terminal usage did not settle: %+v", detail)
	}
	if got := job.outcome.Load(); got != nil {
		t.Errorf("stale effective outcome published after B reserved: %+v", got)
	}
	after := t16Observation(t, h.r, hash, "slotep")
	if after.AllocationRequestID != before.AllocationRequestID || after.allocationVersion != before.allocationVersion || after.FinishReason != nil {
		t.Errorf("stale terminal publication after B reserved: before=%+v after=%+v", before, after)
	}
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("same-target finalization opened a barrier")
	}
}

// B commits a newer durable head after A's terminal transaction and before
// B's allocation admission advances nextSeq. A's same-target retry has
// Owner=false and its old sequence still matches nextSeq, so only the durable
// head can reject the stale live publication.
func TestAllocationFinalizeDoesNotPublishAcrossDurableHeadGap(t *testing.T) {
	ctx := context.Background()
	h := newAllocationConfigHarness(t, t16ConfigDocument(), strings.Repeat("c5", 32))
	hash := strings.Repeat("c5", 32)
	selA, _ := t16ConfigLateEntryB(t, h, hash)
	second, _ := t16ConfigCompleteB(t, h, selA)
	h.r.End(selA, h.now, nil, false)
	before := t16Observation(t, h.r, hash, "slotep")
	job, err := h.r.PrepareFinalizeFailover(selA, sameTargetFinalization(selA, second), nil)
	if err != nil || job == nil || job.facts == nil {
		t.Fatalf("prepare same-target job = %+v, %v", job, err)
	}

	// Prepare B on this goroutine, then let only its commit run. The hook is
	// after StartAllocationTurn's durable commit and before state.mu admits the
	// sequence in memory.
	initialB, err := h.r.PrepareAllocation(ctx, "slotep", hash, hotRequest(t, "assistant"), h.now)
	if err != nil {
		t.Fatalf("prepare next allocation: %v", err)
	}
	bPick, bTicket := admissionPick(t, h.r, initialB)
	committed := make(chan struct {
		sel *RequestSelection
		err error
	}, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	resumeOnce := sync.OnceFunc(func() { close(resume) })
	h.r.beforeAllocationLivePublish = func() {
		close(entered)
		<-resume
	}
	t.Cleanup(func() {
		h.r.beforeAllocationLivePublish = nil
		resumeOnce()
	})
	go func() {
		sel, _, err := h.r.CommitAllocation(ctx, initialB, bPick)
		committed <- struct {
			sel *RequestSelection
			err error
		}{sel, err}
	}()
	<-entered
	defer func() {
		finishTicket(t, bTicket)
		select {
		case <-resume:
		default:
			resumeOnce()
		}
	}()

	// Prove the gap: the durable head is no longer A while nextSeq is still A's.
	durable, err := h.st.LoadAllocationState(ctx, hash, "slotep")
	if err != nil || durable.HeadRequestID == nil || *durable.HeadRequestID == selA.RequestID {
		t.Fatalf("newer durable head did not commit before the gap: %+v %v", durable.HeadRequestID, err)
	}
	state := h.r.sessionState(hash, "slotep")
	if state == nil {
		t.Fatal("allocation session state is unavailable")
	}
	state.mu.Lock()
	seqBefore := state.nextSeq
	state.mu.Unlock()
	if seqBefore != selA.Seq {
		t.Fatalf("fixture sequence = %d, want A's %d", seqBefore, selA.Seq)
	}

	if err := h.r.RetryFinalizeFailover(ctx, job); err != nil {
		t.Fatalf("same-target retry in durable-head gap: %v", err)
	}
	if committed, done, result := job.finalizeProgress(); !committed || !done || result.Owner {
		t.Fatalf("gap retry must be non-owning: committed=%v done=%v result=%+v", committed, done, result)
	}
	after := t16Observation(t, h.r, hash, "slotep")
	if after.AllocationRequestID != selA.RequestID || after.allocationVersion != before.allocationVersion {
		t.Fatalf("stale terminal overwrote the observation across the durable head gap: before=%+v after=%+v", before, after)
	}
	if job.state.pendingCount.Load() != 0 {
		t.Fatal("same-target retry retained a barrier after settling")
	}
	request, err := h.st.LoadTurnRequest(ctx, selA.RequestID)
	if err != nil || request.Status != "completed" || request.FinalizationHash == nil {
		t.Fatalf("historic A terminal did not settle: %+v %v", request, err)
	}
	attempts, err := h.st.ReadAttempts(ctx, selA.RequestID)
	if err != nil || len(attempts) != 2 || attempts[1].Status != "completed" {
		t.Fatalf("historic A attempts did not settle: %+v %v", attempts, err)
	}
	record, err := h.st.LoadAllocationRecord(ctx, selA.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 2 {
		t.Fatalf("historic A allocation record lost counts: %+v %v", record, err)
	}

	// Let B finish its in-memory admission and verify the newer head remains
	// authoritative and the stale observation did not replace B's live state.
	resumeOnce()
	bResult := <-committed
	finishTicket(t, bTicket)
	bTicket = nil
	if bResult.err != nil || bResult.sel == nil {
		t.Fatalf("next allocation commit: %+v", bResult.err)
	}
	h.r.End(bResult.sel, h.now, nil, false)
	state.mu.Lock()
	seqAfter := state.nextSeq
	state.mu.Unlock()
	if seqAfter <= seqBefore {
		t.Fatalf("next allocation did not advance the in-memory sequence: %d -> %d", seqBefore, seqAfter)
	}
	live := t16Observation(t, h.r, hash, "slotep")
	if live.AllocationRequestID != bResult.sel.RequestID {
		t.Fatalf("live observation still belongs to the old head: %+v", live)
	}
	durable, err = h.st.LoadAllocationState(ctx, hash, "slotep")
	if err != nil || durable.HeadRequestID == nil || *durable.HeadRequestID != bResult.sel.RequestID {
		t.Fatalf("next allocation head changed: %+v %v", durable.HeadRequestID, err)
	}
}
