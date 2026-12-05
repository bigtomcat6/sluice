package health

import (
	"net/http"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func ordinary400Result(session string) Result {
	return Result{
		Status:        http.StatusBadRequest,
		Failure:       testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
		Ordinary400:   true,
		SessionDigest: session,
	}
}

// Three distinct inbound sessions inside the recent window are the only
// condition that cools a candidate for a plain 400. One session, two sessions,
// repeated sessions and a single observation stay neutral.
func TestOrdinary400BatchRequiresThreeDistinctSessions(t *testing.T) {
	start := time.Unix(400000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	sessions := []string{"session-a", "session-b", "session-a"}
	for i, session := range sessions {
		*now = start.Add(time.Duration(i) * time.Second)
		h.Begin(id).Finish(ordinary400Result(session))
		if state := h.State(id); state.State == "cooling" {
			t.Fatalf("session %d (%s) cooled before three distinct sessions: %+v", i+1, session, state)
		}
	}
	*now = start.Add(3 * time.Second)
	h.Begin(id).Finish(ordinary400Result("session-c"))
	state := h.State(id)
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("three distinct sessions did not cool: %+v", state)
	}
	want := now.UTC().Add(30 * time.Second).UTC().Format(time.RFC3339Nano)
	if *state.RetryAt != want {
		t.Fatalf("ordinary 400 T30 until = %s, want %s", *state.RetryAt, want)
	}
}

// The 60-second boundary is rolling. A first session older than the window no
// longer counts, so two of three distinct sessions never cool.
func TestOrdinary400WindowPrunesExpiredSessions(t *testing.T) {
	start := time.Unix(410000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	h.Begin(id).Finish(ordinary400Result("first"))
	*now = start.Add(59 * time.Second)
	h.Begin(id).Finish(ordinary400Result("second"))
	*now = start.Add(61 * time.Second)
	h.Begin(id).Finish(ordinary400Result("third"))
	if state := h.State(id); state.State == "cooling" || state.RetryAt != nil {
		t.Fatalf("expired session still counted: %+v", state)
	}
	*now = start.Add(62 * time.Second)
	h.Begin(id).Finish(ordinary400Result("fourth"))
	if state := h.State(id); state.State != "cooling" {
		t.Fatalf("three live distinct sessions did not cool: %+v", state)
	}
}

// The spec counts three distinct sessions inside 60 seconds. A verified success
// for the temporary class between the second and third report does not erase
// the earlier session evidence, so the third still cools.
func TestOrdinary400BatchCountsAcrossInterveningSuccess(t *testing.T) {
	start := time.Unix(420000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	h.Begin(id).Finish(ordinary400Result("a"))
	*now = start.Add(time.Second)
	h.Begin(id).Finish(ordinary400Result("b"))
	*now = start.Add(2 * time.Second)
	finishCandidateSuccess(h.Begin(id), upstream.FailureTemporary)
	*now = start.Add(3 * time.Second)
	h.Begin(id).Finish(ordinary400Result("c"))
	state := h.State(id)
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("intervening success erased ordinary-400 batch evidence: %+v", state)
	}
	want := now.UTC().Add(30 * time.Second).UTC().Format(time.RFC3339Nano)
	if *state.RetryAt != want {
		t.Fatalf("ordinary 400 T30 until = %s, want %s", *state.RetryAt, want)
	}
}

// Batch evidence is ordered by completion instant, not dispatch order. A newer
// 500's already-expired T30 must not fence off an older-dispatched request
// whose plain 400 completes the three-session batch.
func TestOrdinary400BatchPenaltyNotSuppressedByNewerFailureFence(t *testing.T) {
	start := time.Unix(440000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	old := h.Begin(id)
	h.Begin(id).Finish(Result{
		Status:  http.StatusInternalServerError,
		Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
	})
	*now = start.Add(time.Second)
	h.Begin(id).Finish(ordinary400Result("b"))
	*now = start.Add(2 * time.Second)
	h.Begin(id).Finish(ordinary400Result("c"))
	*now = start.Add(31 * time.Second)
	old.Finish(ordinary400Result("a"))
	state := h.State(id)
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("older qualifying 400 did not apply the batch penalty: %+v", state)
	}
	// The earlier 500 already used the base Temporary rung, so this qualified
	// batch advances to the next rung.
	want := now.UTC().Add(60 * time.Second).UTC().Format(time.RFC3339Nano)
	if *state.RetryAt != want {
		t.Fatalf("ordinary 400 T30 until = %s, want %s", *state.RetryAt, want)
	}
}

func TestOrdinary400BatchRecoveryRequiresSuccessNewerThanAllContributors(t *testing.T) {
	start := time.Unix(450000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	beforeAll := h.Begin(id)
	slow400 := h.Begin(id)
	beforeNewest := h.Begin(id)
	h.Begin(id).Finish(ordinary400Result("b"))
	*now = start.Add(time.Second)
	h.Begin(id).Finish(ordinary400Result("c"))
	afterAll := h.Begin(id)
	*now = start.Add(2 * time.Second)
	slow400.Finish(ordinary400Result("a"))
	want := start.Add(32 * time.Second).UTC().Format(time.RFC3339Nano)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("batch = %+v, want cooling until %s", state, want)
	}

	*now = start.Add(3 * time.Second)
	finishCandidateSuccess(beforeAll, upstream.FailureTemporary)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("success dispatched before the batch cleared its cooldown: %+v", state)
	}
	*now = start.Add(4 * time.Second)
	finishCandidateSuccess(beforeNewest, upstream.FailureTemporary)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("success newer than the last completion's dispatch but older than another contributor cleared the batch: %+v", state)
	}
	*now = start.Add(5 * time.Second)
	finishCandidateSuccess(afterAll, upstream.FailureTemporary)
	if state := h.State(id); state.State != "healthy" || state.RetryAt != nil {
		t.Fatalf("success newer than all contributors did not recover the batch: %+v", state)
	}
}

func TestOrdinary400BatchCannotReplayNewestContributorProof(t *testing.T) {
	h, now := trackerAt(time.Unix(455000, 0))
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")
	first, second, third := h.Begin(id), h.Begin(id), h.Begin(id)
	second.Finish(ordinary400Result("b"))
	proof := third.Finish(ordinary400Result("c"))
	if proof == nil {
		t.Fatal("second distinct completion did not retain proof")
	}
	first.Finish(ordinary400Result("a"))
	if got := retryDuration(t, h.State(id), *now); got != 30*time.Second {
		t.Fatalf("batch cooldown = %s, want 30s", got)
	}
	applied := proof.Apply() // A later success at a different endpoint proves the third dispatch.
	if got := retryDuration(t, h.State(id), *now); got != 30*time.Second || applied {
		t.Fatalf("batch contributor replay: applied=%t, cooldown=%s, want false and 30s", applied, got)
	}
}

func TestOrdinary400BatchDoesNotFenceOtherTemporaryFailuresOrTheirRecovery(t *testing.T) {
	start := time.Unix(460000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	serverError := h.Begin(id)
	serverRecovery := h.Begin(id)
	h.Begin(id).Finish(ordinary400Result("a"))
	h.Begin(id).Finish(ordinary400Result("b"))
	h.Begin(id).Finish(ordinary400Result("c"))

	*now = start.Add(time.Second)
	serverError.Finish(Result{
		Status:  http.StatusInternalServerError,
		Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
	})
	// The batch used the base Temporary rung, so the following 500 advances to
	// the next rung and extends the effective cooldown.
	want := start.Add(time.Second + 60*time.Second).UTC().Format(time.RFC3339Nano)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("older-dispatched 500 did not extend the effective cooldown to %s: %+v", want, state)
	}

	*now = start.Add(2 * time.Second)
	finishCandidateSuccess(serverRecovery, upstream.FailureTemporary)
	want = start.Add(30 * time.Second).UTC().Format(time.RFC3339Nano)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("success newer than the 500 should clear only its cooldown, leaving the batch until %s: %+v", want, state)
	}

	*now = start.Add(31 * time.Second)
	h.Begin(id).Finish(Result{
		Status:  http.StatusServiceUnavailable,
		Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
	})
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("503 after surviving batch expired = %s, want 1m", got)
	}
}

func TestOrdinary400BatchRecoveryPreservesNewerTemporaryPenalty(t *testing.T) {
	start := time.Unix(465000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")
	first, second, third := h.Begin(id), h.Begin(id), h.Begin(id)
	success := h.Begin(id)
	serverError := Result{
		Status:  http.StatusServiceUnavailable,
		Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
	}
	h.Begin(id).Finish(serverError)
	*now = start.Add(time.Second)
	first.Finish(ordinary400Result("a"))
	second.Finish(ordinary400Result("b"))
	third.Finish(ordinary400Result("c"))
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("batch after 503 = %s, want 1m", got)
	}

	*now = start.Add(2 * time.Second)
	finishCandidateSuccess(success, upstream.FailureTemporary)
	if got := retryDuration(t, h.State(id), *now); got != 28*time.Second {
		t.Fatalf("recovery should clear only the batch: remaining = %s, want 28s from the 503", got)
	}
	*now = start.Add(31 * time.Second)
	h.Begin(id).Finish(serverError)
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("503 after surviving 503 expired = %s, want 1m", got)
	}
}

// No session identity performs no batch counting: production admissions always
// carry one, and an empty digest must never merge unrelated sessions.
func TestOrdinary400EmptySessionNeverCools(t *testing.T) {
	start := time.Unix(430000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")
	for i := 0; i < 4; i++ {
		*now = start.Add(time.Duration(i) * time.Second)
		h.Begin(id).Finish(ordinary400Result(""))
	}
	if state := h.State(id); state.State == "cooling" {
		t.Fatalf("empty session identity cooled: %+v", state)
	}
}
