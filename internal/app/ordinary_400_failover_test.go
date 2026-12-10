package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/routepolicy"
)

// ordinary400Body is the plain request-shaped 400 used by the production
// incident. The classifier has no finite body class for it, so the Go status
// policy treats it as an ordinary request rejection.
const ordinary400Body = `{"error":"SYNTHETIC_ORDINARY_400"}`

func TestOrdinary400SwitchesToNextCandidate(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		switch r.URL.Host {
		case "127.0.0.1:12345":
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		case "b.invalid":
			return hotResponse(http.StatusOK, hotOK), nil
		default:
			t.Fatalf("unexpected host %s", r.URL.Host)
			return nil, nil
		}
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("ordinary 400 switch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "127.0.0.1:12345" || got[1] != "b.invalid" {
		t.Fatalf("sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("ordinary 400 metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[0].Provider != "fake" || row.Attempts[1].Provider != "b" {
		t.Fatalf("ordinary 400 attempts = %+v", row.Attempts)
	}
	// The successful alternate proves the rejection was endpoint-specific, so
	// the rejected endpoint earns its C60 tier through corroboration.
	if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state != "cooling" {
		t.Fatalf("success alternate did not corroborate the ordinary 400: %s", state)
	}
	if state, _ := finalHealthState(t, d, "b", "large", "KEY_b"); state == "cooling" {
		t.Fatalf("successful alternate was cooled: %s", state)
	}
}

func TestOrdinary400CommandCodeInsufficientCreditsStaysTerminal(t *testing.T) {
	var mu sync.Mutex
	fakeSends, backupSends := 0, 0
	d, _ := thinkingLegacyDispatcher(t, 3, []thinkingTarget{
		{id: "a", baseURL: "https://api.commandcode.ai/provider/v1", upstream: "vendor/a"},
		{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Host == "api.commandcode.ai" {
			fakeSends++
			return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
		}
		backupSends++
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	// The verified Command Code denial is 400-shaped but never an ordinary 400:
	// it must neither switch to the backup nor feed candidate health.
	for i := 1; i <= 3; i++ {
		w, err := failoverDispatchSession(d, context.Background(), false, fmt.Sprintf("command-code-denial-%d", i))
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("denial %d: status=%d err=%v body=%s", i, w.Code, err, w.Body.String())
		}
		mu.Lock()
		gotFake, gotBackup := fakeSends, backupSends
		mu.Unlock()
		if gotFake != i || gotBackup != 0 {
			t.Fatalf("denial %d sends fake=%d backup=%d", i, gotFake, gotBackup)
		}
		waitCompletionIdle(t, d.queue)
		if state, _ := finalHealthState(t, d, "a", "large", "KEY_a"); state == "cooling" {
			t.Fatalf("denial %d cooled the candidate after %d distinct session(s)", i, i)
		}
	}
}

func TestOrdinary400EndsOverDeferredShort429(t *testing.T) {
	var mu sync.Mutex
	var sends []string
	fakeCalls := 0
	d, st := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Host == "127.0.0.1:12345" {
			fakeCalls++
			sends = append(sends, "fake")
			if fakeCalls == 1 {
				return short429Response("0"), nil
			}
			// A revived deferred resend would turn this request into a 200.
			return hotResponse(http.StatusOK, hotOK), nil
		}
		sends = append(sends, "b")
		return hotResponse(http.StatusBadRequest, ordinary400Body), nil
	}), allocationRealClock)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("short 429 then ordinary 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), sends...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "fake" || got[1] != "b" {
		t.Fatalf("real sends = %v, want fake,b only", got)
	}
	// The last plain 400 owns the client reply: B's status and body, never the
	// deferred 429's eventual resend.
	if !strings.Contains(w.Body.String(), "[b] 上游拒绝了该请求") || strings.Contains(w.Body.String(), "[fake]") {
		t.Fatalf("terminal body = %s", w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "" {
		t.Fatalf("ordinary 400 terminal inherited Retry-After %q", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[1].Provider != "b" || row.Attempts[1].UpstreamStatus == nil || *row.Attempts[1].UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("terminal attempt = %+v", row.Attempts[1])
	}
}

func TestOrdinary400SkipsCoolingCandidateThenSwitches(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		switch r.URL.Host {
		case "b.invalid":
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		case "c.invalid":
			return hotResponse(http.StatusOK, hotOK), nil
		default:
			t.Fatalf("cooling candidate %s was sent", r.URL.Host)
			return nil, nil
		}
	}))
	coolingProvider(t, d, "fake", "large", "C1_FAKE_SECRET", "60")
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("cooling then ordinary 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "b.invalid" || got[1] != "c.invalid" {
		t.Fatalf("sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("cooling then 400 metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[0].Provider != "b" || row.Attempts[0].Reason != "cooling_skip" ||
		row.Attempts[1].Provider != "c" || row.Attempts[1].Reason != "retryable_http" {
		t.Fatalf("cooling then 400 attempts = %+v", row.Attempts)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "cooling_skip" {
		t.Fatalf("cooling then 400 skips = %+v", skips)
	}
}

// A genuine structured context rejection is no longer a fallback veto. It uses
// the frozen candidates in order and keeps the sanitized context mapping.
func TestContextOverflow400UsesFrozenCandidates(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		return hotResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"SYNTHETIC_CONTEXT_PRIVATE"}}`), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"context_length_exceeded"`) {
		t.Fatalf("context 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "127.0.0.1:12345" || got[1] != "b.invalid" {
		t.Fatalf("context 400 sends = %v", got)
	}
}

func TestOrdinary400LearnedUnknownFieldStaysTerminal(t *testing.T) {
	upstreamFake := &learnedUpstream{status: http.StatusBadRequest,
		body: `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`}
	d, st := learnedDispatcher(t, 2, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	)
	w := learnedDispatch(t, d, "ordinary-400-learned", `{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`)
	if w.Code != http.StatusBadRequest || upstreamFake.count() != 1 {
		t.Fatalf("learned 400: status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	row := learnedHistory(t, st, 1)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "a" {
		t.Fatalf("learned 400 metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
	if got := thinkingCooling(d, "a"); got != nil {
		t.Fatalf("learned 400 cooled the target until %v", got)
	}
}

func TestOrdinary400UnadmittedUnknownFieldStaysTerminal(t *testing.T) {
	upstreamFake := &learnedUpstream{status: http.StatusBadRequest,
		body: `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`}
	d, st := learnedDispatcher(t, 2, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		thinkingTarget{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	)
	// The sent body does not carry the named field, so the rejection is not
	// admitted as learned evidence. A known unknown-field 400 still never moves.
	w := learnedDispatch(t, d, "ordinary-400-unadmitted-field", `{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`)
	if w.Code != http.StatusBadRequest || upstreamFake.count() != 1 {
		t.Fatalf("unadmitted unknown-field 400: status=%d sends=%d body=%s", w.Code, upstreamFake.count(), w.Body.String())
	}
	row := learnedHistory(t, st, 1)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "a" {
		t.Fatalf("unadmitted unknown-field metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
}

func TestOrdinary400SwitchesOnTargetGroup(t *testing.T) {
	groups := []routepolicy.Group{{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}, {Provider: "c"}}}}
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 2), 50*time.Millisecond)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	w, err := f.dispatch("ordinary-400-group")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("target group ordinary 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 || f.transport.count("c.invalid") != 0 {
		t.Fatalf("target group sends = %v", f.transport.hosts)
	}
	row := f.requestRow("ordinary-400-group")
	detail, readErr := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if readErr != nil || row.AttemptCount != 2 || len(detail.Attempts) != 2 {
		t.Fatalf("target group metadata: %+v attempts=%+v err=%v", row, detail.Attempts, readErr)
	}
	if detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "b" {
		t.Fatalf("target group attempts = %+v", detail.Attempts)
	}
}
