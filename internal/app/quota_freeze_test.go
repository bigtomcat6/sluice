package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

// quotaFreezeClock is a manual clock shared by the manager and the dispatch
// fixture. It never sleeps; advancing it runs the due poll work explicitly.
type quotaFreezeClock struct {
	mu sync.Mutex
	at time.Time
}

func newQuotaFreezeClock(at time.Time) *quotaFreezeClock { return &quotaFreezeClock{at: at} }
func (c *quotaFreezeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}
func (c *quotaFreezeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type quotaFreezeFixture struct {
	manager  *quotaFreezeManager
	clock    *quotaFreezeClock
	spec     configured.ProviderSpec
	revision string

	mu           sync.Mutex
	reads        int
	report       quota.Report
	deferred     *quotaFreezeDeferredRead
	pendingStart *quotaFreezeDeferredStart
	readStart    *quota.ReadFence
	readStarts   []*quota.ReadFence
}

func newQuotaFreezeFixture(t *testing.T, at time.Time, report quota.Report) *quotaFreezeFixture {
	t.Helper()
	f := &quotaFreezeFixture{
		clock:    newQuotaFreezeClock(at),
		spec:     configured.ProviderSpec{ID: "p", BaseURL: "https://quota.example.invalid/v1"},
		revision: "rev-1",
		report:   report,
	}
	f.manager = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    f.clock.now,
		Lookup: func(id string) (configured.ProviderSpec, string, bool) { return f.spec, f.revision, id == f.spec.ID },
		Digest: func(context.Context, configured.ProviderSpec) (string, bool) {
			// The fixture's one account is the key its route resolves.
			return credentials.CredentialDigest("synthetic-account-key"), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			f.mu.Lock()
			f.reads++
			deferred := f.deferred
			pendingStart := f.pendingStart
			f.mu.Unlock()
			if pendingStart != nil {
				pendingStart.entered <- struct{}{}
				<-pendingStart.release
			}
			// Model the service's actual send start before the vendor wait: a
			// denial while the scripted read is deferred is ordered after this
			// fence, while a read launched later receives a newer one.
			start := quota.NextReadFence()
			f.mu.Lock()
			fixed := f.readStart
			if len(f.readStarts) > 0 {
				fixed = f.readStarts[0]
				f.readStarts = f.readStarts[1:]
			}
			f.mu.Unlock()
			if fixed != nil {
				start = *fixed
			}
			if deferred != nil {
				deferred.entered <- struct{}{}
				<-deferred.release
			}
			// The scripted report is read after the wait, so a test can install
			// a different result while this read is genuinely on the wire.
			f.mu.Lock()
			defer f.mu.Unlock()
			report := f.report
			report.ReadStart = start
			return report
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		// Synchronous execution keeps every assertion deterministic; one call
		// still models exactly one vendor read.
		Async:    func(fn func()) { fn() },
		OnFreeze: func(string, string, time.Time) {},
	})
	return f
}

func (f *quotaFreezeFixture) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *quotaFreezeFixture) setReport(report quota.Report) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.report = report
}

// quotaFreezeDeferredRead lets one test hold a vendor read on the wire while it
// interleaves newer evidence, then apply the scripted report. It is the exact
// ordering the fencing rule exists for, without sleeping.
type quotaFreezeDeferredRead struct {
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (f *quotaFreezeFixture) deferReads() *quotaFreezeDeferredRead {
	d := &quotaFreezeDeferredRead{entered: make(chan struct{}, 8), release: make(chan struct{}, 8), done: make(chan struct{}, 8)}
	f.mu.Lock()
	f.deferred = d
	f.mu.Unlock()
	// A background launcher is required for a read to be genuinely on the wire
	// while the test commits newer evidence; each completion is joined by done.
	f.manager.async = func(fn func()) {
		go func() {
			fn()
			d.done <- struct{}{}
		}()
	}
	return d
}

// quotaFreezeDeferredStart holds one scripted read before its actual vendor
// start, modelling a read that is enqueued but has not yet reached the vendor.
type quotaFreezeDeferredStart struct {
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (f *quotaFreezeFixture) deferStarts() *quotaFreezeDeferredStart {
	d := &quotaFreezeDeferredStart{entered: make(chan struct{}, 8), release: make(chan struct{}, 8), done: make(chan struct{}, 8)}
	f.mu.Lock()
	f.pendingStart = d
	f.mu.Unlock()
	// A background launcher is required for the test to commit a denial while
	// the read is still queued; each completion is joined by done.
	f.manager.async = func(fn func()) {
		go func() {
			fn()
			d.done <- struct{}{}
		}()
	}
	return d
}

func (d *quotaFreezeDeferredStart) wait(t *testing.T, what string) {
	t.Helper()
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("read did not reach the queue: %s", what)
	}
}

func (d *quotaFreezeDeferredStart) finish(t *testing.T, what string) {
	t.Helper()
	d.release <- struct{}{}
	select {
	case <-d.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("queued read did not settle: %s", what)
	}
}

func (d *quotaFreezeDeferredRead) wait(t *testing.T, what string) {
	t.Helper()
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("vendor read did not start: %s", what)
	}
}

func (d *quotaFreezeDeferredRead) finish(t *testing.T, what string) {
	t.Helper()
	d.release <- struct{}{}
	select {
	case <-d.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("vendor read did not settle: %s", what)
	}
}

func (f *quotaFreezeFixture) route() configured.Route {
	return configured.Route{ProviderID: "p", ModelID: "m", BaseURL: "https://quota.example.invalid/v1"}
}

func quotaReport(status string, windows ...quota.Window) quota.Report {
	report := quota.Report{Status: status, Windows: windows, Balances: []quota.Balance{}}
	for i := range report.Windows {
		if report.Windows[i].ResetsAt != nil {
			report.Windows[i].ResetsAt = quotaFreezeTimePtr(report.Windows[i].ResetsAt.UTC())
		}
	}
	return report
}

func quotaFreezeTimePtr(t time.Time) *time.Time { return &t }

func quotaFreezeBool(v bool) *bool        { return &v }
func quotaFreezeFloat(v float64) *float64 { return &v }

func TestQuotaFreezeTriggersOnlyOnRealQuotaRejection(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()

	cases := []struct {
		name        string
		status      int
		failure     upstream.Failure
		complete    bool
		uncommitted bool
		want        bool
	}{
		{"402 unknown class", http.StatusPaymentRequired, upstream.Failure{}, true, true, true},
		{"402 finite quota", http.StatusPaymentRequired, upstream.Failure{Class: upstream.FailureQuota}, true, true, true},
		{"429 ordinary rate limit", http.StatusTooManyRequests, upstream.Failure{Class: upstream.FailureRateLimit}, true, true, false},
		{"429 quota classified", http.StatusTooManyRequests, upstream.Failure{Class: upstream.FailureQuota}, true, true, true},
		{"200 classified quota", http.StatusOK, upstream.Failure{Class: upstream.FailureQuota}, true, true, true},
		{"500 never quota", http.StatusInternalServerError, upstream.Failure{Class: upstream.FailureTemporary}, true, true, false},
		{"incomplete body", http.StatusPaymentRequired, upstream.Failure{Class: upstream.FailureQuota}, false, true, false},
		{"committed response", http.StatusPaymentRequired, upstream.Failure{Class: upstream.FailureQuota}, true, false, false},
		{"2xx without classification", http.StatusOK, upstream.Failure{}, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaFreezeFixture(t, at, quotaReport("ready"))
			route := f.route()
			key := "synthetic-account-key"
			until, frozen := f.manager.reject(route, key, tc.status, tc.failure, tc.complete, tc.uncommitted, at)
			if frozen != tc.want {
				t.Fatalf("frozen=%v want %v", frozen, tc.want)
			}
			if frozen && !until.After(at) {
				t.Fatalf("freeze horizon %v is not after %v", until, at)
			}
		})
	}
}

func TestQuotaFreezeNoResetScheduleAndDueRecheck(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	// An unusable report is the no-reset case: the ladder alone sets horizons.
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	want := []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute, 60 * time.Minute}

	until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	if !frozen || !until.Equal(at.Add(want[0])) {
		t.Fatalf("initial horizon %v, want %v", until, at.Add(want[0]))
	}

	now := at
	for i, d := range want {
		// Each cycle: the horizon lapses, a single probe fails with its own
		// quota denial, and the next rung is applied exactly once.
		now = now.Add(d)
		f.clock.advance(d)
		probe, blocked, _ := f.manager.claim(route, key, now)
		if blocked || probe == nil {
			t.Fatalf("cycle %d: due horizon did not admit one probe (blocked=%v)", i, blocked)
		}
		until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, now)
		next := d
		if i+1 < len(want) {
			next = want[i+1]
		}
		if !frozen || !until.Equal(now.Add(next)) {
			t.Fatalf("cycle %d: next horizon %v, want %v", i, until, now.Add(next))
		}
		// The probe's own denial settles its matching slot.
		f.manager.inconclusive(probe, now)
	}
}

func TestQuotaFreezeWaitsForKnownResetPlusGraceAndClamps(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "weekly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(reset),
	}))
	route, key := f.route(), "synthetic-account-key"
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("first rejection did not freeze")
	}
	// The immediate read reports exhaustion with a reset; the horizon becomes
	// reset+30s, never the local ladder.
	f.manager.pollDue(at)
	gate := f.manager.check(route, key, at)
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("gate = %+v, want reset+30s", gate)
	}

	// An identical follow-up read must not extend or shorten it.
	before := f.readCount()
	f.manager.pollDue(at)
	if got := f.readCount(); got != before {
		t.Fatalf("second read = %d, want no busy-loop read (%d)", got, before)
	}

	// A changed reset from the next scheduled read extends the horizon to
	// reset+30s instead of waiting for the old deadline.
	later := reset.Add(3 * time.Hour)
	f.setReport(quotaReport("ready", quota.Window{
		ID: "weekly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(later),
	}))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	gate = f.manager.check(route, key, f.clock.now())
	if !gate.Blocked || !gate.Until.Equal(later.Add(quotaFreezeGrace)) {
		t.Fatalf("changed-reset gate = %+v, want %v", gate, later.Add(quotaFreezeGrace))
	}

	// A far-future reset clamps at the 35-day maximum.
	far := quotaReport("ready", quota.Window{
		ID: "yearly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(at.Add(90 * 24 * time.Hour)),
	})
	f.setReport(far)
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	gate = f.manager.check(route, key, f.clock.now())
	if !gate.Blocked || !gate.Until.Equal(f.clock.now().Add(quotaFreezeMax)) {
		t.Fatalf("clamped gate = %+v", gate)
	}
}

// TestQuotaFreezeFarFutureResetKeepsItsCutoff proves the 35-day bound is fixed
// for one reset: identical far-future reads do not slide it forward, and after
// it lapses the account is rechecked instead of being released or extended.
func TestQuotaFreezeFarFutureResetKeepsItsCutoff(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	far := at.Add(90 * 24 * time.Hour)
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "yearly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(far),
	}))
	route, key := f.route(), "synthetic-account-key"
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("freeze was not armed")
	}
	f.manager.pollDue(at)
	cutoff := at.Add(quotaFreezeMax)
	gate := f.manager.check(route, key, at)
	if !gate.Blocked || !gate.Until.Equal(cutoff) {
		t.Fatalf("clamped gate = %+v, want %v", gate, cutoff)
	}

	// A later identical far-future reset must keep the original cutoff rather
	// than pushing the bound forward by another 35 days.
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	gate = f.manager.check(route, key, f.clock.now())
	if !gate.Blocked || !gate.Until.Equal(cutoff) {
		t.Fatalf("identical far reset moved the cutoff: %+v, want %v", gate, cutoff)
	}

	// At the cutoff the same reset can no longer set a future horizon. The
	// account is still confirmed and just rechecks; it is never released.
	f.clock.advance(cutoff.Sub(f.clock.now()))
	// Even before that recheck read exists, the lapsed cutoff never becomes an
	// automatic send.
	if gate := f.manager.check(route, key, cutoff); !gate.Blocked {
		t.Fatal("a lapsed cutoff admitted a send before its recheck")
	}
	if probe, blocked, _ := f.manager.claim(route, key, cutoff); !blocked || probe != nil {
		t.Fatal("a lapsed cutoff admitted an automatic probe")
	}
	f.manager.pollDue(cutoff)
	gate = f.manager.check(route, key, cutoff)
	if !gate.Blocked || !gate.Until.Equal(cutoff.Add(quotaFreezePoll)) {
		t.Fatalf("lapsed cutoff gate = %+v, want a plain recheck", gate)
	}
	if probe, blocked, _ := f.manager.claim(route, key, cutoff); !blocked || probe != nil {
		t.Fatal("a lapsed cutoff admitted an automatic send")
	}
	// The next recheck still sees the same confirmed exhaustion: the cutoff
	// stays where it was and the recheck remains plain.
	next := cutoff.Add(quotaFreezePoll)
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(next)
	gate = f.manager.check(route, key, next)
	if !gate.Blocked || !gate.Until.Equal(next.Add(quotaFreezePoll)) {
		t.Fatalf("post-cutoff recheck gate = %+v", gate)
	}
}

func TestQuotaFreezeOnlyOneReadPerAccountAcrossConcurrentRejects(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	f.manager.async = func(fn func()) { fn() }
	route, key := f.route(), "synthetic-account-key"

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.manager.reject(route, key, http.StatusTooManyRequests, upstream.Failure{Class: upstream.FailureQuota}, true, true, at)
		}()
	}
	wg.Wait()
	// One read per coalesced burst: the first rejection starts it, the rest
	// share the same in-flight slot.
	if got := f.readCount(); got != 1 {
		t.Fatalf("reads=%d, want 1", got)
	}
}

func TestQuotaFreezeProbeExclusivityAndForeignDenial(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

	// Force the account due so a probe can start.
	due := at.Add(5 * time.Minute)
	probe, blocked, _ := f.manager.claim(route, key, due)
	if blocked || probe == nil {
		t.Fatal("due account did not admit a probe")
	}
	// A second send must not take a probe while the first is on the wire.
	if _, blocked, _ := f.manager.claim(route, key, due); !blocked {
		t.Fatal("second concurrent probe was admitted")
	}

	// A different in-flight request's real quota denial must not settle or
	// reopen the probe; it is only pending evidence.
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, due)
	if entry := f.manager.entries[quotaFreezeMapKey(quotaFreezeAccount{provider: "p", origin: "https://quota.example.invalid", credential: credentials.CredentialDigest(key)})]; entry == nil || !entry.probeInFlight {
		t.Fatal("foreign rejection released the live probe slot")
	}

	// The probe's own success cannot silently clear an account that a newer
	// real denial already contradicted: it stays frozen.
	f.manager.succeed(probe)
	gate := f.manager.check(route, key, due)
	if !gate.Blocked {
		t.Fatal("probe success cleared an account with pending quota evidence")
	}
}

func TestQuotaFreezeRecoveryRequiresAuthoritativeEvidenceAndSingleProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "rolling", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(at.Add(30 * time.Minute)),
	}))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	f.manager.pollDue(at)

	// An unusable report retains the freeze and does not permit recovery.
	f.setReport(quotaReport("unavailable"))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatal("unusable report released a confirmed freeze")
	}

	// Authoritative no-exhaustion evidence permits exactly one probe.
	f.setReport(quotaReport("ready", quota.Window{
		ID: "rolling", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(90),
		Limited: quotaFreezeBool(false), ResetsAt: quotaFreezeTimePtr(f.clock.now().Add(30 * time.Minute)),
	}))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatal("authoritative recovery evidence did not permit the probe")
	}
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if blocked || probe == nil {
		t.Fatal("first probe was not admitted")
	}
	if _, blocked, _ := f.manager.claim(route, key, f.clock.now()); !blocked {
		t.Fatal("a second concurrent probe was admitted")
	}
	f.manager.succeed(probe)
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatal("successful probe did not clear the account")
	}
}

func TestQuotaFreezeUnsupportedReportPermitsProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

	f.setReport(quotaReport("unsupported"))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if blocked || probe == nil {
		t.Fatal("unsupported report did not permit the single probe")
	}
	// An inconclusive probe releases the slot but keeps the account frozen.
	f.manager.inconclusive(probe, f.clock.now())
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatal("inconclusive probe claimed recovery")
	}
}

func TestQuotaFreezeIdentityIsolationAndRotation(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	frozenRoute, frozenKey := f.route(), "synthetic-account-key"
	f.manager.reject(frozenRoute, frozenKey, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

	// Another provider identity is untouched.
	other := configured.Route{ProviderID: "q", ModelID: "m", BaseURL: "https://other.example.invalid/v1"}
	if gate := f.manager.check(other, "other-account-key", at); gate.Blocked {
		t.Fatal("another provider identity was blocked")
	}
	// Another model on the same account/credential is blocked.
	sameAccountOtherModel := frozenRoute
	sameAccountOtherModel.ModelID = "other-model"
	if gate := f.manager.check(sameAccountOtherModel, frozenKey, at); !gate.Blocked {
		t.Fatal("account-wide gate missed another model")
	}
	// A rotated key is a different account identity.
	if gate := f.manager.check(frozenRoute, "rotated-account-key", at); gate.Blocked {
		t.Fatal("rotated credential inherited the old account freeze")
	}
}

func TestQuotaFreezeManagerReadDropsRotatedAccount(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("ready"))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

	f.manager.digest = func(context.Context, configured.ProviderSpec) (string, bool) { return "digest-2", true }
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	if len(f.manager.entries) != 0 {
		t.Fatal("a rotated account's report updated the old identity's freeze")
	}
}

// TestQuotaFreezeDispatchScopeAndInFlightSurvival drives the real dispatcher:
// a 402 from a second request freezes that account; the request already on the
// wire finishes undisturbed; the following turn moves to another provider and
// never reopens the frozen one.
func TestQuotaFreezeDispatchScopeAndInFlightSurvival(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var mu sync.Mutex
	hosts := []string{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	sends := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		sends++
		n := sends
		mu.Unlock()
		switch n {
		case 1:
			// The first request is on the wire before any freeze exists. The
			// test holds its response open while another request freezes.
			enteredOnce.Do(func() { close(entered) })
			<-release
			return hotResponse(http.StatusOK, hotOK), nil
		case 2:
			// The concurrent request receives the real 402 and freezes.
			return hotResponse(http.StatusPaymentRequired, `{"error":{"message":"quota"}}`), nil
		default:
			return hotResponse(http.StatusOK, hotOK), nil
		}
	}), func(s *seams) { s.now = clock.now })

	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			// The manager verifies the credential still matches; use the real
			// resolver so this e2e test exercises the same identity.
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			return quotaReport("unavailable")
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})

	first := make(chan error, 1)
	go func() {
		w, err := failoverDispatchSession(d, context.Background(), false, "in-flight")
		if err == nil && w.Code != http.StatusOK {
			err = fmt.Errorf("in-flight status %d", w.Code)
		}
		first <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first send did not reach the wire")
	}

	// The concurrent turn's first send is the real 402, then it fails over to
	// the next provider and succeeds.
	w, err := failoverDispatchSession(d, context.Background(), false, "freezing-turn")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("freezing turn = %d %v", w.Code, err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("already-on-wire request was disturbed: %v", err)
	}

	// The frozen account is skipped on the next turn: exactly one send and it
	// is not the frozen provider.
	mu.Lock()
	before := len(hosts)
	frozenHost := hosts[0]
	mu.Unlock()
	w, err = failoverDispatchSession(d, context.Background(), false, "next-turn")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("next turn = %d %v", w.Code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hosts) != before+1 {
		t.Fatalf("real sends after freeze = %d, want exactly one alternate (%v)", len(hosts)-before, hosts[before:])
	}
	if hosts[len(hosts)-1] == frozenHost {
		t.Fatal("frozen provider was retried")
	}
}

func TestQuotaFreezeStrictTerminatesWithoutMoving(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var calls int
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		now: clock.now,
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			return "KEY-" + ref.Env, nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, hotOK), nil
		}),
	})
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			return quotaReport("unavailable")
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})
	frozen, err := d.Freeze(context.Background(), "deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), frozen.Route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if _, armed := d.quotaFreeze.reject(frozen.Route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !armed {
		t.Fatal("test did not arm the strict target's freeze")
	}

	authority := strictselection.NewAuthority()
	pair, err := authority.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, authority, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), authority, claimed.Handle); err == nil {
		t.Fatal("frozen strict target was dispatched")
	}
	if calls != 0 {
		t.Fatalf("frozen strict target still sent: %d", calls)
	}
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("strict frozen status = %d", recorder.Code)
	}
}

// quotaFreezeResponses429 proves a real Responses `insufficient_quota` 429 uses
// the same finite quota class with the frozen route's protocol, so it freezes an
// account while an ordinary 429 does not.
func TestQuotaFreezeResponsesQuotaClassification(t *testing.T) {
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-responses"})
	body := `{"error":{"type":"insufficient_quota","message":"quota"}}`
	observation, readErr := upstream.ReadHTTPFailure(io.NopCloser(strings.NewReader(body)), http.StatusTooManyRequests, classifier)
	if readErr != nil || observation.Failure.Class != upstream.FailureQuota {
		t.Fatalf("classification = %+v err=%v", observation.Failure, readErr)
	}
	ordinary := `{"error":{"type":"rate_limit_error","message":"slow down"}}`
	observation, readErr = upstream.ReadHTTPFailure(io.NopCloser(strings.NewReader(ordinary)), http.StatusTooManyRequests, classifier)
	if readErr != nil || observation.Failure.Class != upstream.FailureRateLimit {
		t.Fatalf("ordinary 429 classification = %+v err=%v", observation.Failure, readErr)
	}
}

func TestQuotaFreezeExhaustionAdapterUsesReviewedRule(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	zero := 0.0
	report := quota.Report{
		Status: "ready",
		Windows: []quota.Window{{
			ID: "weekly", Unit: "percent", Limit: quotaFreezeFloat(100), Remaining: &zero,
			Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(reset),
		}},
		Balances: []quota.Balance{},
	}
	exhaustion, exhausted := quotaFreezeExhaustionOf(report, at)
	if !exhausted || exhaustion.Window != "weekly" || exhaustion.ResetAt == nil || !exhaustion.ResetAt.Equal(reset) {
		t.Fatalf("adapter = %+v exhausted=%v", exhaustion, exhausted)
	}
	// A partial report with no exhausted window is authoritative recovery.
	if _, exhausted := quotaFreezeExhaustionOf(quota.Report{Status: "partial", Windows: []quota.Window{}}, at); exhausted {
		t.Fatal("empty partial report claimed exhaustion")
	}
	// A failed report is not a routing observation.
	if _, exhausted := quotaFreezeExhaustionOf(quota.Report{Status: "unavailable"}, at); exhausted {
		t.Fatal("failed report claimed exhaustion")
	}
	// A display-only informational budget the key does not spend can never
	// freeze its account.
	informationalZero := 0.0
	informational := quota.Report{Status: "ready", Windows: []quota.Window{
		{ID: "monthly-vibe", Unit: "currency", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(90), PaygEnabled: quotaFreezeBool(false)},
		{ID: "monthly-studio", Unit: "currency", Informational: true, Limit: quotaFreezeFloat(50), Remaining: &informationalZero, UsedPercent: quotaFreezeFloat(100), PaygEnabled: quotaFreezeBool(false)},
	}}
	if _, exhausted := quotaFreezeExhaustionOf(informational, at); exhausted {
		t.Fatal("informational window froze the account")
	}
}

// TestQuotaFreezeOrdinary429DoesNotFreeze drives the real dispatcher: an
// ordinary rate-limit 429 fails over and leaves the account usable, while the
// next turn may still start on that same provider.
func TestQuotaFreezeOrdinary429DoesNotFreeze(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var mu sync.Mutex
	hosts := []string{}
	sends := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		sends++
		n := sends
		mu.Unlock()
		if n <= 2 {
			// Both attempts of the first turn are ordinary rate limits.
			return hotResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"slow down"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			return quotaReport("unavailable")
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})

	if _, err := failoverDispatchSession(d, context.Background(), false, "rate-limited"); err == nil {
		t.Fatal("expected the ordinary 429 turn to fail after both attempts")
	}
	// The first turn used both permitted attempts and failed over normally.
	mu.Lock()
	firstTurn := len(hosts)
	mu.Unlock()
	if firstTurn != 2 {
		t.Fatalf("first turn sends = %d, want 2 (%v)", firstTurn, hosts)
	}
	if len(d.quotaFreeze.entries) != 0 {
		t.Fatalf("ordinary 429 froze an account: %+v", d.quotaFreeze.entries)
	}
	// A later turn is still served normally: the ordinary 429 only used the
	// pre-existing health projection, never the account quota gate.
	w, err := failoverDispatchSession(d, context.Background(), false, "after-rate-limit")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("next turn = %d %v", w.Code, err)
	}
	if len(d.quotaFreeze.entries) != 0 {
		t.Fatalf("later turn armed a freeze: %+v", d.quotaFreeze.entries)
	}
}

// TestQuotaFreezeScopeAcrossModelsAndNextTurn drives the real dispatcher: one
// model's 402 blocks the account's other model in the same turn's remaining
// candidates, and the account stays frozen on the following turn while another
// provider keeps serving.
func TestQuotaFreezeScopeAcrossModelsAndNextTurn(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var mu sync.Mutex
	calls := []string{}
	sends := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		sends++
		n := sends
		calls = append(calls, r.URL.Host)
		mu.Unlock()
		if n == 1 {
			return hotResponse(http.StatusPaymentRequired, `{"error":{"message":"quota"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			return quotaReport("unavailable")
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})

	w, err := failoverDispatchSession(d, context.Background(), false, "scope-turn")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("freezing turn = %d %v", w.Code, err)
	}
	// Exactly two sends: the 402 and one healthy alternate. The account-wide
	// gate must not fall through to another model of the same account.
	mu.Lock()
	if len(calls) != 2 {
		t.Fatalf("sends in freezing turn = %d (%v)", len(calls), calls)
	}
	frozenHost := calls[0]
	mu.Unlock()

	// The same account cannot start again on the next turn.
	before := len(calls)
	w, err = failoverDispatchSession(d, context.Background(), false, "scope-next")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("next turn = %d %v", w.Code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != before+1 {
		t.Fatalf("sends after freeze = %d (%v)", len(calls)-before, calls[before:])
	}
	for _, host := range calls[before:] {
		if host == frozenHost {
			t.Fatalf("frozen account was retried on the next turn: %v", calls[before:])
		}
	}
}

// TestQuotaFreezeSingleRecoveryProbe drives the real dispatcher through the
// recovery path: authoritative no-exhaustion evidence permits exactly one probe
// send across models/routes; success clears the account, and a following turn
// is unrestricted.
func TestQuotaFreezeSingleRecoveryProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var mu sync.Mutex
	sends := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		mu.Lock()
		sends++
		mu.Unlock()
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			// Authoritative recovery evidence: a ready report with allowance.
			return quotaReport("ready", quota.Window{
				ID: "rolling", Unit: "percent",
				Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(50),
				Limited: quotaFreezeBool(false), ResetsAt: quotaFreezeTimePtr(clock.now().Add(time.Hour)),
			})
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})

	frozen, err := d.Freeze(context.Background(), "build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), frozen.Route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	// The initial quota read proves recovery and admits the single probe.
	if _, armed := d.quotaFreeze.reject(frozen.Route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !armed {
		t.Fatal("test did not arm the target's freeze")
	}
	if gate := d.quotaFreeze.check(frozen.Route, key, at); gate.Blocked {
		t.Fatal("authoritative evidence did not permit the probe")
	}
	mu.Lock()
	before := sends
	mu.Unlock()
	w, err := failoverDispatchSession(d, context.Background(), false, "probe")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("probe turn = %d %v", w.Code, err)
	}
	mu.Lock()
	probeSends := sends - before
	mu.Unlock()
	if probeSends != 1 {
		t.Fatalf("probe sends = %d, want exactly one", probeSends)
	}
	if len(d.quotaFreeze.entries) != 0 {
		t.Fatal("successful probe did not clear the account")
	}
	// The next turn is ordinary again.
	if _, err := failoverDispatchSession(d, context.Background(), false, "after-probe"); err != nil {
		t.Fatalf("turn after recovery: %v", err)
	}
}

// TestQuotaFreezeHardGateEvenN1PassiveBypass proves the single-attempt
// health-bypass send still cannot reach a frozen account: the last pre-send
// reserve runs outside the bypass.
func TestQuotaFreezeHardGateEvenN1PassiveBypass(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var mu sync.Mutex
	sends := 0
	// A single frozen provider: the N=1 health exception has no alternate to
	// choose, so any send would prove the bypass also bypassed this gate.
	d, _ := attemptDispatcherWithPlan(t, 1, nil, []string{"fake"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		mu.Lock()
		sends++
		mu.Unlock()
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
			key, err := d.resolveCredential(context.Background(), spec.Credential)
			if err != nil {
				return "", false
			}
			return credentials.CredentialDigest(key), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			return quotaReport("unavailable")
		},
		Evaluate: quotaFreezeExhaustionOf,
		Context:  context.Background(),
		Async:    func(fn func()) { fn() },
	})
	route, err := d.runtime.Load().Graph().RouteModel("build", "fake", "large")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if _, frozen := d.quotaFreeze.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("freeze was not armed")
	}
	if len(d.quotaFreeze.entries) != 1 {
		t.Fatalf("freeze entries = %d, want 1", len(d.quotaFreeze.entries))
	}

	w, err := failoverDispatchSession(d, context.Background(), false, "n1")
	if err == nil {
		t.Fatalf("N=1 sent to a frozen account: status=%d", w.Code)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("N=1 frozen terminal status = %d", w.Code)
	}
	if after := w.Header().Get("Retry-After"); after == "" {
		t.Fatal("frozen terminal has no Retry-After")
	}
	mu.Lock()
	defer mu.Unlock()
	if sends != 0 {
		t.Fatalf("N=1 bypass reached the wire %d times", sends)
	}
}

// TestQuotaFreezeManagerReadRetainsOnUnprovableIdentity: a transient credential
// resolution failure cannot prove rotation, so the freeze stays and retries.
func TestQuotaFreezeManagerReadRetainsOnUnprovableIdentity(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

	f.manager.digest = func(context.Context, configured.ProviderSpec) (string, bool) { return "", false }
	// The scheduled read is due, but keep the captured clock inside the first
	// freeze horizon so the retained gate is observable.
	f.clock.advance(time.Minute)
	f.manager.pollDue(at.Add(quotaFreezePoll))
	if len(f.manager.entries) != 1 {
		t.Fatal("an unprovable credential dropped the freeze")
	}
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatalf("freeze no longer blocks after an unprovable read: %+v", gate)
	}
	if reads := f.readCount(); reads != 1 {
		t.Fatalf("reads=%d, want the one scheduled attempt", reads)
	}
}

// TestQuotaFreezeDueReadIsSpentOnceWhenUnusable proves an unusable report at an
// honest horizon does not turn the one-minute poll into a read every minute.
func TestQuotaFreezeDueReadIsSpentOnceWhenUnusable(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	// A confirmed no-reset exhaustion arms the five-minute ladder and the
	// honest due read at its horizon.
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "weekly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true),
	}))
	route, key := f.route(), "synthetic-account-key"
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("freeze was not armed")
	}
	if reads := f.readCount(); reads != 1 {
		t.Fatalf("initial reads=%d, want 1", reads)
	}
	// The horizon read is the single read at due; the report is now unusable.
	f.setReport(quotaReport("unavailable"))
	horizon := at.Add(5 * time.Minute)
	f.clock.advance(5 * time.Minute)
	f.manager.pollDue(horizon)
	if reads := f.readCount(); reads != 2 {
		t.Fatalf("due reads=%d, want 2", reads)
	}
	if gate := f.manager.check(route, key, horizon); !gate.Blocked {
		t.Fatal("unusable report released an expired confirmed freeze")
	}
	if probe, blocked, _ := f.manager.claim(route, key, horizon); !blocked || probe != nil {
		t.Fatal("unusable report admitted a probe at confirmed expiry")
	}
	// The next minute must not spend another read at the same lapsed horizon.
	f.clock.advance(time.Minute)
	f.manager.pollDue(f.clock.now())
	if reads := f.readCount(); reads != 2 {
		t.Fatalf("post-due reads=%d, want no busy loop (2)", reads)
	}
	// A later supported recovery or unsupported response can admit a probe.
	f.setReport(quotaReport("unsupported"))
	f.clock.advance(quotaFreezePoll - time.Minute)
	f.manager.pollDue(f.clock.now())
	if probe, blocked, _ := f.manager.claim(route, key, f.clock.now()); blocked || probe == nil {
		t.Fatal("scheduled unsupported result did not permit a probe after expiry")
	}
}

func TestQuotaFreezeRejectsPreDenialSharedQuotaRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepared bool
	}{
		{"cached legacy read", false},
		{"in-flight prepared read", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "synthetic-account-key"
			t.Setenv("QUOTA_FREEZE_TEST_KEY", key)
			synctest.Test(t, func(t *testing.T) {
				// The ordinary query owns the first healthy observation. A
				// prepared read completes only after the freeze query has joined
				// it; its completion timestamp must not make it usable evidence.
				var reads int
				release := make(chan struct{})
				oldTransport := http.DefaultTransport
				http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					reads++
					return hotResponse(http.StatusOK, `{"usage":{"rolling":{"percent":10,"status":"ok"}}}`), nil
				})
				service := quota.New()
				http.DefaultTransport = oldTransport
				spec := configured.ProviderSpec{ID: "test", BaseURL: "https://opencode.ai/zen/go/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_FREEZE_TEST_KEY"}}
				coordinator := &quotaCoordinator{legacy: service}
				query := func(ctx context.Context, spec configured.ProviderSpec, revision string, refresh bool) quota.Report {
					return coordinator.Query(ctx, spec, revision, refresh)
				}
				if tc.prepared {
					spec.BaseURL = "https://amr-link.open-design.ai/v1"
					request := quota.ReadRequest{
						Provider: spec.ID, ConfigRevision: "rev", BaseURL: spec.BaseURL, Vendor: "opendesign", BindingRevision: "binding",
						Read: func(ctx context.Context) quota.Report {
							reads++
							if reads == 1 {
								select {
								case <-release:
								case <-ctx.Done():
									return quotaReport("unavailable")
								}
							}
							return quotaReport("ready", quota.Window{ID: "rolling", Remaining: quotaFreezeFloat(90)})
						},
					}
					query = func(ctx context.Context, _ configured.ProviderSpec, _ string, refresh bool) quota.Report {
						return service.GetPrepared(ctx, request, refresh)
					}
				}
				manager := newQuotaFreezeManager(quotaFreezeDeps{
					Lookup: func(string) (configured.ProviderSpec, string, bool) { return spec, "rev", true },
					Digest: quotaFreezeDigest, Query: query, Evaluate: quotaFreezeExhaustionOf,
				})
				defer manager.Close()
				route := configured.Route{ProviderID: spec.ID, BaseURL: spec.BaseURL}
				normal := make(chan quota.Report, 1)
				go func() { normal <- query(context.Background(), spec, "rev", false) }()
				synctest.Wait()
				if reads != 1 {
					t.Fatalf("ordinary quota reads=%d before denial, want 1", reads)
				}
				manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, time.Now())
				synctest.Wait()
				if tc.prepared {
					time.Sleep(time.Second) // finish after denial on the synctest clock
				}
				close(release)
				if original := <-normal; original.Status != "ready" {
					t.Fatalf("ordinary caller lost its report: %+v", original)
				}
				synctest.Wait()
				if gate := manager.check(route, key, time.Now()); !gate.Blocked {
					t.Fatal("pre-denial shared report released the freeze")
				}
				if probe, blocked, _ := manager.claim(route, key, time.Now()); !blocked || probe != nil {
					t.Fatal("pre-denial shared report admitted a probe")
				}
				if ordinary := query(context.Background(), spec, "rev", true); ordinary.Status != "ready" || reads != 1 {
					t.Fatalf("freeze changed ordinary cache cadence: status=%s reads=%d", ordinary.Status, reads)
				}

				time.Sleep(quotaFreezePoll) // synctest clock; no wall-clock sleep
				manager.pollDue(time.Now())
				synctest.Wait()
				if probe, blocked, _ := manager.claim(route, key, time.Now()); blocked || probe == nil || reads != 2 {
					t.Fatalf("fresh shared report did not admit a probe: blocked=%v reads=%d", blocked, reads)
				}
			})
		})
	}
}

func TestQuotaFreezeSharesFrontendReadStartedAfterDenial(t *testing.T) {
	for _, tc := range []struct {
		name        string
		queue, send time.Duration
		closeQueued bool
	}{
		{name: "short queue", queue: time.Second},
		{name: "past control budget", queue: 7 * time.Second},
		{name: "past old freeze timeout", queue: 7 * time.Second, send: 6 * time.Second},
		{name: "manager closes while queued", queue: 7 * time.Second, send: 6 * time.Second, closeQueued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "synthetic-account-key"
			t.Setenv("QUOTA_FREEZE_TEST_KEY", key)
			synctest.Test(t, func(t *testing.T) {
				var reads, evaluations atomic.Int32
				oldTransport := http.DefaultTransport
				http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					reads.Add(1)
					if tc.send > 0 {
						select {
						case <-time.After(tc.send):
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return hotResponse(http.StatusOK, `{"usage":{"rolling":{"percent":10,"status":"ok"}}}`), nil
				})
				service := quota.New()
				http.DefaultTransport = oldTransport
				// This account occupies the turn while the frontend's read for a
				// different account is admitted, but hasn't started yet.
				blocker := quota.ReadRequest{Provider: "other", Vendor: "opencode-go", Read: func(context.Context) quota.Report {
					time.Sleep(tc.queue)
					return quotaReport("ready")
				}}
				go service.GetPrepared(context.Background(), blocker, false)
				synctest.Wait()

				spec := configured.ProviderSpec{ID: "test", BaseURL: "https://opencode.ai/zen/go/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_FREEZE_TEST_KEY"}}
				query := (&quotaCoordinator{legacy: service}).Query
				clock := newQuotaFreezeClock(time.Now())
				manager := newQuotaFreezeManager(quotaFreezeDeps{
					Now:    clock.now,
					Lookup: func(string) (configured.ProviderSpec, string, bool) { return spec, "rev", true },
					Digest: quotaFreezeDigest,
					Evaluate: func(report quota.Report, at time.Time) (quotaFreezeExhaustion, bool) {
						evaluations.Add(1)
						return quotaFreezeExhaustionOf(report, at)
					},
					Query: func(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool) quota.Report {
						return query(ctx, p, revision, refresh)
					},
				})
				defer manager.Close()
				frontend := make(chan quota.Report, 1)
				start := time.Now()
				go func() { frontend <- query(context.Background(), spec, "rev", false) }()
				synctest.Wait()
				if reads.Load() != 0 {
					t.Fatal("frontend read did not wait behind the same-vendor account")
				}
				route := configured.Route{ProviderID: spec.ID, BaseURL: spec.BaseURL}
				at := clock.now()
				manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)

				first := <-frontend
				synctest.Wait()
				if tc.queue > quota.CallerBudget {
					if elapsed := time.Since(start); elapsed != quota.CallerBudget {
						t.Fatalf("frontend detached after %v, want %v", elapsed, quota.CallerBudget)
					}
					if first.Status != "unavailable" || first.ErrorCode != "queued" || first.UpdatedAt != nil || len(first.Windows) != 0 || len(first.Balances) != 0 {
						t.Fatalf("frontend queued report carried account data: %+v", first)
					}
					if probe, blocked, _ := manager.claim(route, key, clock.now()); !blocked || probe != nil {
						t.Fatal("queued report admitted a probe before the vendor read")
					}
					if got := reads.Load(); got != 0 {
						t.Fatalf("queued marker added a vendor send: %d", got)
					}
					if got := evaluations.Load(); got != 0 {
						t.Fatalf("queued marker was considered quota evidence: %d evaluations", got)
					}
					if tc.closeQueued {
						closeAt := time.Now()
						manager.Close()
						if time.Now() != closeAt {
							t.Fatal("manager close waited for the still-queued shared job")
						}
					}
					// The frontend detached at its control budget, but the freeze's
					// scheduled read owns no control request and awaits the same
					// shared completion. The vendor turn opens after the denial, so
					// the result is genuinely fresh and must be applied without an
					// extra poll.
					time.Sleep(tc.queue + tc.send)
					synctest.Wait()
				} else if first.Status != "ready" {
					t.Fatalf("frontend did not get the coalesced vendor report: %+v", first)
				}
				if tc.closeQueued {
					if got := evaluations.Load(); got != 0 {
						t.Fatalf("closed manager evaluated the shared report: %d evaluations", got)
					}
				} else {
					if got := evaluations.Load(); got != 1 {
						t.Fatalf("freeze did not evaluate the shared report exactly once: %d evaluations", got)
					}
					if probe, blocked, _ := manager.claim(route, key, clock.now()); blocked || probe == nil {
						t.Fatal("report that started after denial did not admit a probe")
					}
				}
				if cached := query(context.Background(), spec, "rev", false); cached.Status != "ready" || reads.Load() != 1 {
					t.Fatalf("frontend GET did not reuse the shared report: status=%s reads=%d", cached.Status, reads.Load())
				}
			})
		})
	}
}

// TestQuotaFreezeOrdersDenialAgainstActualVendorStart pins both sides of the
// start fence: a denial that lands while the read is still queued must accept
// the report that starts afterwards, while a denial after the send started must
// not let its stale report thaw the account. The generation captured at enqueue
// cannot distinguish these cases.
func TestQuotaFreezeOrdersDenialAgainstActualVendorStart(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	healthy := quotaReport("ready", quota.Window{
		ID: "rolling", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(90),
		Limited: quotaFreezeBool(false),
	})

	t.Run("denial while queued accepts the fresh start", func(t *testing.T) {
		f := newQuotaFreezeFixture(t, at, healthy)
		route, key := f.route(), "synthetic-account-key"
		queued := f.deferStarts()
		if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
			t.Fatal("freeze was not armed")
		}
		queued.wait(t, "scheduled read")

		// This read is still waiting for its vendor turn. A newer denial is
		// older than the send it will start.
		newer := at.Add(time.Minute)
		f.clock.advance(time.Minute)
		if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, newer); !frozen {
			t.Fatal("newer denial did not record evidence")
		}
		queued.finish(t, "scheduled read")

		if gate := f.manager.check(route, key, newer); gate.Blocked {
			t.Fatalf("read started after the newest denial did not thaw the account: %+v", gate)
		}
		if probe, blocked, _ := f.manager.claim(route, key, newer); blocked || probe == nil {
			t.Fatal("fresh report did not admit the single probe")
		}
	})

	t.Run("denial after start rejects the stale report", func(t *testing.T) {
		f := newQuotaFreezeFixture(t, at, healthy)
		route, key := f.route(), "synthetic-account-key"
		started := f.deferReads()
		if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
			t.Fatal("freeze was not armed")
		}
		started.wait(t, "scheduled read")

		// The read already reached the vendor. The denial is newer evidence and
		// the healthy result describes the account before it.
		newer := at.Add(time.Minute)
		f.clock.advance(time.Minute)
		if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, newer); !frozen {
			t.Fatal("newer denial did not record evidence")
		}
		started.finish(t, "scheduled read")

		if gate := f.manager.check(route, key, newer); !gate.Blocked {
			t.Fatalf("stale healthy report thawed the account: %+v", gate)
		}
		if probe, blocked, _ := f.manager.claim(route, key, newer); !blocked || probe != nil {
			t.Fatal("stale healthy report admitted a probe")
		}
	})
}

// TestQuotaFreezeScheduledReadAwaitsVendorPastCallerBudget proves the freeze's
// scheduled read owns no control request: a vendor answer after the five-second
// control budget still decides recovery, instead of being cached unseen and
// expiring before the next fifteen-minute poll.
func TestQuotaFreezeScheduledReadAwaitsVendorPastCallerBudget(t *testing.T) {
	const key = "synthetic-account-key"
	t.Setenv("QUOTA_FREEZE_TEST_KEY", key)
	synctest.Test(t, func(t *testing.T) {
		var reads, evaluations atomic.Int32
		oldTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			reads.Add(1)
			time.Sleep(6 * time.Second)
			return hotResponse(http.StatusOK, `{"usage":{"rolling":{"percent":10,"status":"ok"}}}`), nil
		})
		service := quota.New()
		http.DefaultTransport = oldTransport
		spec := configured.ProviderSpec{ID: "test", BaseURL: "https://opencode.ai/zen/go/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_FREEZE_TEST_KEY"}}
		clock := newQuotaFreezeClock(time.Now())
		manager := newQuotaFreezeManager(quotaFreezeDeps{
			Now:    clock.now,
			Lookup: func(string) (configured.ProviderSpec, string, bool) { return spec, "rev", true },
			Digest: quotaFreezeDigest,
			Evaluate: func(report quota.Report, at time.Time) (quotaFreezeExhaustion, bool) {
				evaluations.Add(1)
				return quotaFreezeExhaustionOf(report, at)
			},
			Query: func(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool) quota.Report {
				return (&quotaCoordinator{legacy: service}).Query(ctx, p, revision, refresh)
			},
		})
		defer manager.Close()
		route := configured.Route{ProviderID: spec.ID, BaseURL: spec.BaseURL}
		at := clock.now()
		if _, frozen := manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
			t.Fatal("freeze was not armed")
		}
		synctest.Wait()
		if got := reads.Load(); got != 1 {
			t.Fatalf("vendor reads=%d, want the scheduled send", got)
		}
		// The old control budget would detach here and schedule the next poll
		// fifteen minutes away; the freeze must still be waiting for this send.
		time.Sleep(quota.CallerBudget)
		synctest.Wait()
		if got := evaluations.Load(); got != 0 {
			t.Fatalf("freeze evaluated a report before the vendor answered: %d", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := evaluations.Load(); got != 1 {
			t.Fatalf("freeze did not evaluate the awaited report: %d evaluations", got)
		}
		if probe, blocked, _ := manager.claim(route, key, clock.now()); blocked || probe == nil {
			t.Fatal("the awaited healthy report did not admit the single probe")
		}
		if got := reads.Load(); got != 1 {
			t.Fatalf("the awaited report added another vendor send: %d", got)
		}
	})
}

// TestQuotaFreezeStaleReportCannotUndoNewerDeadline pins the ordering fence: a
// due read that started before a newer real denial must not apply its stale
// healthy result and undo the deadline that denial just set. The confirmed
// account also waits for that due result instead of admitting a probe on it.
func TestQuotaFreezeStaleReportCannotUndoNewerDeadline(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	// A confirmed no-reset exhaustion spends exactly one read at its horizon.
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "weekly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true),
	}))
	route, key := f.route(), "synthetic-account-key"
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("freeze was not armed")
	}
	if reads := f.readCount(); reads != 1 {
		t.Fatalf("initial reads=%d, want 1", reads)
	}

	// The first due read starts at the lapsed horizon and stays on the wire.
	deferred := f.deferReads()
	horizon := at.Add(5 * time.Minute)
	f.clock.advance(5 * time.Minute)
	f.manager.pollDue(horizon)
	deferred.wait(t, "due read")

	// A newer real denial arrives while that read is still in flight. It is
	// newer evidence and starts the next cycle on its own.
	newer := horizon.Add(time.Minute)
	f.clock.advance(time.Minute)
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, newer); !frozen {
		t.Fatal("newer denial did not record evidence")
	}
	gate := f.manager.check(route, key, newer)
	if !gate.Blocked || !gate.Until.Equal(newer.Add(15*time.Minute)) {
		t.Fatalf("newer denial gate = %+v, want the next rung", gate)
	}
	if probe, blocked, _ := f.manager.claim(route, key, newer); !blocked || probe != nil {
		t.Fatal("the due read in flight admitted a probe before its result")
	}

	// The stale report is now healthy. Applying it would clear the freeze or
	// shorten the deadline the newer denial just set.
	f.setReport(quotaReport("ready", quota.Window{
		ID: "rolling", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(90),
		Limited: quotaFreezeBool(false), ResetsAt: quotaFreezeTimePtr(newer.Add(time.Hour)),
	}))
	deferred.finish(t, "due read")
	gate = f.manager.check(route, key, newer)
	if !gate.Blocked || !gate.Until.Equal(newer.Add(15*time.Minute)) {
		t.Fatalf("stale healthy report changed the gate: %+v", gate)
	}
	if probe, blocked, _ := f.manager.claim(route, key, newer); !blocked || probe != nil {
		t.Fatal("stale healthy report admitted a probe")
	}

	// The next scheduled read is the next fact; its healthy result permits the
	// single probe instead of being ignored forever.
	next := newer.Add(quotaFreezePoll)
	f.clock.advance(quotaFreezePoll)
	deferredNext := f.deferReads()
	f.manager.pollDue(next)
	deferredNext.wait(t, "next scheduled read")
	deferredNext.finish(t, "next scheduled read")
	if gate := f.manager.check(route, key, next); gate.Blocked {
		t.Fatalf("a current healthy report did not permit the probe: %+v", gate)
	}
}

// TestQuotaFreezeConfirmedDueReadOwnsAdmission proves a confirmed freeze whose
// horizon lapsed waits for the due read already on the wire: no send may claim
// the slot from pre-read state and turn that stale result into a recovery.
func TestQuotaFreezeConfirmedDueReadOwnsAdmission(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	// A confirmed no-reset exhaustion spends exactly one read at its horizon.
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", quota.Window{
		ID: "weekly", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0),
		Limited: quotaFreezeBool(true),
	}))
	route, key := f.route(), "synthetic-account-key"
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("freeze was not armed")
	}
	if reads := f.readCount(); reads != 1 {
		t.Fatalf("initial reads=%d, want 1", reads)
	}

	// The due read for the lapsed horizon is on the wire, still exhaustion.
	deferred := f.deferReads()
	horizon := at.Add(5 * time.Minute)
	f.clock.advance(5 * time.Minute)
	f.manager.pollDue(horizon)
	deferred.wait(t, "due read")
	if gate := f.manager.check(route, key, horizon); !gate.Blocked {
		t.Fatal("a lapsed confirmed freeze admitted a send before its due read")
	}
	if probe, blocked, _ := f.manager.claim(route, key, horizon); !blocked || probe != nil {
		t.Fatal("a lapsed confirmed freeze admitted a probe before its due read")
	}

	// The due result is the fact that decides admission: a healthy report
	// permits the single probe only after it returns.
	f.setReport(quotaReport("ready", quota.Window{
		ID: "rolling", Unit: "percent",
		Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(90),
		Limited: quotaFreezeBool(false), ResetsAt: quotaFreezeTimePtr(horizon.Add(time.Hour)),
	}))
	deferred.finish(t, "due read")
	if reads := f.readCount(); reads != 2 {
		t.Fatalf("reads=%d, want exactly one due read", reads)
	}
	if gate := f.manager.check(route, key, horizon); gate.Blocked {
		t.Fatalf("the due healthy result did not permit the probe: %+v", gate)
	}
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("the due healthy result did not admit the single probe")
	}
}

// quotaFreezeResponsesQuotaEnvelope is the complete HTTP 200 Responses error
// envelope a real quota refusal can arrive as. Its finite class is quota, so a
// pre-commit relay must arm the account gate exactly like a 402.
const quotaFreezeResponsesQuotaEnvelope = `{"type":"error","sequence_number":0,"code":"insufficient_quota","message":"synthetic"}`

// quotaFreezeResponsesResult is the complete Responses terminal a successful
// provider answers with, so the same fixture can prove later sends.
const quotaFreezeResponsesResult = `{"id":"resp_synthetic","model":"vendor/large","status":"completed","output":[{"type":"message","id":"msg_synthetic","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":2}}`

// TestQuotaFreezeHTTP200EnvelopeOnOrdinaryAndStrictPaths proves the relay's
// pre-commit quota envelope is real evidence on both real dispatch paths: the
// ordinary failover path must not move after it or reopen the account, and the
// strict path must not keep sending later turns. The sanitized local commit
// hides the status, so the gateway's memory-only flag is the only carrier.
func TestQuotaFreezeHTTP200EnvelopeOnOrdinaryAndStrictPaths(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()

	t.Run("ordinary failover does not move or reopen", func(t *testing.T) {
		clock := newQuotaFreezeClock(at)
		var mu sync.Mutex
		hosts := []string{}
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			hosts = append(hosts, r.URL.Host)
			mu.Unlock()
			return hotResponse(http.StatusOK, quotaFreezeResponsesQuotaEnvelope), nil
		}), func(s *seams) { s.now = clock.now })
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
		d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
			Now:    clock.now,
			Lookup: quotaFreezeLookup(d.runtime),
			Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
				key, err := d.resolveCredential(context.Background(), spec.Credential)
				if err != nil {
					return "", false
				}
				return credentials.CredentialDigest(key), true
			},
			Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
				return quotaReport("unavailable")
			},
			Evaluate: quotaFreezeExhaustionOf,
			Context:  context.Background(),
			Async:    func(fn func()) { fn() },
		})

		w, err := failoverDispatchSession(d, context.Background(), false, "envelope-freeze")
		if err == nil || w.Code < 500 || w.Code == http.StatusOK {
			t.Fatalf("quota envelope turn = %d %v", w.Code, err)
		}
		// The envelope grants no fallback, and the account gate then refuses
		// every later candidate of that frozen account, so a second provider is
		// never sent in this turn.
		mu.Lock()
		sends := len(hosts)
		frozenHost := ""
		if sends > 0 {
			frozenHost = hosts[0]
		}
		seen := append([]string(nil), hosts...)
		mu.Unlock()
		if sends != 1 {
			t.Fatalf("quota envelope moved to another candidate: %d sends (%v)", sends, seen)
		}
		if len(d.quotaFreeze.entries) != 1 {
			t.Fatalf("entries = %+v, want the one frozen account", d.quotaFreeze.entries)
		}

		// A later turn may serve through the other configured provider but must
		// never reach the frozen account again.
		_, _ = failoverDispatchSession(d, context.Background(), false, "envelope-next")
		mu.Lock()
		defer mu.Unlock()
		for _, host := range hosts[1:] {
			if host == frozenHost {
				t.Fatalf("a later turn reached the frozen account: %v", hosts[1:])
			}
		}
	})

	t.Run("strict terminates and later turns stay gated", func(t *testing.T) {
		clock := newQuotaFreezeClock(at)
		var calls int
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, quotaFreezeResponsesQuotaEnvelope), nil
		}), func(s *seams) { s.now = clock.now })
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
		d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
			Now:    clock.now,
			Lookup: quotaFreezeLookup(d.runtime),
			Digest: func(_ context.Context, spec configured.ProviderSpec) (string, bool) {
				key, err := d.resolveCredential(context.Background(), spec.Credential)
				if err != nil {
					return "", false
				}
				return credentials.CredentialDigest(key), true
			},
			Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
				return quotaReport("unavailable")
			},
			Evaluate: quotaFreezeExhaustionOf,
			Context:  context.Background(),
			Async:    func(fn func()) { fn() },
		})

		a := strictselection.NewAuthority()
		pair, err := a.Register("opencode-1", "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "fake", "build", d.runtime.Load()); err != nil {
			t.Fatal(err)
		}
		claim := func(root string) strictselection.ClaimResult {
			t.Helper()
			claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: root, Endpoint: "build", Model: "build"}, d)
			if err != nil {
				t.Fatal(err)
			}
			return claimed
		}
		rc := configured.RequestContext{EndpointID: "build", Resource: "openai-responses", Protocol: protocol.OpenAIResponses}
		body := json.RawMessage(`{"model":"build","input":"synthetic responses prompt","include":[]}`)

		claimed := claim("prompt-envelope")
		recorder := httptest.NewRecorder()
		if err := d.DispatchStrict(context.Background(), recorder, rc, sessionHeader("strict-envelope"), body, a, claimed.Handle); err != nil {
			t.Fatalf("strict quota envelope: %v", err)
		}
		if calls != 1 {
			t.Fatalf("strict sends = %d, want the one rejected send", calls)
		}
		if recorder.Code == http.StatusOK || strings.Contains(recorder.Body.String(), "insufficient_quota") {
			t.Fatalf("strict envelope status = %d %s", recorder.Code, recorder.Body.String())
		}
		if len(d.quotaFreeze.entries) != 1 {
			t.Fatalf("entries = %+v, want the one frozen account", d.quotaFreeze.entries)
		}

		// A fresh strict turn is refused before any transport call.
		claimed = claim("prompt-envelope-next")
		recorder = httptest.NewRecorder()
		if err := d.DispatchStrict(context.Background(), recorder, rc, sessionHeader("strict-envelope-next"), body, a, claimed.Handle); err == nil {
			t.Fatal("a later strict turn reached a frozen account")
		}
		if calls != 1 {
			t.Fatalf("later strict turn sent: %d calls", calls)
		}
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("later strict status = %d", recorder.Code)
		}
	})
}
