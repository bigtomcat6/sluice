package health

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func TestHealthLateSuccessKeepsNewFailureAndCancelledDoesNotCool(t *testing.T) {
	now := time.Unix(1000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "key")
	old := h.Begin(id)
	next := h.Begin(id)
	finishFailure(next, upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "60")
	finishCandidateSuccess(old, upstream.FailureRateLimit)
	if h.State(id).State != "cooling" {
		t.Fatal("old success cleared new failure")
	}
	h.Begin(id).Finish(Result{Cancelled: true})
	if h.State(id).RetryAt == nil || *h.State(id).RetryAt != now.Add(time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Fatal("cancel changed cooling")
	}
}

func TestHealthCredentialRotationUnknownAndProviderIDReused(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	a := h.Identity("cfg", "p", "m", "OLD_SECRET")
	finishFailure(h.Begin(a), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	b := h.Identity("cfg", "p", "m", "NEW_SECRET")
	h.ObserveIdentity(b)
	if h.State(b).State != "unknown" || len(h.ByProvider("cfg", "p")) != 0 {
		t.Fatal("rotation inherited state")
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", a, a), "SECRET") {
		t.Fatal("digest output")
	}
	finishCandidateSuccess(h.Begin(b), upstream.FailureTemporary)
	h.ReplaceProviders(map[string]string{})
	h.ReplaceProviders(map[string]string{"p": "newcfg"})
	if len(h.ByProvider("newcfg", "p")) != 0 {
		t.Fatal("provider reused state")
	}
}

func TestHealthBucketsBoundedAndClockStep(t *testing.T) {
	now := time.Unix(10000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 4096})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	for i := 0; i < 4097; i++ {
		id := h.Identity("cfg", "p", fmt.Sprint(i), "key")
		finishCandidateSuccess(h.Begin(id), upstream.FailureTemporary)
	}
	if len(h.entries) > 4096 {
		t.Fatal("LRU unbounded")
	}
	id := h.Identity("cfg", "p", "m", "key")
	for i := 0; i < 40; i++ {
		now = now.Add(time.Minute)
		finishCandidateSuccess(h.Begin(id), upstream.FailureTemporary)
	}
	state := h.State(id)
	if state.Requests != 15 {
		t.Fatal("window not bounded", state.Requests)
	}
	cold := h.Identity("cfg", "p", "cold", "key")
	finishFailure(h.Begin(cold), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "60")
	until := *h.State(cold).RetryAt
	lastObserved := now
	now = now.Add(-time.Hour)
	if got := h.State(id); got.State != "healthy" || got.Requests != 15 {
		t.Fatalf("backward clock changed observation projection: %+v", got)
	}
	if got := h.State(cold); got.State != "cooling" || got.RetryAt == nil || *got.RetryAt != until {
		t.Fatalf("backward clock expired penalty: %+v", got)
	}
	now = lastObserved
}

func TestHealthGETDoesNotResolveCredentialsOrCreateEntry(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	for i := 0; i < 5; i++ {
		if len(h.ByProvider("cfg", "p")) != 0 {
			t.Fatal("invented report")
		}
	}
	if len(h.entries) != 0 {
		t.Fatal("read created cache")
	}
}

func TestHealthRevokedIdentityLateFinishCannotResurrectRecreatedEntry(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "same-key")
	old := h.Begin(id)
	h.ForgetProvider("p")
	h.Begin(id)
	finishFailure(old, upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if h.State(id).State != "unknown" {
		t.Fatal("old ticket resurrected state after revocation")
	}
}

func TestHealthDelayedOldCredentialCannotEraseNewCooldown(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	old := h.Identity("cfg", "p", "m", "old")
	next := h.Identity("cfg", "p", "m", "new")
	oldOrder := h.NextIdentityObservation()
	oldClaim := h.ObserveIdentityAt(old, oldOrder)
	newClaim := h.ObserveIdentityAt(next, h.NextIdentityObservation())
	finishFailure(h.BeginObserved(newClaim), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	if oldClaim != nil {
		h.BeginObserved(oldClaim).Finish(Result{BusinessSuccess: true})
	}
	if h.State(next).State != "cooling" {
		t.Fatal("old Begin erased new key cooldown")
	}
	if late := h.ObserveIdentityAt(old, oldOrder); late != nil {
		h.BeginObserved(late).Finish(Result{BusinessSuccess: true})
	}
	if h.State(next).State != "cooling" {
		t.Fatal("late credential IO erased new key cooldown")
	}
}

func TestHealthSameIdentityConcurrentClaimsAndRevocation(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "key")
	older := h.ObserveIdentityAt(id, h.NextIdentityObservation())
	newer := h.ObserveIdentityAt(id, h.NextIdentityObservation())
	finishFailure(h.BeginObserved(newer), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	finishFailure(h.BeginObserved(older), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if h.State(id).Requests != 2 {
		t.Fatal("same credential dispatch lost")
	}
	order := h.NextIdentityObservation()
	h.ForgetProvider("p")
	claim := h.ObserveIdentityAt(id, order)
	if claim != nil {
		finishFailure(h.BeginObserved(claim), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	}
	if len(h.ByProvider("cfg", "p")) != 0 {
		t.Fatal("revocation resurrected old credential")
	}
}

func TestHealthCredentialRotationInvalidatesOtherModels(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	old := h.Identity("cfg", "p", "other", "old")
	finishFailure(h.Begin(old), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	oldOrder := h.NextIdentityObservation()
	next := h.Identity("cfg", "p", "m", "new")
	claim := h.ObserveIdentityAt(next, h.NextIdentityObservation())
	finishFailure(h.BeginObserved(claim), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	if len(h.ByProvider("cfg", "p")) != 1 || h.State(old).State != "unknown" {
		t.Fatal("other model kept old credential state")
	}
	if late := h.ObserveIdentityAt(old, oldOrder); late != nil {
		h.BeginObserved(late).Finish(Result{BusinessSuccess: true})
	}
	if h.State(next).State != "cooling" {
		t.Fatal("late old model cleared new key")
	}
}

func TestHealthOrderedUnavailablePreservesNewerModelAndRevokesOlderClaims(t *testing.T) {
	h := NewTracker(Options{})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	oldFailure := h.NextIdentityObservation()
	id := h.Identity("cfg", "p", "other-model", "new-key")
	newOrder := h.NextIdentityObservation()
	claim := h.ObserveIdentityAt(id, newOrder)
	finishFailure(h.BeginObserved(claim), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "")
	h.ForgetProviderAt("p", oldFailure)
	if h.State(id).State != "cooling" {
		t.Fatal("old missing credential erased newer model cooldown")
	}
	h.ForgetProviderAt("p", h.NextIdentityObservation())
	finishFailure(claimTicket(h, claim), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if late := h.ObserveIdentityAt(id, newOrder); late != nil {
		finishFailure(h.BeginObserved(late), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	}
	if len(h.ByProvider("cfg", "p")) != 0 {
		t.Fatal("current revocation failed or an older read resurrected health")
	}
	finishCandidateSuccess(h.Begin(id), upstream.FailureTemporary)
	if h.State(id).State != "healthy" {
		t.Fatal("fresh read after credential recovery remained invalidated")
	}
}

func claimTicket(h *Tracker, claim *IdentityClaim) *Ticket { return h.BeginObserved(claim) }
