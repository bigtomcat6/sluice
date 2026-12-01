package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// failoverDispatcher keeps the historical enabled/disabled fixture shape while
// exercising the version 5 attempt path: enabled means two attempts, disabled
// means the route's one permitted send.
func failoverDispatcher(t *testing.T, enabled bool, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	attempts := 1
	if enabled {
		attempts = 2
	}
	return attemptDispatcher(t, attempts, rt, options...)
}

func attemptDispatcher(t *testing.T, attempts int, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	return attemptDispatcherWithProviders(t, attempts, []string{"b", "c"}, rt, options...)
}

func attemptDispatcherWithProviders(t *testing.T, attempts int, extras []string, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	plan := append([]string{"fake"}, extras...)
	return attemptDispatcherWithPlan(t, attempts, extras, plan, rt, options...)
}

// attemptDispatcherWithPlan adds providers for extras and builds the route from
// plan. The initial selection stays "fake", so a plan can omit it and still
// freeze it as the start point (the 17-candidate skip-limit case).
func attemptDispatcherWithPlan(t *testing.T, attempts int, extras, plan []string, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	var sequence atomic.Int64
	d, runtime, _, path, p := c2MutationCompositionFull(t, func(s *seams) {
		s.roundTrip = rt
		s.newRequestID = func() (string, error) { return fmt.Sprintf("%032x", sequence.Add(1)), nil }
		for _, option := range options {
			option(s)
		}
	})
	doc, e := credentials.ReadRouter(path)
	if e != nil {
		t.Fatal(e)
	}
	original := doc.Providers[0]
	route := make([]routepolicy.Card, 0, len(plan))
	for _, id := range plan {
		route = append(route, routepolicy.Card{Provider: id})
	}
	for _, id := range extras {
		provider := original
		provider.ID = id
		provider.BaseURL = "https://" + id + ".invalid/v1"
		provider.Auth = credentials.RouterAuth{Type: "api", Key: "KEY_" + id}
		provider.Models = append([]credentials.RouterProviderModel{}, original.Models...)
		for i := range provider.Models {
			provider.Models[i].Upstream = id + "/" + provider.Models[i].Model
		}
		doc.Providers = append(doc.Providers, provider)
	}
	doc.Links[0].Route = route
	doc.Links[0].Attempts = attempts
	doc.Links[0].Providers = nil
	doc.Links[0].Failover = nil
	if _, e = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); e != nil {
		t.Fatal(e)
	}
	d.syncHealthConfig()
	return d, p.store
}

func coolingProvider(t *testing.T, d *Dispatcher, provider, model, key, retryAfter string) {
	t.Helper()
	id := fakeHealthIdentity(t, d, provider, model, key)
	d.health.Begin(id).Finish(testRateLimitResult(retryAfter))
}

func providerKey(provider string) string {
	if provider == "fake" {
		return "C1_FAKE_SECRET"
	}
	return "KEY_" + provider
}
func failoverDispatch(d *Dispatcher, ctx context.Context, stream bool) (*httptest.ResponseRecorder, error) {
	return failoverDispatchSession(d, ctx, stream, "synthetic-failover-session")
}

func failoverDispatchSession(d *Dispatcher, ctx context.Context, stream bool, session string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	raw := json.RawMessage(fmt.Sprintf(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"}],"stream":%t}`, stream))
	e := d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{session}}, raw)
	return w, e
}

func TestAttemptsLimitOneToFour(t *testing.T) {
	for _, attempts := range []int{1, 2, 3, 4} {
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			hosts := map[string]int{}
			d, st := attemptDispatcherWithProviders(t, attempts, []string{"b", "c", "d"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hosts[r.URL.Host]++
				return hotResponse(503, `{}`), nil
			}))
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != http.StatusBadGateway {
				t.Fatalf("terminal: status=%d err=%v", w.Code, err)
			}
			total := 0
			for _, count := range hosts {
				total += count
			}
			if total != attempts {
				t.Fatalf("real sends=%d, want %d (%v)", total, attempts, hosts)
			}
			if len(hosts) != attempts {
				t.Fatalf("repeated provider send: %v", hosts)
			}
			row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
			if readErr != nil || row.Request.AttemptCount != int64(attempts) || len(row.Attempts) != attempts {
				t.Fatalf("attempt metadata: count=%d rows=%d err=%v", row.Request.AttemptCount, len(row.Attempts), readErr)
			}
		})
	}
}

func TestCoolingSkippedWithoutCountingEvenWhenNIsOne(t *testing.T) {
	clock := &policyClock{at: time.Unix(160000, 0)}
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer KEY_b" {
			t.Fatalf("cooling start provider was probed: %s", r.Header.Get("Authorization"))
		}
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	coolingProvider(t, d, "fake", "large", "C1_FAKE_SECRET", "60")
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("partial skip: status=%d calls=%d err=%v", w.Code, calls, err)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 1 || len(row.Attempts) != 1 {
		t.Fatalf("attempt metadata: %+v %v", row.Request, readErr)
	}
	if row.Attempts[0].Provider != "b" || row.Attempts[0].Reason != "cooling_skip" {
		t.Fatalf("actual attempt: %+v", row.Attempts[0])
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].RetryAtMS == nil {
		t.Fatalf("partial skip records: %+v", skips)
	}
}

func TestSkipLimitReturnsAllCooling503(t *testing.T) {
	clock := &policyClock{at: time.Unix(170000, 0)}
	extras := make([]string, 0, 16)
	for i := 1; i <= 16; i++ {
		extras = append(extras, fmt.Sprintf("x%02d", i))
	}
	calls := 0
	d, st := attemptDispatcherWithPlan(t, 2, extras, extras, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	for _, provider := range append([]string{"fake"}, extras...) {
		coolingProvider(t, d, provider, "large", providerKey(provider), "60")
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "60" || calls != 0 {
		t.Fatalf("all cooling: status=%d retry=%q calls=%d err=%v", w.Code, w.Header().Get("Retry-After"), calls, err)
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 0 || row.Request.FailoverState != "all_cooling" {
		t.Fatalf("all-cooling metadata: %+v %v", row.Request, readErr)
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 16 {
		t.Fatalf("skip cap: %d", len(skips))
	}
	for _, skip := range skips {
		if skip.RetryAtMS == nil || skip.Reason != "cooling_skip" {
			t.Fatalf("skip row: %+v", skip)
		}
	}
}

func TestUnlimitedAttemptsScansPastFullSkipTrace(t *testing.T) {
	clock := &policyClock{at: time.Unix(170000, 0)}
	providers := make([]string, 16)
	for i := range providers {
		providers[i] = fmt.Sprintf("x%02d", i+1)
	}
	var sends []string
	d, st := attemptDispatcherWithPlan(t, routepolicy.UnlimitedAttempts, providers, providers, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends = append(sends, r.URL.Host)
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	// Pin the extra (out-of-plan) start target so the frozen plan has 17
	// candidates. The first 16 fill the durable trace; x16 remains eligible.
	if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range append([]string{"fake"}, providers[:15]...) {
		coolingProvider(t, d, id, "large", providerKey(id), "60")
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || len(sends) != 1 || sends[0] != "x16.invalid" {
		t.Fatalf("status=%d sends=%v err=%v", w.Code, sends, err)
	}
	row, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(parseSkips(t, row.Request.FailoverSkips)) != store.MaxFailoverSkips {
		t.Fatalf("skip trace: %s, err=%v", row.Request.FailoverSkips, err)
	}
}

func TestNIsOneAllCoolingSendsStartPointOnce(t *testing.T) {
	t.Run("pure_cooling", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(180000, 0)}
		calls := 0
		d, st := attemptDispatcher(t, 1, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "127.0.0.1:12345" {
				t.Fatalf("start point bypassed to %s", r.URL.Host)
			}
			return hotResponse(200, hotOK), nil
		}), func(s *seams) { s.now = clock.now })
		for _, provider := range []string{"fake", "b", "c"} {
			coolingProvider(t, d, provider, "large", providerKey(provider), "300")
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("N=1 all cooling: status=%d calls=%d err=%v", w.Code, calls, err)
		}
		waitCompletionIdle(t, d.queue)
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Request.FailoverSkips != "" {
			t.Fatalf("N=1 metadata: %+v attempts=%d err=%v", row.Request, len(row.Attempts), readErr)
		}
		if row.Attempts[0].Provider != "fake" || row.Attempts[0].Reason != "initial" {
			t.Fatalf("N=1 actual attempt: %+v", row.Attempts[0])
		}
		id := fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET")
		ticket, gate := d.health.Reserve(id, d.health.NextIdentityObservation())
		if gate.State == health.GateBusy {
			t.Fatal("N=1 bypass stole or retained a recovery owner")
		}
		if ticket != nil {
			ticket.Release()
		}
	})

	t.Run("recovery_busy", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(190000, 0)}
		calls := 0
		d, st := attemptDispatcher(t, 1, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "127.0.0.1:12345" {
				t.Fatalf("start point bypassed to %s", r.URL.Host)
			}
			return hotResponse(200, hotOK), nil
		}), func(s *seams) { s.now = clock.now })
		fake := fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET")
		d.health.Begin(fake).Finish(testUnknown402Result())
		clock.advance(time.Second)
		d.health.Begin(fake).Finish(testUnknown402Result())
		clock.advance(61 * time.Second)
		held, gate := d.health.Reserve(fake, d.health.NextIdentityObservation())
		if gate.State != health.GateAllowed || held == nil {
			t.Fatalf("busy fixture: %+v", gate)
		}
		t.Cleanup(held.Release)
		for _, provider := range []string{"b", "c"} {
			coolingProvider(t, d, provider, "large", providerKey(provider), "300")
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("N=1 busy bypass: status=%d calls=%d err=%v", w.Code, calls, err)
		}
		waitCompletionIdle(t, d.queue)
		if ticket, gate := d.health.Reserve(fake, d.health.NextIdentityObservation()); gate.State != health.GateBusy || ticket != nil {
			t.Fatalf("N=1 bypass released another owner: %+v", gate)
		}
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 1 || row.Request.FailoverSkips != "" {
			t.Fatalf("busy metadata: %+v %v", row.Request, readErr)
		}
	})

	t.Run("skip_limit_16", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(200000, 0)}
		extras := make([]string, 0, 16)
		for i := 1; i <= 16; i++ {
			extras = append(extras, fmt.Sprintf("y%02d", i))
		}
		calls := 0
		d, st := attemptDispatcherWithPlan(t, 1, extras, extras, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "127.0.0.1:12345" {
				t.Fatalf("start point bypassed to %s", r.URL.Host)
			}
			return hotResponse(200, hotOK), nil
		}), func(s *seams) { s.now = clock.now })
		if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
			t.Fatal(err)
		}
		for _, provider := range append([]string{"fake"}, extras...) {
			coolingProvider(t, d, provider, "large", providerKey(provider), "60")
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("N=1 16 skips: status=%d calls=%d err=%v", w.Code, calls, err)
		}
		waitCompletionIdle(t, d.queue)
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 1 || row.Request.FailoverSkips != "" {
			t.Fatalf("N=1 16-skip metadata: %+v %v", row.Request, readErr)
		}
	})

	t.Run("safe_upstream_result", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(210000, 0)}
		calls := 0
		d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(402, `{"error":"RAW_SECRET"}`), nil
		}), func(s *seams) { s.now = clock.now })
		for _, provider := range []string{"fake", "b", "c"} {
			coolingProvider(t, d, provider, "large", providerKey(provider), "300")
		}
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != 402 || calls != 1 {
			t.Fatalf("N=1 real result: status=%d calls=%d err=%v", w.Code, calls, err)
		}
		if !strings.Contains(w.Body.String(), "HTTP 402") || strings.Contains(w.Body.String(), "RAW_SECRET") {
			t.Fatalf("N=1 unsafe message: %q", w.Body.String())
		}
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 1 || row.Request.FailoverSkips != "" {
			t.Fatalf("N=1 real metadata: %+v %v", row.Request, readErr)
		}
	})
}

func TestNoSwitchOnCancelTransportOrCommitted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		rt     func(cancel context.CancelFunc, calls *atomic.Int64) http.RoundTripper
	}{
		{"transport", false, func(context.CancelFunc, *atomic.Int64) http.RoundTripper {
			return roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("synthetic transport")
			})
		}},
		{"cancel", false, func(cancel context.CancelFunc, _ *atomic.Int64) http.RoundTripper {
			return roundTripFunc(func(*http.Request) (*http.Response, error) {
				cancel()
				return nil, context.Canceled
			})
		}},
		{"committed_stream", true, func(context.CancelFunc, *atomic.Int64) http.RoundTripper {
			return roundTripFunc(func(*http.Request) (*http.Response, error) {
				resp := hotResponse(200, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: broken\n\n")
				resp.Header.Set("Content-Type", "text/event-stream")
				return resp, nil
			})
		}},
		{"http200_error", false, func(context.CancelFunc, *atomic.Int64) http.RoundTripper {
			return roundTripFunc(func(*http.Request) (*http.Response, error) {
				return hotResponse(200, `{"error":"synthetic"}`), nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rt := tc.rt(cancel, &calls)
			d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return rt.RoundTrip(r)
			}))
			w, err := failoverDispatch(d, ctx, tc.stream)
			if err == nil || calls.Load() != 1 || d.runtime.InflightRequestsLocked() != 0 {
				t.Fatalf("terminal replayed: status=%d calls=%d err=%v", w.Code, calls.Load(), err)
			}
		})
	}
}

func TestRecoveryNeverReplays(t *testing.T) {
	calls := 0
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}))
	id := strings.Repeat("e", 32)
	at := time.Now().UnixMilli()
	revision := d.runtime.Load().Revision()
	if err := st.StartTurn(context.Background(), store.TurnStartInput{
		RequestID:     id,
		Binding:       store.TurnBinding{SessionHash: strings.Repeat("d", 64), EndpointID: "build", ProviderID: "fake", ModelID: "large", CreatedAtMS: at, LastActivityAtMS: at},
		UpstreamModel: "vendor/large", ConfigRevision: revision, TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: at,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.StartAttempt(context.Background(), store.AttemptStart{RequestID: id, Number: 1, ProviderID: "fake", ModelID: "large", UpstreamModel: "vendor/large", ConfigRevision: revision, Reason: "initial", StartedAtMS: at}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, err := st.LoadTurnRequest(context.Background(), id)
	if err != nil || row.Status != "interrupted" {
		t.Fatalf("row=%+v err=%v", row, err)
	}
	attempts, err := st.ReadAttempts(context.Background(), id)
	if err != nil || len(attempts) != 1 || attempts[0].Status != "interrupted" || attempts[0].FinishedAtMS != nil {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
	if calls != 0 {
		t.Fatalf("recovery replayed %d network requests", calls)
	}
}

func TestAttemptsFollowFailureMatrix(t *testing.T) {
	t.Run("402_500_success_three_sends", func(t *testing.T) {
		var mu sync.Mutex
		var hosts []string
		d, st := attemptDispatcher(t, 3, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			hosts = append(hosts, r.URL.Host)
			mu.Unlock()
			switch r.URL.Host {
			case "127.0.0.1:12345":
				return hotResponse(402, `{}`), nil
			case "b.invalid":
				return hotResponse(500, `{}`), nil
			default:
				return hotResponse(200, hotOK), nil
			}
		}))
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("matrix success: status=%d err=%v", w.Code, err)
		}
		mu.Lock()
		got := append([]string(nil), hosts...)
		mu.Unlock()
		if len(got) != 3 || got[0] != "127.0.0.1:12345" || got[1] != "b.invalid" || got[2] != "c.invalid" {
			t.Fatalf("sends: %v", got)
		}
		waitCompletionIdle(t, d.queue)
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 3 || len(row.Attempts) != 3 || row.Request.EffectiveProvider == nil || *row.Request.EffectiveProvider != "c" {
			t.Fatalf("matrix metadata: %+v attempts=%d err=%v", row.Request, len(row.Attempts), readErr)
		}
	})

	t.Run("402_then_ordinary_400_switches_once", func(t *testing.T) {
		calls := 0
		d, st := attemptDispatcher(t, 3, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host == "127.0.0.1:12345" {
				return hotResponse(402, `{}`), nil
			}
			if r.URL.Host == "b.invalid" {
				return hotResponse(400, `{"error":"RAW_SECRET"}`), nil
			}
			return hotResponse(200, hotOK), nil
		}))
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK || calls != 3 {
			t.Fatalf("402 then ordinary 400: status=%d calls=%d err=%v body=%s", w.Code, calls, err, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "RAW_SECRET") {
			t.Fatal("raw body leaked")
		}
		row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
		if readErr != nil || row.Request.AttemptCount != 3 || len(row.Attempts) != 3 {
			t.Fatalf("402 then ordinary 400 metadata: %+v attempts=%d err=%v", row.Request, len(row.Attempts), readErr)
		}
	})
}

func TestRecoveryBusyIsSkippedWithoutCounting(t *testing.T) {
	clock := &policyClock{at: time.Unix(220000, 0)}
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var startOnce sync.Once
	var fakeCalls atomic.Int64
	var mu sync.Mutex
	var secondHosts []string
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			if fakeCalls.Add(1) == 1 {
				startOnce.Do(func() { close(firstStarted) })
				<-releaseFirst
			}
			return hotResponse(200, hotOK), nil
		}
		mu.Lock()
		secondHosts = append(secondHosts, r.URL.Host)
		mu.Unlock()
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	fake := fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET")
	d.health.Begin(fake).Finish(testUnknown402Result())
	clock.advance(time.Second)
	d.health.Begin(fake).Finish(testUnknown402Result())
	clock.advance(61 * time.Second)

	firstDone := make(chan struct {
		w   *httptest.ResponseRecorder
		err error
	}, 1)
	go func() {
		w, err := failoverDispatchSession(d, context.Background(), false, "busy-first")
		firstDone <- struct {
			w   *httptest.ResponseRecorder
			err error
		}{w, err}
	}()
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not hold the recovery owner")
	}

	second, err := failoverDispatchSession(d, context.Background(), false, "busy-second")
	if err != nil || second.Code != http.StatusOK {
		t.Fatalf("second request: status=%d err=%v", second.Code, err)
	}
	if ticket, gate := d.health.Reserve(fake, d.health.NextIdentityObservation()); gate.State != health.GateBusy || ticket != nil {
		t.Fatalf("second request did not leave the first owner in place: %+v", gate)
	}
	close(releaseFirst)
	select {
	case result := <-firstDone:
		if result.err != nil || result.w.Code != http.StatusOK {
			t.Fatalf("first request: status=%d err=%v", result.w.Code, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not finish")
	}

	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 2))
	if readErr != nil || row.Request.AttemptCount != 1 || len(row.Attempts) != 1 {
		t.Fatalf("second attempt metadata: %+v %v", row.Request, readErr)
	}
	if row.Attempts[0].Provider != "b" || row.Attempts[0].Reason != "cooling_skip" {
		t.Fatalf("second actual attempt: %+v", row.Attempts[0])
	}
	skips := parseSkips(t, row.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].RetryAtMS != nil {
		t.Fatalf("busy skip records: %+v", skips)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(secondHosts) != 1 || secondHosts[0] != "b.invalid" {
		t.Fatalf("second sends: %v", secondHosts)
	}
}
func TestFailover429ThenSuccessTwoCalls(t *testing.T) {
	calls := 0
	d, s := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(429, `{"error":"RAW_SECRET"}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer KEY_b" {
			t.Fatal("backup credential wrong")
		}
		return hotResponse(200, hotOK), nil
	}))
	before, _ := d.router.CurrentSelection("build")
	w, e := failoverDispatch(d, context.Background(), false)
	if e != nil || w.Code != 200 || calls != 2 {
		t.Fatal("two-call success", calls, e, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	r, e := s.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if e != nil || r.AttemptCount != 2 || r.EffectiveProvider == nil || *r.EffectiveProvider != "b" || r.ProviderID != "fake" || r.Status != "completed" {
		t.Fatal("terminal record", r, e)
	}
	after, _ := d.router.CurrentSelection("build")
	if before != after || d.runtime.InflightRequestsLocked() != 0 {
		t.Fatal("selection/count changed")
	}

	attempts, e := s.ReadAttempts(context.Background(), r.RequestID)
	if e != nil || len(attempts) != 2 || attempts[0].PromptTokens != nil || attempts[1].OutputTokens == nil {
		t.Fatal("attempt usage", attempts, e)
	}
	observedBool(t, attempts[0].DispatchStarted, true)
	observedBool(t, attempts[1].DispatchStarted, true)
	if r.DispatchStarted != nil {
		t.Fatal("parent summarized per-attempt evidence")
	}
}
func TestFailoverTransportErrorOneCallAndDefaultOff(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			calls := 0
			d, _ := failoverDispatcher(t, enabled, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("RAW_SECRET") }))
			w, e := failoverDispatch(d, context.Background(), false)
			if e == nil || calls != 1 || strings.Contains(w.Body.String(), "RAW_SECRET") {
				t.Fatal(calls, e)
			}
		})
	}
	calls := 0
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(429, `{}`), nil }))
	failoverDispatch(d, context.Background(), false)
	if calls != 1 {
		t.Fatal("disabled retried")
	}
}
func TestFailoverNoRetryAfterAnyCommitOr200Error(t *testing.T) {
	const (
		committedToolPrefix  = `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":"{\"ok\":"}}]}}]}` + "\n\n"
		conflictingToolFrame = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-private","type":"function","function":{"arguments":"true}"}}]}}]}` + "\n\n"
		streamSuccess        = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}]}` + "\n\n" + "data: [DONE]\n\n"
	)
	for _, tc := range []struct {
		name      string
		stream    bool
		wire      string
		wantShape *gateway.ChatShapeDiagnostic
	}{
		{"stream-frame", true, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: broken\n\n", nil},
		{"error-envelope", false, `{"error":"RAW_SECRET"}`, nil},
		{"committed-tool-id-conflict", true, committedToolPrefix + conflictingToolFrame + "data: [DONE]\n\n", &gateway.ChatShapeDiagnostic{Reason: "tool_identity_id_conflict", Stage: "stream", Committed: true, ChoiceIndex: 0, ToolIndex: 0, Field: "id", FieldPresent: true, FieldNull: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hosts []string
			d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hosts = append(hosts, r.URL.Host)
				if tc.wantShape != nil && r.URL.Host == "b.invalid" {
					// B is ready and within the attempts budget; a replay would succeed.
					if tc.stream {
						resp := hotResponse(http.StatusOK, streamSuccess)
						resp.Header.Set("Content-Type", "text/event-stream")
						return resp, nil
					}
					return hotResponse(http.StatusOK, hotOK), nil
				}
				resp := hotResponse(http.StatusOK, tc.wire)
				if tc.stream {
					resp.Header.Set("Content-Type", "text/event-stream")
				}
				return resp, nil
			}))
			facts := &requestFacts{}
			w, e := failoverDispatch(d, context.WithValue(context.Background(), requestLogKey{}, facts), tc.stream)
			var appErr *Error
			if !errors.As(e, &appErr) || len(hosts) != 1 || hosts[0] != "127.0.0.1:12345" {
				t.Fatalf("replayed successful HTTP/protocol failure: hosts=%v err=%v", hosts, e)
			}
			if tc.wantShape == nil {
				return
			}
			if w.Code != http.StatusOK || w.Body.String() != committedToolPrefix || strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "call-private") {
				t.Fatalf("committed conflict forwarded: status=%d body=%q", w.Code, w.Body.String())
			}
			if !appErr.abortStream || appErr.Code != gateway.CodeUpstreamProtocolMismatch {
				t.Fatalf("committed conflict was not an aborted protocol failure: %+v", appErr)
			}
			if facts.chatShape == nil || *facts.chatShape != *tc.wantShape {
				t.Fatalf("local shape diagnostic = %+v, want %+v", facts.chatShape, *tc.wantShape)
			}
			attempts, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || len(attempts) != 1 || attempts[0].Provider != "fake" {
				t.Fatalf("B was sent despite the committed conflict: %+v %v", attempts, err)
			}
		})
	}
}
func TestFailoverAllCoolingZeroCalls(t *testing.T) {
	calls := 0
	d, s := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil }))
	for _, p := range d.runtime.Load().Graph().Providers() {
		key := "KEY_" + p.ID
		if p.ID == "fake" {
			key = "C1_FAKE_SECRET"
		}
		id := d.health.Identity(providerHealthConfig(p), p.ID, "large", key)
		d.health.Begin(id).Finish(testRateLimitResult("60"))
	}
	w, e := failoverDispatch(d, context.Background(), false)
	r, _ := s.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if e == nil || w.Code != 503 || calls != 0 || w.Header().Get("Retry-After") == "" || r.AttemptCount != 0 || r.FailoverState != "all_cooling" {
		t.Fatal("cooling probe", calls, r, w.Code, e)
	}
	observedBool(t, r.DispatchStarted, false)
}

func TestFailoverCancellationAndDrainStopBeforeBackup(t *testing.T) {
	for _, mode := range []string{"cancel", "drain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			drain := false
			d, s := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if mode == "cancel" {
					cancel()
				} else {
					drain = true
				}
				return hotResponse(429, `{}`), nil
			}))
			d.draining = func() bool { return drain }
			_, e := failoverDispatch(d, ctx, false)
			if e == nil || calls != 1 || d.runtime.InflightRequestsLocked() != 0 {
				t.Fatal(calls, e)
			}
			attempts, err := s.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || len(attempts) != 1 {
				t.Fatal("attempt rows", attempts, err)
			}
			observedBool(t, attempts[0].DispatchStarted, true)
		})
	}
}
func TestFailoverPreparesOriginalBodyForActualProvider(t *testing.T) {
	calls := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		if json.Unmarshal(raw, &body) != nil {
			t.Fatal("invalid JSON")
		}
		var model string
		json.Unmarshal(body["model"], &model)
		if calls == 2 && model != "b/large" {
			t.Fatal("backup did not reprepare", model)
		}
		if !strings.Contains(string(raw), "FAILOVER_PRIVATE_PROMPT") {
			t.Fatal("body lost")
		}
		if r.GetBody != nil {
			t.Fatal("transport replay enabled")
		}
		if calls == 1 {
			return hotResponse(503, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	}))
	_, e := failoverDispatch(d, context.Background(), false)
	if e != nil || calls != 2 {
		t.Fatal(calls, e)
	}
}
func TestAttemptUsageIncompleteTotalUnknown(t *testing.T) {
	p, c, o := int64(10), int64(2), int64(1)
	complete := "complete"
	rows := []store.AttemptRecord{{UsageState: &complete, PromptTokens: &p, CachedTokens: &c, OutputTokens: &o}, {}}
	got := attemptUsage(rows)
	if got == nil || got.Known || got.PromptTokens != nil {
		t.Fatal(got)
	}
	rows = rows[:1]
	got = attemptUsage(rows)
	if !got.Known || *got.PromptTokens != 10 {
		t.Fatal(got)
	}
}
func TestHealthControlNoCredentialOrNetworkRead(t *testing.T) {
	calls := 0
	d, _, _, _, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) { calls++; return "NEVER_OUTPUT", nil }
		s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("health performed network"); return nil, nil })
	})
	read := d.healthForControl(strings.Repeat("a", 32))
	before := calls
	report, e := read(context.Background(), "fake")
	if e != nil || calls != before || len(report.Observations) != 0 {
		t.Fatal(report, e, calls, before)
	}
}

func TestFailoverExpiredDeadlineIsTimeoutNoDispatch(t *testing.T) {
	calls := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil }))
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	w, _ := failoverDispatch(d, ctx, false)
	if calls != 0 {
		t.Fatal(calls)
	}
	_ = w
	// Runner also checks deadlines in the between-attempt gap. Exercise it on an
	// already-admitted request so Begin's own cancellation guard is not the subject.
	sel, _, e := d.router.Begin(context.Background(), "build", strings.Repeat("b", 64), mustFailoverValidated(t), d.now())
	if e != nil {
		t.Fatal(e)
	}
	rec := httptest.NewRecorder()
	e = d.runFailover(ctx, rec, sel)
	if rec.Code != 504 || e == nil {
		t.Fatal(rec.Code, e)
	}
}

func mustFailoverValidated(t *testing.T) gateway.ValidatedRequest {
	t.Helper()
	v, e := gateway.ValidateRequest([]byte(`{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`))
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func TestFailoverConfigChangeBetweenAttemptsKeepsFrozenTargets(t *testing.T) {
	var d *Dispatcher
	calls := 0
	d, _ = failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			doc, e := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
			if e != nil {
				t.Fatal(e)
			}
			doc.Models[0].ContextLimit++
			_, e = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			if e != nil {
				t.Fatal(e)
			}
			return hotResponse(503, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	}))
	w, e := failoverDispatch(d, context.Background(), false)
	if e != nil || w.Code != 200 || calls != 2 || d.runtime.InflightRequestsLocked() != 0 {
		t.Fatalf("in-flight publication changed the frozen attempt plan: calls=%d status=%d err=%v", calls, w.Code, e)
	}
}
func TestFailoverCoolingSkipDoesNotConsumeAttempt(t *testing.T) {
	calls := 0
	d, s := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer KEY_b" {
			t.Fatal("cooling provider was probed")
		}
		return hotResponse(200, hotOK), nil
	}))
	for _, p := range d.runtime.Load().Graph().Providers() {
		if p.ID == "fake" {
			id := d.health.Identity(providerHealthConfig(p), p.ID, "large", "C1_FAKE_SECRET")
			d.health.Begin(id).Finish(testRateLimitResult(""))
		}
	}
	_, e := failoverDispatch(d, context.Background(), false)
	waitCompletionIdle(t, d.queue)
	row, err := s.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if e != nil || err != nil || calls != 1 || len(row.Attempts) != 1 || row.Attempts[0].Reason != "cooling_skip" || row.Request.EffectiveProvider == nil || *row.Request.EffectiveProvider != "b" || !strings.Contains(row.Request.FailoverSkips, "fake") {
		t.Fatal(calls, row, e, err)
	}
}

func TestFailoverUncommittedBarrierFailureReturnsSafe503(t *testing.T) {
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) { return hotResponse(503, `{"error":"RAW_PRIVATE"}`), nil }))
	db, e := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = d.queue.Shutdown(ctx)
		_, _ = db.Exec(`DROP TRIGGER IF EXISTS fail_terminal`)
		_ = db.Close()
	})
	if _, e = db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); e != nil {
		t.Fatal(e)
	}
	w, e := failoverDispatch(d, context.Background(), false)
	if e == nil || w.Code != 503 || !strings.Contains(w.Body.String(), "telemetry_unavailable") || strings.Contains(w.Body.String(), "RAW_PRIVATE") {
		t.Fatal("uncommitted barrier", w.Code, w.Body.String(), e)
	}
}

// A synchronous uncommitted finalization can lose its write deadline under a
// burst of concurrent completions. The retained barrier is then owned by the
// completion queue; a successful retry must not leave lifetime telemetry
// degradation latched (which would turn a clean shutdown into a failed one).
func TestUncommittedFinalizationTimeoutRetriesWithoutDegrading(t *testing.T) {
	var db *sql.DB
	calls := 0
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
			return nil, err
		}
		return hotResponse(http.StatusServiceUnavailable, `{}`), nil
	}))
	var err error
	db, err = sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	defer func() { _, _ = db.Exec(`ROLLBACK`) }()

	// Keep the single completion worker busy so the retained retry stays queued
	// until the SQLite writer lock is released.
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered

	w, dispatchErr := failoverDispatch(d, context.Background(), false)
	if dispatchErr == nil || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "telemetry_unavailable") {
		t.Fatalf("timed-out barrier response: status=%d body=%s err=%v", w.Code, w.Body.String(), dispatchErr)
	}
	if d.queue.TelemetryDegraded() {
		t.Fatal("an accepted finalization retry latched lifetime telemetry degradation")
	}
	hash, continuation := committedContinuation(t, d)
	if _, _, beginErr := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); beginErr == nil || !strings.Contains(beginErr.Error(), session.CodeFinalizePending) {
		t.Fatalf("timed-out write did not retain the session barrier: %v", beginErr)
	}

	if _, err := db.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	unblock()
	waitCommittedWork(t, d, func() bool { return d.queue.Activity().Pending == 0 })
	if d.queue.TelemetryDegraded() {
		t.Fatal("successful finalization retry left telemetry degraded")
	}
	row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || row.Status != "failed" || row.FinalizationHash == nil {
		t.Fatalf("retry did not finalize the request: %+v err=%v", row, err)
	}
	next, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now())
	if err != nil {
		t.Fatalf("settled finalization left the session blocked: %v", err)
	}
	d.router.End(next, d.now(), nil, false)
	if calls != 1 {
		t.Fatalf("metadata retry replayed the network: sends=%d", calls)
	}
}

func TestReviewProviderEditMustFenceFrozenBackup(t *testing.T) {
	var d *Dispatcher
	calls := 0
	leakedNewKeyToOldURL := false
	d, _ = attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
			if err != nil {
				t.Fatal(err)
			}
			for i := range doc.Providers {
				if doc.Providers[i].ID == "b" {
					doc.Providers[i].BaseURL = "https://replacement.invalid/v1"
					doc.Providers[i].Auth = credentials.RouterAuth{Type: "api", Key: "REPLACEMENT_SYNTHETIC_KEY"}
				}
			}
			_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			if err != nil {
				t.Fatal(err)
			}
			return hotResponse(503, `{}`), nil
		}
		leakedNewKeyToOldURL = r.URL.Host == "b.invalid" && r.Header.Get("Authorization") == "Bearer REPLACEMENT_SYNTHETIC_KEY"
		return hotResponse(200, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if calls != 1 {
		t.Fatalf("provider edit did not fence backup: sends=%d status=%d err=%v newCredentialSentToOldURL=%t", calls, w.Code, err, leakedNewKeyToOldURL)
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "config_changed" {
		t.Fatalf("credential-read target fence code = %#v, want config_changed", err)
	}
}

func TestReviewProviderTargetFenceIndependentOfHealth(t *testing.T) {
	t.Run("changed_target_fenced", func(t *testing.T) {
		calls := 0
		var d *Dispatcher
		d, _ = attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
				if err != nil {
					t.Fatal(err)
				}
				for i := range doc.Providers {
					if doc.Providers[i].ID == "b" {
						doc.Providers[i].BaseURL = "https://replacement.invalid/v1"
					}
				}
				if _, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
					t.Fatal(err)
				}
				return hotResponse(503, `{}`), nil
			}
			return hotResponse(200, hotOK), nil
		}))
		d.health = nil // The target fence must not rely on health reserve staleness.
		w, err := failoverDispatch(d, context.Background(), false)
		if calls != 1 || err == nil || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("health-disabled target edit: sends=%d status=%d err=%v", calls, w.Code, err)
		}
	})

	t.Run("unrelated_edit_continues", func(t *testing.T) {
		var d *Dispatcher
		calls := 0
		d, _ = attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
				if err != nil {
					t.Fatal(err)
				}
				doc.Models[0].ContextLimit++
				if _, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
					t.Fatal(err)
				}
				return hotResponse(503, `{}`), nil
			}
			return hotResponse(200, hotOK), nil
		}))
		d.health = nil
		w, err := failoverDispatch(d, context.Background(), false)
		if calls != 2 || err != nil || w.Code != http.StatusOK {
			t.Fatalf("health-disabled unrelated edit: sends=%d status=%d err=%v", calls, w.Code, err)
		}
	})
}

func TestReviewSkipCapIgnoresSeventeenthCredentialFailure(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			clock := &policyClock{at: time.Unix(270000, 0)}
			extras := make([]string, 16)
			for i := range extras {
				extras[i] = fmt.Sprintf("z%02d", i+1)
			}
			var unavailable atomic.Bool
			calls := 0
			d, st := attemptDispatcherWithPlan(t, n, extras, extras, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil }), func(s *seams) {
				s.now = clock.now
				s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
					if unavailable.Load() && ref.ProviderID == "z16" {
						return "", &credentials.Error{Code: credentials.CodeMissing}
					}
					return providerKey(ref.ProviderID), nil
				}
			})
			if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
				t.Fatal(err)
			}
			for _, id := range append([]string{"fake"}, extras...) {
				coolingProvider(t, d, id, "large", providerKey(id), "60")
			}
			unavailable.Store(true)
			w, err := failoverDispatch(d, context.Background(), false)
			if n == 1 && (calls != 1 || err != nil || w.Code != 200) {
				t.Fatalf("N1 cap did not send start once: sends=%d status=%d err=%v", calls, w.Code, err)
			}
			if n == 2 && (calls != 0 || !strings.Contains(w.Body.String(), "failover_all_cooling") || w.Header().Get("Retry-After") != "60") {
				t.Fatalf("N2 cap lost all-cooling result: sends=%d status=%d retry=%q err=%v", calls, w.Code, w.Header().Get("Retry-After"), err)
			}
			row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if n == 1 {
				if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "fake" || row.Request.FailoverSkips != "" {
					t.Fatalf("N1 capped bypass metadata: %+v attempts=%+v", row.Request, row.Attempts)
				}
			} else {
				if row.Request.AttemptCount != 0 || row.Request.FailoverState != "all_cooling" || len(parseSkips(t, row.Request.FailoverSkips)) != 16 {
					t.Fatalf("N2 capped outcome metadata: %+v", row.Request)
				}
			}
		})
	}
}

func TestSkipLimitDeadlineUsesRemainingCandidate(t *testing.T) {
	clock := &policyClock{at: time.Unix(280000, 0)}
	extras := make([]string, 16)
	for i := range extras {
		extras[i] = fmt.Sprintf("w%02d", i+1)
	}
	calls := 0
	var readRemaining atomic.Bool
	d, _ := attemptDispatcherWithPlan(t, 2, extras, extras, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) {
		s.now = clock.now
		s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
			if ref.ProviderID == extras[15] {
				readRemaining.Store(true)
			}
			return providerKey(ref.ProviderID), nil
		}
	})
	if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range append([]string{"fake"}, extras[:15]...) {
		coolingProvider(t, d, id, "large", providerKey(id), "300")
	}
	// The seventeenth candidate cannot contribute a deadline: its credential
	// and health are not checked after the ordinary skip budget is exhausted.
	coolingProvider(t, d, extras[15], "large", providerKey(extras[15]), "7")
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "300" || calls != 0 {
		t.Fatalf("recorded deadline lost: status=%d retry=%q calls=%d err=%v", w.Code, w.Header().Get("Retry-After"), calls, err)
	}
	if readRemaining.Load() {
		t.Fatal("the candidate after the skip cap was still credential-checked")
	}
}

func TestSkipLimitRecordedBusySuggestsOneSecond(t *testing.T) {
	clock := &policyClock{at: time.Unix(290000, 0)}
	extras := make([]string, 16)
	for i := range extras {
		extras[i] = fmt.Sprintf("v%02d", i+1)
	}
	calls := 0
	d, _ := attemptDispatcherWithPlan(t, 2, extras, extras, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	// One of the sixteen recorded skips is a held recovery owner, not cooling:
	// the bounded suggestion is one second even after the cap.
	fake := fakeHealthIdentity(t, d, "fake", "large", providerKey("fake"))
	d.health.Begin(fake).Finish(testUnknown402Result())
	clock.advance(time.Second)
	d.health.Begin(fake).Finish(testUnknown402Result())
	clock.advance(61 * time.Second)
	held, gate := d.health.Reserve(fake, d.health.NextIdentityObservation())
	if gate.State != health.GateAllowed || held == nil {
		t.Fatalf("busy fixture: %+v", gate)
	}
	defer held.Release()
	for _, id := range extras[:15] {
		coolingProvider(t, d, id, "large", providerKey(id), "300")
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if calls != 0 || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("recorded busy skip ignored: calls=%d status=%d retry=%q err=%v", calls, w.Code, w.Header().Get("Retry-After"), err)
	}
	if ticket, gate := d.health.Reserve(fake, d.health.NextIdentityObservation()); gate.State != health.GateBusy || ticket != nil {
		t.Fatalf("all-cooling terminal released another owner: %+v", gate)
	}
}

func TestSkipLimitPreservesCancellationPriority(t *testing.T) {
	clock := &policyClock{at: time.Unix(300000, 0)}
	extras := make([]string, 15)
	for i := range extras {
		extras[i] = fmt.Sprintf("u%02d", i+1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var active atomic.Bool
	d, _ := attemptDispatcherWithPlan(t, 2, extras, extras, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected dispatch")
		return nil, nil
	}), func(s *seams) {
		s.now = clock.now
		s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
			if active.Load() && ref.ProviderID == extras[14] {
				// Cancel during the sixteenth skip's credential read, but return
				// a key so the bounded skip collection continues to its write.
				cancel()
			}
			return providerKey(ref.ProviderID), nil
		}
	})
	if _, err := d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range append([]string{"fake"}, extras...) {
		coolingProvider(t, d, p, "large", providerKey(p), "60")
	}
	active.Store(true)
	_, err := failoverDispatch(d, ctx, false)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != gateway.CodeCancelled {
		t.Fatalf("cancellation during the sixteenth skip was replaced: err=%v telemetryDegraded=%t", err, d.queue.TelemetryDegraded())
	}
	if d.queue.TelemetryDegraded() {
		t.Fatal("cancellation-during-skip write failure degraded telemetry")
	}
}

func TestReviewDrainBeforeFirstSendRemainsSafetyGate(t *testing.T) {
	calls := 0
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return hotResponse(200, hotOK), nil }))
	d.draining = func() bool { return true }
	w, err := failoverDispatch(d, context.Background(), false)
	if calls != 0 {
		t.Fatalf("draining admitted an upstream send: sends=%d status=%d err=%v", calls, w.Code, err)
	}
}

// TestManagedCredentialRotationFencesPreparedSend covers the regression where a
// managed API key rotation kept the same credential reference, so an
// already-prepared send still carried the old key to the old target.
func TestManagedCredentialRotationFencesPreparedSend(t *testing.T) {
	calls := 0
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}))
	prepare := upstream.PrepareNativeRequest
	rotated := false
	d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		if !rotated {
			rotated = true
			doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
			if err != nil {
				t.Fatal(err)
			}
			for i := range doc.Providers {
				if doc.Providers[i].ID == "fake" {
					doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "ROTATED_SYNTHETIC_KEY"}
				}
			}
			if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
				t.Fatal(err)
			}
		}
		return prepare(route, body, stream, key, hash)
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if !rotated {
		t.Fatal("fixture did not rotate the managed key")
	}
	if calls != 0 || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("managed key rotation did not fence the prepared send: sends=%d status=%d err=%v", calls, w.Code, err)
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "config_changed" {
		t.Fatalf("rotation fence code = %#v, want config_changed", err)
	}
}

// TestUnrelatedProviderEditDoesNotFencePreparedSend is the inverse: rotating a
// different provider's key during prepare must not interrupt the admitted
// target's send.
func TestUnrelatedProviderEditDoesNotFencePreparedSend(t *testing.T) {
	calls := 0
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return hotResponse(200, hotOK), nil
	}))
	prepare := upstream.PrepareNativeRequest
	edited := false
	d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		if !edited {
			edited = true
			doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
			if err != nil {
				t.Fatal(err)
			}
			for i := range doc.Providers {
				if doc.Providers[i].ID == "b" {
					doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "OTHER_SYNTHETIC_KEY"}
				}
			}
			if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
				t.Fatal(err)
			}
		}
		return prepare(route, body, stream, key, hash)
	}
	w, err := failoverDispatch(d, context.Background(), false)
	if !edited {
		t.Fatal("fixture did not edit the unrelated provider")
	}
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("unrelated provider edit interrupted the send: sends=%d status=%d err=%v", calls, w.Code, err)
	}
}

// TestCredentialSourceChangeDuringRead fences a credential-source publication
// that lands while the backup credential is being read: the frozen target's
// source changed, so the request stops with config_changed instead of falling
// back to the next candidate.
// A valid provider ID may also equal the actual credential value. The final
// client-message boundary must run while the attempt still owns the credential,
// so the provider prefix cannot expose it later (failure policy §10.2).
func TestFailoverFinalClientMessageRedactsOverlappingCredential(t *testing.T) {
	const syntheticCredential = "fake"
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusBadRequest, `{}`), nil
	}))
	path := filepath.Join(os.Getenv("HOME"), "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].Auth.Key = syntheticCredential
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	w, dispatchErr := failoverDispatch(d, context.Background(), false)
	if w.Code != http.StatusBadRequest || dispatchErr == nil {
		t.Fatalf("fixture: status=%d err=%v", w.Code, dispatchErr)
	}
	var appErr *Error
	if !errors.As(dispatchErr, &appErr) || strings.Contains(w.Body.String(), syntheticCredential) || strings.Contains(appErr.Message, syntheticCredential) {
		t.Fatal("final client message leaked a credential that is also the provider ID")
	}
}

// A successful fallback is accepted while the shared completion writer is
// occupied with other work. Its pending lifetime must start before the handoff
// is queued, block the next turn of that session, and clear only after the
// worker reaches a durable outcome, so a newer head cannot overtake the delayed
// rebind.
func TestCommittedFinalizationKeepsContinuationBarrierUntilSettled(t *testing.T) {
	calls := 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(http.StatusUnauthorized, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	w, dispatchErr := failoverDispatch(d, context.Background(), false)
	if w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("fixture: status=%d calls=%d err=%v", w.Code, calls, dispatchErr)
	}
	header := http.Header{"X-Session-Id": []string{"synthetic-failover-session"}}
	hash, err := session.IdentifyEndpoint(header, "build", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := gateway.ValidateRequest(json.RawMessage(`{"model":"build","messages":[{"role":"assistant","content":"OK"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, beginErr := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); beginErr == nil || !strings.Contains(beginErr.Error(), session.CodeFinalizePending) {
		t.Fatalf("unsettled committed finalization did not block the next turn: %v", beginErr)
	}
	unblock()
	deadline := time.Now().Add(5 * time.Second)
	for d.queue.Activity().Pending > 0 {
		if time.Now().After(deadline) {
			t.Fatal("committed finalization never settled")
		}
		time.Sleep(time.Millisecond)
	}
	binding, err := st.LoadTurnBinding(context.Background(), hash, "build")
	if err != nil || binding.ProviderID != "b" {
		t.Fatalf("successful fallback binding lost: %+v %v", binding, err)
	}
	next, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now())
	if err != nil || next.Route.ProviderID != "b" {
		t.Fatalf("continuation did not start at the settled fallback: %v err=%v", next, err)
	}
	d.router.End(next, d.now(), nil, false)
}

// A handoff that cannot be retried (the queue is already shut down) has a
// clear terminal outcome: the accepted barrier must be removed so the session
// is not permanently blocked by metadata that will never be written.
func TestCommittedFinalizationDiscardClearsContinuationBarrier(t *testing.T) {
	d, st := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP TRIGGER IF EXISTS fail_committed_discard`)
		_ = db.Close()
	})
	if _, err := db.Exec(`CREATE TRIGGER fail_committed_discard BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.queue.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	w, dispatchErr := failoverDispatch(d, context.Background(), false)
	// The already delivered reply stays 200. A rejected handoff still surfaces
	// the existing telemetry-unavailable app result, but must clear the barrier.
	if w.Code != http.StatusOK || dispatchErr == nil {
		t.Fatalf("fixture: status=%d err=%v", w.Code, dispatchErr)
	}
	assertAppCode(t, dispatchErr, "telemetry_unavailable")
	header := http.Header{"X-Session-Id": []string{"synthetic-failover-session"}}
	hash, err := session.IdentifyEndpoint(header, "build", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := gateway.ValidateRequest(json.RawMessage(`{"model":"build","messages":[{"role":"assistant","content":"OK"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, beginErr := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); beginErr != nil {
		t.Fatalf("discarded finalization left a continuation barrier: %v", beginErr)
	}
	row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || row.Status != "inflight" {
		t.Fatalf("discarded metadata did not stay recoverable as inflight: %+v %v", row, err)
	}
}

// net/http buffers a small unflushed JSON body until the handler returns. An
// occupied completion worker must not hold that return open for a response
// that has already been delivered.
func TestCommittedFinalizationDoesNotDelayDeliveredReply(t *testing.T) {
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = d.DispatchRequest(r.Context(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{"review-delay-session"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`))
	}))
	defer srv.Close()
	start := time.Now()
	resp, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	waited := time.Since(start)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if waited >= time.Second {
		t.Fatalf("client waited %s for an already-complete small JSON response solely because the completion worker was occupied", waited)
	}
	unblock()
	deadline := time.Now().Add(5 * time.Second)
	for d.queue.Activity().Pending > 0 {
		if time.Now().After(deadline) {
			t.Fatal("committed finalization never settled")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCredentialSourceChangeDuringRead(t *testing.T) {
	var d *Dispatcher
	var active atomic.Bool
	var changed atomic.Bool
	calls := 0
	t.Setenv("ROUND3_SYNTHETIC_ENV", "SOURCE_CHANGED_SYNTHETIC_KEY")
	d, _ = attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		active.Store(true)
		return hotResponse(503, `{}`), nil
	}), func(s *seams) {
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if active.Load() && ref.ProviderID == "b" && changed.CompareAndSwap(false, true) {
				doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
				if err != nil {
					t.Fatal(err)
				}
				for i := range doc.Providers {
					if doc.Providers[i].ID == "b" {
						doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "ROUND3_SYNTHETIC_ENV"}
					}
				}
				if _, err := d.router.PutConfig(ctx, session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
					t.Fatal(err)
				}
			}
			return credentials.Resolve(ctx, ref)
		}
	})
	_, err := failoverDispatch(d, context.Background(), false)
	var ae *Error
	if !changed.Load() || calls != 1 {
		t.Fatalf("fixture changed=%t sends=%d", changed.Load(), calls)
	}
	if !errors.As(err, &ae) || ae.Code != "config_changed" {
		t.Fatalf("credential-source publication completed during the frozen read: code=%v sends=%d; want config_changed and no fallback", err, calls)
	}
}

func committedContinuation(t *testing.T, d *Dispatcher) (string, gateway.ValidatedRequest) {
	t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{"synthetic-failover-session"}}, "build", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	request, err := gateway.ValidateRequest(json.RawMessage(`{"model":"build","messages":[{"role":"assistant","content":"OK"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return hash, request
}

func waitCommittedWork(t *testing.T, d *Dispatcher, settled func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !settled() {
		if time.Now().After(deadline) {
			t.Fatal("committed metadata did not reach the expected lifecycle state")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCommittedFallbackWriteTimeoutRetainsRetryAndBinding(t *testing.T) {
	var db *sql.DB
	calls := 0
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(401, `{}`), nil
		}
		if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
			return nil, err
		}
		return hotResponse(200, hotOK), nil
	}))
	var err error
	db, err = sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	defer db.Exec(`ROLLBACK`)
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != 200 || calls != 2 || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("complete fallback reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	// Degradation proves the real bounded SQLite write has failed, not merely
	// that the finalization is still waiting behind the worker.
	waitCommittedWork(t, d, d.queue.TelemetryDegraded)
	hash, continuation := committedContinuation(t, d)
	if _, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); err == nil || !strings.Contains(err.Error(), session.CodeFinalizePending) {
		t.Fatalf("expired fallback lost its continuation barrier: %v", err)
	}
	if _, err := db.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	waitCommittedWork(t, d, func() bool { return d.queue.Activity().Pending == 0 })
	binding, err := st.LoadTurnBinding(context.Background(), hash, "build")
	if err != nil || binding.ProviderID != "b" {
		t.Fatal("successful backup binding was not retried after SQLite recovered")
	}
	next, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now())
	if err != nil || next.Route.ProviderID != "b" {
		t.Fatalf("settled continuation lost the backup: %v", err)
	}
	d.router.End(next, d.now(), nil, false)
	if calls != 2 {
		t.Fatal("metadata retry replayed the network")
	}
}

func TestCommittedFinalizationAcceptedDiscardSettlesBarrier(t *testing.T) {
	for _, mode := range []string{"retained_capacity", "shutdown_queued", "shutdown_retained"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return hotResponse(401, `{}`), nil
				}
				return hotResponse(200, hotOK), nil
			}))
			defer func() {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				_ = d.queue.Shutdown(ctx)
				_ = d.queue.Shutdown(context.Background())
			}()
			var release func()
			if mode == "retained_capacity" {
				for i := range 1024 {
					entered := make(chan struct{})
					var once sync.Once
					if err := d.queue.EnqueueFinalization(fmt.Sprintf("%032x", 10000+i), func(context.Context) error {
						once.Do(func() { close(entered) })
						return errors.New("synthetic metadata rejection")
					}); err != nil {
						t.Fatal(err)
					}
					<-entered
				}
			} else if mode == "shutdown_queued" {
				entered, resume := make(chan struct{}), make(chan struct{})
				release = sync.OnceFunc(func() { close(resume) })
				defer release()
				if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error {
					close(entered)
					<-resume
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				<-entered
			} else {
				db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`CREATE TRIGGER fail_discard BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
				defer db.Exec(`DROP TRIGGER fail_discard`)
			}
			w, err := failoverDispatch(d, context.Background(), false)
			if w.Code != 200 || calls != 2 || !json.Valid(w.Body.Bytes()) {
				t.Fatalf("complete reply: status=%d sends=%d err=%v", w.Code, calls, err)
			}
			if mode == "retained_capacity" {
				waitCommittedWork(t, d, func() bool { return d.queue.Activity().Pending == 1024 })
			} else {
				if mode == "shutdown_retained" {
					waitCommittedWork(t, d, d.queue.TelemetryDegraded)
				}
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				_ = d.queue.Shutdown(ctx)
				if release != nil {
					release()
				}
				_ = d.queue.Shutdown(context.Background())
				if d.queue.Activity().Pending != 0 {
					t.Fatal("abandoned work remained pending")
				}
			}
			hash, continuation := committedContinuation(t, d)
			next, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now())
			if err != nil {
				t.Fatalf("accepted work was discarded without settling its barrier: %v", err)
			}
			d.router.End(next, d.now(), nil, false)
			row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || row.Status != "inflight" || calls != 2 {
				t.Fatal("discard must preserve the inflight recovery row and never replay")
			}
		})
	}
}

// A virtual-time quiescence check catches any worker/timer wait, without a
// wall-clock latency threshold. The real worker remains occupied outside the
// bubble; the handoff must return before virtual time is allowed to advance.
func TestCommittedFinalizationHandoffHasNoWorkerOrTimerWait(t *testing.T) {
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil }))
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = d.queue.Shutdown(ctx)
		release()
		_ = d.queue.Shutdown(context.Background())
	}()
	if err := d.queue.EnqueueFinalizationOnce(strings.Repeat("f", 32), func(context.Context) error {
		close(entered)
		<-resume
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("a", 64), mustFailoverValidated(t), d.now())
	if err != nil {
		t.Fatal(err)
	}
	defer d.router.End(sel, d.now(), nil, false)
	at := d.now().UnixMilli()
	f := store.FailoverFinalization{Completion: store.Completion{RequestID: sel.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: &at}, State: "not_needed"}
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		go func() {
			_, _ = d.finalizeCommitted(sel, f, nil)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("committed handoff still depends on worker completion or a timer")
		}
		<-done
	})
}
