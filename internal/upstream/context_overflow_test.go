package upstream

import "testing"

// Context overflow is a client mapping, not a new classification: only
// structured context evidence or the existing Chat phrase vocabulary qualifies.
// A bare/explicit body-size 413, an unreadable body and statuses outside the
// legacy 400/413/422 set never become context.
func TestContextOverflowClientMappingEvidence(t *testing.T) {
	const secret = "SYNTHETIC_CONTEXT_PRIVATE"
	for _, tc := range []struct {
		name       string
		api        string
		status     int
		body       string
		want       bool
		classified Failure
	}{
		{
			name: "chat 413 empty is not context", api: "openai-compatible", status: 413,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 unrelated is not context", api: "openai-compatible", status: 413,
			body: `{"error":{"message":"unrelated ` + secret + `"}}`, want: false, classified: Failure{},
		},
		{
			name: "chat 413 explicit body size is not context", api: "openai-compatible", status: 413,
			body: `{"error":{"code":"request_too_large","message":"` + secret + `"}}`,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 explicit body size with context prose is not context", api: "openai-compatible", status: 413,
			body: `{"error":{"code":"request_too_large","message":"Request body too large: too many tokens in uploaded payload"}}`,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 body-size type with context prose is not context", api: "openai-compatible", status: 413,
			body: `{"error":{"type":"request_too_large","message":"maximum context length"}}`,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 body-size prose with context prose is not context", api: "openai-compatible", status: 413,
			body: `{"error":{"message":"Request body too large: too many tokens in uploaded payload"}}`,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 non-string message does not scan other fields", api: "openai-compatible", status: 413,
			body: `{"error":{"message":7},"prompt":"maximum context length"}`,
			want: false, classified: Failure{},
		},
		{
			name: "chat 413 string error uses its own text", api: "openai-compatible", status: 413,
			body: `{"error":"maximum context length","prompt":"unrelated"}`, want: true, classified: Failure{},
		},
		{
			name: "chat 413 structured context maps", api: "openai-compatible", status: 413,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: true, classified: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol},
		},
		{
			name: "chat 413 clear context phrase maps", api: "openai-compatible", status: 413,
			body: `{"error":{"message":"maximum context length ` + secret + `"}}`,
			want: true, classified: Failure{},
		},
		{
			name: "chat 422 structured context maps", api: "openai-compatible", status: 422,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: true, classified: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
		{
			name: "chat 402 structured context is not remapped", api: "openai-compatible", status: 402,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: false, classified: Failure{Class: FailureContext, Evidence: EvidenceChatProtocol, CanFallback: true},
		},
		{
			name: "responses 400 structured context maps", api: "openai-responses", status: 400,
			body: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: true, classified: Failure{Class: FailureContext, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses 413 structured context maps", api: "openai-responses", status: 413,
			body: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: true, classified: Failure{Class: FailureContext, Evidence: EvidenceNativeProtocol},
		},
		{
			name: "responses 422 structured context maps", api: "openai-responses", status: 422,
			body: `{"error":{"code":"context_length_exceeded","message":"` + secret + `"}}`,
			want: true, classified: Failure{Class: FailureContext, Evidence: EvidenceNativeProtocol, CanFallback: true},
		},
		{
			name: "responses 413 unrelated is not context", api: "openai-responses", status: 413,
			body: `{"error":{"message":"unrelated ` + secret + `"}}`, want: false, classified: Failure{},
		},
		{
			name: "responses 413 request too large is not context", api: "openai-responses", status: 413,
			body: `{"error":{"type":"invalid_request_error","code":"request_too_large","message":"` + secret + `"}}`,
			want: false, classified: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol},
		},
		{
			name: "messages 413 request too large is not context", api: "anthropic-messages", status: 413,
			body: `{"type":"error","error":{"type":"request_too_large","message":"` + secret + `"}}`,
			want: false, classified: Failure{Class: FailureRequest, Evidence: EvidenceNativeProtocol},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := FailureClassifier{}
			if tc.api != "" {
				classifier = nativeFailureClassifier(tc.api)
			}
			observation := failureRead(t, tc.status, tc.body, classifier)
			failureAssert(t, observation.Failure, tc.classified)
			if observation.ContextOverflow != tc.want {
				t.Fatalf("ContextOverflow = %t, want %t", observation.ContextOverflow, tc.want)
			}
		})
	}
}
