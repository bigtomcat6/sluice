package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/outbound/outboundtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
func provider(t *testing.T, base string) configured.ProviderSpec {
	t.Helper()
	t.Setenv("QUOTA_TEST_KEY", "synthetic-key")
	return configured.ProviderSpec{ID: "account-one", BaseURL: base, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_TEST_KEY"}}
}
func serviceWith(f any) *Service {
	var base http.RoundTripper
	switch typed := f.(type) {
	case http.RoundTripper:
		base = typed
	case func(*http.Request) (*http.Response, error):
		base = roundTripFunc(typed)
	case nil:
	default:
		panic("quota test transport is neither a RoundTripper nor a round-trip func")
	}
	s := newService(base)
	// Spacing itself is asserted with an explicit gap and a simulated clock;
	// other tests do not pay real waits for it.
	s.gapMin, s.gapMax = 0, 0
	return s
}

const goUsage = `{"usage":{"rolling":{"percent":0,"status":"ok","resetsAt":"2026-10-27T12:00:00Z"},"weekly":{"percent":55,"status":"rate-limited","resetsAt":"2026-11-01T12:00:00Z"}}}`

func TestUnsupportedNeverResolvesOrCalls(t *testing.T) {
	s := serviceWith(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected outbound"); return nil, nil })
	for _, base := range []string{"https://opencode.ai.evil/zen/go/v1", "http://opencode.ai/zen/go/v1", "https://opencode.ai/zen/v1", "https://opencode.ai@evil/zen/go/v1", "https://api.commandcode.ai/provider/v1/evil", "https://opencode.ai:444/zen/go/v1", "https://opencode.ai/zen/go/v1?x=1"} {
		r := s.Get(context.Background(), configured.ProviderSpec{ID: "opencode-go", BaseURL: base}, "r1", false)
		if r.Status != "unsupported" || r.Vendor != "" || r.Windows == nil || r.Balances == nil {
			t.Fatalf("%s: %+v", base, r)
		}
	}
}

func TestOpenCodeAndCacheRotationCopies(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != "https://opencode.ai/zen/go/v1/usage" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("request metadata")
		}
		outboundtest.AssertBlankUserAgent(t, r.Header)
		outboundtest.AssertNoRouterIdentity(t, r.Header)
		return reply(200, goUsage), nil
	})
	r := s.Get(context.Background(), p, "r1", false)
	if r.Status != "ready" || r.UpdatedAt == nil || len(r.Windows) != 2 || *r.Windows[0].UsedPercent != 0 || r.Windows[0].ResetsAt != nil || !*r.Windows[1].Limited {
		t.Fatalf("%+v", r)
	}
	*r.Windows[1].UsedPercent = 1
	*r.UpdatedAt = time.Time{}
	r = s.Get(context.Background(), p, "r1", true)
	if calls.Load() != 1 || *r.Windows[1].UsedPercent != 55 || r.UpdatedAt.IsZero() {
		t.Fatal("cache throttle/deep copy")
	}
	t.Setenv("QUOTA_TEST_KEY", "rotated-synthetic-key")
	s.Get(context.Background(), p, "r1", false)
	s.Get(context.Background(), p, "r2", false)
	if calls.Load() != 3 {
		t.Fatalf("identity reuse: %d", calls.Load())
	}
}

func TestQuotaRequestsCarryNoRouterIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		base    string
		respond func(*http.Request) *http.Response
	}{
		{
			name:    "opencode",
			base:    "https://opencode.ai/zen/go/v1",
			respond: func(*http.Request) *http.Response { return reply(200, goUsage) },
		},
		{
			name: "commandcode",
			base: "https://api.commandcode.ai/provider/v1",
			respond: func(r *http.Request) *http.Response {
				if r.URL.Path == "/alpha/billing/subscriptions" {
					return reply(200, `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":1793102400000}}`)
				}
				return reply(200, `{"credits":{"monthlyCredits":0,"purchasedCredits":"4.5","freeCredits":null},"windowLimits":{"fiveHour":{"used":"0","cap":"10","exceeded":false,"resetAt":1793102400000},"weekly":{"cap":0}}}`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, tc.base)
			var mu sync.Mutex
			var headers []http.Header
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				headers = append(headers, r.Header.Clone())
				mu.Unlock()
				return tc.respond(r), nil
			})
			r := s.Get(context.Background(), p, "r", false)
			if r.Status != "ready" {
				t.Fatalf("query failed: %+v", r)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(headers) < 1 {
				t.Fatal("no quota request recorded")
			}
			for _, header := range headers {
				outboundtest.AssertBlankUserAgent(t, header)
				outboundtest.AssertNoRouterIdentity(t, header)
			}
		})
	}
}

func TestCommandCodeNoPlanPartialAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sub       string
		status    string
		plan      bool
		autoRenew *bool
	}{
		{"no plan", `{"success":true,"data":null}`, "ready", false, nil},
		{"partial", `{"success":false,"error":"synthetic-key-private-account"}`, "partial", false, nil},
		{"plan without renewal evidence", `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":1793102400000}}`, "ready", true, nil},
		{"plan ending at period end", `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":1793102400000,"cancelAtPeriodEnd":true}}`, "ready", true, ptr(false)},
		{"plan renewing", `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":1793102400000,"cancelAtPeriodEnd":false}}`, "ready", true, ptr(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, "https://api.commandcode.ai/provider/v1")
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/alpha/billing/subscriptions" {
					return reply(200, tc.sub), nil
				}
				if r.URL.Path != "/alpha/billing/credits" {
					t.Errorf("path %s", r.URL.Path)
				}
				return reply(200, `{"credits":{"monthlyCredits":0,"purchasedCredits":"4.5","freeCredits":null},"windowLimits":{"fiveHour":{"used":"0","cap":"10","exceeded":false,"resetAt":1793102400000},"weekly":{"cap":0}}}`), nil
			})
			r := s.Get(context.Background(), p, "r", false)
			if r.Status != tc.status || len(r.Balances) != 2 || r.Balances[0].Remaining == nil || *r.Balances[0].Remaining != 0 || r.Balances[1].Remaining == nil || *r.Balances[1].Remaining != 4.5 || len(r.Windows) != 2 || *r.Windows[0].Used != 0 || r.Windows[1].Used != nil || r.Windows[1].UsedPercent != nil {
				t.Fatalf("%+v", r)
			}
			switch {
			case !tc.plan:
				if r.Plan != nil {
					t.Fatalf("unexpected plan: %+v", r.Plan)
				}
			case r.Plan == nil || r.Plan.ID != "individual-test" || r.Plan.ResetsAt == nil:
				t.Fatalf("missing plan: %+v", r.Plan)
			case tc.autoRenew == nil:
				if r.Plan.AutoRenew != nil {
					t.Fatalf("auto_renew = %v, want unknown", *r.Plan.AutoRenew)
				}
			case r.Plan.AutoRenew == nil || *r.Plan.AutoRenew != *tc.autoRenew:
				t.Fatalf("auto_renew = %v, want %v", r.Plan.AutoRenew, *tc.autoRenew)
			}
			encoded, _ := json.Marshal(r)
			if strings.Contains(string(encoded), "synthetic-key") {
				t.Fatal("secret leak")
			}
		})
	}
}

func TestFailureSafetyAndStale(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		code                  int
		body, status, errcode string
	}{
		{"auth", 401, "synthetic-key", "auth_required", "auth_required"},
		{"entitlement", 403, "synthetic-key", "no_subscription", "no_subscription"},
		{"rate limit", 429, "synthetic-key", "stale", "rate_limited"},
		{"bad json", 200, `{"usage":{"rolling":{"percent":2,"percent":3}}}`, "stale", "invalid_response"},
		{"trailing", 200, goUsage + ` {}`, "stale", "invalid_response"},
		{"empty", 200, `{}`, "stale", "invalid_response"},
		{"oversized", 200, strings.Repeat("a", 128*1024+1), "stale", "response_too_large"},
		{"upstream", 500, "synthetic-key", "stale", "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, "https://opencode.ai/zen/go/v1")
			var calls atomic.Int32
			s := serviceWith(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return reply(200, goUsage), nil
				}
				return reply(tc.code, tc.body), nil
			})
			now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			first := s.Get(context.Background(), p, "r", false)
			now = now.Add(61 * time.Second)
			r := s.Get(context.Background(), p, "r", false)
			if r.Status != tc.status || r.ErrorCode != tc.errcode {
				t.Fatalf("%+v", r)
			}
			if tc.status == "stale" && (r.UpdatedAt == nil || !r.UpdatedAt.Equal(*first.UpdatedAt) || len(r.Windows) != 2) {
				t.Fatal("lost stale data")
			}
			if tc.status != "stale" && (r.UpdatedAt != nil || len(r.Windows) != 0) {
				t.Fatal("auth reused stale")
			}
			b, _ := json.Marshal(r)
			if strings.Contains(string(b), "synthetic-key") {
				t.Fatal("secret leak")
			}
		})
	}
}

func TestCoalescingCancellationDoesNotPoison(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		close(entered)
		select {
		case <-release:
			return reply(200, goUsage), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	a := make(chan Report, 1)
	b := make(chan Report, 1)
	go func() { a <- s.Get(ctx, p, "r", false) }()
	<-entered
	go func() { b <- s.Get(context.Background(), p, "r", false) }()
	cancel()
	if r := <-a; r.Status != "unavailable" || r.ErrorCode != "canceled" {
		t.Fatalf("%+v", r)
	}
	close(release)
	if r := <-b; r.Status != "ready" {
		t.Fatalf("%+v", r)
	}
	if r := s.Get(context.Background(), p, "r", false); r.Status != "ready" || calls.Load() != 1 {
		t.Fatal("poisoned cache")
	}
}

func TestNetworkErrorNeverExposed(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	s := serviceWith(func(*http.Request) (*http.Response, error) { return nil, errors.New("private-key-account") })
	r := s.Get(context.Background(), p, "r", false)
	b, _ := json.Marshal(r)
	if r.Status != "unavailable" || r.ErrorCode != "network_error" || strings.Contains(string(b), "private-key") {
		t.Fatalf("%s", b)
	}
}

func TestRedirectIsRejectedWithoutForwardingCredentials(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := reply(302, "private-account-key")
		resp.Header.Set("Location", "https://evil.example/collect")
		return resp, nil
	})
	r := s.Get(context.Background(), p, "r", false)
	if r.ErrorCode != "redirect_rejected" || calls.Load() != 1 {
		t.Fatalf("%+v calls=%d", r, calls.Load())
	}
}

func TestBoundedCacheAndFailedReadThrottle(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) { calls.Add(1); return reply(503, "private"), nil })
	for i := 0; i < maxEntries+20; i++ {
		p.ID = fmt.Sprintf("account-%d", i)
		s.Get(context.Background(), p, "r", false)
	}
	s.mu.Lock()
	size := len(s.entries)
	s.mu.Unlock()
	if size != maxEntries {
		t.Fatalf("cache size %d", size)
	}
	before := calls.Load()
	s.Get(context.Background(), p, "r", false)
	s.Get(context.Background(), p, "r", true)
	if calls.Load() != before {
		t.Fatal("failed reads bypassed cooldown")
	}
}

// TestCommandCodeKeepsTwoParallelRequestsPerAccount proves the new per-vendor
// gate counts one account query, not one HTTP request: CommandCode's two
// endpoints still run concurrently under the single send deadline.
func TestCommandCodeKeepsTwoParallelRequestsPerAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active, peak atomic.Int32
		var sent atomic.Int32
		s := serviceWith(func(r *http.Request) (*http.Response, error) {
			n := active.Add(1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			sent.Add(1)
			time.Sleep(500 * time.Millisecond)
			active.Add(-1)
			if r.URL.Path == "/alpha/billing/subscriptions" {
				return reply(200, `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":1793102400000}}`), nil
			}
			return reply(200, `{"credits":{"monthlyCredits":3},"windowLimits":{"fiveHour":{"used":"1","cap":"10","exceeded":false}}}`), nil
		})
		p := provider(t, "https://api.commandcode.ai/provider/v1")
		report := s.Get(context.Background(), p, "r", false)
		if report.Status != "ready" || sent.Load() != 2 || peak.Load() != 2 {
			t.Fatalf("report=%+v sent=%d peak=%d; each account query must issue both requests concurrently", report, sent.Load(), peak.Load())
		}
	})
}

func TestCommandCodeReadsInParallelWithOneDeadline(t *testing.T) {
	p := provider(t, "https://api.commandcode.ai/provider/v1")
	var started atomic.Int32
	bothStarted := make(chan struct{})
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > queryTimeout {
			t.Error("missing total timeout")
		}
		if started.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-time.After(time.Second):
			t.Error("serial query")
		}
		return nil, context.DeadlineExceeded
	})
	r := s.Get(context.Background(), p, "r", false)
	if r.Status != "unavailable" || r.ErrorCode != "timeout" {
		t.Fatalf("%+v", r)
	}
}

func TestMalformedWindowKeepsCredits(t *testing.T) {
	p := provider(t, "https://api.commandcode.ai/provider/v1")
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "subscriptions") {
			return reply(200, `{"data":null}`), nil
		}
		return reply(200, `{"credits":{"monthlyCredits":3},"windowLimits":{"fiveHour":{"used":"NaN","cap":10},"weekly":{"used":1,"cap":2}}}`), nil
	})
	r := s.Get(context.Background(), p, "r", false)
	if r.Status != "partial" || len(r.Balances) != 1 || len(r.Windows) != 1 || r.Windows[0].ID != "weekly" {
		t.Fatalf("%+v", r)
	}
}

func TestOpenCodeCredentialFileIsResolved(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"opencode-go":{"type":"api","key":"synthetic-file-key"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p.Credential = credentials.Ref{Kind: credentials.KindOpenCode, Path: path, ProviderID: "opencode-go"}
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer synthetic-file-key" {
			t.Error("wrong credential")
		}
		return reply(200, goUsage), nil
	})
	if r := s.Get(context.Background(), p, "r", false); r.Status != "ready" {
		t.Fatalf("%+v", r)
	}
}

func TestManagedCredentialRotationInvalidatesQuota(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	path := filepath.Join(t.TempDir(), "router.json")
	p.Credential = credentials.Ref{Kind: credentials.KindManagedLocal, Path: path, ProviderID: "managed-test"}
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) { calls.Add(1); return reply(200, goUsage), nil })
	for _, key := range []string{"synthetic-managed-one", "synthetic-managed-two"} {
		raw := fmt.Sprintf(`{"version":1,"models":[],"providers":[{"id":"managed-test","preset":"opencode-go","auth":{"type":"api","key":%q},"models":[]}],"links":[],"retired":{"providers":[]}}`, key)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if r := s.Get(context.Background(), p, "r", false); r.Status != "ready" {
			t.Fatalf("%+v", r)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("managed key reused prior cache")
	}
}

func TestRefreshCooldownAndExpiry(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) { calls.Add(1); return reply(200, goUsage), nil })
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.Get(context.Background(), p, "r", false)
	now = now.Add(4 * time.Second)
	s.Get(context.Background(), p, "r", true)
	if calls.Load() != 1 {
		t.Fatal("refresh ignored five second cooldown")
	}
	now = now.Add(time.Second)
	s.Get(context.Background(), p, "r", true)
	if calls.Load() != 2 {
		t.Fatal("refresh refused at five seconds")
	}
	now = now.Add(59 * time.Second)
	s.Get(context.Background(), p, "r", false)
	if calls.Load() != 2 {
		t.Fatal("cache expired early")
	}
	now = now.Add(time.Second)
	s.Get(context.Background(), p, "r", false)
	if calls.Load() != 3 {
		t.Fatal("cache failed to expire")
	}
}

func TestPercentBoundariesKeepValidValues(t *testing.T) {
	t.Run("OpenCode invalid percent", func(t *testing.T) {
		p := provider(t, "https://opencode.ai/zen/go/v1")
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			return reply(200, `{"usage":{"rolling":{"percent":101},"weekly":{"percent":50}}}`), nil
		})
		r := s.Get(context.Background(), p, "r", false)
		if r.Status != "partial" || r.ErrorCode != "invalid_response" || len(r.Windows) != 1 || r.Windows[0].ID != "weekly" {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("CommandCode exceeded cap", func(t *testing.T) {
		p := provider(t, "https://api.commandcode.ai/provider/v1")
		s := serviceWith(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "subscriptions") {
				return reply(200, `{"data":null}`), nil
			}
			return reply(200, `{"credits":{"monthlyCredits":0},"windowLimits":{"fiveHour":{"used":20,"cap":10,"exceeded":true}}}`), nil
		})
		r := s.Get(context.Background(), p, "r", false)
		if r.Status != "ready" || len(r.Windows) != 1 || *r.Windows[0].Used != 20 || *r.Windows[0].UsedPercent != 100 || *r.Windows[0].Remaining != 0 {
			t.Fatalf("%+v", r)
		}
	})
}

func TestCommandCodeNegativeCreditBalances(t *testing.T) {
	p := provider(t, "https://api.commandcode.ai/provider/v1")
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "subscriptions") {
			return reply(200, `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":"2026-11-15T00:00:00Z"}}`), nil
		}
		return reply(200, `{"credits":{"monthlyCredits":-2,"purchasedCredits":"-0.5","freeCredits":-1},"windowLimits":{"fiveHour":{"used":"1","cap":"10","exceeded":false}}}`), nil
	})
	report := s.Get(context.Background(), p, "r", false)
	if report.Status != "ready" || report.Plan == nil || len(report.Balances) != 3 || len(report.Windows) != 1 {
		t.Fatalf("%+v", report)
	}
	remaining := map[string]float64{}
	for _, balance := range report.Balances {
		if balance.Remaining == nil {
			t.Fatalf("balance %s = %+v, want a known zero projection", balance.ID, balance)
		}
		remaining[balance.ID] = *balance.Remaining
	}
	for _, id := range []string{"monthly", "purchased", "free"} {
		if value, ok := remaining[id]; !ok || value != 0 {
			t.Fatalf("balance %s = %v known=%v, want a known zero projection", id, value, ok)
		}
	}
	reset := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	got := ExhaustionOf(report, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	if got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
		t.Fatalf("exhaustion = %+v", got)
	}
}

func TestCommandCodeInvalidCreditBalancesStayUnknown(t *testing.T) {
	var report Report
	code := parseCredits([]byte(`{"credits":{"monthlyCredits":null,"purchasedCredits":"not-a-number","freeCredits":0}}`), &report)
	if code != "invalid_response" {
		t.Fatalf("code = %q", code)
	}
	if len(report.Balances) != 1 || report.Balances[0].ID != "free" || report.Balances[0].Remaining == nil || *report.Balances[0].Remaining != 0 {
		t.Fatalf("%+v", report.Balances)
	}
	// Only credit balances accept negatives; window numbers keep the strict
	// nonnegative contract.
	var windows Report
	code = parseCredits([]byte(`{"credits":{"monthlyCredits":0},"windowLimits":{"weekly":{"used":-1,"cap":10}}}`), &windows)
	if code != "invalid_response" || len(windows.Windows) != 0 || len(windows.Balances) != 1 {
		t.Fatalf("code=%q report=%+v", code, windows)
	}
}

func TestCommandCodeMarginPreservesSourceDecimals(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		used, cap string
		exhausted bool
	}{
		{"exactly one percent as numbers", "10.197", "10.3", true},
		{"exactly one percent as strings", `"10.197"`, `"10.3"`, true},
		{"just above one percent", "10.196", "10.3", false},
		// Exact source percent is 98.99999999999999 but the float projection
		// rounds to 99.0; only the exact source may decide the margin.
		{"float percent rounds up", `"67.4288009999999932571199"`, `"68.1099"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, "https://api.commandcode.ai/provider/v1")
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "subscriptions") {
					return reply(200, `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":"2026-11-15T00:00:00Z"}}`), nil
				}
				return reply(200, fmt.Sprintf(`{"credits":{"monthlyCredits":5,"purchasedCredits":0,"freeCredits":0},"windowLimits":{"weekly":{"used":%s,"cap":%s,"exceeded":false}}}`, tc.used, tc.cap)), nil
			})
			report := s.Get(context.Background(), p, "r", false)
			if report.Status != "ready" || len(report.Windows) != 1 || report.Windows[0].ID != "weekly" {
				t.Fatalf("%+v", report)
			}
			if got := ExhaustionOf(report, now); got != nil {
				t.Fatalf("strict badge = %+v", got)
			}
			got := ExhaustionOfWithMargin(report, now, 1)
			if !tc.exhausted {
				if got != nil {
					t.Fatalf("margin badge = %+v", got)
				}
				return
			}
			if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" || got.ResetsAt != nil {
				t.Fatalf("margin badge = %+v", got)
			}
		})
	}
}

func TestSubscriptionRejectionKeepsFreshCredits(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			p := provider(t, "https://api.commandcode.ai/provider/v1")
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "subscriptions") {
					return reply(status, "private-account"), nil
				}
				return reply(200, `{"credits":{"monthlyCredits":7}}`), nil
			})
			r := s.Get(context.Background(), p, "r", false)
			if r.Status != "partial" || len(r.Balances) != 1 || r.Balances[0].Remaining == nil || *r.Balances[0].Remaining != 7 || r.UpdatedAt == nil {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestCommandCodeCreditsForbiddenClearsPreviousAllowance(t *testing.T) {
	p := provider(t, "https://api.commandcode.ai/provider/v1")
	var phase atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "subscriptions") {
			return reply(200, `{"data":null}`), nil
		}
		if phase.Load() == 1 {
			return reply(403, "private-account-permission"), nil
		}
		if phase.Load() == 2 {
			return reply(503, "private-upstream-failure"), nil
		}
		return reply(200, `{"credits":{"monthlyCredits":7}}`), nil
	})
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	if r := s.Get(context.Background(), p, "r", false); r.Status != "ready" || len(r.Balances) != 1 {
		t.Fatalf("%+v", r)
	}
	phase.Store(1)
	now = now.Add(61 * time.Second)
	r := s.Get(context.Background(), p, "r", false)
	if r.Status != "auth_required" || r.ErrorCode != "auth_required" || r.UpdatedAt != nil || len(r.Balances) != 0 || len(r.Windows) != 0 || r.Plan != nil {
		t.Fatalf("%+v", r)
	}
	// A subsequent transient failure may not resurrect the pre-rejection data.
	phase.Store(2)
	now = now.Add(61 * time.Second)
	r = s.Get(context.Background(), p, "r", false)
	if r.Status != "unavailable" || r.ErrorCode != "upstream_error" || r.UpdatedAt != nil || len(r.Balances) != 0 {
		t.Fatalf("forbidden response retained prior allowance: %+v", r)
	}
}

func TestOutboundConcurrencyIsBounded(t *testing.T) {
	// Four vendors with single-request readers, two accounts each: the per-vendor
	// gate serializes each pair, while the shared four-provider budget still
	// allows four account reads.
	bases := []string{
		"https://opencode.ai/zen/go/v1",
		"https://api.cline.bot/api/v1",
		"https://zro.moonmath.ai/v1",
		"https://developer.amd.com.cn/radeon/api/v1",
	}
	replyFor := func(host string) *http.Response {
		switch host {
		case "opencode.ai":
			return reply(200, goUsage)
		case "api.cline.bot":
			return reply(200, `{"success":true,"data":{"limits":[{"type":"weekly","percentUsed":10},{"type":"monthly","percentUsed":5}]}}`)
		case "zro.moonmath.ai":
			return reply(200, `{"billing":{"currency":"USD","free":{"remainingPercent":50},"usagePacks":{"remaining":1}}}`)
		default:
			return reply(200, amdRadeonUsage)
		}
	}
	p := provider(t, bases[0])
	var active, maximum atomic.Int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		n := active.Add(1)
		for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		active.Add(-1)
		return replyFor(r.URL.Hostname()), nil
	})
	done := make(chan Report, 8)
	for i := 0; i < 8; i++ {
		p := p
		p.ID = fmt.Sprint(i)
		p.BaseURL = bases[i%len(bases)]
		go func() { done <- s.Get(context.Background(), p, "r", false) }()
	}
	for i := 0; i < 4; i++ {
		<-started
	}
	select {
	case <-started:
		t.Error("more than four provider reads overlapped")
	case <-time.After(25 * time.Millisecond):
	}
	if got := maximum.Load(); got != 4 {
		t.Fatalf("concurrent provider reads = %d, want 4", got)
	}
	close(release)
	for i := 0; i < 8; i++ {
		if r := <-done; r.Status != "ready" && r.ErrorCode != "queued" {
			t.Fatalf("%+v", r)
		}
	}
	if maximum.Load() > 4 {
		t.Fatalf("concurrent provider reads %d", maximum.Load())
	}
}
