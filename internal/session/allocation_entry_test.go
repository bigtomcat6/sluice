package session

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func admissionEntryFailure(t *testing.T, h *admissionHarness, sel *RequestSelection) {
	t.Helper()
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, sel.Route.ProviderID)
	if err != nil {
		t.Fatalf("start legacy attempt: %v", err)
	}
	lease.End()
	finished := h.now.Add(50 * time.Millisecond).UnixMilli()
	code := "upstream_429"
	if err := h.r.FinishAttempt(context.Background(), store.AttemptOutcome{
		RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: finished,
		Status: "failed", CommitState: "no", ErrorCode: &code,
	}); err != nil {
		t.Fatalf("finish legacy attempt: %v", err)
	}
}

func begunLegacyA(t *testing.T, h *admissionHarness, hash string) *RequestSelection {
	t.Helper()
	sel, _, err := h.r.Begin(context.Background(), "legacya", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("begin legacy route: %v", err)
	}
	if sel.Route.ProviderID != "a" {
		t.Fatalf("legacy start = %s, want a", sel.Route.ProviderID)
	}
	admissionEntryFailure(t, h, sel)
	return sel
}

func begunLegacyOn(t *testing.T, r *Router, now time.Time, endpoint, hash string) *RequestSelection {
	t.Helper()
	ctx := context.Background()
	sel, _, err := r.Begin(ctx, endpoint, hash, hotRequest(t, "user"), now)
	if err != nil {
		t.Fatalf("begin legacy route %s: %v", endpoint, err)
	}
	lease, _, err := r.BeginAttempt(ctx, sel, sel.Route.ProviderID)
	if err != nil {
		t.Fatalf("start legacy attempt: %v", err)
	}
	lease.End()
	finished := now.Add(50 * time.Millisecond).UnixMilli()
	code := "upstream_429"
	if err := r.FinishAttempt(ctx, store.AttemptOutcome{
		RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: finished,
		Status: "failed", CommitState: "no", ErrorCode: &code,
	}); err != nil {
		t.Fatalf("finish legacy attempt: %v", err)
	}
	return sel
}

func allocationNodeForGroup(t *testing.T, items []routepolicy.ExecutionNode, group string) routepolicy.ExecutionNode {
	t.Helper()
	var walk func(routepolicy.ExecutionNode) (routepolicy.ExecutionNode, bool)
	walk = func(node routepolicy.ExecutionNode) (routepolicy.ExecutionNode, bool) {
		if node.Kind == routepolicy.KindAllocation && node.GroupID == group {
			return node, true
		}
		for _, child := range node.Children {
			if found, ok := walk(child); ok {
				return found, true
			}
		}
		return routepolicy.ExecutionNode{}, false
	}
	for _, item := range items {
		if found, ok := walk(item); ok {
			return found
		}
	}
	t.Fatalf("allocation group %s not found", group)
	return routepolicy.ExecutionNode{}
}

func providerNodeFor(t *testing.T, items []routepolicy.ExecutionNode, provider string) routepolicy.ExecutionNode {
	t.Helper()
	var walk func(routepolicy.ExecutionNode) (routepolicy.ExecutionNode, bool)
	walk = func(node routepolicy.ExecutionNode) (routepolicy.ExecutionNode, bool) {
		if node.Kind == routepolicy.ExecutionKindProvider && node.Card.Provider == provider {
			return node, true
		}
		for _, child := range node.Children {
			if found, ok := walk(child); ok {
				return found, true
			}
		}
		return routepolicy.ExecutionNode{}, false
	}
	for _, item := range items {
		if found, ok := walk(item); ok {
			return found
		}
	}
	t.Fatalf("provider %s not found", provider)
	return routepolicy.ExecutionNode{}
}

// allocationEntryPick builds a cursor-shaped selection from the real frozen
// execution tree. Each allocation group selects the next nested group, and the
// last one selects the provider leaf; the path keeps that actual nesting.
func allocationEntryPick(t *testing.T, a *AllocationAdmission, groups []string, provider string) capacity.Selection {
	t.Helper()
	if a == nil || len(groups) == 0 {
		t.Fatal("missing allocation proposal groups")
	}
	leaf := providerNodeFor(t, a.tree.Items, provider)
	path := make([]string, 0, len(groups)+1)
	decisions := make([]capacity.SelectDecision, 0, len(groups))
	for i, group := range groups {
		node := allocationNodeForGroup(t, a.tree.Items, group)
		memberKey := leaf.Key
		if i+1 < len(groups) {
			memberKey = allocationNodeForGroup(t, a.tree.Items, groups[i+1]).Key
		}
		path = append(path, node.Key)
		decisions = append(decisions, capacity.SelectDecision{NodeKey: node.Key, MemberKey: memberKey, Comparison: "ordered"})
	}
	path = append(path, leaf.Key)
	return capacity.Selection{
		Want:      capacity.Want{Provider: provider, Model: a.publicModel},
		Path:      path,
		Decisions: decisions,
		AsOf:      hotTime,
	}
}

func seedSlotBindingA(t *testing.T, h *admissionHarness, hash, endpoint string) {
	t.Helper()
	var epoch int64
	for _, item := range h.r.AllocationPublication().Epochs {
		if item.EndpointID == endpoint && item.GroupID == "slot" {
			epoch = item.Epoch
		}
	}
	if epoch < 1 {
		t.Fatalf("slot epoch unavailable for %s", endpoint)
	}
	// The binding may outlive its continuation (for example after the prior
	// request's terminal). Seeding only the node row keeps this test on T14's
	// late-entry contract without inventing a continuation or a prior head.
	if _, err := h.db.Exec(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,'slot','provider','a',?,1)`,
		hash, endpoint, epoch); err != nil {
		t.Fatalf("seed prior slot binding: %v", err)
	}
}

func TestAllocationAdmissionLateEntry(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy A keeps its prefix while a slot->inner proposal keeps the old slot binding", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("6", 64)
		seedSlotBindingA(t, h, hash, "legacya")
		sel := begunLegacyA(t, h, hash)
		if sel.AllocationFacts() != nil {
			t.Fatal("legacy selection unexpectedly carried allocation facts")
		}
		beforeRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || beforeRequest.AttemptCount != 1 || beforeRequest.ProviderID != "a" {
			t.Fatalf("legacy request = %+v, %v", beforeRequest, err)
		}
		beforeBinding, err := h.st.LoadTurnBinding(ctx, hash, "legacya")
		if err != nil {
			t.Fatal(err)
		}
		stateBefore, err := h.st.LoadAllocationState(ctx, hash, "legacya")
		if err != nil || stateBefore.HeadRequestID == nil || *stateBefore.HeadRequestID != sel.RequestID {
			t.Fatalf("initial allocation state = %+v, %v", stateBefore, err)
		}
		if len(stateBefore.Bindings) != 1 || stateBefore.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("prior slot binding = %+v", stateBefore.Bindings)
		}
		limitBefore := sel.AttemptLimit()

		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatalf("prepare entry: %v", err)
		}
		facts := sel.AllocationFacts()
		if entry == nil || facts == nil || entry.Facts() != facts {
			t.Fatal("entry did not attach one request fact object")
		}
		beforeFacts := facts.Snapshot()
		if len(beforeFacts.Attempts) != 1 || beforeFacts.Attempts[0].Scope != "legacy" || beforeFacts.Attempts[0].Path != nil {
			t.Fatalf("legacy attempt was relabelled: %+v", beforeFacts.Attempts)
		}
		if err := facts.BeginWait(allocationWaitCapacity, 2, h.now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := facts.EndWait(allocationWaitCapacity, 2, h.now.Add(time.Second+25*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
			t.Fatal(err)
		}
		live := h.r.Observations()
		if len(live) != 1 || live[0].AllocationRequestID != sel.RequestID || live[0].Allocation == nil ||
			live[0].Allocation.State != "unassigned" || len(live[0].Allocation.Waits) != 1 {
			t.Fatalf("pre-entry live facts = %+v", live)
		}
		tree := entry.CapacityTree(nil)
		var bound *capacity.SelectNode
		var walk func(capacity.SelectNode)
		walk = func(node capacity.SelectNode) {
			if node.Key == allocationNodeForGroup(t, entry.tree.Items, "slot").Key {
				copied := node
				bound = &copied
			}
			for _, child := range node.Children {
				walk(child)
			}
		}
		walk(tree)
		if bound == nil || bound.Kind != "bound" || len(bound.Children) != 1 || bound.Children[0].Want == nil || bound.Children[0].Want.Provider != "a" {
			t.Fatalf("late admission exposed a slot capacity fallback: %+v", tree)
		}
		if sel.AttemptLimit() != limitBefore {
			t.Fatal("entry reset the real attempt budget")
		}
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		got, key, err := h.r.CommitAllocation(ctx, entry, proposal)
		if err != nil {
			t.Fatalf("commit entry: %v", err)
		}
		if got != sel {
			t.Fatal("entry created a new request selection")
		}
		if key == "" {
			t.Fatal("entry did not return the selected credential")
		}
		if sel.AttemptLimit() != limitBefore || sel.AllocationFacts() != facts {
			t.Fatal("entry changed the original lifecycle")
		}
		if entry.actualPath == nil {
			t.Fatal("entry did not retain the actual proposal path")
		}
		if node := entry.actualPath.Nodes[0]; node.Member != (store.AllocationMember{Kind: "group", ID: "inner"}) || node.BindingRevision != 1 {
			t.Fatalf("actual slot proposal = %+v", node)
		}
		if node := entry.actualPath.Nodes[1]; node.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || node.BindingRevision != 1 {
			t.Fatalf("actual inner proposal = %+v", node)
		}

		afterFacts := facts.Snapshot()
		if afterFacts.Sequence <= beforeFacts.Sequence {
			t.Fatalf("entry sequence did not advance: %d -> %d", beforeFacts.Sequence, afterFacts.Sequence)
		}
		if afterFacts.Path != nil {
			t.Fatalf("entry published an unconfirmed proposal path: %+v", afterFacts.Path)
		}
		if len(afterFacts.Attempts) != 1 || afterFacts.Attempts[0].Scope != "legacy" || afterFacts.Attempts[0].Path != nil {
			t.Fatalf("entry lost or relabelled the legacy prefix: %+v", afterFacts.Attempts)
		}
		if len(afterFacts.Waits) != 1 || afterFacts.Waits[0].Kind != allocationWaitCapacity || afterFacts.Waits[0].ElapsedMS != 25 {
			t.Fatalf("entry lost the wait fact: %+v", afterFacts.Waits)
		}
		afterRecord, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || afterRecord == nil || afterRecord.Sequence != afterFacts.Sequence ||
			afterRecord.Path != nil || len(afterRecord.Attempts) != 1 || afterRecord.Attempts[0].Scope != "legacy" ||
			len(afterRecord.Waits) != 1 {
			t.Fatalf("stored entry observation = %+v, %v", afterRecord, err)
		}
		live = h.r.Observations()
		if len(live) != 1 || live[0].AllocationRequestID != sel.RequestID || live[0].Allocation == nil ||
			live[0].Allocation.Sequence != afterFacts.Sequence || live[0].Allocation.Path != nil {
			t.Fatalf("live entry facts = %+v", live)
		}

		stateAfter, err := h.st.LoadAllocationState(ctx, hash, "legacya")
		if err != nil {
			t.Fatal(err)
		}
		byGroup := map[string]store.AllocationStep{}
		for _, binding := range stateAfter.Bindings {
			byGroup[binding.GroupID] = binding
		}
		if got := byGroup["slot"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || got.BindingRevision != 1 {
			t.Fatalf("slot binding changed: %+v", got)
		}
		if got := byGroup["inner"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
			t.Fatalf("inner binding = %+v", got)
		}
		if !equalAdmissionPath(stateAfter.Continuation, stateBefore.Continuation) {
			t.Fatalf("entry changed the prior continuation: %+v -> %+v", stateBefore.Continuation, stateAfter.Continuation)
		}
		if stateAfter.HeadRequestID == nil || *stateAfter.HeadRequestID != sel.RequestID {
			t.Fatalf("entry changed the head: %+v", stateAfter.HeadRequestID)
		}
		afterRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || afterRequest.Status != "inflight" || afterRequest.AttemptCount != beforeRequest.AttemptCount ||
			afterRequest.ProviderID != beforeRequest.ProviderID || afterRequest.StartedAtMS != beforeRequest.StartedAtMS {
			t.Fatalf("entry changed request metadata: before=%+v after=%+v err=%v", beforeRequest, afterRequest, err)
		}
		afterBinding, err := h.st.LoadTurnBinding(ctx, hash, "legacya")
		if err != nil || afterBinding != beforeBinding {
			t.Fatalf("entry changed the session binding: %+v, %v", afterBinding, err)
		}
		if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_records WHERE session_hash=? AND endpoint_id=?`, hash, "legacya"); n != 1 {
			t.Fatalf("entry created request rows: %d", n)
		}
	})

	t.Run("persisted allocation facts keep the old confirmed path and advance without inventing attempts", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("7", 64)
		initial := h.prepare(t, "slotep", hash)
		pick, ticket := admissionPick(t, h.r, initial)
		sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
		if err != nil {
			t.Fatal(err)
		}
		finishTicket(t, ticket)

		facts := sel.AllocationFacts()
		beforeRecord, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || beforeRecord == nil || beforeRecord.Path == nil || len(beforeRecord.Attempts) != 0 {
			t.Fatalf("initial observation = %+v, %v", beforeRecord, err)
		}
		beforeRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || beforeRequest.AttemptCount != 0 {
			t.Fatalf("initial request = %+v, %v", beforeRequest, err)
		}
		beforeBinding, err := h.st.LoadTurnBinding(ctx, hash, "slotep")
		if err != nil {
			t.Fatal(err)
		}
		stateBefore, err := h.st.LoadAllocationState(ctx, hash, "slotep")
		if err != nil || stateBefore.Continuation == nil {
			t.Fatalf("initial allocation state = %+v, %v", stateBefore, err)
		}
		limitBefore := sel.AttemptLimit()

		if err := facts.BeginWait(allocationWaitCapacity, 1, h.now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := facts.EndWait(allocationWaitCapacity, 1, h.now.Add(time.Second+25*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
			t.Fatal(err)
		}
		flushed, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || flushed == nil || flushed.Sequence <= beforeRecord.Sequence || len(flushed.Waits) != 1 {
			t.Fatalf("flushed wait facts = %+v, %v", flushed, err)
		}
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatalf("prepare entry: %v", err)
		}
		if sel.AllocationFacts() != facts || entry.Facts() != facts {
			t.Fatal("entry did not reuse the original request facts")
		}
		if len(facts.Snapshot().Attempts) != 0 {
			t.Fatalf("entry invented attempt evidence: %+v", facts.Snapshot().Attempts)
		}
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		got, _, err := h.r.CommitAllocation(ctx, entry, proposal)
		if err != nil {
			t.Fatalf("commit entry: %v", err)
		}
		if got != sel || sel.AttemptLimit() != limitBefore {
			t.Fatal("entry changed the original selection or budget")
		}
		afterFacts := facts.Snapshot()
		if afterFacts.Sequence <= flushed.Sequence || afterFacts.Path == nil || !equalAdmissionPath(afterFacts.Path, beforeRecord.Path) {
			t.Fatalf("entry facts = %+v, want the old confirmed path %+v", afterFacts, beforeRecord.Path)
		}
		if len(afterFacts.Attempts) != 0 {
			t.Fatalf("entry invented attempt evidence: %+v", afterFacts.Attempts)
		}
		if len(afterFacts.Waits) != 1 || afterFacts.Waits[0].ElapsedMS != 25 {
			t.Fatalf("entry lost the wait fact: %+v", afterFacts.Waits)
		}
		afterRecord, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || afterRecord == nil || afterRecord.Sequence != afterFacts.Sequence ||
			!equalAdmissionPath(afterRecord.Path, beforeRecord.Path) || len(afterRecord.Attempts) != 0 || len(afterRecord.Waits) != 1 {
			t.Fatalf("stored entry observation = %+v, %v", afterRecord, err)
		}
		stateAfter, err := h.st.LoadAllocationState(ctx, hash, "slotep")
		if err != nil {
			t.Fatal(err)
		}
		byGroup := map[string]store.AllocationStep{}
		for _, binding := range stateAfter.Bindings {
			byGroup[binding.GroupID] = binding
		}
		if got := byGroup["slot"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || got.BindingRevision != 1 {
			t.Fatalf("slot binding changed: %+v", got)
		}
		if got := byGroup["inner"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
			t.Fatalf("inner binding = %+v", got)
		}
		if !equalAdmissionPath(stateAfter.Continuation, stateBefore.Continuation) {
			t.Fatalf("entry changed the continuation: %+v -> %+v", stateBefore.Continuation, stateAfter.Continuation)
		}
		afterRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || afterRequest.Status != "inflight" || afterRequest.AttemptCount != 0 ||
			afterRequest.ProviderID != beforeRequest.ProviderID || afterRequest.StartedAtMS != beforeRequest.StartedAtMS {
			t.Fatalf("entry changed request metadata: before=%+v after=%+v err=%v", beforeRequest, afterRequest, err)
		}
		afterBinding, err := h.st.LoadTurnBinding(ctx, hash, "slotep")
		if err != nil || afterBinding != beforeBinding {
			t.Fatalf("entry changed the session binding: %+v, %v", afterBinding, err)
		}
		if entry.actualPath == nil || entry.actualPath.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "inner"}) {
			t.Fatalf("actual proposal path = %+v", entry.actualPath)
		}
	})
}

func TestAllocationAdmissionLateEntryFailClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("an entry that cannot prove the attempt prefix fails closed", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("a", 64)
		initial := h.prepare(t, "slotep", hash)
		pick, ticket := admissionPick(t, h.r, initial)
		sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
		if err != nil {
			t.Fatal(err)
		}
		finishTicket(t, ticket)
		admissionEntryFailure(t, h, sel)
		// StartAttempt writes the real per-attempt snapshot, and a later
		// metadata-only write merges instead of replacing: RecordAllocation can
		// no longer strip that evidence. The fail-closed case is an entry whose
		// in-memory facts no longer account for the durable attempt prefix.
		facts := sel.AllocationFacts()
		facts.mu.Lock()
		facts.attempts = nil
		facts.bumpLocked()
		unproven := facts.snapshotLocked()
		facts.mu.Unlock()
		unproven.Sequence++
		unproven.Attempts = nil
		if err := h.st.RecordAllocation(ctx, sel.RequestID, unproven); err != nil {
			t.Fatal(err)
		}
		preserved, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || preserved == nil || len(preserved.Attempts) != 1 ||
			preserved.Attempts[0].Number != 1 || preserved.Attempts[0].Path == nil {
			t.Fatalf("metadata write dropped the durable attempt evidence: %+v, %v", preserved, err)
		}
		if _, err := h.r.PrepareAllocationEntry(ctx, sel); !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("unproven allocation attempt entry = %v", err)
		}
		if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, hash, "slotep"); n != 1 {
			t.Fatalf("unproven entry wrote %d bindings", n)
		}
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "inflight" || request.AttemptCount != 1 || request.ProviderID != "a" {
			t.Fatalf("unproven entry changed the request: %+v, %v", request, err)
		}
		record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || !reflect.DeepEqual(record, preserved) {
			t.Fatalf("unproven entry changed the observation: %+v -> %+v, %v", preserved, record, err)
		}
	})

	t.Run("a send row without a durable per-attempt snapshot fails closed", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("b", 64)
		initial := h.prepare(t, "slotep", hash)
		pick, ticket := admissionPick(t, h.r, initial)
		sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
		if err != nil {
			t.Fatal(err)
		}
		finishTicket(t, ticket)
		admissionEntryFailure(t, h, sel)
		if _, err := h.db.Exec(`UPDATE request_allocations SET record_json=json_set(record_json,'$.attempts',json('[]')) WHERE request_id=?`, sel.RequestID); err != nil {
			t.Fatal(err)
		}
		if record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID); !errors.Is(err, store.ErrAllocationConflict) {
			t.Errorf("load inferred provenance for a send without a snapshot: %+v, %v", record, err)
		}
		if _, err := h.r.PrepareAllocationEntry(ctx, sel); !errors.Is(err, store.ErrAllocationConflict) {
			t.Errorf("re-entry accepted a send without a durable snapshot: %v", err)
		}
		// Without the live owner, the first-entry loader must also fail closed.
		sel.allocationFacts = nil
		if _, err := h.r.PrepareAllocationEntry(ctx, sel); !errors.Is(err, store.ErrAllocationConflict) {
			t.Errorf("first entry accepted a send without a durable snapshot: %v", err)
		}
	})

	t.Run("new head is not claimed and freshness keeps the budget", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("8", 64)
		sel := begunLegacyA(t, h, hash)
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatal(err)
		}
		facts := entry.Facts()
		before := facts.Snapshot()
		limit := sel.AttemptLimit()
		if _, _, err := h.r.Begin(ctx, "legacya", hash, hotRequest(t, "user"), h.now); err != nil {
			t.Fatalf("start newer head: %v", err)
		}
		if err := h.r.RefreshAllocation(ctx, entry); !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("refresh after new head = %v", err)
		}
		if entry.expectedHead == nil || *entry.expectedHead != sel.RequestID {
			t.Fatalf("refresh claimed a newer head: %v", entry.expectedHead)
		}
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		_, _, err = h.r.CommitAllocation(ctx, entry, proposal)
		if !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("entry after new head = %v", err)
		}
		if sel.AttemptLimit() != limit || entry.Facts() != facts || facts.Snapshot().Sequence < before.Sequence {
			t.Fatal("failed entry changed the original budget or facts")
		}
		if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, hash, "legacya"); n != 0 {
			t.Fatalf("failed entry wrote %d bindings", n)
		}
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "inflight" || request.AttemptCount != 1 {
			t.Fatalf("failed entry ended the original request: %+v, %v", request, err)
		}
	})

	t.Run("terminal request conflicts without a zero-send local end", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("9", 64)
		sel := begunLegacyA(t, h, hash)
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatal(err)
		}
		finished := h.now.Add(100 * time.Millisecond).UnixMilli()
		if err := h.st.Complete(ctx, store.Completion{RequestID: sel.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: &finished}); err != nil {
			t.Fatal(err)
		}
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		if _, _, err := h.r.CommitAllocation(ctx, entry, proposal); !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("entry after terminal = %v", err)
		}
		if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, hash, "legacya"); n != 0 {
			t.Fatalf("terminal entry wrote %d bindings", n)
		}
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "completed" || request.AttemptCount != 1 {
			t.Fatalf("terminal entry rewrote the request: %+v, %v", request, err)
		}
		record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || record != nil {
			t.Fatalf("terminal entry wrote a zero-send observation: %+v, %v", record, err)
		}
	})

	t.Run("pending publication and cancellation leave the original lifecycle", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("b", 64)
		sel := begunLegacyA(t, h, hash)
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatal(err)
		}
		h.r.storeAllocationPublication(AllocationPublicationPending, strings.Repeat("d", 64), nil)
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		_, _, err = h.r.CommitAllocation(ctx, entry, proposal)
		var se *Error
		if !errors.As(err, &se) || se.Code != CodeAllocationPublicationPending {
			t.Fatalf("entry during pending publication = %v", err)
		}
		h.r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("d", 64), nil)
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := h.r.CommitAllocation(cancelCtx, entry, proposal); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled entry = %v", err)
		}
		if err := h.r.EndAllocationAdmission(ctx, entry, "cancelled"); err != nil {
			t.Fatalf("late admission cleanup: %v", err)
		}
		facts := entry.Facts()
		if facts == nil || len(facts.Snapshot().Attempts) != 1 || facts.Snapshot().Attempts[0].Scope != "legacy" {
			t.Fatalf("late cleanup lost the legacy attempt: %+v", facts.Snapshot())
		}
		request, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil || request.Status != "inflight" || request.AttemptCount != 1 {
			t.Fatalf("late cleanup ended the original request: %+v, %v", request, err)
		}
		if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=?`, hash, "legacya"); n != 0 {
			t.Fatalf("cancelled entry wrote %d bindings", n)
		}
		record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || record != nil {
			t.Fatalf("late cleanup wrote a zero-send observation: %+v, %v", record, err)
		}
	})
}

func TestAllocationAdmissionEntryStaleRevisionRereads(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("c", 64)
	initial := h.prepare(t, "slotep", hash)
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
	if err != nil {
		t.Fatal(err)
	}
	finishTicket(t, ticket)
	entry, err := h.r.PrepareAllocationEntry(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	facts := entry.Facts()
	before := facts.Snapshot()
	limit := sel.AttemptLimit()
	if _, err := h.db.Exec(`UPDATE allocation_bindings SET revision=revision+1 WHERE session_hash=? AND endpoint_id=? AND group_id='slot'`, hash, "slotep"); err != nil {
		t.Fatal(err)
	}
	proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
	if _, _, err := h.r.CommitAllocation(ctx, entry, proposal); !errors.Is(err, store.ErrAllocationConflict) {
		t.Fatalf("stale revision entry = %v", err)
	}
	if entry.Facts() != facts || sel.AttemptLimit() != limit || facts.Snapshot().Sequence < before.Sequence {
		t.Fatal("stale entry changed the original budget or facts")
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='inner'`, hash, "slotep"); n != 0 {
		t.Fatalf("stale entry wrote %d inner bindings", n)
	}
	if err := h.r.RefreshAllocation(ctx, entry); err != nil {
		t.Fatalf("refresh after stale revision: %v", err)
	}
	if tree := entry.CapacityTree(nil); tree.Kind != "bound" || len(tree.Children) != 1 {
		t.Fatalf("refresh exposed a capacity member change: %+v", tree)
	}
	if facts.Snapshot().Sequence < before.Sequence || entry.Facts() != facts || sel.AttemptLimit() != limit {
		t.Fatal("refresh dropped the original facts or budget")
	}
	got, _, err := h.r.CommitAllocation(ctx, entry, proposal)
	if err != nil {
		t.Fatalf("retry entry: %v", err)
	}
	if got != sel || entry.actualPath == nil || entry.actualPath.Nodes[0].BindingRevision != 2 {
		t.Fatalf("retry actual path = %+v", entry.actualPath)
	}
	state, err := h.st.LoadAllocationState(ctx, hash, "slotep")
	if err != nil {
		t.Fatal(err)
	}
	byGroup := map[string]store.AllocationStep{}
	for _, binding := range state.Bindings {
		byGroup[binding.GroupID] = binding
	}
	if got := byGroup["slot"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "a"}) || got.BindingRevision != 2 {
		t.Fatalf("retry outer binding = %+v", got)
	}
	if got := byGroup["inner"]; got.Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || got.BindingRevision != 1 {
		t.Fatalf("retry inner binding = %+v", got)
	}
}

func TestAllocationAdmissionEntryLiveSnapshotVersionPair(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "slotep", strings.Repeat("d", 64))
	pick, ticket := admissionPick(t, h.r, a)
	sel, _, err := h.r.CommitAllocation(ctx, a, pick)
	finishTicket(t, ticket)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := h.r.PrepareAllocationEntry(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
	captured, resume := pauseAllocationLivePublish(t, h.r)
	done := make(chan error, 1)
	go func() {
		got, _, err := h.r.CommitAllocation(ctx, entry, proposal)
		if err == nil && got != sel {
			err = errors.New("entry replaced the request selection")
		}
		done <- err
	}()
	select {
	case <-captured:
	case err := <-done:
		t.Fatalf("entry returned before its live snapshot barrier: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("entry did not reach its live snapshot barrier")
	}
	facts := entry.Facts()
	if err := facts.BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait(allocationWaitCapacity, 1, h.now.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	// Capture the newer Flush too, but let Entry publish first. A torn Entry
	// pair would label its old record with this Flush's version and suppress it.
	flushCaptured, resumeFlush := pauseAllocationLivePublish(t, h.r)
	flushDone := make(chan error, 1)
	go func() { flushDone <- h.r.FlushAllocationFacts(ctx, facts) }()
	select {
	case <-flushCaptured:
	case err := <-flushDone:
		t.Fatalf("Flush returned before its live snapshot barrier: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Flush did not reach its live snapshot barrier")
	}
	resume()
	if err := <-done; err != nil {
		t.Fatalf("entry after newer Flush: %v", err)
	}
	resumeFlush()
	if err := <-flushDone; err != nil {
		t.Fatalf("Flush after entry: %v", err)
	}
	for i := 0; i < 3; i++ {
		assertAllocationLiveWait(t, h, facts, 4)
		if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
			t.Fatalf("repeat Flush: %v", err)
		}
	}
}

func TestAllocationAdmissionEntryObservationMerge(t *testing.T) {
	path := store.AllocationPath{
		Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}},
		Nodes: []store.AllocationStep{{
			NodeKey: "route[0]/group:g", GroupID: "g",
			Member:    store.AllocationMember{Kind: "provider", ID: "a"},
			RuleEpoch: 1, BindingRevision: 1,
		}},
	}
	facts := newAllocationFacts("alpha", strings.Repeat("d", 64), strings.Repeat("a", 32))
	facts.commit(path)
	if err := facts.BeginWait(allocationWaitCapacity, 2, hotTime); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait(allocationWaitCapacity, 2, hotTime.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	before := facts.Snapshot()
	older := store.AllocationRecord{
		Version: 1, Sequence: 1, Scope: allocationScope, State: "bound", Reason: "initial",
		Path: &path,
	}
	facts.adoptEntryObservation(older)
	after := facts.Snapshot()
	if after.Sequence != before.Sequence || len(after.Waits) != 1 || after.Waits[0].ElapsedMS != 25 {
		t.Fatalf("stale entry result overwrote newer facts: before=%+v after=%+v", before, after)
	}
	if after.Path == nil || !equalAdmissionPath(after.Path, &path) {
		t.Fatalf("stale entry result lost the confirmed path: %+v", after.Path)
	}
	delta := older
	delta.Sequence = after.Sequence + 1
	delta.Waits = []store.AllocationWait{{Attempt: 2, Kind: allocationWait429, ElapsedMS: 10}}
	facts.adoptEntryObservation(delta)
	want := append(after.Waits, delta.Waits...)
	if got := facts.Snapshot().Waits; !reflect.DeepEqual(got, want) {
		t.Fatalf("entry delta dropped an unchanged wait: got %+v, want %+v", got, want)
	}
}

func TestAllocationReentryAfterCoolingLegacyKeepsWaits(t *testing.T) {
	ctx := context.Background()
	h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Group: "outer"}, {Provider: "c"}, {Group: "second"}}, func(doc *credentials.RouterDocument) {
		outer := allocationConfigGroup(doc, "outer")
		outer.Mode = "sequential"
		outer.Members = []routepolicy.Card{{Provider: "a"}}
		doc.Groups = append(doc.Groups, routepolicy.Group{ID: "second", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "b"}}})
	})
	initial, err := h.r.PrepareAllocation(ctx, "alpha", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	pick, ticket := admissionPick(t, h.r, initial)
	sel, _, err := h.r.CommitAllocation(ctx, initial, pick)
	finishTicket(t, ticket)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := h.r.BeginAttempt(ctx, sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
	if err := h.r.FinishAttempt(ctx, store.AttemptOutcome{RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: h.now.UnixMilli(), Status: "failed", CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
	facts := sel.AllocationFacts()
	addWait := func(kind string, attempt int64, at time.Duration) {
		t.Helper()
		if err := facts.BeginWait(kind, attempt, h.now); err != nil {
			t.Fatal(err)
		}
		if err := facts.EndWait(kind, attempt, h.now.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	addWait(allocationWait429, 1, 25*time.Millisecond)
	if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
		t.Fatal(err)
	}
	key := sel.allocation.cursor[len(sel.allocation.cursor)-1]
	node, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: allocationAdvanceHTTP})
	if err != nil {
		t.Fatal(err)
	}
	coolingKey, ok := allocationLeafKey(node, "c")
	if !ok {
		t.Fatalf("expected legacy leaf c, got %+v", node)
	}
	advance := AllocationAdvance{Key: coolingKey, Cause: allocationAdvanceHealth}
	var raw string
	if err := h.db.QueryRow(`SELECT record_json FROM request_allocations WHERE request_id=?`, sel.RequestID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE request_allocations SET record_json=json_set(record_json,'$.attempts',json('[]')) WHERE request_id=?`, sel.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, advance); !errors.Is(err, store.ErrAllocationConflict) {
		t.Fatalf("re-entry accepted a missing snapshot: %v", err)
	}
	if _, err := h.db.Exec(`UPDATE request_allocations SET record_json=? WHERE request_id=?`, raw, sel.RequestID); err != nil {
		t.Fatal(err)
	}
	entry, next, err := h.r.PrepareAllocationEntryAt(ctx, sel, advance)
	if err != nil || entry == nil {
		t.Fatalf("prepare re-entry: %v, %v", entry, err)
	}
	addWait(allocationWaitCapacity, 2, 30*time.Millisecond)
	pick, ticket, err = h.r.runtime.Capacity().SelectAcquire(admissionHolder(entry), next)
	if err != nil || pick.Want.Provider != "b" {
		t.Fatalf("re-entry capacity pick: %+v, %v", pick, err)
	}
	defer finishTicket(t, ticket)
	if _, _, err := h.r.CommitAllocation(ctx, entry, pick); err != nil {
		t.Fatal(err)
	}
	want := []store.AllocationWait{{Attempt: 1, Kind: "upstream_429", ElapsedMS: 25}, {Attempt: 2, Kind: "capacity", ElapsedMS: 30}}
	if live := facts.Snapshot(); !reflect.DeepEqual(live.Waits, want) || len(live.Attempts) != 1 || live.Attempts[0].Path == nil {
		t.Fatalf("live re-entry lost attempt or wait evidence: %+v", live)
	}
	if durable, err := h.st.LoadAllocationRecord(ctx, sel.RequestID); err != nil || durable == nil || !reflect.DeepEqual(durable.Waits, want) {
		t.Fatalf("durable waits = %+v, %v", durable, err)
	}
}

// allocationEntryRuleDocument makes the route enter an allocation node only
// after a legacy provider start, so an HTTP fallback exercises late entry.
func allocationEntryRuleDocument(mutate func(*credentials.RouterDocument)) credentials.RouterDocument {
	doc := allocationConfigDocument()
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Group: "outer"}, {Provider: "b"}}
	outer := allocationConfigGroup(&doc, "outer")
	outer.Mode = "sequential"
	outer.Members = []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}
	if mutate != nil {
		mutate(&doc)
	}
	return doc
}

// TestAllocationEntryRejectsChangedRuleIdentity proves a late entry checks the
// frozen rule identity it captured at admission instead of pairing the old
// execution tree with the current epoch. Cosmetic rename/limits/TTL edits keep
// the identity and therefore stay legal.
func TestAllocationEntryRejectsChangedRuleIdentity(t *testing.T) {
	ctx := context.Background()

	t.Run("removed old member with a new epoch is rejected", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationEntryRuleDocument(nil), strings.Repeat("2", 64))
		h.r.resolve = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
		hash := strings.Repeat("a", 64)
		sel := begunLegacyOn(t, h.r, h.now, "alpha", hash)
		oldEpoch, ok := h.r.AllocationEpoch("alpha", "outer")
		if !ok {
			t.Fatal("outer epoch unavailable")
		}
		h.mustPut(t, allocationEntryRuleDocument(func(doc *credentials.RouterDocument) {
			allocationConfigGroup(doc, "outer").Members = []routepolicy.Card{{Provider: "c"}}
		}))
		newEpoch, ok := h.r.AllocationEpoch("alpha", "outer")
		if !ok || newEpoch.Epoch == oldEpoch.Epoch {
			t.Fatalf("material rule change did not advance the epoch: %+v -> %+v", oldEpoch, newEpoch)
		}

		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err == nil {
			proposal := allocationEntryPick(t, entry, []string{"outer"}, "b")
			_, _, err = h.r.CommitAllocation(ctx, entry, proposal)
		}
		if err == nil {
			t.Fatal("late entry committed the old outer->b tree using the new rule epoch")
		}
		var se *Error
		if !errors.As(err, &se) || se.Code != CodeConfigConflict {
			t.Fatalf("stale rule identity error = %v, want %s", err, CodeConfigConflict)
		}
		state, loadErr := h.st.LoadAllocationState(ctx, hash, "alpha")
		if loadErr != nil || state.HeadRequestID == nil || *state.HeadRequestID != sel.RequestID || len(state.Bindings) != 0 {
			t.Fatalf("stale entry wrote durable allocation state: %+v, %v", state, loadErr)
		}
	})

	t.Run("rename limits and ttl keep the same rule identity", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationEntryRuleDocument(nil), strings.Repeat("2", 64))
		h.r.resolve = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
		hash := strings.Repeat("b", 64)
		sel := begunLegacyOn(t, h.r, h.now, "alpha", hash)
		oldEpoch, ok := h.r.AllocationEpoch("alpha", "outer")
		if !ok {
			t.Fatal("outer epoch unavailable")
		}
		h.mustPut(t, allocationEntryRuleDocument(func(doc *credentials.RouterDocument) {
			doc.Groups[0].Name = "Renamed"
			allocationConfigGroup(doc, "outer").Name = "Outer renamed"
			doc.Providers[1].Name = "B renamed"
			ttl := 900
			doc.Providers[1].CacheTTLSeconds = &ttl
			concurrency := 2
			doc.Providers[1].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
		}))
		newEpoch, ok := h.r.AllocationEpoch("alpha", "outer")
		if !ok || newEpoch.Epoch != oldEpoch.Epoch || newEpoch.Fingerprint != oldEpoch.Fingerprint {
			t.Fatalf("cosmetic publication moved the rule identity: %+v -> %+v", oldEpoch, newEpoch)
		}
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatalf("cosmetic publication rejected a legal late entry: %v", err)
		}
		proposal := allocationEntryPick(t, entry, []string{"outer"}, "b")
		if _, _, err := h.r.CommitAllocation(ctx, entry, proposal); err != nil {
			t.Fatalf("commit after cosmetic publication: %v", err)
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "alpha")
		if err != nil || len(state.Bindings) != 1 ||
			state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("legal late entry binding = %+v, %v", state.Bindings, err)
		}
	})
}

// TestAllocationLiveOwnershipMovesToNewLegacyHead reproduces the review's
// legacy-head interleaving: a new Begin must clear the prior request's live
// allocation ownership, the new Entry must publish, and the old request's
// Flush must never rewrite the newer live observation.
func TestAllocationLiveOwnershipMovesToNewLegacyHead(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("c", 64)
	first := begunLegacyOn(t, h.r, h.now, "legacya", hash)
	a1, err := h.r.PrepareAllocationEntry(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(ctx, a1.Facts()); err != nil {
		t.Fatal(err)
	}

	second := begunLegacyOn(t, h.r, h.now, "legacya", hash)
	a2, err := h.r.PrepareAllocationEntry(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	pick := allocationEntryPick(t, a2, []string{"slot", "inner"}, "b")
	if _, _, err := h.r.CommitAllocation(ctx, a2, pick); err != nil {
		t.Fatalf("new head entry: %v", err)
	}
	obs := h.r.Observations()
	if len(obs) != 1 || obs[0].AllocationRequestID != second.RequestID || obs[0].Allocation == nil {
		t.Fatalf("new head %s cannot publish its live facts: %+v", second.RequestID, obs)
	}
	if err := a1.Facts().BeginWait(allocationWaitCapacity, 2, h.now); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(ctx, a1.Facts()); err != nil {
		t.Fatal(err)
	}
	obs = h.r.Observations()
	if len(obs) != 1 || obs[0].AllocationRequestID != second.RequestID || obs[0].Allocation == nil ||
		obs[0].Allocation.State == "waiting_capacity" {
		t.Fatalf("old request Flush rewrote the newer live observation: %+v", obs)
	}
}

func newAllocationPrefixHarness(t *testing.T, route []routepolicy.Card, mutate func(*credentials.RouterDocument)) (*allocationConfigHarness, string) {
	t.Helper()
	doc := allocationConfigDocument()
	doc.Links[0].Route = route
	if mutate != nil {
		mutate(&doc)
	}
	h := newAllocationConfigHarness(t, doc, strings.Repeat("f", 64))
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
	requireAllocationReady(t, h.r)
	current := store.EndpointSelection{EndpointID: "alpha", ProviderID: "c", Generation: 1, SelectedAtMS: h.now.UnixMilli()}
	h.r.selections["alpha"].current.Store(&current)
	return h, strings.Repeat("4", 64)
}

func beginAllocationPrefix(t *testing.T, h *allocationConfigHarness, hash string) *RequestSelection {
	t.Helper()
	sel, _, err := h.r.Begin(context.Background(), "alpha", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("begin prefix route: %v", err)
	}
	if sel.Route.ProviderID != "c" {
		t.Fatalf("prefix start = %s, want c", sel.Route.ProviderID)
	}
	return sel
}

func TestAllocationPrefixPostReadOwnership(t *testing.T) {
	for _, change := range []string{"new head", "ended", "pending", "replaced cell", "publication pending", "changed epoch", "changed target"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			route := []routepolicy.Card{{Provider: "c"}, {Provider: "b"}, {Provider: "a"}, {Group: "outer"}}
			h, hash := newAllocationPrefixHarness(t, route, nil)
			sel := beginAllocationPrefix(t, h, hash)
			defer h.r.End(sel, h.now, nil, false)
			if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth}); err != nil {
				t.Fatal(err)
			}
			facts, run := sel.allocationFacts, sel.allocation
			before := facts.Snapshot()
			run.mu.Lock()
			cursor := append([]string(nil), run.cursor...)
			consumed := len(run.consumed)
			run.mu.Unlock()
			facts.mu.Lock()
			version := facts.version
			locked := true
			defer func() {
				if locked {
					facts.mu.Unlock()
				}
			}()
			done := make(chan error, 1)
			go func() {
				_, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: "route[1]", Cause: allocationAdvanceCapacity})
				done <- err
			}()
			// The facts mutex blocks re-entry after it reads the durable head.
			deadline := time.Now().Add(2 * time.Second)
			for {
				buf := make([]byte, 1<<18)
				n := runtime.Stack(buf, true)
				if strings.Contains(string(buf[:n]), "(*Router).checkOwnedAllocationEntry") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("entry did not reach its post-read facts barrier")
				}
				runtime.Gosched()
			}
			var head *RequestSelection
			changed := make(chan error, 1)
			go func() {
				switch change {
				case "new head":
					var err error
					head, _, err = h.r.Begin(ctx, "alpha", hash, hotRequest(t, "user"), h.now)
					changed <- err
					return
				case "ended":
					h.r.End(sel, h.now, nil, false)
				case "pending":
					sel.state.mu.Lock()
					sel.state.pending = map[string]*PendingFinalization{"blocked": {}}
					sel.state.mu.Unlock()
				case "replaced cell":
					h.r.runtime.DecisionRW.Lock()
					h.r.selections["alpha"] = &selectionCell{}
					h.r.runtime.DecisionRW.Unlock()
				case "publication pending":
					h.r.runtime.DecisionRW.Lock()
					h.r.storeAllocationPublication(AllocationPublicationPending, strings.Repeat("e", 64), nil)
					h.r.runtime.DecisionRW.Unlock()
				default:
					doc := allocationConfigDocument()
					doc.Links[0].Route = route
					if change == "changed epoch" {
						allocationConfigGroup(&doc, "outer").Members = []routepolicy.Card{{Provider: "a"}}
					} else {
						doc.Providers[1].BaseURL = "https://replacement.invalid/v1"
					}
					h.mustPut(t, doc)
				}
				changed <- nil
			}()
			select {
			case err := <-changed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("facts barrier blocked Begin, End or publication")
			}
			facts.mu.Unlock()
			locked = false
			if err := <-done; err == nil {
				t.Error("obsolete entry returned a new target")
			}
			if after := facts.Snapshot(); !reflect.DeepEqual(before, after) || facts.version != version {
				t.Errorf("rejected entry changed facts: before=%+v after=%+v", before, after)
			}
			run.mu.Lock()
			if !reflect.DeepEqual(cursor, run.cursor) || len(run.consumed) != consumed || run.consumed["route[1]"] {
				t.Errorf("rejected entry consumed the occurrence: cursor=%v consumed=%v", run.cursor, run.consumed)
			}
			run.mu.Unlock()
			if rows, err := h.st.ReadAttempts(ctx, sel.RequestID); err != nil || len(rows) != 0 {
				t.Fatalf("rejected entry created attempts: %+v, %v", rows, err)
			}
			if head != nil {
				lease, _, err := h.r.BeginAttempt(ctx, head, "c")
				if err != nil {
					t.Fatalf("new head cannot send: %v", err)
				}
				lease.End()
				h.r.End(head, h.now, nil, false)
			}
		})
	}
}

func allocationLeafWants(node capacity.SelectNode) []string {
	if node.Kind == "leaf" && node.Want != nil {
		return []string{node.Want.Provider}
	}
	var out []string
	for _, child := range node.Children {
		out = append(out, allocationLeafWants(child)...)
	}
	return out
}

func allocationLeafKey(node capacity.SelectNode, provider string) (string, bool) {
	if node.Kind == "leaf" && node.Want != nil && node.Want.Provider == provider {
		return node.Key, true
	}
	for _, child := range node.Children {
		if key, ok := allocationLeafKey(child, provider); ok {
			return key, true
		}
	}
	return "", false
}

func TestAllocationPrefixSkipSourceOccurrence(t *testing.T) {
	ctx := context.Background()

	t.Run("zero attempt seeds the first source and keeps repeated providers distinct", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Provider: "b"}, {Group: "outer"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		key, err := sel.AllocationSourceKey()
		if err != nil || key != "route[0]" {
			t.Fatalf("first source key = %q, %v", key, err)
		}
		admission, node, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: key, Cause: allocationAdvanceHealth})
		if err != nil || admission != nil {
			t.Fatalf("legacy next entry = %v, %v", admission, err)
		}
		leafKey, found := allocationLeafKey(node, "b")
		if !found || leafKey != "route[1]" {
			t.Fatalf("next legacy entry = %+v", node)
		}
		facts := sel.AllocationFacts()
		if facts == nil {
			t.Fatal("prefix skip did not attach the request facts")
		}
		snapshot := facts.Snapshot()
		if snapshot.Path != nil || len(snapshot.Attempts) != 0 || snapshot.Reason != "initial" || snapshot.State != "unassigned" {
			t.Fatalf("zero-attempt prefix facts = %+v", snapshot)
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "alpha")
		if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != sel.RequestID || len(state.Bindings) != 0 {
			t.Fatalf("prefix skip wrote allocation state: %+v, %v", state, err)
		}
		nextKey, err := sel.AllocationSourceKey()
		if err != nil || nextKey != "route[1]" {
			t.Fatalf("consecutive legacy source = %q, %v", nextKey, err)
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: key, Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("consumed prefix occurrence was accepted twice")
		}
		if sel.AttemptLimit() != 2 || !sel.StartedAt.Equal(hotTime) {
			t.Fatal("prefix skip changed the request budget or start instant")
		}
		entry, tree, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: nextKey, Cause: allocationAdvanceCapacity})
		if err != nil || entry == nil {
			t.Fatalf("allocation entry = %v, %v", entry, err)
		}
		if entry.Facts() != facts || !entry.late || entry.entryReason != "initial" {
			t.Fatalf("allocation entry lifecycle = %+v", entry)
		}
		wants := allocationLeafWants(tree)
		if len(wants) != 2 || !containsString(wants, "a") || !containsString(wants, "b") {
			t.Fatalf("first allocation did not expose complete direct members: %v", wants)
		}
		insideB, ok := allocationLeafKey(tree, "b")
		if !ok || insideB == "route[1]" || sel.AttemptStarted("b") {
			t.Fatalf("repeated provider occurrence was deduplicated: key=%q started=%v", insideB, sel.AttemptStarted("b"))
		}
		if sel.AllocationPath() != nil {
			t.Fatalf("zero-attempt entry published a confirmed path: %+v", sel.AllocationPath())
		}
		if _, _, err := h.r.BeginAttempt(ctx, sel, "a"); err == nil {
			t.Fatal("prefix entry authorized an allocation send before Entry commit")
		}
	})

	t.Run("frozen rules branch survives a schedule change", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Group: "chooser"}, {Provider: "c"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		h.now = h.now.Add(10 * time.Hour) // Night on the current clock; the admission tree stays day.
		key, err := sel.AllocationSourceKey()
		if err != nil {
			t.Fatal(err)
		}
		entry, tree, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: key, Cause: allocationAdvanceHealth})
		if err != nil || entry == nil {
			t.Fatalf("rules entry = %v, %v", entry, err)
		}
		wants := allocationLeafWants(tree)
		if !containsString(wants, "a") || containsString(wants, "b") {
			t.Fatalf("rules branch was re-evaluated: %v", wants)
		}
	})

	t.Run("missing unknown and noncurrent sources are rejected without mutation", func(t *testing.T) {
		cases := []struct {
			name  string
			mut   func(*RequestSelection)
			cause string
			key   string
		}{
			{name: "missing source", mut: func(sel *RequestSelection) { sel.allocationSources = nil }, cause: allocationAdvanceHealth, key: "route[0]"},
			{name: "unknown key", cause: allocationAdvanceHealth, key: "route[9]"},
			{name: "http cause", cause: allocationAdvanceHTTP, key: "route[0]"},
			{name: "allocation key", cause: allocationAdvanceHealth, key: `route[1]/group:outer`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
				sel := beginAllocationPrefix(t, h, hash)
				if tc.mut != nil {
					tc.mut(sel)
				}
				if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: tc.key, Cause: tc.cause}); err == nil {
					t.Fatal("illegal prefix skip was accepted")
				}
				if sel.AllocationFacts() != nil || sel.allocation != nil {
					t.Fatal("rejected prefix skip changed the selection")
				}
			})
		}
	})
}

func TestAllocationPrefixSkipGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("started attempt and exhausted budget", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		sel := beginAllocationPrefix(t, h, hash)
		lease, _, err := h.r.BeginAttempt(ctx, sel, "c")
		if err != nil {
			t.Fatal(err)
		}
		lease.End()
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("started prefix provider was skipped")
		}
		h2, hash2 := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		sel2 := beginAllocationPrefix(t, h2, hash2)
		sel2.failover.mu.Lock()
		sel2.failover.next = sel2.failover.limit
		sel2.failover.mu.Unlock()
		if _, _, err := h2.r.PrepareAllocationEntryAt(ctx, sel2, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceCapacity}); err == nil {
			t.Fatal("exhausted send budget was advanced")
		}
	})

	t.Run("terminal pending new head and stale epoch", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		term := beginAllocationPrefix(t, h, hash)
		term.completed.Store(true)
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, term, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("terminal request was advanced")
		}

		h2, hash2 := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		pending := beginAllocationPrefix(t, h2, hash2)
		pending.state.mu.Lock()
		if pending.state.pending == nil {
			pending.state.pending = map[string]*PendingFinalization{}
		}
		pending.state.pending["blocked"] = &PendingFinalization{}
		pending.state.mu.Unlock()
		_, _, err := h2.r.PrepareAllocationEntryAt(ctx, pending, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth})
		var se *Error
		if !errors.As(err, &se) || se.Code != CodeFinalizePending {
			t.Fatalf("pending prefix skip error = %v", err)
		}
		pending.state.mu.Lock()
		delete(pending.state.pending, "blocked")
		pending.state.mu.Unlock()

		h3, hash3 := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		first := beginAllocationPrefix(t, h3, hash3)
		if _, _, err := h3.r.Begin(ctx, "alpha", hash3, hotRequest(t, "user"), h3.now); err != nil {
			t.Fatalf("new head: %v", err)
		}
		if _, _, err := h3.r.PrepareAllocationEntryAt(ctx, first, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth}); !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("new-head prefix skip error = %v", err)
		}

		h4, hash4 := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		stale := beginAllocationPrefix(t, h4, hash4)
		doc := allocationConfigDocument()
		doc.Links[0].Route = []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}
		allocationConfigGroup(&doc, "outer").Members = []routepolicy.Card{{Provider: "a"}}
		h4.mustPut(t, doc)
		_, _, err = h4.r.PrepareAllocationEntryAt(ctx, stale, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth})
		if !errors.As(err, &se) || se.Code != CodeConfigConflict {
			t.Fatalf("stale epoch prefix skip error = %v", err)
		}
		if stale.AllocationFacts() != nil || stale.allocation != nil {
			t.Fatal("stale epoch prefix skip mutated the selection")
		}
	})

	t.Run("store read failure leaves cursor and facts", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, nil)
		sel := beginAllocationPrefix(t, h, hash)
		if _, err := h.db.ExecContext(ctx, "DROP TABLE request_attempts"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: "route[0]", Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("prefix skip ignored a store read failure")
		}
		if sel.AllocationFacts() != nil || sel.allocation != nil {
			t.Fatal("store read failure mutated the selection")
		}
	})
}

func TestAllocationPrefixSkipConsumeOnce(t *testing.T) {
	ctx := context.Background()

	t.Run("zero attempt keeps the request and attempt prefix untouched", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Provider: "b"}, {Group: "outer"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		beforeRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		beforeBinding, err := h.st.LoadTurnBinding(ctx, hash, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		beforeState, err := h.st.LoadAllocationState(ctx, hash, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		key, err := sel.AllocationSourceKey()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: key, Cause: allocationAdvanceHealth}); err != nil {
			t.Fatal(err)
		}
		afterRequest, err := h.st.LoadTurnRequest(ctx, sel.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		afterBinding, err := h.st.LoadTurnBinding(ctx, hash, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		afterState, err := h.st.LoadAllocationState(ctx, hash, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if afterRequest.AttemptCount != 0 || afterRequest.StartedAtMS != beforeRequest.StartedAtMS || afterRequest.ProviderID != beforeRequest.ProviderID {
			t.Fatalf("prefix skip changed the request row: before=%+v after=%+v", beforeRequest, afterRequest)
		}
		if afterBinding.LastActivityAtMS != beforeBinding.LastActivityAtMS || afterBinding.ProviderID != beforeBinding.ProviderID {
			t.Fatalf("prefix skip changed the binding: before=%+v after=%+v", beforeBinding, afterBinding)
		}
		if afterState.HeadRequestID == nil || beforeState.HeadRequestID == nil || *afterState.HeadRequestID != *beforeState.HeadRequestID || len(afterState.Bindings) != 0 {
			t.Fatalf("prefix skip changed allocation state: before=%+v after=%+v", beforeState, afterState)
		}
		snapshot := sel.AllocationFacts().Snapshot()
		if len(snapshot.Attempts) != 0 || snapshot.Path != nil || snapshot.Reason != "initial" || snapshot.State != "unassigned" {
			t.Fatalf("zero-attempt facts = %+v", snapshot)
		}
		if sel.AttemptLimit() != 2 || !sel.StartedAt.Equal(hotTime) {
			t.Fatal("prefix skip reset the request budget or start")
		}
	})

	t.Run("commit failure does not roll back or repeat the advance", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Provider: "b"}, {Group: "outer"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Provider: "a"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		key, err := sel.AllocationSourceKey()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: key, Cause: allocationAdvanceHealth}); err != nil {
			t.Fatal(err)
		}
		nextKey, err := sel.AllocationSourceKey()
		if err != nil {
			t.Fatal(err)
		}
		entry, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: nextKey, Cause: allocationAdvanceHealth})
		if err != nil || entry == nil {
			t.Fatalf("allocation prefix entry = %v, %v", entry, err)
		}
		sel.allocation.mu.Lock()
		cursorBefore := append([]string(nil), sel.allocation.cursor...)
		sel.allocation.mu.Unlock()
		if _, _, err := h.r.CommitAllocation(ctx, entry, capacity.Selection{}); err == nil {
			t.Fatal("invalid selection committed")
		}
		sel.allocation.mu.Lock()
		cursorAfter := append([]string(nil), sel.allocation.cursor...)
		sel.allocation.mu.Unlock()
		if len(cursorAfter) != len(cursorBefore) {
			t.Fatalf("commit failure rolled back the cursor: before=%v after=%v", cursorBefore, cursorAfter)
		}
		for i := range cursorBefore {
			if cursorBefore[i] != cursorAfter[i] {
				t.Fatalf("commit failure changed the cursor: before=%v after=%v", cursorBefore, cursorAfter)
			}
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: nextKey, Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("commit failure allowed the consumed occurrence to advance again")
		}
		if _, _, err := h.r.CommitAllocation(ctx, entry, allocationEntryPick(t, entry, []string{"outer"}, "a")); err != nil {
			t.Fatalf("same entry could not commit after a rejected selection: %v", err)
		}
		if sel.AllocationPath() == nil || sel.ActualScope() != allocationScope {
			t.Fatalf("committed entry path = %v scope=%s", sel.AllocationPath(), sel.ActualScope())
		}
		record, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
		if err != nil || record == nil || record.Reason != "initial" || record.Path == nil {
			t.Fatalf("prefix entry record = %+v, %v", record, err)
		}
		sel.allocation.mu.Lock()
		insideKey := sel.allocation.cursor[len(sel.allocation.cursor)-1]
		sel.allocation.mu.Unlock()
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: insideKey, Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("an allocation leaf was advanced through the legacy prefix bridge")
		}
	})

	t.Run("existing legacy prefix and waits survive the bridge", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Provider: "c"}, {Provider: "b"}, {Group: "outer"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		lease, _, err := h.r.BeginAttempt(ctx, sel, "c")
		if err != nil {
			t.Fatal(err)
		}
		lease.End()
		code := "upstream_429"
		if err := h.r.FinishAttempt(ctx, store.AttemptOutcome{RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: h.now.Add(time.Millisecond).UnixMilli(), Status: "failed", CommitState: "no", ErrorCode: &code}); err != nil {
			t.Fatal(err)
		}
		entry, err := h.r.PrepareAllocationEntry(ctx, sel)
		if err != nil {
			t.Fatal(err)
		}
		facts := entry.Facts()
		if err := facts.BeginWait(allocationWaitCapacity, 2, h.now); err != nil {
			t.Fatal(err)
		}
		if err := facts.EndWait(allocationWaitCapacity, 2, h.now.Add(25*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		key, err := sel.AllocationSourceKey()
		if err != nil || key != "route[0]" {
			t.Fatalf("legacy source = %q, %v", key, err)
		}
		node, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: allocationAdvanceHTTP})
		if err != nil {
			t.Fatal(err)
		}
		if wants := allocationLeafWants(node); len(wants) != 1 || wants[0] != "b" {
			t.Fatalf("next legacy fallback = %v", wants)
		}
		nextKey, err := sel.AllocationSourceKey()
		if err != nil || nextKey != "route[1]" {
			t.Fatalf("next legacy source = %q, %v", nextKey, err)
		}
		prefixEntry, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: nextKey, Cause: allocationAdvanceHealth})
		if err != nil || prefixEntry == nil {
			t.Fatalf("prefix entry after legacy attempt = %v, %v", prefixEntry, err)
		}
		snapshot := facts.Snapshot()
		if len(snapshot.Attempts) != 1 || snapshot.Attempts[0].Scope != allocationScopeLegacy || snapshot.Attempts[0].Path != nil {
			t.Fatalf("legacy attempt prefix changed: %+v", snapshot.Attempts)
		}
		if len(snapshot.Waits) != 1 || snapshot.Waits[0].Kind != allocationWaitCapacity || snapshot.Waits[0].ElapsedMS != 25 {
			t.Fatalf("legacy waits changed: %+v", snapshot.Waits)
		}
		if sel.AllocationFacts() != facts || sel.AttemptLimit() != 2 || !sel.StartedAt.Equal(hotTime) {
			t.Fatal("prefix entry reset the facts, budget or start")
		}
		state, err := h.st.LoadAllocationState(ctx, hash, "alpha")
		if err != nil || state.HeadRequestID == nil || *state.HeadRequestID != sel.RequestID || len(state.Bindings) != 0 {
			t.Fatalf("prefix entry wrote allocation state: %+v, %v", state, err)
		}
	})

	t.Run("exhaustion seals the consumed occurrence", func(t *testing.T) {
		h, hash := newAllocationPrefixHarness(t, []routepolicy.Card{{Group: "outer"}, {Provider: "c"}}, func(doc *credentials.RouterDocument) {
			outer := allocationConfigGroup(doc, "outer")
			outer.Mode = "sequential"
			outer.Members = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		})
		sel := beginAllocationPrefix(t, h, hash)
		tree, err := sel.frozenView.Graph().ExecutionTree("alpha", sel.StartedAt)
		if err != nil {
			t.Fatal(err)
		}
		epochs, err := h.r.entryAllocationEpochs("alpha", tree, sel.allocationRules)
		if err != nil {
			t.Fatal(err)
		}
		cNode := providerNodeFor(t, tree.Items, "c")
		path, ok := allocationNodePath(tree, cNode.Key)
		if !ok {
			t.Fatal("c path unavailable")
		}
		sel.allocation = newAllocationRun(tree, nil, epochs, "m1", 1, nil, path)
		_, _, err = h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: cNode.Key, Cause: allocationAdvanceHealth})
		var se *Error
		if !errors.As(err, &se) || se.Code != "allocation_candidates_exhausted" {
			t.Fatalf("exhausted prefix error = %v", err)
		}
		facts := sel.AllocationFacts()
		if facts == nil {
			t.Fatal("exhausted prefix did not attach facts")
		}
		snapshot := facts.Snapshot()
		if len(snapshot.Attempts) != 0 || snapshot.Path != nil || snapshot.Reason != "initial" {
			t.Fatalf("exhausted prefix facts = %+v", snapshot)
		}
		sel.allocation.mu.Lock()
		cursor := append([]string(nil), sel.allocation.cursor...)
		sel.allocation.mu.Unlock()
		if len(cursor) == 0 || cursor[len(cursor)-1] != cNode.Key {
			t.Fatalf("exhausted cursor moved: %v", cursor)
		}
		if _, _, err := h.r.PrepareAllocationEntryAt(ctx, sel, AllocationAdvance{Key: cNode.Key, Cause: allocationAdvanceHealth}); err == nil {
			t.Fatal("exhausted occurrence was reopened")
		}
		sel.allocation.mu.Lock()
		after := append([]string(nil), sel.allocation.cursor...)
		sel.allocation.mu.Unlock()
		if len(after) != len(cursor) || after[len(after)-1] != cursor[len(cursor)-1] {
			t.Fatalf("exhaustion retry moved the cursor: before=%v after=%v", cursor, after)
		}
	})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
