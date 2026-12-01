package health

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func TestHealthScopeClassFences(t *testing.T) {
	start := time.Unix(7000, 0)
	now := start
	h := NewTracker(Options{Now: func() time.Time { return now }})
	h.ReplaceProviders(map[string]string{"p": "cfg", "q": "cfg"})

	otherProvider := h.Identity("cfg", "q", "m", "same-key")
	here := h.Identity("cfg", "p", "m", "same-key")
	finishFailure(h.Begin(here), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(h.Begin(here), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(here).State != "cooling" || h.State(otherProvider).State != "unknown" {
		t.Fatal("same key crossed provider identity")
	}

	modelOne := h.Identity("cfg", "p", "one", "same-key")
	modelTwo := h.Identity("cfg", "p", "two", "same-key")
	finishFailure(h.Begin(modelOne), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(h.Begin(modelOne), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(modelTwo).State != "unknown" {
		t.Fatal("same provider different model shared candidate cooling")
	}

	oldKey := h.Identity("cfg", "p", "rotation", "old-key")
	finishFailure(h.Begin(oldKey), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	newKey := h.Identity("cfg", "p", "rotation", "new-key")
	h.ObserveIdentity(newKey)
	if h.State(newKey).State != "unknown" || h.State(oldKey).State != "unknown" {
		t.Fatal("different actual key was not isolated")
	}

	// Credential A300 and credential R share the credential identity across
	// models but never create additional model statistics rows.
	credentialA := h.Identity("cfg", "p", "credential-one", "shared-key")
	credentialB := h.Identity("cfg", "p", "credential-two", "shared-key")
	finishFailure(h.Begin(credentialA), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	finishFailure(h.Begin(credentialA), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	h.ObserveIdentityAt(credentialB, h.NextIdentityObservation())
	if h.State(credentialA).State != "cooling" || h.State(credentialB).State != "cooling" {
		t.Fatal("credential A300 did not apply to both models")
	}
	if hasModel(h.ByProvider("cfg", "p"), "credential-two") {
		t.Fatal("credential scope created an extra model row")
	}
	// A candidate success does not clear an uncovered credential quota state.
	finishCandidateSuccess(h.Begin(credentialA), upstream.FailureTemporary)
	if h.State(credentialA).State != "cooling" || h.State(credentialB).State != "cooling" {
		t.Fatal("candidate success cleared credential A300")
	}

	credentialR := h.Identity("cfg", "p", "credential-rate", "rate-key")
	now = start.Add(time.Hour)
	finishFailure(h.Begin(credentialR), upstream.FailureRateLimit, upstream.ScopeCredential, upstream.PenaltyR, "10")
	credentialR2 := h.Identity("cfg", "p", "credential-rate-two", "rate-key")
	h.ObserveIdentityAt(credentialR2, h.NextIdentityObservation())
	if h.State(credentialR).State != "cooling" || h.State(credentialR2).State != "cooling" {
		t.Fatal("credential R did not share models")
	}
	if hasModel(h.ByProvider("cfg", "p"), "credential-rate-two") {
		t.Fatal("credential R created an extra model row")
	}

	// Candidate success is scoped: it cannot clear another model's quota.
	standard := h.Identity("cfg", "p", "standard", "pool-key")
	core := h.Identity("cfg", "p", "core", "pool-key")
	now = start.Add(2 * time.Hour)
	finishFailure(h.Begin(standard), upstream.FailureQuota, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(h.Begin(standard), upstream.FailureQuota, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishCandidateSuccess(h.Begin(core), upstream.FailureTemporary)
	if h.State(standard).State != "cooling" {
		t.Fatal("Core success cleared Standard quota")
	}
	if h.State(core).State != "healthy" {
		t.Fatalf("Core success did not clear ordinary candidate state: %+v", h.State(core))
	}

	// Per-class fences: an older failure cannot overwrite a newer covered
	// success, and an older success cannot clear a newer failure.
	fenced := h.Identity("cfg", "p", "fenced", "key")
	oldFailure := h.Begin(fenced)
	newerSuccess := h.Begin(fenced)
	finishCandidateSuccess(newerSuccess, upstream.FailureUnknown402)
	finishFailure(oldFailure, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(fenced).State != "healthy" {
		t.Fatal("older failure overwrote newer covered success")
	}
	oldSuccess := h.Begin(fenced)
	newerFailure := h.Begin(fenced)
	finishFailure(newerFailure, upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "60")
	finishCandidateSuccess(oldSuccess, upstream.FailureRateLimit)
	if h.State(fenced).State != "cooling" {
		t.Fatal("older success cleared newer failure")
	}

	progressed := h.Identity("cfg", "p", "progress", "key")
	older := h.Begin(progressed)
	success := h.Begin(progressed)
	finishCandidateSuccess(success, upstream.FailureUnknown402)
	older.Progress()
	finishFailure(older, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(progressed).State != "healthy" {
		t.Fatal("Progress advanced or terminal failure ignored the success fence")
	}

	unrelated := h.Identity("cfg", "p", "unrelated", "key")
	older = h.Begin(unrelated)
	success = h.Begin(unrelated)
	finishCandidateSuccess(success, upstream.FailureTemporary)
	finishFailure(older, upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "60")
	if h.State(unrelated).State != "cooling" {
		t.Fatal("unrelated class fence was advanced by success")
	}

	// Deletion invalidates captured claims and read orders even when exactly the
	// same ProviderSpec and credential are re-added.
	readded := h.Identity("cfg", "p", "readded", "same")
	order := h.NextIdentityObservation()
	claim := h.ObserveIdentityAt(readded, order)
	h.ReplaceProviders(map[string]string{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	if h.BeginObserved(claim) != nil || h.ObserveIdentityAt(readded, order) != nil {
		t.Fatal("deletion/re-add accepted the old claim or read order")
	}
	if fresh := h.ObserveIdentityAt(readded, h.NextIdentityObservation()); fresh == nil {
		t.Fatal("fresh post-readd identity was rejected")
	}

	// Eviction cannot resurrect an old claim.
	small := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 2})
	small.ReplaceProviders(map[string]string{"p": "cfg"})
	evictedID := small.Identity("cfg", "p", "evicted", "key")
	evictedClaim := small.ObserveIdentityAt(evictedID, small.NextIdentityObservation())
	for i := 0; i < 2; i++ {
		other := small.Identity("cfg", "p", fmt.Sprintf("filler-%d", i), "key")
		small.ObserveIdentityAt(other, small.NextIdentityObservation())
	}
	if small.BeginObserved(evictedClaim) != nil {
		t.Fatal("evicted claim was resurrected")
	}
}

func TestHealthEveryCooldownReservesRecoveryOwner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		class      upstream.FailureClass
		scope      upstream.FailureScope
		penalty    upstream.Penalty
		retryAfter string
		advance    time.Duration
	}{
		{"t30", upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "", 31 * time.Second},
		{"candidate_r", upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "10", 11 * time.Second},
		{"credential_r", upstream.FailureRateLimit, upstream.ScopeCredential, upstream.PenaltyR, "10", 11 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(15000, 0)
			h := NewTracker(Options{Now: func() time.Time { return now }})
			h.ReplaceProviders(map[string]string{"p": "cfg"})
			id := h.Identity("cfg", "p", "m", "key")
			finishFailure(h.Begin(id), tc.class, tc.scope, tc.penalty, tc.retryAfter)
			if state := h.State(id); state.State != "cooling" || state.RetryAt == nil {
				t.Fatalf("cooldown was not active: %+v", state)
			}
			now = now.Add(tc.advance)
			if state := h.State(id); state.State != "unknown" || state.RetryAt != nil {
				t.Fatalf("expired cooldown = %+v, want unknown", state)
			}

			// Expiry keeps the recovery marker: only one real request may probe
			// the scope until a covering success or identity invalidation.
			var wg sync.WaitGroup
			states := make(chan GateState, 2)
			tickets := make(chan *Ticket, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ticket, gate := h.Reserve(id, h.NextIdentityObservation())
					states <- gate.State
					tickets <- ticket
				}()
			}
			wg.Wait()
			close(states)
			close(tickets)
			var owned *Ticket
			allowed, busy := 0, 0
			for state := range states {
				switch state {
				case GateAllowed:
					allowed++
				case GateBusy:
					busy++
				default:
					t.Fatalf("expired %s gate state %v", tc.name, state)
				}
			}
			if allowed != 1 || busy != 1 {
				t.Fatalf("expired %s allowed=%d busy=%d", tc.name, allowed, busy)
			}
			for ticket := range tickets {
				if ticket != nil {
					owned = ticket
				}
			}
			if owned == nil || !owned.MarkDispatched() {
				t.Fatal("recovery ticket was not dispatchable")
			}
			outcome := Result{BusinessSuccess: true}
			if tc.scope == upstream.ScopeCredential {
				outcome.Recovery = upstream.RecoveryEvidence{Credential: candidateMask(tc.class)}
			} else {
				outcome.Recovery = upstream.RecoveryEvidence{Candidate: candidateMask(tc.class)}
			}
			owned.Finish(outcome)
			owned.Release()

			// A covering success clears the marker, so ordinary concurrency is
			// no longer serialized by a stale owner.
			states = make(chan GateState, 2)
			tickets = make(chan *Ticket, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ticket, gate := h.Reserve(id, h.NextIdentityObservation())
					states <- gate.State
					tickets <- ticket
				}()
			}
			wg.Wait()
			close(states)
			close(tickets)
			for state := range states {
				if state != GateAllowed {
					t.Fatalf("covering success left %s serialized: %v", tc.name, state)
				}
			}
			for ticket := range tickets {
				ticket.Release()
			}
		})
	}
}

func TestHealthCapacityFailureKeepsNewestCredentialObservation(t *testing.T) {
	now := time.Unix(16000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 2})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	old := h.Identity("cfg", "p", "m", "old-key")
	oldOrder := h.NextIdentityObservation()
	oldClaim := h.ObserveIdentityAt(old, oldOrder)
	if oldClaim == nil {
		t.Fatal("old identity was not observed")
	}
	finishFailure(h.BeginObserved(oldClaim), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(h.Begin(old), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	now = now.Add(61 * time.Second)
	held, gate := h.Reserve(old, h.NextIdentityObservation())
	if gate.State != GateAllowed || held == nil {
		t.Fatalf("owned capacity fixture: %+v", gate)
	}

	// A newer actual credential observation must be recorded even when its
	// slot allocation fails; otherwise a late old read can regain approval.
	current := h.Identity("cfg", "p", "m", "new-key")
	currentOrder := h.NextIdentityObservation()
	if claim := h.ObserveIdentityAt(current, currentOrder); claim != nil {
		t.Fatal("capacity fixture unexpectedly observed the new key")
	}
	if late := h.ObserveIdentityAt(old, oldOrder); late != nil {
		t.Fatal("late old read was accepted after a newer capacity failure")
	}
	if h.BeginObserved(oldClaim) != nil {
		t.Fatal("pre-existing old claim survived the newer credential observation")
	}
	if _, gate := h.Reserve(old, oldOrder); gate.State != GateStale {
		t.Fatalf("stale old order reserved: %+v", gate)
	}
	held.Release()

	// The captured newer identity remains usable once capacity frees.
	if claim := h.ObserveIdentityAt(current, h.NextIdentityObservation()); claim == nil {
		t.Fatal("current credential observation was not usable after capacity freed")
	}
}

func TestHealthCredentialDigestChangeDoesNotReviveOldKey(t *testing.T) {
	now := time.Unix(15500, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	a := h.Identity("cfg", "p", "m", "key-a")
	orderA := h.NextIdentityObservation()
	claimA := h.ObserveIdentityAt(a, orderA)
	if claimA == nil {
		t.Fatal("old key was not observed")
	}
	b := h.Identity("cfg", "p", "m", "key-b")
	orderB := h.NextIdentityObservation()
	if claim := h.ObserveIdentityAt(b, orderB); claim == nil {
		t.Fatal("new key was not observed")
	}
	orderA2 := h.NextIdentityObservation()
	if claim := h.ObserveIdentityAt(a, orderA2); claim == nil {
		t.Fatal("newest key-a identity was not observed")
	}

	// A→B→A still rejects every pre-rotation claim/order, including the old A.
	if h.BeginObserved(claimA) != nil {
		t.Fatal("pre-rotation claim was revived by A→B→A")
	}
	for _, tc := range []struct {
		name  string
		order uint64
		id    Identity
	}{
		{"late_a", orderA, a},
		{"late_b", orderB, b},
	} {
		if late := h.ObserveIdentityAt(tc.id, tc.order); late != nil {
			t.Fatalf("%s order was revived after A→B→A", tc.name)
		}
	}

	// Ordinary same-key concurrency remains valid because no digest changed.
	c1 := h.ObserveIdentityAt(a, h.NextIdentityObservation())
	c2 := h.ObserveIdentityAt(a, h.NextIdentityObservation())
	if c1 == nil || c2 == nil {
		t.Fatal("same-key concurrency was invalidated without a digest change")
	}
}

// TestHealthOwnerHeldRotationRetiresOldGeneration fixes the A→B→A revival: a
// rotated-out slot that is still held by a recovery owner may only serve that
// ticket's cleanup. It must not be reused by a new claim or projected as current
// health, and its late terminal must stay inert against the new generation.
func TestHealthOwnerHeldRotationRetiresOldGeneration(t *testing.T) {
	now := time.Unix(17000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	a := h.Identity("cfg", "p", "m", "key-a")
	reject := func(ticket *Ticket) {
		ticket.Finish(Result{Status: 402, Failure: testFailure(upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60)})
	}
	reject(h.Begin(a))
	now = now.Add(time.Second)
	reject(h.Begin(a))
	if state := h.State(a); state.State != "cooling" || state.RetryAt == nil || state.Status == nil || *state.Status != 402 {
		t.Fatalf("seed A recovery: %+v", state)
	}
	now = now.Add(61 * time.Second)
	old, gate := h.Reserve(a, h.NextIdentityObservation())
	if gate.State != GateAllowed || old == nil || !old.ownCandidate {
		t.Fatalf("holding owner fixture: %+v", gate)
	}

	b := h.Identity("cfg", "p", "m", "key-b")
	if claim := h.ObserveIdentityAt(b, h.NextIdentityObservation()); claim == nil {
		t.Fatal("rotated key was not observed")
	}
	// The retired A slot keeps its owner mutex, but its classes, deadline and
	// observation facts are no longer current health.
	if state := h.State(a); state.State != "unknown" || state.RetryAt != nil || state.Status != nil || state.ObservedAt != nil || state.Requests != 0 {
		t.Fatalf("retired generation was projected: %+v", state)
	}
	if rows := h.ByProvider("cfg", "p"); len(rows) != 0 {
		t.Fatalf("retired generation appeared in provider rows: %+v", rows)
	}
	// A new claim for the same digest fails closed instead of reusing the
	// retired slot while the old ticket still owns it.
	if ticket, gate := h.Reserve(a, h.NextIdentityObservation()); ticket != nil || gate.State != GateBusy {
		t.Fatalf("retired owned slot was reused: %+v", gate)
	}
	if claim := h.ObserveIdentityAt(a, h.NextIdentityObservation()); claim != nil {
		t.Fatal("passive observation revived the retired slot")
	}

	// First semantic output releases the old owner, which retires the old slot.
	old.Progress()
	fresh := h.ObserveIdentityAt(a, h.NextIdentityObservation())
	if fresh == nil {
		t.Fatal("current key was not observed after the old owner exited")
	}
	// Same-key concurrency remains valid: no digest change between these claims.
	if c1, c2 := h.ObserveIdentityAt(a, h.NextIdentityObservation()), h.ObserveIdentityAt(a, h.NextIdentityObservation()); c1 == nil || c2 == nil {
		t.Fatal("same-key concurrency was invalidated by generation retirement")
	}
	if state := h.State(a); state.State != "unknown" || state.RetryAt != nil || state.Status != nil || state.Requests != 0 {
		t.Fatalf("fresh generation inherited retired health: %+v", state)
	}

	reject(claimTicket(h, fresh))
	if state := h.State(a); state.State != "unknown" || state.RetryAt != nil || state.Status == nil || *state.Status != 402 || state.Requests != 1 {
		t.Fatalf("first 402 in the fresh generation: %+v", state)
	}
	// The old ticket's late terminal cannot reach the new generation.
	reject(old)
	if state := h.State(a); state.State != "unknown" || state.RetryAt != nil || state.Requests != 1 {
		t.Fatalf("old ticket influenced the fresh generation: %+v", state)
	}
	reject(h.Begin(a))
	if state := h.State(a); state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("second fresh 402 did not cool: %+v", state)
	}
}

// TestHealthRetiredOwnerKeepsCapacityBudget fixes the resource side of the same
// rotation: a retired slot held by an older ticket still consumes its shared
// 4096-slot budget and is never evicted to let a new generation through.
func TestHealthRetiredOwnerKeepsCapacityBudget(t *testing.T) {
	now := time.Unix(18000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 2})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	a := h.Identity("cfg", "p", "m", "key-a")
	markCandidateRecovery(h, a)
	now = now.Add(61 * time.Second)
	held, gate := h.Reserve(a, h.NextIdentityObservation())
	if gate.State != GateAllowed || held == nil {
		t.Fatalf("holding owner fixture: %+v", gate)
	}
	b := h.Identity("cfg", "p", "m", "key-b")
	if claim := h.ObserveIdentityAt(b, h.NextIdentityObservation()); claim != nil {
		t.Fatal("retired owner did not consume its shared capacity slot")
	}
	if ticket, gate := h.Reserve(b, h.NextIdentityObservation()); ticket != nil || gate.State != GateCapacity {
		t.Fatalf("retired owner slot was not counted against the budget: %+v", gate)
	}
	held.Release()
	fresh := h.ObserveIdentityAt(b, h.NextIdentityObservation())
	if fresh == nil {
		t.Fatal("current key was not claimable after the retired owner exited")
	}
	if state := h.State(b); state.State != "unknown" || state.Requests != 0 || state.Status != nil {
		t.Fatalf("fresh key inherited retired facts: %+v", state)
	}
}

func TestHealthProviderFencesFollowCurrentConfiguration(t *testing.T) {
	h := NewTracker(Options{Capacity: 2})
	active := map[string]string{"p": "cfg", "q": "cfg", "r": "cfg", "s": "cfg"}
	h.ReplaceProviders(active)
	old := h.Identity("cfg", "p", "m", "same")
	oldOrder := h.NextIdentityObservation()
	if claim := h.ObserveIdentityAt(old, oldOrder); claim == nil {
		t.Fatal("old identity was not observed")
	}
	for _, provider := range []string{"q", "r", "s"} {
		id := h.Identity("cfg", provider, "m", "same")
		claim := h.ObserveIdentityAt(id, h.NextIdentityObservation())
		if claim == nil {
			t.Fatalf("provider %s was not observed", provider)
		}
		claimTicket(h, claim).Finish(Result{Local: true})
	}
	if len(h.providers) != 4 {
		t.Fatalf("provider fences = %d, want one per configured provider", len(h.providers))
	}

	// Removing and re-adding the exact same ProviderSpec/key must reject the
	// pre-delete order even after unrelated provider churn that would evict a
	// tombstone under a health-slot LRU.
	h.ReplaceProviders(map[string]string{"q": "cfg", "r": "cfg", "s": "cfg"})
	h.ReplaceProviders(map[string]string{"q": "cfg", "r": "cfg"})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	if len(h.providers) != 1 {
		t.Fatalf("provider fences are not bounded by the current configuration: %d", len(h.providers))
	}
	if late := h.ObserveIdentityAt(old, oldOrder); late != nil {
		t.Fatal("pre-delete read order was resurrected after exact re-add")
	}
	if fresh := h.ObserveIdentityAt(old, h.NextIdentityObservation()); fresh == nil {
		t.Fatal("fresh post-readd order was rejected")
	}

	// A changed ProviderSpec is a new generation with the same cutoff behavior.
	changed := h.Identity("newcfg", "p", "m", "same")
	preChangeOrder := h.NextIdentityObservation()
	h.ReplaceProviders(map[string]string{"p": "newcfg"})
	if stale := h.ObserveIdentityAt(changed, preChangeOrder); stale != nil {
		t.Fatal("changed ProviderSpec accepted a pre-change order")
	}
	freshClaim := h.ObserveIdentityAt(changed, h.NextIdentityObservation())
	if freshClaim == nil {
		t.Fatal("changed ProviderSpec rejected its fresh order")
	}
	ticket, gate := h.Reserve(changed, h.NextIdentityObservation())
	if gate.State != GateAllowed || ticket == nil {
		t.Fatalf("current generation did not reserve: %+v", gate)
	}
	h.ReplaceProviders(map[string]string{"p": "cfg-next"})
	if ticket.MarkDispatched() {
		t.Fatal("MarkDispatched accepted a removed generation")
	}
	ticket.Finish(Result{Local: true})
	next := h.Identity("cfg-next", "p", "m", "same")
	if _, gate := h.Reserve(next, h.NextIdentityObservation()); gate.State != GateAllowed {
		t.Fatalf("new generation was blocked by the old ticket: %+v", gate)
	}
}

func TestHealthSharedBudgetAndRecoveryOwners(t *testing.T) {
	now := time.Unix(8000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 8})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "fresh", "key")
	firstTicket, first := h.Reserve(id, h.NextIdentityObservation())
	secondTicket, second := h.Reserve(id, h.NextIdentityObservation())
	if first.State != GateAllowed || second.State != GateAllowed {
		t.Fatalf("fresh unknown was serialized: %+v/%+v", first, second)
	}
	if !firstTicket.MarkDispatched() || !secondTicket.MarkDispatched() {
		t.Fatal("fresh tickets were not dispatchable")
	}
	firstTicket.Finish(Result{Local: true})
	secondTicket.Finish(Result{Local: true})
	if got := h.State(id).Requests; got != 2 {
		t.Fatalf("dispatch requests = %d, want 2", got)
	}

	undispatched := h.Identity("cfg", "p", "undispatched", "key")
	ticket, gate := h.Reserve(undispatched, h.NextIdentityObservation())
	if gate.State != GateAllowed {
		t.Fatal(gate)
	}
	ticket.Release()
	if ticket.MarkDispatched() {
		t.Fatal("released ticket could still dispatch")
	}
	ticket.Finish(Result{Local: true})
	if got := h.State(undispatched).Requests; got != 0 {
		t.Fatalf("undispatched reservation counted %d requests", got)
	}

	now = time.Unix(8100, 0)
	owner := h.Identity("cfg", "p", "owner", "owner-key")
	markCandidateRecovery(h, owner)
	markCredentialRecovery(h, owner)
	now = now.Add(301 * time.Second)
	owned, gate := h.Reserve(owner, h.NextIdentityObservation())
	if gate.State != GateAllowed || owned == nil || !owned.ownCandidate || !owned.ownCredential {
		t.Fatalf("recovery owners were not allocated: %+v", gate)
	}
	if other, gate := h.Reserve(owner, h.NextIdentityObservation()); other != nil || gate.State != GateBusy || gate.RetryAt != nil {
		t.Fatalf("same candidate owner not excluded: %+v", gate)
	}
	otherModel := h.Identity("cfg", "p", "owner-other-model", "owner-key")
	if other, gate := h.Reserve(otherModel, h.NextIdentityObservation()); other != nil || gate.State != GateBusy || gate.RetryAt != nil {
		t.Fatalf("credential owner not shared across models: %+v", gate)
	}
	owned.Progress()
	if second, gate := h.Reserve(otherModel, h.NextIdentityObservation()); gate.State != GateAllowed || second == nil {
		t.Fatalf("first semantic did not release recovery owner: %+v", gate)
	} else {
		second.Release()
	}
	owned.Finish(Result{Local: true})
	owned.Finish(Result{Local: true})
	owned.Release()
	owned.Release()
	if next, gate := h.Reserve(owner, h.NextIdentityObservation()); gate.State != GateAllowed {
		t.Fatalf("repeated Finish/Release did not clean owners: %+v", gate)
	} else {
		next.Release()
	}

	// A released old ticket cannot clear a newer owner.
	now = now.Add(time.Hour)
	old := h.Identity("cfg", "p", "fencing", "fencing-key")
	markCandidateRecovery(h, old)
	now = now.Add(61 * time.Second)
	firstTicket, gate = h.Reserve(old, h.NextIdentityObservation())
	if gate.State != GateAllowed {
		t.Fatal(gate)
	}
	firstTicket.Release()
	secondTicket, gate = h.Reserve(old, h.NextIdentityObservation())
	if gate.State != GateAllowed {
		t.Fatal(gate)
	}
	firstTicket.Release()
	if third, gate := h.Reserve(old, h.NextIdentityObservation()); third != nil || gate.State != GateBusy {
		t.Fatalf("old Release freed a new owner: %+v", gate)
	}
	secondTicket.Release()

	// Each scope reserves atomically under concurrent cross-model access.
	credential := h.Identity("cfg", "p", "concurrent-one", "concurrent-key")
	now = now.Add(time.Hour)
	markCredentialRecovery(h, credential)
	now = now.Add(301 * time.Second)
	secondModel := h.Identity("cfg", "p", "concurrent-two", "concurrent-key")
	var wg sync.WaitGroup
	states := make(chan GateState, 2)
	tickets := make(chan *Ticket, 2)
	for _, candidate := range []Identity{credential, secondModel} {
		wg.Add(1)
		go func(candidate Identity) {
			defer wg.Done()
			ticket, gate := h.Reserve(candidate, h.NextIdentityObservation())
			states <- gate.State
			tickets <- ticket
		}(candidate)
	}
	wg.Wait()
	close(states)
	close(tickets)
	allowed, busy := 0, 0
	for state := range states {
		switch state {
		case GateAllowed:
			allowed++
		case GateBusy:
			busy++
		default:
			t.Fatalf("concurrent gate state %v", state)
		}
	}
	if allowed != 1 || busy != 1 {
		t.Fatalf("credential owner was granted %d times, busy %d", allowed, busy)
	}
	for ticket := range tickets {
		if ticket != nil {
			ticket.Release()
		}
	}

	// Capacity is shared by candidate and credential slots. Unowned entries are
	// reclaimed oldest-first; an owned full budget fails closed.
	small := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 4})
	small.ReplaceProviders(map[string]string{"p": "cfg"})
	a := small.Identity("cfg", "p", "capacity-a", "a")
	markCandidateRecovery(small, a)
	markCredentialRecovery(small, a)
	now = now.Add(301 * time.Second)
	aTicket, gate := small.Reserve(a, small.NextIdentityObservation())
	if gate.State != GateAllowed {
		t.Fatal(gate)
	}
	b := small.Identity("cfg", "p", "capacity-b", "b")
	markCandidateRecovery(small, b)
	markCredentialRecovery(small, b)
	now = now.Add(301 * time.Second)
	bTicket, gate := small.Reserve(b, small.NextIdentityObservation())
	if gate.State != GateAllowed {
		t.Fatal(gate)
	}
	capacity := small.Identity("cfg", "p", "capacity-c", "c")
	if ticket, gate := small.Reserve(capacity, small.NextIdentityObservation()); ticket != nil || gate.State != GateCapacity || gate.RetryAt != nil {
		t.Fatalf("owned full budget did not fail closed: %+v", gate)
	}
	aTicket.Release()
	bTicket.Release()
	if ticket, gate := small.Reserve(capacity, small.NextIdentityObservation()); gate.State != GateAllowed {
		t.Fatalf("unowned oldest slots were not reclaimed: %+v", gate)
	} else {
		ticket.Release()
	}
}

func hasModel(rows []Observation, model string) bool {
	for _, row := range rows {
		if row.Model == model {
			return true
		}
	}
	return false
}

func markCandidateRecovery(h *Tracker, id Identity) {
	finishFailure(h.Begin(id), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(h.Begin(id), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
}

func markCredentialRecovery(h *Tracker, id Identity) {
	finishFailure(h.Begin(id), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	finishFailure(h.Begin(id), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
}

func TestHealthSharedBudgetTotalBound(t *testing.T) {
	now := time.Unix(9000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }})
	active := make(map[string]string, 2048)
	ids := make([]Identity, 0, 2048)
	for i := 0; i < 2048; i++ {
		provider := fmt.Sprintf("p%04d", i)
		active[provider] = "cfg"
		ids = append(ids, h.Identity("cfg", provider, "m", "k"))
	}
	h.ReplaceProviders(active)
	for _, id := range ids {
		markCandidateRecovery(h, id)
		markCredentialRecovery(h, id)
	}
	now = now.Add(301 * time.Second)
	for _, id := range ids {
		if ticket, gate := h.Reserve(id, h.NextIdentityObservation()); gate.State != GateAllowed || ticket == nil {
			t.Fatalf("reserve within budget: %+v", gate)
		}
	}
	if len(h.entries) != 4096 {
		t.Fatalf("shared entries = %d, want 4096", len(h.entries))
	}
	fresh := h.Identity("cfg", "p-new", "m", "k")
	active["p-new"] = "cfg"
	h.ReplaceProviders(active)
	if ticket, gate := h.Reserve(fresh, h.NextIdentityObservation()); ticket != nil || gate.State != GateCapacity {
		t.Fatalf("budget beyond 4096 did not fail closed: %+v", gate)
	}
}

func TestHealthLateOldKeyRejectedAfterEviction(t *testing.T) {
	now := time.Unix(13000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 2})
	h.ReplaceProviders(map[string]string{"p": "cfg", "q": "cfg"})
	oldKey := h.Identity("cfg", "p", "m", "old-key")
	oldOrder := h.NextIdentityObservation()
	oldClaim := h.ObserveIdentityAt(oldKey, oldOrder)
	currentKey := h.Identity("cfg", "p", "m", "new-key")
	currentOrder := h.NextIdentityObservation()
	if claim := h.ObserveIdentityAt(currentKey, currentOrder); claim == nil {
		t.Fatal("current key was not observed")
	}
	filler := h.Identity("cfg", "q", "m", "filler-key")
	if claim := h.ObserveIdentityAt(filler, h.NextIdentityObservation()); claim == nil {
		t.Fatal("filler was not observed")
	}
	if h.BeginObserved(oldClaim) != nil {
		t.Fatal("rotated old claim survived")
	}
	if late := h.ObserveIdentityAt(oldKey, oldOrder); late != nil {
		t.Fatal("evicted entry allowed a late old key claim")
	}
	if fresh := h.ObserveIdentityAt(currentKey, h.NextIdentityObservation()); fresh == nil {
		t.Fatal("current key was not re-accepted after eviction")
	}
}
