package health

import (
	"net/http"
	"testing"
	"time"

	"sluice/internal/upstream"
)

// A real 404 gets its C60 base tier only through corroboration; the ordinary
// two-terminal first gate stays in place for the uncorroborated path.
func TestCorroborated404StartsC60BaseTier(t *testing.T) {
	start := time.Unix(910000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	c := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	if state := h.State(id); state.State != "unknown" {
		t.Fatalf("single 404 cooled before corroboration: %+v", state)
	}
	if c == nil || !c.Apply() {
		t.Fatal("404 corroboration did not apply")
	}
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("corroborated 404 = %s, want 1m", got)
	}
}

// Immediate settlement already cooled a 5xx at its dispatch ordinal, so it
// must not emit corroboration evidence at all.
func TestCorroborationDoesNotDoublePenalizeImmediateFailure(t *testing.T) {
	start := time.Unix(920000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	c := h.Begin(id).Finish(Result{
		Status:  http.StatusServiceUnavailable,
		Failure: testFailure(upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30),
	})
	if c != nil {
		t.Fatal("immediate 503 penalty retained corroboration evidence")
	}
	if before := retryDuration(t, h.State(id), *now); before != 30*time.Second {
		t.Fatalf("immediate 503 = %s, want 30s", before)
	}
}

// A newer covering success and a replaced configuration generation both make
// older corroboration evidence stale.
func TestStaleCorroborationDoesNothing(t *testing.T) {
	start := time.Unix(930000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	recovered := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	finishCandidateSuccess(h.Begin(id), upstream.FailureUnknown404)
	if recovered.Apply() {
		t.Fatal("corroboration applied after a newer covering success")
	}
	if state := h.State(id); state.State != "healthy" {
		t.Fatalf("covering success state = %+v, want healthy", state)
	}

	stale := h.Begin(id).Finish(Result{
		Status:  http.StatusNotFound,
		Failure: testFailure(upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60),
	})
	h.ReplaceProviders(map[string]string{"p": "cfg2"})
	if stale.Apply() {
		t.Fatal("corroboration applied after a configuration generation change")
	}
	*now = now.Add(time.Second)
	if state := h.State(id); state.State == "cooling" {
		t.Fatalf("stale corroboration cooled the endpoint: %+v", state)
	}
}
