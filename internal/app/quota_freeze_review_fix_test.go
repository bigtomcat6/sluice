package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// commandCodeDenialBody is the verified public denial from
// CommandCodeAI/command-code#1081, reproduced with plain curl against the
// official upstream: a healthy billing payload and this exact 400.
const commandCodeDenialBody = `{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}`

// TestCommandCodeDenialRepeatedFailureFreezes proves the vendor-owned 400 joins
// the repeated low-quota path on the official upstream only. The verified body
// stays an ordinary 400 terminal (no fallback, no health, no client change), so
// the first denial fails this turn without a freeze; the second consecutive one
// confirms the same nearly empty monthly report to the plan reset, and the third
// turn sends nothing to that account.
func TestCommandCodeDenialRepeatedFailureFreezes(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(10 * 24 * time.Hour)
	var (
		mu    sync.Mutex
		hosts []string
	)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0.0840296077)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	d, runtime, _, _, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.now = clock.now
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			hosts = append(hosts, r.Header.Get("Authorization"))
			mu.Unlock()
			if r.Header.Get("Authorization") == "Bearer OFFICIAL_CC_SYNTHETIC" {
				return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
			}
			return hotResponse(http.StatusPaymentRequired, `{}`), nil
		})
	})
	officialCommandCodeProvider(t, d, runtime, "cc")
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
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		EvaluateLow:    quotaFreezeLowExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
	})
	// The verified 400 is an ordinary client-shaped rejection: each of the first
	// two turns reaches the official account and ends with its real 400. The
	// second compatible rejection confirms the account-wide freeze, so the third
	// turn is skipped locally instead of sending again.
	for turn, name := range []string{"cc-1", "cc-2"} {
		w, _ := failoverDispatchSession(d, context.Background(), false, name)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want the upstream 400", name, w.Code)
		}
		if turn == 0 {
			route, routeErr := runtime.Load().Graph().Route("build", "cc")
			if routeErr != nil {
				t.Fatal(routeErr)
			}
			key, keyErr := d.resolveCredential(context.Background(), route.Credential)
			if keyErr != nil {
				t.Fatal(keyErr)
			}
			if gate := d.quotaFreeze.check(route, key, clock.now()); gate.Blocked {
				t.Fatalf("the first verified denial froze the account: %+v", gate)
			}
		}
		clock.advance(time.Minute)
	}
	w, _ := failoverDispatchSession(d, context.Background(), false, "cc-3")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("cc-3 status=%d, want the local quota freeze", w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	// Only the first two turns sent to the official account; the frozen third
	// turn sent nothing.
	denied := 0
	for _, auth := range hosts {
		if auth == "Bearer OFFICIAL_CC_SYNTHETIC" {
			denied++
		}
	}
	if denied != 2 || len(hosts) != 2 {
		t.Fatalf("official account sends=%d hosts=%v", denied, hosts)
	}
}

// TestCommandCodeDenialOffOfficialUpstreamStaysOrdinary proves the same 400 on a
// custom provider is ordinary client-shaped evidence: no freeze, no report read.
func TestCommandCodeDenialOffOfficialUpstreamStaysOrdinary(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0.07)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	var reads int
	d, _ := attemptDispatcherWithProviders(t, 3, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
	}), func(s *seams) { s.now = clock.now })
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(d.runtime),
		Digest: func(context.Context, configured.ProviderSpec) (string, bool) {
			return credentials.CredentialDigest("synthetic-account-key"), true
		},
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			reads++
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		EvaluateLow:    quotaFreezeLowExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
	})
	for _, session := range []string{"cc-off-1", "cc-off-2"} {
		_, _ = failoverDispatchSession(d, context.Background(), false, session)
		clock.advance(time.Minute)
	}
	if reads != 0 {
		t.Fatalf("non-official 400 started %d quota reads", reads)
	}
}

// TestLowQuotaEvidenceFencedToCurrentStreak proves a pending read started for an
// old 429 before an overlapping success cannot confirm a later streak.
func TestLowQuotaEvidenceFencedToCurrentStreak(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	// First failure: its read completes already (low evidence is stored).
	f.manager.observe429(route, key, nil, at)
	if got := f.readCount(); got != 1 {
		t.Fatalf("reads=%d, want 1", got)
	}
	// A verified success ends the streak and must also drop the stored evidence.
	f.manager.success(route, key)
	if entry := f.entry(route, key); entry == nil || entry.lowExhaustion != nil {
		t.Fatalf("success left low evidence: %+v", entry)
	}
	// A later failure and a new read return the same nearly-empty report, but the
	// read is a new one; only the second failure of THAT streak may confirm.
	f.manager.observe429(route, key, nil, at.Add(6*time.Minute))
	if gate := f.manager.check(route, key, at.Add(6*time.Minute)); gate.Blocked {
		t.Fatalf("pre-success evidence confirmed a later streak: %+v", gate)
	}
	f.manager.observe429(route, key, nil, at.Add(7*time.Minute))
	if gate := f.manager.check(route, key, at.Add(7*time.Minute)); !gate.Blocked {
		t.Fatal("second failure of the new streak did not confirm")
	}
}

// TestPartialMonthlyReadKeepsConfirmedFreeze proves a partial read that no
// longer carries the plan/subscription or named monthly evidence cannot reopen a
// confirmed monthly freeze before the reset probe.
func TestPartialMonthlyReadKeepsConfirmedFreeze(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0.07)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	if gate := f.manager.check(route, key, at.Add(time.Minute)); !gate.Blocked {
		t.Fatal("repeated failures did not confirm")
	}
	// The next scheduled recheck returns a partial report with no plan and no
	// monthly balance: it neither proves recovery nor admits an early probe.
	f.setReport(quota.Report{Status: "partial", Vendor: "commandcode"})
	f.clock.advance(quotaFreezePoll + time.Minute)
	before := f.readCount()
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != before+1 {
		t.Fatalf("scheduled recheck reads=%d, want %d", got, before+1)
	}
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatalf("partial no-plan read reopened the freeze: %+v", gate)
	}
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if probe != nil || !blocked {
		t.Fatalf("partial no-plan read admitted a probe: blocked=%v probe=%+v", blocked, probe)
	}
}

// TestLowQuotaPreSuccessReadCannotRepopulateEvidence pins the fence: a vendor
// read that started before a verified business success and completes afterwards
// must not become widened evidence for the later streak, even though the same
// read is fresh for the earlier 429.
func TestLowQuotaPreSuccessReadCannotRepopulateEvidence(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"

	deferred := f.deferReads()
	f.manager.observe429(route, key, nil, at)
	deferred.wait(t, "first read")
	// A verified success lands while that read is still on the wire.
	f.manager.success(route, key)
	deferred.finish(t, "first read")
	if entry := f.entry(route, key); entry != nil && entry.lowExhaustion != nil {
		t.Fatalf("pre-success read repopulated widened evidence: %+v", entry)
	}
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatalf("pre-success read froze the account: %+v", gate)
	}
}

// TestQuotaFreezePartialMonthlyKeepsNormalResetProbe proves a partial read
// without plan or monthly evidence neither reopens the confirmed monthly freeze
// early nor removes the ordinary single probe at the confirmed horizon.
func TestQuotaFreezePartialMonthlyKeepsNormalResetProbe(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	report := quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat", ResetsAt: quotaFreezeTimePtr(reset)},
		Balances: []quota.Balance{
			{ID: "monthly", Unit: "credits", Remaining: quotaFreezeFloat(0.07)},
			{ID: "purchased", Unit: "credits", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Unit: "credits", Remaining: quotaFreezeFloat(0)},
		},
	}
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	f.manager.observe429(route, key, nil, at)
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	if gate := f.manager.check(route, key, at.Add(time.Minute)); !gate.Blocked {
		t.Fatal("repeated failures did not confirm")
	}
	// A partial no-plan recheck is inconclusive before the reset.
	f.setReport(quota.Report{Status: "partial", Vendor: "commandcode"})
	f.clock.advance(quotaFreezePoll + time.Minute)
	f.manager.pollDue(f.clock.now())
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked {
		t.Fatalf("partial no-plan read reopened the freeze: %+v", gate)
	}
	// The normal reset horizon still admits exactly the one recovery probe.
	horizon := reset.Add(quotaFreezeGrace)
	f.clock.advance(horizon.Sub(f.clock.now()))
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if probe == nil || blocked {
		t.Fatalf("normal reset probe was not admitted: blocked=%v probe=%+v", blocked, probe)
	}
	f.manager.succeed(probe)
	if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked {
		t.Fatalf("probe success did not clear the freeze: %+v", gate)
	}
}

// TestQuotaFreezeActiveForKeysPublishedIdentity proves the snapshot projection
// matches the exact provider, origin and credential of the freeze, and that an
// unconfirmed suspicion never raises a badge.
func TestQuotaFreezeActiveForKeysPublishedIdentity(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 1.5, 98.5, &reset))
	f := observed429Fixture(t, at, report)
	route, key := f.route(), "synthetic-account-key"
	spec := configured.ProviderSpec{ID: "p", BaseURL: route.BaseURL}

	if _, ok := f.manager.activeFor(spec); ok {
		t.Fatal("an empty manager projected a freeze")
	}
	// One eligible failure is a suspicion, not a freeze; a second confirms it.
	f.manager.observe429(route, key, nil, at)
	if _, ok := f.manager.activeFor(spec); ok {
		t.Fatal("an unconfirmed 429 suspicion raised a badge")
	}
	f.manager.observe429(route, key, nil, at.Add(time.Minute))
	active, ok := f.manager.activeFor(spec)
	if !ok || !active.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("confirmed freeze projection=%+v ok=%v", active, ok)
	}
	// The projection is keyed to the current origin and credential, never to
	// provider ID alone.
	for name, wrong := range map[string]configured.ProviderSpec{
		"origin":     {ID: "p", BaseURL: "https://other.example.invalid/v1"},
		"provider":   {ID: "q", BaseURL: route.BaseURL},
		"credential": {ID: "p", BaseURL: route.BaseURL, CredentialDigest: credentials.CredentialDigest("another-key")},
	} {
		if _, ok := f.manager.activeFor(wrong); ok {
			t.Fatalf("%s mismatch projected the freeze", name)
		}
	}
	// A successful recovery probe deletes the entry and clears the badge.
	f.clock.advance(quotaFreezeMax + time.Minute)
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if probe == nil || blocked {
		t.Fatalf("probe not admitted: blocked=%v probe=%+v", blocked, probe)
	}
	f.manager.succeed(probe)
	if _, ok := f.manager.activeFor(spec); ok {
		t.Fatal("recovery did not clear the freeze projection")
	}
}

// TestProviderSnapshotProjectsConfirmedRuntimeFreeze proves the additive
// provider field is populated only for the current provider/origin/credential
// and omitted after recovery, without publishing a credential digest.
func TestProviderSnapshotProjectsConfirmedRuntimeFreeze(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	d, runtime, _, _, producer := c2MutationCompositionFull(t, func(s *seams) { s.now = clock.now })
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200}},
		Providers: []credentials.RouterProvider{
			{ID: "cc", Name: "Command Code", BaseURL: "https://api.commandcode.ai/provider/v1", Protocol: protocol.OpenAIChat,
				Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "OFFICIAL_CC_SYNTHETIC"}, Models: []credentials.RouterProviderModel{{Model: "large"}}},
			{ID: "cc2", Name: "Command Code 2", BaseURL: "https://api.commandcode.ai/provider/v1", Protocol: protocol.OpenAIChat,
				Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "SECOND_CC_SYNTHETIC"}, Models: []credentials.RouterProviderModel{{Model: "large"}}},
		},
		Links: []credentials.RouterLink{{ID: "build", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Provider: "cc"}}, Attempts: 3}},
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:       clock.now,
		Lookup:    quotaFreezeLookup(runtime),
		Digest:    quotaFreezeDigest,
		HasReader: func(string) bool { return false },
		Context:   context.Background(),
		Async:     func(fn func()) { fn() },
	})
	route, err := runtime.Load().Graph().Route("build", "cc")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	// An explicit machine marker arms the hard path even without a reader.
	if _, frozen := d.quotaFreeze.reject(route, key, http.StatusTooManyRequests, upstream.Failure{Class: upstream.FailureRateLimit}, true, true, at, quotaFreezeRejectionEvidence{explicitCode: true}); !frozen {
		t.Fatal("explicit quota marker did not arm the hard freeze")
	}
	snapshot := producer.routingStaticSnapshot(at)
	row := func(id string) control.ProviderConfig {
		for _, provider := range snapshot.Providers {
			if provider.ID == id {
				return provider
			}
		}
		t.Fatalf("snapshot is missing provider %q", id)
		return control.ProviderConfig{}
	}
	if got := row("cc").QuotaFrozenUntil; got != at.Add(quotaFreezeLadder[0]).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("frozen provider field=%q", got)
	}
	if got := row("cc2").QuotaFrozenUntil; got != "" {
		t.Fatalf("another credential projected a freeze: %q", got)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"OFFICIAL_CC_SYNTHETIC", credentials.CredentialDigest("OFFICIAL_CC_SYNTHETIC")} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("snapshot published credential material %q", secret)
		}
	}
	// A successful recovery probe deletes the entry; the next snapshot omits it.
	clock.advance(quotaFreezeLadder[0])
	probe, blocked, _ := d.quotaFreeze.claim(route, key, clock.now())
	if probe == nil || blocked {
		t.Fatalf("probe not admitted: blocked=%v probe=%+v", blocked, probe)
	}
	d.quotaFreeze.succeed(probe)
	if got := producer.routingStaticSnapshot(clock.now()).Providers[0].QuotaFrozenUntil; got != "" {
		t.Fatalf("recovery left the freeze field: %q", got)
	}
}

// TestCommandCodeGeneric400DoesNotCount proves a request-shaped 400 on the
// official upstream is not quota evidence: only the exact verified message and
// code may enter the repeated low-quota path.
func TestCommandCodeGeneric400DoesNotCount(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	var reads int
	d, runtime, _, _, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.now = clock.now
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return hotResponse(http.StatusBadRequest, `{"message":"slow down","type":"invalid_request_error","code":"BAD_REQUEST"}`), nil
		})
	})
	officialCommandCodeProvider(t, d, runtime, "cc")
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(runtime),
		Digest: quotaFreezeDigest,
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			reads++
			return quota.Report{Status: "ready", Vendor: "commandcode"}
		},
		HasReader: func(string) bool { return true },
		Context:   context.Background(),
		Async:     func(fn func()) { fn() },
	})
	if w, _ := failoverDispatchSession(d, context.Background(), false, "cc-generic"); w.Code != http.StatusBadRequest {
		t.Fatalf("generic 400 status=%d", w.Code)
	}
	if reads != 0 {
		t.Fatalf("generic 400 started %d quota reads", reads)
	}
	route, err := runtime.Load().Graph().Route("build", "cc")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if gate := d.quotaFreeze.check(route, key, clock.now()); gate.Blocked {
		t.Fatalf("generic 400 froze the account: %+v", gate)
	}
}

// TestCommandCodeDenialOnePointOnlyNeedsRepeatedFailure proves the verified
// 400 enters only the repeated low-quota path: even a report whose weekly
// window is inside the one-point allowance cannot confirm a fresh entry from
// one denial. The second consecutive denial may then confirm it.
func TestCommandCodeDenialOnePointOnlyNeedsRepeatedFailure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	reset := at.Add(2 * time.Hour)
	report := quotaReport("ready", observedResetWindow("weekly", 100, 0.5, 99.5, &reset))
	report.Vendor = "commandcode"
	d, runtime, _, _, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.now = clock.now
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return hotResponse(http.StatusBadRequest, commandCodeDenialBody), nil
		})
	})
	officialCommandCodeProvider(t, d, runtime, "cc")
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:    clock.now,
		Lookup: quotaFreezeLookup(runtime),
		Digest: quotaFreezeDigest,
		Query: func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
			report.ReadStart = quota.NextReadFence()
			return report
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		EvaluateLow:    quotaFreezeLowExhaustionOf,
		HasReader:      func(string) bool { return true },
		Context:        context.Background(),
		Async:          func(fn func()) { fn() },
	})
	w, _ := failoverDispatchSession(d, context.Background(), false, "cc-one")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", w.Code)
	}
	route, err := runtime.Load().Graph().Route("build", "cc")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if gate := d.quotaFreeze.check(route, key, clock.now()); gate.Blocked {
		t.Fatalf("one verified denial confirmed a fresh entry: %+v", gate)
	}
	clock.advance(time.Minute)
	w, _ = failoverDispatchSession(d, context.Background(), false, "cc-two")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("second status=%d", w.Code)
	}
	if gate := d.quotaFreeze.check(route, key, clock.now()); !gate.Blocked {
		t.Fatalf("second verified denial did not confirm: %+v", gate)
	}
}
