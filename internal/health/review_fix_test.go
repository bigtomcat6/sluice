package health

import (
	"net/http"
	"testing"
	"time"

	"sluice/internal/upstream"
)

// An older success dispatched before a corroborated newer ordinary 400 must not
// clear the cooldown when it finishes later.
func TestOlderSuccessCannotClearCorroboratedNewerOrdinary400(t *testing.T) {
	start := time.Unix(950000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	olderSuccess := h.Begin(id)
	c := h.Begin(id).Finish(ordinary400Result("one"))
	if c == nil {
		t.Fatal("ordinary 400 emitted no corroboration evidence")
	}
	if !c.Apply() {
		t.Fatal("corroboration did not apply")
	}
	if got := retryDuration(t, h.State(id), *now); got != 30*time.Second {
		t.Fatalf("corroborated 400 = %s, want 30s", got)
	}
	finishCandidateSuccess(olderSuccess, upstream.FailureTemporary)
	if got := retryDuration(t, h.State(id), *now); got != 30*time.Second {
		t.Fatalf("older success wiped the corroborated cooldown: %s", got)
	}
}

// A failure that immediate settlement already penalized must not emit
// corroboration evidence. The reported sequence is 400 completions at ordinals
// 1, 2 and 4 tripping the batch, a later ordinal-3 failure, then stale evidence
// for ordinal 4 re-penalizing on a different-endpoint success.
func TestPenalizedBatchFailureEmitsNoCorroboration(t *testing.T) {
	start := time.Unix(960000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	t1 := h.Begin(id)
	t2 := h.Begin(id)
	t3 := h.Begin(id)
	t4 := h.Begin(id)
	t1.Finish(ordinary400Result("a"))
	t2.Finish(ordinary400Result("b"))
	c4 := t4.Finish(ordinary400Result("c"))
	t3.Finish(Result{Status: http.StatusServiceUnavailable, Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30)})
	if c4 != nil {
		t.Fatalf("penalized batch failure retained corroboration evidence")
	}
	// The batch used the base rung; the ordinal-3 failure advances once and the
	// higher ordinal-4 penalty marker is not lost to the lower ordinal.
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("batch plus ordinal-3 failure = %s, want 1m", got)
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

// A partial recovery newer than a plain 503 but older than a surviving
// ordinary-400 batch keeps the batch rung and deadline, so a later failure
// advances instead of restarting at the base tier and never shortens it.
func TestPartialRecoveryPreservesBatchRungAndDeadline(t *testing.T) {
	start := time.Unix(980000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	finishFailure(h.Begin(id), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	success := h.Begin(id)
	h.Begin(id).Finish(ordinary400Result("a"))
	h.Begin(id).Finish(ordinary400Result("b"))
	h.Begin(id).Finish(ordinary400Result("c"))
	state := h.State(id)
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("batch did not cool: %+v", state)
	}
	batchUntil := *state.RetryAt
	finishCandidateSuccess(success, upstream.FailureTemporary)
	state = h.State(id)
	if state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != batchUntil {
		t.Fatalf("partial recovery lost the batch deadline: %+v, want %s", state, batchUntil)
	}
	finishFailure(h.Begin(id), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if got := retryDuration(t, h.State(id), *now); got != 2*time.Minute {
		t.Fatalf("post-partial failure = %s, want next rung 2m", got)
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
		{"ordinary_request_400", http.StatusBadRequest, upstream.FailureTemporary, upstream.ScopeCandidate, true},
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
