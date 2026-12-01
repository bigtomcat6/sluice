package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

type policyClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *policyClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *policyClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

func testRateLimitResult(retryAfter string) health.Result {
	return health.Result{
		Status:     429,
		RetryAfter: retryAfter,
		Failure: upstream.Failure{
			Class:       upstream.FailureRateLimit,
			Evidence:    upstream.EvidenceHTTPStatus,
			Scope:       upstream.ScopeCandidate,
			Penalty:     upstream.PenaltyR,
			CanFallback: true,
		},
	}
}

func TestFailurePolicyRetryAfterFollowsFinalTerminal(t *testing.T) {
	// A Retry-After suggestion belongs to the attempt that produced it. Any
	// later real terminal, local safety exit, or deadline replaces it.
	t.Run("second_real_failure_drops_previous_header", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			status  int
			want    int
			wantErr string
		}{
			{"payment_required", 402, 402, "upstream_rejected"},
			{"service_unavailable", 503, 502, "upstream_unavailable"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						resp := hotResponse(429, `{}`)
						resp.Header.Set("Retry-After", "300")
						return resp, nil
					}
					if r.Header.Get("Authorization") != "Bearer KEY_b" {
						t.Fatalf("unexpected second credential: %s", r.Header.Get("Authorization"))
					}
					return hotResponse(tc.status, `{"error":"RAW_SECRET"}`), nil
				}))
				w, err := failoverDispatch(d, context.Background(), false)
				if err == nil || calls != 2 || w.Code != tc.want || !strings.Contains(w.Body.String(), tc.wantErr) {
					t.Fatalf("final terminal: status=%d calls=%d err=%v body=%q", w.Code, calls, err, w.Body.String())
				}
				if got := w.Header().Get("Retry-After"); got != "" {
					t.Fatalf("previous 429 Retry-After leaked into final %d: %q", tc.status, got)
				}
			})
		}
	})

	t.Run("capacity_exit_drops_previous_header", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(130000, 0)}
		var filled bool
		var d *Dispatcher
		d, _ = failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			if !filled {
				fillOwnedHealthCapacity(t, d, clock)
				filled = true
			}
			resp := hotResponse(429, `{}`)
			resp.Header.Set("Retry-After", "300")
			return resp, nil
		}), func(s *seams) { s.now = clock.now })
		w, err := failoverDispatch(d, context.Background(), false)
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "internal_error" || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("capacity exit: status=%d err=%#v", w.Code, err)
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Fatalf("capacity exit kept the previous 429 Retry-After: %q", got)
		}
	})

	t.Run("drain_exit_drops_previous_header", func(t *testing.T) {
		var draining atomic.Bool
		calls := 0
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			draining.Store(true)
			resp := hotResponse(429, `{}`)
			resp.Header.Set("Retry-After", "300")
			return resp, nil
		}))
		d.draining = draining.Load
		w, err := failoverDispatch(d, context.Background(), false)
		var appErr *Error
		if calls != 1 || !errors.As(err, &appErr) || appErr.Code != "router_draining" || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("drain exit: calls=%d status=%d err=%#v", calls, w.Code, err)
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Fatalf("drain exit kept the previous 429 Retry-After: %q", got)
		}
	})

	t.Run("deadline_exit_drops_previous_header", func(t *testing.T) {
		calls := 0
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			time.Sleep(200 * time.Millisecond)
			resp := hotResponse(429, `{}`)
			resp.Header.Set("Retry-After", "300")
			return resp, nil
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		w, err := failoverDispatch(d, ctx, false)
		if calls != 1 || err == nil || w.Code != http.StatusGatewayTimeout {
			t.Fatalf("deadline exit: calls=%d status=%d err=%v", calls, w.Code, err)
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Fatalf("deadline exit kept the previous 429 Retry-After: %q", got)
		}
	})

	t.Run("real_429_terminal_keeps_latest_valid_header", func(t *testing.T) {
		calls := 0
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			resp := hotResponse(429, `{}`)
			if calls == 1 {
				resp.Header.Set("Retry-After", "7")
			} else {
				resp.Header.Set("Retry-After", "600")
			}
			return resp, nil
		}))
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || calls != 2 || w.Code != http.StatusTooManyRequests {
			t.Fatalf("429 terminal: calls=%d status=%d err=%v", calls, w.Code, err)
		}
		if got := w.Header().Get("Retry-After"); got != "600" {
			t.Fatalf("final real 429 lost its valid Retry-After: %q", got)
		}
	})

	t.Run("later_cooling_skip_keeps_real_429_suggestion", func(t *testing.T) {
		model := "large"
		calls := 0
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			resp := hotResponse(429, `{}`)
			resp.Header.Set("Retry-After", "42")
			return resp, nil
		}))
		for _, provider := range []string{"b", "c"} {
			id := fakeHealthIdentity(t, d, provider, model, "KEY_"+provider)
			d.health.Begin(id).Finish(testRateLimitResult("60"))
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || calls != 1 || w.Code != http.StatusTooManyRequests {
			t.Fatalf("real 429 then skips: calls=%d status=%d err=%v", calls, w.Code, err)
		}
		if got := w.Header().Get("Retry-After"); got != "42" {
			t.Fatalf("skip after real 429 lost the suggestion: %q", got)
		}
	})
}

// TestFailurePolicyHTTPMatrix fixes the observable v2 HTTP decision table. The
// expected dispatch counts are literal per row; they are not derived from the
// production classifier or health predicate.
func TestFailurePolicyOwnerHeldKeyRotation(t *testing.T) {
	clock := &policyClock{at: time.Unix(140000, 0)}
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	model := fakeRouteModel(t, d, "fake")
	old := fakeHealthIdentity(t, d, "fake", model, "C1_FAKE_SECRET")
	d.health.Begin(old).Finish(testUnknown402Result())
	clock.advance(time.Second)
	d.health.Begin(old).Finish(testUnknown402Result())
	clock.advance(61 * time.Second)
	held, gate := d.health.Reserve(old, d.health.NextIdentityObservation())
	if gate.State != health.GateAllowed || held == nil {
		t.Fatalf("holding owner fixture: %+v", gate)
	}
	// A real rotated credential read observes the new digest while the old
	// ticket still owns its recovery slot.
	rotated := fakeHealthIdentity(t, d, "fake", model, "C1_ROTATED_SECRET")
	if claim := d.health.ObserveIdentityAt(rotated, d.health.NextIdentityObservation()); claim == nil {
		t.Fatal("rotated credential was not observed")
	}
	if state := d.health.State(old); state.State != "unknown" || state.RetryAt != nil || state.Status != nil || state.Requests != 0 {
		t.Fatalf("retired credential was projected: %+v", state)
	}
	if ticket, gate := d.health.Reserve(old, d.health.NextIdentityObservation()); ticket != nil || gate.State != health.GateBusy {
		t.Fatalf("retired owned slot was reused: %+v", gate)
	}

	// The old ticket cannot finish into the new generation, and the first
	// genuine 402 of the new generation only records the first failure.
	held.Progress()
	held.Finish(testUnknown402Result())
	fresh := d.health.ObserveIdentityAt(old, d.health.NextIdentityObservation())
	if fresh == nil {
		t.Fatal("current credential was not re-observed after the owner exited")
	}
	first := d.health.BeginObserved(fresh)
	if first == nil {
		t.Fatal("current credential could not begin")
	}
	first.Finish(testUnknown402Result())
	held.Finish(testUnknown402Result())
	if state := d.health.State(old); state.State != "unknown" || state.RetryAt != nil || state.Requests != 1 || state.Status == nil || *state.Status != 402 {
		t.Fatalf("old ticket or resumed history affected the new credential: %+v", state)
	}
	// Same-key concurrency stays valid; only a digest change retires a slot.
	c1 := d.health.ObserveIdentityAt(old, d.health.NextIdentityObservation())
	c2 := d.health.ObserveIdentityAt(old, d.health.NextIdentityObservation())
	if c1 == nil || c2 == nil || d.health.BeginObserved(c1) == nil || d.health.BeginObserved(c2) == nil {
		t.Fatal("same-key concurrency was serialized by rotation fencing")
	}
}

func TestFailurePolicyHTTPMatrix(t *testing.T) {
	contextBody := `{"error":{"code":"context_length_exceeded","message":"SYNTHETIC_PRIVATE"}}`
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		enabled     int
		defaultOnly int
	}{
		{"unknown_401", 401, `{"error":"RAW_SECRET"}`, 2, 1},
		{"unknown_402", 402, `{"error":"RAW_SECRET"}`, 2, 1},
		{"unknown_403", 403, `{"error":"RAW_SECRET"}`, 2, 1},
		{"unknown_404", 404, `{"error":"RAW_SECRET"}`, 2, 1},
		{"temporary_408", 408, `{"error":"RAW_SECRET"}`, 2, 1},
		{"rate_limit_429", 429, `{"error":"RAW_SECRET"}`, 2, 1},
		{"temporary_500", 500, `{"error":"RAW_SECRET"}`, 2, 1},
		{"temporary_501", 501, `{"error":"RAW_SECRET"}`, 2, 1},
		{"temporary_529", 529, `{"error":"RAW_SECRET"}`, 2, 1},
		{"temporary_599", 599, `{"error":"RAW_SECRET"}`, 2, 1},
		{"ordinary_400", 400, `{"error":"RAW_SECRET"}`, 2, 1},
		{"ordinary_422", 422, `{"error":"RAW_SECRET"}`, 1, 1},
		{"broken_json_400", 400, `{"error":`, 2, 1},
		{"context_400", 400, contextBody, 1, 1},
		{"content_policy_400", 400, `{"error":{"code":"content_policy_violation","message":"RAW_SECRET"}}`, 1, 1},
		{"unknown_field_400", 400, `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`, 1, 1},
		{"broken_json_402", 402, `{"error":`, 2, 1},
		{"broken_json_500", 500, `{"error":`, 2, 1},
		{"context_402", 402, contextBody, 1, 1},
		{"context_503", 503, contextBody, 1, 1},
	} {
		for _, enabled := range []bool{true, false} {
			want := tc.defaultOnly
			if enabled {
				want = tc.enabled
			}
			t.Run(fmt.Sprintf("%s/enabled_%t", tc.name, enabled), func(t *testing.T) {
				calls := 0
				d, _ := failoverDispatcher(t, enabled, roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return hotResponse(tc.status, tc.body), nil
				}))
				w, err := failoverDispatch(d, context.Background(), false)
				if calls != want {
					t.Fatalf("HTTP %d enabled=%t: dispatches=%d, want %d (status=%d error=%v)", tc.status, enabled, calls, want, w.Code, err)
				}
				if err == nil {
					t.Fatal("rejected response reported success")
				}
				if strings.Contains(w.Body.String(), "RAW_SECRET") || strings.Contains(w.Body.String(), "SYNTHETIC_PRIVATE") {
					t.Fatal("raw upstream body leaked")
				}
				if d.runtime.InflightRequestsLocked() != 0 {
					t.Fatal("logical request counter leaked")
				}
			})
		}
	}
}

func testUnknown402Result() health.Result {
	return health.Result{
		Status: 402,
		Failure: upstream.Failure{
			Class:       upstream.FailureUnknown402,
			Evidence:    upstream.EvidenceHTTPStatus,
			Scope:       upstream.ScopeCandidate,
			Penalty:     upstream.PenaltyC60,
			CanFallback: true,
		},
	}
}

func fakeHealthIdentity(t *testing.T, d *Dispatcher, provider, model, key string) health.Identity {
	t.Helper()
	p, ok := d.runtime.Load().Graph().Provider(provider)
	if !ok {
		t.Fatalf("missing provider %s", provider)
	}
	return d.health.Identity(providerHealthConfig(p), p.ID, model, key)
}

func fakeRouteModel(t *testing.T, d *Dispatcher, provider string) string {
	t.Helper()
	route, err := d.runtime.Load().Graph().Route("build", provider)
	if err != nil {
		t.Fatal(err)
	}
	return route.ModelID
}

func parseSkips(t *testing.T, raw string) []store.FailoverSkip {
	t.Helper()
	var skips []store.FailoverSkip
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &skips); err != nil {
		t.Fatal(err)
	}
	return skips
}

func TestFailurePolicy402RecoveryFlow(t *testing.T) {
	clock := &policyClock{at: time.Unix(20000, 0)}
	var mu sync.Mutex
	recovered := false
	fakeCalls := 0
	dispatches := map[string]int{}
	d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		dispatches[r.URL.Host]++
		if r.URL.Host == "b.invalid" {
			return hotResponse(200, hotOK), nil
		}
		fakeCalls++
		if recovered {
			return hotResponse(200, hotOK), nil
		}
		return hotResponse(402, `{"error":"RAW_SECRET"}`), nil
	}), func(s *seams) { s.now = clock.now })
	before, _ := d.router.CurrentSelection("build")
	model := fakeRouteModel(t, d, "fake")
	id := fakeHealthIdentity(t, d, "fake", model, "C1_FAKE_SECRET")

	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != 200 || dispatches["b.invalid"] != 1 {
		t.Fatalf("first 402 fallback: status=%d err=%v dispatches=%v", w.Code, err, dispatches)
	}
	if state := d.health.State(id); state.State != "unknown" || state.RetryAt != nil {
		t.Fatalf("first unknown 402 cooled: %+v", state)
	}
	waitCompletionIdle(t, d.queue)

	w, err = failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != 200 || dispatches["b.invalid"] != 2 {
		t.Fatalf("second 402 fallback: status=%d err=%v dispatches=%v", w.Code, err, dispatches)
	}
	if state := d.health.State(id); state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("second 402 did not cool: %+v", state)
	}
	waitCompletionIdle(t, d.queue)

	fakeBefore := fakeCalls
	w, err = failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != 200 || fakeCalls != fakeBefore {
		t.Fatalf("cooling first candidate was probed: status=%d err=%v fake=%d/%d", w.Code, err, fakeCalls, fakeBefore)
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

	clock.advance(61 * time.Second)
	mu.Lock()
	recovered = true
	mu.Unlock()
	w, err = failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != 200 || dispatches["b.invalid"] != 3 {
		t.Fatalf("expired candidate did not recover in place: status=%d err=%v dispatches=%v", w.Code, err, dispatches)
	}
	if state := d.health.State(id); state.State != "healthy" {
		t.Fatalf("verified recovery did not clear failure: %+v", state)
	}
	after, _ := d.router.CurrentSelection("build")
	if before != after {
		t.Fatal("health recovery changed the global selection")
	}

	disabledCalls := 0
	d2, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		disabledCalls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	coldModel := fakeRouteModel(t, d2, "fake")
	coldID := fakeHealthIdentity(t, d2, "fake", coldModel, "C1_FAKE_SECRET")
	d2.health.Begin(coldID).Finish(testRateLimitResult("300"))
	if _, err := failoverDispatch(d2, context.Background(), false); err != nil || disabledCalls != 1 {
		t.Fatalf("disabled policy did not single-send even with cold health: calls=%d err=%v", disabledCalls, err)
	}
}

func TestFailurePolicyLastRealFailureWinsSkips(t *testing.T) {
	clock := &policyClock{at: time.Unix(30000, 0)}
	model := "large"
	d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:12345" {
			t.Fatalf("skipped candidate was dispatched: %s", r.URL.Host)
		}
		return hotResponse(402, `{"error":"RAW_SECRET"}`), nil
	}), func(s *seams) { s.now = clock.now })
	for _, provider := range []string{"b", "c"} {
		id := fakeHealthIdentity(t, d, provider, model, "KEY_"+provider)
		d.health.Begin(id).Finish(testRateLimitResult("60"))
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != 402 || !strings.Contains(w.Body.String(), "HTTP 402") || strings.Contains(w.Body.String(), "RAW_SECRET") {
		t.Fatalf("last real failure lost: status=%d body=%q err=%v", w.Code, w.Body.String(), err)
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 2 || skips[0].RetryAtMS == nil || skips[1].RetryAtMS == nil {
		t.Fatalf("cooling skips missing deadlines: %+v", skips)
	}
	if row.Request.AttemptCount != 1 {
		t.Fatalf("skips consumed attempts: %d", row.Request.AttemptCount)
	}

	// A busy owner is persisted as cooling_skip with a null retry_at.
	busyClock := &policyClock{at: time.Unix(40000, 0)}
	busy, busyStore := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:12345" {
			t.Fatalf("busy candidate was dispatched: %s", r.URL.Host)
		}
		return hotResponse(402, `{"error":"RAW_SECRET"}`), nil
	}), func(s *seams) { s.now = busyClock.now })
	var held []*health.Ticket
	for _, provider := range []string{"b", "c"} {
		id := fakeHealthIdentity(t, busy, provider, model, "KEY_"+provider)
		busy.health.Begin(id).Finish(testUnknown402Result())
		busy.health.Begin(id).Finish(testUnknown402Result())
	}
	busyClock.advance(61 * time.Second)
	for _, provider := range []string{"b", "c"} {
		id := fakeHealthIdentity(t, busy, provider, model, "KEY_"+provider)
		ticket, gate := busy.health.Reserve(id, busy.health.NextIdentityObservation())
		if gate.State != health.GateAllowed {
			t.Fatalf("reserve busy fixture: %+v", gate)
		}
		held = append(held, ticket)
	}
	t.Cleanup(func() {
		for _, ticket := range held {
			ticket.Release()
		}
	})
	w, err = failoverDispatch(busy, context.Background(), false)
	if err == nil || w.Code != 402 {
		t.Fatalf("busy skip overrode real failure: status=%d err=%v", w.Code, err)
	}
	busyRow, readErr := busyStore.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	busySkips := parseSkips(t, busyRow.Request.FailoverSkips)
	if len(busySkips) != 2 || busySkips[0].RetryAtMS != nil || busySkips[1].RetryAtMS != nil {
		t.Fatalf("busy skip deadline was not null: %+v", busySkips)
	}
}

func TestRecoveryBusySkipAndRetryAfter(t *testing.T) {
	model := "large"
	t.Run("pure_cooling_uses_earliest_candidate_max", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(50000, 0)}
		calls := 0
		d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}), func(s *seams) { s.now = clock.now })
		for provider, raw := range map[string]string{"fake": "10", "b": "40", "c": "20"} {
			id := fakeHealthIdentity(t, d, provider, model, map[string]string{"fake": "C1_FAKE_SECRET", "b": "KEY_b", "c": "KEY_c"}[provider])
			d.health.Begin(id).Finish(testRateLimitResult(raw))
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != 503 || w.Header().Get("Retry-After") != "10" || calls != 0 {
			t.Fatalf("pure cooling: status=%d retry=%q calls=%d err=%v", w.Code, w.Header().Get("Retry-After"), calls, err)
		}
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 0 || row.Request.FailoverState != "all_cooling" {
			t.Fatalf("all-cooling persistence: %+v %v", row.Request, readErr)
		}
	})

	t.Run("busy_candidate_suggests_one_second", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(60000, 0)}
		calls := 0
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}), func(s *seams) { s.now = clock.now })
		fake := fakeHealthIdentity(t, d, "fake", model, "C1_FAKE_SECRET")
		d.health.Begin(fake).Finish(testRateLimitResult("300"))
		c := fakeHealthIdentity(t, d, "c", model, "KEY_c")
		d.health.Begin(c).Finish(testRateLimitResult("100"))
		b := fakeHealthIdentity(t, d, "b", model, "KEY_b")
		d.health.Begin(b).Finish(testUnknown402Result())
		clock.advance(time.Second)
		d.health.Begin(b).Finish(testUnknown402Result())
		clock.advance(61 * time.Second)
		ticket, gate := d.health.Reserve(b, d.health.NextIdentityObservation())
		if gate.State != health.GateAllowed {
			t.Fatalf("busy fixture reserve: %+v", gate)
		}
		t.Cleanup(ticket.Release)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != 503 || w.Header().Get("Retry-After") != "1" || calls != 0 {
			t.Fatalf("busy cooling: status=%d retry=%q calls=%d err=%v", w.Code, w.Header().Get("Retry-After"), calls, err)
		}
	})
}

func fillOwnedHealthCapacity(t *testing.T, d *Dispatcher, clock *policyClock) {
	t.Helper()
	// 4095 candidate slots plus one shared credential slot fill the real 4096
	// budget. Every candidate slot is an active recovery owner.
	const models = 4095
	tickets := make([]*health.Ticket, 0, models)
	for i := 0; i < models; i++ {
		id := fakeHealthIdentity(t, d, "fake", fmt.Sprintf("capacity-%04d", i), "capacity-key")
		d.health.Begin(id).Finish(testUnknown402Result())
		d.health.Begin(id).Finish(testUnknown402Result())
	}
	clock.advance(61 * time.Second)
	for i := 0; i < models; i++ {
		id := fakeHealthIdentity(t, d, "fake", fmt.Sprintf("capacity-%04d", i), "capacity-key")
		ticket, gate := d.health.Reserve(id, d.health.NextIdentityObservation())
		if gate.State != health.GateAllowed || ticket == nil {
			t.Fatalf("capacity fixture reserve %d: %+v", i, gate)
		}
		tickets = append(tickets, ticket)
	}
	t.Cleanup(func() {
		for _, ticket := range tickets {
			ticket.Release()
		}
	})
}

func TestRecoveryCapacityFailsClosedForAttemptPath(t *testing.T) {
	clock := &policyClock{at: time.Unix(70000, 0)}
	calls := 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	fillOwnedHealthCapacity(t, d, clock)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != 503 || calls != 0 {
		t.Fatalf("enabled capacity: status=%d calls=%d err=%v", w.Code, calls, err)
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "internal_error" {
		t.Fatalf("capacity error code: %#v", err)
	}
	if !strings.Contains(w.Body.String(), healthRecoveryUnavailableMessage) || strings.Contains(w.Body.String(), "upstream") {
		t.Fatalf("capacity message: %q", w.Body.String())
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 0 {
		t.Fatalf("capacity persisted dispatch: %+v %v", row.Request, readErr)
	}

	// Version 5 routes always use the attempt path, even with attempts=1. The
	// health-capacity resource gate remains a local safety exit and never
	// triggers a passive no-gate send.
	disabledClock := &policyClock{at: time.Unix(80000, 0)}
	disabledCalls := 0
	disabled, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		disabledCalls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = disabledClock.now })
	fillOwnedHealthCapacity(t, disabled, disabledClock)
	w, err = failoverDispatch(disabled, context.Background(), false)
	if !errors.As(err, &appErr) || appErr.Code != "internal_error" || w.Code != http.StatusServiceUnavailable || disabledCalls != 0 {
		t.Fatalf("single-attempt capacity did not fail closed: status=%d calls=%d err=%#v", w.Code, disabledCalls, err)
	}
	if state := disabled.health.State(fakeHealthIdentity(t, disabled, "fake", fakeRouteModel(t, disabled, "fake"), "C1_FAKE_SECRET")); state.State != "unknown" {
		t.Fatalf("failed capacity observation changed health: %+v", state)
	}
}

func TestFailurePolicyCapacityAfterRealHTTPUsesLocalResourceExit(t *testing.T) {
	clock := &policyClock{at: time.Unix(90000, 0)}
	var filled bool
	var d *Dispatcher
	var st *store.Store
	d, st = failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:12345" {
			t.Fatalf("unexpected backup dispatch: %s", r.URL.Host)
		}
		if !filled {
			// The first real rejection has already happened; exhaust the shared
			// recovery budget before the next candidate can reserve.
			fillOwnedHealthCapacity(t, d, clock)
			filled = true
		}
		return hotResponse(402, `{"error":"RAW_SECRET"}`), nil
	}), func(s *seams) { s.now = clock.now })
	w, err := failoverDispatch(d, context.Background(), false)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "internal_error" || appErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("capacity did not override the previous real HTTP rejection: status=%d body=%q err=%#v", w.Code, w.Body.String(), err)
	}
	if !strings.Contains(w.Body.String(), healthRecoveryUnavailableMessage) || strings.Contains(w.Body.String(), "HTTP 402") {
		t.Fatalf("capacity message was replaced by the previous HTTP status: %q", w.Body.String())
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(row.Attempts) != 1 || row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != 402 {
		t.Fatalf("previous attempt HTTP audit fact was lost: %+v", row.Attempts)
	}
}

func TestFailurePolicyLocalSafetyExitOverridesPreviousHTTP(t *testing.T) {
	for _, mode := range []string{"drain", "config"} {
		t.Run(mode, func(t *testing.T) {
			clock := &policyClock{at: time.Unix(100000, 0)}
			var d *Dispatcher
			var draining atomic.Bool
			var calls atomic.Int64
			var hostsMu sync.Mutex
			var hosts []string
			bodyClosed := make(chan struct{})
			bodyRelease := make(chan struct{})
			defer func() {
				select {
				case <-bodyRelease:
				default:
					close(bodyRelease)
				}
			}()
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				hostsMu.Lock()
				hosts = append(hosts, r.URL.Host)
				hostsMu.Unlock()
				if calls.Load() > 1 {
					return hotResponse(200, hotOK), nil
				}
				resp := hotResponse(402, "")
				resp.Body = &closeSignalBody{reader: strings.NewReader(`{"error":"temporary"}`), closed: bodyClosed, release: bodyRelease}
				return resp, nil
			})
			d, _ = failoverDispatcher(t, true, rt, func(s *seams) { s.now = clock.now })
			d.draining = draining.Load
			identity := seedCandidateAndCredentialRecovery(t, d, clock)
			first := httptest.NewRecorder()
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- policyDispatch(d, context.Background(), first, "safety-"+mode, false)
			}()
			select {
			case <-bodyClosed:
			case <-time.After(5 * time.Second):
				t.Fatal("safety-exit request did not complete its response read")
			}
			// ReadHTTPFailure has consumed the complete body and the attempt still
			// holds its recovery owners. Prove that before changing state.
			busy, gate := d.health.Reserve(identity, d.health.NextIdentityObservation())
			if gate.State != health.GateBusy || busy != nil {
				t.Fatalf("safety-exit request did not hold the recovery owners: %+v", gate)
			}
			if mode == "drain" {
				draining.Store(true)
			} else {
				doc, e := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
				if e != nil {
					t.Fatal(e)
				}
				// A link deletion/recreation replaces the admission cell. A
				// provider or model edit alone no longer revokes an in-flight
				// frozen request in version 5.
				links := doc.Links
				doc.Links = []credentials.RouterLink{}
				if _, e = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); e != nil {
					t.Fatal(e)
				}
				doc.Links = links
				if _, e = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); e != nil {
					t.Fatal(e)
				}
			}
			close(bodyRelease)
			err := waitDone(t, firstDone)
			want := "router_draining"
			if mode == "config" {
				want = "config_changed"
			}
			var appErr *Error
			if calls.Load() != 1 || !errors.As(err, &appErr) || appErr.Code != want || first.Code != http.StatusServiceUnavailable {
				t.Fatalf("local safety exit did not override the previous HTTP response: calls=%d status=%d err=%#v", calls.Load(), first.Code, err)
			}
			if mode == "drain" {
				draining.Store(false)
			}
			requireOriginalRecoveryScopes(t, d, clock, identity)
			if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-"+mode, false); err != nil {
				t.Fatalf("%s local exit retained a recovery owner: %v", mode, err)
			}
			hostsMu.Lock()
			lastHost := hosts[len(hosts)-1]
			hostsMu.Unlock()
			if calls.Load() != 2 {
				t.Fatalf("%s local exit retained a recovery owner: calls=%d", mode, calls.Load())
			}
			if wantHost := primaryProviderHost(t, d, "fake"); lastHost != wantHost {
				t.Fatalf("%s local exit leaked the recovery owner to backup %s, want original %s", mode, lastHost, wantHost)
			}
		})
	}
}

func TestHealthConfigSyncBeforeOrderCapture(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled_%t", enabled), func(t *testing.T) {
			clock := &policyClock{at: time.Unix(110000, 0)}
			calls := 0
			d, _ := failoverDispatcher(t, enabled, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return hotResponse(200, hotOK), nil
			}), func(s *seams) { s.now = clock.now })
			doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
			if err != nil {
				t.Fatal(err)
			}
			doc.Providers[0].Name = "Fake renamed"
			if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
				t.Fatal(err)
			}
			// Deliberately do not call syncHealthConfig: production must sync the
			// current generation before the request captures its read order.
			w, err := failoverDispatch(d, context.Background(), false)
			if err != nil || w.Code != 200 || calls != 1 {
				t.Fatalf("first read against a published config: status=%d calls=%d err=%v", w.Code, calls, err)
			}
			p, ok := d.runtime.Load().Graph().Provider("fake")
			if !ok {
				t.Fatal("missing provider")
			}
			id := d.health.Identity(providerHealthConfig(p), p.ID, "large", "C1_FAKE_SECRET")
			if state := d.health.State(id); state.Requests != 1 {
				t.Fatalf("current-config observation was rejected as stale: %+v", state)
			}
		})
	}
}

func TestFinishHealthLocalExitsDoNotPenalizeOrClear(t *testing.T) {
	clock := &policyClock{at: time.Unix(120000, 0)}
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("health mapping test contacted upstream")
		return nil, nil
	}), func(s *seams) { s.now = clock.now })
	id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
	seed := d.health.Begin(id)
	seed.Finish(testRateLimitResult("10"))
	state := d.health.State(id)
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("seed cooling: %+v", state)
	}
	until := *state.RetryAt
	failure := testRateLimitResult("300").Failure
	for _, tc := range []struct {
		name   string
		result gateway.RelayResult
	}{
		{"timeout_after_full_http", gateway.RelayResult{UpstreamStatus: 429, DownstreamStatus: http.StatusGatewayTimeout, TerminalState: gateway.TerminalFailed, ErrorCode: gateway.CodeUpstreamTimeout, Failure: failure}},
		{"read_failure", gateway.RelayResult{UpstreamStatus: 429, DownstreamStatus: http.StatusBadGateway, TerminalState: gateway.TerminalFailed, ErrorCode: gateway.CodeUpstreamReadFailed, Failure: failure}},
		{"write_failure_after_classified_envelope", gateway.RelayResult{UpstreamStatus: 200, CommitState: gateway.CommitYes, TerminalState: gateway.TerminalFailed, ErrorCode: gateway.CodeDownstreamWriteFailed, Failure: failure}},
		{"local_prepare", gateway.RelayResult{CommitState: gateway.CommitNo, DownstreamStatus: http.StatusInternalServerError, TerminalState: gateway.TerminalFailed, ErrorCode: "internal_error", Failure: failure}},
	} {
		ticket := d.health.Begin(id)
		finishHealth(ticket, tc.result, "300", "", "", false)
		state := d.health.State(id)
		if state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != until {
			t.Fatalf("%s changed a neutral exit's penalty: %+v, want until %s", tc.name, state, until)
		}
	}
}

func TestCanFallbackRequiresUncommitted(t *testing.T) {
	failure := testUnknown402Result().Failure
	gate := gateway.NewCommitGate()
	if !canFallback(failure, gate, nil) {
		t.Fatal("uncommitted eligible failure could not fall back")
	}
	if !gate.TryCommit() {
		t.Fatal("commit")
	}
	if canFallback(failure, gate, nil) {
		t.Fatal("committed response was replayable")
	}
}
