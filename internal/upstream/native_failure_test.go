package upstream

// T13 admission: native protocol error shapes are a finite vocabulary selected
// by the saved provider's API. They never come from free text, vendor names,
// message contents, headers or a body-declared protocol. Native evidence may
// classify or veto an existing complete HTTP rejection; it never creates a new
// upstream status, fallback authority or health counter.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"sluice/internal/configured"
)

func nativeFailureSpec(api string) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID:         "native-failure",
		TemplateID: "native-failure",
		Name:       "Native Failure",
		API:        api,
		BaseURL:    "https://native.invalid/v1",
	}
}

func nativeFailureClassifier(api string) FailureClassifier {
	return NewFailureClassifier(nativeFailureSpec(api))
}

func nativeFailureAssertNoBodyText(t *testing.T, observation FailureObservation, values ...string) {
	t.Helper()
	rendered := fmt.Sprintf("%+v", observation)
	for _, value := range values {
		if strings.Contains(rendered, value) {
			t.Fatalf("classification retained body text %q: %s", value, rendered)
		}
	}
}

func TestNativeFailureFiniteEvidence(t *testing.T) {
	const secret = "SYNTHETIC_NATIVE_BODY_SECRET_7f21"
	const key = "SYNTHETIC_NATIVE_KEY_5c93"

	for _, tc := range []struct {
		name   string
		api    string
		status int
		body   string
		want   Failure
	}{
		{
			name: "responses known rate limit", api: "openai-responses", status: 429,
			body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"` + secret + `","param":null}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "responses known invalid key stays candidate", api: "openai-responses", status: 401,
			body: `{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"` + key + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses authentication type stays candidate", api: "openai-responses", status: 401,
			body: `{"error":{"type":"authentication_error","message":"` + key + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses known quota stays candidate", api: "openai-responses", status: 402,
			body: `{"error":{"code":"insufficient_quota","message":"` + secret + `"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses context veto", api: "openai-responses", status: 400,
			body: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses content veto", api: "openai-responses", status: 400,
			body: `{"error":{"code":"content_policy_violation","message":"` + secret + `"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses content type veto beats generic code", api: "openai-responses", status: 400,
			body: `{"error":{"code":"server_error","type":"content_policy_violation","message":"` + secret + `"}}`,
			want: Failure{Class: FailureContent, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses context type veto beats generic code", api: "openai-responses", status: 400,
			body: `{"error":{"code":"server_error","type":"context_length_exceeded","message":"` + secret + `"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses invalid type discriminator voids body", api: "openai-responses", status: 400,
			body: `{"error":{"type":[],"code":"invalid_api_key","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "responses invalid code discriminator keeps status fallback", api: "openai-responses", status: 401,
			body: `{"error":{"type":"authentication_error","code":[],"message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses invalid top-level type voids body", api: "openai-responses", status: 400,
			body: `{"type":[],"error":{"code":"content_policy_violation","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "responses request veto", api: "openai-responses", status: 400,
			body: `{"error":{"type":"invalid_request_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses known model", api: "openai-responses", status: 404,
			body: `{"error":{"code":"model_not_found","message":"` + secret + `"}}`,
			want: Failure{Class: FailureModel, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses known account stays candidate", api: "openai-responses", status: 403,
			body: `{"error":{"type":"account_deactivated","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown403, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses account code stays candidate", api: "openai-responses", status: 403,
			body: `{"error":{"code":"account_deactivated","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown403, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses prose is not evidence", api: "openai-responses", status: 402,
			body: `{"error":{"message":"` + secret + ` insufficient_quota credit balance invalid_api_key"}}`,
			want: Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "responses unknown code and type", api: "openai-responses", status: 400,
			body: `{"error":{"code":"` + secret + `","type":"unknown_vendor_field","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "responses bare unknown 422", api: "openai-responses", status: 422,
			body: `{"error":{"message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "messages known authentication stays candidate", api: "anthropic-messages", status: 401,
			body: `{"type":"error","error":{"type":"authentication_error","message":"` + key + `"},"request_id":"req_synthetic"}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "messages known permission", api: "anthropic-messages", status: 403,
			body: `{"type":"error","error":{"type":"permission_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown403, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true},
		},
		{
			name: "messages known rate limit", api: "anthropic-messages", status: 429,
			body: `{"type":"error","error":{"type":"rate_limit_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "messages known billing stays candidate", api: "anthropic-messages", status: 402,
			body: `{"type":"error","error":{"type":"billing_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "messages request veto", api: "anthropic-messages", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "messages request too large veto", api: "anthropic-messages", status: 413,
			body: `{"type":"error","error":{"type":"request_too_large","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol},
		},
		{
			name: "messages known overload", api: "anthropic-messages", status: 529,
			body: `{"type":"error","error":{"type":"overloaded_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "messages known api error", api: "anthropic-messages", status: 500,
			body: `{"type":"error","error":{"type":"api_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "messages unknown type falls back to status", api: "anthropic-messages", status: 401,
			body: `{"type":"error","error":{"type":"unknown_vendor_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "messages needs top-level error type", api: "anthropic-messages", status: 401,
			body: `{"error":{"type":"authentication_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "gemini known unauthenticated stays candidate", api: "gemini", status: 401,
			body: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"` + key + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "gemini known permission", api: "gemini", status: 403,
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown403, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true},
		},
		{
			name: "gemini known resource exhausted", api: "gemini", status: 429,
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "gemini invalid argument veto", api: "gemini", status: 400,
			body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "gemini failed precondition is not capability", api: "gemini", status: 400,
			body: `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "gemini failed precondition unknown 422", api: "gemini", status: 422,
			body: `{"error":{"code":422,"status":"FAILED_PRECONDITION","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "gemini known internal", api: "gemini", status: 500,
			body: `{"error":{"code":500,"status":"INTERNAL","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "gemini known unavailable", api: "gemini", status: 503,
			body: `{"error":{"code":503,"status":"UNAVAILABLE","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "gemini known deadline", api: "gemini", status: 504,
			body: `{"error":{"code":504,"status":"DEADLINE_EXCEEDED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "gemini body status does not replace real status", api: "gemini", status: 400,
			body: `{"error":{"code":200,"status":"UNAVAILABLE","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "gemini request veto beats five hundred status", api: "gemini", status: 500,
			body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"` + secret + `"}}`,
			want: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "gemini unknown status string", api: "gemini", status: 400,
			body: `{"error":{"code":400,"status":"` + secret + `","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "ollama plain error is status only", api: "ollama", status: 401,
			body: `{"error":"` + secret + `"}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "ollama model text is not model evidence", api: "ollama", status: 404,
			body: `{"error":"model ` + secret + ` not found"}`,
			want: Failure{Class: FailureUnknown404, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "ollama ordinary bad request", api: "ollama", status: 400,
			body: `{"error":"` + secret + `"}`,
			want: plainRejection,
		},
		{
			name: "responses classifier does not trust messages body", api: "openai-responses", status: 401,
			body: `{"type":"error","error":{"type":"authentication_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "gemini classifier does not trust messages body", api: "gemini", status: 401,
			body: `{"type":"error","error":{"type":"authentication_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "ollama classifier does not trust gemini body", api: "ollama", status: 401,
			body: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "unknown api gets status only", api: "not-a-protocol", status: 401,
			body: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "chat keeps legacy unknown auth", api: "openai-compatible", status: 401,
			body: `{"error":{"code":"invalid_api_key","message":"` + key + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "chat keeps structured context", api: "openai-compatible", status: 400,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := failureRead(t, tc.status, tc.body, nativeFailureClassifier(tc.api))
			failureAssert(t, observation.Failure, tc.want)
			if tc.api != "openai-compatible" && observation.Failure.Class != FailureContext && observation.ContextOverflow {
				t.Fatalf("native classifier used the Chat legacy context mapping")
			}
			if tc.api == "openai-compatible" && tc.status == 400 && strings.Contains(tc.body, "context_length_exceeded") && !observation.ContextOverflow {
				t.Fatalf("Chat structured context lost its legacy client mapping")
			}
			nativeFailureAssertNoBodyText(t, observation, secret, key)
		})
	}

	for _, tc := range []struct {
		name string
		api  string
		kind ErrorEnvelopeKind
		body string
		want Failure
	}{
		{
			name: "responses HTTP 200 stream error", api: "openai-responses", kind: EnvelopeResponses,
			body: `{"type":"error","sequence_number":0,"code":"server_error","message":"` + secret + `","param":null}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "responses HTTP 200 rate limit", api: "openai-responses", kind: EnvelopeResponses,
			body: `{"type":"error","sequence_number":1,"code":"rate_limit_exceeded","message":"` + secret + `"}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR},
		},
		{
			name: "responses HTTP 200 response failed", api: "openai-responses", kind: EnvelopeResponses,
			body: `{"type":"response.failed","sequence_number":2,"response":{"id":"resp_synthetic","status":"failed","error":{"code":"server_error","message":"` + secret + `"}}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "messages HTTP 200 overload", api: "anthropic-messages", kind: EnvelopeMessages,
			body: `{"type":"error","error":{"type":"overloaded_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "messages HTTP 200 auth has no fallback", api: "anthropic-messages", kind: EnvelopeMessages,
			body: `{"type":"error","error":{"type":"authentication_error","message":"` + key + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60},
		},
		{
			name: "responses HTTP 200 auth has no fallback", api: "openai-responses", kind: EnvelopeResponses,
			body: `{"type":"error","sequence_number":3,"code":"invalid_api_key","message":"` + key + `"}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60},
		},
		{
			name: "responses HTTP 200 created is not a failure", api: "openai-responses", kind: EnvelopeResponses,
			body: `{"type":"response.created","sequence_number":0,"response":{"id":"resp_synthetic","status":"in_progress"}}`,
			want: Failure{},
		},
		{
			name: "gemini HTTP 200 unavailable", api: "gemini", kind: EnvelopeGemini,
			body: `{"error":{"code":503,"status":"UNAVAILABLE","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyT30},
		},
		{
			name: "ollama HTTP 200 text is not evidence", api: "ollama", kind: EnvelopeOllama,
			body: `{"error":"` + secret + `"}`,
			want: Failure{},
		},
		{
			name: "wrong native kind is rejected", api: "gemini", kind: EnvelopeMessages,
			body: `{"type":"error","error":{"type":"overloaded_error","message":"` + secret + `"}}`,
			want: Failure{},
		},
		{
			name: "chat classifier rejects native kind", api: "openai-compatible", kind: EnvelopeResponses,
			body: `{"type":"error","code":"server_error","message":"` + secret + `"}`,
			want: Failure{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nativeFailureClassifier(tc.api).ClassifyErrorEnvelope(tc.kind, 200, []byte(tc.body))
			failureAssert(t, got, tc.want)
			if got.CanFallback {
				t.Fatalf("HTTP 200 envelope granted fallback: %+v", got)
			}
		})
	}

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
	for _, api := range []string{"openai-responses", "anthropic-messages", "gemini", "ollama"} {
		classifier := nativeFailureClassifier(api)
		if got := classifier.SuccessEvidence([]byte(`{"error":{"type":"authentication_error"}}`)); got != (RecoveryEvidence{Candidate: ordinary}) {
			t.Fatalf("%s success evidence = %+v, want ordinary candidate recovery only", api, got)
		}
	}
}

func TestNativeFailureAmbiguousPermissionOnly(t *testing.T) {
	// The exact native permission means are only as specific as a bare status
	// for shared health: the cause can be specific to the calling client.
	// Explicit account/credential 403 meanings and every other status keep
	// their established shared meaning, and an HTTP 200 envelope is never
	// ambiguous because it never started a 403.
	for _, tc := range []struct {
		name      string
		api       string
		status    int
		body      string
		ambiguous bool
	}{
		{name: "messages permission", api: "anthropic-messages", status: 403,
			body: `{"type":"error","error":{"type":"permission_error"}}`, ambiguous: true},
		{name: "gemini permission denied", api: "gemini", status: 403,
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`, ambiguous: true},
		{name: "responses permission", api: "openai-responses", status: 403,
			body: `{"error":{"code":"permission_error"}}`, ambiguous: true},
		{name: "responses account deactivated", api: "openai-responses", status: 403,
			body: `{"error":{"type":"account_deactivated"}}`},
		{name: "responses account code", api: "openai-responses", status: 403,
			body: `{"error":{"code":"account_deactivated"}}`},
		{name: "gemini unauthenticated", api: "gemini", status: 401,
			body: `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`},
		{name: "messages permission on 402", api: "anthropic-messages", status: 402,
			body: `{"type":"error","error":{"type":"permission_error"}}`},
		{name: "chat bare 403", api: "openai-compatible", status: 403,
			body: `{"error":{"message":"opaque"}}`, ambiguous: true},
		{name: "chat accepted 403", api: "openai-compatible", status: 200,
			body: `{"error":{"message":"opaque"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := failureRead(t, tc.status, tc.body, nativeFailureClassifier(tc.api)).Failure
			if got.Ambiguous403 != tc.ambiguous {
				t.Fatalf("Ambiguous403 = %t, want %t: %+v", got.Ambiguous403, tc.ambiguous, got)
			}
			if got.Class == FailureUnknown403 && got.Scope != ScopeCandidate {
				t.Fatalf("ambiguity changed the existing 403 scope: %+v", got)
			}
		})
	}
	// A verified HTTP 200 native error envelope never carries the ambiguity,
	// even when its bytes otherwise name the same permission error.
	for _, kind := range []ErrorEnvelopeKind{EnvelopeMessages, EnvelopeGemini} {
		got := nativeFailureClassifier("anthropic-messages").ClassifyErrorEnvelope(kind, 200, []byte(`{"type":"error","error":{"type":"permission_error"}}`))
		if got.Ambiguous403 {
			t.Fatalf("HTTP 200 envelope %v marked ambiguous: %+v", kind, got)
		}
	}
}

func TestNativeFailureCompleteBodyBarrier(t *testing.T) {
	const limit = maxFailureObservationBytes
	type barrierCase struct {
		name   string
		api    string
		status int
		head   string
		want   Failure
	}
	for _, tc := range []barrierCase{
		{
			name: "responses quota requires complete body", api: "openai-responses", status: 400,
			head: `{"error":{"code":"insufficient_quota"},"pad":"`,
			want: Failure{Class: FailureQuota, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "messages rate limit requires complete body", api: "anthropic-messages", status: 400,
			head: `{"type":"error","error":{"type":"rate_limit_error"},"pad":"`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "gemini resource exhausted requires complete body", api: "gemini", status: 400,
			head: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"},"pad":"`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceNativeProtocol, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "ollama status requires complete body", api: "ollama", status: 401,
			head: `{"error":"pad`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "chat context requires complete body", api: "openai-compatible", status: 400,
			head: `{"error":{"code":"context_length_exceeded"},"pad":"`,
			want: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sized := func(size int) []byte {
				suffix := []byte(`"}`)
				if size < len(tc.head)+len(suffix) {
					t.Fatalf("size %d is smaller than the fixed body head", size)
				}
				body := make([]byte, 0, size)
				body = append(body, tc.head...)
				body = append(body, bytes.Repeat([]byte("x"), size-len(tc.head)-len(suffix))...)
				return append(body, suffix...)
			}

			observation := failureRead(t, tc.status, string(sized(limit)), nativeFailureClassifier(tc.api))
			failureAssert(t, observation.Failure, tc.want)

			observation, err := ReadHTTPFailure(bytes.NewReader(sized(limit+1)), tc.status, nativeFailureClassifier(tc.api))
			if !errors.Is(err, errFailureBodyTooLarge) {
				t.Fatalf("over-limit error = %v, want fixed too-large error", err)
			}
			if !failureObservationIsZero(observation) {
				t.Fatalf("over-limit observation = %+v, want zero", observation)
			}

			prefix := append(append([]byte(nil), tc.head...), bytes.Repeat([]byte("x"), 32)...)
			observation, err = ReadHTTPFailure(&failureCombinedReader{data: prefix, err: io.ErrUnexpectedEOF}, tc.status, nativeFailureClassifier(tc.api))
			if !errors.Is(err, errFailureBodyRead) {
				t.Fatalf("truncated error = %v, want fixed read error", err)
			}
			if !failureObservationIsZero(observation) {
				t.Fatalf("truncated observation = %+v, want zero", observation)
			}

			if got := nativeFailureClassifier(tc.api).ClassifyErrorEnvelope(EnvelopeHTTP, tc.status, sized(limit+1)); got != (Failure{}) {
				t.Fatalf("over-limit envelope = %+v, want zero", got)
			}
		})
	}

	const secret = "SYNTHETIC_NATIVE_BARRIER_SECRET_c4a8"
	body := `{"error":{"type":"authentication_error","message":"` + secret + `"},"request_id":"req_synthetic"}`
	observation := failureRead(t, 401, body, nativeFailureClassifier("anthropic-messages"))
	nativeFailureAssertNoBodyText(t, observation, secret, "req_synthetic")
}

// TestSystemOneHTTPStatusOnlyFailure proves the decision protocol has no
// vendor error vocabulary yet: only the existing finite HTTP status rules
// classify a complete rejection, and ordinary 400/422 never fall back.
func TestSystemOneHTTPStatusOnlyFailure(t *testing.T) {
	const secret = "SECRET_2ewp7f3n2ytb6mgq9x6mwv8hcz}}"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   Failure
	}{
		{
			name: "bad request keeps chat context out", status: 400,
			body: `{"error":{"type":"error","code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "unprocessable keeps other native vocabularies out", status: 422,
			body: `{"error":{"code":"invalid_api_key","status":"RESOURCE_EXHAUSTED","type":"rate_limit_error","message":"` + secret + `"}}`,
			want: plainRejection,
		},
		{
			name: "unauthorized is status only", status: 401,
			body: `{"error":{"code":"invalid_api_key","status":"UNAUTHENTICATED","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "payment required is status only", status: 402,
			body: `{"error":{"code":"insufficient_quota","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "forbidden is status only", status: 403,
			body: `{"error":{"type":"permission_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown403, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true, Ambiguous403: true},
		},
		{
			name: "not found is status only", status: 404,
			body: `{"error":{"code":"model_not_found","message":"` + secret + `"}}`,
			want: Failure{Class: FailureUnknown404, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, CanFallback: true},
		},
		{
			name: "request timeout is temporary", status: 408,
			body: `{"error":{"type":"invalid_request_error","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "rate limit is status only", status: 429,
			body: `{"error":{"type":"error","error":{"type":"invalid_request_error"},"message":"` + secret + `"}}`,
			want: Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR, CanFallback: true},
		},
		{
			name: "server error is temporary", status: 500,
			body: `{"error":{"status":"INVALID_ARGUMENT","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "unavailable is temporary", status: 503,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
		{
			name: "extension temporary is temporary", status: 599,
			body: `{"error":{"message":"` + secret + `"}}`,
			want: Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30, CanFallback: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := failureRead(t, tc.status, tc.body, nativeFailureClassifier("system-one"))
			failureAssert(t, observation.Failure, tc.want)
			if observation.ContextOverflow {
				t.Fatalf("System One used the Chat legacy context mapping")
			}
			nativeFailureAssertNoBodyText(t, observation, secret)
		})
	}
}

func TestCloudflareSystemOneHTTPFailureDiscardsEnvelope(t *testing.T) {
	classifier := NewFailureClassifier(configured.ProviderSpec{API: "system-one", SystemOneUpstreamFormat: "cloudflare-workers-ai"})
	const body = `{"success":false,"errors":[{"message":"private"}],"error":{"message":"private"},"usage":{"input_tokens":7}}`
	got, message, err := ReadHTTPFailureMessage(strings.NewReader(body), 503, classifier)
	if err != nil || message != "" || got.RawUsage != nil || got.Failure.Class != FailureTemporary || !got.Failure.CanFallback {
		t.Fatalf("HTTP failure should retain status-only classification: %+v, message=%q, err=%v", got, message, err)
	}
	projected, projectedMessage, projectedErr := ReadHTTPFailureMessageProjected(
		strings.NewReader(body), 503, classifier,
		func([]byte) (ProjectedFailureEvidence, error) {
			t.Fatal("opaque edge response reached the projector")
			return ProjectedFailureEvidence{}, nil
		},
	)
	if projectedErr != nil {
		t.Fatalf("projected reader error = %v, want nil", projectedErr)
	}
	assertProjectedObservationMatches(t, got, projected, message, projectedMessage)
}
