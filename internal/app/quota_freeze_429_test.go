package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/quota"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

func observed429Fixture(t *testing.T, at time.Time, report quota.Report) *quotaFreezeFixture {
	t.Helper()
	f := newQuotaFreezeFixture(t, at, report)
	f.manager.hasReader = func(string) bool { return true }
	f.manager.evaluateMargin = quotaFreezeMarginExhaustionOf
	return f
}

func (f *quotaFreezeFixture) setReadStart(start *quota.ReadFence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readStart = start
}

// setReadStarts consumes one scripted vendor-read start per produced report.
// Nil entries keep the naturally allocated start for that read.
func (f *quotaFreezeFixture) setReadStarts(starts ...*quota.ReadFence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readStarts = append([]*quota.ReadFence(nil), starts...)
}

func (f *quotaFreezeFixture) entry(route configured.Route, key string) *quotaFreezeEntry {
	f.manager.mu.Lock()
	defer f.manager.mu.Unlock()
	account, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return nil
	}
	_ = account
	return f.manager.entries[mapKey]
}

func observedResetWindow(id string, limit, remaining, usedPercent float64, reset *time.Time) quota.Window {
	return quota.Window{
		ID: id, Unit: "percent",
		Limit: quotaFreezeFloat(limit), Remaining: quotaFreezeFloat(remaining),
		UsedPercent: quotaFreezeFloat(usedPercent), Limited: quotaFreezeBool(false),
		ResetsAt: quotaFreezeTimePtr(reset.UTC()),
	}
}

// TestQuotaFreezeObserved429ConfirmsWithMargin proves a real 429 plus a report
// inside the one-point allowance creates the same account-wide confirmed freeze
// as the 402 path, while the strict badge still shows no exhaustion.
func TestQuotaFreezeObserved429ConfirmsWithMargin(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 0.5, 99.5, &reset))
	if exhaustion := quota.ExhaustionOf(report, at); exhaustion != nil {
		t.Fatalf("strict badge unexpectedly exhausted: %+v", exhaustion)
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	if got := f.readCount(); got != 1 {
		t.Fatalf("reads=%d, want 1", got)
	}
	gate := f.manager.check(route, key, at)
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("gate=%+v, want reset+grace", gate)
	}
	otherModel := route
	otherModel.ModelID = "another-model"
	if gate := f.manager.check(otherModel, key, at); !gate.Blocked {
		t.Fatal("same account's other model was not gated")
	}
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || entry.origin != quotaFreezeOriginObserved429 || entry.reason != "weekly" {
		t.Fatalf("entry=%+v", entry)
	}
	if entry.resetAt == nil || !entry.resetAt.Equal(reset) {
		t.Fatalf("entry reset=%v, want %v", entry.resetAt, reset)
	}
}

// TestQuotaFreezeObserved429PendingReadIsInvisible proves a 429's sole read
// never blocks a send or claims the probe slot, and a coalesced burst does not
// invalidate it.
func TestQuotaFreezeObserved429PendingReadIsInvisible(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	deferred := f.deferReads()
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "initial 429 read")
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("pending 429 read gated a send: %+v", gate)
	}
	if probe, blocked, _ := f.manager.claim(route, key, at); blocked || probe != nil {
		t.Fatalf("pending suspicion claimed a probe: blocked=%v probe=%+v", blocked, probe)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.manager.observe429(route, key, nil, at)
		}()
	}
	wg.Wait()
	if got := f.readCount(); got != 1 {
		t.Fatalf("coalesced burst reads=%d, want 1", got)
	}
	deferred.finish(t, "initial 429 read")
	if gate := f.manager.check(route, key, at); !gate.Blocked {
		t.Fatal("confirmed report did not gate the account")
	}
}

// TestQuotaFreezeObserved429ConcurrentBurstAndReadSpacing proves one vendor
// read per coalesced burst and at most one read per five minutes per account.
func TestQuotaFreezeObserved429ConcurrentBurstAndReadSpacing(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := observed429Fixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.manager.observe429(route, key, nil, at)
		}()
	}
	wg.Wait()
	if got := f.readCount(); got != 1 {
		t.Fatalf("burst reads=%d, want 1", got)
	}
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatal("unconfirmed suspicion blocked a send")
	}
	f.clock.advance(4 * time.Minute)
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 1 {
		t.Fatalf("read inside five-minute spacing=%d, want 1", got)
	}
	f.clock.advance(time.Minute)
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("read after spacing=%d, want 2", got)
	}
}

// TestQuotaFreezeObserved429NonConfirmingOutcomes proves every other initial
// outcome neither freezes nor retries itself.
func TestQuotaFreezeObserved429NonConfirmingOutcomes(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	cases := []struct {
		name   string
		report quota.Report
	}{
		{name: "not exhausted", report: quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(at.Add(time.Hour))))},
		{name: "unknown reset", report: quotaReport("ready", quota.Window{ID: "weekly", Unit: "percent", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0), Limited: quotaFreezeBool(true)})},
		{name: "unsupported", report: quotaReport("unsupported")},
		{name: "auth required", report: quotaReport("auth_required")},
		{name: "failed", report: quotaReport("unavailable")},
		{name: "identity mismatch", report: quota.Report{Status: "unavailable", ErrorCode: "identity_mismatch"}},
		{name: "queued", report: quota.Report{Status: "unavailable", ErrorCode: "queued"}},
		{name: "stale", report: quotaReport("stale")},
		{name: "partial non exhaustion", report: quotaReport("partial", observedResetWindow("weekly", 100, 10, 90, quotaFreezeTimePtr(at.Add(time.Hour))))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := observed429Fixture(t, at, tc.report)
			route, key := f.route(), "synthetic-account-key"
			f.manager.observe429(route, key, nil, at)
			if got := f.readCount(); got != 1 {
				t.Fatalf("reads=%d, want 1", got)
			}
			if gate := f.manager.check(route, key, at); gate.Blocked {
				t.Fatalf("non-confirming outcome froze the account: %+v", gate)
			}
			if probe, blocked, _ := f.manager.claim(route, key, at); blocked || probe != nil {
				t.Fatalf("non-confirming outcome claimed a probe: blocked=%v", blocked)
			}
			entry := f.entry(route, key)
			if entry == nil || entry.confirmed {
				t.Fatalf("entry=%+v", entry)
			}
			f.clock.advance(quotaFreezeReadSpacing)
			f.manager.pollDue(f.clock.now())
			if got := f.readCount(); got != 1 {
				t.Fatalf("initial outcome was retried: reads=%d", got)
			}
			if f.entry(route, key) != nil {
				t.Fatal("finished suspicion tombstone was not collected")
			}
		})
	}
}

// TestQuotaFreezeObserved429RejectsStaleFence proves a report whose vendor read
// started at or before the triggering 429 cannot confirm it; the manager then
// spends exactly one fresh successor rather than waiting out the spacing, and
// that successor's post-denial report confirms the freeze.
func TestQuotaFreezeObserved429RejectsStaleFence(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	stale := quota.NextReadFence()
	f.setReadStarts(&stale, nil)
	deferred := f.deferReads()
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "shared read")
	deferred.finish(t, "shared read")
	deferred.wait(t, "fresh successor")
	deferred.finish(t, "fresh successor")
	if got := f.readCount(); got != 2 {
		t.Fatalf("reads=%d, want the shared read plus one fresh successor", got)
	}
	if gate := f.manager.check(route, key, at); !gate.Blocked {
		t.Fatal("fresh post-denial report did not freeze the account")
	}
}

// TestQuotaFreezeObserved429LosesToNewerHardRejection proves a hard 402 that
// lands while the soft confirmation read is on the wire keeps the legacy ladder
// and the stale report cannot apply its reset horizon.
func TestQuotaFreezeObserved429LosesToNewerHardRejection(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	deferred := f.deferReads()
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "soft read")
	until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	if !frozen || !until.Equal(at.Add(quotaFreezeLadder[0])) {
		t.Fatalf("hard horizon=%v frozen=%v, want the first ladder rung", until, frozen)
	}
	deferred.finish(t, "soft read")
	entry := f.entry(route, key)
	if entry == nil || entry.origin != quotaFreezeOriginHard {
		t.Fatalf("hard rejection did not take ownership: %+v", entry)
	}
	if !entry.until.Equal(at.Add(quotaFreezeLadder[0])) {
		t.Fatalf("stale 429 report changed the hard horizon to %v", entry.until)
	}
}

func TestQuotaFreezeHardTakeoverPreserves429VendorReadSpacing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
	}{
		{name: "post-fence vendor read"},
		{name: "pre-fence cache", cached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Unix(1_800_000_000, 0).UTC()
			reset := at.Add(2 * time.Hour)
			f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
			route, key := f.route(), "synthetic-account-key"
			if tc.cached {
				stale := quota.NextReadFence()
				f.setReadStart(&stale)
			}
			deferred := f.deferReads()
			f.manager.observe429(route, key, nil, at)
			deferred.wait(t, "soft read")
			f.setReadStart(nil) // The hard read starts after its own fence.
			until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
			deferred.wait(t, "hard read")
			f.clock.advance(time.Minute)
			deferred.finish(t, "soft read")
			if entry := f.entry(route, key); !frozen || entry == nil || entry.origin != quotaFreezeOriginHard || !entry.until.Equal(until) || !entry.readInFlight {
				t.Errorf("old 429 report changed active hard freeze: %+v", entry)
			}
			f.setReport(quotaReport("ready")) // Healthy hard read permits immediate recovery.
			deferred.finish(t, "hard read")
			probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
			if blocked || probe == nil {
				t.Fatal("hard recovery probe was not admitted")
			}
			f.manager.succeed(probe)
			f.deferred = nil // Both workers have settled; subsequent reads run synchronously.
			f.manager.async = func(fn func()) { fn() }

			f.clock.advance(4 * time.Minute)
			f.manager.observe429(route, key, nil, f.clock.now())
			if tc.cached {
				if got := f.readCount(); got != 3 {
					t.Fatalf("pre-fence cache delayed a new 429 read: reads=%d, want 3", got)
				}
				return
			}
			if got := f.readCount(); got != 2 {
				t.Fatalf("429 started another read less than five minutes after the old soft read completed: reads=%d, want 2", got)
			}
			f.clock.advance(time.Minute)
			f.manager.observe429(route, key, nil, f.clock.now())
			if got := f.readCount(); got != 3 {
				t.Fatalf("429 could not read after spacing expired: reads=%d, want 3", got)
			}
		})
	}
}

// TestQuotaFreezeObserved429HorizonProbeAnd429Reread proves one horizon probe
// is admitted without another read, its 429 keeps the freeze, the attempted
// reread respects the five-minute spacing, and an inconclusive reread resumes
// the ordinary cadence instead of the legacy ladder.
func TestQuotaFreezeObserved429HorizonProbeAnd429Reread(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	if gate := f.manager.check(route, key, horizon); gate.Blocked {
		t.Fatalf("horizon did not admit a probe without a read: %+v", gate)
	}
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("first horizon probe was not admitted")
	}
	if _, blocked, _ := f.manager.claim(route, key, horizon); !blocked {
		t.Fatal("second concurrent horizon probe was admitted")
	}
	f.manager.observe429(route, key, probe, horizon)
	f.manager.inconclusive(probe, horizon)
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || entry.step != 0 {
		t.Fatalf("probe 429 cleared or laddered the freeze: %+v", entry)
	}
	if !entry.until.Equal(horizon) {
		t.Fatalf("probe 429 extended the report horizon to %v", entry.until)
	}
	if gate := f.manager.check(route, key, horizon.Add(time.Minute)); !gate.Blocked {
		t.Fatal("failed probe allowed an immediate re-probe")
	}
	// The reread is attempted only after the five-minute read spacing.
	f.setReport(quotaReport("unsupported"))
	f.clock.advance(quotaFreezeReadSpacing)
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("reread count=%d, want 2", got)
	}
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatal("inconclusive reread allowed an immediate re-probe")
	}
	// Ordinary fifteen-minute cadence from the horizon probe admits the next
	// single probe.
	nextProbe := horizon.Add(quotaFreezePoll)
	if gate := f.manager.check(route, key, nextProbe); gate.Blocked {
		t.Fatalf("ordinary cadence did not admit the next probe: %+v", gate)
	}
	if probe, blocked, _ := f.manager.claim(route, key, nextProbe); blocked || probe == nil {
		t.Fatal("ordinary cadence probe was not admitted")
	}
	if entry := f.entry(route, key); entry == nil || entry.step != 0 {
		t.Fatalf("legacy ladder advanced: %+v", entry)
	}
}

// TestQuotaFreezeObserved429EarlyProbeAndSuccess proves a fresh non-exhausted
// report admits exactly one early probe and only its success clears the freeze.
func TestQuotaFreezeObserved429EarlyProbeAndSuccess(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(24 * time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	f.clock.advance(quotaFreezePoll)
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("poll reads=%d, want 2", got)
	}
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatal("authoritative non-exhaustion did not admit a probe")
	}
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if blocked || probe == nil {
		t.Fatal("early probe was not admitted")
	}
	if _, blocked, _ := f.manager.claim(route, key, f.clock.now()); !blocked {
		t.Fatal("second concurrent probe was admitted")
	}
	f.manager.succeed(probe)
	if f.entry(route, key) != nil {
		t.Fatal("successful probe did not clear the account")
	}
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatal("cleared account remained gated")
	}
}

// TestQuotaFreezeObserved429FixedClampAndEffectiveHorizon proves an identical
// far-future reset keeps #193's fixed 35-day cutoff across polls, the horizon
// check uses reset+grace rather than the bare reset, and an inconclusive poll
// never extends the confirmed horizon.
func TestQuotaFreezeObserved429FixedClampAndEffectiveHorizon(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	far := at.Add(90 * 24 * time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("yearly", 100, 0, 100, &far)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	cutoff := at.Add(quotaFreezeMax)
	if entry := f.entry(route, key); entry == nil || !entry.until.Equal(cutoff) || !entry.cutoff.Equal(cutoff) {
		t.Fatalf("initial far horizon=%+v, want cutoff %v", entry, cutoff)
	}
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	if entry := f.entry(route, key); entry == nil || !entry.until.Equal(cutoff) || !entry.cutoff.Equal(cutoff) {
		t.Fatalf("identical far reset slid the cutoff: %+v", entry)
	}
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatal("far horizon admitted a send before its cutoff")
	}

	// A reset that has already elapsed but whose grace is still in the future
	// keeps the account frozen until reset+grace.
	at2 := at.Add(24 * time.Hour)
	reset2 := at2.Add(10 * time.Second)
	f2 := observed429Fixture(t, at2, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset2)))
	f2.manager.observe429(f2.route(), "synthetic-account-key", nil, at2)
	if gate := f2.manager.check(f2.route(), "synthetic-account-key", reset2.Add(time.Second)); !gate.Blocked {
		t.Fatal("bare reset, not reset+grace, decided the horizon")
	}
	horizon := reset2.Add(quotaFreezeGrace)
	if gate := f2.manager.check(f2.route(), "synthetic-account-key", horizon); gate.Blocked {
		t.Fatalf("effective horizon did not admit a probe: %+v", gate)
	}

	// An inconclusive scheduled read retains the confirmed horizon.
	f.clock.advance(2 * quotaFreezePoll)
	before := f.entry(route, key).until
	f.setReport(quotaReport("unavailable"))
	f.manager.pollDue(f.clock.now())
	if entry := f.entry(route, key); entry == nil || !entry.confirmed || !entry.until.Equal(before) {
		t.Fatalf("inconclusive poll extended the horizon: before=%v entry=%+v", before, entry)
	}
}

// TestQuotaFreezeObserved429ExemptionsDoNotFreeze proves the vendor exemptions
// shared with the strict badge also apply to the 429 confirmation rule.
func TestQuotaFreezeObserved429ExemptionsDoNotFreeze(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	cases := []struct {
		name   string
		report quota.Report
	}{
		{
			name: "AMD local cap",
			report: quota.Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []quota.Window{{
				ID: "daily", Unit: "pts", Limit: quotaFreezeFloat(5), Remaining: quotaFreezeFloat(0),
				UsedPercent: quotaFreezeFloat(100), LimitSource: "local", ResetsAt: quotaFreezeTimePtr(reset),
			}}, Balances: []quota.Balance{}},
		},
		{
			name: "OpenDesign wallet",
			report: quota.Report{Status: "ready", Vendor: "opendesign", Windows: []quota.Window{{
				ID: "rolling", Unit: "credits", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0.5),
				UsedPercent: quotaFreezeFloat(99.5), ResetsAt: quotaFreezeTimePtr(reset),
			}}, Balances: []quota.Balance{{ID: "wallet", Unit: "USD", Remaining: quotaFreezeFloat(0.01)}}},
		},
		{
			name: "Zro plan",
			report: quota.Report{Status: "ready", Vendor: "zro", Windows: []quota.Window{
				{ID: "free", Unit: "percent", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0), Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(reset)},
				{ID: "plan", Unit: "units", Limit: quotaFreezeFloat(20), Remaining: quotaFreezeFloat(0.5)},
			}, Balances: []quota.Balance{}},
		},
		{
			name: "Zro pack",
			report: quota.Report{Status: "ready", Vendor: "zro", Windows: []quota.Window{{
				ID: "free", Unit: "percent", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0), Limited: quotaFreezeBool(true), ResetsAt: quotaFreezeTimePtr(reset),
			}}, Balances: []quota.Balance{{ID: "purchased", Unit: "units", Remaining: quotaFreezeFloat(5)}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := observed429Fixture(t, at, tc.report)
			route, key := f.route(), "synthetic-account-key"
			f.manager.observe429(route, key, nil, at)
			if gate := f.manager.check(route, key, at); gate.Blocked {
				t.Fatalf("%s froze the account: %+v", tc.name, gate)
			}
		})
	}
}

// TestQuotaFreezeObserved429CommandCodeMonthly proves the shared monthly
// balance rule confirms a 429 with the monthly window and plan reset.
func TestQuotaFreezeObserved429CommandCodeMonthly(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(3 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || entry.reason != "monthly" ||
		entry.resetAt == nil || !entry.resetAt.Equal(reset) ||
		!entry.until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("CommandCode monthly entry=%+v", entry)
	}
}

// TestQuotaFreezeObserved429ReadOptIn proves only the 429 confirmation read
// carries the exhaustion-confirmation marker and read fence; every freeze read
// is bound to the rejected account's credential digest. The legacy hard freeze
// read keeps its established await-only context.
func TestQuotaFreezeObserved429ReadOptIn(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	var (
		mu               sync.Mutex
		awaits, confirms bool
		expected         string
		hasFence         bool
		fenceValue       quota.ReadFence
	)
	original := f.manager.query
	f.manager.query = func(ctx context.Context, spec configured.ProviderSpec, revision string, refresh bool) quota.Report {
		mu.Lock()
		awaits = quota.AwaitsResult(ctx)
		confirms = quota.ConfirmsExhaustion(ctx)
		expected = quota.ExpectedCredentialDigest(ctx)
		fenceValue, hasFence = quota.ExhaustionConfirmationFence(ctx)
		mu.Unlock()
		return original(ctx, spec, revision, refresh)
	}
	triggerFence := quota.CaptureReadFence()
	f.manager.observe429(f.route(), "synthetic-account-key", nil, at)
	mu.Lock()
	softAwaits, softConfirms := awaits, confirms
	softExpected, softFenceSet, softFence := expected, hasFence, fenceValue
	mu.Unlock()
	wantDigest := credentials.CredentialDigest("synthetic-account-key")
	if !softAwaits || !softConfirms || softExpected != wantDigest {
		t.Fatalf("429 read awaits=%v confirms=%v digest=%q, want %q", softAwaits, softConfirms, softExpected, wantDigest)
	}
	if !softFenceSet || softFence != triggerFence {
		t.Fatalf("429 read fence=%d set=%v, want the triggering fence %d", softFence, softFenceSet, triggerFence)
	}

	hard := observed429Fixture(t, at, quotaReport("unavailable"))
	hardAwaits, hardConfirms := false, true
	var hardExpected string
	var hardFenceSet bool
	hardOriginal := hard.manager.query
	hard.manager.query = func(ctx context.Context, spec configured.ProviderSpec, revision string, refresh bool) quota.Report {
		mu.Lock()
		hardAwaits = quota.AwaitsResult(ctx)
		hardConfirms = quota.ConfirmsExhaustion(ctx)
		hardExpected = quota.ExpectedCredentialDigest(ctx)
		_, hardFenceSet = quota.ExhaustionConfirmationFence(ctx)
		mu.Unlock()
		return hardOriginal(ctx, spec, revision, refresh)
	}
	hard.manager.reject(hard.route(), "synthetic-account-key", http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	mu.Lock()
	defer mu.Unlock()
	if !hardAwaits || hardConfirms {
		t.Fatalf("hard read awaits=%v confirms=%v, want await only", hardAwaits, hardConfirms)
	}
	if hardExpected != wantDigest || hardFenceSet {
		t.Fatalf("hard read digest=%q fenceSet=%v, want digest %q and no confirmation fence", hardExpected, hardFenceSet, wantDigest)
	}
}

// TestQuotaFreezeObserved429NeedsReader proves an account whose vendor has no
// reader is not even read after an ordinary 429.
func TestQuotaFreezeObserved429NeedsReader(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := newQuotaFreezeFixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, quotaFreezeTimePtr(at.Add(time.Hour)))))
	f.manager.evaluateMargin = quotaFreezeMarginExhaustionOf
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	if got := f.readCount(); got != 0 {
		t.Fatalf("unreadable vendor reads=%d, want 0", got)
	}
	if f.entry(route, key) != nil {
		t.Fatal("unreadable vendor created a suspicion")
	}
}

// TestQuotaFreezeObserved429MarginBoundaries covers the credits/percent forms
// the one-point allowance must accept without changing the strict badge.
func TestQuotaFreezeObserved429MarginBoundaries(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	cases := []struct {
		name   string
		report quota.Report
		freeze bool
	}{
		{
			name: "credits half percent",
			report: quotaReport("ready", quota.Window{
				ID: "weekly", Unit: "credits", Limit: quotaFreezeFloat(1000), Remaining: quotaFreezeFloat(5),
				UsedPercent: quotaFreezeFloat(99.5), Limited: quotaFreezeBool(false), ResetsAt: quotaFreezeTimePtr(reset),
			}),
			freeze: true,
		},
		{
			name:   "percent remaining one not limited",
			report: quotaReport("ready", observedResetWindow("weekly", 100, 1, 99, &reset)),
			freeze: true,
		},
		{
			name:   "percent remaining two",
			report: quotaReport("ready", observedResetWindow("weekly", 100, 2, 98, &reset)),
		},
		{
			name:   "partial report",
			report: quotaReport("partial", observedResetWindow("weekly", 100, 0.5, 99.5, &reset)),
			freeze: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if exhaustion := quota.ExhaustionOf(tc.report, at); exhaustion != nil {
				t.Fatalf("strict badge unexpectedly exhausted: %+v", exhaustion)
			}
			f := observed429Fixture(t, at, tc.report)
			route, key := f.route(), "synthetic-account-key"
			f.manager.observe429(route, key, nil, at)
			blocked := f.manager.check(route, key, at).Blocked
			if blocked != tc.freeze {
				t.Fatalf("blocked=%v, want %v", blocked, tc.freeze)
			}
		})
	}
}

// TestQuotaFreeze429ReaderDetection pins the canonical OpenDesign base that the
// coordinator composes with the built-in reader detection.
func TestQuotaFreeze429ReaderDetection(t *testing.T) {
	if !quotaFreezeReaderForBase("https://amr-link.open-design.ai/v1") {
		t.Fatal("canonical OpenDesign base was not detected")
	}
	if !quotaFreezeReaderForBase("https://amr-link.open-design.ai/v1/") {
		t.Fatal("canonical OpenDesign base with a trailing slash was not detected")
	}
	if !quotaFreezeReaderForBase("https://api.mistral.ai/v1") {
		t.Fatal("Mistral reader was not detected")
	}
	if quotaFreezeReaderForBase("https://unknown.example.invalid/v1") {
		t.Fatal("unknown base was treated as a reader")
	}
}

// TestQuotaFreezeObserved429FutureResetUpdatesDeadline proves an exhausted poll
// with a different future reset extends the confirmed horizon with the same
// grace and cap rules as the hard path.
func TestQuotaFreezeObserved429FutureResetUpdatesDeadline(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	first := at.Add(time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &first)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	if got := f.entry(route, key).until; !got.Equal(first.Add(quotaFreezeGrace)) {
		t.Fatalf("initial horizon=%v", got)
	}
	later := first.Add(2 * time.Hour)
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &later)))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	entry := f.entry(route, key)
	if entry == nil || !entry.until.Equal(later.Add(quotaFreezeGrace)) {
		t.Fatalf("updated horizon=%+v, want %v", entry, later.Add(quotaFreezeGrace))
	}
}

// TestQuotaFreezeObserved429Foreign429PreservesOwnedProbe proves a foreign 429
// during a probe neither releases the token nor blocks the probe's own success,
// and no read is started for it.
func TestQuotaFreezeObserved429Foreign429PreservesOwnedProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("probe was not admitted")
	}
	f.manager.observe429(route, key, nil, horizon)
	entry := f.entry(route, key)
	if entry == nil || !entry.probeInFlight || entry.probeToken != probe.token {
		t.Fatal("foreign 429 stole the owned probe token")
	}
	if got := f.readCount(); got != 1 {
		t.Fatalf("foreign 429 started a read: %d", got)
	}
	f.manager.succeed(probe)
	if f.entry(route, key) != nil {
		t.Fatal("owned probe success did not clear the account")
	}
}

// TestQuotaFreezeObserved429StaleReadCannotBeatSuccessfulProbe proves a read
// already on the wire cannot recreate a freeze after the owned probe cleared
// the account.
func TestQuotaFreezeObserved429StaleReadCannotBeatSuccessfulProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(20 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	deferred := f.deferReads()
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	deferred.wait(t, "stale confirmation read")
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("probe was not admitted")
	}
	f.manager.succeed(probe)
	if f.entry(route, key) != nil {
		t.Fatal("successful probe did not clear the account")
	}
	deferred.finish(t, "stale confirmation read")
	if f.entry(route, key) != nil {
		t.Fatal("stale confirmation recreated the cleared freeze")
	}
}

// TestQuotaFreezeObserved429DispatchNonBlocking drives the real failover
// dispatcher: the 429 turn failovers normally, the confirmed account is skipped
// on the next turn, and the account-wide reason is reported once.
func TestQuotaFreezeObserved429DispatchNonBlocking(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(2 * time.Hour)
	var mu sync.Mutex
	hosts := []string{}
	sends := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		sends++
		n := sends
		mu.Unlock()
		if n == 1 {
			return hotResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"slow down"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	var frozenProvider, frozenWindow string
	var frozenUntil time.Time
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
			report := quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset))
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
		OnFreeze: func(provider, window string, until time.Time) {
			frozenProvider, frozenWindow, frozenUntil = provider, window, until
		},
	})
	w, err := failoverDispatchSession(d, context.Background(), false, "rate-limited")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("429 turn = %d %v", w.Code, err)
	}
	mu.Lock()
	firstHosts := append([]string(nil), hosts...)
	mu.Unlock()
	if len(firstHosts) != 2 || firstHosts[0] == firstHosts[1] {
		t.Fatalf("429 turn hosts=%v, want the triggering send plus one alternate", firstHosts)
	}
	if frozenProvider == "" || frozenWindow != "weekly" || !frozenUntil.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("freeze notice provider=%q window=%q until=%v", frozenProvider, frozenWindow, frozenUntil)
	}
	mu.Lock()
	before := len(hosts)
	mu.Unlock()
	w, err = failoverDispatchSession(d, context.Background(), false, "after-freeze")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("next turn = %d %v", w.Code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hosts) != before+1 {
		t.Fatalf("next turn sends=%d, want one alternate", len(hosts)-before)
	}
	for _, host := range hosts[before:] {
		if host == firstHosts[0] {
			t.Fatal("confirmed 429 account was retried")
		}
	}
}

// TestQuotaFreezeObserved429StrictCall drives the real strict target: its 429
// only starts the confirmation read; the next strict turn is blocked without a
// send.
func TestQuotaFreezeObserved429StrictCall(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(2 * time.Hour)
	var calls int
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		now: clock.now,
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			return "KEY-" + ref.Env, nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return hotResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"slow"}}`), nil
			}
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
			report := quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset))
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
	})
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
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-429"), strictTestBody(), authority, claimed.Handle); err == nil {
		t.Fatal("strict 429 turn unexpectedly succeeded")
	}
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("strict 429 response=%d, want the original 429", recorder.Code)
	}
	if calls != 1 {
		t.Fatalf("strict sends=%d, want 1", calls)
	}
	second := strictClaim(t, authority, pair, "prompt-2", d)
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-429-next"), strictTestBody(), authority, second.Handle); err == nil {
		t.Fatal("confirmed strict account was dispatched")
	}
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("frozen strict status=%d, want 503", recorder.Code)
	}
	if calls != 1 {
		t.Fatalf("frozen strict account reached the wire: %d", calls)
	}
}

// TestQuotaFreezeHardDenialTakesOverPendingSoftRead proves a 402 arriving while
// the 429 confirmation read is physically on the wire arms the ordinary hard
// freeze, launches a fresh hard confirmation read immediately, invalidates the
// old soft result, and never waits the legacy fifteen minutes for that first
// hard read.
func TestQuotaFreezeHardDenialTakesOverPendingSoftRead(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := observed429Fixture(t, at, quotaReport("unavailable"))
	route, key := f.route(), "synthetic-account-key"
	invalidated := ""
	f.manager.invalidate = func(provider string) { invalidated = provider }
	deferred := f.deferReads()
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "soft confirmation read")
	until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	if !frozen || !until.Equal(at.Add(quotaFreezeLadder[0])) {
		t.Fatalf("hard horizon=%v frozen=%v", until, frozen)
	}
	deferred.wait(t, "hard confirmation read")
	if got := f.readCount(); got != 2 {
		t.Fatalf("reads=%d, want the soft read plus an immediate hard read", got)
	}
	if invalidated != route.ProviderID {
		t.Fatalf("invalidated provider=%q, want %q", invalidated, route.ProviderID)
	}
	deferred.finish(t, "soft confirmation read")
	deferred.finish(t, "hard confirmation read")
	entry := f.entry(route, key)
	if entry == nil || entry.origin != quotaFreezeOriginHard {
		t.Fatalf("hard denial did not take authority: %+v", entry)
	}
	if !entry.until.Equal(at.Add(quotaFreezeLadder[0])) {
		t.Fatalf("stale soft result changed the hard rung to %v", entry.until)
	}
}

// TestQuotaFreezeConfirmedSoftTakesLegacyLadder proves a hard denial on an
// already confirmed 429 freeze converts authority and later follows the legacy
// no-reset ladder instead of the 429 recovery semantics.
func TestQuotaFreezeConfirmedSoftTakesLegacyLadder(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	until, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	if !frozen || !until.Equal(horizon) {
		t.Fatalf("hard denial changed the confirmed horizon: %v", until)
	}
	entry := f.entry(route, key)
	if entry == nil || entry.origin != quotaFreezeOriginHard || entry.margin != 0 || !entry.confirmed {
		t.Fatalf("confirmed soft entry did not switch to hard authority: %+v", entry)
	}
	f.clock.advance(horizon.Sub(f.clock.now()))
	f.setReport(quotaReport("ready", quota.Window{ID: "weekly", Unit: "percent", Limit: quotaFreezeFloat(100), Remaining: quotaFreezeFloat(0), Limited: quotaFreezeBool(true)}))
	f.manager.pollDue(horizon)
	entry = f.entry(route, key)
	if entry == nil || entry.step != 1 || !entry.until.Equal(horizon.Add(quotaFreezeLadder[0])) {
		t.Fatalf("hard ladder not entered: %+v", entry)
	}
}

// TestQuotaFreezeOwnedProbeHardDenialPreservesToken proves a hard denial from
// the owned probe takes authority, arms the legacy rung, and leaves the probe
// slot for its matching settle.
func TestQuotaFreezeOwnedProbeHardDenialPreservesToken(t *testing.T) {
	t.Run("402", func(t *testing.T) {
		quotaFreezeOwnedProbeHardDenial(t, gateway.RelayResult{UpstreamStatus: http.StatusPaymentRequired})
	})
	t.Run("classified quota", func(t *testing.T) {
		quotaFreezeOwnedProbeHardDenial(t, gateway.RelayResult{UpstreamStatus: http.StatusTooManyRequests, Failure: upstream.Failure{Class: upstream.FailureQuota}})
	})
}

func quotaFreezeOwnedProbeHardDenial(t *testing.T, result gateway.RelayResult) {
	t.Helper()
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("probe was not admitted")
	}
	d := &Dispatcher{quotaFreeze: f.manager, now: f.clock.now}
	if frozen := d.quotaFreezeRejected(route, key, result, probe, true, true); !frozen {
		t.Fatal("hard probe denial was not accepted")
	}
	entry := f.entry(route, key)
	if entry == nil || entry.origin != quotaFreezeOriginHard || entry.margin != 0 || !entry.probeInFlight || entry.probeToken != probe.token {
		t.Fatalf("hard denial lost probe authority: %+v", entry)
	}
	if !entry.pendingQuota || entry.pendingProbe429 {
		t.Fatalf("hard denial did not use the legacy pending transition: %+v", entry)
	}
	if !entry.until.Equal(horizon.Add(quotaFreezeLadder[0])) {
		t.Fatalf("hard rung=%v", entry.until)
	}
	d.quotaFreezeSettled(probe, false)
	entry = f.entry(route, key)
	if entry == nil || entry.probeInFlight || entry.pendingQuota || !entry.until.Equal(horizon.Add(quotaFreezeLadder[0])) {
		t.Fatalf("probe settle did not preserve legacy hard state: %+v", entry)
	}
}

// TestQuotaFreezeHealthyEarlyReadKeepsHorizonAndPolling proves a non-exhausted
// report admits one probe without clearing confirmation or replacing the reset,
// and an inconclusive probe still leaves the account on its polling schedule.
func TestQuotaFreezeHealthyEarlyReadKeepsHorizonAndPolling(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(24 * time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	f.clock.advance(quotaFreezePoll)
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("poll reads=%d, want 2", got)
	}
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || entry.probeReady != true || !entry.until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("healthy report changed confirmed horizon: %+v", entry)
	}
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if blocked || probe == nil {
		t.Fatal("early probe was not admitted")
	}
	f.manager.inconclusive(probe, f.clock.now())
	entry = f.entry(route, key)
	if entry == nil || !entry.confirmed || !entry.until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("inconclusive probe cleared the confirmed horizon: %+v", entry)
	}
	before := f.readCount()
	f.clock.advance(entry.nextRead.Sub(f.clock.now()))
	f.setReport(quotaReport("unavailable"))
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != before+1 {
		t.Fatalf("post-probe polling stopped: reads=%d, want %d", got, before+1)
	}
}

// TestQuotaFreezeHorizonProbeNotHeldByQueuedPoll proves a poll that started
// just before the reset cannot hold the horizon probe behind the quota queue,
// and its late result is fenced.
func TestQuotaFreezeHorizonProbeNotHeldByQueuedPoll(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(16 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(quotaFreezePoll)
	deferred := f.deferReads()
	f.manager.pollDue(f.clock.now())
	deferred.wait(t, "pre-reset poll")
	f.clock.advance(horizon.Sub(f.clock.now()))
	if gate := f.manager.check(route, key, horizon); gate.Blocked {
		t.Fatalf("queued poll held the horizon probe: %+v", gate)
	}
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("horizon probe was not admitted beside the queued poll")
	}
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	deferred.finish(t, "pre-reset poll")
	entry := f.entry(route, key)
	if entry == nil || !entry.confirmed || !entry.until.Equal(horizon) || entry.probeReady {
		t.Fatalf("late poll result escaped the fence: %+v", entry)
	}
}

// TestQuotaFreezeProbe429CadenceBothOrigins proves a healthy reread after an
// owned probe 429 cannot admit another probe before the ordinary fifteen-minute
// cadence, for both a 429-origin and a hard-origin freeze.
func TestQuotaFreezeProbe429CadenceBothOrigins(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("soft horizon probe was not admitted")
	}
	f.manager.observe429(route, key, probe, horizon)
	f.manager.inconclusive(probe, horizon)
	entry := f.entry(route, key)
	if entry == nil || entry.probeCadence.IsZero() || !entry.probeCadence.Equal(horizon.Add(quotaFreezePoll)) {
		t.Fatalf("soft probe cadence=%+v", entry)
	}
	f.clock.advance(quotaFreezeReadSpacing)
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	f.manager.pollDue(f.clock.now())
	entry = f.entry(route, key)
	if entry == nil || !entry.probeReady || !entry.confirmed {
		t.Fatalf("healthy reread did not preserve readiness during the soft cadence: %+v", entry)
	}
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatalf("soft cadence admitted an early probe: %+v", gate)
	}
	next := horizon.Add(quotaFreezePoll)
	if gate := f.manager.check(route, key, next); gate.Blocked {
		t.Fatalf("soft cadence did not admit the next probe: %+v", gate)
	}

	hard := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	hardRoute, hardKey := hard.route(), "synthetic-account-key"
	if _, frozen := hard.manager.reject(hardRoute, hardKey, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("hard freeze was not armed")
	}
	hardHorizon := reset.Add(quotaFreezeGrace)
	hard.clock.advance(hardHorizon.Sub(hard.clock.now()))
	hard.setReport(quotaReport("unsupported"))
	hard.manager.pollDue(hardHorizon)
	hardProbe, blocked, _ := hard.manager.claim(hardRoute, hardKey, hardHorizon)
	if blocked || hardProbe == nil {
		t.Fatal("hard horizon probe was not admitted")
	}
	hardReads := hard.readCount()
	hard.manager.observe429(hardRoute, hardKey, hardProbe, hardHorizon)
	hard.manager.inconclusive(hardProbe, hardHorizon)
	entry = hard.entry(hardRoute, hardKey)
	if entry == nil || entry.pendingProbe429 || !entry.probeRetryAt.IsZero() {
		t.Fatalf("legacy hard probe 429 adopted 429 reread state: %+v", entry)
	}
	if !entry.nextRead.Equal(hardHorizon.Add(quotaFreezePoll)) {
		t.Fatalf("legacy hard probe 429 reread=%v, want the fifteen-minute cadence", entry.nextRead)
	}
	hard.clock.advance(quotaFreezeReadSpacing)
	hard.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	hard.manager.pollDue(hard.clock.now())
	if got := hard.readCount(); got != hardReads {
		t.Fatalf("legacy hard probe 429 reread at five minutes: reads=%d, want %d", got, hardReads)
	}
	if gate := hard.manager.check(hardRoute, hardKey, hard.clock.now()); !gate.Blocked {
		t.Fatalf("hard cadence admitted an early probe: %+v", gate)
	}
	hard.clock.advance(quotaFreezePoll - quotaFreezeReadSpacing)
	hard.manager.pollDue(hard.clock.now())
	entry = hard.entry(hardRoute, hardKey)
	if entry == nil || !entry.probeReady {
		t.Fatalf("healthy reread did not preserve readiness during the hard cadence: %+v", entry)
	}
	if gate := hard.manager.check(hardRoute, hardKey, hardHorizon.Add(quotaFreezePoll)); gate.Blocked {
		t.Fatalf("hard cadence did not reopen: %+v", gate)
	}
}

// TestQuotaFreezeOwnedProbeFencesOlderPoll proves a poll already on the wire
// when the owned probe receives a 429 cannot later admit a probe.
func TestQuotaFreezeOwnedProbeFencesOlderPoll(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(16 * time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	deferred := f.deferReads()
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	deferred.wait(t, "older on-wire poll")
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("probe was not admitted")
	}
	f.manager.observe429(route, key, probe, horizon)
	f.manager.inconclusive(probe, horizon)
	f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 50, 50, quotaFreezeTimePtr(reset))))
	f.clock.advance(quotaFreezeReadSpacing)
	deferred.finish(t, "older on-wire poll")
	entry := f.entry(route, key)
	if entry == nil || entry.probeReady || !entry.confirmed {
		t.Fatalf("older poll escaped the owned-denial fence: %+v", entry)
	}
	if !entry.nextRead.Equal(horizon.Add(quotaFreezeReadSpacing)) {
		t.Fatalf("stale older poll delayed the reread to %v", entry.nextRead)
	}
}

// TestQuotaFreezeRecoveryRetainsReadSpacing proves a successful probe clears the
// gate but not the per-account five-minute read deadline, with bounded cleanup.
func TestQuotaFreezeRecoveryRetainsReadSpacing(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Minute)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	if got := f.readCount(); got != 1 {
		t.Fatalf("reads=%d, want 1", got)
	}
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, horizon)
	if blocked || probe == nil {
		t.Fatal("probe was not admitted")
	}
	// Success arrives before the five-minute read deadline expires.
	f.clock.advance(30 * time.Second)
	f.manager.succeed(probe)
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatal("successful probe did not clear the gate")
	}
	if len(f.manager.readReservations) == 0 {
		t.Fatal("successful probe discarded the per-account read deadline")
	}
	if got := f.readCount(); got != 1 {
		t.Fatalf("successful probe started a read: %d", got)
	}
	f.clock.advance(time.Minute)
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 1 {
		t.Fatalf("new 429 inside the retained deadline read: %d", got)
	}
	// At expiry the deadline is collected, and a new 429 can read again.
	f.clock.advance(quotaFreezeReadSpacing)
	f.manager.pollDue(f.clock.now())
	if len(f.manager.readReservations) != 0 {
		t.Fatalf("read reservations not cleaned: %+v", f.manager.readReservations)
	}
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("new 429 after deadline reads=%d, want 2", got)
	}
}

// TestQuotaFreezeHardTakeoverRequiresPostFenceStart proves the legacy evidence
// fallback cannot let a shared read with no modeled start satisfy the required
// hard confirmation; only a real ReadStart after the hard fence can.
func TestQuotaFreezeHardTakeoverRequiresPostFenceStart(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	original := f.manager.query
	var calls int
	f.manager.query = func(ctx context.Context, spec configured.ProviderSpec, revision string, refresh bool) quota.Report {
		report := original(ctx, spec, revision, refresh)
		calls++
		if calls == 2 {
			// Simulate a shared physical read that cannot prove its start.
			report.ReadStart = 0
		}
		return report
	}
	deferred := f.deferReads()
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "soft read")
	if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at); !frozen {
		t.Fatal("hard denial was not armed")
	}
	deferred.wait(t, "hard read")
	deferred.finish(t, "soft read")
	deferred.finish(t, "hard read")
	entry := f.entry(route, key)
	if entry == nil || !entry.until.Equal(at.Add(quotaFreezeLadder[0])) {
		t.Fatalf("shared unstarted read satisfied hard confirmation: %+v", entry)
	}
	if entry.hardReadRetry || !entry.hardStrictRead {
		t.Fatalf("hard retry state=%v strict=%v", entry.hardReadRetry, entry.hardStrictRead)
	}
	if !entry.nextRead.Equal(at.Add(quotaFreezeRetryHint)) {
		t.Fatalf("hard retry scheduled at %v, want %v", entry.nextRead, at.Add(quotaFreezeRetryHint))
	}
}

func TestQuotaFreezeConfirmedTakeoverReplacesSoftPoll(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "before hard fence"
		if queued {
			name = "after hard fence"
		}
		t.Run(name, func(t *testing.T) {
			at := time.Unix(1_800_000_000, 0).UTC()
			reset := at.Add(time.Hour)
			f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("monthly", 100, 0, 100, &reset)))
			f.spec.BaseURL = "https://api.mistral.ai/v1"
			route, key := f.route(), "synthetic-account-key"
			route.BaseURL = f.spec.BaseURL
			f.manager.observe429(route, key, nil, at)
			original := f.manager.query
			hardReads := make(chan struct{}, 4)
			f.manager.query = func(ctx context.Context, spec configured.ProviderSpec, revision string, refresh bool) quota.Report {
				if !quota.ConfirmsExhaustion(ctx) {
					hardReads <- struct{}{}
					// The legacy Mistral path has no vendor start or usage data.
					return quotaReport("unsupported")
				}
				return original(ctx, spec, revision, refresh)
			}
			var finish func(*testing.T, string)
			var wait func(*testing.T, string)
			if queued {
				d := f.deferStarts()
				wait, finish = d.wait, d.finish
			} else {
				d := f.deferReads()
				wait, finish = d.wait, d.finish
			}
			// Control the manager's worker lifecycle while the query fixture
			// independently controls the vendor's start or completion.
			run := f.manager.async
			launches := make(chan func(), 4)
			f.manager.async = func(fn func()) { launches <- fn }
			f.setReport(quotaReport("ready")) // A soft result could incorrectly enable a probe.
			f.clock.advance(15 * time.Minute)
			f.manager.pollDue(f.clock.now())
			select {
			case fn := <-launches:
				run(fn)
			default:
				t.Fatal("soft poll was not scheduled")
			}
			wait(t, "soft poll")
			if _, frozen := f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, f.clock.now()); !frozen {
				t.Fatal("hard denial was not accepted")
			}
			select {
			case <-launches:
				t.Error("hard replacement started before the active soft poll retired")
			default:
			}
			finish(t, "soft poll")
			horizon := reset.Add(30 * time.Second)
			if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked || !gate.Until.Equal(horizon) {
				t.Errorf("soft report changed the hard gate: %+v, want %v", gate, horizon)
			}
			select {
			case fn := <-launches:
				fn()
			default:
				t.Fatal("soft poll was not replaced by a hard read")
			}
			if len(hardReads) != 1 {
				t.Fatalf("hard queries=%d, want one without Mistral opt-in", len(hardReads))
			}
			f.manager.async = func(fn func()) { fn() }
			f.clock.advance(horizon.Sub(f.clock.now()))
			f.manager.pollDue(f.clock.now())
			if probe, blocked, _ := f.manager.claim(route, key, f.clock.now()); blocked || probe == nil {
				t.Fatal("legacy unsupported report did not permit a hard horizon probe")
			}
		})
	}
}

func TestQuotaFreezeRepeat429CadenceSurvivesReread(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		name := "earlier reset still waits"
		if healthy {
			name = "healthy report stays ready"
		}
		t.Run(name, func(t *testing.T) {
			at := time.Unix(1_800_000_000, 0).UTC()
			reset := at.Add(24 * time.Hour)
			f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
			route, key := f.route(), "synthetic-account-key"
			f.manager.observe429(route, key, nil, at)
			f.clock.advance(15 * time.Minute)
			f.setReport(quotaReport("ready"))
			f.manager.pollDue(f.clock.now())
			probeAt := f.clock.now()
			probe, blocked, _ := f.manager.claim(route, key, probeAt)
			if blocked || probe == nil {
				t.Fatal("healthy poll did not admit the initial early probe")
			}
			f.manager.observe429(route, key, probe, probeAt)
			f.manager.inconclusive(probe, probeAt)
			if !healthy {
				reset = probeAt.Add(8*time.Minute - 30*time.Second)
				f.setReport(quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
			}
			f.clock.advance(5 * time.Minute)
			f.manager.pollDue(f.clock.now())
			if got := f.readCount(); got != 3 {
				t.Fatalf("repeat-429 reread count=%d, want 3", got)
			}
			f.clock.advance(3 * time.Minute)
			if probe, blocked, _ := f.manager.claim(route, key, f.clock.now()); !blocked || probe != nil {
				t.Fatal("repeat 429 admitted a probe before fifteen minutes")
			}
			f.clock.advance(7 * time.Minute)
			if probe, blocked, _ := f.manager.claim(route, key, f.clock.now()); blocked || probe == nil {
				t.Fatal("repeat 429 did not admit a probe at fifteen minutes without another poll")
			}
			if _, blocked, _ := f.manager.claim(route, key, f.clock.now()); !blocked {
				t.Fatal("cadence admitted a second concurrent probe")
			}
		})
	}
}

func TestQuotaFreezeRecoveryRetainsQueuedReadReservation(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(20*time.Minute - 30*time.Second)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	started := f.deferReads()
	queued := f.deferStarts()
	f.clock.advance(15 * time.Minute)
	f.manager.pollDue(f.clock.now())
	queued.wait(t, "scheduled poll")
	f.clock.advance(5 * time.Minute)
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if blocked || probe == nil {
		t.Fatal("queued poll prevented the reset probe")
	}
	f.manager.succeed(probe)
	f.manager.pollDue(f.clock.now()) // The enqueue-based deadline has lapsed.
	f.mu.Lock()
	f.pendingStart, f.deferred = nil, nil // Future reads are not held by either barrier.
	f.mu.Unlock()
	f.manager.async = func(fn func()) { fn() }
	f.clock.advance(time.Minute)
	queued.release <- struct{}{} // The original poll starts, at minute 21.
	started.wait(t, "late vendor start")
	if probe, blocked, _ := f.manager.claim(route, key, f.clock.now()); blocked || probe != nil {
		t.Error("pending read reservation gated a normal send after recovery")
	}
	f.clock.advance(time.Minute)
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Errorf("429 started another read before the old poll settled: reads=%d, want 2", got)
	}
	started.release <- struct{}{}
	select {
	case <-queued.done:
	case <-time.After(5 * time.Second):
		t.Fatal("late poll did not settle")
	}
	if f.entry(route, key) != nil {
		t.Error("late read recreated a cleared freeze")
	}
	f.clock.advance(4 * time.Minute)
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Errorf("429 read less than five minutes from completion: reads=%d, want 2", got)
	}
	f.clock.advance(time.Minute)
	f.manager.pollDue(f.clock.now())
	if len(f.manager.readReservations) != 0 {
		t.Error("settled reservation was not collected")
	}
	f.manager.observe429(route, key, nil, f.clock.now())
	if got := f.readCount(); got != 3 {
		t.Fatalf("429 could not read after reservation expired: reads=%d, want 3", got)
	}
}

// TestQuotaFreezeObserved429Eligibility pins the dispatch gate: only a real
// complete uncommitted upstream 429 with a rate-limit or unrecognized class is
// evidence. A cooldown/local 429 or a finite quota class never starts one.
func TestQuotaFreezeObserved429Eligibility(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	cases := []struct {
		name        string
		result      gateway.RelayResult
		complete    bool
		uncommitted bool
		reads       int
		frozen      bool
	}{
		{name: "uncommitted rate limit", result: gateway.RelayResult{UpstreamStatus: 429, Failure: upstream.Failure{Class: upstream.FailureRateLimit}}, complete: true, uncommitted: true, reads: 1},
		{name: "unrecognized", result: gateway.RelayResult{UpstreamStatus: 429}, complete: true, uncommitted: true, reads: 1},
		{name: "committed", result: gateway.RelayResult{UpstreamStatus: 429, Failure: upstream.Failure{Class: upstream.FailureRateLimit}}, complete: true},
		{name: "incomplete", result: gateway.RelayResult{UpstreamStatus: 429, Failure: upstream.Failure{Class: upstream.FailureRateLimit}}, uncommitted: true},
		{name: "local 429", result: gateway.RelayResult{DownstreamStatus: 429}, complete: true, uncommitted: true},
		{name: "other status", result: gateway.RelayResult{UpstreamStatus: 500, Failure: upstream.Failure{Class: upstream.FailureTemporary}}, complete: true, uncommitted: true},
		{name: "finite quota", result: gateway.RelayResult{UpstreamStatus: 429, Failure: upstream.Failure{Class: upstream.FailureQuota}}, complete: true, uncommitted: true, reads: 1, frozen: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := observed429Fixture(t, at, quotaReport("unavailable"))
			clock := newQuotaFreezeClock(at)
			d := &Dispatcher{quotaFreeze: f.manager, now: clock.now}
			route, key := f.route(), "synthetic-account-key"
			frozen := d.quotaFreezeRejected(route, key, tc.result, nil, tc.complete, tc.uncommitted)
			if frozen != tc.frozen {
				t.Fatalf("frozen=%v, want %v", frozen, tc.frozen)
			}
			if got := f.readCount(); got != tc.reads {
				t.Fatalf("reads=%d, want %d", got, tc.reads)
			}
		})
	}
}

// TestQuotaFreezeObserved429ReplacesBlockedOlderRead proves a coalesced 429
// burst whose single read still hands back a pre-denial observation spends one
// fresh successor through the same read limiter, and that the successor's
// report can confirm the freeze instead of leaving only a tombstone.
func TestQuotaFreezeObserved429ReplacesBlockedOlderRead(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Hour)
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, &reset)))
	route, key := f.route(), "synthetic-account-key"
	stale := quota.NextReadFence()
	// The first logical read shares a physical read that started before the
	// denial; the successor starts after it.
	f.setReadStarts(&stale, nil)
	deferred := f.deferReads()
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "shared older read")
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.manager.observe429(route, key, nil, at)
		}()
	}
	wg.Wait()
	if got := f.readCount(); got != 1 {
		t.Fatalf("coalesced burst reads=%d, want the one shared read", got)
	}
	deferred.finish(t, "shared older read")
	deferred.wait(t, "fresh successor")
	if got := f.readCount(); got != 2 {
		t.Fatalf("reads after blocked older result=%d, want one fresh successor", got)
	}
	deferred.finish(t, "fresh successor")
	if got := f.readCount(); got != 2 {
		t.Fatalf("fresh successor fanned out to %d reads, want 2", got)
	}
	if gate := f.manager.check(route, key, at); !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("gate=%+v, want the successor's confirmed reset horizon", gate)
	}
}

// TestQuotaFreezeObserved429SpendsOnlyOneSuccessor proves a second stale
// observation from the successor falls back to the existing tombstone/cadence:
// a burst never loops one read per denial.
func TestQuotaFreezeObserved429SpendsOnlyOneSuccessor(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := observed429Fixture(t, at, quotaReport("ready", observedResetWindow("weekly", 100, 0, 100, quotaFreezeTimePtr(at.Add(time.Hour)))))
	route, key := f.route(), "synthetic-account-key"
	stale := quota.NextReadFence()
	f.setReadStarts(&stale, &stale, &stale)
	deferred := f.deferReads()
	for range 20 {
		f.manager.observe429(route, key, nil, at)
	}
	deferred.wait(t, "first read")
	deferred.finish(t, "first read")
	deferred.wait(t, "single successor")
	deferred.finish(t, "single successor")
	if got := f.readCount(); got != 2 {
		t.Fatalf("reads=%d, want exactly one successor", got)
	}
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("stale-only evidence froze the account: %+v", gate)
	}
	entry := f.entry(route, key)
	if entry == nil || !entry.softDone {
		t.Fatalf("entry=%+v, want the existing finished-suspicion tombstone", entry)
	}
	f.clock.advance(quotaFreezeReadSpacing)
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != 2 {
		t.Fatalf("stale successor was retried: reads=%d", got)
	}
}

func TestQuotaFreezeObserved429DoesNotRetryUnprovenOrCanceledRead(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		start      quota.ReadFence
	}{
		{name: "unknown start", code: "busy"},
		{name: "configuration cancellation", code: "config_changed", start: quota.NextReadFence()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Unix(1_800_000_000, 0).UTC()
			f := observed429Fixture(t, at, quota.Report{Status: "unavailable", ErrorCode: tc.code})
			f.setReadStarts(&tc.start, nil)
			f.manager.observe429(f.route(), "synthetic-account-key", nil, at)
			if got := f.readCount(); got != 1 {
				t.Fatalf("%s caused %d reads, want no immediate successor", tc.code, got)
			}
		})
	}
}

func TestQuotaFreezeObserved429ClosingRevisionChangeSpendsSpacing(t *testing.T) {
	const key = "synthetic-account-key"
	t.Setenv("QUOTA_FREEZE_TEST_KEY", key)
	synctest.Test(t, func(t *testing.T) {
		var reads int
		release := make(chan struct{})
		oldTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			reads++
			if reads == 1 {
				<-release
			}
			return hotResponse(http.StatusOK, `{"usage":{"rolling":{"percent":100,"status":"limited"}}}`), nil
		})
		service := quota.New()
		http.DefaultTransport = oldTransport
		spec := configured.ProviderSpec{ID: "test", BaseURL: "https://opencode.ai/zen/go/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_FREEZE_TEST_KEY"}}
		revision := "rev-1"
		reports := make(chan quota.Report, 3)
		m := newQuotaFreezeManager(quotaFreezeDeps{
			Lookup: func(string) (configured.ProviderSpec, string, bool) { return spec, revision, true },
			Digest: quotaFreezeDigest, HasReader: quota.Supported, EvaluateMargin: quotaFreezeMarginExhaustionOf,
			Query: func(ctx context.Context, provider configured.ProviderSpec, captured string, refresh bool) quota.Report {
				r := service.Get(ctx, provider, captured, refresh, func(context.Context) string {
					if captured != revision {
						return "config_changed"
					}
					return ""
				})
				reports <- r
				return r
			},
		})
		defer m.Close()
		route := configured.Route{ProviderID: spec.ID, BaseURL: spec.BaseURL}
		before := quota.CaptureReadFence()
		m.observe429(route, key, nil, time.Now())
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("reads=%d before revision change, want 1 on wire", reads)
		}
		revision = "rev-2" // Publication changed, not the provider/account.
		close(release)
		synctest.Wait()
		report := <-reports
		if report.ErrorCode != "config_changed" || len(report.Windows) != 0 || len(report.Balances) != 0 || report.ReadStart <= before {
			t.Errorf("closing rejection lost the real read stamp or exposed quota data: %+v", report)
		}
		if gate := m.check(route, key, time.Now()); gate.Blocked {
			t.Errorf("discarded quota data froze the account: %+v", gate)
		}
		m.observe429(route, key, nil, time.Now())
		time.Sleep(quotaFreezeReadSpacing - time.Second)
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("crossing revision spent %d vendor reads before spacing elapsed, want 1", reads)
		}
		time.Sleep(time.Second)
		m.observe429(route, key, nil, time.Now())
		synctest.Wait()
		if reads != 2 {
			t.Fatalf("reads after spacing=%d, want 2", reads)
		}
	})
}
