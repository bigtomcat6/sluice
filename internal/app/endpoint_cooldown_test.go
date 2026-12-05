package app

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"sluice/internal/health"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// productionReject then productionOK is the two-candidate shape of the
// production incident: X keeps failing, Y is viable.
func productionReject(status int, body string) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			return hotResponse(status, body), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
}

// One endpoint returning 503 every three minutes is probed only on the six
// escalating tiers inside 27 minutes, then twice in the following half hour.
// The dispatch and health layers must agree on both the sends and the tiers.
func TestTemporaryLadderDispatchSkipsRepeatedFailures(t *testing.T) {
	clock := &policyClock{at: time.Unix(400000, 0)}
	var mu sync.Mutex
	xSends := 0
	d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			mu.Lock()
			xSends++
			mu.Unlock()
			return hotResponse(http.StatusServiceUnavailable, `{"error":"SYNTHETIC_503"}`), nil
		}
		if r.URL.Host == "b.invalid" {
			return hotResponse(http.StatusOK, hotOK), nil
		}
		t.Fatalf("unexpected host %s", r.URL.Host)
		return nil, nil
	}), func(s *seams) { s.now = clock.now })

	start := time.Unix(400000, 0)
	var sentMinutes []int
	var sentTiers []time.Duration
	var lastUntil string
	for i := 0; i < 20; i++ {
		at := start.Add(time.Duration(i) * 3 * time.Minute)
		clock.mu.Lock()
		clock.at = at
		clock.mu.Unlock()
		mu.Lock()
		before := xSends
		mu.Unlock()
		w, err := failoverDispatchSession(d, context.Background(), false, fmt.Sprintf("ladder-%d", i))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("request %d: status=%d err=%v", i, w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
		mu.Lock()
		sends := xSends - before
		mu.Unlock()
		if sends > 1 {
			t.Fatalf("interval %d sent X %d times, want at most one", i, sends)
		}
		if sends == 0 {
			// A cooling skip records no terminal and must not advance or extend
			// the deadline.
			state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
			if state != "cooling" || retryAt == nil || *retryAt != lastUntil {
				t.Fatalf("skip %d changed the cooldown: %s %v, want %s", i, state, retryAt, lastUntil)
			}
			continue
		}
		sentMinutes = append(sentMinutes, i*3)
		state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
		if state != "cooling" || retryAt == nil {
			t.Fatalf("sent request %d state = %s %v", i, state, retryAt)
		}
		lastUntil = *retryAt
		until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		sentTiers = append(sentTiers, until.Sub(at))
	}

	wantMinutes := []int{0, 3, 6, 9, 15, 27, 39, 51}
	if len(sentMinutes) != len(wantMinutes) {
		t.Fatalf("X sends at minutes %v, want %v", sentMinutes, wantMinutes)
	}
	for i := range wantMinutes {
		if sentMinutes[i] != wantMinutes[i] {
			t.Fatalf("X sends at minutes %v, want %v", sentMinutes, wantMinutes)
		}
	}
	wantTiers := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i := range wantTiers {
		if sentTiers[i] != wantTiers[i] {
			t.Fatalf("X tier %d = %s, want %s (all tiers %v)", i, sentTiers[i], wantTiers[i], sentTiers)
		}
	}
	secondHalf := 0
	for _, minute := range sentMinutes {
		if minute >= 30 {
			secondHalf++
		}
	}
	if secondHalf > 4 {
		t.Fatalf("second half sent %d times, want <= 4", secondHalf)
	}
}

// A recognized business success on the endpoint resets the ladder, so the next
// failure starts again from the 30s base tier.
func TestSuccessResetsTemporaryLadderToBaseTier(t *testing.T) {
	clock := &policyClock{at: time.Unix(520000, 0)}
	var fail atomicBool
	d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" && fail.get() {
			return hotResponse(http.StatusServiceUnavailable, `{"error":"SYNTHETIC_503"}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	fail.set(true)
	if w, err := failoverDispatchSession(d, context.Background(), false, "reset-1"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first failure: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if _, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); retryAt == nil {
		t.Fatal("first 503 did not cool")
	}

	clock.mu.Lock()
	clock.at = clock.at.Add(31 * time.Second)
	clock.mu.Unlock()
	fail.set(false)
	if w, err := failoverDispatchSession(d, context.Background(), false, "reset-2"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("recovery success: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state != "healthy" {
		t.Fatalf("recognized success did not reset the endpoint: %s", state)
	}

	clock.mu.Lock()
	clock.at = clock.at.Add(time.Second)
	at := clock.at
	clock.mu.Unlock()
	fail.set(true)
	if w, err := failoverDispatchSession(d, context.Background(), false, "reset-3"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("post-recovery failure: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	_, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if retryAt == nil {
		t.Fatal("post-recovery failure did not cool")
	}
	until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if got := until.Sub(at); got != 30*time.Second {
		t.Fatalf("post-recovery tier = %s, want 30s", got)
	}
}

// atomicBool is a tiny race-free flag for the mutable round trip.
type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) set(v bool) { b.mu.Lock(); b.v = v; b.mu.Unlock() }
func (b *atomicBool) get() bool  { b.mu.Lock(); defer b.mu.Unlock(); return b.v }

// The existing N=1 all-cooling bypass still sends once. A genuine failure of
// that send advances the ladder and never shortens the existing deadline.
func TestNOneAllCoolingBypassFailureAdvancesLadder(t *testing.T) {
	clock := &policyClock{at: time.Unix(530000, 0)}
	var mu sync.Mutex
	xSends := 0
	d, _ := attemptDispatcher(t, 1, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:12345" {
			t.Fatalf("N=1 bypass left the start point: %s", r.URL.Host)
		}
		mu.Lock()
		xSends++
		mu.Unlock()
		return hotResponse(http.StatusServiceUnavailable, `{"error":"SYNTHETIC_503"}`), nil
	}), func(s *seams) { s.now = clock.now })

	id := fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET")
	d.health.Begin(id).Finish(health.Result{Failure: upstream.Failure{
		Class:    upstream.FailureTemporary,
		Evidence: upstream.EvidenceHTTPStatus,
		Scope:    upstream.ScopeCandidate,
		Penalty:  upstream.PenaltyT30,
	}})
	coolingProvider(t, d, "b", "large", "KEY_b", "300")
	coolingProvider(t, d, "c", "large", "KEY_c", "300")

	if w, err := failoverDispatch(d, context.Background(), false); err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("N=1 bypass failure: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	mu.Lock()
	got := xSends
	mu.Unlock()
	if got != 1 {
		t.Fatalf("bypass sends = %d, want 1", got)
	}
	state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if state != "cooling" || retryAt == nil {
		t.Fatalf("bypass failure state = %s %v", state, retryAt)
	}
	until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if got := until.Sub(clock.at); got != time.Minute {
		t.Fatalf("bypass failure tier = %s, want advanced 1m", got)
	}
}

// A 404 classified as a candidate model failure (responses model_not_found) is
// corroborated inside its own model class instead of being treated as an
// unknown 404.
func TestModelNotFound404CorroboratesWithinModelClass(t *testing.T) {
	clock := &policyClock{at: time.Unix(540000, 0)}
	d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			return hotResponse(http.StatusNotFound, `{"error":{"code":"model_not_found","message":"synthetic"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})

	if w, err := failoverDispatchSession(d, context.Background(), false, "model-not-found-1"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("model-not-found switch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if state != "cooling" || retryAt == nil {
		t.Fatalf("model-class 404 state = %s %v", state, retryAt)
	}
	until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if got := until.Sub(clock.at); got != time.Minute {
		t.Fatalf("model-class 404 tier = %s, want 1m", got)
	}
}

// A single 404 is below the ordinary two-terminal gate, but a success on a
// different endpoint proves it was endpoint-specific. The retained evidence
// applies once and a later request at the same instant does not extend it.
func TestNotFoundCorroborationAppliesOnce(t *testing.T) {
	clock := &policyClock{at: time.Unix(500000, 0)}
	var mu sync.Mutex
	xSends := 0
	d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			mu.Lock()
			xSends++
			mu.Unlock()
			return hotResponse(http.StatusNotFound, `{"error":"SYNTHETIC_404"}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	if w, err := failoverDispatchSession(d, context.Background(), false, "not-found-1"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("single 404 switch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if state != "cooling" || retryAt == nil {
		t.Fatalf("corroborated 404 state = %s %v", state, retryAt)
	}
	until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if got := until.Sub(clock.at); got != time.Minute {
		t.Fatalf("corroborated 404 tier = %s, want 1m", got)
	}
	firstUntil := *retryAt

	mu.Lock()
	before := xSends
	mu.Unlock()
	if w, err := failoverDispatchSession(d, context.Background(), false, "not-found-2"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("repeat 404 request: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	mu.Lock()
	after := xSends
	mu.Unlock()
	if after != before {
		t.Fatalf("cooling endpoint was probed again: %d -> %d", before, after)
	}
	if _, again := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); again == nil || *again != firstUntil {
		t.Fatalf("repeat request extended the cooldown: %v, want %s", again, firstUntil)
	}
}

// A 5xx is already penalized by the immediate settlement; the later success on
// a different endpoint must not advance or extend that same failure.
func TestServiceUnavailableCorroborationKeepsSingleBaseTier(t *testing.T) {
	clock := &policyClock{at: time.Unix(510000, 0)}
	d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, productionReject(http.StatusServiceUnavailable, `{"error":"SYNTHETIC_503"}`), func(s *seams) { s.now = clock.now })

	if w, err := failoverDispatchSession(d, context.Background(), false, "unavailable-1"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("single 503 switch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if state != "cooling" || retryAt == nil {
		t.Fatalf("503 state = %s %v", state, retryAt)
	}
	until, parseErr := time.Parse(time.RFC3339Nano, *retryAt)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if got := until.Sub(clock.at); got != 30*time.Second {
		t.Fatalf("503 corroboration tier = %s, want 30s", got)
	}
}
