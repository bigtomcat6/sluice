package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/routepolicy"
)

func TestQuotaAdapterUsesCurrentProviderAndReleasesDecisionLock(t *testing.T) {
	f := newTask6ControlFixture(t)
	revision := f.runtime.Load().Revision()
	reads := 0
	read := quotaForControl(f.runtime, plainQuotaQuery(func(ctx context.Context, p configured.ProviderSpec, rev string, refresh bool) quota.Report {
		reads++
		if p.ID != "p1" || p.Credential.Env != "TASK6_GROUP_A" || rev != revision || !refresh {
			t.Fatalf("wrong captured provider %+v rev=%s refresh=%v", p, rev, refresh)
		}
		locked := f.runtime.DecisionRW.TryLock()
		if !locked {
			t.Fatal("quota network read holds routing lock")
		}
		f.runtime.DecisionRW.Unlock()
		return quota.Report{Provider: p.ID, ConfigRevision: rev, Status: "unsupported", Windows: []quota.Window{}, Balances: []quota.Balance{}}
	}))
	got, err := read(context.Background(), "p1", true)
	if err != nil || got.Provider != "p1" || got.ConfigRevision != revision {
		t.Fatalf("%+v %v", got, err)
	}
	if got.Exhaustion != nil {
		t.Fatalf("unsupported report carried exhaustion: %+v", got.Exhaustion)
	}
	_, err = read(context.Background(), "removed", false)
	e, ok := err.(*control.ConfigError)
	if !ok || e.Status != 404 || e.Code != "provider_not_found" || reads != 1 {
		t.Fatalf("missing provider queried: reads=%d err=%v", reads, err)
	}
}

func TestQuotaAdapterDerivesExhaustionFromCurrentObservation(t *testing.T) {
	f := newTask6ControlFixture(t)
	revision := f.runtime.Load().Revision()
	limited, limit, remaining := true, 100.0, 0.0
	read := quotaForControl(f.runtime, plainQuotaQuery(func(_ context.Context, p configured.ProviderSpec, rev string, _ bool) quota.Report {
		return quota.Report{Provider: p.ID, ConfigRevision: rev, Status: "ready", Windows: []quota.Window{
			{ID: "weekly", Unit: "percent", Limit: &limit, Remaining: &remaining, Limited: &limited},
		}}
	}))
	got, err := read(context.Background(), "p1", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Exhaustion == nil || len(got.Exhaustion.Windows) != 1 || got.Exhaustion.Windows[0] != "weekly" || got.Exhaustion.ResetsAt != nil {
		t.Fatalf("derived exhaustion = %+v", got.Exhaustion)
	}
	if got.ConfigRevision != revision {
		t.Fatalf("report revision changed: %+v", got)
	}
}

func TestQuotaAdapterRejectsResultAfterConfigurationChange(t *testing.T) {
	f := newTask6ControlFixture(t)
	read := quotaForControl(f.runtime, plainQuotaQuery(func(ctx context.Context, p configured.ProviderSpec, revision string, _ bool) quota.Report {
		models := f.doc.Models
		models[0].Name = "Changed while fetching quota"
		_, err := f.api.Put(ctx, control.ConfigUpdate{BaseRevision: revision, Models: models, Providers: f.doc.Providers, Links: f.doc.Links})
		if err != nil {
			t.Fatal(err)
		}
		return quota.Report{Provider: p.ID, ConfigRevision: revision, Status: "ready"}
	}))
	_, err := read(context.Background(), "p1", false)
	e, ok := err.(*control.ConfigError)
	if !ok || e.Status != 409 || e.Code != "config_changed" {
		t.Fatalf("old result not rejected: %v", err)
	}
}

// TestQuotaAdapterDropsSupersededQueuedRead proves the control adapter hands the
// quota service a pre-send check that rejects obsolete revision-scoped work,
// even for a configuration edit that preserves the account identity.
func TestQuotaAdapterDropsSupersededQueuedRead(t *testing.T) {
	f := newTask6ControlFixture(t)
	checkSeen := false
	read := quotaForControl(f.runtime, func(ctx context.Context, p configured.ProviderSpec, revision string, _ bool, checks ...func(context.Context) string) quota.Report {
		if len(checks) != 1 {
			t.Fatalf("pre-send checks = %d, want 1", len(checks))
		}
		if code := checks[0](ctx); code != "" {
			t.Fatalf("unrelated edit cancelled the queued read: %q", code)
		}
		models := f.doc.Models
		models[0].Name = "Changed while quota queued"
		if _, err := f.api.Put(ctx, control.ConfigUpdate{BaseRevision: revision, Models: models, Providers: f.doc.Providers, Links: f.doc.Links}); err != nil {
			t.Fatal(err)
		}
		checkSeen = true
		if code := checks[0](ctx); code != "config_changed" {
			t.Fatalf("superseded pre-send check = %q, want config_changed", code)
		}
		return quota.Report{Provider: p.ID, ConfigRevision: revision, Status: "ready"}
	})
	if _, err := read(context.Background(), "p1", false); err == nil {
		t.Fatal("superseded read was accepted")
	}
	if !checkSeen {
		t.Fatal("adapter passed no pre-send check")
	}
}

// TestAMDQuotaCapOnlyEditKeepsQueuedRead proves a manual AMD display-cap edit
// republishes the configuration without cancelling an already queued read: the
// pre-send check compares the live account identity, not the revision.
func TestAMDQuotaCapOnlyEditKeepsQueuedRead(t *testing.T) {
	f := newQuotaAuthFixture(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = amdQuotaControlBase
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY"}
		doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "amd/large"}}
		doc.Links[0].Route = []routepolicy.Card{{Provider: "od"}}
	})
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-CAP-ONLY")

	var calls atomic.Int32
	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return amdQuotaControlReply(200, `{"daily_cost_used_usd":0.25,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4.75}`), nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	service := quota.New()
	preSend := make(chan string, 2)
	query := func(ctx context.Context, p configured.ProviderSpec, rev string, refresh bool, checks ...func(context.Context) string) quota.Report {
		return service.Get(ctx, p, rev, refresh, append(checks, func(ctx context.Context) string {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > quota.CallerBudget {
				preSend <- rev
			}
			return ""
		})...)
	}
	handler := control.WithQuota(f.handler, quotaForControl(f.runtime, query))
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v3/providers/od/quota", nil)
		req.Host = "127.0.0.1:8788"
		req.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	revision := f.revision()
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		go service.GetPrepared(context.Background(), quota.ReadRequest{
			Provider: "other-amd-account", Vendor: "amd-radeon-cloud",
			Read: func(context.Context) quota.Report {
				close(entered)
				<-release
				return quota.Report{Status: "ready"}
			},
		}, false)
		<-entered
		old, current := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() { old <- read() }()
		synctest.Wait()
		f.put(t, func(doc *credentials.RouterDocument) {
			doc.Providers[0].AmdDailyPtsLimit = routerLimitIntPtr(2)
		})
		go func() { current <- read() }()
		synctest.Wait()
		close(release)
		previous, next := <-old, <-current
		if previous.Code != 409 || !strings.Contains(previous.Body.String(), "config_changed") || next.Code != 200 || f.revision() == revision {
			t.Fatalf("old/new status = %d/%d, revision changed = %t", previous.Code, next.Code, f.revision() != revision)
		}
		var report quota.Report
		if err := json.Unmarshal(next.Body.Bytes(), &report); err != nil {
			t.Fatal("invalid quota response")
		}
		if calls.Load() != 1 || report.Status != "ready" || report.ConfigRevision != f.revision() ||
			len(report.Windows) != 1 || report.Windows[0].LimitSource != "local" ||
			report.Windows[0].Limit == nil || *report.Windows[0].Limit != 2 {
			t.Fatalf("new revision did not share queued work: %d sends, %s/%s", calls.Load(), report.Status, report.ErrorCode)
		}
		select {
		case dispatched := <-preSend:
			if dispatched != revision {
				t.Fatal("new revision dispatched its own read instead of joining the old one")
			}
		default:
			t.Fatal("no pre-send check ran")
		}
	})
}

func TestQuotaAdapterConfigLockRespectsBudget(t *testing.T) {
	f := newTask6ControlFixture(t)
	for _, phase := range []string{"admission", "return"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				released := make(chan struct{})
				waitForWriter := func() {
					f.runtime.DecisionRW.Lock()
					go func() {
						time.Sleep(6 * time.Second)
						f.runtime.DecisionRW.Unlock()
						close(released)
					}()
				}
				if phase == "admission" {
					waitForWriter()
				}
				read := quotaForControl(f.runtime, plainQuotaQuery(func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
					if phase == "return" {
						waitForWriter()
					}
					return quota.Report{Status: "ready"}
				}))
				start := time.Now()
				got, err := read(context.Background(), "p1", false)
				elapsed := time.Since(start)
				<-released
				if elapsed != quota.CallerBudget || err == nil || got.Status == "ready" {
					t.Errorf("config lock wait = %v, status = %s, err = %v", elapsed, got.Status, err)
				}
			})
		})
	}
}

// TestAMDQuotaRetargetedQueuedReadNeverSends proves a queued AMD read whose
// provider was deleted, moved to another account or whose key changed under it
// reports the existing conflict and never reaches the vendor.
func TestAMDQuotaRetargetedQueuedReadNeverSends(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *quotaAuthFixture)
	}{
		{
			name: "deleted provider",
			mutate: func(t *testing.T, f *quotaAuthFixture) {
				t.Helper()
				f.put(t, func(doc *credentials.RouterDocument) {
					doc.Providers = doc.Providers[:0]
					doc.Links[0].Route = []routepolicy.Card{}
				})
			},
		},
		{
			name: "moved base URL",
			mutate: func(t *testing.T, f *quotaAuthFixture) {
				t.Helper()
				f.put(t, func(doc *credentials.RouterDocument) {
					doc.Providers[0].BaseURL = amdQuotaControlBase + "/other"
				})
			},
		},
		{
			name: "changed credential source",
			mutate: func(t *testing.T, f *quotaAuthFixture) {
				t.Helper()
				f.setKey("TASK5_OD_KEY_OTHER", "INFERENCE-KEY-QUEUED")
				f.put(t, func(doc *credentials.RouterDocument) {
					doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY_OTHER"}
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaAuthFixture(t, func(doc *credentials.RouterDocument) {
				doc.Providers[0].BaseURL = amdQuotaControlBase
				doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY"}
				doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "amd/large"}}
				doc.Links[0].Route = []routepolicy.Card{{Provider: "od"}}
			})
			f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-QUEUED")
			var calls atomic.Int32
			previous := http.DefaultTransport
			http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return amdQuotaControlReply(200, `{"daily_cost_used_usd":0.25,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4.75}`), nil
			})
			t.Cleanup(func() { http.DefaultTransport = previous })

			checks := make(chan func(context.Context) string, 1)
			proceed := make(chan struct{})
			query := quotaForControl(f.runtime, func(ctx context.Context, p configured.ProviderSpec, rev string, refresh bool, passed ...func(context.Context) string) quota.Report {
				if len(passed) != 1 {
					t.Fatalf("pre-send checks = %d, want 1", len(passed))
				}
				checks <- passed[0]
				<-proceed
				// The shared worker's pre-send check runs here; a moved account
				// must stop before the vendor is touched.
				if code := passed[0](ctx); code != "" {
					return quota.Report{Provider: p.ID, ConfigRevision: rev, Status: "unavailable", ErrorCode: code, Windows: []quota.Window{}, Balances: []quota.Balance{}}
				}
				return quota.New().Get(ctx, p, rev, refresh, passed...)
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				if report, err := query(context.Background(), "od", false); err == nil && report.Status == "ready" {
					t.Errorf("re-targeted queued read was accepted: %+v", report)
				}
			}()
			check := <-checks
			tc.mutate(t, f)
			if code := check(context.Background()); code != "config_changed" {
				t.Fatalf("pre-send check = %q, want config_changed", code)
			}
			close(proceed)
			<-done
			if calls.Load() != 0 {
				t.Fatalf("re-targeted read reached the vendor: %d calls", calls.Load())
			}
		})
	}
}

func TestQuotaAdapterCanceledOrUnavailableNeverQueries(t *testing.T) {
	reads := 0
	query := plainQuotaQuery(func(context.Context, configured.ProviderSpec, string, bool) quota.Report {
		reads++
		return quota.Report{}
	})
	_, err := quotaForControl(nil, query)(context.Background(), "p", false)
	if err == nil || !strings.Contains(err.Error(), "quota_unavailable") {
		t.Fatalf("unavailable=%v", err)
	}
	f := newTask6ControlFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = quotaForControl(f.runtime, query)(ctx, "p1", false)
	if err == nil || reads != 0 {
		t.Fatalf("canceled queried %d: %v", reads, err)
	}
}

// plainQuotaQuery adapts a query without pre-send checks to the control
// adapter's signature.
func plainQuotaQuery(query quotaQuery) quotaQueryChecks {
	return func(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool, _ ...func(context.Context) string) quota.Report {
		return query(ctx, p, revision, refresh)
	}
}
