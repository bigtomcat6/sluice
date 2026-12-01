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
	"sluice/internal/upstream"
)

// ordinary400Body is the plain request-shaped 400 used by the production
// incident. The classifier has no finite class for it, so task C must treat it
// as an ordinary 400 without changing the upstream matrix.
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
	if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state == "cooling" {
		t.Fatalf("one ordinary 400 cooled the candidate: %s", state)
	}
}

func TestOrdinary400SwitchesOnlyOnce(t *testing.T) {
	var mu sync.Mutex
	hosts := map[string]int{}
	d, st := attemptDispatcher(t, 3, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts[r.URL.Host]++
		mu.Unlock()
		switch r.URL.Host {
		case "127.0.0.1:12345", "b.invalid":
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		default:
			t.Fatalf("ordinary 400 switched a second time to %s", r.URL.Host)
			return nil, nil
		}
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("second ordinary 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	// The terminal is the second real rejection, not the first one: the body
	// keeps B's provider prefix and existing request-rejected template, under
	// the existing client code rather than a task-C-specific enum.
	if !strings.Contains(w.Body.String(), `"code":"upstream_rejected"`) ||
		!strings.Contains(w.Body.String(), "[b] 上游拒绝了该请求") || strings.Contains(w.Body.String(), "[fake]") {
		t.Fatalf("second ordinary 400 body = %s", w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "" {
		t.Fatalf("second ordinary 400 inherited Retry-After %q", got)
	}
	mu.Lock()
	got := map[string]int{}
	for host, count := range hosts {
		got[host] = count
	}
	mu.Unlock()
	if got["127.0.0.1:12345"] != 1 || got["b.invalid"] != 1 || len(got) != 2 {
		t.Fatalf("ordinary 400 sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("ordinary 400 once metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[1].Provider != "b" || row.Attempts[1].UpstreamStatus == nil || *row.Attempts[1].UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("terminal attempt = %+v", row.Attempts[1])
	}
	// The switch reuses the existing attempt vocabulary; a plain 400 introduces
	// no new reason or client code.
	if row.Attempts[1].Reason != "retryable_http" || row.Attempts[1].ErrorCode == nil || *row.Attempts[1].ErrorCode != "upstream_rejected" {
		t.Fatalf("terminal attempt vocabulary = %+v", row.Attempts[1])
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
	// it must neither switch to the backup nor feed the batched T30 health rule.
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

func TestOrdinary400PrefersDifferentHostnameIgnoringSchemeAndPort(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := thinkingLegacyDispatcher(t, 3, []thinkingTarget{
		{id: "a", baseURL: "https://localhost:8443/v1", upstream: "vendor/a"},
		{id: "b", baseURL: "http://localhost/v1", upstream: "vendor/b"},
		{id: "c", baseURL: "https://other.invalid/v1", upstream: "vendor/c"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "localhost:8443" {
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("different hostname: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "localhost:8443" || got[1] != "other.invalid" {
		t.Fatalf("different hostname sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 ||
		row.Attempts[0].Provider != "a" || row.Attempts[1].Provider != "c" {
		t.Fatalf("different hostname metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
}

func TestOrdinary400PreferenceSkipsCoolingForeignCandidate(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := thinkingLegacyDispatcher(t, 3, []thinkingTarget{
		{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
		{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
		{id: "c", baseURL: "https://a.invalid/v2", upstream: "vendor/c"},
		{id: "d", baseURL: "https://c.invalid/v1", upstream: "vendor/d"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "a.invalid" && strings.HasPrefix(r.URL.Path, "/v1/") {
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	// The first foreign candidate is cooling. The preference must look past it
	// to the next different-host candidate instead of proposing a candidate the
	// existing health gate will skip.
	coolingProvider(t, d, "b", "large", "KEY_b", "60")
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("cooling foreign candidate: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "a.invalid" || got[1] != "c.invalid" {
		t.Fatalf("cooling foreign sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 ||
		row.Attempts[0].Provider != "a" || row.Attempts[1].Provider != "d" {
		t.Fatalf("cooling foreign metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
}

func TestOrdinary400PreferenceKeepsUntouchedOrderAfterPromotedFailure(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, _ := thinkingLegacyDispatcher(t, 4, []thinkingTarget{
		{id: "a", baseURL: "https://a.invalid/a-v1", upstream: "vendor/a"},
		{id: "b", baseURL: "https://a.invalid:8443/v1", upstream: "vendor/b"},
		{id: "c", baseURL: "https://a.invalid:8444/v1", upstream: "vendor/c"},
		{id: "d", baseURL: "https://b.invalid/v1", upstream: "vendor/d"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "a.invalid" && strings.HasPrefix(r.URL.Path, "/a-v1/") {
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		return hotResponse(http.StatusServiceUnavailable, `{"error":"SYNTHETIC_503"}`), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("promoted failure terminal: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	// D is the only different hostname, so it is promoted. After it fails with
	// a retryable 503, the untouched candidates keep their frozen order B then C.
	want := []string{"a.invalid", "b.invalid", "a.invalid:8443", "a.invalid:8444"}
	if len(got) != len(want) {
		t.Fatalf("promoted failure sends = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("promoted failure sends = %v, want %v", got, want)
		}
	}
}

func TestOrdinary400BatchCoolsAfterThreeSessions(t *testing.T) {
	clock := &policyClock{at: time.Unix(300000, 0)}
	var mu sync.Mutex
	fakeCalls, fallbackCalls := 0, 0
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Host == "127.0.0.1:12345" {
			fakeCalls++
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		fallbackCalls++
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	for i := 1; i <= 3; i++ {
		w, err := failoverDispatchSession(d, context.Background(), false, fmt.Sprintf("ordinary-400-session-%d", i))
		if err != nil || w.Code != http.StatusOK || fallbackCalls != i {
			t.Fatalf("session %d: status=%d err=%v fallback=%d body=%s", i, w.Code, err, fallbackCalls, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
		state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
		if i < 3 && state == "cooling" {
			t.Fatalf("ordinary 400 cooled after %d session(s): %s", i, state)
		}
	}
	if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state != "cooling" {
		t.Fatalf("three ordinary 400 sessions did not cool: %s", state)
	}

	mu.Lock()
	beforeFake, beforeFallback := fakeCalls, fallbackCalls
	mu.Unlock()
	w, err := failoverDispatchSession(d, context.Background(), false, "ordinary-400-session-4")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("fourth session: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	mu.Lock()
	afterFake, afterFallback := fakeCalls, fallbackCalls
	mu.Unlock()
	if afterFake != beforeFake || afterFallback != beforeFallback+1 {
		t.Fatalf("cooling candidate was probed: fake=%d/%d fallback=%d/%d", beforeFake, afterFake, beforeFallback, afterFallback)
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 4))
	if readErr != nil || row.Request.AttemptCount != 1 {
		t.Fatalf("fourth metadata: %+v err=%v", row.Request, readErr)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "cooling_skip" {
		t.Fatalf("fourth skips = %+v", skips)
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

func TestOrdinary400ContextOverflowStaysTerminal(t *testing.T) {
	calls := 0
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"SYNTHETIC_CONTEXT_PRIVATE"}}`), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadRequest || calls != 1 {
		t.Fatalf("context 400: status=%d calls=%d err=%v body=%s", w.Code, calls, err, w.Body.String())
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

func TestOrdinary400PrefersDifferentUpstreamOrigin(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	d, st := thinkingLegacyDispatcher(t, 3, []thinkingTarget{
		{id: "a", baseURL: "https://same.invalid/v1", upstream: "vendor/a"},
		{id: "b", baseURL: "https://same.invalid/v2", upstream: "vendor/b"},
		{id: "c", baseURL: "https://other.invalid/v1", upstream: "vendor/c"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, r.URL.Host+r.URL.Path)
		mu.Unlock()
		if r.URL.Host == "same.invalid" && strings.HasPrefix(r.URL.Path, "/v1/") {
			return hotResponse(http.StatusBadRequest, ordinary400Body), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("different origin: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if len(got) != 2 || !strings.HasPrefix(got[0], "same.invalid/v1/") || !strings.HasPrefix(got[1], "other.invalid/v1/") {
		t.Fatalf("different origin sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 ||
		row.Attempts[0].Provider != "a" || row.Attempts[1].Provider != "c" {
		t.Fatalf("different origin metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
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

func TestOrdinary400PredicateMatrix(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		failure      upstream.Failure
		observation  upstream.FailureObservation
		learned      bool
		imageRefusal bool
		want         bool
	}{
		{name: "bare_status", status: http.StatusBadRequest, want: true},
		{name: "request_class", status: http.StatusBadRequest, failure: upstream.Failure{Class: upstream.FailureRequest}, want: true},
		{name: "unprocessable_status", status: http.StatusUnprocessableEntity, failure: upstream.Failure{Class: upstream.FailureRequest}},
		{name: "context_class", status: http.StatusBadRequest, failure: upstream.Failure{Class: upstream.FailureContext}},
		{name: "content_class", status: http.StatusBadRequest, failure: upstream.Failure{Class: upstream.FailureContent}},
		{name: "context_flag", status: http.StatusBadRequest, observation: upstream.FailureObservation{ContextOverflow: true}},
		{name: "image_veto", status: http.StatusBadRequest, observation: upstream.FailureObservation{ImageRefusalVeto: true}},
		{name: "command_code_insufficient_credits", status: http.StatusBadRequest,
			observation: upstream.FailureObservation{InsufficientCredits: true}},
		{name: "learned_unknown_field", status: http.StatusBadRequest, learned: true},
		{name: "unlearned_unknown_field", status: http.StatusBadRequest,
			observation: upstream.FailureObservation{UnknownField: upstream.UnknownFieldSignal{Field: upstream.UnknownFieldStore}}},
		{name: "classified_image_refusal", status: http.StatusBadRequest, imageRefusal: true},
		{name: "already_fallback_eligible_class", status: http.StatusBadRequest, failure: upstream.Failure{Class: upstream.FailureTemporary}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ordinary400(tc.status, tc.failure, tc.observation, tc.learned, tc.imageRefusal); got != tc.want {
				t.Fatalf("ordinary400 = %t, want %t", got, tc.want)
			}
		})
	}
}
