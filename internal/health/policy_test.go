package health

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func testFailure(class upstream.FailureClass, scope upstream.FailureScope, penalty upstream.Penalty) upstream.Failure {
	return upstream.Failure{Class: class, Evidence: upstream.EvidenceHTTPStatus, Scope: scope, Penalty: penalty, CanFallback: true}
}

func finishFailure(ticket *Ticket, class upstream.FailureClass, scope upstream.FailureScope, penalty upstream.Penalty, retryAfter string) {
	ticket.Finish(Result{Failure: testFailure(class, scope, penalty), RetryAfter: retryAfter})
}

func candidateMask(classes ...upstream.FailureClass) upstream.ClassMask {
	var mask upstream.ClassMask
	for _, class := range classes {
		mask |= 1 << uint(class)
	}
	return mask
}

func finishCandidateSuccess(ticket *Ticket, classes ...upstream.FailureClass) {
	ticket.Finish(Result{BusinessSuccess: true, Recovery: upstream.RecoveryEvidence{Candidate: candidateMask(classes...)}})
}

func trackerAt(start time.Time) (*Tracker, *time.Time) {
	now := start
	return NewTracker(Options{Now: func() time.Time { return now }}), &now
}

func TestHealthFailurePolicyTimeBoundaries(t *testing.T) {
	first := func(t *testing.T, h *Tracker, now *time.Time, id Identity, at time.Time) {
		t.Helper()
		*now = at
		finishFailure(h.Begin(id), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	}
	second := func(t *testing.T, h *Tracker, now *time.Time, id Identity, at time.Time) {
		t.Helper()
		*now = at
		finishFailure(h.Begin(id), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	}

	start := time.Unix(5000, 0)
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	id := h.Identity("cfg", "p", "m", "k")
	first(t, h, now, id, start)
	second(t, h, now, id, start.Add(59999*time.Millisecond))
	want := start.Add(59999*time.Millisecond + 60*time.Second).UTC().Format(time.RFC3339Nano)
	if state := h.State(id); state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != want {
		t.Fatalf("two 402 within 60s = %+v, want cooling until %s", state, want)
	}

	boundaryStart := time.Unix(6000, 0)
	h, now = trackerAt(boundaryStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	boundary := h.Identity("cfg", "p", "boundary", "k")
	first(t, h, now, boundary, boundaryStart)
	second(t, h, now, boundary, boundaryStart.Add(60*time.Second))
	if h.State(boundary).State != "cooling" {
		t.Fatal("exactly 60s apart did not count")
	}

	lateStart := time.Unix(7000, 0)
	h, now = trackerAt(lateStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	tooLate := h.Identity("cfg", "p", "late", "k")
	first(t, h, now, tooLate, lateStart)
	second(t, h, now, tooLate, lateStart.Add(60*time.Second+time.Nanosecond))
	if state := h.State(tooLate); state.State != "unknown" || state.RetryAt != nil {
		t.Fatalf("60s+1ns kept an expired failure: %+v", state)
	}

	mixedStart := time.Unix(8000, 0)
	h, now = trackerAt(mixedStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	mixed := h.Identity("cfg", "p", "mixed", "k")
	*now = mixedStart
	finishFailure(h.Begin(mixed), upstream.FailureUnknown401, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	*now = mixedStart
	finishFailure(h.Begin(mixed), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(mixed).State != "unknown" {
		t.Fatal("different classes combined to cross C60")
	}

	sameStart := time.Unix(9000, 0)
	h, now = trackerAt(sameStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	first(t, h, now, h.Identity("cfg", "p", "same-instant", "k"), sameStart)
	second(t, h, now, h.Identity("cfg", "p", "same-instant", "k"), sameStart)
	if h.State(h.Identity("cfg", "p", "same-instant", "k")).State != "cooling" {
		t.Fatal("two distinct tickets at one instant did not count")
	}

	repeatedStart := time.Unix(10000, 0)
	h, now = trackerAt(repeatedStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	repeated := h.Identity("cfg", "p", "repeated", "k")
	*now = repeatedStart
	ticket := h.Begin(repeated)
	finishFailure(ticket, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	finishFailure(ticket, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(repeated).State != "unknown" {
		t.Fatal("repeated Finish counted twice")
	}

	// Accepted Finish instants, not Begin instants, define the window.
	acceptedStart := time.Unix(11000, 0)
	h, now = trackerAt(acceptedStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	accepted := h.Identity("cfg", "p", "accepted", "k")
	*now = acceptedStart
	beginA := h.Begin(accepted)
	beginB := h.Begin(accepted)
	*now = acceptedStart.Add(100 * time.Second)
	finishFailure(beginA, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	*now = acceptedStart.Add(170 * time.Second)
	finishFailure(beginB, upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(accepted).State != "unknown" {
		t.Fatal("accepted terminal window was replaced by request start time")
	}
}

func TestHealthPenaltyRenewalAndNeutral(t *testing.T) {
	t30Start := time.Unix(6000, 0)
	h, now := trackerAt(t30Start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	t30 := h.Identity("cfg", "p", "t30", "k")
	finishFailure(h.Begin(t30), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	if got := *h.State(t30).RetryAt; got != t30Start.Add(30*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("T30 until = %s", got)
	}
	*now = t30Start.Add(30 * time.Second)
	if state := h.State(t30); state.State != "unknown" || state.RetryAt != nil {
		t.Fatalf("T30 at equality = %+v, want unknown", state)
	}

	rateStart := time.Unix(7000, 0)
	h, now = trackerAt(rateStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	rate := h.Identity("cfg", "p", "rate", "k")
	finishFailure(h.Begin(rate), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "10")
	if got := *h.State(rate).RetryAt; got != rateStart.Add(10*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("R until = %s", got)
	}
	// A later short R cannot shorten the existing deadline.
	*now = rateStart.Add(time.Second)
	finishFailure(h.Begin(rate), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "2")
	if got := *h.State(rate).RetryAt; got != rateStart.Add(10*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("short R replaced longer until: %s", got)
	}
	// A longer R extends it.
	*now = rateStart.Add(2 * time.Second)
	finishFailure(h.Begin(rate), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "30")
	if got := *h.State(rate).RetryAt; got != rateStart.Add(32*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("long R did not extend until: %s", got)
	}

	c60Start := time.Unix(8000, 0)
	h, now = trackerAt(c60Start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	c60 := h.Identity("cfg", "p", "c60", "k")
	finishFailure(h.Begin(c60), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(c60).State != "unknown" {
		t.Fatal("first C60 failure cooled")
	}
	*now = c60Start.Add(time.Second)
	finishFailure(h.Begin(c60), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := *h.State(c60).RetryAt; got != c60Start.Add(time.Second+60*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("C60 until = %s", got)
	}
	// A marked class escalates one ladder rung on a later failure without a
	// second threshold.
	*now = c60Start.Add(2 * time.Minute)
	finishFailure(h.Begin(c60), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if got := *h.State(c60).RetryAt; got != now.UTC().Add(2*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("marked C60 did not escalate: %s", got)
	}
	// Another class cannot borrow that marker.
	*now = c60Start.Add(4 * time.Minute)
	finishFailure(h.Begin(c60), upstream.FailureModel, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(c60).RetryAt != nil {
		t.Fatal("different class borrowed the C60 marker")
	}

	credentialStart := time.Unix(9000, 0)
	h, now = trackerAt(credentialStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	credential := h.Identity("cfg", "p", "credential", "k")
	finishFailure(h.Begin(credential), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	finishFailure(h.Begin(credential), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	if got := *h.State(credential).RetryAt; got != credentialStart.Add(300*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("A300 until = %s", got)
	}

	neutralStart := time.Unix(10000, 0)
	h, now = trackerAt(neutralStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	neutral := h.Identity("cfg", "p", "neutral", "k")
	finishFailure(h.Begin(neutral), upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, "60")
	before := h.State(neutral)
	original := *before.RetryAt
	for _, result := range []Result{
		{Cancelled: true},
		{Local: true},
		{Failure: upstream.Failure{}},
		{Failure: testFailure(upstream.FailureRequest, upstream.ScopeNone, upstream.PenaltyNone)},
		{Failure: testFailure(upstream.FailureContext, upstream.ScopeNone, upstream.PenaltyNone)},
		{Failure: testFailure(upstream.FailureContent, upstream.ScopeNone, upstream.PenaltyNone)},
	} {
		h.Begin(neutral).Finish(result)
		if got := h.State(neutral); got.State != "cooling" || got.RetryAt == nil || *got.RetryAt != original {
			t.Fatalf("neutral result changed penalty: %+v", got)
		}
	}

	errorsStart := time.Unix(11000, 0)
	h, now = trackerAt(errorsStart)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	errorsOnly := h.Identity("cfg", "p", "errors-only", "k")
	for i := 0; i < 5; i++ {
		h.Begin(errorsOnly).Finish(Result{Status: 200, ErrorCode: "stream_failed"})
	}
	finishFailure(h.Begin(errorsOnly), upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, "")
	if h.State(errorsOnly).State != "unknown" {
		t.Fatal("error totals were used as the C60 count")
	}
}

func TestHealthRetryAfterClampAndInvalidDate(t *testing.T) {
	now := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	target := now.Add(10 * time.Second)
	for _, tc := range []struct {
		name   string
		raw    string
		status int
		base   time.Time
		want   time.Duration
	}{
		{"missing", "", 429, now, 30 * time.Second},
		{"trimmed_empty", "   ", 429, now, 30 * time.Second},
		{"trimmed_129", strings.Repeat("1", 129), 429, now, 30 * time.Second},
		{"invalid", "bad", 429, now, 30 * time.Second},
		{"negative", "-1", 429, now, 30 * time.Second},
		{"overflow", "999999999999999999999999", 429, now, 30 * time.Second},
		{"leading_zero", "0001", 429, now, time.Second},
		{"whitespace", " 001 ", 429, now, time.Second},
		{"zero", "0", 429, now, time.Second},
		{"past_date", now.Add(-time.Hour).Format(http.TimeFormat), 429, now, time.Second},
		{"one", "1", 429, now, time.Second},
		{"three_hundred", "300", 429, now, 300 * time.Second},
		{"over_max", "301", 429, now, 300 * time.Second},
		{"future_subsecond", target.Format(http.TimeFormat), 429, target.Add(-999 * time.Millisecond), time.Second},
		{"future_1_001", target.Format(http.TimeFormat), 429, target.Add(-1001 * time.Millisecond), 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Cooldown(tc.status, tc.raw, tc.base); got != tc.want {
				t.Fatalf("Cooldown(%d,%q) = %s, want %s", tc.status, tc.raw, got, tc.want)
			}
		})
	}
	if got := penaltyDuration(upstream.PenaltyT30, "300", now); got != 30*time.Second {
		t.Fatalf("T30 consumed Retry-After: %s", got)
	}
	if got := penaltyDuration(upstream.PenaltyC60, "300", now); got != 60*time.Second {
		t.Fatalf("C60 consumed Retry-After: %s", got)
	}
	if got := penaltyDuration(upstream.PenaltyA300, "300", now); got != 300*time.Second {
		t.Fatalf("A300 consumed Retry-After: %s", got)
	}
}
