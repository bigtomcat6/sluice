package quota

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/outbound/outboundtest"
)

const zroBase = "https://zro.moonmath.ai/v1"

const zroAccount = `{
	"key":{"id":"acct_private_1","alias":"secret-alias"},
	"billing":{
		"status":"active",
		"currency":"USD",
		"plan":{"id":"pro-monthly","name":"Pro","allowance":20,"used":5,"remaining":15},
		"usagePacks":{"total":10,"used":4,"remaining":6},
		"totalRemaining":21,
		"free":{"remainingPercent":40,"resetsAt":"2026-11-20T00:00:00Z"}
	},
	"activity30d":{"requests":99,"modelRequests":1,"toolCalls":1,"inputTokens":1,"outputTokens":1,"totalTokens":2,"cacheReadInputTokens":0,"spend":0}
}`

func TestZroReadsAccountQuota(t *testing.T) {
	p := provider(t, zroBase)
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != "https://zro.moonmath.ai/api/cli/status" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-key" || r.Header.Get("Accept") != "application/json" {
			t.Error("request headers")
		}
		outboundtest.AssertBlankUserAgent(t, r.Header)
		outboundtest.AssertNoRouterIdentity(t, r.Header)
		return reply(200, zroAccount), nil
	})
	report := s.Get(context.Background(), p, "r1", false)
	if report.Vendor != "zro" || report.Status != "ready" || report.ErrorCode != "" || report.UpdatedAt == nil {
		t.Fatalf("report = %+v", report)
	}
	if report.Plan == nil || report.Plan.ID != "pro-monthly" || report.Plan.ResetsAt != nil {
		t.Fatalf("plan = %+v", report.Plan)
	}
	if len(report.Windows) != 2 || len(report.Balances) != 1 {
		t.Fatalf("report = %+v", report)
	}
	free := report.Windows[0]
	if free.ID != "free" || free.Unit != "percent" || free.Limit == nil || *free.Limit != 100 ||
		free.Used == nil || *free.Used != 60 || free.Remaining == nil || *free.Remaining != 40 ||
		free.UsedPercent == nil || *free.UsedPercent != 60 || free.Limited != nil ||
		free.ResetsAt == nil || !free.ResetsAt.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("free = %+v", free)
	}
	plan := report.Windows[1]
	if plan.ID != "plan" || plan.Unit != "units" || plan.Used == nil || *plan.Used != 5 ||
		plan.Limit == nil || *plan.Limit != 20 || plan.Remaining == nil || *plan.Remaining != 15 ||
		plan.UsedPercent != nil || plan.Limited != nil || plan.ResetsAt != nil {
		t.Fatalf("plan window = %+v", plan)
	}
	purchased := report.Balances[0]
	if purchased.ID != "purchased" || purchased.Unit != "units" || purchased.Remaining == nil || *purchased.Remaining != 6 {
		t.Fatalf("purchased = %+v", purchased)
	}
	encoded, _ := json.Marshal(report)
	for _, private := range []string{"synthetic-key", "acct_private_1", "secret-alias", "totalRemaining", "activity30d", `"Pro"`} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("report leaked %q: %s", private, encoded)
		}
	}
}

func TestZroWire(t *testing.T) {
	fixed := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	p := provider(t, zroBase)
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, zroAccount), nil })
	s.now = func() time.Time { return fixed }
	raw, err := json.Marshal(s.Get(context.Background(), p, "r1", false))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"provider":"account-one","vendor":"zro","config_revision":"r1","status":"ready","checked_at":"2026-11-19T00:00:00Z","updated_at":"2026-11-19T00:00:00Z","plan":{"id":"pro-monthly","resets_at":null},"windows":[{"id":"free","unit":"percent","used":60,"limit":100,"remaining":40,"used_percent":60,"limited":null,"resets_at":"2026-11-20T00:00:00Z"},{"id":"plan","unit":"units","used":5,"limit":20,"remaining":15,"used_percent":null,"limited":null,"resets_at":null}],"balances":[{"id":"purchased","unit":"units","remaining":6}],"exhaustion":null}`
	if string(raw) != want {
		t.Fatalf("Zro wire changed:\n got %s\nwant %s", raw, want)
	}
}

func TestZroFreePercentUnknownAndZero(t *testing.T) {
	t.Run("explicit null keeps reset", func(t *testing.T) {
		body := `{"billing":{"currency":"USD","free":{"remainingPercent":null,"resetsAt":"2026-11-20T00:00:00Z"}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "ready" || report.Plan != nil || len(report.Windows) != 1 || len(report.Balances) != 0 {
			t.Fatalf("report = %+v", report)
		}
		free := report.Windows[0]
		if free.ID != "free" || free.Unit != "percent" || free.Limit == nil || *free.Limit != 100 ||
			free.Used != nil || free.Remaining != nil || free.UsedPercent != nil ||
			free.ResetsAt == nil || !free.ResetsAt.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("free = %+v", free)
		}
	})

	t.Run("missing percent stays unknown", func(t *testing.T) {
		body := `{"billing":{"free":{"resetsAt":"2026-11-20T00:00:00Z"}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("report = %+v", report)
		}
		free := report.Windows[0]
		if free.Remaining != nil || free.Used != nil || free.UsedPercent != nil || free.ResetsAt == nil {
			t.Fatalf("free = %+v", free)
		}
	})

	t.Run("zero is preserved", func(t *testing.T) {
		body := `{"billing":{"currency":"USD","free":{"remainingPercent":0,"resetsAt":"2026-11-20T00:00:00Z"}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("report = %+v", report)
		}
		free := report.Windows[0]
		if free.Remaining == nil || *free.Remaining != 0 || free.Used == nil || *free.Used != 100 ||
			free.UsedPercent == nil || *free.UsedPercent != 100 ||
			free.ResetsAt == nil || !free.ResetsAt.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("free = %+v", free)
		}
	})

	t.Run("empty free object is not zero allowance", func(t *testing.T) {
		body := `{"billing":{"currency":"USD","free":{}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "unavailable" || report.ErrorCode != "invalid_response" || len(report.Windows) != 0 {
			t.Fatalf("report = %+v", report)
		}
	})

	t.Run("invalid percent is not unknown", func(t *testing.T) {
		body := `{"billing":{"currency":"USD","free":{"remainingPercent":101,"resetsAt":"2026-11-20T00:00:00Z"}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "unavailable" || report.ErrorCode != "invalid_response" || len(report.Windows) != 0 {
			t.Fatalf("report = %+v", report)
		}
	})

	t.Run("invalid reset is reported but keeps percent", func(t *testing.T) {
		body := `{"billing":{"currency":"USD","free":{"remainingPercent":25,"resetsAt":"not-a-time"}}}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
		if report.Status != "partial" || report.ErrorCode != "invalid_response" || len(report.Windows) != 1 {
			t.Fatalf("report = %+v", report)
		}
		if report.Windows[0].ResetsAt != nil || report.Windows[0].Remaining == nil || *report.Windows[0].Remaining != 25 {
			t.Fatalf("free = %+v", report.Windows[0])
		}
	})
}

func TestZroPaidPlanAndPurchasedPack(t *testing.T) {
	body := `{"billing":{"currency":"usd","plan":{"id":"team-yearly","name":"Team","allowance":120,"used":30,"remaining":90},"usagePacks":{"total":20,"used":5,"remaining":15}}}`
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
	report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
	if report.Status != "ready" || report.Plan == nil || report.Plan.ID != "team-yearly" || report.Plan.ResetsAt != nil {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Windows) != 1 || len(report.Balances) != 1 {
		t.Fatalf("report = %+v", report)
	}
	plan := report.Windows[0]
	if plan.ID != "plan" || plan.Unit != "units" || plan.Limit == nil || *plan.Limit != 120 ||
		plan.Used == nil || *plan.Used != 30 || plan.Remaining == nil || *plan.Remaining != 90 || plan.UsedPercent != nil {
		t.Fatalf("plan window = %+v", plan)
	}
	purchased := report.Balances[0]
	if purchased.ID != "purchased" || purchased.Unit != "units" || purchased.Remaining == nil || *purchased.Remaining != 15 {
		t.Fatalf("purchased = %+v", purchased)
	}
}

func TestZroOmitsNonUSDAmounts(t *testing.T) {
	body := `{"billing":{"currency":"EUR","plan":{"id":"pro-monthly","allowance":20,"used":5,"remaining":15},"usagePacks":{"remaining":6},"free":{"remainingPercent":25,"resetsAt":"2026-11-20T00:00:00Z"}}}`
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
	report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
	if report.Status != "ready" || report.Plan == nil || report.Plan.ID != "pro-monthly" {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Windows) != 1 || report.Windows[0].ID != "free" || len(report.Balances) != 0 {
		t.Fatalf("non-USD amounts were mapped: %+v", report)
	}
}

func TestZroNonUSDPackOnlyReplacesOldUSDData(t *testing.T) {
	var step atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		switch step.Add(1) {
		case 1:
			return reply(200, `{"billing":{"currency":"USD","plan":{"id":"pro-monthly","allowance":20,"used":5,"remaining":15},"usagePacks":{"remaining":6}}}`), nil
		case 2:
			return reply(200, `{"billing":{"currency":"EUR","usagePacks":{"remaining":6}}}`), nil
		default:
			return reply(503, "private-account"), nil
		}
	})
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := provider(t, zroBase)

	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || first.Plan == nil || len(first.Windows) != 1 || len(first.Balances) != 1 || first.UpdatedAt == nil {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(61 * time.Second)
	foreign := s.Get(context.Background(), p, "r1", false)
	if foreign.Status != "unavailable" || foreign.ErrorCode != "unsupported_currency" ||
		foreign.Plan != nil || len(foreign.Windows) != 0 || len(foreign.Balances) != 0 || foreign.UpdatedAt != nil {
		t.Fatalf("non-USD answer revived old USD data: %+v", foreign)
	}
	now = now.Add(61 * time.Second)
	transient := s.Get(context.Background(), p, "r1", false)
	if transient.Status != "unavailable" || transient.ErrorCode != "upstream_error" ||
		transient.Plan != nil || len(transient.Windows) != 0 || len(transient.Balances) != 0 || transient.UpdatedAt != nil {
		t.Fatalf("transient failure revived replaced USD data: %+v", transient)
	}
}

// A non-USD amount only replaces earlier data when the currency itself is
// explicit. A malformed, missing or unlabeled currency stays a malformed
// response, so the existing stale projection is preserved.
func TestZroUnlabeledMoneyIsNotAuthoritative(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "missing currency", body: `{"billing":{"usagePacks":{"remaining":6}}}`},
		{name: "null currency", body: `{"billing":{"currency":null,"usagePacks":{"remaining":6}}}`},
		{name: "unknown code", body: `{"billing":{"currency":"EURO","usagePacks":{"remaining":6}}}`},
		{name: "numeric currency", body: `{"billing":{"currency":5,"usagePacks":{"remaining":6}}}`},
		{name: "string amount", body: `{"billing":{"currency":"EUR","usagePacks":{"remaining":"6"}}}`},
		{name: "null amount", body: `{"billing":{"currency":"EUR","usagePacks":{"remaining":null}}}`},
		{name: "no amount", body: `{"billing":{"currency":"EUR"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var step atomic.Int32
			s := serviceWith(func(*http.Request) (*http.Response, error) {
				if step.Add(1) == 1 {
					return reply(200, `{"billing":{"currency":"USD","usagePacks":{"remaining":6}}}`), nil
				}
				return reply(200, tc.body), nil
			})
			now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			p := provider(t, zroBase)
			first := s.Get(context.Background(), p, "r1", false)
			if first.Status != "ready" || len(first.Balances) != 1 || first.UpdatedAt == nil {
				t.Fatalf("initial = %+v", first)
			}
			now = now.Add(61 * time.Second)
			report := s.Get(context.Background(), p, "r1", false)
			if report.Status != "stale" || report.ErrorCode != "invalid_response" ||
				len(report.Balances) != 1 || report.UpdatedAt == nil || !report.UpdatedAt.Equal(*first.UpdatedAt) {
				t.Fatalf("non-authoritative answer dropped stale data: %+v", report)
			}
		})
	}
}

// A free percentage remains a usable observation next to omitted non-USD money.
func TestZroNonUSDMoneyKeepsFreeRow(t *testing.T) {
	body := `{"billing":{"currency":"EUR","usagePacks":{"remaining":6},"free":{"remainingPercent":25,"resetsAt":"2026-11-20T00:00:00Z"}}}`
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
	report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
	if report.Status != "ready" || report.Plan != nil || len(report.Windows) != 1 || report.Windows[0].ID != "free" || len(report.Balances) != 0 {
		t.Fatalf("non-USD money removed the free row or reported a balance: %+v", report)
	}
	if report.Windows[0].Remaining == nil || *report.Windows[0].Remaining != 25 || report.UpdatedAt == nil {
		t.Fatalf("free = %+v", report.Windows[0])
	}
}

func TestZroMalformedKeepsUsablePartials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		status   string
		code     string
		windows  int
		balances int
		planID   string
	}{
		{
			name:     "out of range free percent",
			body:     `{"billing":{"currency":"USD","free":{"remainingPercent":-1},"plan":{"id":"pro-monthly","allowance":20,"used":5,"remaining":15},"usagePacks":{"remaining":6}}}`,
			status:   "partial",
			code:     "invalid_response",
			windows:  1,
			balances: 1,
			planID:   "pro-monthly",
		},
		{
			name:     "missing plan amount",
			body:     `{"billing":{"currency":"USD","plan":{"id":"pro-monthly","allowance":20},"usagePacks":{"remaining":6}}}`,
			status:   "partial",
			code:     "invalid_response",
			balances: 1,
			planID:   "pro-monthly",
		},
		{
			name:    "string pack amount",
			body:    `{"billing":{"currency":"USD","plan":{"id":"pro-monthly","allowance":20,"used":5,"remaining":15},"usagePacks":{"remaining":"6"}}}`,
			status:  "partial",
			code:    "invalid_response",
			windows: 1,
			planID:  "pro-monthly",
		},
		{
			name:   "no usable rows",
			body:   `{"billing":{"currency":"USD","free":{"remainingPercent":101},"plan":null,"usagePacks":null}}`,
			status: "unavailable",
			code:   "invalid_response",
		},
		{
			name:   "missing billing",
			body:   `{}`,
			status: "unavailable",
			code:   "invalid_response",
		},
		{
			name:   "null billing",
			body:   `{"billing":null}`,
			status: "unavailable",
			code:   "invalid_response",
		},
		{
			name:   "duplicate billing key",
			body:   `{"billing":{"currency":"USD"},"billing":{"currency":"USD"}}`,
			status: "unavailable",
			code:   "invalid_response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, tc.body), nil })
			report := s.Get(context.Background(), provider(t, zroBase), "r1", false)
			if report.Status != tc.status || report.ErrorCode != tc.code {
				t.Fatalf("report = %+v", report)
			}
			if len(report.Windows) != tc.windows || len(report.Balances) != tc.balances {
				t.Fatalf("windows/balances = %+v", report)
			}
			if tc.planID == "" {
				if report.Plan != nil {
					t.Fatalf("unexpected plan = %+v", report.Plan)
				}
			} else if report.Plan == nil || report.Plan.ID != tc.planID || report.Plan.ResetsAt != nil {
				t.Fatalf("plan = %+v", report.Plan)
			}
		})
	}
}

func TestZroTransientFailureKeepsStaleAndCredentialRejectionClears(t *testing.T) {
	var step atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		switch step.Add(1) {
		case 1, 4:
			return reply(200, zroAccount), nil
		case 2:
			return reply(503, "private-account"), nil
		case 3:
			return reply(401, "private-account"), nil
		default:
			return reply(403, "private-account"), nil
		}
	})
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := provider(t, zroBase)

	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || len(first.Windows) != 2 || first.UpdatedAt == nil {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(61 * time.Second)
	stale := s.Get(context.Background(), p, "r1", false)
	if stale.Status != "stale" || stale.ErrorCode != "upstream_error" || len(stale.Windows) != 2 ||
		stale.UpdatedAt == nil || !stale.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("stale = %+v", stale)
	}
	now = now.Add(61 * time.Second)
	unauthorized := s.Get(context.Background(), p, "r1", false)
	if unauthorized.Status != "auth_required" || unauthorized.ErrorCode != "auth_required" ||
		len(unauthorized.Windows) != 0 || len(unauthorized.Balances) != 0 || unauthorized.Plan != nil || unauthorized.UpdatedAt != nil {
		t.Fatalf("401 retained data: %+v", unauthorized)
	}
	now = now.Add(61 * time.Second)
	if fresh := s.Get(context.Background(), p, "r1", false); fresh.Status != "ready" || len(fresh.Windows) != 2 {
		t.Fatalf("fresh success = %+v", fresh)
	}
	now = now.Add(61 * time.Second)
	forbidden := s.Get(context.Background(), p, "r1", false)
	if forbidden.Status != "auth_required" || forbidden.ErrorCode != "auth_required" ||
		len(forbidden.Windows) != 0 || len(forbidden.Balances) != 0 || forbidden.Plan != nil || forbidden.UpdatedAt != nil {
		t.Fatalf("403 retained data: %+v", forbidden)
	}
	encoded, _ := json.Marshal(forbidden)
	if strings.Contains(string(encoded), "private-account") {
		t.Fatal("error prose leaked")
	}
}

func TestZroBaseMatching(t *testing.T) {
	s := serviceWith(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected outbound"); return nil, nil })
	for _, base := range []string{
		"https://zro.moonmath.ai/api/cli/status",
		"https://zro.moonmath.ai/v2",
		"https://zro.moonmath.ai/v1/extra",
		"https://zro.moonmath.ai.evil/v1",
		"http://zro.moonmath.ai/v1",
		"https://zro.moonmath.ai:444/v1",
		"https://zro.moonmath.ai/v1?x=1",
		"https://zro.moonmath.ai@evil.example/v1",
	} {
		report := s.Get(context.Background(), provider(t, base), "r1", false)
		if report.Status != "unsupported" || report.Vendor != "" || len(report.Windows) != 0 || len(report.Balances) != 0 {
			t.Fatalf("%s: %+v", base, report)
		}
	}
}
