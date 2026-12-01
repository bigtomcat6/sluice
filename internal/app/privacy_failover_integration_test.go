package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/failurediag"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/session"
)

func updateFailoverPrivacy(t *testing.T, s *privacy.Service, mutate func(*privacy.Settings)) {
	t.Helper()
	doc := s.Inspect()
	settings := doc.Settings
	settings.Words = []string{"FAILOVER_PRIVATE_PROMPT"}
	if mutate != nil {
		mutate(&settings)
	}
	if _, err := s.Update(context.Background(), privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatal(err)
	}
}

func TestPrivacyFailoverMaskedFallbackAndFrozenPolicy(t *testing.T) {
	for _, mode := range []string{"ordinary", "stream", "ordinary-tools", "stream-tools"} {
		stream, tools := strings.HasPrefix(mode, "stream"), strings.Contains(mode, "tools")
		t.Run(mode, func(t *testing.T) {
			var s *privacy.Service
			var bodies []string
			var handles []*privacy.Restorer
			var events []string
			var relayResult gateway.RelayResult
			d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				if len(bodies) == 1 {
					updateFailoverPrivacy(t, s, func(settings *privacy.Settings) { settings.Enabled = false })
					return hotResponse(429, `{}`), nil
				}
				var body struct {
					Messages []struct {
						Content string `json:"content"`
					} `json:"messages"`
				}
				if json.Unmarshal(raw, &body) != nil || len(body.Messages) != 1 {
					t.Fatal("invalid wire body")
				}
				content, _ := json.Marshal(body.Messages[0].Content)
				if tools {
					arguments, _ := json.Marshal(map[string]string{"value": body.Messages[0].Content})
					encoded, _ := json.Marshal(string(arguments))
					if stream {
						resp := hotResponse(200, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-fallback","type":"function","function":{"name":"lookup","arguments":`+string(encoded)+`}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
						resp.Header.Set("Content-Type", "text/event-stream")
						return resp, nil
					}
					return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-fallback","type":"function","function":{"name":"lookup","arguments":`+string(encoded)+`}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				if stream {
					resp := hotResponse(200, `data: {"choices":[{"index":0,"delta":{"content":`+string(content)+`}}]}`+"\n\ndata: [DONE]\n\n")
					resp.Header.Set("Content-Type", "text/event-stream")
					return resp, nil
				}
				return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":`+string(content)+`},"finish_reason":"stop"}]}`), nil
			}), func(seam *seams) {
				seam.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
					handles = append(handles, options.PrivacyRestorer)
					result, err := gateway.Relay(ctx, w, resp, options)
					relayResult = result
					return result, err
				}
			})
			s, j := privacyFixture(t, d, true, "")
			updateFailoverPrivacy(t, s, nil)
			d.privacyObserve = func(event string) { events = append(events, event) }
			w, err := failoverDispatch(d, context.Background(), stream)
			if err != nil || len(bodies) != 2 {
				t.Fatalf("fallback: calls=%d err=%v", len(bodies), err)
			}
			for _, body := range bodies {
				if strings.Contains(body, "FAILOVER_PRIVATE_PROMPT") {
					t.Fatal("unmasked attempt")
				}
			}
			if !strings.Contains(w.Body.String(), "FAILOVER_PRIVATE_PROMPT") {
				t.Fatal("fallback response not restored")
			}
			if relayResult.BytesForwarded != int64(w.Body.Len()) || relayResult.FirstSemanticAt == nil {
				t.Fatal("restored output accounting")
			}
			if len(handles) != 1 || handles[0] == nil {
				t.Fatal("fallback mapping missing")
			}
			if _, err := handles[0].RestoreText("probe", privacy.PlainText); err == nil {
				t.Fatal("mapping survived request cleanup")
			}
			record, err := j.Get(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || record.Provider != "b" || !record.DispatchAttempted || record.Counts.Restored != 1 || record.UpstreamStatus == nil || *record.UpstreamStatus != 200 {
				t.Fatalf("final-target record: %#v %v", record, err)
			}
			payload, err := j.Payload(context.Background(), record.ID)
			if err != nil || !strings.Contains(string(payload.Body), `b/`) {
				t.Fatalf("final target payload: %v", err)
			}
			waitCompletionIdle(t, d.queue)
			attempts, err := st.ReadAttempts(context.Background(), record.ID)
			if err != nil || len(attempts) != 2 || attempts[0].Status != "failed" || attempts[1].Status != "completed" {
				t.Fatal("durable attempt outcomes", attempts, err)
			}
			if strings.Count(strings.Join(events, ","), "finish") != 1 || strings.Count(strings.Join(events, ","), "close") != 2 {
				t.Fatal("privacy lifetime", events)
			}
		})
	}
}

func TestPrivacyFailoverTargetExceptionAndBlockedSecondPreparation(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			var bodies []string
			d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				if len(bodies) == 1 {
					return hotResponse(429, `{}`), nil
				}
				return hotResponse(200, hotOK), nil
			}))
			// Only the named literal loopback target may skip masking. No real
			// connection is made: all attempts use the synthetic transport above.
			view := d.runtime.Load()
			path := filepath.Join(os.Getenv("HOME"), "router.json")
			configDoc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			exempt := "b"
			if blocked {
				exempt = "fake"
			}
			for i := range configDoc.Providers {
				if configDoc.Providers[i].ID == exempt {
					configDoc.Providers[i].BaseURL = "http://127.0.0.1:12345/v1"
				}
			}
			if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: view.Revision(), Models: configDoc.Models, Providers: configDoc.Providers, Links: configDoc.Links}); err != nil {
				t.Fatal(err)
			}
			var diag *failurediag.Store
			if blocked {
				diag = attachFailureDiagnostics(t, d)
			}
			s, j := privacyFixture(t, d, true, "")
			updateFailoverPrivacy(t, s, func(settings *privacy.Settings) {
				settings.UnmaskedProviders = []string{exempt}
				if blocked {
					settings.Actions["TERM"] = "block"
				}
			})
			w, dispatchErr := failoverDispatch(d, context.Background(), false)
			record, getErr := j.Get(context.Background(), fmt.Sprintf("%032x", 1))
			if getErr != nil || record.Provider != "b" || !record.DispatchAttempted {
				t.Fatalf("logical send/final-target record: %#v %v", record, getErr)
			}
			if blocked {
				if dispatchErr == nil || len(bodies) != 1 || record.ErrorCode != privacy.CodeBlocked || record.Counts.Restored != 0 || record.PayloadAvailable {
					t.Fatalf("unsafe second send/outcome: calls=%d status=%d error=%v record=%#v", len(bodies), w.Code, dispatchErr, record)
				}
			} else if dispatchErr != nil || len(bodies) != 2 || strings.Contains(bodies[0], "FAILOVER_PRIVATE_PROMPT") || !strings.Contains(bodies[1], "FAILOVER_PRIVATE_PROMPT") || record.Counts.Masked != 0 {
				t.Fatal("target-specific exemption", len(bodies), dispatchErr, record.Counts)
			}
			attempts, err := st.ReadAttempts(context.Background(), record.ID)
			if err != nil || len(attempts) != 2 {
				t.Fatal("attempt persistence", attempts, err)
			}
			if blocked {
				// The first send's 429 is response-plane evidence; the second
				// candidate never wrote downstream and owns a pre-send privacy
				// refusal under its own attempt number.
				records := waitFailureDiagnostics(t, diag, record.ID, 2)
				first := records[0]
				if first.AttemptNo != 1 || first.Source != failurediag.SourceDispatch ||
					first.Stage != failurediag.StageResponse || first.Reason != failurediag.ReasonHTTP ||
					first.Dispatch != failurediag.DispatchYes || first.Commit != failurediag.CommitNo ||
					first.UpstreamStatus != http.StatusTooManyRequests || first.DownstreamStatus != 0 || first.Rejected {
					t.Fatalf("first attempt record = %+v", first)
				}
				second := records[1]
				if second.AttemptNo != 2 || second.Source != failurediag.SourceDispatch ||
					second.Stage != failurediag.StagePrivacyPrepare || second.Reason != failurediag.ReasonPrivacyPrepare ||
					second.Dispatch != failurediag.DispatchNo || second.Commit != failurediag.CommitNo ||
					second.UpstreamStatus != 0 || second.DownstreamStatus != 0 || second.Rejected {
					t.Fatalf("blocked preparation record = %+v", second)
				}
			}
		})
	}
}
