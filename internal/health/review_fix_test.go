package health

import (
	"net/http"
	"testing"
	"time"

	"sluice/internal/upstream"
)

// An older success dispatched before a newer plain 400/422 must not clear the
// immediate C60 cooldown when it finishes later.
func TestOlderSuccessCannotClearNewerPlainRejection(t *testing.T) {
	start := time.Unix(950000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	olderSuccess := h.Begin(id)
	c := h.Begin(id).Finish(plainRejectionResult(http.StatusBadRequest))
	if c == nil || !c.Apply() {
		t.Fatal("plain rejection corroboration did not apply")
	}
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("plain rejection = %s, want 1m", got)
	}
	finishCandidateSuccess(olderSuccess, upstream.FailureRequest)
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("older success wiped the plain rejection cooldown: %s", got)
	}
}

// Corroboration evidence is bound to the original candidate entry lifetime, so
// eviction plus recreation of the same identity cannot let it apply.
func TestCorroborationDoesNotSurviveEntryRecreation(t *testing.T) {
	now := time.Unix(970000, 0)
	h := NewTracker(Options{Now: func() time.Time { return now }, Capacity: 2})
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	c := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	if c == nil {
		t.Fatal("404 emitted no corroboration evidence")
	}
	other := h.Identity("cfg", "p", "other", "k")
	h.ObserveIdentity(other)
	if h.Begin(id) == nil {
		t.Fatal("original identity was not recreated")
	}
	if c.Apply() {
		t.Fatal("stale corroboration applied to a recreated entry lifetime")
	}
}

// A newer 404 that did not apply any penalty must not discard an earlier 404's
// valid corroboration proof.
func TestNewerUnpenalized404KeepsEarlierProof(t *testing.T) {
	start := time.Unix(990000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	c := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	if c == nil {
		t.Fatal("first 404 emitted no evidence")
	}
	*now = start.Add(61 * time.Second)
	h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	if !c.Apply() {
		t.Fatal("newer unpenalized 404 discarded the earlier proof")
	}
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("corroborated earlier 404 = %s, want 1m", got)
	}
}

func TestInterveningRecoveryCoversOlder404Proof(t *testing.T) {
	for _, order := range []string{"recovery_first", "proof_first"} {
		t.Run(order, func(t *testing.T) {
			start := time.Unix(995000, 0)
			h, now := trackerAt(start)
			h.ReplaceProviders(map[string]string{"p": "cfg"})
			id := h.Identity("cfg", "p", "m", "k")
			rejection := Result{
				Status:  http.StatusNotFound,
				Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
			}
			proof := h.Begin(id).Finish(rejection)
			if proof == nil {
				t.Fatal("first 404 did not retain proof")
			}
			success := h.Begin(id)
			newer := h.Begin(id)
			*now = start.Add(61 * time.Second)
			newer.Finish(rejection)
			before := h.State(id)
			if before.RetryAt != nil || before.ObservedAt == nil {
				t.Fatalf("out-of-window 404 must be unpenalized: %+v", before)
			}
			if order == "proof_first" && !proof.Apply() {
				t.Fatal("proof before the covering recovery must apply")
			}

			*now = now.Add(time.Second)
			finishCandidateSuccess(success, upstream.FailureUnknown404)
			replayed := order == "recovery_first" && proof.Apply()
			if state := h.State(id); state.RetryAt != nil || replayed {
				t.Fatalf("covering recovery left older proof effective: replayed=%t, state=%+v", replayed, state)
			} else if state.Status == nil || *state.Status != http.StatusNotFound || state.ObservedAt == nil || *state.ObservedAt != *before.ObservedAt {
				t.Fatalf("covering recovery overwrote the newer 404: %+v", state)
			}
			h.Begin(id).Finish(rejection)
			if got := retryDuration(t, h.State(id), *now); got != time.Minute {
				t.Fatalf("next 404 with the surviving observation = %s, want 1m", got)
			}
		})
	}
}

// The corroboration gate accepts only the real ordinary 400/404/5xx statuses
// for candidate classes, and never widens to quota, credential or veto classes.
func TestCorroboratableMatrix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		class  upstream.FailureClass
		scope  upstream.FailureScope
		want   bool
	}{
		{"temporary_400", http.StatusBadRequest, upstream.FailureTemporary, upstream.ScopeCandidate, true},
		{"plain_request_400", http.StatusBadRequest, upstream.FailureRequest, upstream.ScopeCandidate, true},
		{"plain_request_422", http.StatusUnprocessableEntity, upstream.FailureRequest, upstream.ScopeCandidate, true},
		{"plain_request_413", http.StatusRequestEntityTooLarge, upstream.FailureRequest, upstream.ScopeCandidate, false},
		{"plain_408", http.StatusRequestTimeout, upstream.FailureTemporary, upstream.ScopeCandidate, true},
		{"plain_503", http.StatusServiceUnavailable, upstream.FailureTemporary, upstream.ScopeCandidate, true},
		{"unknown_404", http.StatusNotFound, upstream.FailureUnknown404, upstream.ScopeCandidate, true},
		{"model_404", http.StatusNotFound, upstream.FailureModel, upstream.ScopeCandidate, true},
		{"capability_404", http.StatusNotFound, upstream.FailureCapability, upstream.ScopeCandidate, true},
		{"quota_404", http.StatusNotFound, upstream.FailureQuota, upstream.ScopeCandidate, false},
		{"credential_404", http.StatusNotFound, upstream.FailureCredential, upstream.ScopeCredential, false},
		{"model_400", http.StatusBadRequest, upstream.FailureModel, upstream.ScopeCandidate, false},
		{"temporary_404", http.StatusNotFound, upstream.FailureTemporary, upstream.ScopeCandidate, false},
		{"unknown_403", http.StatusForbidden, upstream.FailureUnknown403, upstream.ScopeCandidate, false},
		{"request_veto", http.StatusBadRequest, upstream.FailureRequest, upstream.ScopeNone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Result{Status: tc.status, Failure: upstream.Failure{Class: tc.class, Scope: tc.scope, Penalty: upstream.PenaltyC60}}
			if tc.class == upstream.FailureTemporary {
				r.Failure.Penalty = upstream.PenaltyT30
			}
			if got := corroboratable(r); got != tc.want {
				t.Fatalf("corroboratable = %t, want %t", got, tc.want)
			}
		})
	}
}

// A 404 classified as a candidate model failure is corroborated inside its own
// class and ladder, not reclassified as an unknown 404.
func TestModelNotFound404CorroboratesWithinModelClass(t *testing.T) {
	start := time.Unix(1000000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	c := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureModel, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	if c == nil {
		t.Fatal("model-class 404 emitted no corroboration evidence")
	}
	if !c.Apply() {
		t.Fatal("model-class 404 corroboration did not apply")
	}
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("model-class 404 = %s, want 1m", got)
	}
	*now = now.Add(61 * time.Second)
	finishFailure(h.Begin(id), upstream.FailureModel, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := retryDuration(t, h.State(id), *now); got != 2*time.Minute {
		t.Fatalf("model class ladder = %s, want 2m", got)
	}
}
