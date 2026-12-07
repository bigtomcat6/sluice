package upstream

import (
	"testing"

	"sluice/internal/configured"
)

// The typed projection supplies only class/evidence. Applying this package's
// policy to those values must reproduce the complete classification the Go
// reader establishes for the same recognized envelope, including scope,
// penalty, ambiguous-403 and fallback eligibility.
func TestApplyProjectedFailureMatchesClassifiedEnvelopes(t *testing.T) {
	const synthetic = `{"error":{"message":"synthetic"}}`
	for _, tc := range []struct {
		name   string
		api    string
		kind   ErrorEnvelopeKind
		status int
		body   string
	}{
		{name: "chat status 401", api: "openai-compatible", kind: EnvelopeHTTP, status: 401, body: synthetic},
		{name: "chat status 402", api: "openai-compatible", kind: EnvelopeHTTP, status: 402, body: synthetic},
		{name: "chat status 403", api: "openai-compatible", kind: EnvelopeHTTP, status: 403, body: synthetic},
		{name: "chat status 404", api: "openai-compatible", kind: EnvelopeHTTP, status: 404, body: synthetic},
		{name: "chat status 408", api: "openai-compatible", kind: EnvelopeHTTP, status: 408, body: synthetic},
		{name: "chat status 429", api: "openai-compatible", kind: EnvelopeHTTP, status: 429, body: synthetic},
		{name: "chat status 500", api: "openai-compatible", kind: EnvelopeHTTP, status: 500, body: synthetic},
		{name: "chat status 599", api: "openai-compatible", kind: EnvelopeHTTP, status: 599, body: synthetic},
		{name: "chat status 400", api: "openai-compatible", kind: EnvelopeHTTP, status: 400, body: synthetic},
		{
			name: "chat envelope context", api: "openai-compatible", kind: EnvelopeChat, status: 200,
			body: `{"error":{"code":"context_length_exceeded"}}`,
		},
		{
			name: "chat sse rate", api: "openai-compatible", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":429}}`,
		},
		{
			name: "chat sse temporary", api: "openai-compatible", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":503}}`,
		},
		{
			name: "chat sse unproven", api: "openai-compatible", kind: EnvelopeSSE, status: 200,
			body: `{"error":{"code":400}}`,
		},
		{
			name: "responses temporary", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"error":{"type":"overloaded_error"}}`,
		},
		{
			name: "responses quota", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"error":{"type":"insufficient_quota"}}`,
		},
		{
			name: "responses authentication code", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"error":{"code":"invalid_api_key"}}`,
		},
		{
			name: "responses typed stream error", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"type":"error","code":"rate_limit_exceeded"}`,
		},
		{
			name: "responses failed nested context", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"}}}`,
		},
		{
			name: "responses permission at success status", api: "openai-responses", kind: EnvelopeResponses, status: 200,
			body: `{"error":{"type":"permission_error"}}`,
		},
		{
			name: "responses permission at http 403", api: "openai-responses", kind: EnvelopeHTTP, status: 403,
			body: `{"error":{"type":"permission_error"}}`,
		},
		{
			name: "messages temporary", api: "anthropic-messages", kind: EnvelopeMessages, status: 200,
			body: `{"type":"error","error":{"type":"overloaded_error"}}`,
		},
		{
			name: "messages permission", api: "anthropic-messages", kind: EnvelopeMessages, status: 200,
			body: `{"type":"error","error":{"type":"permission_error"}}`,
		},
		{
			name: "messages quota", api: "anthropic-messages", kind: EnvelopeMessages, status: 200,
			body: `{"type":"error","error":{"type":"billing_error"}}`,
		},
		{
			name: "messages request", api: "anthropic-messages", kind: EnvelopeMessages, status: 200,
			body: `{"type":"error","error":{"type":"invalid_request_error"}}`,
		},
		{
			name: "messages request too large", api: "anthropic-messages", kind: EnvelopeMessages, status: 200,
			body: `{"type":"error","error":{"type":"request_too_large"}}`,
		},
		{
			name: "messages permission at http 403", api: "anthropic-messages", kind: EnvelopeHTTP, status: 403,
			body: `{"type":"error","error":{"type":"permission_error"}}`,
		},
		{
			name: "gemini temporary", api: "gemini", kind: EnvelopeGemini, status: 200,
			body: `{"error":{"status":"UNAVAILABLE"}}`,
		},
		{
			name: "gemini rate", api: "gemini", kind: EnvelopeGemini, status: 200,
			body: `{"error":{"status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "gemini permission", api: "gemini", kind: EnvelopeGemini, status: 200,
			body: `{"error":{"status":"PERMISSION_DENIED"}}`,
		},
		{
			name: "gemini unproven", api: "gemini", kind: EnvelopeGemini, status: 200,
			body: `{"error":{"status":"FAILED_PRECONDITION"}}`,
		},
		{
			name: "gemini temporary at http 400", api: "gemini", kind: EnvelopeHTTP, status: 400,
			body: `{"error":{"status":"UNAVAILABLE"}}`,
		},
		{
			name: "ollama no native class", api: "ollama", kind: EnvelopeOllama, status: 200,
			body: `{"error":"synthetic"}`,
		},
		{
			name: "ollama status at http 401", api: "ollama", kind: EnvelopeHTTP, status: 401,
			body: `{"error":"synthetic"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := NewFailureClassifier(configured.ProviderSpec{API: tc.api})
			want := classifier.ClassifyErrorEnvelope(tc.kind, tc.status, []byte(tc.body))
			got := ApplyProjectedFailure(want.Class, want.Evidence, want.Ambiguous403, tc.kind, tc.status)
			if got != want {
				t.Fatalf("projected policy = %+v, want the classified envelope %+v", got, want)
			}
			if tc.status == 200 && tc.kind != EnvelopeHTTP && want.CanFallback {
				t.Fatalf("success-body classification granted fallback: %+v", want)
			}
		})
	}
}

// A projection must carry both a class and the evidence that established it.
// Anything less establishes nothing here, so an incomplete bridge result can
// never be rendered as a vendor rule or a fabricated class.
func TestApplyProjectedFailureRefusesUnprovenEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    FailureClass
		evidence FailureEvidence
	}{
		{name: "no class", class: FailureNone, evidence: EvidenceNativeProtocol},
		{name: "no evidence", class: FailureQuota, evidence: EvidenceNone},
		{name: "class outside vocabulary", class: FailureQuota + 1, evidence: EvidenceNativeProtocol},
		{name: "evidence outside vocabulary", class: FailureQuota, evidence: EvidenceNativeProtocol + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ApplyProjectedFailure(tc.class, tc.evidence, true, EnvelopeHTTP, 403); got != (Failure{}) {
				t.Fatalf("unproven projection = %+v, want no failure", got)
			}
		})
	}
}
