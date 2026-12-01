package app

// Final whole-branch review F5: a verified native HTTP 200 error envelope keeps
// its finite health penalty and remains a failed dispatch; malformed, truncated
// or over-bound bodies never earn that penalty.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

const finalMessagesRateLimitBody = `{"type":"error","error":{"type":"rate_limit_error","message":"synthetic"}}`

func finalStreamResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func finalHealthState(t *testing.T, d *Dispatcher, provider, model, key string) (string, *string) {
	t.Helper()
	state := d.health.State(fakeHealthIdentity(t, d, provider, model, key))
	return state.State, state.RetryAt
}

func TestFinalNative200VerifiedErrorKeepsPenalty(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(http.StatusOK, finalMessagesRateLimitBody), nil
		}))
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages})
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("verified HTTP 200 error status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
		if state != "cooling" {
			t.Fatalf("verified native rate-limit evidence lost at the health boundary: %s", state)
		}
		waitCompletionIdle(t, d.queue)
	})

	t.Run("stream", func(t *testing.T) {
		const body = "event: error\ndata: " + finalMessagesRateLimitBody + "\n\n"
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return finalStreamResponse(body), nil
		}))
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages})
		w, err := failoverDispatch(d, context.Background(), true)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("verified stream error status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
		if state != "cooling" {
			t.Fatalf("verified native stream rate-limit evidence lost at the health boundary: %s", state)
		}
		waitCompletionIdle(t, d.queue)
	})
}

func TestFinalNative200UnverifiedBodyHasNoPenalty(t *testing.T) {
	bodies := map[string]string{
		"unknown-error": `{"type":"error","error":{"type":"mystery_error"}}`,
		"malformed":     `{"type":"error","error":`,
		"oversize":      `{"type":"error","error":{"type":"rate_limit_error","message":"` + strings.Repeat("x", 70<<10) + `"}}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return hotResponse(http.StatusOK, body), nil
			}))
			protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages})
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != http.StatusBadGateway {
				t.Fatalf("unverified HTTP 200 body status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
			if state == "cooling" || retryAt != nil {
				t.Fatalf("unverified HTTP 200 body earned a penalty: state=%s retryAt=%v", state, retryAt)
			}
			waitCompletionIdle(t, d.queue)
		})
	}
}
