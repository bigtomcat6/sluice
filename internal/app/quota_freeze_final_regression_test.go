package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/upstream"
)

func finalMonthlyReport(reset time.Time, monthly float64) quota.Report {
	return quota.Report{
		Status: "ready", Vendor: "commandcode",
		Plan: &quota.Plan{ID: "individual-goat", ResetsAt: &reset},
		Balances: []quota.Balance{
			{ID: "monthly", Remaining: quotaFreezeFloat(monthly)},
			{ID: "purchased", Remaining: quotaFreezeFloat(0)},
			{ID: "free", Remaining: quotaFreezeFloat(0)},
		},
	}
}

func TestQuotaFreezeCommandCodeOwnedProbeDenialKeepsResetAndPolling(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	f := observed429Fixture(t, at, finalMonthlyReport(reset, 0.07))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observeAmbiguous(route, key, nil, at, true)
	f.manager.observeAmbiguous(route, key, nil, at, true)
	f.setReport(finalMonthlyReport(reset, 50))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if probe == nil || blocked {
		t.Fatalf("healthy read did not admit its single early probe: blocked=%t", blocked)
	}
	foreign := &quotaFreezeProbe{key: probe.key, token: probe.token + 1}
	f.manager.observeAmbiguous(route, key, foreign, f.clock.now(), true)
	f.manager.inconclusive(foreign, f.clock.now())
	if entry := f.entry(route, key); !entry.probeInFlight || entry.probeToken != probe.token {
		t.Fatal("foreign terminal settled the owned probe")
	}
	f.manager.observeAmbiguous(route, key, probe, f.clock.now(), true)
	f.manager.inconclusive(probe, f.clock.now())
	gate := f.manager.check(route, key, f.clock.now())
	if !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Errorf("400 changed confirmed freeze horizon: %+v", gate)
	}
	if entry := f.entry(route, key); entry.probeInFlight || !entry.confirmed || entry.resetAt == nil || !entry.resetAt.Equal(reset) {
		t.Error("400 lost confirmed reset or did not settle the owned probe")
	}
	f.setReport(finalMonthlyReport(reset, 0.07))
	f.clock.advance(quotaFreezePoll)
	f.manager.pollDue(f.clock.now())
	if got := f.readCount(); got != 3 {
		t.Errorf("400 stopped normal polling: reads=%d, want 3", got)
	}
}

func TestQuotaFreezeCommandCodeEarlyProbeRestoresHardConfirmedReset(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	f := observed429Fixture(t, at, finalMonthlyReport(reset, 0))
	route, key := f.route(), "synthetic-account-key"
	f.manager.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	f.clock.advance(quotaFreezePoll)
	f.setReport(finalMonthlyReport(reset, 50))
	f.manager.pollDue(f.clock.now())
	probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
	if probe == nil || blocked {
		t.Fatal("healthy read did not admit an early hard-freeze probe")
	}
	f.manager.observeAmbiguous(route, key, probe, f.clock.now(), true)
	f.manager.inconclusive(probe, f.clock.now())
	if gate := f.manager.check(route, key, f.clock.now()); !gate.Blocked || !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
		t.Fatalf("400 lost the hard-confirmed horizon: %+v", gate)
	}
	if entry := f.entry(route, key); entry.probeInFlight || !entry.confirmed {
		t.Fatal("400 did not re-confirm the freeze and settle its probe")
	}
}

func TestQuotaFreezePartialMonthlyNeedsCompleteRecoveryEvidence(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(10 * 24 * time.Hour)
	for _, tc := range []struct {
		name      string
		change    func(*quota.Report)
		wantProbe bool
	}{
		{"malformed purchased", func(r *quota.Report) { r.Balances[1].ExactDecimal = "invalid" }, false},
		{"missing free", func(r *quota.Report) { r.Balances = r.Balances[:2] }, false},
		{"missing free with shorter exhausted window", func(r *quota.Report) {
			r.Balances = r.Balances[:2]
			weeklyReset := at.Add(time.Hour)
			r.Windows = []quota.Window{observedResetWindow("weekly", 100, 0, 100, &weeklyReset)}
		}, false},
		{"complete healthy", func(r *quota.Report) { r.Balances[0].Remaining = quotaFreezeFloat(50) }, true},
		{"affirmative purchased", func(r *quota.Report) {
			r.Balances[1].Remaining = quotaFreezeFloat(5)
			r.Balances = r.Balances[:2]
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := observed429Fixture(t, at, finalMonthlyReport(reset, 0.07))
			route, key := f.route(), "synthetic-account-key"
			f.manager.observeAmbiguous(route, key, nil, at, true)
			f.manager.observeAmbiguous(route, key, nil, at, true)
			report := finalMonthlyReport(reset, 0.07)
			report.Status = "partial"
			tc.change(&report)
			f.setReport(report)
			f.clock.advance(quotaFreezePoll)
			f.manager.pollDue(f.clock.now())
			probe, blocked, _ := f.manager.claim(route, key, f.clock.now())
			if (probe != nil) != tc.wantProbe || blocked == tc.wantProbe {
				t.Fatalf("probe=%v blocked=%t, want probe=%t", probe != nil, blocked, tc.wantProbe)
			}
			if !tc.wantProbe {
				if gate := f.manager.check(route, key, f.clock.now()); !gate.Until.Equal(reset.Add(quotaFreezeGrace)) {
					t.Fatalf("incomplete monthly report replaced the confirmed horizon: %+v", gate)
				}
			}
		})
	}
}

func TestQuotaFreezeQueuedReadMustStartInCurrentLowStreak(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(2 * time.Hour)
	for _, tc := range []struct {
		name      string
		remaining float64
		wantGate  bool
	}{
		{"widened evidence is stale", 1.5, false},
		{"legacy margin still applies to its own ordinary 429", 0.5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := quotaReport("ready", observedResetWindow("weekly", 100, tc.remaining, 100-tc.remaining, &reset))
			f := observed429Fixture(t, at, report)
			route, key := f.route(), "synthetic-account-key"
			onWire := f.deferReads()
			queued := f.deferStarts()
			f.manager.observe429(route, key, nil, at)
			queued.wait(t, "old streak queued")
			f.manager.success(route, key)
			queued.release <- struct{}{}
			onWire.wait(t, "vendor starts after success but before new streak")
			f.clock.advance(time.Minute)
			f.manager.observe429(route, key, nil, f.clock.now())
			f.manager.observe429(route, key, nil, f.clock.now())
			onWire.release <- struct{}{}
			select {
			case <-queued.done:
			case <-time.After(5 * time.Second):
				t.Fatal("old read did not settle")
			}
			if gate := f.manager.check(route, key, f.clock.now()); gate.Blocked != tc.wantGate {
				t.Fatalf("blocked=%t, want %t", gate.Blocked, tc.wantGate)
			}
		})
	}
}

func TestQuotaFreezeBadgeTracksResolvedCredentialRotation(t *testing.T) {
	for _, kind := range []string{credentials.KindEnv, credentials.KindFile, credentials.KindOpenCode} {
		t.Run(kind, func(t *testing.T) {
			at := time.Unix(1_800_000_000, 0).UTC()
			f := observed429Fixture(t, at, quota.Report{})
			f.manager.digest = quotaFreezeDigest
			f.spec.Credential = credentials.Ref{Kind: kind, Env: "MR_FREEZE_BADGE_TEST_KEY", Path: filepath.Join(t.TempDir(), "auth"), ProviderID: "p"}
			setKey := func(key string) {
				t.Helper()
				switch kind {
				case credentials.KindEnv:
					t.Setenv(f.spec.Credential.Env, key)
				case credentials.KindOpenCode:
					key = `{"p":{"type":"api","key":"` + key + `"}}`
					fallthrough
				case credentials.KindFile:
					if err := os.WriteFile(f.spec.Credential.Path, []byte(key), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			const oldKey = "old-synthetic-key"
			setKey(oldKey)
			route := f.route()
			route.Credential = f.spec.Credential
			f.manager.reject(route, oldKey, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
			if _, ok := f.manager.activeFor(f.spec); !ok {
				t.Fatal("current credential did not project its freeze")
			}
			setKey("rotated-synthetic-key")
			if _, ok := f.manager.activeFor(f.spec); ok {
				t.Error("same reference projected a stale badge after key rotation")
			}
			setKey("")
			if _, ok := f.manager.activeFor(f.spec); ok {
				t.Error("unavailable credential projected a stale badge")
			}
		})
	}
}

func TestQuotaFreezeBadgeVerifiesManagedCredentialAgainstPublishedDigest(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	clock := newQuotaFreezeClock(at)
	d, runtime, _, _, producer := c2MutationCompositionFull(t, func(s *seams) { s.now = clock.now })
	officialCommandCodeProvider(t, d, runtime, "cc")
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{Now: clock.now, Digest: quotaFreezeDigest})
	t.Cleanup(d.quotaFreeze.Close)
	route, err := runtime.Load().Graph().Route("build", "cc")
	if err != nil {
		t.Fatal(err)
	}
	key, err := d.resolveCredential(context.Background(), route.Credential)
	if err != nil {
		t.Fatal(err)
	}
	d.quotaFreeze.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, at)
	if got := producer.routingStaticSnapshot(at).Providers[0].QuotaFrozenUntil; got == "" {
		t.Fatal("the published and currently resolved key should project its freeze")
	}
	// Change only the disposable credential source so the graph still holds the
	// old digest, as it can while a new config publication is in progress.
	doc, err := credentials.ReadRouter(route.Credential.Path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].Auth.Key = "rotated-managed-synthetic-key"
	if _, err = credentials.WriteRouter(route.Credential.Path, doc); err != nil {
		t.Fatal(err)
	}
	if got := producer.routingStaticSnapshot(at).Providers[0].QuotaFrozenUntil; got != "" {
		t.Fatal("snapshot projected a freeze for the old managed credential")
	}
	if err = os.Remove(route.Credential.Path); err != nil {
		t.Fatal(err)
	}
	if got := producer.routingStaticSnapshot(at).Providers[0].QuotaFrozenUntil; got != "" {
		t.Fatal("snapshot projected a freeze for an unverifiable managed credential")
	}
}

func TestQuotaFreezeOneCommandCode400DoesNotConfirmStrictZero(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	f := observed429Fixture(t, at, finalMonthlyReport(at.Add(2*time.Hour), 0))
	route, key := f.route(), "synthetic-account-key"
	f.manager.observeAmbiguous(route, key, nil, at, true)
	if gate := f.manager.check(route, key, at); gate.Blocked {
		t.Fatal("one exact 400 confirmed a runtime freeze from a strict zero report")
	}
	f.manager.observeAmbiguous(route, key, nil, at.Add(time.Minute), true)
	if gate := f.manager.check(route, key, at.Add(time.Minute)); !gate.Blocked {
		t.Fatal("two exact 400s did not confirm the zero balance")
	}
}
