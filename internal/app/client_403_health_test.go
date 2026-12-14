package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
)

// The fake upstream cannot distinguish clients by wire User-Agent: the
// outbound transport blanks every value except the exact neutral
// http-client/1.0. These distinct inbound values therefore exercise internal
// health attribution, which keeps the raw client value in context.
const (
	client403AgentA = "opencode/2.2.5"
	client403AgentB = "Python-urllib/3.12"
)

// client403Dispatch sends each client's own User-Agent and logical session
// through the ordinary admission path. The User-Agent identifies the client to
// internal health evidence, not to the vendor.
func client403Dispatch(d *Dispatcher, agent string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"SYNTHETIC_CLIENT_403"}],"stream":false}`)
	return w, d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{
		"X-Session-Id": {"synthetic-" + agent},
		"User-Agent":   {agent},
	}, raw)
}

// client403State reads the shared fake candidate's current health.
func client403State(t *testing.T, d *Dispatcher) string {
	t.Helper()
	state, _ := finalHealthState(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
	return state
}

// TestClient403DoesNotCoolSharedProvider reproduces the reported incident with a
// fake upstream: client A keeps getting 2xx while client B's generic 403s arrive
// twice within the C60 window. B's request still reports/fails over normally,
// but A must keep reaching the shared candidate.
func TestClient403DoesNotCoolSharedProvider(t *testing.T) {
	clock := &policyClock{at: time.Unix(210000, 0)}
	var reject bool
	fakeCalls, fallbackCalls := 0, 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			fallbackCalls++
			return hotResponse(http.StatusOK, hotOK), nil
		}
		fakeCalls++
		if reject {
			return hotResponse(http.StatusForbidden, `{"error":{"message":"SYNTHETIC_PRIVATE"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	for i := 0; i < 2; i++ {
		w, err := client403Dispatch(d, client403AgentA)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("client A success %d: status=%d err=%v body=%q", i+1, w.Code, err, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
	}
	reject = true
	for i := 0; i < 2; i++ {
		w, err := client403Dispatch(d, client403AgentB)
		if err != nil || w.Code != http.StatusOK || fallbackCalls != i+1 {
			t.Fatalf("client B rejection %d: status=%d err=%v fallback=%d body=%q", i+1, w.Code, err, fallbackCalls, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "SYNTHETIC_PRIVATE") {
			t.Fatal("raw upstream body leaked")
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("one client's 403 cooled the shared candidate: %s", state)
	}

	reject = false
	before := fakeCalls
	w, err := client403Dispatch(d, client403AgentA)
	if err != nil || w.Code != http.StatusOK || fakeCalls != before+1 {
		t.Fatalf("client A was skipped after client B's rejections: fake=%d/%d status=%d err=%v", fakeCalls, before+1, w.Code, err)
	}
	waitCompletionIdle(t, d.queue)
}

// TestAllClient403StillCoolsSharedProvider keeps the genuine shared-failure
// path: with no other client's success evidence, two generic 403s cool the
// candidate and the next request skips it.
func TestAllClient403StillCoolsSharedProvider(t *testing.T) {
	clock := &policyClock{at: time.Unix(220000, 0)}
	fakeCalls, fallbackCalls := 0, 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			fallbackCalls++
			return hotResponse(http.StatusOK, hotOK), nil
		}
		fakeCalls++
		return hotResponse(http.StatusForbidden, `{}`), nil
	}), func(s *seams) { s.now = clock.now })

	for i, agent := range []string{client403AgentA, client403AgentB} {
		w, err := client403Dispatch(d, agent)
		if err != nil || w.Code != http.StatusOK || fallbackCalls != i+1 {
			t.Fatalf("rejection %d: status=%d err=%v fallback=%d", i+1, w.Code, err, fallbackCalls)
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state != "cooling" {
		t.Fatalf("all-client 403 did not cool: %s", state)
	}

	before := fakeCalls
	w, err := client403Dispatch(d, client403AgentA)
	if err != nil || w.Code != http.StatusOK || fakeCalls != before || fallbackCalls != 3 {
		t.Fatalf("cooling candidate was probed: status=%d err=%v fake=%d fallback=%d", w.Code, err, fakeCalls, fallbackCalls)
	}
	waitCompletionIdle(t, d.queue)
	row, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 3))
	if err != nil {
		t.Fatal(err)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].RetryAtMS == nil {
		t.Fatalf("cooling skip row: %+v", row.Request.FailoverSkips)
	}
}

// TestClient403EvidenceExpiresAndRecovers proves both rolling edges: once the
// other client's success is older than the window, two 403s cool again; once
// that cooldown expires, the next request recovers the candidate in place.
func TestClient403EvidenceExpiresAndRecovers(t *testing.T) {
	clock := &policyClock{at: time.Unix(230000, 0)}
	var reject bool
	fakeCalls, fallbackCalls := 0, 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			fallbackCalls++
			return hotResponse(http.StatusOK, hotOK), nil
		}
		fakeCalls++
		if reject {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK {
		t.Fatalf("seed success: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, d.queue)

	clock.advance(61 * time.Second)
	reject = true
	for i := 0; i < 2; i++ {
		w, err := client403Dispatch(d, client403AgentB)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("stale-evidence rejection %d: status=%d err=%v", i+1, w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state != "cooling" {
		t.Fatalf("expired evidence still suppressed cooling: %s", state)
	}
	before := fakeCalls
	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK || fakeCalls != before {
		t.Fatalf("cooling skip: status=%d err=%v fake=%d/%d", w.Code, err, fakeCalls, before)
	}
	waitCompletionIdle(t, d.queue)

	clock.advance(61 * time.Second)
	reject = false
	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK || fakeCalls != before+1 {
		t.Fatalf("expired cooldown was not recovered: status=%d err=%v fake=%d/%d", w.Code, err, fakeCalls, before+1)
	}
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("recovered candidate stayed cooling: %s", state)
	}
	waitCompletionIdle(t, d.queue)
}

// TestClient403KeepsRequesterDiagnostic pins that the suppression only changes
// the shared cooldown accounting: a terminal rejection still returns the real
// provider and HTTP status to the client that caused it.
// TestClient403TwoClientsSwitchToRejections reproduces the review finding: A
// and B each succeed once, then both switch to 403. Neither stale success may
// keep hiding the shared failure, and both requests keep real diagnostics.
func TestClient403TwoClientsSwitchToRejections(t *testing.T) {
	clock := &policyClock{at: time.Unix(245000, 0)}
	var reject bool
	fakeCalls, fallbackCalls := 0, 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			fallbackCalls++
			return hotResponse(http.StatusOK, hotOK), nil
		}
		fakeCalls++
		if reject {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	for _, agent := range []string{client403AgentA, client403AgentB} {
		if w, err := client403Dispatch(d, agent); err != nil || w.Code != http.StatusOK {
			t.Fatalf("seed success %s: status=%d err=%v", agent, w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
	}
	reject = true
	clock.advance(time.Second)
	for i, agent := range []string{client403AgentB, client403AgentA} {
		w, err := client403Dispatch(d, agent)
		if err != nil || w.Code != http.StatusOK || fallbackCalls != i+1 {
			t.Fatalf("rejection %s: status=%d err=%v fallback=%d body=%q", agent, w.Code, err, fallbackCalls, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state != "cooling" {
		t.Fatalf("two clients that switched to 403 did not cool: %s", state)
	}
	before := fakeCalls
	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK || fakeCalls != before || fallbackCalls != 3 {
		t.Fatalf("cooling candidate was probed: status=%d err=%v fake=%d fallback=%d", w.Code, err, fakeCalls, fallbackCalls)
	}
	waitCompletionIdle(t, d.queue)
}

// TestClient403BlankUserAgentIsOneIdentity proves a missing/invalid inbound
// User-Agent travels as the transport's canonical blank and is still a real
// identity: another identified client's verified success suppresses the
// rejection instead of the blank client being unable to record or compare
// evidence.
func TestClient403BlankUserAgentIsOneIdentity(t *testing.T) {
	clock := &policyClock{at: time.Unix(247000, 0)}
	var reject bool
	fallbackCalls := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			fallbackCalls++
			return hotResponse(http.StatusOK, hotOK), nil
		}
		if reject {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	// A named client's success proves the shared target healthy; the blank
	// client is a different identity, so its 403s are isolated. Both send the
	// same blank vendor User-Agent, so attribution stays internal.
	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK {
		t.Fatalf("seed success: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, d.queue)
	reject = true
	for i := 0; i < 2; i++ {
		w, err := client403Dispatch(d, "")
		if err != nil || w.Code != http.StatusOK || fallbackCalls != i+1 {
			t.Fatalf("blank-UA rejection %d: status=%d err=%v fallback=%d", i+1, w.Code, err, fallbackCalls)
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("blank client rejection was not treated as one identity: %s", state)
	}
}

func TestClient403KeepsRequesterDiagnostic(t *testing.T) {
	clock := &policyClock{at: time.Unix(240000, 0)}
	var reject bool
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if reject {
			return hotResponse(http.StatusForbidden, `{"error":{"message":"SYNTHETIC_PRIVATE"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	if w, err := client403Dispatch(d, client403AgentA); err != nil || w.Code != http.StatusOK {
		t.Fatalf("seed success: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, d.queue)

	reject = true
	w, err := client403Dispatch(d, client403AgentB)
	if err == nil || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "upstream_auth_failed") ||
		!strings.Contains(w.Body.String(), "[fake]") || !strings.Contains(w.Body.String(), "HTTP 403") {
		t.Fatalf("terminal diagnostic: status=%d err=%v body=%q", w.Code, err, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "SYNTHETIC_PRIVATE") {
		t.Fatal("raw upstream body leaked")
	}
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("isolated rejection cooled: %s", state)
	}
	waitCompletionIdle(t, d.queue)
}
