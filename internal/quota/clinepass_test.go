package quota

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/outbound/outboundtest"
)

const clinePassBase = "https://api.cline.bot/api/v1"

func TestClinePassReadsThreeWindows(t *testing.T) {
	p := provider(t, clinePassBase)
	body := `{"success":true,"data":{"limits":[
		{"type":"five_hour","percentUsed":12.5,"resetsAt":"2026-11-17T05:00:00Z"},
		{"type":"weekly","percentUsed":0,"resetsAt":"2026-11-20T00:00:00Z"},
		{"type":"monthly","percentUsed":120,"resetsAt":"2026-12-01T00:00:00.123Z"}
	]}}`
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.cline.bot/api/v1/users/me/plan/usage-limits" || r.URL.RawQuery != "" {
			t.Errorf("endpoint = %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-key" || r.Header.Get("Accept") != "application/json" {
			t.Error("request headers")
		}
		outboundtest.AssertBlankUserAgent(t, r.Header)
		outboundtest.AssertNoRouterIdentity(t, r.Header)
		return reply(200, body), nil
	})
	report := s.Get(context.Background(), p, "r1", false)
	if report.Vendor != "clinepass" || report.Status != "ready" || report.ErrorCode != "" {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Windows) != 3 || len(report.Balances) != 0 || report.Plan != nil {
		t.Fatalf("windows = %+v", report.Windows)
	}
	five, weekly, monthly := report.Windows[0], report.Windows[1], report.Windows[2]
	if five.ID != "rolling" || five.Unit != "percent" || *five.UsedPercent != 12.5 || *five.Remaining != 87.5 ||
		five.ResetsAt == nil || !five.ResetsAt.Equal(time.Date(2026, 11, 17, 5, 0, 0, 0, time.UTC)) {
		t.Fatalf("five hour = %+v", five)
	}
	if weekly.ID != "weekly" || *weekly.UsedPercent != 0 || *weekly.Remaining != 100 ||
		weekly.ResetsAt == nil || !weekly.ResetsAt.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("weekly = %+v", weekly)
	}
	// An out-of-range vendor percentage is clamped, never turned into a
	// fabricated zero or a rejected window.
	if monthly.ID != "monthly" || *monthly.UsedPercent != 100 || *monthly.Remaining != 0 ||
		monthly.ResetsAt == nil || !monthly.ResetsAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 123000000, time.UTC)) {
		t.Fatalf("monthly = %+v", monthly)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), "synthetic-key") {
		t.Fatal("secret leak")
	}
}

func TestClinePassBaseMatching(t *testing.T) {
	s := serviceWith(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected outbound"); return nil, nil })
	for _, base := range []string{
		"https://api.cline.bot/v1",
		"https://api.cline.bot/api/v2",
		"http://api.cline.bot/api/v1",
		"https://api.cline.bot.evil/api/v1",
		"https://api.cline.bot:444/api/v1",
		"https://api.cline.bot/api/v1?x=1",
	} {
		report := s.Get(context.Background(), provider(t, base), "r1", false)
		if report.Status != "unsupported" || report.Vendor != "" {
			t.Fatalf("%s: %+v", base, report)
		}
	}
}

func TestClinePassFailuresStayDistinct(t *testing.T) {
	network := func() (*http.Response, error) { return nil, errors.New("private-account-key") }
	for _, tc := range []struct {
		name    string
		respond func(*http.Request) (*http.Response, error)
		status  string
		code    string
	}{
		{"unauthorized", func(*http.Request) (*http.Response, error) { return reply(401, "private-account-key"), nil }, "auth_required", "auth_required"},
		{"forbidden", func(*http.Request) (*http.Response, error) { return reply(403, "private-account-key"), nil }, "auth_required", "auth_required"},
		{"no clinepass", func(*http.Request) (*http.Response, error) { return reply(404, "private-account-key"), nil }, "no_subscription", "no_subscription"},
		{"null data", func(*http.Request) (*http.Response, error) { return reply(200, `{"success":true,"data":null}`), nil }, "no_subscription", "no_subscription"},
		{"upstream", func(*http.Request) (*http.Response, error) { return reply(500, "private-account-key"), nil }, "unavailable", "upstream_error"},
		{"network", func(*http.Request) (*http.Response, error) { return network() }, "unavailable", "network_error"},
		{"truncated", func(*http.Request) (*http.Response, error) {
			return reply(200, `{"success":true,"data":{"limits":`), nil
		}, "unavailable", "invalid_response"},
		{"refused", func(*http.Request) (*http.Response, error) {
			return reply(200, `{"success":false,"data":{"limits":[{"type":"weekly","percentUsed":0}]}}`), nil
		}, "unavailable", "invalid_response"},
		{"missing limits", func(*http.Request) (*http.Response, error) { return reply(200, `{"success":true,"data":{}}`), nil }, "unavailable", "invalid_response"},
		{"null limits", func(*http.Request) (*http.Response, error) {
			return reply(200, `{"success":true,"data":{"limits":null}}`), nil
		}, "unavailable", "invalid_response"},
		{"unknown windows", func(*http.Request) (*http.Response, error) {
			return reply(200, `{"success":true,"data":{"limits":[{"type":"daily","percentUsed":50}]}}`), nil
		}, "unavailable", "invalid_response"},
		{"wrong percent type", func(*http.Request) (*http.Response, error) {
			return reply(200, `{"success":true,"data":{"limits":[{"type":"weekly","percentUsed":"50"}]}}`), nil
		}, "unavailable", "invalid_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serviceWith(tc.respond)
			report := s.Get(context.Background(), provider(t, clinePassBase), "r1", false)
			if report.Status != tc.status || report.ErrorCode != tc.code {
				t.Fatalf("report = %+v", report)
			}
			if len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
				t.Fatalf("failure surfaced as an allowance: %+v", report)
			}
			encoded, _ := json.Marshal(report)
			if strings.Contains(string(encoded), "private-account-key") {
				t.Fatal("secret leak")
			}
		})
	}
}

func TestClinePassPartialKeepsValidWindows(t *testing.T) {
	body := `{"success":true,"data":{"limits":[
		{"type":"five_hour","percentUsed":null,"resetsAt":"2026-11-17T05:00:00Z"},
		{"type":"weekly","percentUsed":40,"resetsAt":"not-a-time"},
		{"type":"monthly","percentUsed":5,"resetsAt":"2026-12-01T00:00:00Z"},
		{"type":"weekly","percentUsed":60,"resetsAt":null}
	]}}`
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
	report := s.Get(context.Background(), provider(t, clinePassBase), "r1", false)
	if report.Status != "partial" || report.ErrorCode != "invalid_response" {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Windows) != 2 || report.Windows[0].ID != "weekly" || *report.Windows[0].UsedPercent != 40 ||
		report.Windows[0].ResetsAt != nil || report.Windows[1].ID != "monthly" || *report.Windows[1].UsedPercent != 5 {
		t.Fatalf("windows = %+v", report.Windows)
	}
}

func TestClinePassTransientFailureKeepsStaleDataAndAuthClearsIt(t *testing.T) {
	var step atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		switch step.Add(1) {
		case 1:
			return reply(200, `{"success":true,"data":{"limits":[{"type":"five_hour","percentUsed":10,"resetsAt":"2026-11-17T05:00:00Z"},{"type":"weekly","percentUsed":20,"resetsAt":"2026-11-20T00:00:00Z"},{"type":"monthly","percentUsed":30,"resetsAt":"2026-12-01T00:00:00Z"}]}}`), nil
		case 2:
			return reply(503, "private-account-key"), nil
		default:
			return reply(401, "private-account-key"), nil
		}
	})
	now := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := provider(t, clinePassBase)
	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || len(first.Windows) != 3 || first.UpdatedAt == nil {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(61 * time.Second)
	stale := s.Get(context.Background(), p, "r1", false)
	if stale.Status != "stale" || stale.ErrorCode != "upstream_error" || len(stale.Windows) != 3 ||
		stale.UpdatedAt == nil || !stale.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("stale = %+v", stale)
	}
	now = now.Add(61 * time.Second)
	auth := s.Get(context.Background(), p, "r1", false)
	if auth.Status != "auth_required" || auth.ErrorCode != "auth_required" || len(auth.Windows) != 0 || auth.UpdatedAt != nil {
		t.Fatalf("auth = %+v", auth)
	}
}
