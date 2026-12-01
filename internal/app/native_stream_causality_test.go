package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// Exercise the real dispatcher, relay and decoder with deterministic reads,
// rather than relying on TCP to coalesce the two error frames.
func TestNativeStreamFailureFrameHealth(t *testing.T) {
	for _, source := range []struct {
		id      protocol.ID
		start   string
		known   string
		unknown string
	}{
		{protocol.OpenAIChat, "", `{"error":{"code":429}}`, `{"error":{"code":"mystery"}}`},
		{protocol.OpenAIResponses, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\"}}\n\n", `{"type":"error","code":"rate_limit_exceeded"}`, `{"type":"error","code":"mystery"}`},
		{protocol.AnthropicMessages, "", `{"type":"error","error":{"type":"rate_limit_error"}}`, `{"type":"error","error":{"type":"mystery_error"}}`},
		{protocol.Gemini, "", `{"error":{"status":"RESOURCE_EXHAUSTED"}}`, `{"error":{"status":"MYSTERY"}}`},
	} {
		known := "data: " + source.known + "\n\n"
		unknown := "data: " + source.unknown + "\n\n"
		for _, tc := range []struct {
			name  string
			first string
			later string
			known bool
		}{
			{"unknown then known", unknown, known, false},
			{"invalid id then known", "id: \xff\n" + known, known, false},
			{"malformed then known", "data: {\"error\":\n\n", known, false},
			{"duplicate then known", "data: {\"error\":{},\"error\":{}}\n\n", known, false},
			{"unterminated then known", strings.TrimSuffix(known, "\n"), known, false},
			{"over evidence bound then known", "data: " + strings.TrimSuffix(source.known, "}") + `,"padding":"` + strings.Repeat("x", 70<<10) + `"}` + "\n\n", known, false},
			{"known then unknown", known, unknown, true},
		} {
			for _, mode := range []string{"whole", "bytewise", "boundary split"} {
				t.Run(string(source.id)+"/"+tc.name+"/"+mode, func(t *testing.T) {
					wire := source.start + tc.first + tc.later
					var reader io.Reader = strings.NewReader(wire)
					if mode == "bytewise" {
						reader = &causalOneByteReader{reader}
					} else if mode == "boundary split" {
						cut := len(source.start+tc.first) - 1
						reader = io.MultiReader(strings.NewReader(wire[:cut]), &causalOneByteReader{strings.NewReader(wire[cut:])})
					}
					var result gateway.RelayResult
					calls := 0
					// One frozen candidate keeps this first-frame health matrix on
					// the non-provisional path: no second candidate exists to own
					// a provisional switch, exactly like the pre-provisional
					// behavior this test pins.
					d, st := attemptDispatcherWithPlan(t, 2, nil, []string{"fake"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
						calls++
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader)}, nil
					}), func(s *seams) {
						s.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opts gateway.RelayOptions) (gateway.RelayResult, error) {
							var err error
							result, err = gateway.Relay(ctx, w, resp, opts)
							return result, err
						}
					})
					protocolProvider(t, d, map[string]protocol.ID{"fake": source.id})
					// Force Chat through its native decoder; the separate legacy
					// Chat relay remains covered by its existing regression suite.
					client := protocol.OpenAIChat
					if source.id == protocol.OpenAIChat {
						client = protocol.AnthropicMessages
					}
					w := httptest.NewRecorder()
					body := []byte(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
					if client == protocol.AnthropicMessages {
						body = []byte(`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
					}
					err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(client), Protocol: client, Stream: true}, http.Header{"X-Session-Id": {"native-causal"}}, body)
					if err == nil || calls != 1 || result.UpstreamStatus != 200 || result.TerminalState != gateway.TerminalFailed {
						t.Fatalf("HTTP 200 failure retried or became success: calls=%d result=%+v err=%v", calls, result, err)
					}
					want := upstream.FailureNone
					if tc.known {
						want = upstream.FailureRateLimit
					}
					if result.Failure.Class != want || result.UpstreamFailure() != tc.known || continuationFailed(result) != tc.known || result.Failure.CanFallback || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
						t.Fatalf("failure/continuation facts do not belong to first frame: %+v", result)
					}
					state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
					if tc.known {
						if state.State != "cooling" || state.Errors != 1 || state.RetryAt == nil {
							t.Fatalf("finite first error lost penalty: %+v", state)
						}
					} else if state.State == "cooling" || state.Errors != 0 || state.RetryAt != nil || state.State == "healthy" {
						t.Fatalf("unverified first error gained penalty or auth success: %+v", state)
					}
					waitCompletionIdle(t, d.queue)
					rows, err := st.ReadAttempts(context.Background(), requestIDOne())
					if err != nil || len(rows) != 1 || rows[0].Status != "failed" || rows[0].UpstreamStatus == nil || *rows[0].UpstreamStatus != 200 || rows[0].DispatchStarted == nil || !*rows[0].DispatchStarted {
						t.Fatalf("durable attempt facts changed: %+v err=%v", rows, err)
					}
				})
			}
		}
	}
}

type causalOneByteReader struct{ io.Reader }

func (r *causalOneByteReader) Read(p []byte) (int, error) { return r.Reader.Read(p[:1]) }
