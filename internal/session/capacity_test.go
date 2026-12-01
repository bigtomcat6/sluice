package session

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/usage"
)

func capacityView(t testing.TB, in configured.GraphInput, revision string) *configured.View {
	t.Helper()
	view, err := configured.NewView(hotGraph(t, in), nil, revision)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func capacitySelection(hash string, route configured.Route) *RequestSelection {
	return &RequestSelection{
		SessionHMAC: hash,
		Route:       route,
		failover:    &failoverRequest{original: gateway.ValidatedRequest{Body: []byte("x")}},
		state:       &turnState{},
	}
}

func requestOfSize(t *testing.T, size int) gateway.ValidatedRequest {
	t.Helper()
	const prefix = `{"model":"router","messages":[{"role":"user","content":"`
	const suffix = `"}]}`
	if size < len(prefix)+len(suffix) {
		t.Fatalf("size %d is too small for a valid request", size)
	}
	raw := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
	if len(raw) != size {
		t.Fatalf("request size %d, want %d", len(raw), size)
	}
	request, err := gateway.ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func freezeAttemptsInput(t *testing.T) (*configured.Graph, configured.Route) {
	t.Helper()
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	for _, id := range []string{"p1", "p2", "u"} {
		in.Providers = append(in.Providers, configured.ProviderSpec{
			ID: id, Name: id, API: "openai-compatible", BaseURL: "https://" + id + ".example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: strings.ToUpper(id) + "_KEY"},
			Models:     map[string]configured.ModelSpec{"m": {Limit: configured.Limit{Context: 8192, Output: 4096}}},
		})
	}
	in.Endpoints = []configured.EndpointSpec{{ID: "e", Model: "m", Models: []string{"m"}, Default: "p1", Upstreams: []configured.Upstream{
		{Provider: "p1", Model: "m"}, {Provider: "p2", Model: "m"}, {Provider: "u", Model: "m"},
	}}}
	graph := hotGraph(t, in)
	route, err := graph.Route("e", "p1")
	if err != nil {
		t.Fatal(err)
	}
	return graph, route
}

func TestFreezeAttemptsMovesHotSecond(t *testing.T) {
	graph, route := freezeAttemptsInput(t)
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	for _, tc := range []struct {
		name    string
		hot     string
		want    []string
		wantHot string
	}{
		{name: "hot moves to second", hot: "u", want: []string{"p1", "u", "p2"}, wantHot: "u"},
		{name: "hot is the start point", hot: "p1", want: []string{"p1", "p2", "u"}, wantHot: "p1"},
		{name: "hot is not a candidate", hot: "missing", want: []string{"p1", "p2", "u"}, wantHot: ""},
		{name: "no hot provider", hot: "", want: []string{"p1", "p2", "u"}, wantHot: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frozen := freezeAttempts(request, route, []string{"p1", "p2", "u"}, 4, graph, tc.hot, 0, nil)
			selection := &RequestSelection{failover: frozen, Route: route}
			if got := selection.FailoverCandidates(); !reflectDeepEqual(got, tc.want) {
				t.Fatalf("candidates %v, want %v", got, tc.want)
			}
			if got := selection.HotProvider(); got != tc.wantHot {
				t.Fatalf("hot provider %q, want %q", got, tc.wantHot)
			}
		})
	}
}

func reflectDeepEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestBeginHotProvider(t *testing.T) {
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	t.Run("successful answer inside TTL", func(t *testing.T) {
		h := failoverHarness(t)
		first := h.begin(t, "user")
		h.r.RecordAnswered(first, "b", h.now.Add(-100*time.Second))
		h.r.End(first, h.now, nil, false)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "b" {
			t.Fatalf("hot provider %q, want b", got)
		}
	})

	t.Run("outside TTL", func(t *testing.T) {
		h := failoverHarness(t)
		first := h.begin(t, "user")
		h.r.RecordAnswered(first, "b", h.now.Add(-301*time.Second))
		h.r.End(first, h.now, nil, false)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "" {
			t.Fatalf("expired answer left hot provider %q", got)
		}
	})

	t.Run("forgotten", func(t *testing.T) {
		h := failoverHarness(t)
		first := h.begin(t, "user")
		h.r.RecordAnswered(first, "b", h.now.Add(-100*time.Second))
		h.r.ForgetAnswered(first)
		h.r.End(first, h.now, nil, false)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "" {
			t.Fatalf("ForgotAnswered left hot provider %q", got)
		}
	})

	t.Run("provider TTL is zero", func(t *testing.T) {
		zero := 0
		h := failoverHarnessTTL(t, &zero)
		first := h.begin(t, "user")
		h.r.RecordAnswered(first, "b", h.now.Add(-100*time.Second))
		h.r.End(first, h.now, nil, false)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "" {
			t.Fatalf("TTL>0 requirement ignored: hot provider %q", got)
		}
	})

	t.Run("recorded model differs", func(t *testing.T) {
		h := failoverHarness(t)
		first := h.begin(t, "user")
		h.r.RecordAnswered(first, "b", h.now.Add(-100*time.Second))
		h.r.End(first, h.now, nil, false)
		if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
			t.Fatal(err)
		}
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if next.Route.ModelID != "m2" {
			t.Fatalf("model switch did not apply: %q", next.Route.ModelID)
		}
		if got := next.HotProvider(); got != "" {
			t.Fatalf("answer for another model left hot provider %q", got)
		}
	})

	t.Run("never answered", func(t *testing.T) {
		h := failoverHarness(t)
		first := h.begin(t, "user")
		h.r.End(first, h.now, nil, false)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "" {
			t.Fatalf("binding without an answer became hot provider %q", got)
		}
	})
}

func TestHotProviderIgnoresAdmissionBinding(t *testing.T) {
	t.Run("local ending does not record the bound start", func(t *testing.T) {
		h := failoverHarness(t)
		if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
			t.Fatal(err)
		}
		first := h.begin(t, "user")
		if first.Route.ProviderID != "b" {
			t.Fatalf("start %q, want b", first.Route.ProviderID)
		}
		h.r.End(first, h.now, nil, true)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if next.Route.ProviderID != "b" {
			t.Fatalf("binding did not start at b: %q", next.Route.ProviderID)
		}
		if got := next.HotProvider(); got != "" {
			t.Fatalf("admission binding became hot provider %q", got)
		}
	})

	t.Run("a cancelled later start does not erase the last answer", func(t *testing.T) {
		h := failoverHarness(t)
		if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
			t.Fatal(err)
		}
		first := h.begin(t, "user")
		if first.Route.ProviderID != "b" {
			t.Fatalf("start %q, want b", first.Route.ProviderID)
		}
		h.r.RecordAnswered(first, "b", h.now.Add(-10*time.Second))
		h.r.End(first, h.now, nil, false)
		if _, err := h.r.Pin(context.Background(), "build", "a", ""); err != nil {
			t.Fatal(err)
		}
		cancelled := h.begin(t, "user")
		if cancelled.Route.ProviderID != "a" {
			t.Fatalf("second start %q, want a", cancelled.Route.ProviderID)
		}
		h.r.End(cancelled, h.now, nil, true)
		next := h.begin(t, "user")
		defer h.r.End(next, h.now, nil, false)
		if got := next.HotProvider(); got != "b" {
			t.Fatalf("cancelled start erased the hot provider: %q", got)
		}
	})
}

func TestHotProviderFreezesCacheExpiry(t *testing.T) {
	h := failoverHarness(t)
	first := h.begin(t, "user")
	answeredAt := h.now.Add(-100 * time.Second)
	h.r.RecordAnswered(first, "b", answeredAt)
	h.r.End(first, h.now, nil, false)

	next := h.begin(t, "user")
	defer h.r.End(next, h.now, nil, false)
	if got := next.HotProvider(); got != "b" {
		t.Fatalf("hot provider %q, want b", got)
	}
	want := answeredAt.Add(300 * time.Second)
	if got := next.HotCacheExpiresAt(); !got.Equal(want) {
		t.Fatalf("frozen cache expiry = %v, want %v", got, want)
	}

	// A later TTL read must not retarget this already-frozen request.
	short := 30
	doc := c2Document()
	doc.Providers[1].CacheTTLSeconds = &short
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	h.update(t, doc)
	if got := next.HotCacheExpiresAt(); !got.Equal(want) {
		t.Fatalf("later TTL read retargeted the frozen expiry: %v, want %v", got, want)
	}
}

func TestRecordAnsweredKeepsLatest(t *testing.T) {
	h := failoverHarness(t)
	hash := strings.Repeat("a", 64)
	early, _, err := h.r.Begin(context.Background(), "build", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	late, _, err := h.r.Begin(context.Background(), "build", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	h.r.RecordAnswered(late, "b", h.now)
	h.r.RecordAnswered(early, "a", h.now.Add(-10*time.Second))
	next := h.begin(t, "user")
	defer h.r.End(next, h.now, nil, false)
	if got := next.HotProvider(); got != "b" {
		t.Fatalf("hot provider %q, want the later answer b", got)
	}
	h.r.End(early, h.now, nil, false)
	h.r.End(late, h.now, nil, false)
}

func TestEstimatedTokensUsesSessionRatio(t *testing.T) {
	state := &turnState{}
	fourThousand := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 4000)},
		state:    state,
	}
	if got := fourThousand.EstimatedTokens(); got != 1000 {
		t.Fatalf("default estimate %d, want 1000", got)
	}

	threeThousand := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 3000)},
		state:    state,
	}
	router := &Router{}
	router.RecordTokenRatio(threeThousand, 1500)
	if got := fourThousand.EstimatedTokens(); got != 2000 {
		t.Fatalf("session ratio estimate %d, want 2000", got)
	}

	router.RecordTokenRatio(threeThousand, 0)
	if got := fourThousand.EstimatedTokens(); got != 2000 {
		t.Fatalf("zero prompt tokens overwrote the ratio: %d", got)
	}

	empty := &RequestSelection{failover: &failoverRequest{}, state: &turnState{}}
	if got := empty.EstimatedTokens(); got != 1 {
		t.Fatalf("empty estimate %d, want the one-token floor", got)
	}
}

func TestCapacityHoldSpec(t *testing.T) {
	finished := hotTime
	toolCalls, stop := "tool_calls", "stop"

	st, _ := hotStore(t)
	in := hotInput()
	in.Providers[1].CacheTTLSeconds = 30
	router := hotNew(t, hotRuntime(t, in), st)

	hold := router.CapacityHold("a", &toolCalls, finished)
	if hold == nil {
		t.Fatal("missing hold for a live provider")
	}
	if !hold.ExpiresAt.Equal(finished.Add(300 * time.Second)) {
		t.Fatalf("expiry %v, want %v", hold.ExpiresAt, finished.Add(300*time.Second))
	}
	if !hold.StrongUntil.Equal(finished.Add(60 * time.Second)) {
		t.Fatalf("strong until %v, want %v", hold.StrongUntil, finished.Add(60*time.Second))
	}

	short := router.CapacityHold("b", &toolCalls, finished)
	if short == nil {
		t.Fatal("missing hold for the short TTL provider")
	}
	if !short.StrongUntil.Equal(finished.Add(30*time.Second)) || !short.ExpiresAt.Equal(finished.Add(30*time.Second)) {
		t.Fatalf("short hold %+v, want 30s strong/expiry", short)
	}

	weak := router.CapacityHold("a", &stop, finished)
	if weak == nil || !weak.StrongUntil.IsZero() || !weak.ExpiresAt.Equal(finished.Add(300*time.Second)) {
		t.Fatalf("non-tool_calls hold %+v, want weak 300s", weak)
	}

	if hold := router.CapacityHold("missing", &toolCalls, finished); hold != nil {
		t.Fatalf("removed provider returned hold %+v", hold)
	}

	zeroSt, _ := hotStore(t)
	zeroIn := hotInput()
	zeroIn.Providers[1].CacheTTLSeconds = 0
	zeroRouter := hotNew(t, hotRuntime(t, zeroIn), zeroSt)
	if hold := zeroRouter.CapacityHold("b", &toolCalls, finished); hold != nil {
		t.Fatalf("zero-TTL provider returned hold %+v", hold)
	}
}

func TestForgetAnsweredDropsHold(t *testing.T) {
	st, _ := hotStore(t)
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	in.Providers[0].Capacity = capacity.Limits{Concurrency: 1}
	router := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), st)
	hash := strings.Repeat("a", 64)

	selection, _, err := router.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	router.RecordAnswered(selection, "a", hotTime.Add(-10*time.Second))
	ticket, err := router.AcquireCapacity(selection, selection.Route)
	if err != nil || ticket == nil {
		t.Fatalf("initial capacity ticket: %v %v", ticket, err)
	}
	ticket.Dispatched()
	reason := "tool_calls"
	hold := router.CapacityHold("a", &reason, hotTime)
	if hold == nil {
		t.Fatal("missing hold")
	}
	ticket.Finish(capacity.Finish{Hold: hold})
	router.End(selection, hotTime, nil, true)

	other := capacitySelection("other-session", selection.Route)
	var full *capacity.Full
	if _, err := router.AcquireCapacity(other, selection.Route); !errors.As(err, &full) {
		t.Fatalf("End(failed=true) dropped the hold: %v", err)
	}

	next, _, err := router.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if got := next.HotProvider(); got != "a" {
		t.Fatalf("End(failed=true) dropped the hot provider: %q", got)
	}

	router.ForgetAnswered(next)
	ticket2, err := router.AcquireCapacity(other, selection.Route)
	if err != nil || ticket2 == nil {
		t.Fatalf("ForgetAnswered did not drop the hold: %v %v", ticket2, err)
	}
	ticket2.Finish(capacity.Finish{})

	third := hBegin(t, router, hash)
	defer router.End(next, hotTime, nil, false)
	defer router.End(third, hotTime, nil, false)
	if got := third.HotProvider(); got != "" {
		t.Fatalf("ForgetAnswered did not clear the hot provider: %q", got)
	}
}

func hBegin(t *testing.T, router *Router, hash string) *RequestSelection {
	t.Helper()
	selection, _, err := router.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	return selection
}

func TestRuntimePublishUpdatesCapacity(t *testing.T) {
	inOne := hotInput()
	inOne.Providers[0].Capacity = capacity.Limits{Concurrency: 1}
	inTwo := hotInput()
	inTwo.Providers[0].Capacity = capacity.Limits{Concurrency: 2}
	first := capacityView(t, inOne, strings.Repeat("1", 64))
	second := capacityView(t, inTwo, strings.Repeat("2", 64))
	runtime := NewRuntime(first)
	st, _ := hotStore(t)
	router := hotNew(t, runtime, st)
	route, err := router.graph().Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}

	one := capacitySelection("one", route)
	firstTicket, err := router.AcquireCapacity(one, route)
	if err != nil || firstTicket == nil {
		t.Fatalf("first ticket: %v %v", firstTicket, err)
	}
	two := capacitySelection("two", route)
	var full *capacity.Full
	if _, err := router.AcquireCapacity(two, route); !errors.As(err, &full) {
		t.Fatalf("limit 1 did not reject the second ticket: %v", err)
	}

	runtime.MutationMu.Lock()
	runtime.publishCandidate(second)
	runtime.MutationMu.Unlock()
	secondTicket, err := router.AcquireCapacity(two, route)
	if err != nil || secondTicket == nil {
		t.Fatalf("published limit 2 did not admit the second ticket: %v %v", secondTicket, err)
	}
	firstTicket.Finish(capacity.Finish{})
	secondTicket.Finish(capacity.Finish{})
}

func TestRuntimeCapacityInstalledOnce(t *testing.T) {
	runtime := NewRuntime(hotView(t, hotInput()))
	st, _ := hotStore(t)
	if _, err := NewRouter(RouterDeps{Runtime: runtime, Store: st}); err != nil {
		t.Fatal(err)
	}
	first := runtime.Capacity()
	if first == nil {
		t.Fatal("NewRouter did not install a capacity engine")
	}
	if _, err := NewRouter(RouterDeps{Runtime: runtime, Store: st}); err != nil {
		t.Fatal(err)
	}
	if second := runtime.Capacity(); second != first {
		t.Fatalf("second NewRouter replaced the engine: %p != %p", second, first)
	}
}

// A writer waiting for DecisionRW must not block the lock-free capacity getter.
// A getter that took a nested read lock would deadlock here because Go's
// RWMutex blocks new readers once a writer is queued.
func TestRuntimeCapacityGetterDoesNotBlockBehindWriter(t *testing.T) {
	runtime := NewRuntime(hotView(t, hotInput()))
	st, _ := hotStore(t)
	if _, err := NewRouter(RouterDeps{Runtime: runtime, Store: st}); err != nil {
		t.Fatal(err)
	}

	runtime.DecisionRW.RLock()
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(entered)
		runtime.MutationMu.Lock()
		runtime.DecisionRW.Lock()
		runtime.DecisionRW.Unlock()
		runtime.MutationMu.Unlock()
		close(done)
	}()
	<-entered
	time.Sleep(20 * time.Millisecond)

	got := make(chan *capacity.Engine, 1)
	go func() { got <- runtime.Capacity() }()
	select {
	case engine := <-got:
		if engine == nil {
			runtime.DecisionRW.RUnlock()
			<-done
			t.Fatal("capacity engine is nil")
		}
	case <-time.After(2 * time.Second):
		runtime.DecisionRW.RUnlock()
		<-done
		t.Fatal("Runtime.Capacity blocked behind a pending publication")
	}
	runtime.DecisionRW.RUnlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not acquire DecisionRW")
	}
}

func waitForTimers(t *testing.T, clock *stallClock, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clock.active() != want {
		if time.Now().After(deadline) {
			t.Fatalf("active timers %d, want %d", clock.active(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWaitCapacityCancelNoLeak(t *testing.T) {
	in := hotInput()
	in.Providers[0].Capacity = capacity.Limits{Concurrency: 1}
	clock := &stallClock{at: hotTime}
	st, _ := hotStore(t)
	runtime := NewRuntime(capacityView(t, in, strings.Repeat("f", 64)))
	router, err := NewRouter(RouterDeps{Runtime: runtime, Store: st, Now: clock.now, AfterFunc: clock.after})
	if err != nil {
		t.Fatal(err)
	}
	route, err := router.graph().Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}

	holder := capacitySelection("holder", route)
	ticket, err := router.AcquireCapacity(holder, route)
	if err != nil || ticket == nil {
		t.Fatalf("occupying ticket: %v %v", ticket, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	type waitResult struct {
		provider string
		ticket   *capacity.Ticket
		err      error
	}
	cancelled := make(chan waitResult, 1)
	go func() {
		provider, ticket, err := router.WaitCapacity(ctx, capacitySelection("cancel", route), []string{"a"}, clock.now().Add(10*time.Second))
		cancelled <- waitResult{provider: provider, ticket: ticket, err: err}
	}()
	waitForTimers(t, clock, 1)
	cancel()
	result := <-cancelled
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("cancelled wait error %v", result.err)
	}
	waitForTimers(t, clock, 0)

	granted := make(chan waitResult, 1)
	grantCtx, grantCancel := context.WithCancel(context.Background())
	defer grantCancel()
	go func() {
		provider, ticket, err := router.WaitCapacity(grantCtx, capacitySelection("grant", route), []string{"a"}, clock.now().Add(10*time.Second))
		granted <- waitResult{provider: provider, ticket: ticket, err: err}
	}()
	waitForTimers(t, clock, 1)
	ticket.Finish(capacity.Finish{})
	result = <-granted
	if result.err != nil || result.provider != "a" || result.ticket == nil {
		t.Fatalf("wait grant: provider=%q ticket=%v err=%v", result.provider, result.ticket, result.err)
	}
	result.ticket.Finish(capacity.Finish{})
	waitForTimers(t, clock, 0)

	last := capacitySelection("last", route)
	lastTicket, err := router.AcquireCapacity(last, route)
	if err != nil || lastTicket == nil {
		t.Fatalf("cancelled waiter leaked capacity: %v %v", lastTicket, err)
	}
	lastTicket.Finish(capacity.Finish{})
}

// TestEstimatedTokensSaturatesFloatBoundary pins the estimate's conversion
// boundary. Rounded float64 arithmetic can project a complete int64 prompt
// count onto 2^63, which int64 conversion on amd64 wraps negative and the
// one-token floor then turns into a bogus one-token estimate. The estimate
// must saturate instead.
func TestEstimatedTokensSaturatesFloatBoundary(t *testing.T) {
	u, state, err := usage.NormalizeChat([]byte(`{"prompt_tokens":9223372036854775807,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}`))
	if err != nil || state != usage.UsageComplete {
		t.Fatalf("usage boundary=%+v %s %v", u, state, err)
	}
	if u.PromptTokens == nil || *u.PromptTokens != math.MaxInt64 {
		t.Fatalf("prompt tokens %v, want the complete int64 maximum", u.PromptTokens)
	}

	recorded := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 4000)},
		state:    &turnState{},
	}
	router := &Router{}
	router.RecordTokenRatio(recorded, *u.PromptTokens)
	for _, tc := range []struct {
		name string
		body int
		want int64
	}{
		{name: "same body saturates", body: 4000, want: math.MaxInt64},
		{name: "larger body saturates", body: 4001, want: math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &RequestSelection{
				failover: &failoverRequest{original: requestOfSize(t, tc.body)},
				state:    recorded.state,
			}
			if got := next.EstimatedTokens(); got != tc.want {
				t.Fatalf("estimate %d, want saturation %d; negative wrap would have become 1", got, tc.want)
			}
		})
	}

	// Below the float boundary the projection must keep its exact ceiling.
	// 4001 bytes at a 1/4 ratio is 1000.25, so 1001; this is the ordinary path,
	// not the saturated one.
	quarter := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 4001)},
		state:    &turnState{},
	}
	if got := quarter.EstimatedTokens(); got != 1001 {
		t.Fatalf("default ceil estimate %d, want 1001", got)
	}
	oneTokenFloor := &RequestSelection{failover: &failoverRequest{}, state: &turnState{}}
	if got := oneTokenFloor.EstimatedTokens(); got != 1 {
		t.Fatalf("empty estimate %d, want the one-token floor", got)
	}
}

// TestAcquireCapacityRefusesSaturatedEstimate is the admission consequence of
// the same boundary: with one token already used in a 100 token/s window, a
// saturated estimate must be Full, never a wrapped one-token admission.
func TestAcquireCapacityRefusesSaturatedEstimate(t *testing.T) {
	in := hotInput()
	in.Providers[0].Capacity = capacity.Limits{Rates: []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 100}}}
	st, _ := hotStore(t)
	router := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), st)
	route, err := router.graph().Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}

	seed, err := router.runtime.Capacity().TryAcquire(capacity.Holder{Session: "other", Route: route.EndpointID}, capacity.Want{Provider: "a", Model: route.ModelID, Tokens: 1})
	if err != nil {
		t.Fatal(err)
	}
	seed.Dispatched()
	seed.Finish(capacity.Finish{})

	saturated := capacitySelection("saturated", route)
	saturated.failover.original = requestOfSize(t, 4000)
	router.RecordTokenRatio(saturated, math.MaxInt64)
	ticket, err := router.AcquireCapacity(saturated, route)
	if ticket != nil {
		ticket.Finish(capacity.Finish{})
	}
	var full *capacity.Full
	if !errors.As(err, &full) {
		t.Fatalf("a used 100-token rate window admitted estimate %d: ticket=%v err=%v; want Full", saturated.EstimatedTokens(), ticket != nil, err)
	}
}

// TestEstimatedTokensSaturatesHighRatio keeps the saturation reachable through
// the ordinary ratio seam, not only the amd64 float rounding of MaxInt64: a
// compact body can carry a large prompt count and a later body then multiplies
// past int64. The ratio is finite and positive, so this is a real estimate
// rather than a malformed one.
func TestEstimatedTokensSaturatesHighRatio(t *testing.T) {
	compact := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 400)},
		state:    &turnState{},
	}
	router := &Router{}
	router.RecordTokenRatio(compact, math.MaxInt64)
	next := &RequestSelection{
		failover: &failoverRequest{original: requestOfSize(t, 4001)},
		state:    compact.state,
	}
	if got := next.EstimatedTokens(); got != math.MaxInt64 {
		t.Fatalf("high-ratio estimate %d, want saturation %d", got, math.MaxInt64)
	}
}
