package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// short429Sends records the providers actually reached by a real transport call.
type short429Sends struct{ providers []string }

func (s *short429Sends) add(r *http.Request) {
	switch r.Header.Get("Authorization") {
	case "Bearer C1_FAKE_SECRET":
		s.providers = append(s.providers, "fake")
	case "Bearer KEY_b":
		s.providers = append(s.providers, "b")
	case "Bearer KEY_c":
		s.providers = append(s.providers, "c")
	case "Bearer KEY_d":
		s.providers = append(s.providers, "d")
	default:
		s.providers = append(s.providers, "unknown:"+r.Header.Get("Authorization"))
	}
}

func (s *short429Sends) sequence() []string { return append([]string(nil), s.providers...) }

// short429Response is a real 429 whose structured body independently proves
// request/token throttling. The caller supplies the explicit Retry-After the
// ordinary short retry needs on top of that signal.
func short429Response(retryAfter string) *http.Response {
	resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`)
	if retryAfter != "" {
		resp.Header.Set("Retry-After", retryAfter)
	}
	return resp
}

func TestUnlimitedOrdinaryAttemptsDoNotResendShort429(t *testing.T) {
	var sends short429Sends
	d, _ := attemptDispatcherWithProviders(t, routepolicy.UnlimitedAttempts, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		if len(sends.providers) == 1 {
			return short429Response("0"), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), allocationRealClock)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusTooManyRequests || !slices.Equal(sends.sequence(), []string{"fake"}) {
		t.Fatalf("status=%d sends=%v err=%v", w.Code, sends.sequence(), err)
	}
}

// TestShort429RetryAfterExhaustion is the positive lifecycle: the start point
// answers a real short 429, the remaining candidate answers a terminal 402, and
// only after the frozen plan is exhausted does the failed 429 provider receive
// exactly one more permitted send inside the route's attempt budget.
func TestShort429RetryAfterExhaustion(t *testing.T) {
	var sends short429Sends
	var fakeCalls atomic.Int64
	d, st := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
			if fakeCalls.Add(1) == 1 {
				return short429Response("0"), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		}
		return hotResponse(http.StatusPaymentRequired, `{}`), nil
	}), allocationRealClock)
	started := time.Now()
	w, err := failoverDispatch(d, context.Background(), false)
	elapsed := time.Since(started)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("retry lifecycle: status=%d elapsed=%v err=%v", w.Code, elapsed, err)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b", "fake"}) {
		t.Fatalf("real sends = %v, want fake,b,fake", got)
	}
	// The retry honours the health policy's one-second floor for Retry-After: 0
	// and must not sleep out anything longer.
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("retry wait = %v, want the health floor", elapsed)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 3 || len(row.Attempts) != 3 || row.Request.Status != "completed" {
		t.Fatalf("request metadata: %+v attempts=%d", row.Request, len(row.Attempts))
	}
	providers := []string{row.Attempts[0].Provider, row.Attempts[1].Provider, row.Attempts[2].Provider}
	if !slices.Equal(providers, []string{"fake", "b", "fake"}) {
		t.Fatalf("attempt providers = %v", providers)
	}
	reasons := []string{row.Attempts[0].Reason, row.Attempts[1].Reason, row.Attempts[2].Reason}
	if !slices.Equal(reasons, []string{"initial", "retryable_http", "retryable_http"}) {
		t.Fatalf("attempt reasons = %v", reasons)
	}
}

// TestShort429RetryRequiresShortHint keeps a 429 without a reliable short hint
// on the ordinary path: the frozen plan is exhausted and the last real terminal
// stands with no extra send.
func TestShort429RetryRequiresShortHint(t *testing.T) {
	t.Run("no hint", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				return short429Response(""), nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("no-hint terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("structured throttle without an explicit Retry-After", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				return short429Response(""), nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("no-header terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("reset token alone", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				resp := short429Response("")
				resp.Header.Set("x-ratelimit-reset-tokens", "1")
				return resp, nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("reset-token terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("quota 429 with a short hint", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"insufficient_quota","message":"synthetic"}}`)
				resp.Header.Set("Retry-After", "0")
				return resp, nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("quota terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("generic 429 with a short hint", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				resp := hotResponse(http.StatusTooManyRequests, `{}`)
				resp.Header.Set("Retry-After", "0")
				return resp, nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("generic terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("hint beyond the retry cap", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				return short429Response("30"), nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		started := time.Now()
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("long-hint terminal: status=%d err=%v", w.Code, err)
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("long hint slept: %v", elapsed)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})
}

// TestShort429RetryNeedsRemainingAttemptBudget pins the send-count contract: the
// retry is an ordinary permitted send, so a route whose attempts are already
// spent never resends the failed 429 provider.
func TestShort429RetryNeedsRemainingAttemptBudget(t *testing.T) {
	t.Run("last permitted send is terminal", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 2, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
				return short429Response("0"), nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("exhausted-budget terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
			t.Fatalf("real sends = %v, want fake,b", got)
		}
	})

	t.Run("frozen candidates spend the budget", func(t *testing.T) {
		var sends short429Sends
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b", "c"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			switch r.Header.Get("Authorization") {
			case "Bearer C1_FAKE_SECRET", "Bearer KEY_b":
				return short429Response("0"), nil
			default:
				return hotResponse(http.StatusPaymentRequired, `{}`), nil
			}
		}), allocationRealClock)
		w, err := failoverDispatch(d, context.Background(), false)
		if err == nil || w.Code != http.StatusPaymentRequired {
			t.Fatalf("spent-budget terminal: status=%d err=%v", w.Code, err)
		}
		if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b", "c"}) {
			t.Fatalf("real sends = %v, want fake,b,c", got)
		}
	})
}

// TestShort429RetryIsOneShot checks that the resumed send is the only one: a
// second short 429 on the same provider cannot open another retry.
func TestShort429RetryIsOneShot(t *testing.T) {
	var sends short429Sends
	d, _ := attemptDispatcherWithProviders(t, 4, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		switch r.Header.Get("Authorization") {
		case "Bearer C1_FAKE_SECRET":
			return short429Response("0"), nil
		case "Bearer KEY_b":
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		default:
			t.Fatalf("unexpected target %s", r.Header.Get("Authorization"))
			return nil, nil
		}
	}), allocationRealClock)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusTooManyRequests {
		t.Fatalf("one-shot terminal: status=%d err=%v", w.Code, err)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b", "fake"}) {
		t.Fatalf("real sends = %v, want fake,b,fake", got)
	}
}

// TestShort429RetryWaitHonoursCancellation pins that the pre-resend wait is
// interruptible: a client cancellation during that wait ends the request
// without a third real send.
func TestShort429RetryWaitHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sends short429Sends
	var cancelOnce atomic.Bool
	d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		switch r.Header.Get("Authorization") {
		case "Bearer C1_FAKE_SECRET":
			return short429Response("1"), nil
		default:
			if cancelOnce.CompareAndSwap(false, true) {
				go func() {
					time.Sleep(150 * time.Millisecond)
					cancel()
				}()
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}
	}), allocationRealClock)
	w, err := failoverDispatch(d, ctx, false)
	var cancelled *Error
	if !errors.As(err, &cancelled) || cancelled.Code != "cancelled" {
		t.Fatalf("cancelled retry: status=%d err=%v", w.Code, err)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
		t.Fatalf("real sends = %v, want fake,b", got)
	}
	if d.runtime.InflightRequestsLocked() != 0 {
		t.Fatalf("inflight requests = %d", d.runtime.InflightRequestsLocked())
	}
}

// TestShort429RetryKeepsPriorTerminalWhenBlocked pins the failure-free exit: a
// retry that cannot dispatch because the provider is cooling again keeps the
// prior real upstream terminal instead of inventing a new one or a send row.
func TestShort429RetryKeepsPriorTerminalWhenBlocked(t *testing.T) {
	clock := &policyClock{at: time.Unix(240000, 0)}
	var sends short429Sends
	d, st := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		switch r.Header.Get("Authorization") {
		case "Bearer C1_FAKE_SECRET":
			return short429Response("0"), nil
		default:
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		}
	}), func(s *seams) { s.now = clock.now })
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusPaymentRequired {
		t.Fatalf("blocked retry terminal: status=%d err=%v", w.Code, err)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
		t.Fatalf("real sends = %v, want fake,b", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("blocked retry wrote a send row: %+v attempts=%d", row.Request, len(row.Attempts))
	}
}

// TestShort429EvidenceKeepsFrozenOrder documents the selection rule: the frozen
// candidate order decides which eligible 429 provider is retried, never the
// stored evidence map order.
func TestShort429EvidenceKeepsFrozenOrder(t *testing.T) {
	order := []configured.Upstream{{Provider: "fake", Model: "large"}, {Provider: "b", Model: "large"}}
	evidence := map[configured.Upstream]short429Candidate{
		{Provider: "b", Model: "large"}:    {attempt: 2},
		{Provider: "fake", Model: "large"}: {attempt: 1},
	}
	target, candidate, ok := earliestShort429Candidate(order, evidence)
	if !ok || target.Provider != "fake" || candidate.attempt != 1 {
		t.Fatalf("earliest candidate = %v/%+v/%v", target, candidate, ok)
	}
	delete(evidence, configured.Upstream{Provider: "fake", Model: "large"})
	if target, _, ok = earliestShort429Candidate(order, evidence); !ok || target.Provider != "b" {
		t.Fatalf("fallback candidate = %v/%v", target, ok)
	}
	delete(evidence, configured.Upstream{Provider: "b", Model: "large"})
	if _, _, ok = earliestShort429Candidate(order, evidence); ok {
		t.Fatal("empty evidence produced a candidate")
	}
}

// TestShort429CandidateRecordsShortHintOnly pins the recording boundary: a
// provider outside the frozen order, or a map entry that was never recorded for
// this request, cannot be selected.
func TestShort429CandidateRecordsShortHintOnly(t *testing.T) {
	order := []configured.Upstream{{Provider: "fake", Model: "large"}}
	if _, _, ok := earliestShort429Candidate(order, map[configured.Upstream]short429Candidate{{Provider: "b", Model: "large"}: {attempt: 1}}); ok {
		t.Fatal("selected a provider outside the frozen order")
	}
	if _, _, ok := earliestShort429Candidate(nil, map[configured.Upstream]short429Candidate{{Provider: "fake", Model: "large"}: {attempt: 1}}); ok {
		t.Fatal("selected from an empty order")
	}
}

// short429InstanceFixture builds one ordinary explicit model-instance route
// (router document v7 / spec mode min) whose frozen order is fake/large,
// b/large, fake/small. It is the shape the approved short-retry lifecycle uses:
// two exact targets of one provider are both eligible, so a provider-only retry
// would not prove the frozen (provider, model) target.
func short429InstanceFixture(t *testing.T, attempts int, largeConcurrency *int, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "router.json")
	doc, err := credentials.ParseRouter([]byte(c1Document))
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionInstances
	large := credentials.RouterInstanceSpec{ContextLimit: 4000, OutputLimit: 500}
	small := credentials.RouterInstanceSpec{ContextLimit: 8000, OutputLimit: 1000, Tools: true}
	doc.Providers[0].Models = []credentials.RouterProviderModel{
		{Model: "large", Upstream: "vendor/large", Spec: &large},
		{Model: "small", Upstream: "vendor/small", Spec: &small},
	}
	if largeConcurrency != nil {
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: largeConcurrency}
	}
	doc.Links[0].Models = []string{"large", "small"}
	doc.Links[0].Model = "large"
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{
		{Provider: "fake", Model: "large"},
		{Provider: "b", Model: "large"},
		{Provider: "fake", Model: "small"},
	}
	doc.Links[0].Attempts = attempts
	second := doc.Providers[0]
	second.ID, second.Name = "b", "B"
	second.BaseURL = "https://b.invalid/v1"
	second.Auth = credentials.RouterAuth{Type: "api", Key: "KEY_b"}
	second.Limits = nil
	second.Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large", Spec: &large}}
	doc.Providers = append(doc.Providers, second)
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenCodeAuthFile = filepath.Join(home, "fake-auth.json")
	view, err := routerView(cfg, home, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	var sequence atomic.Int64
	hooks := seams{
		roundTrip:    rt,
		newRequestID: func() (string, error) { return fmt.Sprintf("%032x", sequence.Add(1)), nil },
	}
	for _, option := range options {
		option(&hooks)
	}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d, st
}

type short429Send struct {
	key   string
	model string
}

// TestShort429RetryInstanceExactFrozenTarget is the approved lifecycle on an
// explicit v7 model-instance route with four attempts: fake/large answers 429,
// b/large answers 429, fake/small answers an unknown 402, and only after the
// frozen plan is exhausted does fake/large - the first exact frozen target, not
// merely the first provider - receive the one extra permitted send.
func TestShort429RetryInstanceExactFrozenTarget(t *testing.T) {
	var sends []short429Send
	var fakeLarge atomic.Int64
	d, st := short429InstanceFixture(t, 4, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		key, model := r.Header.Get("Authorization"), dispatchedModel(t, r)
		sends = append(sends, short429Send{key: key, model: model})
		switch {
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/large":
			if fakeLarge.Add(1) == 1 {
				return short429Response("0"), nil
			}
			return instanceOK(model), nil
		case key == "Bearer KEY_b" && model == "vendor/large":
			return short429Response("0"), nil
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/small":
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		default:
			t.Fatalf("unexpected instance target %s %s", key, model)
			return nil, nil
		}
	}))
	started := time.Now()
	w, err := failoverDispatch(d, context.Background(), false)
	elapsed := time.Since(started)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("instance retry lifecycle: status=%d elapsed=%v err=%v", w.Code, elapsed, err)
	}
	wantSends := []short429Send{
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/large"},
		{key: "Bearer KEY_b", model: "vendor/large"},
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/small"},
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/large"},
	}
	if !slices.Equal(sends, wantSends) {
		t.Fatalf("real sends = %+v, want %+v", sends, wantSends)
	}
	// The retry honours the same health floor as the flat route, and no
	// explicit hint above it is slept out.
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("retry wait = %v, want the health floor", elapsed)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 4 || len(row.Attempts) != 4 || row.Request.Status != "completed" {
		t.Fatalf("request metadata: %+v attempts=%d", row.Request, len(row.Attempts))
	}
	if row.Request.EffectiveProvider == nil || *row.Request.EffectiveProvider != "fake" ||
		row.Request.EffectiveUpstream == nil || *row.Request.EffectiveUpstream != "vendor/large" {
		t.Fatalf("effective target = %+v", row.Request)
	}
	providers := []string{row.Attempts[0].Provider, row.Attempts[1].Provider, row.Attempts[2].Provider, row.Attempts[3].Provider}
	models := []string{row.Attempts[0].Model, row.Attempts[1].Model, row.Attempts[2].Model, row.Attempts[3].Model}
	upstreams := []string{row.Attempts[0].UpstreamModel, row.Attempts[1].UpstreamModel, row.Attempts[2].UpstreamModel, row.Attempts[3].UpstreamModel}
	reasons := []string{row.Attempts[0].Reason, row.Attempts[1].Reason, row.Attempts[2].Reason, row.Attempts[3].Reason}
	if !slices.Equal(providers, []string{"fake", "b", "fake", "fake"}) ||
		!slices.Equal(models, []string{"large", "large", "small", "large"}) ||
		!slices.Equal(upstreams, []string{"vendor/large", "vendor/large", "vendor/small", "vendor/large"}) ||
		!slices.Equal(reasons, []string{"initial", "retryable_http", "retryable_http", "retryable_http"}) {
		t.Fatalf("attempts = %+v", row.Attempts)
	}
	if row.Attempts[3].Status != "completed" || row.Attempts[3].CommitState != "yes" ||
		row.Attempts[3].UpstreamStatus == nil || *row.Attempts[3].UpstreamStatus != http.StatusOK {
		t.Fatalf("retry attempt = %+v", row.Attempts[3])
	}
}

// TestShort429RetryDeadlineBeforeWaitKeepsPriorTerminal pins the deadline
// fence: when the explicit Retry-After cannot fit the request's remaining time,
// the one-time resend is never scheduled and the prior real 429 keeps its own
// original Retry-After.
func TestShort429RetryDeadlineBeforeWaitKeepsPriorTerminal(t *testing.T) {
	var sends short429Sends
	d, st := attemptDispatcherWithProviders(t, 2, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		return short429Response("5"), nil
	}), allocationRealClock)
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	started := time.Now()
	w, err := failoverDispatch(d, ctx, false)
	elapsed := time.Since(started)
	if err == nil || w.Code != http.StatusTooManyRequests {
		t.Fatalf("deadline terminal: status=%d err=%v", w.Code, err)
	}
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("deadline Retry-After = %q, want the prior 5", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("deadline wait = %v, want no pre-resend sleep", elapsed)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake"}) {
		t.Fatalf("real sends = %v, want fake", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("deadline attempts = %+v count=%d", row.Attempts, row.Request.AttemptCount)
	}
}

// TestShort429RetryPreRowCapacityRefusalKeepsPriorTerminal makes the exact retry
// target full while its short wait is pending. The optional resend is refused
// after the plan is exhausted, so the prior real 402 terminal stands and no
// fourth send row or transport call is invented.
func TestShort429RetryPreRowCapacityRefusalKeepsPriorTerminal(t *testing.T) {
	concurrency := 1
	var sends []short429Send
	var d *Dispatcher
	var hold *capacity.Ticket
	d, st := short429InstanceFixture(t, 4, &concurrency, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		key, model := r.Header.Get("Authorization"), dispatchedModel(t, r)
		sends = append(sends, short429Send{key: key, model: model})
		switch {
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/large":
			return short429Response("1"), nil
		case key == "Bearer KEY_b" && model == "vendor/large":
			return short429Response("0"), nil
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/small":
			// The retry target is free now but becomes full before its delayed
			// resend can acquire a fresh capacity slot.
			ticket, acquireErr := d.runtime.Capacity().TryAcquire(
				capacity.Holder{Session: "short429-probe", Route: "build"},
				capacity.Want{Provider: "fake", Model: "large", Tokens: 1},
			)
			if acquireErr != nil || ticket == nil {
				t.Fatalf("occupy retry target: ticket=%v err=%v", ticket, acquireErr)
			}
			hold = ticket
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		default:
			t.Fatalf("unexpected instance target %s %s", key, model)
			return nil, nil
		}
	}))
	t.Cleanup(func() {
		if hold != nil {
			hold.Finish(capacity.Finish{})
		}
	})
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusPaymentRequired {
		t.Fatalf("late-capacity terminal: status=%d err=%v", w.Code, err)
	}
	if want := []short429Send{
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/large"},
		{key: "Bearer KEY_b", model: "vendor/large"},
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/small"},
	}; !slices.Equal(sends, want) {
		t.Fatalf("real sends = %+v, want %+v", sends, want)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 3 || len(row.Attempts) != 3 {
		t.Fatalf("late-capacity attempts = %d/%d, want 3", row.Request.AttemptCount, len(row.Attempts))
	}
	last := row.Attempts[2]
	if last.Provider != "fake" || last.Model != "small" || last.UpstreamStatus == nil || *last.UpstreamStatus != http.StatusPaymentRequired {
		t.Fatalf("prior terminal attempt = %+v", last)
	}
}

type short429DeadlineHook struct {
	context.Context
	visit func()
}

func (c short429DeadlineHook) Deadline() (time.Time, bool) {
	c.visit()
	return c.Context.Deadline()
}

func TestShort429RetryPermitReadCountsTowardWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestID = "00000000000000000000000000000001"
		var sends short429Sends
		d, st := attemptDispatcherWithProviders(t, 2, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends.add(r)
			if len(sends.providers) == 1 {
				return short429Response("1"), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		}))
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		checks := 0
		w, err := failoverDispatch(d, short429DeadlineHook{ctx, func() {
			if len(sends.providers) != 1 || checks >= 2 {
				return
			}
			rows, err := st.ReadAttempts(context.Background(), requestID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].FinishedAtMS == nil {
				return
			}
			checks++
			if checks == 2 {
				// The preflight has passed and the permit read is taking its
				// bounded child context. Spend part of the request deadline
				// here, before the real read returns the durable row.
				time.Sleep(750 * time.Millisecond)
			}
		}}, false)
		if checks != 2 {
			t.Fatal("did not exercise the durable permit read")
		}
		if err != nil || w.Code != http.StatusOK || !slices.Equal(sends.sequence(), []string{"fake", "fake"}) {
			t.Fatalf("retry after slow permit read: status=%d sends=%v err=%v", w.Code, sends.sequence(), err)
		}
		if elapsed := time.Since(started); elapsed != time.Second {
			t.Fatalf("elapsed = %v, want the original one-second ready time", elapsed)
		}
	})
}

func TestShort429RetryPostRowCapacityRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, code, status, attemptCode string
		httpStatus                      int
	}{
		{"full", gateway.CodeUpstreamRateLimited, "failed", "provider_capacity_full", http.StatusTooManyRequests},
		{"cancelled", gateway.CodeCancelled, "cancelled", gateway.CodeCancelled, 499},
		{"deadline", gateway.CodeUpstreamTimeout, "failed", gateway.CodeUpstreamTimeout, http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const requestID = "00000000000000000000000000000001"
				var sends []string
				d, st := short429InstanceFixture(t, 4, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					model := dispatchedModel(t, r)
					sends = append(sends, model)
					if model == "vendor/small" {
						return short429Response("1"), nil
					}
					return hotResponse(http.StatusPaymentRequired, `{}`), nil
				}))
				d.capacityWaitBudget = time.Second
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.name == "deadline" {
					var end context.CancelFunc
					ctx, end = context.WithTimeout(ctx, 1500*time.Millisecond)
					defer end()
				}
				engine := d.runtime.Capacity()
				graph := d.runtime.Load().Graph()
				projection := graph.UpstreamConfig()
				projection.AccountExclusive = false
				engine.Publish(graph.CapacityConfig(), projection)
				var other *capacity.Ticket
				defer func() { finishCapacity(other, capacity.Finish{}) }()
				d.stallWatch = func(_ context.Context, sel *session.RequestSelection, _ session.StalledCommitGate, _ context.CancelCauseFunc) func() {
					if len(sends) == 3 {
						rows, err := st.ReadAttempts(context.Background(), requestID)
						if err != nil || len(rows) != 4 || rows[3].Status != "inflight" || sel.Route.ModelID != "small" {
							t.Fatalf("expected open exact retry row before revocation: %v, %v", rows, err)
						}
						// Enabling account exclusivity revokes the pending send
						// while this differently keyed same-origin send is live.
						other, err = engine.TryAcquire(capacity.Holder{Session: "other"}, capacity.Want{
							Provider: "fake", Model: "small", Origin: projection.ProviderUpstreams["fake"], CredentialDigest: credentials.CredentialDigest("different-synthetic-key"),
						})
						if err != nil || other == nil {
							t.Fatalf("acquire competing send: %v", err)
						}
						other.Dispatched()
						projection.AccountExclusive = true
						engine.Publish(graph.CapacityConfig(), projection)
						if tc.name == "cancelled" {
							time.AfterFunc(10*time.Millisecond, cancel)
						}
					}
					return func() {}
				}
				w, err := failoverDispatch(d, ctx, false)
				var dispatchErr *Error
				if !errors.As(err, &dispatchErr) || dispatchErr.Code != tc.code || dispatchErr.Status != tc.httpStatus {
					t.Errorf("terminal = %+v, want %s/%d", err, tc.code, tc.httpStatus)
				}
				wantRetryAfter := ""
				if tc.name == "full" {
					wantRetryAfter = "1"
				}
				if got := w.Header().Get("Retry-After"); got != wantRetryAfter {
					t.Errorf("Retry-After = %q, want %q", got, wantRetryAfter)
				}
				if !slices.Equal(sends, []string{"vendor/large", "vendor/large", "vendor/small"}) {
					t.Fatalf("real sends = %v, want only the three original sends", sends)
				}
				row, err := st.ReadHistoryDetail(context.Background(), requestID)
				if err != nil || row.Request.AttemptCount != 4 || len(row.Attempts) != 4 {
					t.Fatalf("expected four durable rows: %+v, %v", row, err)
				}
				previous, retry := row.Attempts[2], row.Attempts[3]
				if previous.UpstreamStatus == nil || *previous.UpstreamStatus != 429 || retry.UpstreamStatus != nil ||
					retry.FinishedAtMS == nil || retry.CommitState != "no" || retry.DispatchStarted == nil || *retry.DispatchStarted ||
					retry.Status != tc.status || retry.ErrorCode == nil || *retry.ErrorCode != tc.attemptCode {
					t.Fatalf("prior and unsent retry rows: %+v / %+v", previous, retry)
				}
				if row.Request.Status != tc.status || row.Request.ErrorCode == nil || *row.Request.ErrorCode != tc.code {
					t.Fatalf("request terminal: %+v", row.Request)
				}
			})
		})
	}
}

// TestShort429RetryIgnoresNon429Rejection pins the recording boundary: a 503
// carrying the same structured rate-limit vocabulary and a valid short hint is
// still not a real 429, so no extra same-target send happens.
func TestShort429RetryIgnoresNon429Rejection(t *testing.T) {
	var sends short429Sends
	d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.add(r)
		if r.Header.Get("Authorization") == "Bearer C1_FAKE_SECRET" {
			resp := hotResponse(http.StatusServiceUnavailable, `{"error":{"code":"rate_limit_exceeded"}}`)
			resp.Header.Set("Retry-After", "0")
			return resp, nil
		}
		return hotResponse(http.StatusPaymentRequired, `{}`), nil
	}), allocationRealClock)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusPaymentRequired {
		t.Fatalf("non-429 terminal: status=%d err=%v", w.Code, err)
	}
	if got := sends.sequence(); !slices.Equal(got, []string{"fake", "b"}) {
		t.Fatalf("real sends = %v, want fake,b", got)
	}
}

// TestShort429RetryInstanceBindsExactModel isolates the (provider, model)
// binding: the first frozen target is terminal, the eligible short 429 belongs
// to the same provider's other model, and the resumed send must use that exact
// model instead of the initial public model.
func TestShort429RetryInstanceBindsExactModel(t *testing.T) {
	var sends []short429Send
	var smallCalls atomic.Int64
	d, st := short429InstanceFixture(t, 4, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		key, model := r.Header.Get("Authorization"), dispatchedModel(t, r)
		sends = append(sends, short429Send{key: key, model: model})
		switch {
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/large":
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		case key == "Bearer KEY_b" && model == "vendor/large":
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		case key == "Bearer C1_FAKE_SECRET" && model == "vendor/small":
			if smallCalls.Add(1) == 1 {
				return short429Response("0"), nil
			}
			return instanceOK(model), nil
		default:
			t.Fatalf("unexpected instance target %s %s", key, model)
			return nil, nil
		}
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("exact-model terminal: status=%d err=%v", w.Code, err)
	}
	want := []short429Send{
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/large"},
		{key: "Bearer KEY_b", model: "vendor/large"},
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/small"},
		{key: "Bearer C1_FAKE_SECRET", model: "vendor/small"},
	}
	if !slices.Equal(sends, want) {
		t.Fatalf("real sends = %+v, want %+v", sends, want)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 4 || len(row.Attempts) != 4 {
		t.Fatalf("exact-model attempts = %d/%d, want 4", row.Request.AttemptCount, len(row.Attempts))
	}
	if row.Attempts[3].Provider != "fake" || row.Attempts[3].Model != "small" || row.Attempts[3].UpstreamModel != "vendor/small" {
		t.Fatalf("exact-model retry attempt = %+v", row.Attempts[3])
	}
}
