package health

import (
	"testing"
	"time"

	"sluice/internal/upstream"
)

func retryDuration(t *testing.T, state Observation, now time.Time) time.Duration {
	t.Helper()
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("expected cooling state, got %+v", state)
	}
	until, err := time.Parse(time.RFC3339Nano, *state.RetryAt)
	if err != nil {
		t.Fatal(err)
	}
	return until.Sub(now)
}

// A Temporary failure that keeps repeating without an intervening business
// success escalates 30s -> 1m -> 2m -> 5m -> 10m and stays capped. A covering
// success resets the ladder to its base tier, and the ladder never crosses the
// endpoint identity (same account's other provider or another local model).
func TestTemporaryLadderEscalatesCapsAndResets(t *testing.T) {
	start := time.Unix(700000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg", "q": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	steps := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, want := range steps {
		if i > 0 {
			*now = now.Add(steps[i-1] + time.Second)
		}
		finishFailure(h.Begin(id), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
		if got := retryDuration(t, h.State(id), *now); got != want {
			t.Fatalf("failure %d cooled %s, want %s", i+1, got, want)
		}
	}

	finishCandidateSuccess(h.Begin(id), upstream.FailureTemporary)
	if state := h.State(id); state.State != "healthy" {
		t.Fatalf("covering success = %+v, want healthy", state)
	}
	*now = now.Add(time.Second)
	finishFailure(h.Begin(id), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if got := retryDuration(t, h.State(id), *now); got != 30*time.Second {
		t.Fatalf("post-success base tier = %s, want 30s", got)
	}

	if state := h.State(h.Identity("cfg", "p", "other", "k")); state.State != "unknown" {
		t.Fatalf("sibling local model inherited the ladder: %+v", state)
	}
	if state := h.State(h.Identity("cfg", "q", "m", "k")); state.State != "unknown" {
		t.Fatalf("other provider inherited the ladder: %+v", state)
	}
}

// Candidate C60 availability classes keep the original two-terminal first gate
// and then escalate 1m -> 2m -> 5m -> 10m. Quota keeps its fixed C60 tier rather
// than borrowing this ladder.
func TestC60LadderEscalatesAfterFirstGate(t *testing.T) {
	start := time.Unix(800000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	// The first 404 alone does not cool; two inside the window start at 1m.
	finishFailure(h.Begin(id), upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if state := h.State(id); state.State != "unknown" {
		t.Fatalf("single 404 cooled: %+v", state)
	}
	*now = now.Add(time.Second)
	finishFailure(h.Begin(id), upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("second 404 cooled %s, want 1m", got)
	}
	prev := time.Minute
	for i, want := range []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		*now = now.Add(prev + time.Second)
		finishFailure(h.Begin(id), upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60, "")
		if got := retryDuration(t, h.State(id), *now); got != want {
			t.Fatalf("C60 failure %d cooled %s, want %s", i+1, got, want)
		}
		prev = want
	}

	quota := h.Identity("cfg", "p", "quota", "k")
	finishFailure(h.Begin(quota), upstream.FailureQuota, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	*now = now.Add(time.Second)
	finishFailure(h.Begin(quota), upstream.FailureQuota, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := retryDuration(t, h.State(quota), *now); got != time.Minute {
		t.Fatalf("quota first cooling = %s, want 1m", got)
	}
	*now = now.Add(time.Minute + time.Second)
	finishFailure(h.Begin(quota), upstream.FailureQuota, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := retryDuration(t, h.State(quota), *now); got != time.Minute {
		t.Fatalf("quota renewed at %s, want fixed 1m", got)
	}
}
