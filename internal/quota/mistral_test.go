package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/mistralkey"
	"sluice/internal/outbound"
	"sluice/internal/outbound/outboundtest"
)

const mistralBase = "https://api.mistral.ai/v1"

const (
	mistralWhoamiPath       = "console.mistral.ai/api/vibe/whoami"
	mistralBudgetPath       = "api.mistral.ai/v1/billing/budget"
	mistralSubscriptionPath = "api.mistral.ai/v1/billing/subscription"
)

type mistralResponse struct {
	status int
	body   string
}

// mistralFixture replies from a fixed host+path table and records every request.
type mistralFixture struct {
	mu      sync.Mutex
	seen    []string
	headers []http.Header
	replies map[string]mistralResponse
	calls   atomic.Int32
}

func (f *mistralFixture) roundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.seen = append(f.seen, r.URL.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
	f.headers = append(f.headers, r.Header.Clone())
	f.mu.Unlock()
	f.calls.Add(1)
	reply, ok := f.replies[r.URL.Host+r.URL.Path]
	if !ok {
		return nil, fmt.Errorf("unexpected Mistral request %s", r.URL.Host+r.URL.Path)
	}
	return replyHTTP(reply.status, reply.body), nil
}

func (f *mistralFixture) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

func (f *mistralFixture) recordedHeaders() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http.Header(nil), f.headers...)
}

func replyHTTP(status int, body string) *http.Response {
	return reply(status, body)
}

func mistralProvider(t *testing.T) configured.ProviderSpec {
	t.Helper()
	return provider(t, mistralBase)
}

func TestMistralChatBudgetAndPlan(t *testing.T) {
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath:       {status: 200, body: `{"plan_type":"CHAT","plan_name":"EDU"}`},
		mistralBudgetPath:       {status: 200, body: `{"vibe_budget":{"usage_percentage":42.5,"initial_budget":300.0,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z","payg_enabled":false},"api_budget":{"usage_percentage":3,"initial_budget":50,"currency":"USD"}}`},
		mistralSubscriptionPath: {status: 200, body: `{"plan_name":"EDU","payg_enabled":true,"vibe_payg_enabled":true,"enterprise":false}`},
	}}
	s := serviceWith(f.roundTrip)
	p := mistralProvider(t)
	report := s.Get(context.Background(), p, "r1", false)
	if report.Status != "ready" || report.UpdatedAt == nil || report.ErrorCode != "" {
		t.Fatalf("report = %+v", report)
	}
	if report.Plan == nil || report.Plan.ID != "Student" || report.Plan.ResetsAt != nil {
		t.Fatalf("plan = %+v", report.Plan)
	}
	if len(report.Balances) != 0 || len(report.Windows) != 2 {
		t.Fatalf("windows/balances = %+v/%+v", report.Windows, report.Balances)
	}
	w := report.Windows[0]
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if w.ID != "monthly-vibe" || w.Unit != "currency" || w.Currency != "EUR" || w.PaygEnabled == nil || *w.PaygEnabled ||
		w.Used == nil || *w.Used != 127.5 || w.Limit == nil || *w.Limit != 300 || w.Remaining == nil || *w.Remaining != 172.5 ||
		w.UsedPercent == nil || *w.UsedPercent != 42.5 || w.ResetsAt == nil || !w.ResetsAt.Equal(reset) || w.Limited != nil || w.Informational {
		t.Fatalf("window = %+v", w)
	}
	info := report.Windows[1]
	if info.ID != "monthly-studio" || !info.Informational || info.Unit != "currency" || info.Currency != "USD" ||
		info.Used == nil || *info.Used != 1.5 || info.Limit == nil || *info.Limit != 50 || info.Remaining == nil || *info.Remaining != 48.5 ||
		info.UsedPercent == nil || *info.UsedPercent != 3 || info.ResetsAt != nil || info.Limited != nil ||
		info.PaygEnabled == nil || !*info.PaygEnabled {
		t.Fatalf("informational window = %+v", info)
	}
	want := []string{
		mistralWhoamiPath + " Bearer synthetic-key",
		mistralBudgetPath + " Bearer synthetic-key",
		mistralSubscriptionPath + " Bearer synthetic-key",
	}
	if got := f.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %q, want %q", got, want)
	}
	for _, header := range f.recordedHeaders() {
		outboundtest.AssertBlankUserAgent(t, header)
		outboundtest.AssertNoRouterIdentity(t, header)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "synthetic-key") || strings.Contains(string(encoded), "enterprise") {
		t.Fatalf("report leaked private data: %s", encoded)
	}
	// The cached observation is a deep copy: mutating the caller's copy cannot
	// change the stored window or either optional PAYG flag.
	*w.PaygEnabled = true
	*report.Windows[1].PaygEnabled = false
	again := s.Get(context.Background(), p, "r1", true)
	if again.Windows[0].PaygEnabled == nil || *again.Windows[0].PaygEnabled ||
		again.Windows[1].PaygEnabled == nil || !*again.Windows[1].PaygEnabled || f.calls.Load() != 3 {
		t.Fatalf("cache/PAYG copy = %+v/%+v calls=%d", again.Windows[0], again.Windows[1], f.calls.Load())
	}
}

func TestMistralStudioBudgetAndPAYG(t *testing.T) {
	for _, tc := range []struct {
		name        string
		budget      string
		sub         mistralResponse
		wantUsed    float64
		wantLeft    float64
		wantPct     float64
		wantLimit   *bool
		wantPayg    *bool
		wantPlan    string
		wantWindows int
	}{
		{
			name:     "api budget and subscription payg",
			budget:   `{"vibe_budget":{"usage_percentage":1,"initial_budget":150,"currency":"EUR"},"api_budget":{"usage_percentage":20,"initial_budget":15,"currency":"USD"}}`,
			sub:      mistralResponse{status: 200, body: `{"plan_name":"INDIVIDUAL","payg_enabled":true,"vibe_payg_enabled":false}`},
			wantUsed: 3, wantLeft: 12, wantPct: 20, wantPlan: "Pro", wantPayg: ptr(true), wantWindows: 2,
		},
		{
			name:     "budget payg false wins over subscription",
			budget:   `{"api_budget":{"usage_percentage":120,"initial_budget":15,"currency":"USD","payg_enabled":false}}`,
			sub:      mistralResponse{status: 200, body: `{"plan_name":"TEAM","payg_enabled":true,"vibe_payg_enabled":true}`},
			wantUsed: 18, wantLeft: 0, wantPct: 100, wantPlan: "Team", wantPayg: ptr(false), wantLimit: ptr(true),
		},
		{
			name:     "payg true keeps overage unblocked",
			budget:   `{"api_budget":{"usage_percentage":120,"initial_budget":15,"payg_enabled":true}}`,
			sub:      mistralResponse{status: 200, body: `{"plan_name":"FREE","vibe_payg_enabled":false}`},
			wantUsed: 18, wantLeft: 0, wantPct: 100, wantPlan: "Free", wantPayg: ptr(true),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mistralFixture{replies: map[string]mistralResponse{
				mistralWhoamiPath:       {status: 200, body: `{"plan_type":"API"}`},
				mistralBudgetPath:       {status: 200, body: tc.budget},
				mistralSubscriptionPath: tc.sub,
			}}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			wantWindows := tc.wantWindows
			if wantWindows == 0 {
				wantWindows = 1
			}
			if report.Status != "ready" || len(report.Windows) != wantWindows || len(report.Balances) != 0 {
				t.Fatalf("report = %+v", report)
			}
			w := report.Windows[0]
			if w.ID != "monthly-studio" || w.Unit != "currency" || w.Used == nil || *w.Used != tc.wantUsed ||
				w.Remaining == nil || *w.Remaining != tc.wantLeft || w.UsedPercent == nil || *w.UsedPercent != tc.wantPct {
				t.Fatalf("window = %+v", w)
			}
			if tc.wantLimit == nil {
				if w.Limited != nil {
					t.Fatalf("limited = %v, want unknown", *w.Limited)
				}
			} else if w.Limited == nil || *w.Limited != *tc.wantLimit {
				t.Fatalf("limited = %v, want %v", w.Limited, *tc.wantLimit)
			}
			if tc.wantPayg == nil {
				if w.PaygEnabled != nil {
					t.Fatalf("payg = %v, want unknown", *w.PaygEnabled)
				}
			} else if w.PaygEnabled == nil || *w.PaygEnabled != *tc.wantPayg {
				t.Fatalf("payg = %v, want %v", w.PaygEnabled, *tc.wantPayg)
			}
			if tc.wantPlan == "" {
				if report.Plan != nil {
					t.Fatalf("plan = %+v, want omitted", report.Plan)
				}
			} else if report.Plan == nil || report.Plan.ID != tc.wantPlan {
				t.Fatalf("plan = %+v, want %q", report.Plan, tc.wantPlan)
			}
		})
	}
}

func TestMistralReadsBothMonthlyBudgets(t *testing.T) {
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, kind, budget, sub            string
		wantMain, wantInfo                 string
		wantMainPayg, wantInfoPayg         *bool
		wantMainUsed, wantInfoUsed         float64
		wantMainLeft, wantInfoLeft         float64
		wantMainPct, wantInfoPct           float64
		wantInfoCurrency, wantInfoResetsAt string
	}{
		{
			name: "chat key uses the subscription API field for the informational Studio budget", kind: "CHAT",
			budget:   `{"vibe_budget":{"usage_percentage":40,"initial_budget":100,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z"},"api_budget":{"usage_percentage":120,"initial_budget":50,"currency":"USD","reset_at":"2026-12-01T00:00:00Z","payg_enabled":false}}`,
			sub:      `{"payg_enabled":true,"vibe_payg_enabled":false}`,
			wantMain: "monthly-vibe", wantInfo: "monthly-studio",
			wantMainPayg: ptr(false), wantInfoPayg: ptr(false),
			wantMainUsed: 40, wantInfoUsed: 60, wantMainLeft: 60, wantInfoLeft: 0, wantMainPct: 40, wantInfoPct: 100,
			wantInfoCurrency: "USD", wantInfoResetsAt: "reset",
		},
		{
			name: "api key uses the subscription Vibe field for the informational Vibe budget", kind: "API",
			budget:   `{"vibe_budget":{"usage_percentage":120,"initial_budget":100,"currency":"EUR","payg_enabled":true},"api_budget":{"usage_percentage":40,"initial_budget":50,"currency":"USD"}}`,
			sub:      `{"payg_enabled":false,"vibe_payg_enabled":true}`,
			wantMain: "monthly-studio", wantInfo: "monthly-vibe",
			wantMainPayg: ptr(false), wantInfoPayg: ptr(true),
			wantMainUsed: 20, wantInfoUsed: 120, wantMainLeft: 30, wantInfoLeft: 0, wantMainPct: 40, wantInfoPct: 100,
			wantInfoCurrency: "EUR", wantInfoResetsAt: "",
		},
		{
			name: "the informational budget's own PAYG wins", kind: "CHAT",
			budget:   `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z","payg_enabled":true},"api_budget":{"usage_percentage":25,"initial_budget":80,"currency":"USD","payg_enabled":true}}`,
			sub:      `{"payg_enabled":false,"vibe_payg_enabled":false}`,
			wantMain: "monthly-vibe", wantInfo: "monthly-studio",
			wantMainPayg: ptr(true), wantInfoPayg: ptr(true),
			wantMainUsed: 10, wantInfoUsed: 20, wantMainLeft: 90, wantInfoLeft: 60, wantMainPct: 10, wantInfoPct: 25,
			wantInfoCurrency: "USD",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mistralFixture{replies: map[string]mistralResponse{
				mistralWhoamiPath:       {status: 200, body: `{"plan_type":"` + tc.kind + `"}`},
				mistralBudgetPath:       {status: 200, body: tc.budget},
				mistralSubscriptionPath: {status: 200, body: tc.sub},
			}}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			if report.Status != "ready" || report.ErrorCode != "" || len(report.Windows) != 2 {
				t.Fatalf("report = %+v", report)
			}
			main, info := report.Windows[0], report.Windows[1]
			if main.ID != tc.wantMain || main.Informational {
				t.Fatalf("main = %+v", main)
			}
			if info.ID != tc.wantInfo || !info.Informational {
				t.Fatalf("informational = %+v", info)
			}
			if main.Unit != "currency" || info.Unit != "currency" ||
				main.PaygEnabled == nil || *main.PaygEnabled != *tc.wantMainPayg ||
				info.PaygEnabled == nil || *info.PaygEnabled != *tc.wantInfoPayg {
				t.Fatalf("payg main=%v info=%v", main.PaygEnabled, info.PaygEnabled)
			}
			if main.Used == nil || *main.Used != tc.wantMainUsed || info.Used == nil || *info.Used != tc.wantInfoUsed ||
				main.Remaining == nil || *main.Remaining != tc.wantMainLeft || info.Remaining == nil || *info.Remaining != tc.wantInfoLeft ||
				main.UsedPercent == nil || *main.UsedPercent != tc.wantMainPct || info.UsedPercent == nil || *info.UsedPercent != tc.wantInfoPct {
				t.Fatalf("amounts main=%+v info=%+v", main, info)
			}
			if main.Limited != nil {
				t.Fatalf("main limited = %v, want unknown", *main.Limited)
			}
			if info.Limited != nil {
				t.Fatalf("informational limited = %v, want never set", *info.Limited)
			}
			if info.Currency != tc.wantInfoCurrency {
				t.Fatalf("informational currency = %q, want %q", info.Currency, tc.wantInfoCurrency)
			}
			if tc.wantInfoResetsAt == "" {
				if info.ResetsAt != nil {
					t.Fatalf("informational reset = %v, want omitted", *info.ResetsAt)
				}
			} else if info.ResetsAt == nil || !info.ResetsAt.Equal(reset) {
				t.Fatalf("informational reset = %v, want %v", info.ResetsAt, reset)
			}
			if main.ID == "monthly-vibe" && (main.Currency != "EUR" || main.ResetsAt == nil || !main.ResetsAt.Equal(reset)) {
				t.Fatalf("main currency/reset = %+v", main)
			}
			if main.ID == "monthly-studio" && main.Currency != "USD" {
				t.Fatalf("main currency = %q", main.Currency)
			}
		})
	}
}

func TestMistralUnusableOtherBudgetIsDroppedWithoutChangingStatus(t *testing.T) {
	const mainBudget = `"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false}`
	for _, tc := range []struct {
		name, other, sub, wantStatus, wantCode string
	}{
		{name: "missing", other: "", sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "null", other: `,"api_budget":null`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "zero", other: `,"api_budget":{"usage_percentage":0,"initial_budget":0}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "negative", other: `,"api_budget":{"usage_percentage":0,"initial_budget":-5}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "missing initial", other: `,"api_budget":{"usage_percentage":3}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "malformed percentage", other: `,"api_budget":{"usage_percentage":"3","initial_budget":50}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "malformed object", other: `,"api_budget":[]`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "malformed currency", other: `,"api_budget":{"usage_percentage":3,"initial_budget":50,"currency":"US"}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "malformed reset", other: `,"api_budget":{"usage_percentage":3,"initial_budget":50,"reset_at":"not-a-time"}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "malformed payg", other: `,"api_budget":{"usage_percentage":3,"initial_budget":50,"payg_enabled":"false"}`, sub: `{"plan_name":"EDU"}`, wantStatus: "ready"},
		{name: "subscription failure still partial", other: `,"api_budget":{"usage_percentage":"3","initial_budget":50}`, sub: ``, wantStatus: "partial", wantCode: "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := map[string]mistralResponse{
				mistralWhoamiPath: {status: 200, body: `{"plan_type":"CHAT"}`},
				mistralBudgetPath: {status: 200, body: `{` + mainBudget + tc.other + `}`},
			}
			if tc.sub == "" {
				replies[mistralSubscriptionPath] = mistralResponse{status: 503, body: `{"message":"private-vendor-prose"}`}
			} else {
				replies[mistralSubscriptionPath] = mistralResponse{status: 200, body: tc.sub}
			}
			f := &mistralFixture{replies: replies}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			if report.Status != tc.wantStatus || report.ErrorCode != tc.wantCode || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			w := report.Windows[0]
			if w.ID != "monthly-vibe" || w.Informational || w.UsedPercent == nil || *w.UsedPercent != 10 || w.PaygEnabled == nil || *w.PaygEnabled {
				t.Fatalf("main window = %+v", w)
			}
		})
	}
}

func TestMistralInformationalBudgetNeverLimitsOrExhausts(t *testing.T) {
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		mainPercent float64
		wantBadge   bool
	}{
		{name: "main still has allowance", mainPercent: 10},
		{name: "only the main window may badge", mainPercent: 100, wantBadge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mistralFixture{replies: map[string]mistralResponse{
				mistralWhoamiPath: {status: 200, body: `{"plan_type":"CHAT"}`},
				mistralBudgetPath: {status: 200, body: fmt.Sprintf(
					`{"vibe_budget":{"usage_percentage":%g,"initial_budget":100,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z","payg_enabled":false},"api_budget":{"usage_percentage":100,"initial_budget":50,"currency":"USD","payg_enabled":false}}`,
					tc.mainPercent)},
				mistralSubscriptionPath: {status: 200, body: `{"payg_enabled":false,"vibe_payg_enabled":false}`},
			}}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			if report.Status != "ready" || len(report.Windows) != 2 {
				t.Fatalf("report = %+v", report)
			}
			info := report.Windows[1]
			if !info.Informational || info.Limited != nil || info.PaygEnabled == nil || *info.PaygEnabled || info.UsedPercent == nil || *info.UsedPercent != 100 {
				t.Fatalf("informational = %+v", info)
			}
			exhaustion := ExhaustionOf(report, reset.Add(-time.Hour))
			if !tc.wantBadge {
				if exhaustion != nil {
					t.Fatalf("informational window raised a badge: %+v", exhaustion)
				}
				return
			}
			if exhaustion == nil || len(exhaustion.Windows) != 1 || exhaustion.Windows[0] != "monthly-vibe" {
				t.Fatalf("exhaustion = %+v", exhaustion)
			}
		})
	}
}

func TestMistralOverflowingInformationalBudgetIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name, kind, budget, wantMain string
	}{
		{
			name: "chat key", kind: "CHAT",
			budget:   `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false},"api_budget":{"usage_percentage":1e308,"initial_budget":1e308,"currency":"USD"}}`,
			wantMain: "monthly-vibe",
		},
		{
			name: "api key", kind: "API",
			budget:   `{"vibe_budget":{"usage_percentage":1e308,"initial_budget":1e308,"currency":"EUR"},"api_budget":{"usage_percentage":10,"initial_budget":100,"currency":"USD","payg_enabled":false}}`,
			wantMain: "monthly-studio",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mistralFixture{replies: map[string]mistralResponse{
				mistralWhoamiPath:       {status: 200, body: `{"plan_type":"` + tc.kind + `"}`},
				mistralBudgetPath:       {status: 200, body: tc.budget},
				mistralSubscriptionPath: {status: 200, body: `{"payg_enabled":true,"vibe_payg_enabled":true}`},
			}}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			if report.Status != "ready" || report.ErrorCode != "" || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			w := report.Windows[0]
			if w.ID != tc.wantMain || w.Informational || w.Used == nil || *w.Used != 10 ||
				w.Limit == nil || *w.Limit != 100 || w.Remaining == nil || *w.Remaining != 90 ||
				w.UsedPercent == nil || *w.UsedPercent != 10 {
				t.Fatalf("primary window = %+v", w)
			}
		})
	}
}

func TestMistralNoSubscriptionAndUnsupportedKind(t *testing.T) {
	for _, tc := range []struct {
		name       string
		whoami     mistralResponse
		budget     mistralResponse
		wantStatus string
		wantCode   string
		wantCalls  int
	}{
		{"unsupported kind", mistralResponse{status: 200, body: `{"plan_type":"MISTRAL_CODE"}`}, mistralResponse{status: 200, body: `{}`}, "no_subscription", "no_subscription", 1},
		{"null selected budget", mistralResponse{status: 200, body: `{"plan_type":"CHAT"}`}, mistralResponse{status: 200, body: `{"vibe_budget":null,"api_budget":{"usage_percentage":1,"initial_budget":50}}`}, "no_subscription", "no_subscription", 2},
		{"zero selected budget", mistralResponse{status: 200, body: `{"plan_type":"API"}`}, mistralResponse{status: 200, body: `{"vibe_budget":{"usage_percentage":1,"initial_budget":150},"api_budget":{"usage_percentage":0,"initial_budget":0}}`}, "no_subscription", "no_subscription", 2},
		{"missing kind", mistralResponse{status: 200, body: `{"plan_name":"EDU"}`}, mistralResponse{status: 200, body: `{}`}, "unavailable", "invalid_response", 1},
		{"blank kind", mistralResponse{status: 200, body: `{"plan_type":"  "}`}, mistralResponse{status: 200, body: `{}`}, "unavailable", "invalid_response", 1},
		{"malformed selected budget", mistralResponse{status: 200, body: `{"plan_type":"CHAT"}`}, mistralResponse{status: 200, body: `{"vibe_budget":{"usage_percentage":"42","initial_budget":300},"api_budget":{"usage_percentage":1,"initial_budget":50}}`}, "unavailable", "invalid_response", 2},
		{"budget rejected", mistralResponse{status: 200, body: `{"plan_type":"CHAT"}`}, mistralResponse{status: 401, body: `{"message":"private-vendor-prose"}`}, "auth_required", "auth_required", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mistralFixture{replies: map[string]mistralResponse{
				mistralWhoamiPath: tc.whoami,
				mistralBudgetPath: tc.budget,
			}}
			s := serviceWith(f.roundTrip)
			report := s.Get(context.Background(), mistralProvider(t), "r1", false)
			if report.Status != tc.wantStatus || report.ErrorCode != tc.wantCode || report.Plan != nil || len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
				t.Fatalf("report = %+v", report)
			}
			if got := f.calls.Load(); got != int32(tc.wantCalls) {
				t.Fatalf("calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestMistralMissingAndPartialUnknowns(t *testing.T) {
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath:       {status: 200, body: `{"plan_type":"chat"}`},
		mistralBudgetPath:       {status: 200, body: `{"vibe_budget":{"initial_budget":300}}`},
		mistralSubscriptionPath: {status: 200, body: `{}`},
	}}
	s := serviceWith(f.roundTrip)
	report := s.Get(context.Background(), mistralProvider(t), "r1", false)
	if report.Status != "ready" || report.Plan != nil || len(report.Windows) != 1 {
		t.Fatalf("report = %+v", report)
	}
	w := report.Windows[0]
	if w.Used != nil || w.Remaining != nil || w.UsedPercent != nil || w.Currency != "" || w.PaygEnabled != nil || w.ResetsAt != nil || w.Limited != nil {
		t.Fatalf("unknown fields invented: %+v", w)
	}
}

func TestMistralFailuresKeepFreshPartialOrClearOldData(t *testing.T) {
	var phase atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case mistralWhoamiPath:
			if phase.Load() == 3 {
				return replyHTTP(401, `{"message":"private-vendor-prose"}`), nil
			}
			return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
		case mistralBudgetPath:
			if phase.Load() >= 4 {
				return replyHTTP(503, `{"message":"private-vendor-prose"}`), nil
			}
			if phase.Load() == 0 {
				return replyHTTP(200, `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false}}`), nil
			}
			return replyHTTP(200, `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR"}}`), nil
		case mistralSubscriptionPath:
			switch phase.Load() {
			case 0:
				return replyHTTP(200, `{"plan_name":"EDU"}`), nil
			case 1:
				return replyHTTP(503, `{"message":"private-vendor-prose"}`), nil
			case 2:
				return replyHTTP(401, `{"message":"private-vendor-prose"}`), nil
			default:
				return replyHTTP(200, `{}`), nil
			}
		}
		return nil, fmt.Errorf("unexpected path")
	})
	now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := mistralProvider(t)

	ready := s.Get(context.Background(), p, "r1", false)
	if ready.Status != "ready" || ready.Plan == nil || ready.Plan.ID != "Student" || len(ready.Windows) != 1 {
		t.Fatalf("initial = %+v", ready)
	}
	phase.Store(1)
	now = now.Add(61 * time.Second)
	partial := s.Get(context.Background(), p, "r1", false)
	if partial.Status != "partial" || partial.ErrorCode != "upstream_error" || partial.Plan != nil || len(partial.Windows) != 1 || partial.UpdatedAt == nil {
		t.Fatalf("subscription failure = %+v", partial)
	}
	phase.Store(2)
	now = now.Add(61 * time.Second)
	rejected := s.Get(context.Background(), p, "r1", false)
	if rejected.Status != "partial" || rejected.ErrorCode != "auth_required" || rejected.Plan != nil || len(rejected.Windows) != 1 {
		t.Fatalf("subscription rejection = %+v", rejected)
	}
	phase.Store(3)
	now = now.Add(61 * time.Second)
	cleared := s.Get(context.Background(), p, "r1", false)
	if cleared.Status != "auth_required" || cleared.ErrorCode != "auth_required" || cleared.UpdatedAt != nil || len(cleared.Windows) != 0 || len(cleared.Balances) != 0 || cleared.Plan != nil {
		t.Fatalf("required rejection did not clear = %+v", cleared)
	}
	phase.Store(4)
	now = now.Add(61 * time.Second)
	transient := s.Get(context.Background(), p, "r1", false)
	if transient.Status != "unavailable" || transient.ErrorCode != "upstream_error" || len(transient.Windows) != 0 || transient.Plan != nil || transient.UpdatedAt != nil {
		t.Fatalf("old budget revived: %+v", transient)
	}
	phase.Store(5)
	now = now.Add(61 * time.Second)
	// A later transient failure still cannot revive the cleared budget.
	if retry := s.Get(context.Background(), p, "r1", false); retry.Status != "unavailable" || retry.ErrorCode != "upstream_error" || len(retry.Windows) != 0 || retry.Plan != nil {
		t.Fatalf("old budget revived again: %+v", retry)
	}
}

func TestMistralMissingCredentialInvalidatesCachedReport(t *testing.T) {
	const env = "TEST_MISTRAL_RESTORE_KEY"
	const key = "synthetic-mistral-one"
	t.Setenv(env, key)
	var phase, calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch r.URL.Host + r.URL.Path {
		case mistralWhoamiPath:
			return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
		case mistralBudgetPath:
			if phase.Load() == 1 {
				return replyHTTP(503, `{"message":"private-vendor-prose"}`), nil
			}
			percent := 10
			if phase.Load() == 2 {
				percent = 20
			}
			return replyHTTP(200, fmt.Sprintf(`{"vibe_budget":{"usage_percentage":%d,"initial_budget":100,"currency":"EUR","payg_enabled":false}}`, percent)), nil
		case mistralSubscriptionPath:
			return replyHTTP(200, `{}`), nil
		}
		return nil, fmt.Errorf("unexpected Mistral path")
	})
	now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := configured.ProviderSpec{ID: "account-one", BaseURL: mistralBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env}}

	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || len(first.Windows) != 1 || first.Windows[0].UsedPercent == nil || *first.Windows[0].UsedPercent != 10 {
		t.Fatalf("initial = %+v", first)
	}
	// The key disappears while the 60-second entry is still fresh. The missing
	// answer must not leave that ready snapshot reachable.
	now = now.Add(10 * time.Second)
	t.Setenv(env, "")
	missing := s.Get(context.Background(), p, "r1", false)
	if missing.Status != "auth_required" || missing.ErrorCode != "credential_unavailable" ||
		len(missing.Windows) != 0 || len(missing.Balances) != 0 || missing.Plan != nil || missing.UpdatedAt != nil {
		t.Fatalf("missing credential = %+v", missing)
	}
	before := calls.Load()

	// Restoring the same key must start a new read and report the fresh failure
	// with no old rows. A cache hit would be a silently outdated success.
	phase.Store(1)
	t.Setenv(env, key)
	now = now.Add(time.Second)
	restored := s.Get(context.Background(), p, "r1", false)
	if restored.Status != "unavailable" || restored.ErrorCode != "upstream_error" || len(restored.Windows) != 0 || restored.UpdatedAt != nil {
		t.Fatalf("restored transient read = %+v", restored)
	}
	if calls.Load() <= before {
		t.Fatalf("restored key reused cached data without a vendor send: calls=%d before=%d", calls.Load(), before)
	}

	// A later successful read recovers with the new vendor values.
	phase.Store(2)
	now = now.Add(61 * time.Second)
	recovered := s.Get(context.Background(), p, "r1", false)
	if recovered.Status != "ready" || len(recovered.Windows) != 1 || recovered.Windows[0].UsedPercent == nil || *recovered.Windows[0].UsedPercent != 20 {
		t.Fatalf("recovered = %+v", recovered)
	}
}

func TestMistralMissingCredentialDoesNotReviveStaleAfterExpiry(t *testing.T) {
	const env = "TEST_MISTRAL_STALE_KEY"
	const key = "synthetic-mistral-one"
	t.Setenv(env, key)
	var phase, calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch r.URL.Host + r.URL.Path {
		case mistralWhoamiPath:
			return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
		case mistralBudgetPath:
			if phase.Load() == 1 {
				return replyHTTP(503, `{"message":"private-vendor-prose"}`), nil
			}
			return replyHTTP(200, `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false}}`), nil
		case mistralSubscriptionPath:
			return replyHTTP(200, `{}`), nil
		}
		return nil, fmt.Errorf("unexpected Mistral path")
	})
	now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := configured.ProviderSpec{ID: "account-one", BaseURL: mistralBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env}}

	if first := s.Get(context.Background(), p, "r1", false); first.Status != "ready" || len(first.Windows) != 1 {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(10 * time.Second)
	t.Setenv(env, "")
	if missing := s.Get(context.Background(), p, "r1", false); missing.Status != "auth_required" || missing.ErrorCode != "credential_unavailable" {
		t.Fatalf("missing credential = %+v", missing)
	}
	t.Setenv(env, key)
	phase.Store(1)
	// Past the original entry's TTL, a failing read must not revive the
	// pre-missing snapshot as stale data.
	now = now.Add(51 * time.Second)
	after := s.Get(context.Background(), p, "r1", false)
	if after.Status != "unavailable" || after.ErrorCode != "upstream_error" || len(after.Windows) != 0 || after.UpdatedAt != nil {
		t.Fatalf("missing credential revived stale data: %+v", after)
	}
	if calls.Load() < 2 {
		t.Fatalf("restored key reused cached data without a vendor send: %d calls", calls.Load())
	}
}

func TestMistralOldCredentialFailureKeepsReplacementRead(t *testing.T) {
	for _, tc := range []struct {
		name, base, wantVendor, wantCode string
		managedKey, capturedKey          string
	}{
		{name: "missing key before AMD", base: amdRadeonBase, wantVendor: "amd-radeon-cloud", wantCode: "credential_unavailable"},
		{name: "missing key before newer Mistral", base: mistralBase, wantVendor: "mistral", wantCode: "credential_unavailable"},
		{name: "missing managed digest", base: amdRadeonBase, wantVendor: "amd-radeon-cloud", wantCode: "credential_unavailable", managedKey: "synthetic-old-key"},
		{name: "managed digest mismatch", base: amdRadeonBase, wantVendor: "amd-radeon-cloud", wantCode: "identity_mismatch", managedKey: "synthetic-old-key", capturedKey: "synthetic-replaced-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := provider(t, tc.base)
			path := t.TempDir() + "/router.json"
			old := amdBindingManagedSpec(path, fresh.ID, credentials.CredentialDigest(tc.capturedKey))
			old.BaseURL = mistralBase
			if tc.managedKey != "" {
				writeAMDBindingManaged(t, path, fresh.ID, tc.managedKey)
			}
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				start := sync.OnceFunc(func() { close(entered) })
				s := serviceWith(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer synthetic-key" {
						t.Error("unexpected send from old configuration")
						return nil, fmt.Errorf("unexpected credential")
					}
					start()
					<-release
					switch r.URL.Host + r.URL.Path {
					case "developer.amd.com.cn/radeon/api/v1/usage":
						return replyHTTP(200, amdRadeonUsage), nil
					case mistralWhoamiPath:
						return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
					case mistralBudgetPath:
						return replyHTTP(200, `{"vibe_budget":{"initial_budget":100}}`), nil
					case mistralSubscriptionPath:
						return replyHTTP(200, `{}`), nil
					}
					return nil, fmt.Errorf("unexpected quota endpoint %s", r.URL)
				})
				// Block the old file lookup before admitting the new configuration.
				for range cap(s.credentialSlots) {
					s.credentialSlots <- struct{}{}
				}
				ctx := context.Background()
				oldDone, freshDone := make(chan Report, 1), make(chan Report, 1)
				go func() { oldDone <- s.Get(ctx, old, "r1", false) }()
				synctest.Wait()
				go func() { freshDone <- s.Get(ctx, fresh, "r2", false) }()
				select {
				case <-entered:
				case report := <-freshDone:
					t.Fatalf("replacement did not start: %+v", report)
				}
				<-s.credentialSlots
				if report := <-oldDone; report.ErrorCode != tc.wantCode || len(report.Windows) != 0 {
					t.Fatalf("old configuration = %+v", report)
				}
				finish()
				report := <-freshDone
				if report.Status != "ready" || report.Vendor != tc.wantVendor || report.ConfigRevision != "r2" || len(report.Windows) != 1 {
					t.Fatalf("old failure detached replacement: %+v", report)
				}
				if cached := s.Get(ctx, fresh, "r2", false); cached.Status != "ready" || cached.ReadStart != report.ReadStart {
					t.Fatalf("replacement did not stay cached: %+v", cached)
				}
			})
		})
	}
}

func TestMistralDetachedCompletionIsFenced(t *testing.T) {
	const env = "TEST_MISTRAL_INFLIGHT_KEY"
	const key = "synthetic-mistral-one"
	t.Setenv(env, key)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		switch r.URL.Host + r.URL.Path {
		case mistralWhoamiPath:
			return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
		case mistralBudgetPath:
			return replyHTTP(200, `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false}}`), nil
		case mistralSubscriptionPath:
			return replyHTTP(200, `{}`), nil
		}
		return nil, fmt.Errorf("unexpected Mistral path")
	})
	p := configured.ProviderSpec{ID: "account-one", BaseURL: mistralBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env}}
	first := make(chan Report, 1)
	go func() { first <- s.Get(context.Background(), p, "r1", false) }()
	<-entered

	// The key disappears while the first send is on the wire. The admission
	// failure drops that entry and fences the completion it still owns.
	if err := os.Unsetenv(env); err != nil {
		t.Fatal(err)
	}
	blocked := s.Get(context.Background(), p, "r1", false)
	if blocked.Status != "auth_required" || blocked.ErrorCode != "credential_unavailable" || len(blocked.Windows) != 0 {
		t.Fatalf("missing credential with an in-flight read = %+v", blocked)
	}
	// Restore the same key before the send returns. The detached completion
	// must not be served as a current success to the caller attached to it.
	if err := os.Setenv(env, key); err != nil {
		t.Fatal(err)
	}
	close(release)
	fenced := <-first
	if fenced.Status != "unavailable" || fenced.ErrorCode != "busy" || len(fenced.Windows) != 0 || fenced.Balances == nil || fenced.Plan != nil {
		t.Fatalf("detached completion served = %+v", fenced)
	}

	// It also must not have repopulated the cache: the next read sends again.
	before := calls.Load()
	fresh := s.Get(context.Background(), p, "r1", false)
	if fresh.Status != "ready" || len(fresh.Windows) != 1 || calls.Load() <= before {
		t.Fatalf("fresh read = %+v calls=%d before=%d", fresh, calls.Load(), before)
	}
}

func TestMistralRotationDuringSendIsNotPublished(t *testing.T) {
	const env = "TEST_MISTRAL_ROTATE_KEY"
	const keyOne, keyTwo = "synthetic-mistral-one", "synthetic-mistral-two"
	t.Setenv(env, keyOne)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		switch r.URL.Host + r.URL.Path {
		case mistralWhoamiPath:
			return replyHTTP(200, `{"plan_type":"CHAT"}`), nil
		case mistralBudgetPath:
			return replyHTTP(200, `{"vibe_budget":{"usage_percentage":10,"initial_budget":100,"currency":"EUR","payg_enabled":false}}`), nil
		case mistralSubscriptionPath:
			return replyHTTP(200, `{}`), nil
		}
		return nil, fmt.Errorf("unexpected Mistral path")
	})
	now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := configured.ProviderSpec{ID: "account-one", BaseURL: mistralBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env}}
	done := make(chan Report, 1)
	go func() { done <- s.Get(context.Background(), p, "r1", false) }()
	<-entered
	t.Setenv(env, keyTwo)
	close(release)
	rotated := <-done
	if rotated.Status != "unavailable" || rotated.ErrorCode != "identity_mismatch" || len(rotated.Windows) != 0 || rotated.UpdatedAt != nil {
		t.Fatalf("rotation during send = %+v", rotated)
	}

	// Restoring the original key must not revive the successful payload fetched
	// before the rotation: the read is cached only as the fail-closed answer.
	t.Setenv(env, keyOne)
	before := calls.Load()
	restored := s.Get(context.Background(), p, "r1", false)
	if restored.Status != "unavailable" || restored.ErrorCode != "identity_mismatch" || len(restored.Windows) != 0 || calls.Load() != before {
		t.Fatalf("restored key revived pre-rotation data: %+v calls=%d before=%d", restored, calls.Load(), before)
	}

	// Once the fail-closed entry expires, a verified read is allowed again.
	now = now.Add(61 * time.Second)
	recovered := s.Get(context.Background(), p, "r1", false)
	if recovered.Status != "ready" || len(recovered.Windows) != 1 || calls.Load() != before+3 {
		t.Fatalf("recovery = %+v calls=%d", recovered, calls.Load())
	}
}

func TestMistralCredentialBoundaryAndRecognition(t *testing.T) {
	for _, base := range []string{"https://api.mistral.ai/v1", "https://api.mistral.ai/v1/", "https://API.MISTRAL.AI:443/v1"} {
		t.Run("recognized "+base, func(t *testing.T) {
			s := serviceWith(func(*http.Request) (*http.Response, error) {
				t.Fatal("credential resolution must not reach the vendor")
				return nil, nil
			})
			report := s.Get(context.Background(), configured.ProviderSpec{ID: "m", BaseURL: base}, "r1", false)
			if report.Vendor != "mistral" || report.Status != "auth_required" || report.ErrorCode != "credential_unavailable" {
				t.Fatalf("%s = %+v", base, report)
			}
		})
	}
	for _, base := range []string{
		"http://api.mistral.ai/v1", "https://api.mistral.ai:444/v1", "https://api.mistral.ai", "https://api.mistral.ai/v2",
		"https://api.mistral.ai/v1/models", "https://api.mistral.ai/v1?x=1", "https://api.mistral.ai/v1#x",
		"https://user@api.mistral.ai/v1", "https://api.mistral.ai.example/v1", "https://api.mistral.ai/v1/../v1",
	} {
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			t.Fatal("unsupported base reached the vendor")
			return nil, nil
		})
		report := s.Get(context.Background(), configured.ProviderSpec{ID: "m", BaseURL: base}, "r1", false)
		if report.Status != "unsupported" || report.Vendor != "" || len(report.Windows) != 0 || len(report.Balances) != 0 {
			t.Fatalf("%s = %+v", base, report)
		}
	}

	t.Run("managed digest missing", func(t *testing.T) {
		var calls atomic.Int32
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return replyHTTP(200, `{}`), nil
		})
		p := amdBindingManagedSpec(t.TempDir()+"/router.json", "managed-mistral", "")
		p.BaseURL = mistralBase
		report := s.Get(context.Background(), p, "r1", false)
		if report.Status != "auth_required" || report.ErrorCode != "credential_unavailable" || calls.Load() != 0 {
			t.Fatalf("report=%+v calls=%d", report, calls.Load())
		}
	})
	t.Run("managed digest mismatch", func(t *testing.T) {
		path := t.TempDir() + "/router.json"
		writeAMDBindingManaged(t, path, "managed-mistral", "synthetic-managed-two")
		var calls atomic.Int32
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return replyHTTP(200, `{}`), nil
		})
		p := amdBindingManagedSpec(path, "managed-mistral", credentials.CredentialDigest("synthetic-managed-one"))
		p.BaseURL = mistralBase
		report := s.Get(context.Background(), p, "r1", false)
		if report.Status != "unavailable" || report.ErrorCode != "identity_mismatch" || calls.Load() != 0 {
			t.Fatalf("report=%+v calls=%d", report, calls.Load())
		}
	})
}

func TestMistralScheduledFreezeReadStaysUnsupported(t *testing.T) {
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return replyHTTP(200, `{}`), nil
	})
	p := provider(t, mistralBase)
	report := s.Get(WithAwaitResult(context.Background()), p, "r1", true)
	if report.Status != "unsupported" || report.Vendor != "" || report.Plan != nil || len(report.Windows) != 0 || report.UpdatedAt != nil {
		t.Fatalf("scheduled read = %+v", report)
	}
	if calls.Load() != 0 {
		t.Fatalf("scheduled read reached the vendor %d times", calls.Load())
	}
	// A direct cache-identity request is held to the same pre-Mistral path.
	request := ReadRequest{
		Provider: "account-one", ConfigRevision: "r1", BaseURL: mistralBase, Vendor: "mistral",
		Read: func(context.Context) Report {
			calls.Add(1)
			return Report{Status: "ready", Windows: []Window{{ID: "monthly-vibe"}}}
		},
	}
	direct := s.GetPrepared(WithAwaitResult(context.Background()), request, true)
	if direct.Status != "unsupported" || direct.Vendor != "" || len(direct.Windows) != 0 || calls.Load() != 0 {
		t.Fatalf("direct scheduled read = %+v calls=%d", direct, calls.Load())
	}
}

func TestMistralExhaustionNeedsExplicitPAYGOFF(t *testing.T) {
	for _, tc := range []struct {
		name  string
		payg  *bool
		badge bool
	}{
		{name: "explicit false", payg: ptr(false), badge: true},
		{name: "explicit true", payg: ptr(true), badge: false},
		{name: "unknown", payg: nil, badge: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := Report{
				Vendor: "mistral",
				Status: "ready",
				Windows: []Window{{
					ID: "monthly-vibe", Unit: "currency", Used: ptr(120.0), Limit: ptr(100.0), Remaining: ptr(0.0),
					UsedPercent: ptr(100.0), PaygEnabled: copyPtr(tc.payg),
				}},
			}
			exhausted := ExhaustionOf(report, time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC))
			if got := exhausted != nil; got != tc.badge {
				t.Fatalf("badge = %v (%+v), want %v", got, exhausted, tc.badge)
			}
		})
	}
}

func TestMistralDirectTransportBypassesProxy(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	base := original.(*http.Transport).Clone()
	base.Proxy = http.ProxyFromEnvironment
	http.DefaultTransport = base

	s := newService(nil)
	normal, ok := outbound.Unwrap(s.client.Transport).(*http.Transport)
	if !ok || normal != base || normal.Proxy == nil {
		t.Fatalf("normal quota client changed the shared default transport: %#v", normal)
	}
	direct, ok := outbound.Unwrap(s.directClient.Transport).(*http.Transport)
	if !ok || direct == base || direct.Proxy != nil {
		t.Fatalf("direct quota client = %#v, want an independent transport with no proxy", direct)
	}
}

func TestMistralKeyKindUsesSharedDirectClient(t *testing.T) {
	const key = "synthetic-mistral-kind-key"
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath: {status: 200, body: `{"plan_type":" CHAT "}`},
	}}
	s := serviceWith(f.roundTrip)
	kind, err := s.MistralKeyKind(context.Background(), key)
	if err != nil || kind != mistralkey.Chat {
		t.Fatalf("kind=%q err=%v", kind, err)
	}
	want := []string{mistralWhoamiPath + " Bearer " + key}
	if got := f.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %q, want %q", got, want)
	}
	for _, header := range f.recordedHeaders() {
		outboundtest.AssertBlankUserAgent(t, header)
		outboundtest.AssertNoRouterIdentity(t, header)
	}
}

func TestMistralKeyKindFailureStaysContentFree(t *testing.T) {
	const key = "synthetic-mistral-kind-private-key"
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath: {status: http.StatusInternalServerError, body: `{"plan_type":"CHAT"}`},
	}}
	s := serviceWith(f.roundTrip)
	kind, err := s.MistralKeyKind(context.Background(), key)
	if err == nil || kind != "" {
		t.Fatalf("kind=%q err=%v", kind, err)
	}
	if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "CHAT") {
		t.Fatalf("lookup error leaked private content: %v", err)
	}
}

func TestMistralReadRegistersKeyKind(t *testing.T) {
	const key = "synthetic-mistral-registered-key"
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath:       {status: 200, body: `{"plan_type":"API"}`},
		mistralBudgetPath:       {status: 200, body: `{"api_budget":{"usage_percentage":1,"initial_budget":10,"currency":"USD"}}`},
		mistralSubscriptionPath: {status: 200, body: `{"plan_name":"FREE"}`},
	}}
	s := serviceWith(f.roundTrip)
	p := mistralProvider(t)
	p.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_MISTRAL_REGISTERED_KEY"}
	t.Setenv("QUOTA_MISTRAL_REGISTERED_KEY", key)
	if report := s.Get(context.Background(), p, "r1", false); report.Status != "ready" {
		t.Fatalf("report = %+v", report)
	}
	if got := mistralkey.Kind(key); got != mistralkey.API {
		t.Fatalf("registered kind = %q, want %q", got, mistralkey.API)
	}
}
