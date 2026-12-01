package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// TestRelayQuotaEvidenceOnlyForCompletePreCommitEnvelope pins the memory-only
// fact an account-wide quota gate may consume: a complete upstream quota
// rejection classified before the relay wrote its own sanitized local error.
// The local commit flips CommitState, so this flag is the only surviving proof
// of the causal order. Truncated, post-commit, non-quota and plain HTTP-status
// paths must never set it, and it never grants fallback.
func TestRelayQuotaEvidenceOnlyForCompletePreCommitEnvelope(t *testing.T) {
	responses := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-responses"})
	chat := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-compatible"})
	const quotaEnvelope = `{"type":"error","sequence_number":0,"code":"insufficient_quota","message":"synthetic"}`

	t.Run("responses 200 quota envelope is pre-commit evidence", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, jsonResponse([]byte(quotaEnvelope)), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ExpectedStream:    false,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.CommitState != CommitYes || result.UpstreamStatus != http.StatusOK {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.Failure.Class != upstream.FailureQuota || result.Failure.CanFallback {
			t.Fatalf("classification=%+v", result.Failure)
		}
		if !result.QuotaEvidence() {
			t.Fatal("complete pre-commit quota envelope lost its evidence")
		}
		if recorder.Code != http.StatusBadGateway || strings.Contains(recorder.Body.String(), "insufficient_quota") {
			t.Fatalf("client body=%d %s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("accepted local commit retains evidence when the body write fails", func(t *testing.T) {
		writer := &failingWriter{}
		result, err := Relay(context.Background(), writer, jsonResponse([]byte(quotaEnvelope)), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.ErrorCode != CodeDownstreamWriteFailed || result.CommitState != CommitYes || writer.writes != 1 {
			t.Fatalf("result=%+v err=%v writes=%d", result, err, writer.writes)
		}
		if !result.QuotaEvidence() || result.Failure.Class != upstream.FailureQuota || result.Failure.CanFallback {
			t.Fatalf("downstream write failure lost pre-commit quota evidence: %+v", result)
		}
	})

	t.Run("responses 200 non-quota envelope is not evidence", func(t *testing.T) {
		body := `{"type":"error","sequence_number":0,"code":"rate_limit_exceeded","message":"synthetic"}`
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(body)), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.Failure.Class != upstream.FailureRateLimit || result.QuotaEvidence() {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})

	t.Run("truncated quota body is not evidence", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"error","code":"insufficient_quota"`,
			`{"type":"error","code":"insufficient_quota","code":"insufficient_quota"}`,
		} {
			result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(body)), RelayOptions{
				RequestID:         testRequestID,
				ProviderID:        "a",
				ClientProtocol:    protocol.OpenAIChat,
				UpstreamProtocol:  protocol.OpenAIResponses,
				FailureClassifier: responses,
			})
			if err == nil || result.QuotaEvidence() {
				t.Fatalf("body=%s result=%+v err=%v", body, result, err)
			}
		}
	})

	t.Run("plain http status is not envelope evidence", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusPaymentRequired,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"insufficient_quota","message":"synthetic"}}`)),
		}
		result, err := Relay(context.Background(), httptest.NewRecorder(), resp, RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.QuotaEvidence() {
			t.Fatalf("status path result=%+v err=%v", result, err)
		}
		// The ordinary 402 already carries its own status evidence; the new
		// envelope flag is never a second trigger for it.
		if result.UpstreamStatus != http.StatusPaymentRequired {
			t.Fatalf("real 402 status lost: %+v", result)
		}
	})

	t.Run("plain 429 retains the quota marker without envelope evidence", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"insufficient_quota","message":"synthetic"}}`)),
		}
		result, err := Relay(context.Background(), httptest.NewRecorder(), resp, RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.QuotaEvidence() {
			t.Fatalf("status path result=%+v err=%v", result, err)
		}
		if !result.QuotaSignal() {
			t.Fatalf("quota marker was not retained: %+v", result)
		}
	})

	t.Run("chat 200 envelope has no quota classification", func(t *testing.T) {
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"error":{"code":"insufficient_quota"}}`)), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIChat,
			FailureClassifier: chat,
		})
		if err == nil || result.QuotaEvidence() {
			t.Fatalf("chat envelope result=%+v err=%v", result, err)
		}
	})

	t.Run("stream quota error before any frame is evidence", func(t *testing.T) {
		// The start frame makes this a validated Responses stream; both frames
		// arrive in one feed, so the failing frame is classified before any
		// client frame is written.
		start := nativeStreamEvents(t, protocol.OpenAIResponses, []protocol.Event{
			{Kind: protocol.EventStart, ID: "resp_synthetic", Model: "vendor/responses"},
		}, false)
		body := append(append([]byte(nil), start...), []byte("data: "+quotaEnvelope+"\n\n")...)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ExpectedStream:    true,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.CommitState != CommitYes || result.Failure.Class != upstream.FailureQuota {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if !result.QuotaEvidence() {
			t.Fatal("pre-commit stream quota frame lost its evidence")
		}
	})

	t.Run("stream quota error after delivered data is not evidence", func(t *testing.T) {
		start := nativeStreamEvents(t, protocol.OpenAIResponses, []protocol.Event{
			{Kind: protocol.EventStart, ID: "resp_synthetic", Model: "vendor/responses"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "delivered"},
		}, false)
		body := append(append([]byte(nil), start...), []byte("data: "+quotaEnvelope+"\n\n")...)
		// A one-byte read delivers the valid frames before the failing one, so
		// the client already observed committed bytes when it was classified.
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, body, true), RelayOptions{
			RequestID:         testRequestID,
			ProviderID:        "a",
			ExpectedStream:    true,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIResponses,
			FailureClassifier: responses,
		})
		if err == nil || result.CommitState != CommitYes {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.Failure.Class != upstream.FailureQuota {
			t.Fatalf("classification=%+v", result.Failure)
		}
		if !strings.Contains(recorder.Body.String(), "delivered") {
			t.Fatalf("delivered content was not committed first: %s", recorder.Body.String())
		}
		if result.QuotaEvidence() {
			t.Fatal("a post-commit stream error produced quota evidence")
		}
	})
}
