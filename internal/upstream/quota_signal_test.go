package upstream

import (
	"io"
	"testing"
)

// TestQuota429Signal pins the independent machine-quota evidence used by the
// account gate. Only one exact structured quota/billing exhaustion marker in a
// complete 402/429 unit qualifies; the ordinary Failure classification, health
// penalty and fallback eligibility stay untouched.
func TestQuota429Signal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{name: "nested insufficient quota", status: 429, body: `{"error":{"code":"insufficient_quota"}}`, want: true},
		{name: "nested billing type", status: 429, body: `{"error":{"type":"billing_error"}}`, want: true},
		{name: "top level hard limit", status: 429, body: `{"code":"billing_hard_limit_reached"}`, want: true},
		{name: "insufficient credits", status: 429, body: `{"error":{"code":"insufficient_credits"}}`, want: true},
		{name: "ambiguous quota exceeded", status: 429, body: `{"error":{"code":"quota_exceeded"}}`},
		{name: "insufficient balance", status: 429, body: `{"error":{"type":"insufficient_balance"}}`, want: true},
		{name: "quota wins over throttle", status: 429, body: `{"error":{"code":"rate_limit_exceeded","type":"insufficient_quota"}}`, want: true},
		{name: "402 quota marker", status: 402, body: `{"error":{"code":"insufficient_quota"}}`, want: true},
		{name: "plain throttle", status: 429, body: `{"error":{"code":"rate_limit_exceeded"}}`},
		{name: "generic exhaustion", status: 429, body: `{"error":{"status":"RESOURCE_EXHAUSTED"}}`},
		{name: "message prose", status: 429, body: `{"error":{"message":"quota exceeded, insufficient_quota"}}`},
		{name: "unknown code", status: 429, body: `{"error":{"code":"unknown"}}`},
		{name: "non object", status: 429, body: `insufficient_quota`},
		{name: "server error status", status: 500, body: `{"error":{"code":"insufficient_quota"}}`},
		{name: "request status", status: 400, body: `{"error":{"code":"insufficient_quota"}}`},
		// A request/context veto stays the safety-relevant class and the signal
		// never overrides it.
		{name: "context veto", status: 429, body: `{"error":{"code":"context_length_exceeded","type":"billing_error"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := failureRead(t, tc.status, tc.body, FailureClassifier{})
			if observation.QuotaSignal != tc.want {
				t.Fatalf("QuotaSignal = %v, want %v", observation.QuotaSignal, tc.want)
			}
			// The independent signal never changes the ordinary classification.
			if tc.status == 429 && !(tc.name == "context veto") {
				failureAssert(t, observation.Failure, Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true})
			}
		})
	}

	t.Run("truncated body", func(t *testing.T) {
		observation, err := ReadHTTPFailure(&failureCombinedReader{data: []byte(`{"error":{"code":"insufficient_quota"}}`), err: io.ErrUnexpectedEOF}, 429, FailureClassifier{})
		if err == nil || observation.QuotaSignal {
			t.Fatalf("truncated observation=%+v err=%v", observation, err)
		}
	})

	t.Run("duplicate key", func(t *testing.T) {
		observation := failureRead(t, 429, `{"error":{"code":"insufficient_quota","code":"insufficient_quota"}}`, FailureClassifier{})
		if observation.QuotaSignal {
			t.Fatalf("duplicate-key observation set the signal: %+v", observation)
		}
	})
}
