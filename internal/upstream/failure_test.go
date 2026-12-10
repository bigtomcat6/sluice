package upstream

// Rule admission for this task: the production rule set stays empty. Only the
// existing protocol semantics are admitted: OpenAI-compatible structured
// context_length_exceeded and the exact SSE error.code set 408/429/5xx. The
// 400/413/422 prose mapping remains a legacy client-message flag and never
// becomes classification or health evidence. All vendor rules below are
// test-local fixtures used to prove priority, scope and recovery; they are not
// compiled into a runtime registration path.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/usage"
)

func failureFakeVendorSpec() configured.ProviderSpec {
	return configured.ProviderSpec{
		ID:         "fake-vendor",
		TemplateID: "fake-vendor",
		Name:       "Fake Vendor",
		API:        "openai-compatible",
		BaseURL:    "https://fake.invalid/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "FAKE_VENDOR_KEY"},
	}
}

func failureTestMask(classes ...FailureClass) ClassMask {
	var mask ClassMask
	for _, class := range classes {
		mask |= 1 << class
	}
	return mask
}

func failureTestErrorObject(top map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	raw, exists := top["error"]
	if !exists || isNull(raw) {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil, false
	}
	return object, true
}

func failureTestCodeRule(code string, failure Failure) failureRule {
	return failureRule{
		applies: failureTestVendorApplies,
		failure: func(_ ErrorEnvelopeKind, _ int, top map[string]json.RawMessage) (Failure, bool) {
			object, ok := failureTestErrorObject(top)
			if !ok || rawString(object["code"]) != code {
				return Failure{}, false
			}
			return failure, true
		},
	}
}

func failureTestTypeRule(marker string, failure Failure) failureRule {
	return failureRule{
		applies: failureTestVendorApplies,
		failure: func(_ ErrorEnvelopeKind, _ int, top map[string]json.RawMessage) (Failure, bool) {
			object, ok := failureTestErrorObject(top)
			if !ok || rawString(object["type"]) != marker {
				return Failure{}, false
			}
			return failure, true
		},
	}
}

func failureTestVendorApplies(p configured.ProviderSpec) bool {
	return p.ID == "fake-vendor" &&
		p.TemplateID == "fake-vendor" &&
		p.API == "openai-compatible" &&
		p.BaseURL == "https://fake.invalid/v1"
}

func failureTestSemanticRules() []failureRule {
	return []failureRule{
		failureTestCodeRule("test_request", Failure{Class: FailureRequest, Evidence: EvidenceVendorRule}),
		failureTestCodeRule("test_content", Failure{Class: FailureContent, Evidence: EvidenceVendorRule}),
		failureTestTypeRule("test_quota", Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60}),
		failureTestTypeRule("test_model", Failure{Class: FailureModel, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60}),
		failureTestTypeRule("test_capability", Failure{Class: FailureCapability, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60}),
		failureTestTypeRule("test_rate_limit", Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyR}),
		failureTestTypeRule("test_credential", Failure{Class: FailureCredential, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300}),
		failureTestTypeRule("test_account", Failure{Class: FailureAccount, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300}),
		failureTestTypeRule("test_credential_quota", Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300}),
		failureTestTypeRule("test_credential_rate_limit", Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyR}),
	}
}

func failureRead(t *testing.T, status int, body string, classifier FailureClassifier) FailureObservation {
	t.Helper()
	observation, err := ReadHTTPFailure(strings.NewReader(body), status, classifier)
	if err != nil {
		t.Fatalf("ReadHTTPFailure(%d) error = %v, want nil", status, err)
	}
	return observation
}

func failureAssert(t *testing.T, got, want Failure) {
	t.Helper()
	if got != want {
		t.Fatalf("failure = %+v, want %+v", got, want)
	}
}

// plainRejection is the ordinary unclassified 400/422 status policy: a request
// semantic class with the candidate-scoped C60 tier and fallback eligibility.
var plainRejection = Failure{Class: FailureRequest, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}

func failureObservationIsZero(observation FailureObservation) bool {
	return observation.Failure == (Failure{}) && observation.RawUsage == nil && !observation.ContextOverflow && !observation.RateLimitSignal
}

// TestRateLimit429Signal pins the independent short-resend signal: only one
// exact structured request/token throttling token on a real 429 qualifies. The
// ordinary Failure stays status-only, quota and unknown bodies never qualify,
// and a mixed quota marker wins over a rate token.
func TestRateLimit429Signal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{name: "exceeded code", status: 429, body: `{"error":{"code":"rate_limit_exceeded"}}`, want: true},
		{name: "error type", status: 429, body: `{"error":{"type":"rate_limit_error"}}`, want: true},
		{name: "ambiguous Gemini exhaustion", status: 429, body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, want: false},
		{name: "top level code", status: 429, body: `{"code":"rate_limit_exceeded"}`, want: true},
		{name: "generic empty body", status: 429, body: `{}`, want: false},
		{name: "generic message", status: 429, body: `{"error":{"message":"slow down"}}`, want: false},
		{name: "quota code", status: 429, body: `{"error":{"code":"insufficient_quota"}}`, want: false},
		{name: "billing type", status: 429, body: `{"error":{"type":"billing_error"}}`, want: false},
		{name: "mixed quota wins", status: 429, body: `{"error":{"code":"rate_limit_exceeded","type":"insufficient_quota"}}`, want: false},
		{name: "balance code wins over throttle type", status: 429, body: `{"error":{"type":"rate_limit_error","code":"insufficient_balance"}}`, want: false},
		{name: "nested billing limit vetoes a top level throttle", status: 429, body: `{"code":"rate_limit_exceeded","error":{"code":"billing_hard_limit_reached"}}`, want: false},
		{name: "top level quota vetoes a nested throttle", status: 429, body: `{"code":"quota_exceeded","error":{"type":"rate_limit_error"}}`, want: false},
		{name: "unknown code", status: 429, body: `{"error":{"code":"unknown"}}`, want: false},
		{name: "rate token on 402", status: 402, body: `{"error":{"code":"rate_limit_exceeded"}}`, want: false},
		{name: "rate token on 500", status: 500, body: `{"error":{"type":"rate_limit_error"}}`, want: false},
		{name: "non object body", status: 429, body: `unrelated`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := failureRead(t, tc.status, tc.body, FailureClassifier{})
			if observation.RateLimitSignal != tc.want {
				t.Fatalf("RateLimitSignal = %v, want %v", observation.RateLimitSignal, tc.want)
			}
			// The ordinary classification never changed for these bodies.
			if tc.status == 429 {
				failureAssert(t, observation.Failure, Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true})
			}
		})
	}

	t.Run("read failure", func(t *testing.T) {
		observation, err := ReadHTTPFailure(&failureCombinedReader{data: []byte(`{"error":{"code":"rate_limit_exceeded"}}`), err: io.ErrUnexpectedEOF}, 429, FailureClassifier{})
		if !errors.Is(err, errFailureBodyRead) {
			t.Fatalf("error = %v, want fixed read error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		body := `{"error":{"code":"rate_limit_exceeded"}}` + strings.Repeat(" ", maxFailureObservationBytes)
		observation, err := ReadHTTPFailure(strings.NewReader(body), 429, FailureClassifier{})
		if !errors.Is(err, errFailureBodyTooLarge) {
			t.Fatalf("error = %v, want fixed too-large error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})
}

func TestFailureStatusMatrix(t *testing.T) {
	unknownBody := `{"error":{"message":"unrelated"}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   Failure
	}{
		{"unknown 401", 401, unknownBody, Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"unknown 402", 402, unknownBody, Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"unknown 403", 403, unknownBody, Failure{Class: FailureUnknown403, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true}},
		{"unknown 404", 404, unknownBody, Failure{Class: FailureUnknown404, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"real upstream 408", 408, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"default 429", 429, unknownBody, Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true}},
		{"explicit 500", 500, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 501", 501, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 502", 502, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 503", 503, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 504", 504, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 529", 529, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"explicit 599", 599, unknownBody, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"unknown 400", 400, unknownBody, Failure{Class: FailureRequest, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"unknown 422", 422, unknownBody, Failure{Class: FailureRequest, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"unknown 409", 409, unknownBody, Failure{}},
		{"unknown 499", 499, unknownBody, Failure{}},
		{"unknown 300", 300, unknownBody, Failure{}},
		{"unknown 200", 200, `{"choices":[]}`, Failure{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failureAssert(t, failureRead(t, tc.status, tc.body, FailureClassifier{}).Failure, tc.want)
		})
	}

	for status := 500; status <= 599; status++ {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			want := Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}
			failureAssert(t, failureRead(t, status, unknownBody, FailureClassifier{}).Failure, want)
		})
	}

	for _, kind := range []ErrorEnvelopeKind{EnvelopeChat, EnvelopeSSE} {
		if got := (FailureClassifier{}).ClassifyErrorEnvelope(kind, 200, []byte(`{"error":{"code":"unknown"}}`)); got != (Failure{}) {
			t.Fatalf("HTTP 200 %v unknown protocol failure = %+v, want zero", kind, got)
		}
	}
}

func TestFailureSemanticPriorityAndScope(t *testing.T) {
	classifier := newFailureClassifier(failureFakeVendorSpec(), failureTestSemanticRules())
	for _, tc := range []struct {
		name   string
		kind   ErrorEnvelopeKind
		status int
		body   string
		want   Failure
	}{
		{
			name: "request vetoes quota on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"code":"test_request","type":"test_quota"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "request vetoes temporary on 503", kind: EnvelopeHTTP, status: 503,
			body: `{"error":{"code":"test_request","type":"test_quota"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "content vetoes credential on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"code":"test_content","type":"test_credential"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "content vetoes credential on 503", kind: EnvelopeHTTP, status: 503,
			body: `{"error":{"code":"test_content","type":"test_credential"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "structured context vetoes quota on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"code":"context_length_exceeded","type":"test_quota"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
		{
			name: "structured context vetoes temporary on 503", kind: EnvelopeHTTP, status: 503,
			body: `{"error":{"code":"context_length_exceeded","type":"test_quota"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
		{
			name: "candidate quota on 400", kind: EnvelopeHTTP, status: 400,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "candidate quota on 422", kind: EnvelopeHTTP, status: 422,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "candidate quota on 429", kind: EnvelopeHTTP, status: 429,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "trusted quota on 409 cannot expand fallback statuses", kind: EnvelopeHTTP, status: 409,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60},
		},
		{
			name: "trusted quota on 413 cannot expand fallback statuses", kind: EnvelopeHTTP, status: 413,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60},
		},
		{
			name: "trusted credential rate limit on 499 cannot expand fallback statuses", kind: EnvelopeHTTP, status: 499,
			body: `{"error":{"type":"test_credential_rate_limit"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyR},
		},
		{
			name: "model on 400", kind: EnvelopeHTTP, status: 400,
			body: `{"error":{"type":"test_model"}}`,
			want: Failure{Class: FailureModel, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "model on 422", kind: EnvelopeHTTP, status: 422,
			body: `{"error":{"type":"test_model"}}`,
			want: Failure{Class: FailureModel, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "capability on 400", kind: EnvelopeHTTP, status: 400,
			body: `{"error":{"type":"test_capability"}}`,
			want: Failure{Class: FailureCapability, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "capability on 422", kind: EnvelopeHTTP, status: 422,
			body: `{"error":{"type":"test_capability"}}`,
			want: Failure{Class: FailureCapability, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "temporary rate limit on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"type":"test_rate_limit"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "temporary rate limit on 400", kind: EnvelopeHTTP, status: 400,
			body: `{"error":{"type":"test_rate_limit"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "temporary rate limit on 422", kind: EnvelopeHTTP, status: 422,
			body: `{"error":{"type":"test_rate_limit"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "global credential on 401", kind: EnvelopeHTTP, status: 401,
			body: `{"error":{"type":"test_credential"}}`,
			want: Failure{Class: FailureCredential, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300, CanFallback: true},
		},
		{
			name: "global account on 403", kind: EnvelopeHTTP, status: 403,
			body: `{"error":{"type":"test_account"}}`,
			want: Failure{Class: FailureAccount, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300, CanFallback: true},
		},
		{
			name: "global quota on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"type":"test_credential_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300, CanFallback: true},
		},
		{
			name: "global quota on 429", kind: EnvelopeHTTP, status: 429,
			body: `{"error":{"type":"test_credential_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300, CanFallback: true},
		},
		{
			name: "all model rate limit on 429", kind: EnvelopeHTTP, status: 429,
			body: `{"error":{"type":"test_credential_rate_limit"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "plain request on 402", kind: EnvelopeHTTP, status: 402,
			body: `{"error":{"code":"test_request"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "plain request on 503", kind: EnvelopeHTTP, status: 503,
			body: `{"error":{"code":"test_request"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "content rejection on 403", kind: EnvelopeHTTP, status: 403,
			body: `{"error":{"code":"test_content"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "content rejection on 503", kind: EnvelopeHTTP, status: 503,
			body: `{"error":{"code":"test_content"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceVendorRule, CanFallback: true},
		},
		{
			name: "HTTP 200 SSE error code 503", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"503"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "HTTP 200 SSE numeric error code 503", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":503}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "HTTP 200 SSE error code 408", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"408"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "HTTP 200 SSE error code 429", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"429"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyR},
		},
		{
			name: "HTTP 200 SSE error code 599", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"599"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "HTTP 200 SSE error code 401 is not an existing rule", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"401"}}`,
			want: Failure{},
		},
		{
			name: "HTTP 200 Chat error code 503 is not generalized", kind: EnvelopeChat, status: 200,
			body: `{"error":{"code":"503"}}`,
			want: Failure{},
		},
		{
			name: "HTTP 200 Chat structured context", kind: EnvelopeChat, status: 200,
			body: `{"error":{"code":"context_length_exceeded"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol},
		},
		{
			name: "HTTP 200 SSE structured context", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":"context_length_exceeded"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol},
		},
		{
			name: "HTTP 200 vendor quota has no fallback", kind: EnvelopeChat, status: 200,
			body: `{"error":{"type":"test_quota"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceVendorRule, Scope: ScopeCandidate, Penalty: PenaltyC60},
		},
		{
			name: "HTTP 200 vendor credential has no fallback", kind: EnvelopeChat, status: 200,
			body: `{"error":{"type":"test_credential"}}`,
			want: Failure{Class: FailureCredential, Evidence: EvidenceVendorRule, Scope: ScopeCredential, Penalty: PenaltyA300},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Failure
			if tc.kind == EnvelopeHTTP {
				got = failureRead(t, tc.status, tc.body, classifier).Failure
			} else {
				got = classifier.ClassifyErrorEnvelope(tc.kind, tc.status, []byte(tc.body))
			}
			failureAssert(t, got, tc.want)
		})
	}
}

func TestFailureUntrustedBodyAndVendorIsolation(t *testing.T) {
	classifier := newFailureClassifier(failureFakeVendorSpec(), failureTestSemanticRules())
	quotaBody := `{"error":{"type":"test_quota"}}`
	if got := failureRead(t, 402, quotaBody, classifier).Failure; got.Class != FailureQuota {
		t.Fatalf("fixture rule did not apply: %+v", got)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"html", `<html><body>test_quota insufficient_quota</body></html>`},
		{"malformed", `{"error":{"type":"test_quota"`},
		{"duplicate key", `{"error":{"type":"test_quota","type":"test_quota"}}`},
		{"invalid UTF-8", "{\"error\":{\"type\":\"test_quota\",\"message\":\"\xff\"}}"},
		{"free text", `test_quota insufficient_quota credit balance`},
		{"prompt echo", `{"messages":[{"role":"user","content":"test_quota insufficient_quota"}],"error":null}`},
		{"generic quota words", `{"error":{"code":"insufficient_quota","message":"invoice quota credit balance"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := failureRead(t, 402, tc.body, classifier).Failure
			want := Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}
			failureAssert(t, got, want)
		})
	}

	if got := failureRead(t, 400, `{"choices":[{"message":{"content":"test_quota"}}]}`, classifier).Failure; got != (Failure{Class: FailureRequest, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}) {
		t.Fatalf("normal choices content at 400 = %+v, want the ordinary status policy", got)
	}

	sameNameOtherVendor := failureFakeVendorSpec()
	sameNameOtherVendor.TemplateID = "other-template"
	sameKeyOtherProvider := failureFakeVendorSpec()
	sameKeyOtherProvider.ID = "other-provider"
	sameKeyOtherProvider.TemplateID = "other-template"
	substringURL := failureFakeVendorSpec()
	substringURL.BaseURL = "https://evil.invalid/v1?next=https://fake.invalid/v1"
	wrongAPI := failureFakeVendorSpec()
	wrongAPI.API = "anthropic"
	for _, tc := range []struct {
		name string
		spec configured.ProviderSpec
	}{
		{"same name different vendor", sameNameOtherVendor},
		{"same key different provider", sameKeyOtherProvider},
		{"URL substring masquerade", substringURL},
		{"different API", wrongAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := newFailureClassifier(tc.spec, failureTestSemanticRules())
			got := failureRead(t, 402, quotaBody, other).Failure
			want := Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}
			failureAssert(t, got, want)
			if got.Scope == ScopeCredential {
				t.Fatalf("untrusted vendor isolation expanded scope: %+v", got)
			}
		})
	}
}

func TestReadHTTPFailureRealEOF(t *testing.T) {
	const limit = 64 << 10
	bodyOfSize := func(size int) []byte {
		prefix := []byte(`{"error":{"message":"unrelated"},"usage":{"prompt_tokens":7},"pad":"`)
		suffix := []byte(`"}`)
		if size < len(prefix)+len(suffix) {
			t.Fatalf("size %d is too small", size)
		}
		body := make([]byte, 0, size)
		body = append(body, prefix...)
		body = append(body, bytes.Repeat([]byte("x"), size-len(prefix)-len(suffix))...)
		body = append(body, suffix...)
		return body
	}
	for _, size := range []int{limit - 1, limit} {
		t.Run(fmt.Sprintf("exact %d", size), func(t *testing.T) {
			reader := strings.NewReader(string(bodyOfSize(size)))
			observation, err := ReadHTTPFailure(reader, 402, FailureClassifier{})
			if err != nil {
				t.Fatalf("ReadHTTPFailure(%d) error = %v", size, err)
			}
			if reader.Len() != 0 {
				t.Fatalf("reader has %d bytes unconsumed", reader.Len())
			}
			if string(observation.RawUsage) != `{"prompt_tokens":7}` {
				t.Fatalf("RawUsage = %s", observation.RawUsage)
			}
			failureAssert(t, observation.Failure, Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true})
		})
	}

	t.Run("over limit", func(t *testing.T) {
		observation, err := ReadHTTPFailure(strings.NewReader(string(bodyOfSize(limit+1))), 402, FailureClassifier{})
		if !errors.Is(err, errFailureBodyTooLarge) {
			t.Fatalf("error = %v, want fixed too-large error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})

	t.Run("tail unexpected EOF", func(t *testing.T) {
		reader := &failureTailReader{data: []byte(`{"error":{"message":"unrelated"}}`), err: io.ErrUnexpectedEOF}
		observation, err := ReadHTTPFailure(reader, 402, FailureClassifier{})
		if !errors.Is(err, errFailureBodyRead) {
			t.Fatalf("error = %v, want fixed read error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})

	t.Run("n then error", func(t *testing.T) {
		reader := &failureCombinedReader{data: []byte(`{"error":{"message":"unrelated"}}`), err: io.ErrUnexpectedEOF}
		observation, err := ReadHTTPFailure(reader, 402, FailureClassifier{})
		if !errors.Is(err, errFailureBodyRead) {
			t.Fatalf("error = %v, want fixed read error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})

	t.Run("413 unreadable body keeps the generic status", func(t *testing.T) {
		reader := &failureCombinedReader{data: []byte(`{"error":{"message":"unrelated"}}`), err: io.ErrUnexpectedEOF}
		observation, err := ReadHTTPFailure(reader, 413, FailureClassifier{})
		if !errors.Is(err, errFailureBodyRead) {
			t.Fatalf("error = %v, want fixed read error", err)
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero without a body-size-to-context mapping", observation)
		}
	})

	t.Run("reader cancelled", func(t *testing.T) {
		reader := &failureCombinedReader{data: []byte(`{"error":{"message":"unrelated"}}`), err: context.Canceled}
		observation, err := ReadHTTPFailure(reader, 402, FailureClassifier{})
		if !errors.Is(err, errFailureBodyRead) {
			t.Fatalf("error = %v, want fixed read error", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatal("fixed read error leaked the reader cancellation")
		}
		if !failureObservationIsZero(observation) {
			t.Fatalf("observation = %+v, want zero", observation)
		}
	})

	t.Run("unknown length exact limit", func(t *testing.T) {
		reader := struct{ io.Reader }{Reader: strings.NewReader(string(bodyOfSize(limit)))}
		observation, err := ReadHTTPFailure(reader, 402, FailureClassifier{})
		if err != nil {
			t.Fatalf("ReadHTTPFailure error = %v", err)
		}
		failureAssert(t, observation.Failure, Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true})
	})

	t.Run("invalid usage passes through", func(t *testing.T) {
		body := `{"error":{"message":"unrelated"},"usage":{"prompt_tokens":"bad","completion_tokens":2}}`
		observation := failureRead(t, 402, body, FailureClassifier{})
		if string(observation.RawUsage) != `{"prompt_tokens":"bad","completion_tokens":2}` {
			t.Fatalf("RawUsage = %s", observation.RawUsage)
		}
		if _, state, err := usage.NormalizeChat(observation.RawUsage); err == nil || state != usage.UsageInvalid {
			t.Fatalf("NormalizeChat state/error = %v/%v, want invalid", state, err)
		}
	})
}

type failureTailReader struct {
	data []byte
	err  error
}

func (r *failureTailReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

type failureCombinedReader struct {
	data []byte
	err  error
	done bool
}

func (r *failureCombinedReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(p, r.data), r.err
}

func TestClassifyErrorEnvelopeBoundAndShape(t *testing.T) {
	const limit = 64 << 10
	bodyOfSize := func(size int) []byte {
		prefix := []byte(`{"error":{"code":"503"},"pad":"`)
		suffix := []byte(`"}`)
		if size < len(prefix)+len(suffix) {
			t.Fatalf("size %d is too small", size)
		}
		body := make([]byte, 0, size)
		body = append(body, prefix...)
		body = append(body, bytes.Repeat([]byte("x"), size-len(prefix)-len(suffix))...)
		body = append(body, suffix...)
		return body
	}
	t.Run("exact limit", func(t *testing.T) {
		failureAssert(t, (FailureClassifier{}).ClassifyErrorEnvelope(EnvelopeSSE, 200, bodyOfSize(limit)),
			Failure{Class: FailureTemporary, Evidence: EvidenceChatProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30})
	})
	t.Run("over limit", func(t *testing.T) {
		if got := (FailureClassifier{}).ClassifyErrorEnvelope(EnvelopeSSE, 200, bodyOfSize(limit+1)); got != (Failure{}) {
			t.Fatalf("over-limit envelope = %+v, want zero", got)
		}
	})
	for _, tc := range []struct {
		name string
		kind ErrorEnvelopeKind
		body string
	}{
		{"normal choices", EnvelopeChat, `{"choices":[{"message":{"content":"error 503"}}]}`},
		{"normal stream choices", EnvelopeSSE, `{"choices":[{"delta":{"content":"error 503"}}]}`},
		{"top-level error string", EnvelopeChat, `{"error":"quota"}`},
		{"malformed", EnvelopeSSE, `{"error":`},
		{"duplicate key", EnvelopeSSE, `{"error":{"code":"503","code":"503"}}`},
		{"invalid UTF-8", EnvelopeSSE, "{\"error\":{\"code\":\"503\",\"message\":\"\xff\"}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (FailureClassifier{}).ClassifyErrorEnvelope(tc.kind, 200, []byte(tc.body)); got != (Failure{}) {
				t.Fatalf("envelope = %+v, want zero", got)
			}
		})
	}
}

func TestReadHTTPFailureLegacyContextMapping(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		legacy     bool
		classified Failure
	}{
		{"413 empty body is not context", 413, ``, false, Failure{}},
		{"413 unrelated is not context", 413, `{"error":{"message":"unrelated"}}`, false, Failure{}},
		{"413 explicit body size is not context", 413, `{"error":{"code":"request_too_large","message":"unrelated"}}`, false, Failure{}},
		{"413 structured context", 413, `{"error":{"code":"context_length_exceeded"}}`, true, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol}},
		{"413 documented phrase", 413, `{"error":{"message":"maximum context length"}}`, true, Failure{}},
		{"422 structured code", 422, `{"error":{"code":"context_length_exceeded","message":"unrelated"}}`, true, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true}},
		{"400 structured code", 400, `{"error":{"code":"context_length_exceeded","message":"unrelated"}}`, true, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true}},
		{"400 documented phrase", 400, `{"error":{"message":"MAXIMUM CONTEXT LENGTH"}}`, true, plainRejection},
		{"422 documented phrase", 422, `{"error":{"message":"prompt is too long"}}`, true, plainRejection},
		{"400 unrelated", 400, `{"error":{"message":"unrelated"}}`, false, plainRejection},
		{"400 phrase outside error message", 400, `{"error":{"message":"ok"},"note":"maximum context length"}`, false, plainRejection},
		{"400 prompt echo", 400, `{"messages":[{"role":"user","content":"maximum context length"}]}`, false, plainRejection},
		{"400 null error with prompt echo", 400, `{"error":null,"prompt":"maximum context length"}`, false, plainRejection},
		{"400 null root", 400, `null`, false, plainRejection},
		{"400 string root uses old decode-error branch", 400, `"maximum context length"`, true, plainRejection},
		{"422 array root uses old decode-error branch", 422, `["prompt is too long"]`, true, plainRejection},
		{"400 string error uses its own text", 400, `{"error":"maximum context length","prompt":"unrelated"}`, true, plainRejection},
		{"400 string error does not scan other fields", 400, `{"error":"opaque","prompt":"maximum context length"}`, false, plainRejection},
		{"422 non-string message does not scan other fields", 422, `{"error":{"message":7},"prompt":"prompt is too long"}`, false, plainRejection},
		{"400 non-JSON phrase", 400, `maximum context length`, true, plainRejection},
		{"400 HTML phrase", 400, `<html>maximum context length</html>`, true, plainRejection},
		{"422 malformed JSON phrase", 422, `{"error":{"message":"prompt is too long"`, true, plainRejection},
		{"413 explicit body size with context prose", 413, `{"error":{"code":"request_too_large","message":"Request body too large: too many tokens in uploaded payload"}}`, false, Failure{}},
		{"413 body-size type with context prose", 413, `{"error":{"type":"request_too_large","message":"too many tokens"}}`, false, Failure{}},
		{"413 body-size prose without code", 413, `{"error":{"message":"Request body too large: too many tokens in uploaded payload"}}`, false, Failure{}},
		{"413 structured context wins over body-size prose", 413, `{"error":{"code":"context_length_exceeded","message":"Request body too large: too many tokens"}}`, true, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol}},
		{"401 phrase is not legacy context", 401, `{"error":{"message":"maximum context length"}}`, false, Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"403 phrase is not legacy context", 403, `{"error":{"message":"maximum context length"}}`, false, Failure{Class: FailureUnknown403, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true}},
		{"404 phrase is not legacy context", 404, `{"error":{"message":"maximum context length"}}`, false, Failure{Class: FailureUnknown404, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
		{"429 phrase is not legacy context", 429, `{"error":{"message":"maximum context length"}}`, false, Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true}},
		{"503 phrase is not legacy context", 503, `{"error":{"message":"maximum context length"}}`, false, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
		{"402 structured context is classified but not mapped", 402, `{"error":{"code":"context_length_exceeded"}}`, false, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := failureRead(t, tc.status, tc.body, FailureClassifier{})
			if observation.ContextOverflow != tc.legacy {
				t.Fatalf("ContextOverflow = %t, want %t", observation.ContextOverflow, tc.legacy)
			}
			failureAssert(t, observation.Failure, tc.classified)
		})
	}
}

func TestReadHTTPFailureStrictRejectionDoesNotScanPrompt(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"duplicate error message", `{"error":{"message":"unrelated","message":"unrelated"},"prompt":"maximum context length","usage":{"prompt_tokens":7}}`},
		{"duplicate top-level prompt", `{"error":{"message":"unrelated"},"prompt":"maximum context length","prompt":"unrelated","usage":{"prompt_tokens":7}}`},
		{"invalid UTF-8", "{\"error\":{\"message\":\"unrelated\"},\"prompt\":\"maximum context length \xff\",\"usage\":{\"prompt_tokens\":7}}"},
		{"unpaired UTF-16 escape", `{"error":{"message":"unrelated"},"prompt":"maximum context length \ud800","usage":{"prompt_tokens":7}}`},
	} {
		for _, status := range []int{400, 422, 413} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				got := failureRead(t, status, tc.body, FailureClassifier{})
				if got.ContextOverflow {
					t.Fatalf("ContextOverflow = true, want no mapping from rejected strict evidence")
				}
				want := Failure{}
				if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
					// A rejected strict body establishes no semantic class, so
					// the status alone is the ordinary 400/422 policy.
					want = plainRejection
				}
				failureAssert(t, got.Failure, want)
				if got.RawUsage != nil {
					t.Fatalf("strict rejection retained usage: %s", got.RawUsage)
				}
			})
		}
	}
}

func TestFailureRecoveryEvidenceCoverage(t *testing.T) {
	ordinary := failureTestMask(
		FailureRequest,
		FailureTemporary,
		FailureRateLimit,
		FailureUnknown401,
		FailureUnknown402,
		FailureUnknown403,
		FailureUnknown404,
		FailureModel,
		FailureCapability,
	)
	production := NewFailureClassifier(failureFakeVendorSpec())
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"ordinary success", []byte(`{"choices":[{"message":{"content":"ok"}}]}`)},
		{"empty", nil},
		{"invalid", []byte(`{`)},
		{"quota words", []byte(`{"error":{"code":"insufficient_quota"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := production.SuccessEvidence(tc.data); got != (RecoveryEvidence{Candidate: ordinary}) {
				t.Fatalf("production recovery = %+v, want candidate-only ordinary mask", got)
			}
		})
	}
	if got := production.SuccessEvidence([]byte(`{"choices":[]}`)); got.Candidate&failureTestMask(FailureQuota) != 0 || got.Credential != 0 {
		t.Fatalf("production success cleared quota/credential: %+v", got)
	}
	overLimit := bytes.Repeat([]byte("x"), (64<<10)+1)
	if got := production.SuccessEvidence(overLimit); got != (RecoveryEvidence{Candidate: ordinary}) {
		t.Fatalf("over-limit production recovery = %+v", got)
	}

	authRule := failureRule{
		applies: failureTestVendorApplies,
		recovery: func(top map[string]json.RawMessage) RecoveryEvidence {
			if rawString(top["auth"]) == "recovered" {
				return RecoveryEvidence{Credential: failureTestMask(FailureCredential, FailureAccount)}
			}
			return RecoveryEvidence{}
		},
	}
	quotaRule := failureRule{
		applies: failureTestVendorApplies,
		recovery: func(top map[string]json.RawMessage) RecoveryEvidence {
			if rawString(top["recovered_pool"]) == "standard" && rawString(top["recovered_model"]) == "m1" {
				return RecoveryEvidence{Credential: failureTestMask(FailureQuota)}
			}
			return RecoveryEvidence{}
		},
	}
	rateLimitRule := failureRule{
		applies: failureTestVendorApplies,
		recovery: func(top map[string]json.RawMessage) RecoveryEvidence {
			if rawString(top["recovered_rate_limit_scope"]) == "all-models" {
				return RecoveryEvidence{Credential: failureTestMask(FailureRateLimit)}
			}
			return RecoveryEvidence{}
		},
	}
	rules := failureTestSemanticRules()
	rules = append(rules, authRule, quotaRule, rateLimitRule)
	withRules := newFailureClassifier(failureFakeVendorSpec(), rules)

	for _, tc := range []struct {
		name         string
		data         string
		credential   ClassMask
		candidateAdd ClassMask
	}{
		{"auth recovery explicitly configured", `{"auth":"recovered"}`, failureTestMask(FailureCredential, FailureAccount), 0},
		{"auth recovery absent", `{"auth":"other"}`, 0, 0},
		{"credential rate limit needs explicit scoped recovery", `{"recovered_rate_limit_scope":"all-models"}`, failureTestMask(FailureRateLimit), 0},
		{"candidate success cannot clear credential rate limit", `{"recovered_rate_limit_scope":"one-model"}`, 0, 0},
		{"same scope quota recovery", `{"recovered_pool":"standard","recovered_model":"m1"}`, failureTestMask(FailureQuota), 0},
		{"other pool cannot clear quota", `{"recovered_pool":"core","recovered_model":"m1"}`, 0, 0},
		{"other model cannot clear quota", `{"recovered_pool":"standard","recovered_model":"m2"}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := withRules.SuccessEvidence([]byte(tc.data))
			want := RecoveryEvidence{Candidate: ordinary | tc.candidateAdd, Credential: tc.credential}
			if got != want {
				t.Fatalf("recovery = %+v, want %+v", got, want)
			}
			if got.Candidate&failureTestMask(FailureQuota) != 0 {
				t.Fatalf("candidate success cleared quota: %+v", got)
			}
		})
	}

	overLimitAuth := []byte(`{"auth":"recovered","pad":"` + strings.Repeat("x", 64<<10) + `"}`)
	if got := withRules.SuccessEvidence(overLimitAuth); got != (RecoveryEvidence{Candidate: ordinary}) {
		t.Fatalf("over-limit rule recovery = %+v, want ordinary candidate mask only", got)
	}
}

func TestProductionFailureRulesDoNotInferGlobalScope(t *testing.T) {
	if len(productionFailureRules) != 0 {
		t.Fatalf("production failure rules = %d, want zero", len(productionFailureRules))
	}
	type providerShape struct {
		name string
		spec configured.ProviderSpec
	}
	shapes := []providerShape{
		{"zero", configured.ProviderSpec{}},
		{"openrouter template", configured.ProviderSpec{
			ID: "openrouter-acct", TemplateID: "openrouter", Name: "OpenRouter", API: "openai-compatible",
			BaseURL: "https://openrouter.ai/api/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "OR_KEY"},
		}},
		{"env credential", configured.ProviderSpec{
			ID: "env-acct", Name: "Env", API: "openai-compatible", BaseURL: "https://env.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ENV_KEY"},
		}},
		{"managed local credential", configured.ProviderSpec{
			ID: "managed-acct", Name: "Managed", API: "openai-compatible", BaseURL: "https://managed.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindManagedLocal, Path: "/private/fake/key", ProviderID: "managed-acct"},
		}},
		{"vendor-looking URL", configured.ProviderSpec{
			ID: "vendor-looking", Name: "Vendor Looking", API: "openai-compatible", BaseURL: "https://api.anthropic.com/v1",
			Credential: credentials.Ref{Kind: credentials.KindFile, Path: "/private/fake/anthropic.key"},
		}},
	}
	for _, template := range catalog.Builtins() {
		shapes = append(shapes, providerShape{
			name: "catalog " + template.ID,
			spec: configured.ProviderSpec{
				ID:         template.ID + "-acct",
				TemplateID: template.ID,
				Name:       template.Name,
				API:        "openai-compatible",
				BaseURL:    template.BaseURL,
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "CATALOG_" + strings.ToUpper(template.ID)},
			},
		})
	}
	for _, shape := range shapes {
		shape := shape
		t.Run(shape.name, func(t *testing.T) {
			classifier := NewFailureClassifier(shape.spec)
			for _, tc := range []struct {
				status int
				body   string
				want   Failure
			}{
				{401, `{"error":{"code":"invalid_api_key","message":"invalid key"}}`, Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
				{402, `{"error":{"code":"insufficient_quota","message":"quota exceeded"}}`, Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true}},
				{403, `{"error":{"type":"account_deactivated"}}`, Failure{Class: FailureUnknown403, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true}},
				{429, `{"error":{"code":"insufficient_quota"}}`, Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true}},
				{503, `{"error":{"code":"invalid_api_key"}}`, Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true}},
				{402, `{"error":{"code":"context_length_exceeded"}}`, Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true}},
			} {
				got := failureRead(t, tc.status, tc.body, classifier).Failure
				failureAssert(t, got, tc.want)
				if got.Scope == ScopeCredential {
					t.Fatalf("production shape inferred credential scope: %+v", got)
				}
			}
			for _, kind := range []ErrorEnvelopeKind{EnvelopeChat, EnvelopeSSE} {
				if got := classifier.ClassifyErrorEnvelope(kind, 200, []byte(`{"error":{"code":"invalid_api_key"}}`)); got != (Failure{}) {
					t.Fatalf("HTTP 200 %v invalid_api_key = %+v, want zero", kind, got)
				}
				if got := classifier.ClassifyErrorEnvelope(kind, 200, []byte(`{"error":{"code":"insufficient_quota"}}`)); got != (Failure{}) {
					t.Fatalf("HTTP 200 %v insufficient_quota = %+v, want zero", kind, got)
				}
			}
			if got := classifier.SuccessEvidence([]byte(`{"auth":"recovered","recovered_pool":"standard","recovered_model":"m1"}`)); got != (RecoveryEvidence{Candidate: failureTestMask(
				FailureRequest,
				FailureTemporary,
				FailureRateLimit,
				FailureUnknown401,
				FailureUnknown402,
				FailureUnknown403,
				FailureUnknown404,
				FailureModel,
				FailureCapability,
			)}) {
				t.Fatalf("production recovery = %+v, want ordinary candidate mask", got)
			}
		})
	}
}
