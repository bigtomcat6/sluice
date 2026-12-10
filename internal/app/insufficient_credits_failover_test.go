package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"sluice/internal/gateway"
	"sluice/internal/upstream"
)

const commandCodeOfficialBase = "https://api.commandcode.ai/provider/v1"

// The verified official denial is account-scoped evidence, not an endpoint
// fault: before any downstream data frame it moves to the next frozen
// candidate without granting the rejected candidate a health penalty.
func TestInsufficientCreditsFailoverReachesAnotherProvider(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "a", baseURL: commandCodeOfficialBase, upstream: "vendor/a"},
		{id: "b", baseURL: "https://b.invalid/v1", upstream: "vendor/b"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "api.commandcode.ai" {
			return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatchSession(d, context.Background(), false, "insufficient-credits-normal")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("verified denial did not reach the next provider: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "api.commandcode.ai" || got[1] != "b.invalid" {
		t.Fatalf("sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), requestIDOne())
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("denial metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[0].Provider != "a" || row.Attempts[1].Provider != "b" || row.Attempts[1].Reason != "retryable_http" {
		t.Fatalf("denial attempts = %+v", row.Attempts)
	}
	// The denial is not endpoint illness: it never cools the rejected account.
	if state, until := finalHealthState(t, d, "a", "large", "KEY_a"); state == "cooling" || until != nil {
		t.Fatalf("verified denial cooled the candidate: state=%s until=%v", state, until)
	}
}

// A frozen account's remaining candidates are skipped by the existing quota
// gate, while a different account or provider still takes the request. The
// verified denial on the second account keeps the same move.
func TestInsufficientCreditsFailoverSkipsFrozenAccount(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := thinkingLegacyDispatcher(t, 3, []thinkingTarget{
		{id: "a", baseURL: commandCodeOfficialBase, upstream: "vendor/a"},
		{id: "b", baseURL: commandCodeOfficialBase, upstream: "vendor/b"},
		{id: "c", baseURL: "https://c.invalid/v1", upstream: "vendor/c"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "api.commandcode.ai" {
			return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	// Freeze account a through the existing manager before the request.
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{Now: d.now})
	route, routeErr := d.runtime.Load().Graph().Route("build", "a")
	if routeErr != nil {
		t.Fatal(routeErr)
	}
	key, keyErr := d.resolveCredential(context.Background(), route.Credential)
	if keyErr != nil {
		t.Fatal(keyErr)
	}
	if _, frozen := d.quotaFreeze.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, d.now()); !frozen {
		t.Fatal("synthetic account was not frozen")
	}

	w, err := failoverDispatchSession(d, context.Background(), false, "insufficient-credits-frozen")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("frozen account blocked a different provider: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "api.commandcode.ai" || got[1] != "c.invalid" {
		t.Fatalf("sends = %v, want only accounts b and c", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), requestIDOne())
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("frozen metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if row.Attempts[0].Provider != "b" || row.Attempts[1].Provider != "c" {
		t.Fatalf("frozen attempts = %+v", row.Attempts)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Reason != "cooling_skip" {
		t.Fatalf("frozen account skips = %+v", skips)
	}
}

// When every frozen candidate returns the verified denial, the client gets
// exactly the last attempt's status, code and message and every attempt stays
// auditable.
func TestInsufficientCreditsAllCandidatesKeepLastError(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "a", baseURL: commandCodeOfficialBase, upstream: "vendor/a"},
		{id: "b", baseURL: commandCodeOfficialBase, upstream: "vendor/b"},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
	}))
	w, err := failoverDispatchSession(d, context.Background(), false, "insufficient-credits-all")
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("all denials: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("sends = %v, want both candidates", got)
	}
	var reply struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if decodeErr := json.Unmarshal(w.Body.Bytes(), &reply); decodeErr != nil {
		t.Fatalf("decode terminal body %q: %v", w.Body.String(), decodeErr)
	}
	if reply.Error.Code != "upstream_rejected" {
		t.Fatalf("terminal code = %q, body=%s", reply.Error.Code, w.Body.String())
	}
	if !strings.Contains(reply.Error.Message, "[b] ") || !strings.Contains(reply.Error.Message, "上游拒绝了该请求") || strings.Contains(reply.Error.Message, "[a] ") {
		t.Fatalf("terminal message = %q", reply.Error.Message)
	}
	if retry := w.Header().Get("Retry-After"); retry != "" {
		t.Fatalf("terminal inherited Retry-After %q", retry)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), requestIDOne())
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("all-denial metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	for i, provider := range []string{"a", "b"} {
		attempt := row.Attempts[i]
		if attempt.Provider != provider || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusBadRequest {
			t.Fatalf("attempt %d = %+v", i, attempt)
		}
	}
	for _, provider := range []string{"a", "b"} {
		if state, until := finalHealthState(t, d, provider, "large", "KEY_"+provider); state == "cooling" || until != nil {
			t.Fatalf("denial cooled %s: state=%s until=%v", provider, state, until)
		}
	}
}

// The gated predicate that admits the verified denial still requires an
// uncommitted response: once a downstream data frame was written, there is no
// switch, exactly like every other failure.
func TestInsufficientCreditsSwitchRequiresUncommitted(t *testing.T) {
	var denial gateway.RelayResult
	denial.NoteFailureSignals(upstream.FailureObservation{InsufficientCredits: true})
	gate := gateway.NewCommitGate()
	if !insufficientCreditsSwitch(denial, false, gate, nil) {
		t.Fatal("an uncommitted verified denial could not switch")
	}
	if insufficientCreditsSwitch(denial, true, gate, nil) {
		t.Fatal("a fixed managed target switched on the verified denial")
	}
	if !gate.TryCommit() {
		t.Fatal("commit")
	}
	if insufficientCreditsSwitch(denial, false, gate, nil) {
		t.Fatal("a committed downstream payload was replayable")
	}
	if insufficientCreditsSwitch(gateway.RelayResult{}, false, gateway.NewCommitGate(), nil) {
		t.Fatal("an unverified result switched")
	}
}
