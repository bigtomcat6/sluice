package upstream

import (
	"strings"
	"testing"
)

// The extraction is the only place that reads upstream text for the detail-only
// recent-failure observation. It must recognize exactly the frozen protocols'
// error message shapes and reject everything else.
func TestExtractUpstreamErrorMessageProtocolShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
		ok   bool
	}{
		{name: "chat error object", body: `{"error":{"message":"chat boom","type":"invalid_request_error"}}`, want: "chat boom", ok: true},
		{name: "ollama string error", body: `{"error":"ollama boom"}`, want: "ollama boom", ok: true},
		{name: "responses failed envelope", body: `{"type":"response.failed","response":{"error":{"message":"responses boom"}}}`, want: "responses boom", ok: true},
		{name: "responses typed error", body: `{"type":"error","message":"responses event boom"}`, want: "responses event boom", ok: true},
		{name: "anthropic error", body: `{"type":"error","error":{"type":"overloaded_error","message":"anthropic boom"}}`, want: "anthropic boom", ok: true},
		{name: "gemini error", body: `{"error":{"code":429,"message":"gemini boom","status":"RESOURCE_EXHAUSTED"}}`, want: "gemini boom", ok: true},
		{name: "no protocol error field", body: `{"message":"not a protocol error object"}`, ok: false},
		{name: "error object without message", body: `{"error":{"code":400}}`, ok: false},
		{name: "empty message", body: `{"error":{"message":""}}`, ok: false},
		{name: "non-string message", body: `{"error":{"message":12}}`, ok: false},
		{name: "null error", body: `{"error":null}`, ok: false},
		{name: "responses nested error without type", body: `{"response":{"error":{"message":"boom"}}}`, want: "boom", ok: true},
		{name: "plain string root", body: `"boom"`, ok: false},
		{name: "array root", body: `[{"error":{"message":"boom"}}]`, ok: false},
		{name: "malformed json", body: `{"error":{"message":"boom"}`, ok: false},
		{name: "duplicate keys", body: `{"error":{"message":"a"},"error":{"message":"b"}}`, ok: false},
		{name: "invalid unicode escape", body: `{"error":{"message":"boom\ud800"}}`, ok: false},
		{name: "empty body", body: ``, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			message, ok := ExtractUpstreamErrorMessage([]byte(tc.body))
			if ok != tc.ok || message != tc.want {
				t.Fatalf("ExtractUpstreamErrorMessage(%q) = %q/%v, want %q/%v", tc.body, message, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestExtractUpstreamErrorMessageBound(t *testing.T) {
	atLimit := `{"error":{"message":"` + strings.Repeat("a", maxFailureObservationBytes-len(`{"error":{"message":""}}`)) + `"}}`
	if len(atLimit) != maxFailureObservationBytes {
		t.Fatalf("test body = %d bytes, want %d", len(atLimit), maxFailureObservationBytes)
	}
	if message, ok := ExtractUpstreamErrorMessage([]byte(atLimit)); !ok || len(message) != len(atLimit)-len(`{"error":{"message":""}}`) {
		t.Fatalf("at-limit body rejected: %v", ok)
	}
	if _, ok := ExtractUpstreamErrorMessage([]byte(atLimit + " ")); ok {
		t.Fatal("over-limit body accepted")
	}
}

// ReadHTTPFailure keeps its content-free contract: the detail-only message is
// available only through the separate entry point.
func TestReadHTTPFailureMessageSeparatesObservationFromText(t *testing.T) {
	body := `{"error":{"message":"upstream boom"},"usage":{"prompt_tokens":3}}`
	observation, message, err := ReadHTTPFailureMessage(strings.NewReader(body), 429, FailureClassifier{})
	if err != nil || message != "upstream boom" {
		t.Fatalf("message = %q err = %v", message, err)
	}
	if observation.Failure.Class != FailureRateLimit || string(observation.RawUsage) != `{"prompt_tokens":3}` {
		t.Fatalf("observation = %+v", observation)
	}
	legacy, err := ReadHTTPFailure(strings.NewReader(body), 429, FailureClassifier{})
	if err != nil || legacy.Failure != observation.Failure || string(legacy.RawUsage) != string(observation.RawUsage) {
		t.Fatalf("legacy observation = %+v err = %v", legacy, err)
	}
}

func TestReadHTTPFailureMessageOverBoundBodyHasNoMessage(t *testing.T) {
	body := `{"error":{"message":"` + strings.Repeat("a", maxFailureObservationBytes) + `"}}`
	observation, message, err := ReadHTTPFailureMessage(strings.NewReader(body), 400, FailureClassifier{})
	if err != errFailureBodyTooLarge || message != "" {
		t.Fatalf("message = %q err = %v", message, err)
	}
	if observation.Failure.Class != FailureNone || observation.RawUsage != nil || observation.ContextOverflow {
		t.Fatalf("oversized body observation = %+v", observation)
	}
}
