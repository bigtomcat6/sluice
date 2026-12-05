package health

import (
	"reflect"
	"testing"
	"time"

	"sluice/internal/upstream"
)

type healthGateSnapshot struct {
	entries          map[string]entry
	providers        map[string]providerFence
	active           map[string]string
	capacity         int
	used             uint64
	sequence         uint64
	ownerSequence    uint64
	identitySequence uint64
	orderWatermark   uint64
	lastObserved     time.Time
}

func captureHealthGateSnapshot(t *testing.T, h *Tracker) healthGateSnapshot {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot := healthGateSnapshot{
		entries:          make(map[string]entry, len(h.entries)),
		providers:        make(map[string]providerFence, len(h.providers)),
		active:           make(map[string]string, len(h.active)),
		capacity:         h.capacity,
		used:             h.used,
		sequence:         h.sequence,
		ownerSequence:    h.ownerSequence,
		identitySequence: h.identitySequence,
		orderWatermark:   h.orderWatermark,
		lastObserved:     h.lastObserved,
	}
	for key, e := range h.entries {
		clone := *e
		clone.buckets = append([]bucket(nil), e.buckets...)
		clone.classes = make(map[upstream.FailureClass]*classState, len(e.classes))
		for class, state := range e.classes {
			classClone := *state
			classClone.terminals = append([]terminalEvidence(nil), state.terminals...)
			clone.classes[class] = &classClone
		}
		if e.status != nil {
			status := *e.status
			clone.status = &status
		}
		if e.code != nil {
			code := *e.code
			clone.code = &code
		}
		snapshot.entries[key] = clone
	}
	for provider, fence := range h.providers {
		snapshot.providers[provider] = *fence
	}
	for provider, config := range h.active {
		snapshot.active[provider] = config
	}
	return snapshot
}

func assertHealthGateReadOnly(t *testing.T, h *Tracker, id Identity, order uint64, want GateState) GateResult {
	t.Helper()
	before := captureHealthGateSnapshot(t, h)
	got := h.GateReadOnly(id, order)
	after := captureHealthGateSnapshot(t, h)
	if got.State != want {
		t.Fatalf("GateReadOnly(%s, %d) state = %v, want %v", id, order, got.State, want)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("GateReadOnly(%s, %d) mutated tracker state", id, order)
	}
	return got
}

func TestAllocationHealthGateReadOnly(t *testing.T) {
	t.Run("healthy is allowed without state changes", func(t *testing.T) {
		h, _ := trackerAt(time.Unix(24000, 0))
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		id := h.Identity("cfg", "p", "healthy", "healthy-key")
		order := h.NextIdentityObservation()
		if h.ObserveIdentityAt(id, order) == nil {
			t.Fatal("healthy identity was not observed")
		}
		for i := 0; i < 3; i++ {
			gate := assertHealthGateReadOnly(t, h, id, order, GateAllowed)
			if gate.RetryAt != nil {
				t.Fatalf("allowed gate returned RetryAt: %v", gate.RetryAt)
			}
		}
		if !h.lastObserved.IsZero() {
			t.Fatalf("read advanced the tracker clock to %s", h.lastObserved)
		}
		assertHealthGateReadOnly(t, h, id, 0, GateStale)
		missing := h.Identity("cfg", "p", "missing", "missing-key")
		assertHealthGateReadOnly(t, h, missing, h.NextIdentityObservation(), GateAllowed)
		unknownProvider := h.Identity("cfg", "absent", "missing", "missing-key")
		assertHealthGateReadOnly(t, h, unknownProvider, h.NextIdentityObservation(), GateStale)
	})

	t.Run("candidate cooling applies only to the observed identity", func(t *testing.T) {
		start := time.Unix(25000, 0)
		h, now := trackerAt(start)
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		id := h.Identity("cfg", "p", "candidate-cool", "candidate-key")
		markCandidateRecovery(h, id)
		order := h.NextIdentityObservation()
		until := start.Add(60 * time.Second)
		gate := assertHealthGateReadOnly(t, h, id, order, GateCooling)
		if gate.RetryAt == nil || !gate.RetryAt.Equal(until) {
			t.Fatalf("candidate RetryAt = %v, want %s", gate.RetryAt, until)
		}
		*now = start.Add(10 * time.Second)
		for i := 0; i < 3; i++ {
			gate = assertHealthGateReadOnly(t, h, id, order, GateCooling)
			if gate.RetryAt == nil || !gate.RetryAt.Equal(until) {
				t.Fatalf("repeated read moved candidate RetryAt to %v", gate.RetryAt)
			}
		}
		otherModel := h.Identity("cfg", "p", "other-model", "candidate-key")
		assertHealthGateReadOnly(t, h, otherModel, h.NextIdentityObservation(), GateAllowed)
		otherOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(otherModel, otherOrder) == nil {
			t.Fatal("other model was not observed")
		}
		assertHealthGateReadOnly(t, h, otherModel, otherOrder, GateAllowed)
		*now = until
		assertHealthGateReadOnly(t, h, id, order, GateAllowed)
	})

	t.Run("credential cooling crosses models without creating a candidate", func(t *testing.T) {
		start := time.Unix(26000, 0)
		h, now := trackerAt(start)
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		observed := h.Identity("cfg", "p", "credential-observed", "shared-key")
		markCredentialRecovery(h, observed)
		unobserved := h.Identity("cfg", "p", "credential-unobserved", "shared-key")
		order := h.NextIdentityObservation()
		until := start.Add(300 * time.Second)
		gate := assertHealthGateReadOnly(t, h, unobserved, order, GateCooling)
		if gate.RetryAt == nil || !gate.RetryAt.Equal(until) {
			t.Fatalf("credential RetryAt = %v, want %s", gate.RetryAt, until)
		}
		assertHealthGateReadOnly(t, h, observed, h.NextIdentityObservation(), GateCooling)
		if len(h.entries) != 2 {
			t.Fatalf("read-only credential check created a scope: %d entries", len(h.entries))
		}
		*now = until
		assertHealthGateReadOnly(t, h, observed, h.NextIdentityObservation(), GateAllowed)
	})

	t.Run("candidate owner is busy but never claimed by the read", func(t *testing.T) {
		start := time.Unix(27000, 0)
		h, now := trackerAt(start)
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		id := h.Identity("cfg", "p", "candidate-owner", "owner-key")
		markCandidateRecovery(h, id)
		*now = start.Add(61 * time.Second)
		owner, gate := h.Reserve(id, h.NextIdentityObservation())
		if gate.State != GateAllowed || owner == nil || !owner.ownCandidate {
			t.Fatalf("candidate owner fixture = %v/%+v", owner, gate)
		}
		assertHealthGateReadOnly(t, h, id, h.NextIdentityObservation(), GateBusy)
		assertHealthGateReadOnly(t, h, id, h.NextIdentityObservation(), GateBusy)
		owner.Progress()
		assertHealthGateReadOnly(t, h, id, h.NextIdentityObservation(), GateAllowed)

		first, gate := h.Reserve(id, h.NextIdentityObservation())
		if gate.State != GateAllowed || first == nil {
			t.Fatalf("post-read reserve = %v/%+v", first, gate)
		}
		second, gate := h.Reserve(id, h.NextIdentityObservation())
		if second != nil || gate.State != GateBusy {
			t.Fatalf("post-read competition = %v/%+v", second, gate)
		}
		first.Release()
		owner.Release()
	})

	t.Run("credential owner is shared across models and read-only", func(t *testing.T) {
		start := time.Unix(28000, 0)
		h, now := trackerAt(start)
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		observed := h.Identity("cfg", "p", "credential-owner-observed", "owner-shared")
		markCredentialRecovery(h, observed)
		*now = start.Add(301 * time.Second)
		owner, gate := h.Reserve(observed, h.NextIdentityObservation())
		if gate.State != GateAllowed || owner == nil || !owner.ownCredential {
			t.Fatalf("credential owner fixture = %v/%+v", owner, gate)
		}
		unobserved := h.Identity("cfg", "p", "credential-owner-unobserved", "owner-shared")
		order := h.NextIdentityObservation()
		assertHealthGateReadOnly(t, h, unobserved, order, GateBusy)
		assertHealthGateReadOnly(t, h, observed, h.NextIdentityObservation(), GateBusy)
		owner.Progress()
		assertHealthGateReadOnly(t, h, observed, h.NextIdentityObservation(), GateAllowed)
		owner.Release()
	})

	t.Run("zero, old order and fences are stale", func(t *testing.T) {
		h, _ := trackerAt(time.Unix(29000, 0))
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		id := h.Identity("cfg", "p", "fenced", "key")
		oldOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(id, oldOrder) == nil {
			t.Fatal("identity was not observed")
		}
		assertHealthGateReadOnly(t, h, id, oldOrder, GateAllowed)
		assertHealthGateReadOnly(t, h, id, 0, GateStale)
		missing := h.Identity("cfg", "p", "never-observed", "missing")
		assertHealthGateReadOnly(t, h, missing, h.NextIdentityObservation(), GateAllowed)
		wrongConfig := h.Identity("other", "p", "fenced", "key")
		assertHealthGateReadOnly(t, h, wrongConfig, h.NextIdentityObservation(), GateStale)

		cutoff := h.NextIdentityObservation()
		h.ForgetProviderAt("p", cutoff)
		freshOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(id, freshOrder) == nil {
			t.Fatal("fresh identity was not re-observed")
		}
		assertHealthGateReadOnly(t, h, id, oldOrder, GateStale)
		assertHealthGateReadOnly(t, h, id, cutoff, GateStale)
		assertHealthGateReadOnly(t, h, id, freshOrder, GateAllowed)

		oldKey := h.Identity("cfg", "p", "rotation", "old-key")
		oldKeyOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(oldKey, oldKeyOrder) == nil {
			t.Fatal("old key was not observed")
		}
		newKey := h.Identity("cfg", "p", "rotation", "new-key")
		if h.ObserveIdentityAt(newKey, h.NextIdentityObservation()) == nil {
			t.Fatal("new key was not observed")
		}
		assertHealthGateReadOnly(t, h, oldKey, oldKeyOrder, GateStale)
	})
}

// TestAllocationHealthGateReadOnlyMatchesReserve pins the eligibility rules the
// read-only gate shares with Reserve: an identity whose scopes were never
// materialized or were evicted is not stale, a newer captured order may replace
// the credential generation, and only real old orders/fences or identity
// mismatches stay stale.
func TestAllocationHealthGateReadOnlyMatchesReserve(t *testing.T) {
	t.Run("first credential is eligible without observation", func(t *testing.T) {
		h, _ := trackerAt(time.Unix(30000, 0))
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		id := h.Identity("cfg", "p", "first", "first-key")
		order := h.NextIdentityObservation()
		assertHealthGateReadOnly(t, h, id, order, GateAllowed)
		ticket, gate := h.Reserve(id, order)
		if ticket == nil || gate.State != GateAllowed {
			t.Fatalf("Reserve after read-only allowed = %v/%+v, want ticket", ticket, gate)
		}
		ticket.Release()
	})

	t.Run("evicted candidate stays eligible for the same credential", func(t *testing.T) {
		now := time.Unix(31000, 0)
		h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 3})
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		a := h.Identity("cfg", "p", "model-a", "shared")
		aOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(a, aOrder) == nil {
			t.Fatal("model a was not observed")
		}
		for _, model := range []string{"model-b", "model-c"} {
			if h.ObserveIdentityAt(h.Identity("cfg", "p", model, "shared"), h.NextIdentityObservation()) == nil {
				t.Fatalf("%s was not observed", model)
			}
		}
		if h.entries[a.digest] != nil || h.entries[a.credential] == nil {
			t.Fatalf("fixture did not evict only the candidate slot: %d entries", len(h.entries))
		}
		newOrder := h.NextIdentityObservation()
		assertHealthGateReadOnly(t, h, a, newOrder, GateAllowed)
		ticket, gate := h.Reserve(a, newOrder)
		if ticket == nil || gate.State != GateAllowed {
			t.Fatalf("Reserve for evicted candidate = %v/%+v, want ticket", ticket, gate)
		}
		ticket.Release()
	})

	t.Run("newer credential replaces the generation without inherited cooling", func(t *testing.T) {
		start := time.Unix(32000, 0)
		h, _ := trackerAt(start)
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		old := h.Identity("cfg", "p", "model", "old-key")
		oldOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(old, oldOrder) == nil {
			t.Fatal("old credential was not observed")
		}
		markCredentialRecovery(h, old)
		fresh := h.Identity("cfg", "p", "model", "new-key")
		freshOrder := h.NextIdentityObservation()
		assertHealthGateReadOnly(t, h, fresh, freshOrder, GateAllowed)
		ticket, gate := h.Reserve(fresh, freshOrder)
		if ticket == nil || gate.State != GateAllowed {
			t.Fatalf("Reserve for newer credential = %v/%+v, want ticket", ticket, gate)
		}
		ticket.Release()
		assertHealthGateReadOnly(t, h, old, oldOrder, GateStale)
		if ticket, gate := h.Reserve(old, oldOrder); ticket != nil || gate.State != GateStale {
			t.Fatalf("old order Reserve after rotation = %v/%+v, want stale", ticket, gate)
		}
	})

	t.Run("zero, old order, old fence and config mismatch stay stale", func(t *testing.T) {
		h, _ := trackerAt(time.Unix(33000, 0))
		h.ReplaceProviders(map[string]string{"p": "cfg"})
		old := h.Identity("cfg", "p", "model", "old")
		oldOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(old, oldOrder) == nil {
			t.Fatal("old identity was not observed")
		}
		current := h.Identity("cfg", "p", "model", "current")
		currentOrder := h.NextIdentityObservation()
		if h.ObserveIdentityAt(current, currentOrder) == nil {
			t.Fatal("current identity was not observed")
		}
		assertHealthGateReadOnly(t, h, old, oldOrder, GateStale)
		if ticket, gate := h.Reserve(old, oldOrder); ticket != nil || gate.State != GateStale {
			t.Fatalf("old order Reserve = %v/%+v, want stale", ticket, gate)
		}
		assertHealthGateReadOnly(t, h, current, 0, GateStale)
		if ticket, gate := h.Reserve(current, 0); ticket != nil || gate.State != GateStale {
			t.Fatalf("zero order Reserve = %v/%+v, want stale", ticket, gate)
		}
		cutoff := h.NextIdentityObservation()
		h.ForgetProviderAt("p", cutoff)
		assertHealthGateReadOnly(t, h, current, cutoff, GateStale)
		if ticket, gate := h.Reserve(current, cutoff); ticket != nil || gate.State != GateStale {
			t.Fatalf("old fence Reserve = %v/%+v, want stale", ticket, gate)
		}
		wrongConfig := h.Identity("other", "p", "model", "current")
		wrongOrder := h.NextIdentityObservation()
		assertHealthGateReadOnly(t, h, wrongConfig, wrongOrder, GateStale)
		if ticket, gate := h.Reserve(wrongConfig, wrongOrder); ticket != nil || gate.State != GateStale {
			t.Fatalf("config mismatch Reserve = %v/%+v, want stale", ticket, gate)
		}
	})
}
