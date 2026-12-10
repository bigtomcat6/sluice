package health

import (
	"net/http"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func plainRejectionResult(status int) Result {
	return Result{
		Status:  status,
		Failure: testFailure(upstream.FailureRequest, upstream.ScopeCandidate, upstream.PenaltyC60),
	}
}

// A complete ordinary 400/422 is a candidate-scoped C60 rejection like an
// unknown 404: one terminal is neutral evidence for a later corroborating
// success, two terminals inside the recent window apply the base tier, and a
// repeat advances the shared C60 ladder.
func TestPlainRejectionCoolsAtC60Ladder(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			start := time.Unix(400000, 0)
			h, now := trackerAt(start)
			h.ReplaceProviders(map[string]string{"p": "cfg"})
			id := h.Identity("cfg", "p", "m", "k")

			if h.Begin(id).Finish(plainRejectionResult(status)) == nil {
				t.Fatal("single plain rejection emitted no corroboration evidence")
			}
			if state := h.State(id); state.State != "unknown" || state.RetryAt != nil {
				t.Fatalf("single plain rejection cooled before corroboration: %+v", state)
			}

			h.Begin(id).Finish(plainRejectionResult(status))
			if got := retryDuration(t, h.State(id), *now); got != time.Minute {
				t.Fatalf("two plain rejections = %s, want 1m", got)
			}

			h.Begin(id).Finish(plainRejectionResult(status))
			if got := retryDuration(t, h.State(id), *now); got != 2*time.Minute {
				t.Fatalf("third plain rejection = %s, want 2m", got)
			}
		})
	}
}

// A verified business success covers the ordinary request class like the other
// candidate availability classes, so it clears the plain 400/422 cooldown.
func TestPlainRejectionRecoversOnVerifiedSuccess(t *testing.T) {
	start := time.Unix(410000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")

	h.Begin(id).Finish(plainRejectionResult(http.StatusUnprocessableEntity))
	h.Begin(id).Finish(plainRejectionResult(http.StatusUnprocessableEntity))
	if got := retryDuration(t, h.State(id), *now); got != time.Minute {
		t.Fatalf("plain 422 = %s, want 1m", got)
	}
	finishCandidateSuccess(h.Begin(id), upstream.FailureRequest)
	if state := h.State(id); state.State != "healthy" || state.RetryAt != nil {
		t.Fatalf("covering success did not recover the plain rejection: %+v", state)
	}
}
