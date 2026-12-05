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
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// capacityClock drives both the dispatcher's now seam and the capacity engine
// timers. advance releases due callbacks; no test sleeps on wall time.
type capacityClock struct {
	mu      sync.Mutex
	at      time.Time
	timers  []*capacityTimer
	armed   chan struct{}
	changed chan struct{}
	seq     uint64
	seen    uint64
}

type capacityTimer struct {
	at      time.Time
	fn      func()
	seq     uint64
	stopped bool
}

func newCapacityClock(at time.Time) *capacityClock {
	return &capacityClock{at: at, armed: make(chan struct{}, 64), changed: make(chan struct{})}
}

// notifyLocked wakes every observer that is waiting on a timer-state change.
// The channel is closed and replaced under the clock mutex, so a registration
// cannot be lost between a waiter's state check and its block.
func (c *capacityClock) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *capacityClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *capacityClock) after(d time.Duration, fn func()) func() {
	c.mu.Lock()
	c.seq++
	timer := &capacityTimer{at: c.at.Add(d), fn: fn, seq: c.seq}
	c.timers = append(c.timers, timer)
	// Publish the edge before the state observer can see the timer, so
	// waitArmed's latch cannot miss a registration that has already happened.
	select {
	case c.armed <- struct{}{}:
	default:
	}
	c.notifyLocked()
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		timer.stopped = true
		c.notifyLocked()
		c.mu.Unlock()
	}
}

func (c *capacityClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	var due []func()
	for _, timer := range c.timers {
		if !timer.stopped && !timer.at.After(c.at) {
			timer.stopped = true
			due = append(due, timer.fn)
		}
	}
	if len(due) > 0 {
		c.notifyLocked()
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

func (c *capacityClock) drainArmed() {
	for {
		select {
		case <-c.armed:
		default:
			return
		}
	}
}

// waitArmed waits until a live timer was registered after the previous
// observation. It reads the registration itself rather than only the edge
// notification, so a caller that drains after the dispatch goroutine already
// armed the clock cannot consume the only proof that the wait exists.
func (c *capacityClock) waitArmed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		var live uint64
		for _, timer := range c.timers {
			if !timer.stopped && timer.seq > c.seen && timer.seq > live {
				live = timer.seq
			}
		}
		if live > 0 {
			c.seen = live
			c.mu.Unlock()
			// Keep the edge channel's old one-signal-per-wait contract for the
			// tests that select on it directly. The drain may already have
			// consumed this edge; the state check above is the authority.
			select {
			case <-c.armed:
			default:
			}
			return
		}
		changed := c.changed
		c.mu.Unlock()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("capacity wait was not registered")
			return
		}
		select {
		case <-changed:
		case <-time.After(remaining):
			t.Fatal("capacity wait was not registered")
			return
		}
	}
}

// waitForTimerAfter observes a live dispatcher/engine timer at or after at.
// It is used when the assertion depends on a request having re-registered with
// its extended deadline; only the dispatcher's own next wait creates it.
func (c *capacityClock) waitForTimerAfter(t *testing.T, at time.Time) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		found := false
		for _, timer := range c.timers {
			if !timer.stopped && !timer.at.Before(at) {
				found = true
				break
			}
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("no live timer at or after %v", at)
			return
		}
		select {
		case <-changed:
		case <-time.After(remaining):
			t.Fatalf("no live timer at or after %v", at)
			return
		}
	}
}

func (c *capacityClock) timerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, timer := range c.timers {
		if !timer.stopped {
			n++
		}
	}
	return n
}

// TestCapacityClockWaitArmedSurvivesStaleDrain pins the observation contract
// deterministically: after() has fully published its registration (including
// the armed edge by the old helper), a stale drain consumes that only edge, and
// waitArmed must still observe the live timer. Against the old edge-only helper
// this blocks and fails; it cannot depend on a scheduling race.
func TestCapacityClockWaitArmedSurvivesStaleDrain(t *testing.T) {
	clock := newCapacityClock(time.Unix(433500, 0))
	stop := clock.after(time.Second, func() {})
	defer stop()
	clock.drainArmed()
	clock.waitArmed(t)
}

func capacityRouterPath() string { return filepath.Join(os.Getenv("HOME"), "router.json") }

// capacityLimitPublisher wraps the existing compileCandidate seam so a test
// mutates the candidate document's limits before the real compiler sees it.
// Publications still go through Router.PutConfig; no test-only publication API
// is added to Runtime or the control wire.
type capacityLimitPublisher struct {
	mu     sync.Mutex
	mutate func(*credentials.RouterDocument)
}

func (p *capacityLimitPublisher) install(s *seams) {
	real := s.compileCandidate
	if real == nil {
		return
	}
	s.compileCandidate = func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
		p.mu.Lock()
		mutate := p.mutate
		p.mu.Unlock()
		if mutate != nil {
			mutate(&doc)
		}
		return real(doc, revision)
	}
}

func (p *capacityLimitPublisher) set(mutate func(*credentials.RouterDocument)) {
	p.mu.Lock()
	p.mutate = mutate
	p.mu.Unlock()
}

type capacityTransport struct {
	mu    sync.Mutex
	fn    func(*http.Request) (*http.Response, error)
	hosts map[string]int
}

func (t *capacityTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	fn := t.fn
	t.hosts[r.URL.Host]++
	t.mu.Unlock()
	if fn == nil {
		return hotResponse(http.StatusOK, hotOK), nil
	}
	return fn(r)
}

func (t *capacityTransport) set(fn func(*http.Request) (*http.Response, error)) {
	t.mu.Lock()
	t.fn = fn
	t.mu.Unlock()
}

func (t *capacityTransport) count(host string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hosts[host]
}

func (t *capacityTransport) resetHosts() {
	t.mu.Lock()
	t.hosts = map[string]int{}
	t.mu.Unlock()
}

type capacityFixture struct {
	t         *testing.T
	d         *Dispatcher
	st        *store.Store
	clock     *capacityClock
	publisher *capacityLimitPublisher
	transport *capacityTransport
	errMu     sync.Mutex
	pubErr    error
}

func newCapacityFixture(t *testing.T, attempts int, extras, plan []string, clock *capacityClock, options ...func(*seams)) *capacityFixture {
	t.Helper()
	publisher := &capacityLimitPublisher{}
	transport := &capacityTransport{hosts: map[string]int{}}
	d, st := attemptDispatcherWithPlan(t, attempts, extras, plan, transport, func(s *seams) {
		s.now = clock.now
		s.afterFunc = clock.after
		s.capacityWaitBudget = 200 * time.Millisecond
		publisher.install(s)
		for _, option := range options {
			option(s)
		}
	})
	return &capacityFixture{t: t, d: d, st: st, clock: clock, publisher: publisher, transport: transport}
}

func (f *capacityFixture) setPublishErr(err error) {
	f.errMu.Lock()
	f.pubErr = err
	f.errMu.Unlock()
}

func (f *capacityFixture) publishError() error {
	f.errMu.Lock()
	defer f.errMu.Unlock()
	return f.pubErr
}

// publish rewrites the private document only as PutConfig input; the actual
// candidate limits come from the wrapped compileCandidate seam.
func (f *capacityFixture) tryPublish(mutate func(*credentials.RouterDocument)) error {
	doc, err := credentials.ReadRouter(capacityRouterPath())
	if err != nil {
		return err
	}
	f.publisher.set(mutate)
	defer f.publisher.set(nil)
	_, err = f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: f.d.runtime.Load().Revision(),
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
	})
	return err
}

func (f *capacityFixture) publish(mutate func(*credentials.RouterDocument)) {
	f.t.Helper()
	if err := f.tryPublish(mutate); err != nil {
		f.t.Fatal(err)
	}
}

func (f *capacityFixture) limitConcurrency(provider string, concurrency int) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID == provider {
				doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
			}
		}
	})
}

// limitConcurrencyAndTTL publishes both provider fields in one document.
// Separate helpers cannot be layered because each one starts from the same
// private document rather than the last published in-memory view.
func (f *capacityFixture) limitConcurrencyAndTTL(provider string, concurrency, ttl int) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID == provider {
				doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
				doc.Providers[i].CacheTTLSeconds = &ttl
			}
		}
	})
}

func (f *capacityFixture) limitRate(provider, unit, per string, limit int64) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID == provider {
				doc.Providers[i].Limits = &credentials.RouterLimits{Rates: []credentials.RouterRate{{Unit: unit, Per: per, Limit: limit}}}
			}
		}
	})
}

// limitConcurrencyAndRate publishes both scopes in one document so neither
// helper overwrites the other.
func (f *capacityFixture) limitConcurrencyAndRate(provider string, concurrency int, unit, per string, limit int64) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID == provider {
				doc.Providers[i].Limits = &credentials.RouterLimits{
					Concurrency: &concurrency,
					Rates:       []credentials.RouterRate{{Unit: unit, Per: per, Limit: limit}},
				}
			}
		}
	})
}

func (f *capacityFixture) limitModelConcurrency(provider, model string, concurrency int) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID != provider {
				continue
			}
			for j := range doc.Providers[i].Models {
				if doc.Providers[i].Models[j].Model == model {
					doc.Providers[i].Models[j].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
				}
			}
		}
	})
}

func (f *capacityFixture) setCacheTTL(provider string, ttl int) {
	f.publish(func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			if doc.Providers[i].ID == provider {
				doc.Providers[i].CacheTTLSeconds = &ttl
			}
		}
	})
}

func (f *capacityFixture) cooling(provider, retryAfter string) {
	id := fakeHealthIdentity(f.t, f.d, provider, "large", providerKey(provider))
	f.d.health.Begin(id).Finish(testRateLimitResult(retryAfter))
}

func (f *capacityFixture) tryAcquire(session, provider string, tokens int64) (*capacity.Ticket, error) {
	return f.d.runtime.Capacity().TryAcquire(
		capacity.Holder{Session: session, Route: "build"},
		capacity.Want{Provider: provider, Model: "large", Tokens: tokens},
	)
}

func (f *capacityFixture) occupy(session, provider string, tokens int64) *capacity.Ticket {
	f.t.Helper()
	ticket, err := f.tryAcquire(session, provider, tokens)
	if err != nil || ticket == nil {
		f.t.Fatalf("occupy %s/%s: %v %v", session, provider, ticket, err)
	}
	return ticket
}

func (f *capacityFixture) assertAcquirable(session, provider string) {
	f.t.Helper()
	ticket, err := f.tryAcquire(session, provider, 1)
	if err != nil || ticket == nil {
		f.t.Fatalf("%s/%s was not acquirable after refund: %v %v", session, provider, ticket, err)
	}
	ticket.Finish(capacity.Finish{})
}

// assertStrongHold proves a live strong hold without reclaiming it: another
// session cannot take the remaining slot.
func (f *capacityFixture) assertStrongHold(session, provider string) {
	f.t.Helper()
	ticket, err := f.tryAcquire(session, provider, 1)
	var full *capacity.Full
	if ticket != nil || !errors.As(err, &full) {
		f.t.Fatalf("%s/%s strong hold was missing: %v %v", session, provider, ticket, err)
	}
}

func (f *capacityFixture) sessionHash(sessionID string) string {
	f.t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, "build", f.d.secret)
	if err != nil {
		f.t.Fatal(err)
	}
	return hash
}

func (f *capacityFixture) holder(sessionID string) capacity.Holder {
	return capacity.Holder{Session: f.sessionHash(sessionID), Route: "build"}
}

func (f *capacityFixture) dispatchContext(ctx context.Context, sessionID string) capacityResult {
	facts := &requestFacts{}
	ctx = context.WithValue(ctx, requestLogKey{}, facts)
	w, err := failoverDispatchSession(f.d, ctx, false, sessionID)
	return capacityResult{w: w, err: err, facts: facts}
}

func (f *capacityFixture) dispatch(sessionID string) capacityResult {
	f.t.Helper()
	return f.dispatchContext(context.Background(), sessionID)
}

func (f *capacityFixture) dispatchAsync(ctx context.Context, sessionID string) <-chan capacityResult {
	ch := make(chan capacityResult, 1)
	go func() { ch <- f.dispatchContext(ctx, sessionID) }()
	return ch
}

func (f *capacityFixture) dispatchRawAsync(ctx context.Context, sessionID string, raw json.RawMessage) <-chan capacityResult {
	facts := &requestFacts{}
	ctx = context.WithValue(ctx, requestLogKey{}, facts)
	ch := make(chan capacityResult, 1)
	go func() {
		w := httptest.NewRecorder()
		err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{sessionID}}, raw)
		ch <- capacityResult{w: w, err: err, facts: facts}
	}()
	return ch
}

// awaitCapacityResult keeps a broken wait from hanging the package test run.
func awaitCapacityResult(t *testing.T, done <-chan capacityResult) capacityResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("capacity dispatch did not resolve")
		return capacityResult{}
	}
}

type capacityResult struct {
	w     *httptest.ResponseRecorder
	err   error
	facts *requestFacts
}

func (f *capacityFixture) row(res capacityResult) store.TurnRequestRecord {
	f.t.Helper()
	if res.facts.requestID == "" {
		f.t.Fatal("request id was not recorded")
	}
	row, err := f.st.LoadTurnRequest(context.Background(), res.facts.requestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *capacityFixture) history(res capacityResult) store.HistoryDetail {
	f.t.Helper()
	if res.facts.requestID == "" {
		f.t.Fatal("request id was not recorded")
	}
	row, err := f.st.ReadHistoryDetail(context.Background(), res.facts.requestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *capacityFixture) skips(res capacityResult) []store.FailoverSkip {
	f.t.Helper()
	return parseSkips(f.t, f.row(res).FailoverSkips)
}

func (f *capacityFixture) seedHot(sessionID string) {
	f.t.Helper()
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	res := f.dispatch(sessionID)
	if res.err != nil || res.w.Code != http.StatusOK {
		f.t.Fatalf("hot seed: status=%d err=%v", res.w.Code, res.err)
	}
	waitCompletionIdle(f.t, f.d.queue)
}

// newShrinkFixture seeds a live hot answer, occupies real dispatched provider
// work, then publishes the finite provider limit that turns that work into
// shrink excess. The returned tickets stay inflight until the caller finishes
// them.
func newShrinkFixture(t *testing.T, clock *capacityClock, ttl, active, limit int) (*capacityFixture, []*capacity.Ticket) {
	return newShrinkFixtureAttempts(t, clock, ttl, active, limit, 2)
}

func newShrinkFixtureAttempts(t *testing.T, clock *capacityClock, ttl, active, limit, attempts int) (*capacityFixture, []*capacity.Ticket) {
	t.Helper()
	f := newCapacityFixture(t, attempts, []string{"b"}, []string{"fake", "b"}, clock)
	f.seedHot("s1")
	tickets := make([]*capacity.Ticket, 0, active)
	for i := 0; i < active; i++ {
		ticket := f.occupy(fmt.Sprintf("shrink-%d", i), "fake", 1)
		ticket.Dispatched()
		tickets = append(tickets, ticket)
	}
	f.limitConcurrencyAndTTL("fake", limit, ttl)
	f.transport.resetHosts()
	return f, tickets
}

// publishMinInstance turns the existing fixture endpoint into the GUI's
// ordinary min-direct route: two explicit instance leaves on one provider.
// The candidate order stays [large, small]; nothing is reordered by the test.
func (f *capacityFixture) publishMinInstance() {
	f.t.Helper()
	doc, err := credentials.ReadRouter(capacityRouterPath())
	if err != nil {
		f.t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionInstances
	large := credentials.RouterInstanceSpec{ContextLimit: 4000, OutputLimit: 500}
	small := credentials.RouterInstanceSpec{ContextLimit: 8000, OutputLimit: 1000, Tools: true}
	for i := range doc.Providers {
		if doc.Providers[i].ID != "fake" {
			continue
		}
		doc.Providers[i].Models = []credentials.RouterProviderModel{
			{Model: "large", Upstream: "vendor/large", Spec: &large},
			{Model: "small", Upstream: "vendor/small", Spec: &small},
		}
	}
	doc.Links[0].Models = []string{"large", "small"}
	doc.Links[0].Model = "large"
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	doc.Links[0].Attempts = 2
	if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision:  f.d.runtime.Load().Revision(),
		Models:        doc.Models,
		Providers:     doc.Providers,
		Links:         doc.Links,
		RouterVersion: doc.Version,
	}); err != nil {
		f.t.Fatal(err)
	}
}

// seedMinDirect records one successful actual target on the min-direct route.
// A failing first leaf exercises the real instance failover, so the frozen
// affinity names the actually selected leaf rather than an admission default.
func (f *capacityFixture) seedMinDirect(sessionID, successModel string) {
	f.t.Helper()
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		model := dispatchedModel(f.t, r)
		if model != successModel {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK(model), nil
	})
	res := f.dispatch(sessionID)
	if res.err != nil || res.w.Code != http.StatusOK {
		f.t.Fatalf("min-direct seed: status=%d err=%v", res.w.Code, res.err)
	}
	waitCompletionIdle(f.t, f.d.queue)
}

func finishTickets(tickets []*capacity.Ticket) {
	for _, ticket := range tickets {
		ticket.Finish(capacity.Finish{})
	}
}

// shrinkTargetForSession observes the admission-frozen shrink target through a
// fresh selection for the same session key.
func (f *capacityFixture) shrinkTargetForSession(sessionID string) (string, string, time.Time, bool) {
	f.t.Helper()
	hash := f.sessionHash(sessionID)
	sel, _, err := f.d.router.Begin(context.Background(), "build", hash, mustFailoverValidated(f.t), f.d.now())
	if err != nil {
		f.t.Fatal(err)
	}
	defer f.d.router.End(sel, f.d.now(), nil, false)
	return sel.ShrinkCacheTarget()
}

// hotForSession observes the memory-only hot provider through a fresh
// selection for the same session key.
func (f *capacityFixture) hotForSession(sessionID string) string {
	f.t.Helper()
	hash := f.sessionHash(sessionID)
	sel, _, err := f.d.router.Begin(context.Background(), "build", hash, mustFailoverValidated(f.t), f.d.now())
	if err != nil {
		f.t.Fatal(err)
	}
	defer f.d.router.End(sel, f.d.now(), nil, false)
	return sel.HotProvider()
}

// TestCapacitySkipDoesNotCountAttempt: a concurrency-full start provider is a
// capacity skip, not a real attempt, and the request sends once to B.
func TestCapacitySkipDoesNotCountAttempt(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(400000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("other", "fake", 1)
	defer occupant.Finish(capacity.Finish{})

	res := f.dispatch("s1")
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("capacity skip dispatch: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("capacity skip sent to %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	detail := f.history(res)
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 {
		t.Fatalf("attempt metadata: %+v %v", detail.Request, detail.Attempts)
	}
	if detail.Attempts[0].Provider != "b" || detail.Attempts[0].Reason != "cooling_skip" {
		t.Fatalf("actual attempt: %+v", detail.Attempts[0])
	}
	skips := f.skips(res)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "capacity_skip" || skips[0].RetryAtMS != nil {
		t.Fatalf("capacity skip records: %+v", skips)
	}
}

// TestCapacityRateSkipRecordsRetryAt uses the engine's own refill instant.
func TestCapacityRateSkipRecordsRetryAt(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(401000, 0)))
	f.limitRate("fake", "requests", "minute", 1)
	seed := f.occupy("other", "fake", 1)
	seed.Dispatched()
	seed.Finish(capacity.Finish{})
	_, fullErr := f.tryAcquire("probe", "fake", 1)
	var full *capacity.Full
	if !errors.As(fullErr, &full) || full.RetryAt == nil {
		t.Fatalf("seed did not produce a rate refill: %v", fullErr)
	}
	wantRetry := *full.RetryAt

	res := f.dispatch("s1")
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("rate skip dispatch: status=%d err=%v", res.w.Code, res.err)
	}
	waitCompletionIdle(t, f.d.queue)
	skips := f.skips(res)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "capacity_skip" ||
		skips[0].RetryAtMS == nil || *skips[0].RetryAtMS != wantRetry.UnixMilli() {
		t.Fatalf("rate skip records: %+v (want %d)", skips, wantRetry.UnixMilli())
	}
}

// TestHotProviderWaitGetsSlot: a request whose hot provider is full waits on
// it and dispatches there once the occupant ends.
func TestHotProviderWaitGetsSlot(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(402000, 0)))
	f.seedHot("s1")
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("s2", "fake", 1)
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	occupant.Finish(capacity.Finish{})
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("hot wait: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("hot wait dispatched elsewhere: %v", f.transport.hosts)
	}
	if skips := f.skips(res); len(skips) != 0 {
		t.Fatalf("hot wait recorded skips: %+v", skips)
	}
	if res.facts.capacityWait <= 0 {
		t.Fatalf("hot wait was not logged: %d", res.facts.capacityWait)
	}
}

// TestHotWaitExpiresThenSkips: the hot provider stays occupied through the
// budget, so the final pass skips it and sends to P.
func TestHotWaitExpiresThenSkips(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(403000, 0)))
	f.seedHot("s1")
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("s2", "fake", 1)
	defer occupant.Finish(capacity.Finish{})
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	f.clock.advance(250 * time.Millisecond)
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("expired hot wait: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("expired hot wait sends: %v", f.transport.hosts)
	}
	skips := f.skips(res)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "capacity_skip" {
		t.Fatalf("expired hot wait skips: %+v", skips)
	}
}

// TestCapacityShrinkExtendsHotWait: a 5 -> 2 reduction captures an excess of
// three, so the cache-affine request still waits at 239 s and sends to the hot
// provider as soon as real occupancy drops far enough to admit it.
func TestCapacityShrinkExtendsHotWait(t *testing.T) {
	clock := newCapacityClock(time.Unix(425000, 0))
	f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
	defer finishTickets(occupants)

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(239 * time.Second)
	select {
	case res := <-done:
		t.Fatalf("shrink wait ended before its 240 s deadline: status=%d err=%v", res.w.Code, res.err)
	default:
	}
	if got := f.transport.count("b.invalid"); got != 0 {
		t.Fatalf("alternate sent during the sticky phase: %d", got)
	}

	for i := 0; i < 4; i++ {
		occupants[i].Finish(capacity.Finish{})
	}
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("shrink wait terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("shrink wait sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkStickyThroughDeadline: while the frozen cache is still
// live, the final instant never switches to a healthy alternate just to avoid
// the capacity 429.
func TestCapacityShrinkStickyThroughDeadline(t *testing.T) {
	clock := newCapacityClock(time.Unix(426000, 0))
	f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
	defer finishTickets(occupants)

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(240*time.Second + time.Millisecond)
	res := awaitCapacityResult(t, done)
	var appErr *Error
	if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" ||
		res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != "5" {
		t.Fatalf("sticky deadline terminal: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("sticky deadline dispatched: %v", f.transport.hosts)
	}
}

// TestCapacityShrinkCoolingHotEndsSticky: sticky applies only to pure provider
// overload. Once the hot provider is cooling, the final pass returns to the
// ordinary frozen candidate order and may use a healthy alternate.
func TestCapacityShrinkCoolingHotEndsSticky(t *testing.T) {
	clock := newCapacityClock(time.Unix(426500, 0))
	f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
	defer finishTickets(occupants)

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(time.Second)
	f.cooling("fake", "300")
	clock.advance(239 * time.Second)
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("cooling-hot terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("cooling-hot failover sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkNoRealExcessKeepsOrdinaryWait: unlimited -> finite is a
// reduction, but with no actual work above the new limit it captures nothing,
// so the existing short budget still applies.
func TestCapacityShrinkNoRealExcessKeepsOrdinaryWait(t *testing.T) {
	clock := newCapacityClock(time.Unix(427000, 0))
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
	f.seedHot("s1")
	occupant := f.occupy("shrink-0", "fake", 1)
	occupant.Dispatched()
	defer occupant.Finish(capacity.Finish{})
	f.limitConcurrencyAndTTL("fake", 1, 300)
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(250 * time.Millisecond)
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("no-excess wait terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("no-excess wait sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkCoversQueuedWaiter: a publication while the request is
// already queued gives it the captured excess on its next admission, anchored
// to the first wait rather than to the publication.
func TestCapacityShrinkCoversQueuedWaiter(t *testing.T) {
	for _, mode := range []string{"resumes", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(428000, 0))
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
			f.seedHot("s1")
			f.limitConcurrencyAndTTL("fake", 3, 300)
			occupants := make([]*capacity.Ticket, 0, 3)
			for i := 0; i < 3; i++ {
				ticket := f.occupy(fmt.Sprintf("queued-%d", i), "fake", 1)
				ticket.Dispatched()
				occupants = append(occupants, ticket)
			}
			defer finishTickets(occupants)
			f.transport.resetHosts()

			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			clock.advance(180 * time.Millisecond)
			f.limitConcurrency("fake", 1)
			// Wait until the republished request has re-registered with its
			// extended deadline; otherwise advancing the fake clock can race
			// its old short deadline and send the alternate.
			clock.waitForTimerAfter(t, clock.now().Add(170*time.Second))

			if mode == "resumes" {
				clock.advance(time.Second)
				select {
				case res := <-done:
					t.Fatalf("queued shrink wait expired with the old budget: status=%d err=%v", res.w.Code, res.err)
				default:
				}
				finishTickets(occupants)
				res := awaitCapacityResult(t, done)
				if res.err != nil || res.w.Code != http.StatusOK {
					t.Fatalf("queued shrink wait terminal: status=%d err=%v", res.w.Code, res.err)
				}
				if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
					t.Fatalf("queued shrink wait sent to %v", f.transport.hosts)
				}
				return
			}

			// The extension is anchored at the first wait (t=0), so 180 s
			// after that instant is already the final pass.
			clock.advance(179*time.Second + 870*time.Millisecond)
			res := awaitCapacityResult(t, done)
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" ||
				res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != "5" {
				t.Fatalf("queued shrink deadline terminal: status=%d retry=%q err=%v sends=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err, f.transport.hosts)
			}
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("queued shrink deadline dispatched: %v", f.transport.hosts)
			}
		})
	}
}

// TestCapacityShrinkCacheExpiryEndsSticky: the frozen cache expiry wakes the
// hot-only wait early. A free alternate is then allowed; if every candidate is
// still full, the remaining shared budget runs out normally.
func TestCapacityShrinkCacheExpiryEndsSticky(t *testing.T) {
	t.Run("alternate after expiry", func(t *testing.T) {
		clock := newCapacityClock(time.Unix(429000, 0))
		f, occupants := newShrinkFixture(t, clock, 30, 5, 2)
		defer finishTickets(occupants)

		done := f.dispatchAsync(context.Background(), "s1")
		clock.drainArmed()
		clock.waitArmed(t)
		clock.advance(29 * time.Second)
		select {
		case res := <-done:
			t.Fatalf("cache-bound wait ended before expiry: status=%d err=%v", res.w.Code, res.err)
		default:
		}
		if got := f.transport.count("b.invalid"); got != 0 {
			t.Fatalf("alternate sent before cache expiry: %d", got)
		}

		clock.advance(1100 * time.Millisecond)
		res := awaitCapacityResult(t, done)
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("cache expiry terminal: status=%d err=%v", res.w.Code, res.err)
		}
		if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("cache expiry sent to %v", f.transport.hosts)
		}
	})

	t.Run("all full keeps remaining budget", func(t *testing.T) {
		clock := newCapacityClock(time.Unix(430000, 0))
		f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
		f.seedHot("s1")
		occupants := make([]*capacity.Ticket, 0, 5)
		for i := 0; i < 5; i++ {
			ticket := f.occupy(fmt.Sprintf("expiry-%d", i), "fake", 1)
			ticket.Dispatched()
			occupants = append(occupants, ticket)
		}
		defer finishTickets(occupants)
		bOccupant := f.occupy("expiry-b", "b", 1)
		bOccupant.Dispatched()
		defer bOccupant.Finish(capacity.Finish{})
		fakeLimit, ttl, bLimit := 2, 30, 1
		f.publish(func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				switch doc.Providers[i].ID {
				case "fake":
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &fakeLimit}
					doc.Providers[i].CacheTTLSeconds = &ttl
				case "b":
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &bLimit}
				}
			}
		})
		f.transport.resetHosts()

		done := f.dispatchAsync(context.Background(), "s1")
		clock.drainArmed()
		clock.waitArmed(t)
		clock.advance(30*time.Second + 100*time.Millisecond)
		clock.waitForTimerAfter(t, clock.now().Add(200*time.Second))
		clock.advance(209 * time.Second)
		select {
		case res := <-done:
			t.Fatalf("cache expiry shortened the shared budget: status=%d err=%v", res.w.Code, res.err)
		default:
		}
		if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("all-full shrink dispatched early: %v", f.transport.hosts)
		}

		clock.advance(1100 * time.Millisecond)
		res := awaitCapacityResult(t, done)
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" ||
			res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != "5" {
			t.Fatalf("all-full shrink terminal: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
		}
		if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("all-full shrink dispatched: %v", f.transport.hosts)
		}
	})
}

func TestCapacityShrinkPublicationMovesQueuedDeadlineToTTL(t *testing.T) {
	const ttl = 20 * time.Second
	clock := newCapacityClock(time.Unix(430500, 0))
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
	f.d.capacityWaitBudget = time.Minute
	f.seedHot("s1")
	f.limitConcurrencyAndTTL("fake", 5, 20)
	var occupants []*capacity.Ticket
	for i := range 5 {
		ticket := f.occupy(fmt.Sprintf("inflight-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.transport.resetHosts()
	clock.drainArmed()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.dispatchAsync(ctx, "s1")
	clock.waitArmed(t)
	clock.advance(time.Second)
	f.limitConcurrency("fake", 2)
	// Publish stops the old 60 s timer. The next registration must use the
	// cache deadline; keep all five occupied until after the alternate sends.
	clock.waitForTimerAfter(t, clock.now().Add(ttl-time.Second))
	clock.advance(ttl - time.Second)
	res := awaitCapacityResult(t, done)
	if res.err != nil || f.transport.count("b.invalid") != 1 || f.transport.count("127.0.0.1:12345") != 0 {
		t.Fatalf("queued shrink ignored cache expiry: %d %v", res.w.Code, res.err)
	}
}

// TestCapacityShrinkWaitHonorsCancelAndDrain: the longer wait is still only a
// wait; client cancellation and handler drain keep their existing endings.
func TestCapacityShrinkWaitHonorsCancelAndDrain(t *testing.T) {
	for _, mode := range []string{"cancel", "drain"} {
		t.Run(mode, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(431000, 0))
			f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
			defer finishTickets(occupants)

			var done <-chan capacityResult
			if mode == "cancel" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done = f.dispatchAsync(ctx, "s1")
				clock.drainArmed()
				clock.waitArmed(t)
				clock.advance(time.Second)
				cancel()
			} else {
				drain := make(chan struct{})
				f.d.drainWake = drain
				done = f.dispatchAsync(context.Background(), "s1")
				clock.drainArmed()
				clock.waitArmed(t)
				clock.advance(time.Second)
				close(drain)
			}
			res := awaitCapacityResult(t, done)
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s dispatched: %v", mode, f.transport.hosts)
			}
			if mode == "drain" {
				var appErr *Error
				if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "router_draining" || res.w.Code != http.StatusServiceUnavailable {
					t.Fatalf("drain terminal: status=%d err=%v", res.w.Code, res.err)
				}
			} else if res.err == nil {
				t.Fatal("cancel reported success")
			}
		})
	}
}

// TestCapacityShrinkRealFailureKeepsFailover: once the original hot send fails
// upstream, the ordinary frozen failover resumes and reaches the alternate.
func TestCapacityShrinkRealFailureKeepsFailover(t *testing.T) {
	clock := newCapacityClock(time.Unix(432000, 0))
	f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
	defer finishTickets(occupants)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:12345" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	for i := 0; i < 4; i++ {
		occupants[i].Finish(capacity.Finish{})
	}
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("post-failure failover terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("post-failure failover sends: %v", f.transport.hosts)
	}
}

// TestAllFullWaitThenDispatch: B frees first, and its grant is removed from the
// pending skip set before flush, leaving only A.
func TestAllFullWaitThenDispatch(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(404000, 0)))
	f.limitConcurrency("fake", 1)
	f.limitConcurrency("b", 1)
	fakeOccupant := f.occupy("s1", "fake", 1)
	bOccupant := f.occupy("s2", "b", 1)
	defer fakeOccupant.Finish(capacity.Finish{})

	done := f.dispatchAsync(context.Background(), "s3")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	bOccupant.Finish(capacity.Finish{})
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("all-full wait: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("b.invalid") != 1 || f.transport.count("127.0.0.1:12345") != 0 {
		t.Fatalf("granted slot was not B: %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	detail := f.history(res)
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
		t.Fatalf("all-full attempt metadata: %+v %v", detail.Request, detail.Attempts)
	}
	skips := parseSkips(t, detail.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "capacity_skip" {
		t.Fatalf("all-full skip records: %+v", skips)
	}
	if res.facts.capacityWait <= 0 {
		t.Fatalf("all-full wait was not logged")
	}
}

// TestGrantedCandidatePastSkipCap: sixteen full candidates fill the skip
// buffer; the sixteenth frees first and is sent even though the first fifteen
// are still full and skipped.
func TestGrantedCandidatePastSkipCap(t *testing.T) {
	extras := make([]string, 0, 15)
	for i := 1; i <= 15; i++ {
		extras = append(extras, fmt.Sprintf("x%02d", i))
	}
	plan := append([]string{"fake"}, extras...)
	f := newCapacityFixture(t, 2, extras, plan, newCapacityClock(time.Unix(405000, 0)))
	occupants := map[string]*capacity.Ticket{}
	for _, provider := range plan {
		f.limitConcurrency(provider, 1)
		occupants[provider] = f.occupy("other-"+provider, provider, 1)
	}
	granted := plan[len(plan)-1]

	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	occupants[granted].Finish(capacity.Finish{})
	res := <-done
	for _, provider := range plan {
		if provider != granted {
			occupants[provider].Finish(capacity.Finish{})
		}
	}
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("granted past cap: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count(granted+".invalid") != 1 {
		t.Fatalf("granted candidate was not the last: %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	row := f.row(res)
	if row.AttemptCount != 1 || row.FailoverState == "all_cooling" {
		t.Fatalf("granted-past-cap metadata: %+v", row)
	}
	skips := f.skips(res)
	if len(skips) != 15 {
		t.Fatalf("granted-past-cap skips: %d %+v", len(skips), skips)
	}
	for i, skip := range skips {
		if skip.Provider != plan[i] || skip.Reason != "capacity_skip" {
			t.Fatalf("granted-past-cap skip %d: %+v", i, skip)
		}
	}
}

// TestOccupantFailsIntoCoolingNo429: a granted provider that turns cooling is
// rechecked, and the final pass decides 429 only from its own full set.
func TestOccupantFailsIntoCoolingNo429(t *testing.T) {
	for _, mode := range []string{"one_cools", "both_cool"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(406000, 0)))
			f.limitConcurrency("fake", 1)
			f.limitConcurrency("b", 1)
			fakeOccupant := f.occupy("o1", "fake", 1)
			bOccupant := f.occupy("o2", "b", 1)

			done := f.dispatchAsync(context.Background(), "s1")
			f.clock.drainArmed()
			f.clock.waitArmed(t)
			f.cooling("fake", "300")
			fakeOccupant.Finish(capacity.Finish{})
			if mode == "one_cools" {
				f.clock.drainArmed()
				f.clock.waitArmed(t)
				f.clock.advance(250 * time.Millisecond)
			} else {
				f.cooling("b", "300")
				bOccupant.Finish(capacity.Finish{})
			}
			res := <-done
			bOccupant.Finish(capacity.Finish{})
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s dispatched: %v", mode, f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			if mode == "one_cools" {
				var appErr *Error
				if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" || res.w.Code != http.StatusTooManyRequests {
					t.Fatalf("one_cools terminal: status=%d err=%v", res.w.Code, res.err)
				}
			} else {
				var appErr *Error
				if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "failover_all_cooling" || res.w.Code != http.StatusServiceUnavailable {
					t.Fatalf("both_cool terminal: status=%d err=%v", res.w.Code, res.err)
				}
			}
		})
	}
}

func (f *capacityFixture) seedRate(provider string, wantTokens, settleTokens int64, finish bool) *capacity.Ticket {
	f.t.Helper()
	ticket := f.occupy("rate-"+provider, provider, wantTokens)
	ticket.Dispatched()
	if finish {
		tokens := settleTokens
		ticket.Finish(capacity.Finish{Tokens: &tokens})
		return nil
	}
	return ticket
}

// TestCapacityWaitExpiryRechecksCooling: after the budget expires, the final
// pass rechecks health; a now-cooling provider produces 503, not 429.
func TestCapacityWaitExpiryRechecksCooling(t *testing.T) {
	for _, shape := range []string{"hot_wait", "all_full_wait"} {
		t.Run(shape, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(407000, 0))
			f := newCapacityFixture(t, 2, nil, []string{"fake"}, clock)
			if shape == "hot_wait" {
				f.seedHot("s1")
			}
			f.transport.resetHosts()
			f.limitRate("fake", "tokens", "second", 1)
			seed := f.seedRate("fake", 100, 0, false)
			defer seed.Finish(capacity.Finish{})

			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			f.cooling("fake", "7")
			clock.advance(250 * time.Millisecond)
			res := <-done
			if res.err == nil || res.w.Code != http.StatusServiceUnavailable || res.w.Header().Get("Retry-After") != "7" {
				t.Fatalf("%s terminal: status=%d retry=%q err=%v", shape, res.w.Code, res.w.Header().Get("Retry-After"), res.err)
			}
			if f.transport.count("127.0.0.1:12345") != 0 {
				t.Fatalf("%s dispatched", shape)
			}
			waitCompletionIdle(t, f.d.queue)
			row := f.row(res)
			if row.AttemptCount != 0 {
				t.Fatalf("%s recorded attempts: %+v", shape, row)
			}
			skips := f.skips(res)
			if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "cooling_skip" {
				t.Fatalf("%s cooling skip records: %+v", shape, skips)
			}
		})
	}
}

// TestCapacityWaitExpiryUsesFinalPassRetryAfter: the final pass recomputes the
// rate refill; the wait entry value and old skip rows are not reused.
func TestCapacityWaitExpiryUsesFinalPassRetryAfter(t *testing.T) {
	for _, shape := range []string{"hot_wait", "all_full_wait"} {
		t.Run(shape, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(408000, 0))
			f := newCapacityFixture(t, 2, nil, []string{"fake"}, clock)
			if shape == "hot_wait" {
				f.seedHot("s1")
			}
			f.transport.resetHosts()
			f.limitRate("fake", "tokens", "second", 1)
			seed := f.seedRate("fake", 100, 0, false)

			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			tokens := int64(200)
			seed.Finish(capacity.Finish{Tokens: &tokens})
			clock.advance(250 * time.Millisecond)
			res := <-done
			if res.err == nil || res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != "200" {
				t.Fatalf("%s terminal: status=%d retry=%q err=%v", shape, res.w.Code, res.w.Header().Get("Retry-After"), res.err)
			}
			if f.transport.count("127.0.0.1:12345") != 0 {
				t.Fatalf("%s dispatched", shape)
			}
			waitCompletionIdle(t, f.d.queue)
			if row := f.row(res); row.AttemptCount != 0 {
				t.Fatalf("%s recorded attempts: %+v", shape, row)
			}
		})
	}
}

// TestLocalEndKeepsHotAndHold: a capacity 429 or client cancellation is local;
// neither runs ForgetAnswered, so both the hot provider and a live cache hold
// remain. The hold is established under a real concurrency limit before the
// local ending, and the strong hold is observed without reclaiming it.
func TestLocalEndKeepsHotAndHold(t *testing.T) {
	tool := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`
	for _, mode := range []string{"capacity", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(409000, 0)))
			f.limitConcurrency("fake", 1)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, tool), nil })
			seed := f.dispatch("s1")
			if seed.err != nil || seed.w.Code != http.StatusOK {
				t.Fatalf("hot seed: status=%d err=%v", seed.w.Code, seed.err)
			}
			waitCompletionIdle(t, f.d.queue)
			f.assertStrongHold("probe", "fake")

			f.limitConcurrency("b", 1)
			bOccupant := f.occupy("o2", "b", 1)
			f.cooling("fake", "300")
			f.transport.resetHosts()
			if mode == "capacity" {
				done := f.dispatchAsync(context.Background(), "s1")
				f.clock.drainArmed()
				f.clock.waitArmed(t)
				f.clock.advance(250 * time.Millisecond)
				res := <-done
				if res.err == nil || res.w.Code != http.StatusTooManyRequests {
					t.Fatalf("capacity local end: status=%d err=%v", res.w.Code, res.err)
				}
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				done := f.dispatchAsync(ctx, "s1")
				f.clock.drainArmed()
				f.clock.waitArmed(t)
				cancel()
				res := <-done
				if res.err == nil {
					t.Fatal("cancel reported success")
				}
			}
			bOccupant.Finish(capacity.Finish{})
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s local end dispatched: %v", mode, f.transport.hosts)
			}
			if hot := f.hotForSession("s1"); hot != "fake" {
				t.Fatalf("%s local end dropped the hot provider: %q", mode, hot)
			}
			f.assertStrongHold("after", "fake")
		})
	}
}

// TestRealFailureForgetsHot: a terminal real failure clears hot and its hold.
func TestRealFailureForgetsHot(t *testing.T) {
	f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(410000, 0)))
	f.limitConcurrency("fake", 1)
	tool := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, tool), nil })
	first := f.dispatch("s1")
	if first.err != nil || first.w.Code != http.StatusOK {
		t.Fatalf("hot seed: status=%d err=%v", first.w.Code, first.err)
	}
	waitCompletionIdle(t, f.d.queue)
	if hot := f.hotForSession("s1"); hot != "fake" {
		t.Fatalf("seed did not make fake hot: %q", hot)
	}
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(503, `{}`), nil })
	second := f.dispatch("s1")
	if second.err == nil || second.w.Code != http.StatusBadGateway {
		t.Fatalf("real failure terminal: status=%d err=%v", second.w.Code, second.err)
	}
	if hot := f.hotForSession("s1"); hot != "" {
		t.Fatalf("real failure kept hot provider: %q", hot)
	}
}

// TestAllFullTimeout429: every candidate full through the budget produces 429
// with a Retry-After computed only from the final pass.
func TestAllFullTimeout429(t *testing.T) {
	for _, mode := range []string{"concurrency", "rate"} {
		t.Run(mode, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(411000, 0))
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
			f.limitConcurrency("fake", 1)
			fakeOccupant := f.occupy("o1", "fake", 1)
			var rateSeed *capacity.Ticket
			if mode == "concurrency" {
				f.limitConcurrency("b", 1)
				rateSeed = f.occupy("o2", "b", 1)
			} else {
				f.limitRate("b", "tokens", "second", 10)
				rateSeed = f.occupy("o2", "b", 123)
				rateSeed.Dispatched()
			}

			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			clock.advance(250 * time.Millisecond)
			res := <-done
			fakeOccupant.Finish(capacity.Finish{})
			rateSeed.Finish(capacity.Finish{})
			var appErr *Error
			wantRetry := "5"
			if mode == "rate" {
				wantRetry = "13"
			}
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" ||
				res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != wantRetry {
				t.Fatalf("%s terminal: status=%d retry=%q err=%v", mode, res.w.Code, res.w.Header().Get("Retry-After"), res.err)
			}
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s dispatched: %v", mode, f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			row := f.row(res)
			if row.AttemptCount != 0 || row.FailoverState != "all_cooling" {
				t.Fatalf("%s metadata: %+v", mode, row)
			}
		})
	}
}

// TestAllFullAfterRealFailureKeepsRealTerminal: the last real failure wins over
// later local capacity terminals.
func TestAllFullAfterRealFailureKeepsRealTerminal(t *testing.T) {
	for _, mode := range []string{"503", "429", "cooling"} {
		t.Run(mode, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(412000, 0))
			f := newCapacityFixture(t, 3, []string{"b", "c"}, []string{"fake", "b", "c"}, clock)
			f.limitConcurrency("b", 1)
			f.limitConcurrency("c", 1)
			bOccupant := f.occupy("o1", "b", 1)
			cOccupant := f.occupy("o2", "c", 1)
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "127.0.0.1:12345" {
					t.Errorf("unexpected fallback send: %s", r.URL.Host)
				}
				if mode == "429" {
					resp := hotResponse(429, `{}`)
					resp.Header.Set("Retry-After", "7")
					return resp, nil
				}
				return hotResponse(503, `{}`), nil
			})

			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			if mode == "cooling" {
				f.cooling("b", "300")
				f.cooling("c", "300")
			}
			clock.advance(250 * time.Millisecond)
			res := <-done
			bOccupant.Finish(capacity.Finish{})
			cOccupant.Finish(capacity.Finish{})
			if res.err == nil {
				t.Fatalf("%s terminal reported success", mode)
			}
			switch mode {
			case "503":
				if res.w.Code != http.StatusBadGateway || res.w.Header().Get("Retry-After") != "" {
					t.Fatalf("503 terminal: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
				}
			case "429":
				if res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") != "7" {
					t.Fatalf("429 terminal: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
				}
			case "cooling":
				if res.w.Code != http.StatusBadGateway || res.w.Header().Get("Retry-After") != "" {
					t.Fatalf("cooling terminal: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
				}
			}
		})
	}
}

// TestNOneStartFullNoBypass: N=1 never bypasses capacity.
func TestNOneStartFullNoBypass(t *testing.T) {
	for _, mode := range []string{"grant", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(413000, 0))
			f := newCapacityFixture(t, 1, nil, []string{"fake"}, clock)
			f.limitConcurrency("fake", 1)
			occupant := f.occupy("o1", "fake", 1)
			done := f.dispatchAsync(context.Background(), "s1")
			clock.drainArmed()
			clock.waitArmed(t)
			if mode == "grant" {
				occupant.Finish(capacity.Finish{})
				res := <-done
				if res.err != nil || res.w.Code != http.StatusOK || f.transport.count("127.0.0.1:12345") != 1 {
					t.Fatalf("granted N=1: status=%d calls=%v err=%v", res.w.Code, f.transport.hosts, res.err)
				}
			} else {
				clock.advance(250 * time.Millisecond)
				res := <-done
				occupant.Finish(capacity.Finish{})
				if res.err == nil || res.w.Code != http.StatusTooManyRequests || f.transport.count("127.0.0.1:12345") != 0 {
					t.Fatalf("expired N=1: status=%d calls=%v err=%v", res.w.Code, f.transport.hosts, res.err)
				}
			}
		})
	}
}

// TestNOneCoolingBypassStillCountsCapacity: the health bypass still takes the
// capacity slot.
func TestNOneCoolingBypassStillCountsCapacity(t *testing.T) {
	f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(414000, 0)))
	f.limitConcurrency("fake", 1)
	f.cooling("fake", "300")
	started := make(chan struct{})
	release := make(chan struct{})
	f.transport.set(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "s1")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("N=1 bypass did not send")
	}
	if ticket, err := f.tryAcquire("other", "fake", 1); ticket != nil || err == nil {
		t.Fatalf("N=1 bypass did not occupy capacity: %v %v", ticket, err)
	}
	close(release)
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("N=1 bypass terminal: status=%d err=%v", res.w.Code, res.err)
	}
}

// TestCapacityWaitDrain503: the handler drain wake ends the wait with the
// existing router_draining terminal.
func TestCapacityWaitDrain503(t *testing.T) {
	f := newCapacityFixture(t, 2, nil, []string{"fake"}, newCapacityClock(time.Unix(415000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	drain := make(chan struct{})
	f.d.drainWake = drain
	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	close(drain)
	res := <-done
	occupant.Finish(capacity.Finish{})
	var appErr *Error
	if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "router_draining" ||
		res.w.Code != http.StatusServiceUnavailable || f.transport.count("127.0.0.1:12345") != 0 {
		t.Fatalf("drain terminal: status=%d calls=%v err=%v", res.w.Code, f.transport.hosts, res.err)
	}
}

// TestCapacityWaitCancelNoSend: client cancellation leaves no attempt row and
// refunds the queued wait.
func TestCapacityWaitCancelNoSend(t *testing.T) {
	f := newCapacityFixture(t, 2, nil, []string{"fake"}, newCapacityClock(time.Unix(416000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := f.dispatchAsync(ctx, "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	cancel()
	res := <-done
	occupant.Finish(capacity.Finish{})
	if res.err == nil || f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("cancel wait: calls=%v err=%v", f.transport.hosts, res.err)
	}
	waitCompletionIdle(t, f.d.queue)
	if row := f.row(res); row.AttemptCount != 0 {
		t.Fatalf("cancelled wait attempt metadata: %+v", row)
	}
	f.assertAcquirable("probe", "fake")
}

// TestCapacityWaitConfigChange: deleting the route wakes the waiter through the
// engine republish path and returns config_changed.
func TestCapacityWaitConfigChange(t *testing.T) {
	f := newCapacityFixture(t, 2, nil, []string{"fake"}, newCapacityClock(time.Unix(417000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	f.publish(func(doc *credentials.RouterDocument) { doc.Links = nil })
	res := <-done
	occupant.Finish(capacity.Finish{})
	var appErr *Error
	if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
		f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("config change terminal: %v calls=%v", res.err, f.transport.hosts)
	}
}

// TestCapacityRefundWhenNotSent: a granted admission is refunded when the
// request stops before its transport call. Both concurrency and rate limits are
// installed, and the table covers a failed skip write after a real wait grant
// and a pre-send config change. Both must send nothing and leave a fresh small
// admission possible.
func TestCapacityRefundWhenNotSent(t *testing.T) {
	for _, mode := range []string{"skip_write", "config_change"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(418000, 0)))
			f.limitConcurrencyAndRate("fake", 1, "tokens", "second", 1)
			f.transport.resetHosts()
			switch mode {
			case "skip_write":
				f.cooling("b", "300")
				if _, err := policyDB(t).Exec(`CREATE TRIGGER fail_skip BEFORE UPDATE OF failover_skips ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { policyExecRetry(t, policyDB(t), `DROP TRIGGER IF EXISTS fail_skip`) })
			default:
				realPrepare := upstream.PrepareNativeRequest
				var once sync.Once
				f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, sessionHMAC string) (upstream.PreparedRequest, error) {
					once.Do(func() {
						if err := f.tryPublish(func(doc *credentials.RouterDocument) { doc.Links = nil }); err != nil {
							f.setPublishErr(err)
						}
					})
					return realPrepare(route, body, stream, key, sessionHMAC)
				}
			}

			var res capacityResult
			if mode == "skip_write" {
				occupant := f.occupy("o1", "fake", 1)
				done := f.dispatchAsync(context.Background(), "s1")
				f.clock.drainArmed()
				f.clock.waitArmed(t)
				occupant.Finish(capacity.Finish{})
				res = <-done
			} else {
				res = f.dispatch("s1")
			}
			if err := f.publishError(); err != nil {
				t.Fatal(err)
			}
			var appErr *Error
			wantCode := "store_unavailable"
			if mode == "config_change" {
				wantCode = "config_changed"
			}
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != wantCode || res.w.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s terminal: status=%d err=%v", mode, res.w.Code, res.err)
			}
			if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s sent before refund: %v", mode, f.transport.hosts)
			}
			f.assertAcquirable("probe", "fake")
		})
	}
}

// TestCapacityHoldAfterSuccess: tool_calls creates a strong hold, stop leaves a
// reclaimable weak hold, and TTL 0 leaves none.
func TestCapacityHoldAfterSuccess(t *testing.T) {
	for _, mode := range []string{"tool", "stop", "ttl0"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(419000, 0)))
			f.limitConcurrency("fake", 1)
			body := hotOK
			switch mode {
			case "tool":
				body = `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`
			case "ttl0":
				f.setCacheTTL("fake", 0)
			}
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, body), nil })
			res := f.dispatch("s1")
			if res.err != nil || res.w.Code != http.StatusOK {
				t.Fatalf("hold success: status=%d err=%v", res.w.Code, res.err)
			}
			waitCompletionIdle(t, f.d.queue)
			ticket, err := f.tryAcquire("next", "fake", 1)
			switch mode {
			case "tool":
				if ticket != nil || err == nil {
					t.Fatalf("tool_calls hold was reclaimable: %v %v", ticket, err)
				}
			default:
				if err != nil || ticket == nil {
					t.Fatalf("%s answer kept the slot occupied: %v %v", mode, ticket, err)
				}
				ticket.Finish(capacity.Finish{})
			}
		})
	}
}

// TestCapacityLimitsChangeKeepsAdmittedRequest: limits are local metadata and a
// publish while U is running does not fence the admitted request.
func TestCapacityLimitsChangeKeepsAdmittedRequest(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(420000, 0)))
	started := make(chan struct{})
	release := make(chan struct{})
	f.transport.set(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "s1")
	<-started
	f.limitConcurrency("fake", 5)
	f.limitModelConcurrency("fake", "large", 3)
	close(release)
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("admitted request fenced by limits: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 {
		t.Fatalf("admitted request sent %v", f.transport.hosts)
	}
}

func capacityBaseProvider() configured.ProviderSpec {
	p := configured.ProviderSpec{
		ID: "a", Name: "Alpha", BaseURL: "https://a.example.invalid/v1",
		Credential:       credentials.Ref{Kind: credentials.KindEnv, Env: "KEY_A"},
		CredentialDigest: "digest-one",
		Models:           map[string]configured.ModelSpec{"m": {WireModel: "vendor/m"}},
	}
	p.Capacity = capacity.Limits{Concurrency: 1}
	p.Models["m"] = configured.ModelSpec{WireModel: "vendor/m", Capacity: capacity.Limits{Rates: []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 100}}}}
	return p
}

func cloneCapacitySpec(p configured.ProviderSpec) configured.ProviderSpec {
	out := p
	out.Capacity.Rates = append([]capacity.Rate(nil), p.Capacity.Rates...)
	models := make(map[string]configured.ModelSpec, len(p.Models))
	for id, m := range p.Models {
		m.Capacity.Rates = append([]capacity.Rate(nil), m.Capacity.Rates...)
		models[id] = m
	}
	out.Models = models
	return out
}

// TestCapacityLimitsExcludedFromHealthConfig: limits do not affect the health
// summary, and the projection never mutates its input graph.
func TestCapacityLimitsExcludedFromHealthConfig(t *testing.T) {
	base := capacityBaseProvider()
	providerOnly := cloneCapacitySpec(base)
	providerOnly.Capacity = capacity.Limits{Concurrency: 7}
	modelOnly := cloneCapacitySpec(base)
	modelOnly.Models["m"] = configured.ModelSpec{WireModel: "vendor/m", Capacity: capacity.Limits{Concurrency: 3}}
	both := cloneCapacitySpec(base)
	both.Capacity = providerOnly.Capacity
	both.Models = modelOnly.Models

	for _, variant := range []struct {
		name string
		spec configured.ProviderSpec
	}{{"provider", providerOnly}, {"model", modelOnly}, {"both", both}} {
		before := cloneCapacitySpec(base)
		if got, want := providerHealthConfig(variant.spec), providerHealthConfig(base); got != want {
			t.Fatalf("%s-only limits changed the health summary", variant.name)
		}
		if !reflect.DeepEqual(base, before) {
			t.Fatalf("%s health projection mutated its input graph", variant.name)
		}
	}
	changed := cloneCapacitySpec(base)
	changed.BaseURL = "https://other.example.invalid/v1"
	if providerHealthConfig(changed) == providerHealthConfig(base) {
		t.Fatal("base URL did not change the health summary")
	}
	changed = cloneCapacitySpec(base)
	changed.Models["m"] = configured.ModelSpec{WireModel: "vendor/other"}
	if providerHealthConfig(changed) == providerHealthConfig(base) {
		t.Fatal("wire model did not change the health summary")
	}
	changed = cloneCapacitySpec(base)
	changed.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "OTHER_KEY"}
	if providerHealthConfig(changed) == providerHealthConfig(base) {
		t.Fatal("credential reference did not change the health summary")
	}
	changed = cloneCapacitySpec(base)
	changed.CredentialDigest = "digest-two"
	if providerHealthConfig(changed) == providerHealthConfig(base) {
		t.Fatal("credential digest did not change the health summary")
	}
}

// TestCapacityLimitsChangeKeepsHealthTicketBeforeSend: a pre-send limits-only
// publication must not invalidate the health ticket already reserved.
func TestCapacityLimitsChangeKeepsHealthTicketBeforeSend(t *testing.T) {
	for _, variant := range []string{"provider", "model", "both"} {
		t.Run(variant, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(421000, 0)))
			id := fakeHealthIdentity(t, f.d, "fake", "large", "C1_FAKE_SECRET")
			realPrepare := upstream.PrepareNativeRequest
			var once sync.Once
			f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, sessionHMAC string) (upstream.PreparedRequest, error) {
				once.Do(func() {
					var err error
					switch variant {
					case "provider":
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							n := 7
							doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &n}
						})
					case "model":
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							n := 3
							for j := range doc.Providers[0].Models {
								if doc.Providers[0].Models[j].Model == "large" {
									doc.Providers[0].Models[j].Limits = &credentials.RouterLimits{Concurrency: &n}
								}
							}
						})
					default:
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							n, m := 7, 3
							doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &n}
							for j := range doc.Providers[0].Models {
								if doc.Providers[0].Models[j].Model == "large" {
									doc.Providers[0].Models[j].Limits = &credentials.RouterLimits{Concurrency: &m}
								}
							}
						})
					}
					if err != nil {
						f.setPublishErr(err)
					}
					f.d.syncHealthConfig()
				})
				return realPrepare(route, body, stream, key, sessionHMAC)
			}
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })

			res := f.dispatch("s1")
			if err := f.publishError(); err != nil {
				t.Fatal(err)
			}
			if res.err != nil || res.w.Code != http.StatusOK {
				t.Fatalf("%s limits fenced the pre-send ticket: status=%d err=%v", variant, res.w.Code, res.err)
			}
			if f.transport.count("127.0.0.1:12345") != 1 {
				t.Fatalf("%s limits caused %v", variant, f.transport.hosts)
			}
			if state := f.d.health.State(id); state.Requests != 1 || state.State == "cooling" {
				t.Fatalf("%s health ticket was not kept: %+v", variant, state)
			}
		})
	}
}

// TestCapacityTargetOrCredentialChangeFencesBeforeSend: real identity changes
// still fence at MarkDispatched.
func TestCapacityTargetOrCredentialChangeFencesBeforeSend(t *testing.T) {
	for _, variant := range []string{"target", "credential", "digest"} {
		t.Run(variant, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(422000, 0)))
			t.Setenv("C1_ROTATED_KEY", "rotated-synthetic-key")
			realPrepare := upstream.PrepareNativeRequest
			var once sync.Once
			f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, sessionHMAC string) (upstream.PreparedRequest, error) {
				once.Do(func() {
					var err error
					switch variant {
					case "target":
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							doc.Providers[0].BaseURL = "https://rotated.example.invalid/v1"
						})
					case "credential":
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "C1_ROTATED_KEY"}
						})
					case "digest":
						err = f.tryPublish(func(doc *credentials.RouterDocument) {
							doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "C1_ROTATED_SECRET"}
						})
					}
					if err != nil {
						f.setPublishErr(err)
					}
					f.d.syncHealthConfig()
				})
				return realPrepare(route, body, stream, key, sessionHMAC)
			}
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })

			res := f.dispatch("s1")
			if err := f.publishError(); err != nil {
				t.Fatal(err)
			}
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
				res.w.Code != http.StatusServiceUnavailable || f.transport.count("127.0.0.1:12345") != 0 {
				t.Fatalf("%s change was not fenced: status=%d calls=%v err=%v", variant, res.w.Code, f.transport.hosts, res.err)
			}
		})
	}
}

// TestCapacityWaitLogged: zero without a wait and positive after one.
func TestCapacityWaitLogged(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(423000, 0)))
	first := f.dispatch("s1")
	if first.err != nil || first.w.Code != http.StatusOK {
		t.Fatalf("no-wait dispatch: status=%d err=%v", first.w.Code, first.err)
	}
	if first.facts.capacityWait != 0 {
		t.Fatalf("no-wait capacity_wait = %d", first.facts.capacityWait)
	}
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	done := f.dispatchAsync(context.Background(), "s1")
	f.clock.drainArmed()
	f.clock.waitArmed(t)
	occupant.Finish(capacity.Finish{})
	second := <-done
	if second.err != nil || second.w.Code != http.StatusOK || second.facts.capacityWait <= 0 {
		t.Fatalf("waited dispatch: capacity_wait=%d err=%v", second.facts.capacityWait, second.err)
	}
}

// TestCoolingWinsOverCapacity: health is checked before capacity, so a provider
// that is both cooling and full records cooling_skip.
func TestCoolingWinsOverCapacity(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(424000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	defer occupant.Finish(capacity.Finish{})
	f.cooling("fake", "300")

	res := f.dispatch("s1")
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("mixed skip: status=%d err=%v", res.w.Code, res.err)
	}
	skips := f.skips(res)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != "cooling_skip" {
		t.Fatalf("mixed skip records: %+v", skips)
	}
}

// TestCapacityFullNoHealthPenalty: capacity skips never feed the passive health
// tracker.
func TestCapacityFullNoHealthPenalty(t *testing.T) {
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, newCapacityClock(time.Unix(425000, 0)))
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("o1", "fake", 1)
	defer occupant.Finish(capacity.Finish{})
	id := fakeHealthIdentity(t, f.d, "fake", "large", "C1_FAKE_SECRET")

	for i := 0; i < 5; i++ {
		res := f.dispatch(fmt.Sprintf("s%d", i))
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("skip %d: status=%d err=%v", i, res.w.Code, res.err)
		}
	}
	state := f.d.health.State(id)
	if state.State == "cooling" || state.RetryAt != nil || state.Requests != 0 {
		t.Fatalf("capacity skip changed health: %+v", state)
	}
	ticket, gate := f.d.health.Reserve(id, f.d.health.NextIdentityObservation())
	if gate.State != health.GateAllowed {
		t.Fatalf("capacity skip occupied recovery: %+v", gate)
	}
	abandonHealth(ticket)
}

// TestTask8ReviewUsageSumOverflow: a complete usage object whose two legal
// counters overflow int64 must saturate, not settle as zero and immediately
// refund the estimate. The table also pins the exact normal sum and that an
// unknown usage keeps the estimate.
func TestTask8ReviewUsageSumOverflow(t *testing.T) {
	body := func(usage string) string {
		return `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":` + usage + `}`
	}
	newFixture := func(t *testing.T, at int64, limit int64) *capacityFixture {
		t.Helper()
		f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(at, 0)))
		f.limitRate("fake", "tokens", "second", limit)
		return f
	}
	dispatch := func(t *testing.T, f *capacityFixture, usage string) {
		t.Helper()
		f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, body(usage)), nil })
		res := f.dispatch("s1")
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("usage dispatch: status=%d err=%v", res.w.Code, res.err)
		}
		waitCompletionIdle(t, f.d.queue)
	}
	assertFull := func(t *testing.T, f *capacityFixture) {
		t.Helper()
		ticket, err := f.tryAcquire("probe", "fake", 1)
		var full *capacity.Full
		if ticket != nil || !errors.As(err, &full) {
			t.Fatalf("saturated usage was refunded: %v %v", ticket, err)
		}
	}

	t.Run("above_max", func(t *testing.T) {
		f := newFixture(t, 426000, 100)
		dispatch(t, f, `{"prompt_tokens":9223372036854775807,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}`)
		assertFull(t, f)
	})

	t.Run("at_max", func(t *testing.T) {
		f := newFixture(t, 427000, 100)
		dispatch(t, f, `{"prompt_tokens":9223372036854775806,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}`)
		assertFull(t, f)
	})

	t.Run("complete_normal", func(t *testing.T) {
		f := newFixture(t, 428000, 100)
		dispatch(t, f, `{"prompt_tokens":40,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}`)
		ticket, err := f.tryAcquire("probe", "fake", 40)
		if err != nil || ticket == nil {
			t.Fatalf("normal settled usage did not fit exactly: %v %v", ticket, err)
		}
		ticket.Finish(capacity.Finish{})
		ticket, err = f.tryAcquire("probe", "fake", 41)
		if ticket != nil || err == nil {
			t.Fatalf("normal settled usage exceeded its exact sum: %v %v", ticket, err)
		}
	})

	t.Run("unknown_keeps_estimate", func(t *testing.T) {
		f := newFixture(t, 429000, 1)
		dispatch(t, f, `{}`)
		assertFull(t, f)
	})
}

// TestTask8ReviewBarrierFailurePreservesHot: a terminal real upstream failure
// whose metadata barrier fails becomes the local telemetry_unavailable
// terminal. It must not run the real-failure cleanup: the hot provider and a
// live hold survive. Covered cleanup entries are a direct non-2xx return, a
// RoundTrip connection failure, and the post-loop last-real terminal.
func TestTask8ReviewBarrierFailurePreservesHot(t *testing.T) {
	tool := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`
	for _, shape := range []string{"direct_non_2xx", "connect_failure", "last_real_terminal"} {
		t.Run(shape, func(t *testing.T) {
			clock := newCapacityClock(time.Unix(432000, 0))
			f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
			f.limitConcurrency("fake", 1)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, tool), nil })
			seed := f.dispatch("s1")
			if seed.err != nil || seed.w.Code != http.StatusOK {
				t.Fatalf("hot hold seed: status=%d err=%v", seed.w.Code, seed.err)
			}
			waitCompletionIdle(t, f.d.queue)
			f.assertStrongHold("probe", "fake")
			f.cooling("fake", "300")

			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "b.invalid" {
					t.Errorf("unexpected send to %s", r.URL.Host)
					return nil, errors.New("unexpected host")
				}
				once.Do(func() { close(started) })
				<-release
				switch shape {
				case "direct_non_2xx":
					return hotResponse(http.StatusBadRequest, `{"error":"ordinary"}`), nil
				case "connect_failure":
					return nil, errors.New("synthetic connect failure")
				default:
					return hotResponse(http.StatusServiceUnavailable, `{}`), nil
				}
			})

			db := policyDB(t)
			trigger := "review_fail_terminal_" + shape
			if _, err := db.Exec(`CREATE TRIGGER ` + trigger + ` BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'review-test'); END`); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { policyExecRetry(t, db, `DROP TRIGGER IF EXISTS `+trigger) })

			done := f.dispatchAsync(context.Background(), "s1")
			<-started
			// Admission to the failing target already consumed the seed hold.
			// Re-establish a live hold for this same session holder while the
			// attempt is in flight; the local barrier terminal must not drop it.
			ticket, err := f.d.runtime.Capacity().TryAcquire(f.holder("s1"), capacity.Want{Provider: "fake", Model: "large", Tokens: 1})
			if err != nil || ticket == nil {
				t.Fatalf("re-seed strong hold: %v %v", ticket, err)
			}
			ticket.Dispatched()
			now := clock.now()
			ticket.Finish(capacity.Finish{Hold: &capacity.Hold{StrongUntil: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute)}})
			close(release)

			res := <-done
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "telemetry_unavailable" || res.w.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s terminal: status=%d err=%v", shape, res.w.Code, res.err)
			}
			policyExecRetry(t, db, `DROP TRIGGER IF EXISTS `+trigger)
			waitCompletionIdle(t, f.d.queue)
			if hot := f.hotForSession("s1"); hot != "fake" {
				t.Fatalf("%s barrier failure erased hot provider: %q", shape, hot)
			}
			f.assertStrongHold("after", "fake")
		})
	}
}

// TestCapacityShrinkRegistrationObservationSurvivesEquality covers the queue
// registration race: the request was refused at the old finite limit, the
// reduction lands before it registers, and releases reach equality before the
// waiter rechecks. The observation still extends this request, while a request
// arriving after equality gets the ordinary budget (covered in the engine
// tests).
func TestCapacityShrinkRegistrationObservationSurvivesEquality(t *testing.T) {
	clock := newCapacityClock(time.Unix(433000, 0))
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
	f.seedHot("s1")
	f.limitConcurrencyAndTTL("fake", 5, 300)
	occupants := make([]*capacity.Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := f.occupy(fmt.Sprintf("register-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	// The reduction lands while the request is queued at the old finite limit.
	f.limitConcurrency("fake", 2)
	clock.waitForTimerAfter(t, clock.now().Add(100*time.Second))
	clock.advance(time.Second)
	select {
	case res := <-done:
		t.Fatalf("registration observation did not extend the wait: status=%d err=%v", res.w.Code, res.err)
	default:
	}
	// Equality drops the engine snapshot; the request-scoped observation is
	// already delivered.
	for i := 0; i < 3; i++ {
		occupants[i].Finish(capacity.Finish{})
	}
	clock.advance(time.Second)
	select {
	case res := <-done:
		t.Fatalf("equality ended the extended wait: status=%d err=%v", res.w.Code, res.err)
	default:
	}

	occupants[3].Finish(capacity.Finish{})
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("registration observation terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("registration observation sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkMinDirectAffinity: the ordinary GUI min-direct route (two
// explicit instance leaves) qualifies through the separate frozen affinity.
// The scan blocks on the actually selected leaf and keeps its cache live even
// though the request has no ordinary hot provider.
func TestCapacityShrinkMinDirectAffinity(t *testing.T) {
	clock := newCapacityClock(time.Unix(434000, 0))
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
	f.publishMinInstance()
	f.seedMinDirect("s1", "vendor/large")
	occupants := make([]*capacity.Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := f.occupy(fmt.Sprintf("min-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.limitConcurrencyAndTTL("fake", 2, 300)
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(239 * time.Second)
	select {
	case res := <-done:
		t.Fatalf("min-direct affinity ended before its extended deadline: status=%d err=%v", res.w.Code, res.err)
	default:
	}
	for i := 0; i < 4; i++ {
		occupants[i].Finish(capacity.Finish{})
	}
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("min-direct affinity terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("min-direct affinity sent to %v", f.transport.hosts)
	}
}

func TestCapacityShrinkMinDirectNoReductionUsesReadySibling(t *testing.T) {
	clock := newCapacityClock(time.Unix(434500, 0))
	f := newCapacityFixture(t, 2, nil, []string{"fake"}, clock)
	f.publishMinInstance()
	f.seedMinDirect("s1", "vendor/large")
	f.limitModelConcurrency("fake", "large", 1)
	defer f.occupy("large-only", "fake", 1).Finish(capacity.Finish{})
	// The clock also drives the unrelated send watchdog. Only observe wakes
	// from capacity, so a successful alternate cannot look like a queue wait.
	f.d.stallWatch = func(context.Context, *session.RequestSelection, session.StalledCommitGate, context.CancelCauseFunc) func() {
		return func() {}
	}
	f.transport.resetHosts()
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		model := dispatchedModel(t, r)
		if model != "vendor/small" {
			return hotResponse(503, `{}`), nil
		}
		return instanceOK(model), nil
	})
	clock.drainArmed()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.dispatchAsync(ctx, "s1")
	select {
	case res := <-done:
		if res.err != nil || res.w.Code != http.StatusOK || res.facts.capacityWait != 0 || f.transport.count("127.0.0.1:12345") != 1 {
			t.Fatalf("ready sibling not dispatched: %d %v", res.w.Code, res.err)
		}
	case <-clock.armed:
		cancel()
		_ = awaitCapacityResult(t, done)
		t.Fatal("no-shrink min route waited instead of using its ready sibling")
	case <-time.After(5 * time.Second):
		t.Fatal("no-shrink min route stalled")
	}
}

func TestCapacityShrinkExpiryDuringLastFinalProbeRewinds(t *testing.T) {
	clock := newCapacityClock(time.Unix(436500, 0))
	var expire atomic.Bool
	f := newCapacityFixture(t, 2, []string{"a"}, []string{"a", "fake"}, clock, func(s *seams) {
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			key, err := credentials.Resolve(ctx, ref)
			if key == providerKey("fake") && expire.CompareAndSwap(true, false) {
				clock.advance(time.Second)
			}
			return key, err
		}
	})
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(503, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	if res := f.dispatch("s1"); res.err != nil {
		t.Fatal(res.err)
	}
	waitCompletionIdle(t, f.d.queue)
	if _, err := f.d.router.Pin(context.Background(), "build", "a", ""); err != nil {
		t.Fatal(err)
	}
	f.limitConcurrency("a", 1)
	primary := f.occupy("primary", "a", 1)
	defer primary.Finish(capacity.Finish{})
	var occupants []*capacity.Ticket
	for i := range 5 {
		ticket := f.occupy(fmt.Sprintf("active-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.limitConcurrencyAndTTL("fake", 2, 241)
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	f.transport.resetHosts()
	clock.drainArmed()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.dispatchAsync(ctx, "s1")
	clock.waitArmed(t)
	primary.Finish(capacity.Finish{})
	expire.Store(true)
	clock.advance(240 * time.Second)
	res := awaitCapacityResult(t, done)
	if expire.Load() || res.err != nil || f.transport.count("a.invalid") != 1 || f.transport.count("127.0.0.1:12345") != 0 {
		t.Fatalf("last probe crossed TTL without rewinding: status=%d err=%v sends=%v", res.w.Code, res.err, f.transport.hosts)
	}
}

func TestCapacityShrinkFallbackKeepsOriginalDeadline(t *testing.T) {
	clock := newCapacityClock(time.Unix(437500, 0))
	f, occupants := newShrinkFixture(t, clock, 300, 5, 2)
	defer finishTickets(occupants)
	f.d.capacityWaitBudget = time.Minute
	f.limitConcurrency("b", 1)
	defer f.occupy("backup", "b", 1).Finish(capacity.Finish{})
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(503, `{}`), nil })
	clock.drainArmed()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.dispatchAsync(ctx, "s1")
	clock.waitArmed(t)
	clock.advance(40 * time.Second)
	finishTickets(occupants)
	clock.waitForTimerAfter(t, clock.now().Add(20*time.Second))
	clock.mu.Lock()
	var next time.Time
	for _, timer := range clock.timers {
		if !timer.stopped {
			next = timer.at
		}
	}
	clock.mu.Unlock()
	if want := time.Unix(437560, 0); !next.Equal(want) {
		cancel()
		_ = awaitCapacityResult(t, done)
		t.Fatalf("post-rejection deadline = %v, want original %v", next, want)
	}
	clock.advance(20 * time.Second)
	res := awaitCapacityResult(t, done)
	if res.err == nil || res.w.Code != http.StatusBadGateway || f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("expected original real rejection: %d %v", res.w.Code, res.err)
	}
}

// TestCapacityShrinkMinDirectSiblingMismatch: a full sibling leaf is not the
// frozen successful target, so it gets the ordinary budget and the frozen
// scan may move on. Provider-only matching would strand the request here.
func TestCapacityShrinkMinDirectSiblingMismatch(t *testing.T) {
	clock := newCapacityClock(time.Unix(435000, 0))
	f := newCapacityFixture(t, 2, []string{"b"}, []string{"fake", "b"}, clock)
	f.publishMinInstance()
	f.seedMinDirect("s1", "vendor/large")
	occupants := make([]*capacity.Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := f.occupy(fmt.Sprintf("sibling-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.limitConcurrencyAndTTL("fake", 2, 300)
	f.transport.resetHosts()
	if provider, model, _, ok := f.shrinkTargetForSession("s1"); !ok || provider != "fake" || model != "large" {
		t.Fatalf("frozen shrink target = %q/%q ok=%v", provider, model, ok)
	}

	// This request needs tools, so only the sibling leaf is eligible. It is
	// full, but it is not the frozen successful target and must use the
	// ordinary budget.
	tools := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"USE_TOOLS"}],"tools":[{"type":"function","function":{"name":"look","parameters":{"type":"object"}}}]}`)
	done := f.dispatchRawAsync(context.Background(), "s1", tools)
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(250 * time.Millisecond)
	res := awaitCapacityResult(t, done)
	var appErr *Error
	if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "provider_capacity_full" ||
		res.w.Code != http.StatusTooManyRequests {
		t.Fatalf("sibling mismatch terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("sibling mismatch sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkEndingStickyRestartsFrozenHead: the cache target becomes
// cooling during the final pass. The earlier candidate A was skipped only
// because of stickiness and is now healthy, so ending stickiness must restart
// the frozen head instead of stranding it.
func TestCapacityShrinkEndingStickyRestartsFrozenHead(t *testing.T) {
	clock := newCapacityClock(time.Unix(436000, 0))
	f := newCapacityFixture(t, 2, []string{"a", "b"}, []string{"a", "fake", "b"}, clock)
	var aCalls int
	var aMu sync.Mutex
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			aMu.Lock()
			aCalls++
			fail := aCalls == 1
			aMu.Unlock()
			if fail {
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			}
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	res := f.dispatch("s1")
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("seed: status=%d err=%v", res.w.Code, res.err)
	}
	waitCompletionIdle(t, f.d.queue)
	if _, err := f.d.router.Pin(context.Background(), "build", "a", ""); err != nil {
		t.Fatal(err)
	}
	occupants := make([]*capacity.Ticket, 0, 5)
	for i := 0; i < 5; i++ {
		ticket := f.occupy(fmt.Sprintf("restart-%d", i), "fake", 1)
		ticket.Dispatched()
		occupants = append(occupants, ticket)
	}
	defer finishTickets(occupants)
	f.limitConcurrencyAndTTL("fake", 2, 300)
	f.cooling("a", "30")
	f.transport.resetHosts()

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	// A's cooling ends long before the final pass; only stickiness hides it.
	clock.advance(31 * time.Second)
	f.cooling("fake", "300")
	clock.advance(209 * time.Second)
	res = awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("sticky restart terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("a.invalid") != 1 || f.transport.count("127.0.0.1:12345") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("sticky restart sent to %v", f.transport.hosts)
	}
}

// TestCapacityShrinkNOneGetsGrace: N=1 keeps its health bypass and no-send-on-
// full rule, but the exact cache target still receives the shrink wait.
func TestCapacityShrinkNOneGetsGrace(t *testing.T) {
	clock := newCapacityClock(time.Unix(437000, 0))
	f, occupants := newShrinkFixtureAttempts(t, clock, 300, 5, 2, 1)
	defer finishTickets(occupants)

	done := f.dispatchAsync(context.Background(), "s1")
	clock.drainArmed()
	clock.waitArmed(t)
	clock.advance(239 * time.Second)
	select {
	case res := <-done:
		t.Fatalf("N=1 shrink wait ended early: status=%d err=%v", res.w.Code, res.err)
	default:
	}
	for i := 0; i < 4; i++ {
		occupants[i].Finish(capacity.Finish{})
	}
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("N=1 grace terminal: status=%d err=%v", res.w.Code, res.err)
	}
	if f.transport.count("127.0.0.1:12345") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("N=1 grace sent to %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if detail := f.history(res); len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "fake" {
		t.Fatalf("N=1 grace attempts: %+v", detail.Attempts)
	}
}

// A later send must use the deadline supplied by the dispatch loop without
// renewing the original shared window when its reservation needs replacing.
func TestCapacitySnapshotLaterAttemptDoesNotRenewDeadline(t *testing.T) {
	clock := newCapacityClock(time.Unix(438000, 0))
	f := newCapacityFixture(t, 2, nil, []string{"fake"}, clock)
	f.limitConcurrency("fake", 1)
	occupant := f.occupy("occupant", "fake", 1)
	occupant.Dispatched()
	defer occupant.Finish(capacity.Finish{})

	hash := f.sessionHash("s5")
	sel, _, err := f.d.router.Begin(context.Background(), "build", hash, mustFailoverValidated(t), clock.now())
	if err != nil {
		t.Fatal(err)
	}
	defer f.d.router.End(sel, clock.now(), nil, false)
	route := sel.Route
	const remaining = 110 * time.Millisecond
	deadline := clock.now().Add(remaining)
	var ticket *capacity.Ticket
	out := make(chan error, 1)
	// Drain before the wait starts: an arm registered before drainArmed would
	// lose its only notification and waitArmed would report a missing wait.
	clock.drainArmed()
	go func() {
		out <- f.d.authorizeCapacitySend(context.Background(), sel, route, providerKey("fake"), route.BaseURL, &ticket, &deadline, 2)
	}()
	clock.waitArmed(t)
	ordinary := remaining
	clock.mu.Lock()
	found := false
	for _, timer := range clock.timers {
		if !timer.stopped && timer.at.Equal(clock.at.Add(ordinary)) {
			found = true
		}
	}
	clock.mu.Unlock()
	if !found {
		t.Fatalf("later send did not arm the ordinary %v deadline: %v", ordinary, clock.at)
	}
	clock.advance(ordinary - time.Millisecond)
	select {
	case err := <-out:
		t.Fatalf("later send wait ended before the ordinary deadline: %v", err)
	default:
	}
	clock.advance(2 * time.Millisecond)
	select {
	case err := <-out:
		var full *capacity.Full
		if !errors.As(err, &full) {
			t.Fatalf("later send wait error = %v, want capacity full", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("later send wait did not end at the ordinary deadline")
	}
}
