package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/usage"
)

// TestNativeRelayUsageSettlesCapacityAndSessionRatio covers the native relay
// result shape: RawUsage is deliberately nil and the observation lives in
// Usage. A complete observation must replace the sent estimate with the actual
// prompt + output count (extending occupancy past the limit) and record the
// session's prompt/body ratio. Missing and partial observations keep the
// estimate. The pre-existing TestTask8ReviewUsageSumOverflow still pins the
// incomplete and saturating overflow behavior.
func TestNativeRelayUsageSettlesCapacityAndSessionRatio(t *testing.T) {
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic native usage"}],"stream":false}`)
	estimate := int64((len(raw) + 3) / 4)
	answer := func(usage string) string {
		return `{"id":"msg_native","type":"message","role":"assistant","model":"vendor/large","content":[{"type":"text","text":"synthetic"}],"stop_reason":"end_turn","stop_sequence":null,"usage":` + usage + `}`
	}
	for _, tc := range []struct {
		name        string
		usage       string
		wantState   usage.UsageState
		windowLimit int64
		wantFull    bool
		wantRatio   int64
	}{
		// prompt = 2 bytes per request byte and output = 1, so the settled
		// occupancy is 3*len(raw): far above both the estimate and the window.
		{name: "complete extends occupancy and ratio", usage: fmt.Sprintf(`{"input_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":%d}`, 2*len(raw), len(raw)), wantState: usage.UsageComplete, windowLimit: 100, wantFull: true, wantRatio: int64(2 * len(raw))},
		// An unknown observation keeps the sent estimate, which exactly fills
		// the window; a refunded or zeroed settlement would admit one more.
		{name: "missing keeps estimate", usage: `{}`, wantState: usage.UsageMissing, windowLimit: estimate, wantFull: true, wantRatio: estimate},
		{name: "partial keeps estimate", usage: `{"output_tokens":5}`, wantState: usage.UsagePartial, windowLimit: estimate, wantFull: true, wantRatio: estimate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(433000, 0)))
			protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.AnthropicMessages})
			f.limitRate("fake", "tokens", "second", tc.windowLimit)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, answer(tc.usage)), nil })

			var relayed gateway.RelayResult
			realRelay := f.d.relay
			f.d.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
				result, err := realRelay(ctx, w, resp, options)
				if err == nil {
					relayed = result
				}
				return result, err
			}
			w := httptest.NewRecorder()
			facts := &requestFacts{}
			ctx := context.WithValue(context.Background(), requestLogKey{}, facts)
			if err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"s1"}}, raw); err != nil || w.Code != http.StatusOK {
				t.Fatalf("native usage dispatch: status=%d err=%v", w.Code, err)
			}
			waitCompletionIdle(t, f.d.queue)
			if relayed.RawUsage != nil || relayed.Usage == nil || relayed.Usage.State != tc.wantState {
				t.Fatalf("relay result was not the native shape: raw=%s usage=%+v", relayed.RawUsage, relayed.Usage)
			}

			ticket, err := f.tryAcquire("probe", "fake", 1)
			var full *capacity.Full
			if ticket != nil || !errors.As(err, &full) {
				if ticket != nil {
					ticket.Finish(capacity.Finish{})
				}
				t.Fatalf("token window was not kept occupied: ticket=%v err=%v", ticket, err)
			}

			// A later request with the same body shows the ratio the settlement
			// recorded: the complete prompt count, else the default estimate.
			request, err := gateway.ValidateRequest(raw)
			if err != nil {
				t.Fatal(err)
			}
			sel, _, err := f.d.router.Begin(context.Background(), "build", f.sessionHash("s1"), request, f.d.now())
			if err != nil {
				t.Fatal(err)
			}
			defer f.d.router.End(sel, f.d.now(), nil, false)
			if got := sel.EstimatedTokens(); got != tc.wantRatio {
				t.Fatalf("session token ratio: estimate=%d want=%d", got, tc.wantRatio)
			}
		})
	}
}
