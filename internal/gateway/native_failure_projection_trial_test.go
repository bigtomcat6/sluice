//go:build sluice_f2b_rust_response

package gateway

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// The tagged binary's actual selection: the package factory resolves to the
// linked Rust response codec and the tag installs the projection hook. This
// test goes through Relay without injecting either one, so it proves the trial
// integration rather than only the adapter.
func TestTaggedNativeFailureProjectionUsesLinkedRust(t *testing.T) {
	const sentinel = "TEST_ONLY_TAGGED_NATIVE_FAILURE_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"billing_error","message":"` + sentinel + `"}}`)
	var messages []string
	result, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = nativeFailureProjectionClassifier(t, protocol.AnthropicMessages)
		options.OnUpstreamFailure = func(message string) { messages = append(messages, message) }
	})
	if err == nil {
		t.Fatal("tagged relay accepted an upstream error envelope as a response")
	}
	var relayErr *RelayError
	if !errors.As(err, &relayErr) || relayErr.Code != CodeUpstreamProtocolMismatch {
		t.Fatalf("tagged relay error = %v, want %s", err, CodeUpstreamProtocolMismatch)
	}
	want := upstream.Failure{
		Class: upstream.FailureQuota, Evidence: upstream.EvidenceNativeProtocol,
		Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyC60,
	}
	if result.Failure != want || !result.QuotaEvidence() || !result.declaredUpstreamFailure {
		t.Fatalf("tagged projection result = %+v, want %+v with pre-commit quota evidence", result, want)
	}
	if len(messages) != 1 || messages[0] != sentinel {
		t.Fatalf("tagged transient message = %v", messages)
	}
	if strings.Contains(err.Error(), sentinel) || bytes.Contains(wire, []byte(sentinel)) {
		t.Fatalf("tagged path leaked upstream text: err=%v wire=%s", err, wire)
	}
}
