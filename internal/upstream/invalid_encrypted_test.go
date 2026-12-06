package upstream

import (
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestInvalidEncryptedContentExact400Unit(t *testing.T) {
	classifier := FailureClassifier{protocol: protocol.OpenAIResponses}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"nested code", 400, `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"synthetic"}}`, true},
		{"top code", 400, `{"code":"invalid_encrypted_content"}`, true},
		{"other status", 422, `{"error":{"code":"invalid_encrypted_content"}}`, false},
		{"other code", 400, `{"error":{"type":"invalid_request_error","code":"invalid_request"}}`, false},
		{"plain message", 400, `{"error":{"message":"invalid_encrypted_content"}}`, false},
		{"malformed", 400, `not json`, false},
		{"oversized", 400, `{"error":{"code":"invalid_encrypted_content"}}` + strings.Repeat(" ", maxFailureObservationBytes), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := InvalidEncryptedContent(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("InvalidEncryptedContent(%d) = %t, want %t", tc.status, got, tc.want)
			}
			observation, err := ReadHTTPFailure(strings.NewReader(tc.body), tc.status, classifier)
			if err != nil {
				if tc.want || err != errFailureBodyTooLarge {
					t.Fatalf("ReadHTTPFailure: %v", err)
				}
				return
			}
			if observation.InvalidEncryptedContent != tc.want {
				t.Fatalf("observation flag = %t, want %t", observation.InvalidEncryptedContent, tc.want)
			}
		})
	}
}
