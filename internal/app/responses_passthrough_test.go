package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func dispatchResponses(d *Dispatcher, body string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, http.Header{"X-Session-Id": {"synthetic-responses"}}, json.RawMessage(body))
	return w, err
}

func TestResponsesPassthroughCapacityUsageAndPrivacy(t *testing.T) {
	f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Now()))
	protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
	f.limitConcurrencyAndRate("fake", 1, "requests", "minute", 1)
	_, journal := privacyFixture(t, f.d, true, "")
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		var body struct {
			Input []struct{ Content []struct{ Text string } }
			Store bool
		}
		if err != nil || json.Unmarshal(raw, &body) != nil || len(body.Input) != 1 || len(body.Input[0].Content) != 1 || strings.Contains(string(raw), "synthetic-prompt") || !strings.Contains(string(raw), `"verbosity":"low"`) || !body.Store {
			t.Fatalf("native input was not masked or preserved: %s", raw)
		}
		ticket, err := f.tryAcquire("probe", "fake", 1)
		var full *capacity.Full
		if ticket != nil || !errors.As(err, &full) || full.RetryAt != nil {
			t.Fatalf("in-flight request did not occupy concurrency: ticket=%v err=%+v", ticket, err)
		}
		text, _ := json.Marshal(body.Input[0].Content[0].Text)
		return hotResponse(http.StatusOK, `{"id":"resp_synthetic","object":"response","status":"completed","model":"wire","output":[{"type":"reasoning","id":"rs_synthetic","summary":[],"encrypted_content":"SYNTHETIC_SEALED"},{"type":"message","id":"msg_synthetic","role":"assistant","status":"completed","content":[{"type":"output_text","text":`+string(text)+`}]}],"usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":3},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":18}}`), nil
	})
	w, err := dispatchResponses(f.d, `{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"synthetic-prompt"}]}],"include":["reasoning.encrypted_content"],"text":{"verbosity":"low"},"store":true}`)
	if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "synthetic-prompt") || !strings.Contains(w.Body.String(), "SYNTHETIC_SEALED") {
		t.Fatalf("privacy relay: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, f.d.queue)
	ticket, err := f.tryAcquire("probe", "fake", 1)
	var full *capacity.Full
	if ticket != nil || !errors.As(err, &full) || full.RetryAt == nil {
		t.Fatalf("completed request did not occupy rate limit: ticket=%v err=%+v", ticket, err)
	}
	detail, err := f.st.ReadHistoryDetail(context.Background(), requestIDOne())
	row := detail.Request
	if err != nil || row.Status != "completed" || len(detail.Attempts) != 1 || row.PromptTokens == nil || *row.PromptTokens != 11 || row.CachedTokens == nil || *row.CachedTokens != 3 || row.OutputTokens == nil || *row.OutputTokens != 7 || row.ReasoningTokens == nil || *row.ReasoningTokens != 2 {
		t.Fatalf("usage/history: %+v err=%v", detail, err)
	}
	record, err := journal.Get(context.Background(), requestIDOne())
	if err != nil || record.Counts.Restored != 1 {
		t.Fatalf("privacy accounting: %+v err=%v", record, err)
	}
}

func TestResponsesPassthroughFailoverKeepsCooldownAndQuotaGate(t *testing.T) {
	for _, quotaFrozen := range []bool{false, true} {
		name := "429"
		if quotaFrozen {
			name = "quota"
		}
		t.Run(name, func(t *testing.T) {
			var primary, backup int
			d, st := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if r.URL.Host != "b.invalid" {
					primary++
					if r.URL.Path != "/v1/responses" || !strings.Contains(string(raw), `"input":"synthetic turn"`) ||
						!strings.Contains(string(raw), `"include":["reasoning.encrypted_content"]`) || !strings.Contains(string(raw), `"store":true`) {
						t.Fatalf("primary was not native: %s %s", r.URL, raw)
					}
					resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`)
					resp.Header.Set("Retry-After", "30")
					return resp, nil
				}
				backup++
				// The converted Chat wire is a JSON object; member order is not
				// a contract, so compare the decoded shape rather than bytes.
				var converted struct {
					Messages []struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					} `json:"messages"`
					Store bool `json:"store"`
				}
				if r.URL.Path != "/v1/chat/completions" || json.Unmarshal(raw, &converted) != nil ||
					len(converted.Messages) != 1 || converted.Messages[0].Role != "user" ||
					converted.Messages[0].Content != "synthetic turn" || !converted.Store ||
					strings.Contains(string(raw), `"input"`) || strings.Contains(string(raw), `"include"`) {
					t.Fatalf("backup did not convert from Responses: %s %s", r.URL.Path, raw)
				}
				return hotResponse(http.StatusOK, hotOK), nil
			}))
			protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
			if quotaFrozen {
				armQuotaFreezeBeforeFinalGate(t, d, 1)
			}
			w, err := dispatchResponses(d, `{"model":"build","input":"synthetic turn","include":["reasoning.encrypted_content"],"store":true}`)
			wantPrimary := 1
			if quotaFrozen {
				wantPrimary = 0
			}
			if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"object":"response"`) || backup != 1 || primary != wantPrimary {
				t.Fatalf("fallback: primary=%d backup=%d status=%d err=%v body=%s", primary, backup, w.Code, err, w.Body.String())
			}
			waitCompletionIdle(t, d.queue)
			detail, err := st.ReadHistoryDetail(context.Background(), requestIDOne())
			if err != nil || len(detail.Attempts) != 2 || detail.Attempts[1].Provider != "b" || detail.Attempts[1].Status != "completed" {
				t.Fatalf("fallback history: %+v err=%v", detail, err)
			}
			row := detail.Attempts[0]
			if quotaFrozen {
				if row.DispatchStarted == nil || *row.DispatchStarted || row.ErrorCode == nil || *row.ErrorCode != "quota_account_frozen" {
					t.Fatalf("quota froze after dispatch or lost metadata: %+v", row)
				}
			} else {
				id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), providerKey("fake"))
				if state := d.health.State(id); state.State != "cooling" || row.UpstreamStatus == nil || *row.UpstreamStatus != 429 {
					t.Fatalf("429 cooldown=%+v history=%+v", state, row)
				}
			}
		})
	}
}

func TestResponsesPassthroughSkipsIncompatibleFallbackAfter429(t *testing.T) {
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "b.invalid" {
			t.Fatal("incompatible Chat fallback was sent")
		}
		if r.URL.Host == "c.invalid" {
			return hotResponse(http.StatusOK, `{"id":"resp_fallback","object":"response","status":"completed","model":"wire","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fallback"}]}]}`), nil
		}
		resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`)
		resp.Header.Set("Retry-After", "30")
		return resp, nil
	}))
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses, "c": protocol.OpenAIResponses})
	w, err := dispatchResponses(d, `{"model":"build","input":[{"role":"assistant","content":[{"type":"output_text","text":"prior","logprobs":[]}]},{"role":"user","content":"synthetic turn"}]}`)
	if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"resp_fallback"`) {
		t.Fatalf("compatible fallback lost: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	detail, err := st.ReadHistoryDetail(context.Background(), requestIDOne())
	if err != nil || len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "fake" || detail.Attempts[1].Provider != "c" {
		t.Fatalf("unexpected attempt history: %+v err=%v", detail.Attempts, err)
	}
}
