package session

import (
	"testing"

	"sluice/internal/configured"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// TestValidShort429RetryEvidence pins the finite evidence rule: the retry
// exists only for a complete uncommitted real HTTP 429 whose classification is a
// fallback-eligible rate limit. Quota balance, unknown 402/403, another status,
// a committed or unsent outcome and missing classification evidence all stay on
// the ordinary terminal path.
func TestValidShort429RetryEvidence(t *testing.T) {
	status429, status402 := int64(429), int64(402)
	failed, committed := "failed", "yes"
	base := func() Short429RetryEvidence {
		return Short429RetryEvidence{
			Attempt:  1,
			Provider: "fake",
			Model:    "large",
			Outcome: store.AttemptOutcome{
				Number: 1, Status: failed, CommitState: "no", FinishedAtMS: 1,
				UpstreamStatus: &status429, DispatchStarted: t19Bool(true),
			},
			Failure:         upstream.Failure{Class: upstream.FailureRateLimit, Evidence: upstream.EvidenceHTTPStatus, CanFallback: true},
			Complete:        true,
			Uncommitted:     true,
			RateLimitSignal: true,
		}
	}
	tests := []struct {
		name   string
		mutate func(*Short429RetryEvidence)
		want   bool
	}{
		{name: "rate limit 429", want: true},
		{name: "quota balance", mutate: func(e *Short429RetryEvidence) {
			e.Failure.Class = upstream.FailureQuota
		}},
		{name: "unknown 402 classification", mutate: func(e *Short429RetryEvidence) {
			e.Failure.Class = upstream.FailureUnknown402
		}},
		{name: "other upstream status", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.UpstreamStatus = &status402
		}},
		{name: "missing upstream status", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.UpstreamStatus = nil
		}},
		{name: "committed response", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.CommitState = committed
		}},
		{name: "cancelled outcome", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.Status = "cancelled"
		}},
		{name: "negative finish", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.FinishedAtMS = -1
		}},
		{name: "transport never returned", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.DispatchStarted = t19Bool(false)
		}},
		{name: "unobserved dispatch", mutate: func(e *Short429RetryEvidence) {
			e.Outcome.DispatchStarted = nil
		}},
		{name: "no classification evidence", mutate: func(e *Short429RetryEvidence) {
			e.Failure.Evidence = upstream.EvidenceNone
		}},
		{name: "not fallback eligible", mutate: func(e *Short429RetryEvidence) {
			e.Failure.CanFallback = false
		}},
		{name: "unproven response", mutate: func(e *Short429RetryEvidence) {
			e.Complete = false
		}},
		{name: "committed caller evidence", mutate: func(e *Short429RetryEvidence) {
			e.Uncommitted = false
		}},
		{name: "no provider", mutate: func(e *Short429RetryEvidence) {
			e.Provider = ""
		}},
		{name: "no model", mutate: func(e *Short429RetryEvidence) {
			e.Model = ""
		}},
		{name: "no structured rate signal", mutate: func(e *Short429RetryEvidence) {
			e.RateLimitSignal = false
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evidence := base()
			if tc.mutate != nil {
				tc.mutate(&evidence)
			}
			if got := validShort429RetryEvidence(evidence); got != tc.want {
				t.Fatalf("validShort429RetryEvidence = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestShort429RetryRefusedBoundsTheTerminalException keeps a lost frozen
// authority out of the refused set so the dispatcher still stops with
// config_changed instead of keeping the prior upstream failure.
func TestShort429RetryRefusedBoundsTheTerminalException(t *testing.T) {
	for _, code := range []string{short429RetryIneligible, short429RetryExhausted, short429RetryConsumed, short429RetryStale} {
		if !Short429RetryRefused(&Error{Code: code}) {
			t.Fatalf("%s is not a refused retry", code)
		}
	}
	for _, code := range []string{CodeConfigConflict, CodeFinalizePending, "store_unavailable", CodeInternal} {
		if Short429RetryRefused(&Error{Code: code}) {
			t.Fatalf("%s must not keep the prior terminal", code)
		}
	}
	if Short429RetryRefused(nil) {
		t.Fatal("nil error reported as a refused retry")
	}
}

// TestShort429TargetInPlanKeepsExactInstanceTarget pins the target binding: an
// instance plan accepts only the exact frozen (provider, model), while a flat
// plan keeps its single public model and provider set. A same-provider model
// switch therefore never collapses to the provider alone.
func TestShort429TargetInPlanKeepsExactInstanceTarget(t *testing.T) {
	sel := &RequestSelection{Route: configured.Route{ModelID: "large"}}
	instance := &failoverRequest{instance: true, targets: []configured.Upstream{
		{Provider: "fake", Model: "large"},
		{Provider: "fake", Model: "small"},
	}}
	for _, tc := range []struct {
		name     string
		plan     *failoverRequest
		provider string
		model    string
		want     bool
	}{
		{name: "instance exact model", plan: instance, provider: "fake", model: "small", want: true},
		{name: "instance other provider", plan: instance, provider: "b", model: "large", want: false},
		{name: "instance unknown model", plan: instance, provider: "fake", model: "missing", want: false},
		{name: "flat frozen model", plan: &failoverRequest{candidates: []string{"fake"}}, provider: "fake", model: "large", want: true},
		{name: "flat other model", plan: &failoverRequest{candidates: []string{"fake"}}, provider: "fake", model: "small", want: false},
		{name: "flat other provider", plan: &failoverRequest{candidates: []string{"fake"}}, provider: "b", model: "large", want: false},
		{name: "nil plan", plan: nil, provider: "fake", model: "large", want: false},
		{name: "nil selection", plan: &failoverRequest{candidates: []string{"fake"}}, provider: "fake", model: "large", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection := sel
			if tc.name == "nil selection" {
				selection = nil
			}
			if got := short429TargetInPlan(tc.plan, selection, tc.provider, tc.model); got != tc.want {
				t.Fatalf("short429TargetInPlan = %v, want %v", got, tc.want)
			}
		})
	}
}
