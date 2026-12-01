package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// learnedUpstream is a strict synthetic upstream. It rejects exactly the
// allowlisted wire fields it is told to reject, in the real FastAPI
// extra_forbidden shape, and records each request body it actually received.
type learnedUpstream struct {
	mu       sync.Mutex
	reject   []string
	requests []map[string]json.RawMessage
	status   int
	body     string
	// gate, when set, holds each response until the test releases it. It runs
	// after the body is recorded, so a test can prove two requests were really
	// in flight together.
	gate func()
}

func (u *learnedUpstream) setReject(fields ...string) {
	u.mu.Lock()
	u.reject = fields
	u.mu.Unlock()
}

func (u *learnedUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

func (u *learnedUpstream) setGate(gate func()) {
	u.mu.Lock()
	u.gate = gate
	u.mu.Unlock()
}

func (u *learnedUpstream) sent(i int) map[string]json.RawMessage {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.requests[i]
}

func (u *learnedUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return nil, fmt.Errorf("synthetic upstream received invalid JSON")
	}
	u.mu.Lock()
	u.requests = append(u.requests, top)
	reject := append([]string(nil), u.reject...)
	status, body, gate := u.status, u.body, u.gate
	u.mu.Unlock()
	if gate != nil {
		gate()
	}
	if status != 0 {
		return hotResponse(status, body), nil
	}
	for _, field := range reject {
		if _, exists := top[field]; exists {
			return learnedRejection(field, -1), nil
		}
	}
	// History reasoning fields live on the assistant message itself, exactly
	// where the Chat wire form keeps them, and the rejection names that index.
	if field, index := learnedHistoryField(top, reject); field != "" {
		return learnedRejection(field, index), nil
	}
	return hotResponse(http.StatusOK, hotOK), nil
}

// learnedRejection emits the real FastAPI extra_forbidden shape. A history
// field is located at its exact assistant message index, which is the only
// location that may teach that field.
func learnedRejection(field string, index int) *http.Response {
	if index >= 0 {
		return hotResponse(http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",`+fmt.Sprint(index)+`,"`+field+`"],"msg":"Extra inputs are not permitted","input":false}]}`)
	}
	return hotResponse(http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","`+field+`"],"msg":"Extra inputs are not permitted","input":false}]}`)
}

func learnedHistoryField(top map[string]json.RawMessage, reject []string) (string, int) {
	var messages []map[string]json.RawMessage
	if json.Unmarshal(top["messages"], &messages) != nil {
		return "", -1
	}
	for index, message := range messages {
		var role string
		if json.Unmarshal(message["role"], &role) != nil || role != "assistant" {
			continue
		}
		for _, field := range reject {
			if _, exists := message[field]; exists {
				return field, index
			}
		}
	}
	return "", -1
}

func learnedDispatcher(t *testing.T, attempts int, rt http.RoundTripper, targets ...thinkingTarget) (*Dispatcher, *store.Store) {
	t.Helper()
	if len(targets) == 0 {
		targets = []thinkingTarget{{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"}}
	}
	return thinkingLegacyDispatcher(t, attempts, targets, rt)
}

func learnedDispatch(t *testing.T, d *Dispatcher, session, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{session}}, json.RawMessage(body))
	if err != nil && w.Code < 400 {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	return w
}

func learnedHistory(t *testing.T, st *store.Store, id int) store.HistoryDetail {
	t.Helper()
	row, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", id))
	if err != nil {
		t.Fatalf("read history %d: %v", id, err)
	}
	return row
}

// A complete uncommitted 422 naming an allowlisted unknown field is terminal for
// the request that observed it: exactly one counted send, no cooldown, no
// retry to the same or another target, and no removal.
func TestLearnedUnknownFieldFirstResponseIsTerminal(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			upstreamFake := &learnedUpstream{}
			upstreamFake.setReject("store")
			d, st := learnedDispatcher(t, attempts, upstreamFake,
				thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
				thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
			)
			w := learnedDispatch(t, d, "learn-terminal", `{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if upstreamFake.count() != 1 {
				t.Fatalf("sends=%d, want the single observed send", upstreamFake.count())
			}
			row := learnedHistory(t, st, 1)
			if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "a" {
				t.Fatalf("metadata = %+v attempts=%+v", row.Request, row.Attempts)
			}
			if got := thinkingCooling(d, "a"); got != nil {
				t.Fatalf("ordinary unknown-field rejection cooled the target until %v", got)
			}
		})
	}
}

// Finding 1: a native 400 that is normally fallback-eligible (api_error /
// unsupported_parameter) becomes a terminal unknown-field refusal once the exact
// sent field is accepted, even when another target and send budget exist. The
// client keeps the original status, exactly one send is counted, and no health
// or capacity side effect follows.
func TestAcceptedUnknownFieldOverridesFallbackEligibleNativeRejection(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			upstreamFake := &learnedUpstream{status: status,
				body: `{"error":{"type":"api_error","code":"unsupported_parameter","param":"store"}}`}
			d, st := learnedDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/responses" {
					t.Errorf("sent to %s, want a native Responses target", r.URL.Path)
				}
				return upstreamFake.RoundTrip(r)
			}),
				thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a", protocol: protocol.OpenAIResponses},
				thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b", protocol: protocol.OpenAIResponses},
			)
			provider, _ := d.runtime.Load().Graph().Provider("a")
			classified := upstream.NewFailureClassifier(provider).ClassifyErrorEnvelope(upstream.EnvelopeHTTP, status, []byte(upstreamFake.body))
			if !classified.CanFallback {
				t.Fatalf("fixture rejection is not normally fallback-eligible: %+v", classified)
			}
			dispatch := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				_ = d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, sessionHeader("learn-native"),
					json.RawMessage(`{"model":"build","store":false,"input":"synthetic"}`))
				waitCompletionIdle(t, d.queue)
				return w
			}
			w := dispatch()
			if w.Code != status {
				t.Fatalf("status=%d, want the original upstream status %d; body=%s", w.Code, status, w.Body.String())
			}
			if upstreamFake.count() != 1 {
				t.Fatalf("sends=%d, want exactly the single observed send", upstreamFake.count())
			}
			row := learnedHistory(t, st, 1)
			if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "a" {
				t.Fatalf("metadata = %+v attempts=%+v", row.Request, row.Attempts)
			}
			if row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != int64(status) {
				t.Fatalf("attempt lost the real upstream status: %+v", row.Attempts[0])
			}
			if got := thinkingCooling(d, "a"); got != nil {
				t.Fatalf("accepted unknown field cooled the target until %v", got)
			}
			observed := d.health.ByProvider(providerHealthConfig(provider), "a")
			if len(observed) != 1 || observed[0].Requests != 1 || observed[0].Errors != 0 || observed[0].Status != nil || observed[0].ObservedAt != nil {
				t.Fatalf("accepted rejection should count the send, not report a health result: %+v", observed)
			}
			// The evidence is still learned for later requests: a is skipped, so
			// only the second target is sent and rejected once.
			if w := dispatch(); w.Code != status || upstreamFake.count() != 2 {
				t.Fatalf("later request status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
			}
		})
	}
}

// An unaccepted observation keeps the ordinary fallback classification and
// behavior: a fallback-eligible native rejection with another candidate and
// budget still moves on.
func TestUnacceptedUnknownFieldKeepsOrdinaryFallback(t *testing.T) {
	upstreamFake := &learnedUpstream{status: http.StatusServiceUnavailable,
		body: `{"error":{"type":"api_error","code":"unsupported_parameter","param":"service_tier"}}`}
	d, _ := learnedDispatcher(t, 2, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	)
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`
	if w := learnedDispatch(t, d, "learn-unaccepted", body); w.Code == http.StatusOK {
		t.Fatalf("unexpected success: %s", w.Body.String())
	}
	if upstreamFake.count() != 2 {
		t.Fatalf("sends=%d, want the ordinary fallback to the next candidate", upstreamFake.count())
	}
}

// The next request to the same exact target is a typed pre-send skip. Each
// target learns separately, and once every target has learned the route is a
// zero-send 400 naming only the field.
func TestLearnedUnknownFieldSkipsTargetOnLaterRequests(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	d, st := learnedDispatcher(t, 2, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	)
	body := `{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`
	if w := learnedDispatch(t, d, "learn-skip", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	// Second request: target a is skipped without a send, b is attempted once
	// because it has not observed this field yet.
	w := learnedDispatch(t, d, "learn-skip", body)
	if w.Code != http.StatusUnprocessableEntity || upstreamFake.count() != 2 {
		t.Fatalf("second status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	row := learnedHistory(t, st, 2)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "b" || row.Request.FailoverSkips != "" {
		t.Fatalf("second metadata = %+v attempts=%+v skips=%q", row.Request, row.Attempts, row.Request.FailoverSkips)
	}
	// Third request: both are skipped before any credential, capacity or row.
	w = learnedDispatch(t, d, "learn-skip", body)
	if w.Code != http.StatusBadRequest || upstreamFake.count() != 2 {
		t.Fatalf("third status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	for _, want := range []string{"thinking_unsupported", "store"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("third body %q lacks %q", w.Body.String(), want)
		}
	}
	if strings.Contains(w.Body.String(), "synthetic") || strings.Contains(w.Body.String(), "false") {
		t.Fatalf("third body echoed the request: %s", w.Body.String())
	}
	if _, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 3)); err == nil {
		t.Fatal("all-skipped request manufactured a request row")
	}
}

// Two requests admitted before either observes the rejection are both really
// sent; learning applies only to later requests. Each keeps its own terminal and
// its own counted attempt.
func TestLearnedEvidenceDoesNotAffectConcurrentRequests(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	var arrive sync.Mutex
	arrived := 0
	release := make(chan struct{})
	var open, valve sync.Once
	upstreamFake.setGate(func() {
		arrive.Lock()
		arrived++
		both := arrived == 2
		arrive.Unlock()
		if both {
			open.Do(func() { close(release) })
		}
		// A bounded safety valve keeps a genuine defect (the second request
		// being skipped) as a test failure instead of a hang.
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			valve.Do(func() { close(release) })
		}
	})
	d, st := learnedDispatcher(t, 2, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	)
	body := `{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`
	var group sync.WaitGroup
	statuses := make([]int, 2)
	errs := make([]error, 2)
	for i := range statuses {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			w := httptest.NewRecorder()
			errs[i] = d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
				http.Header{"X-Session-Id": []string{fmt.Sprintf("learn-concurrent-%d", i)}}, json.RawMessage(body))
			statuses[i] = w.Code
		}(i)
	}
	group.Wait()
	waitCompletionIdle(t, d.queue)
	for i := range statuses {
		if errs[i] != nil && statuses[i] < 400 {
			t.Fatalf("concurrent dispatch %d: status=%d err=%v", i, statuses[i], errs[i])
		}
	}
	if statuses[0] != http.StatusUnprocessableEntity || statuses[1] != http.StatusUnprocessableEntity {
		t.Fatalf("concurrent statuses = %v", statuses)
	}
	if upstreamFake.count() != 2 {
		t.Fatalf("concurrent sends = %d, want both admitted requests sent", upstreamFake.count())
	}
	for i := 1; i <= 2; i++ {
		if row := learnedHistory(t, st, i); row.Request.AttemptCount != 1 || len(row.Attempts) != 1 {
			t.Fatalf("request %d metadata = %+v attempts=%+v", i, row.Request, row.Attempts)
		}
	}
	// Only a later request observes the evidence: target a is now skipped and
	// target b is sent once, then learns too.
	upstreamFake.setGate(nil)
	if w := learnedDispatch(t, d, "learn-concurrent-later", body); w.Code != http.StatusUnprocessableEntity || upstreamFake.count() != 3 {
		t.Fatalf("later status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	if w := learnedDispatch(t, d, "learn-concurrent-later", body); w.Code != http.StatusBadRequest || upstreamFake.count() != 3 {
		t.Fatalf("all-learned status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
}

// prompt_cache_key is the only removable field: the next request to that target
// is sent without it and succeeds, while every other member is byte-preserved.
func TestLearnedPromptCacheKeyIsRemovedOnTheNextRequest(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("prompt_cache_key")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	body := `{"model":"build","store":false,"prompt_cache_key":"synthetic-cache","messages":[{"role":"user","content":"synthetic"}]}`
	if w := learnedDispatch(t, d, "learn-cache-key", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	w := learnedDispatch(t, d, "learn-cache-key", body)
	if w.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", w.Code, w.Body.String())
	}
	if upstreamFake.count() != 2 {
		t.Fatalf("sends=%d", upstreamFake.count())
	}
	sent := upstreamFake.sent(1)
	if _, exists := sent["prompt_cache_key"]; exists {
		t.Fatalf("prompt_cache_key survived: %v", sent)
	}
	if string(sent["store"]) != "false" {
		t.Fatalf("unrelated top-level member changed: %v", sent)
	}
}

// safety_identifier is preserved entirely: its rejection is not learned and the
// next request carries it unchanged.
func TestLearnedSafetyIdentifierIsNeverLearnedOrRemoved(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("safety_identifier")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	body := `{"model":"build","safety_identifier":"synthetic-id","messages":[{"role":"user","content":"synthetic"}]}`
	if w := learnedDispatch(t, d, "learn-safety", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	w := learnedDispatch(t, d, "learn-safety", body)
	// Not learned, so the same target is attempted again and rejected again.
	if w.Code != http.StatusUnprocessableEntity || upstreamFake.count() != 2 {
		t.Fatalf("second status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	sent := upstreamFake.sent(1)
	if string(sent["safety_identifier"]) != `"synthetic-id"` {
		t.Fatalf("safety_identifier changed: %v", sent)
	}
}

// Thinking controls and reasoning history are never removed, translated or
// downgraded: a learned rejection becomes a future skip.
func TestLearnedThinkingFieldsAreNeverRemoved(t *testing.T) {
	for _, tc := range []struct {
		name, field, body string
	}{
		{"thinking", "thinking", `{"model":"build","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"x"}]}`},
		{"reasoning_effort", "reasoning_effort", `{"model":"build","reasoning_effort":"high","messages":[{"role":"user","content":"x"}]}`},
		{"chat_template_kwargs", "chat_template_kwargs", `{"model":"build","chat_template_kwargs":{"thinking":true},"messages":[{"role":"user","content":"x"}]}`},
		{"enable_thinking", "enable_thinking", `{"model":"build","enable_thinking":true,"messages":[{"role":"user","content":"x"}]}`},
		{"reasoning_content", "reasoning_content", `{"model":"build","messages":[{"role":"assistant","content":"a","reasoning_content":"r"},{"role":"user","content":"x"}]}`},
		{"reasoning_details", "reasoning_details", `{"model":"build","messages":[{"role":"assistant","content":"a","reasoning_details":[{"text":"r"}]},{"role":"user","content":"x"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamFake := &learnedUpstream{}
			upstreamFake.setReject(tc.field)
			d, _ := learnedDispatcher(t, 1, upstreamFake,
				thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
			)
			if w := learnedDispatch(t, d, "learn-thinking", tc.body); w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
			}
			w := learnedDispatch(t, d, "learn-thinking", tc.body)
			if w.Code != http.StatusBadRequest || upstreamFake.count() != 1 {
				t.Fatalf("second status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.field) {
				t.Fatalf("refusal body %q lacks %q", w.Body.String(), tc.field)
			}
			// The field was never rewritten on the only sent request.
			if _, exists := upstreamFake.sent(0)[tc.field]; !exists {
				if !strings.Contains(tc.body, `"reasoning_content"`) && !strings.Contains(tc.body, `"reasoning_details"`) {
					t.Fatalf("thinking field %q was removed from the sent body", tc.field)
				}
			}
		})
	}
}

// Only a complete 400/422 exact unknown-field unit qualifies. Values, nested
// locations, prose lookalikes, misdeclared fields and untrusted echoes never
// teach the target anything.
func TestLearnedEvidenceRejectsInexactBodies(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"value failure", `{"detail":[{"type":"value_error","loc":["body","store"],"msg":"Input should be a valid boolean"}]}`, 422},
		{"nested location", `{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"store"]}]}`, 422},
		{"prose lookalike with trailing text", `{"error":{"message":"Unsupported parameter: store (see docs)"}}`, 400},
		{"unknown allowlist miss", `{"error":{"message":"Unsupported parameter: service_tier"}}`, 400},
		{"echo only", `{"detail":[{"type":"extra_forbidden","msg":"Extra inputs are not permitted","input":"store"}]}`, 422},
		{"unrelated status", `{"detail":[{"type":"extra_forbidden","loc":["body","store"]}]}`, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamFake := &learnedUpstream{status: tc.status, body: tc.body}
			d, _ := learnedDispatcher(t, 1, upstreamFake,
				thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
			)
			body := `{"model":"build","store":false,"messages":[{"role":"user","content":"x"}]}`
			w := learnedDispatch(t, d, "learn-inexact", body)
			if w.Code == http.StatusOK || strings.Contains(w.Body.String(), "thinking_unsupported") {
				t.Fatalf("inexact body produced a typed skip: status=%d body=%s", w.Code, w.Body.String())
			}
			w = learnedDispatch(t, d, "learn-inexact", body)
			if strings.Contains(w.Body.String(), "thinking_unsupported") || upstreamFake.count() != 2 {
				t.Fatalf("inexact body was learned: status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
			}
		})
	}
}

// A field the sent request never carried is never learned, even when the
// upstream names it.
func TestLearnedEvidenceRequiresTheFieldOnThatSentRequest(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("prompt_cache_key")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	// prompt_cache_key is absent; the synthetic upstream still rejects it.
	body := `{"model":"build","messages":[{"role":"user","content":"x"}]}`
	upstreamFake.setReject()
	upstreamFake.status, upstreamFake.body = http.StatusBadRequest, `{"error":{"type":"extra_forbidden","loc":["body","prompt_cache_key"]}}`
	if w := learnedDispatch(t, d, "learn-absent", body); w.Code != http.StatusBadRequest {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	upstreamFake.status, upstreamFake.body = 0, ""
	w := learnedDispatch(t, d, "learn-absent", `{"model":"build","prompt_cache_key":"k","messages":[{"role":"user","content":"x"}]}`)
	if w.Code != http.StatusOK || upstreamFake.count() != 2 {
		t.Fatalf("absent-field evidence was applied: status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	// The later field is still sent: nothing was learned from the earlier unit.
	if _, carried := upstreamFake.sent(1)["prompt_cache_key"]; !carried {
		t.Fatalf("prompt_cache_key was removed by evidence from a request that never carried it: %v", upstreamFake.sent(1))
	}
}

// An overlay-owned field is never learned: the configured value would re-add it.
func TestLearnedEvidenceSkipsOverlayOwnedField(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Links[0].Body = map[string]json.RawMessage{"store": json.RawMessage(`false`)}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	body := `{"model":"build","messages":[{"role":"user","content":"x"}]}`
	if w := learnedDispatch(t, d, "learn-overlay", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	if w := learnedDispatch(t, d, "learn-overlay", body); w.Code != http.StatusUnprocessableEntity || upstreamFake.count() != 2 {
		t.Fatalf("overlay-owned field was learned: status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
}

func TestLearnedEvidenceRespectsConvertedOverlayAcrossLinks(t *testing.T) {
	for _, overlayFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("overlay_first_%t", overlayFirst), func(t *testing.T) {
			fake := &learnedUpstream{}
			fake.setReject("reasoning_effort")
			d, _ := learnedDispatcher(t, 1, fake,
				thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"})
			doc, err := credentials.ReadRouter(routerPath(t, d))
			if err != nil {
				t.Fatal(err)
			}
			alias := doc.Links[0]
			alias.ID = "alias"
			alias.Body = map[string]json.RawMessage{"reasoning": json.RawMessage(`{"effort":"high"}`)}
			doc.Links = append(doc.Links, alias)
			if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups}); err != nil {
				t.Fatal(err)
			}
			const body = `{"model":"build","reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`
			sendOverlay := func() {
				t.Helper()
				before := fake.count()
				w := httptest.NewRecorder()
				_ = d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, sessionHeader("converted-overlay"),
					json.RawMessage(`{"model":"alias","input":"synthetic"}`))
				waitCompletionIdle(t, d.queue)
				if w.Code != 422 || fake.count() != before+1 || string(fake.sent(before)["reasoning_effort"]) != `"high"` {
					t.Fatalf("configured effort did not reach Chat target: status=%d sends=%d body=%s", w.Code, fake.count()-before, w.Body.String())
				}
			}
			if overlayFirst {
				sendOverlay()
			}
			before := fake.count()
			if w := learnedDispatch(t, d, "client-effort", body); w.Code != 422 || fake.count() != before+1 {
				t.Fatalf("client effort must not be learned from the overlay rejection: status=%d body=%s", w.Code, w.Body.String())
			}
			if !overlayFirst {
				sendOverlay()
			}
			before = fake.count()
			if w := learnedDispatch(t, d, "client-effort-later", body); w.Code != 400 || fake.count() != before || !strings.Contains(w.Body.String(), "thinking_unsupported") {
				t.Fatalf("expected client-only effort skip: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}
