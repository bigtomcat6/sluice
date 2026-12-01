package app

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/upstream"
)

// TestQuotaFreezeLowQuotaNeedsSecondEligibleFailure pins the repeated-failure
// tier: one ordinary 429 plus a fresh report at 1.5% remaining (inside the
// widened two-point allowance, outside the existing one-point allowance) must
// not freeze the account. A second consecutive eligible 429 inside the read
// spacing confirms the same report-approved horizon without another vendor
// read.
func TestQuotaFreezeLowQuotaNeedsSecondEligibleFailure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("one eligible failure froze the account: %+v", gate)
	}
	if got := f.readCount(); got != 1 {
		t.Fatalf("reads=%d, want 1", got)
	}

	second := at.Add(time.Minute)
	f.manager.observe429(route, key, nil, second)
	gate := f.manager.check(route, key, second)
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("second failure gate=%+v, want reset+grace", gate)
	}
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || entry.reason != "weekly" {
		t.Fatalf("entry=%+v", entry)
	}
	if got := f.readCount(); got != 1 {
		t.Fatalf("second failure spent another read: %d", got)
	}
}

// TestQuotaFreezeLegacyOnePointMarginStillConfirms pins the established
// one-failure rule: a vendor-owned window at exactly 1% remaining (or
// used_percent exactly 99) still confirms one ordinary 429. The widened tier is
// strictly below its bound, but the legacy one-point tier stays inclusive.
func TestQuotaFreezeLegacyOnePointMarginStillConfirms(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1, 99, &reset))
	if exhaustion := quota.ExhaustionOf(report, at); exhaustion != nil {
		t.Fatalf("strict badge unexpectedly exhausted: %+v", exhaustion)
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	gate := f.manager.check(route, key, at)
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("exactly 1%% did not confirm one 429: %+v", gate)
	}
}

// TestQuotaFreezeLowQuotaExactTwoPercentStaysOpen pins the strict boundary: an
// applicable window at exactly 2% remaining is not the widened low-quota tier,
// even after two consecutive eligible failures.
func TestQuotaFreezeLowQuotaExactTwoPercentStaysOpen(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 2, 98, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	if gate := f.manager.check(route, key, at.Add(time.Minute)); gate.Blocked {
		t.Fatalf("exactly 2%% froze the account: %+v", gate)
	}
}

// TestQuotaFreezeLowQuotaStreakExpires proves a failure outside the existing
// read-spacing streak window starts a new chain instead of inheriting an old
// near-empty observation.
func TestQuotaFreezeLowQuotaStreakExpires(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	late := at.Add(quotaFreezeReadSpacing + time.Second)
	f.manager.observe429(route, key, nil, late)
	if gate := f.manager.check(route, key, late); gate.Blocked {
		t.Fatalf("expired streak froze the account: %+v", gate)
	}
}

// TestQuotaFreezeCommandCodeMonthlyEstimatedLow proves the verified monthly
// plan allowance participates in the widened allowance: 1.5% of the plan's
// monthly credits freezes only after the second consecutive eligible failure.
func TestQuotaFreezeCommandCodeMonthlyEstimatedLow(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat-monthly", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(1.05)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("one failure froze the monthly estimate: %+v", gate)
	}
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	gate := f.manager.check(route, key, at.Add(time.Minute))
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("monthly gate=%+v, want plan reset+grace", gate)
	}
	if entry := f.entry(route, key); entry == nil || entry.reason != "monthly" {
		t.Fatalf("entry=%+v", entry)
	}
}

// TestQuotaFreezeCommandCodeMonthlyTinyBalanceNeedsSecondFailure proves the
// reported 0.1%-remaining CommandCode monthly balance is judged by the wider
// repeated-failure tier: one 429 stays ordinary failover and the second
// consecutive one freezes the account to the plan reset.
func TestQuotaFreezeCommandCodeMonthlyTinyBalanceNeedsSecondFailure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat-monthly", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0.07)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("one failure froze the tiny monthly balance: %+v", gate)
	}
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	gate := f.manager.check(route, key, at.Add(time.Minute))
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("tiny monthly balance gate=%+v, want plan reset+grace", gate)
	}
	if entry := f.entry(route, key); entry == nil || entry.reason != "monthly" {
		t.Fatalf("entry=%+v", entry)
	}
}

// TestQuotaFreezeCommandCodeMonthlyPositivePurchasedStaysOpen proves the
// conservative exemption is unchanged: purchased credits still allow the
// account even when the monthly balance is nearly empty.
func TestQuotaFreezeCommandCodeMonthlyPositivePurchasedStaysOpen(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat-monthly", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(1.05)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(5)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	if gate := f.manager.check(route, key, at.Add(time.Minute)); gate.Blocked {
		t.Fatalf("positive purchased credits did not exempt: %+v", gate)
	}
}

// TestQuotaFreezeExplicitQuotaCodeStopsSelection proves a complete 429 carrying
// an exact structured quota-exhaustion code is immediate evidence: the account
// is gated for the ordinary hard-freeze horizon even though the classifier
// keeps it an ordinary rate limit (so fallback and health are untouched).
func TestQuotaFreezeExplicitQuotaCodeStopsSelection(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var (
		mu    sync.Mutex
		hosts []string
	)
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		n := len(hosts)
		mu.Unlock()
		if n == 1 {
			return hotResponse(http.StatusTooManyRequests, `{"error":{"code":"insufficient_quota","message":"synthetic"}}`), nil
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
		HasReader: func(string) bool { return false },
		Context:   context.Background(),
		Async:     func(fn func()) { fn() },
	})
	if w, err := failoverDispatchSession(d, context.Background(), false, "explicit-quota"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("first turn status=%d err=%v", w.Code, err)
	}
	// The ordinary rate-limit cooldown has lapsed; only the account quota gate
	// can keep this provider out of the next turn.
	clock.advance(2 * time.Minute)
	if w, err := failoverDispatchSession(d, context.Background(), false, "explicit-quota-next"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("second turn status=%d err=%v", w.Code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hosts) != 3 {
		t.Fatalf("sends=%v, want the 429, its alternate and one alternate only", hosts)
	}
	if hosts[2] == hosts[0] {
		t.Fatalf("explicit quota account was selected again: %v", hosts)
	}
}

// TestQuotaFreezeLowQuotaSuccessResetsStreak proves a verified business success
// clears the consecutive-failure chain before a later eligible failure.
func TestQuotaFreezeLowQuotaSuccessResetsStreak(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	f.manager.observe429(route, key, nil, at)
	f.manager.success(route, key)
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	if gate := f.manager.check(route, key, at.Add(time.Minute)); gate.Blocked {
		t.Fatalf("a success did not reset the failure streak: %+v", gate)
	}
}

// TestQuotaFreezeHardDenialKeepsStrictReportRule proves the established 402 /
// finite-quota path is unchanged: a nearly-empty report still only admits a
// recovery probe, while an explicit 429 marker uses the same report to extend
// the freeze to its known reset.
func TestQuotaFreezeHardDenialKeepsStrictReportRule(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))

	t.Run("402 keeps the strict rule", func(t *testing.T) {
		f := observed429Fixture(t, at, report)
		route, key := f.route(), "synthetic-account-key"
		f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
		entry := f.entry(route, key)
		if entry == nil || entry.confirmed || entry.lowConfirmed {
			t.Fatalf("402 entry=%+v", entry)
		}
		if gate := f.manager.check(route, key, at); gate.Blocked {
			t.Fatalf("402 with a 1.5%% report stayed blocked: %+v", gate)
		}
	})

	t.Run("explicit 429 marker widens only its report", func(t *testing.T) {
		f := observed429Fixture(t, at, report)
		route, key := f.route(), "synthetic-account-key"
		f.manager.reject(route, key, http.StatusTooManyRequests, upstream.Failure{Class: upstream.FailureRateLimit}, true, true, at, quotaFreezeRejectionEvidence{explicitCode: true})
		gate := f.manager.check(route, key, at)
		if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
			t.Fatalf("explicit marker gate=%+v, want reset+grace", gate)
		}
		entry := f.entry(route, key)
		if entry == nil || !entry.confirmed || entry.reason != "weekly" {
			t.Fatalf("explicit marker entry=%+v", entry)
		}
	})
}

// TestQuotaFreezeLowQuotaDispatchStopsSelection drives the real failover path:
// one 429 with a 1.5%-remaining report stays ordinary failover, the second
// consecutive 429 confirms the account-wide freeze from that report, and the
// next turn no longer selects the account at all.
func TestQuotaFreezeLowQuotaDispatchStopsSelection(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(2 * time.Hour)
	var (
		mu       sync.Mutex
		hosts    []string
		fakeHost string
	)
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		if fakeHost == "" {
			fakeHost = r.URL.Host
		}
		hosts = append(hosts, r.URL.Host)
		isFake := r.URL.Host == fakeHost
		mu.Unlock()
		if isFake {
			return hotResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"synthetic"}}`), nil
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
			report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
	})
	for _, session := range []string{"low-quota-1", "low-quota-2", "low-quota-3"} {
		if w, err := failoverDispatchSession(d, context.Background(), false, session); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s status=%d err=%v", session, w.Code, err)
		}
		clock.advance(time.Minute)
	}
	mu.Lock()
	defer mu.Unlock()
	// Two turns must actually select the depleted account; the third must not.
	if len(hosts) != 5 || hosts[0] != hosts[2] || hosts[4] == hosts[0] {
		t.Fatalf("hosts=%v", hosts)
	}
}
