package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/outbound/outboundtest"
)

const amdRadeonBase = "https://developer.amd.com.cn/radeon/api/v1"

const amdRadeonUsage = `{
	"daily_cost_used_usd":1.25,
	"daily_cost_limit_usd":5,
	"daily_cost_remaining_usd":3.75,
	"daily_reset_at":"2026-11-21T00:00:00.123Z",
	"by_model":[
		{"model":"DeepSeek-V4-Flash","requests":0,"total_tokens":0,"cost":0},
		{"model":"GLM-5.3-Flash","requests":12,"total_tokens":3456,"cost":1.25}
	],
	"account":"private-account",
	"note":"private-vendor-prose"
}`

func TestAMDRadeonReadsDailyUsage(t *testing.T) {
	p := provider(t, amdRadeonBase)
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != "https://developer.amd.com.cn/radeon/api/v1/usage" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-key" || r.Header.Get("Accept") != "application/json" {
			t.Error("request headers")
		}
		outboundtest.AssertBlankUserAgent(t, r.Header)
		outboundtest.AssertNoRouterIdentity(t, r.Header)
		return reply(200, amdRadeonUsage), nil
	})
	report := s.Get(context.Background(), p, "r1", false)
	if report.Vendor != "amd-radeon-cloud" || report.Status != "ready" || report.ErrorCode != "" || report.UpdatedAt == nil {
		t.Fatalf("report = %+v", report)
	}
	if report.Plan != nil || len(report.Windows) != 1 || len(report.Balances) != 0 {
		t.Fatalf("report = %+v", report)
	}
	w := report.Windows[0]
	if w.ID != "daily" || w.Unit != "pts" || w.Used == nil || *w.Used != 1.25 ||
		w.Limit == nil || *w.Limit != 5 || w.Remaining == nil || *w.Remaining != 3.75 ||
		w.UsedPercent == nil || *w.UsedPercent != 25 || w.Limited == nil || *w.Limited {
		t.Fatalf("daily = %+v", w)
	}
	if w.ResetsAt == nil || !w.ResetsAt.Equal(time.Date(2026, 11, 21, 0, 0, 0, 123000000, time.UTC)) {
		t.Fatalf("reset = %v", w.ResetsAt)
	}
	if w.ByModel == nil || len(*w.ByModel) != 2 {
		t.Fatalf("by_model = %+v", w.ByModel)
	}
	first, second := (*w.ByModel)[0], (*w.ByModel)[1]
	if first.Model != "DeepSeek-V4-Flash" || first.Requests != 0 || first.TotalTokens != 0 || first.Cost != 0 {
		t.Fatalf("first model usage = %+v", first)
	}
	if second.Model != "GLM-5.3-Flash" || second.Requests != 12 || second.TotalTokens != 3456 || second.Cost != 1.25 {
		t.Fatalf("second model usage = %+v", second)
	}
	encoded, _ := json.Marshal(report)
	for _, private := range []string{"synthetic-key", "private-account", "private-vendor-prose"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("report leaked %q: %s", private, encoded)
		}
	}
	if !strings.Contains(string(encoded), `"by_model":[{"model":"DeepSeek-V4-Flash"`) {
		t.Fatalf("by_model missing from wire: %s", encoded)
	}
}

// AMD points are finite nonnegative vendor numbers, not JavaScript-safe integer
// counts; the GUI accepts the same range for this window. Model counts stay
// bounded to 2^53-1 and are covered in TestAMDRadeonByModelBounds.
func TestAMDRadeonPreservesFinitePointsBeyondSafeInteger(t *testing.T) {
	const huge = 9007199254740992.0 // 2^53
	body := `{"daily_cost_used_usd":9007199254740992,"daily_cost_limit_usd":18014398509481984,"daily_cost_remaining_usd":9007199254740992}`
	s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
	report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
	if report.Status != "ready" || len(report.Windows) != 1 {
		t.Fatalf("report = %+v", report)
	}
	w := report.Windows[0]
	if w.Used == nil || *w.Used != huge || w.Limit == nil || *w.Limit != 2*huge ||
		w.Remaining == nil || *w.Remaining != huge || w.UsedPercent == nil || *w.UsedPercent != 50 {
		t.Fatalf("daily = %+v", w)
	}
}

func TestAMDRadeonBaseMatching(t *testing.T) {
	for _, base := range []string{
		amdRadeonBase,
		"https://developer.amd.com.cn/radeon/v1",
		"https://developer.amd.com.cn/radeon/api/v1/",
		"https://developer.amd.com.cn/radeon/v1/",
		"https://developer.amd.com.cn:443/radeon/api/v1",
	} {
		t.Run(base, func(t *testing.T) {
			var calls atomic.Int32
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if r.URL.String() != "https://developer.amd.com.cn/radeon/api/v1/usage" {
					t.Errorf("endpoint = %s", r.URL)
				}
				return reply(200, amdRadeonUsage), nil
			})
			report := s.Get(context.Background(), provider(t, base), "r1", false)
			if report.Vendor != "amd-radeon-cloud" || report.Status != "ready" || calls.Load() != 1 {
				t.Fatalf("%s: %+v", base, report)
			}
		})
	}

	s := serviceWith(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected outbound"); return nil, nil })
	for _, base := range []string{
		"http://developer.amd.com.cn/radeon/api/v1",
		"https://developer.amd.com.cn/radeon",
		"https://developer.amd.com.cn/radeon/api/v2",
		"https://developer.amd.com.cn/radeon/api/v1/extra",
		"https://developer.amd.com.cn/radeon/api/v1/usage",
		"https://developer.amd.com.cn.evil/radeon/api/v1",
		"https://developer.amd.com.cn:444/radeon/api/v1",
		"https://developer.amd.com.cn/radeon/api/v1?x=1",
		"https://developer.amd.com.cn@evil.example/radeon/api/v1",
		"https://developer.amd.com.cn/Radeon/api/v1",
	} {
		report := s.Get(context.Background(), provider(t, base), "r1", false)
		if report.Status != "unsupported" || report.Vendor != "" || len(report.Windows) != 0 || len(report.Balances) != 0 {
			t.Fatalf("%s: %+v", base, report)
		}
	}
}

func TestAMDRadeonZeroUsageAndZeroCap(t *testing.T) {
	t.Run("zero usage is preserved", func(t *testing.T) {
		body := `{"daily_cost_used_usd":0,"daily_cost_limit_usd":10,"daily_cost_remaining_usd":10,"daily_reset_at":null}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
		if report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("report = %+v", report)
		}
		w := report.Windows[0]
		if w.Used == nil || *w.Used != 0 || w.Limit == nil || *w.Limit != 10 ||
			w.Remaining == nil || *w.Remaining != 10 || w.UsedPercent == nil || *w.UsedPercent != 0 ||
			w.Limited == nil || *w.Limited || w.ResetsAt != nil || w.ByModel != nil {
			t.Fatalf("daily = %+v", w)
		}
	})

	t.Run("zero cap suppresses limit state", func(t *testing.T) {
		body := `{"daily_cost_used_usd":0.5,"daily_cost_limit_usd":0,"daily_cost_remaining_usd":0,"by_model":[{"model":"m","requests":1,"total_tokens":2,"cost":0.5}]}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
		if report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("report = %+v", report)
		}
		w := report.Windows[0]
		if w.Used == nil || *w.Used != 0.5 || w.Limit != nil || w.Remaining != nil || w.UsedPercent != nil || w.Limited != nil {
			t.Fatalf("zero cap fabricated a limit state: %+v", w)
		}
		if w.ByModel == nil || len(*w.ByModel) != 1 {
			t.Fatalf("zero cap dropped by_model: %+v", w.ByModel)
		}
	})
}

func TestAMDRadeonReset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		field  string
		status string
		reset  *time.Time
	}{
		{name: "absent", field: ``, status: "ready"},
		{name: "null", field: `,"daily_reset_at":null`, status: "ready"},
		{name: "rfc3339", field: `,"daily_reset_at":"2026-11-21T08:00:00+08:00"`, status: "ready", reset: ptr(time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC))},
		{name: "malformed string", field: `,"daily_reset_at":"not-a-time"`, status: "partial"},
		{name: "numeric epoch", field: `,"daily_reset_at":1795248000`, status: "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4` + tc.field + `}`
			s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
			report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
			if report.Status != tc.status || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			if tc.status == "partial" && report.ErrorCode != "invalid_response" {
				t.Fatalf("report = %+v", report)
			}
			reset := report.Windows[0].ResetsAt
			if tc.reset == nil {
				if reset != nil {
					t.Fatalf("invented reset = %v", reset)
				}
			} else if reset == nil || !reset.Equal(*tc.reset) {
				t.Fatalf("reset = %v, want %v", reset, tc.reset)
			}
		})
	}
}

func TestAMDRadeonByModelBounds(t *testing.T) {
	validRow := func(model string) string {
		return fmt.Sprintf(`{"model":%q,"requests":0,"total_tokens":1,"cost":0}`, model)
	}
	t.Run("empty array preserved", func(t *testing.T) {
		body := `{"daily_cost_used_usd":0,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":5,"by_model":[]}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
		if report.Status != "ready" || report.Windows[0].ByModel == nil || len(*report.Windows[0].ByModel) != 0 {
			t.Fatalf("empty by_model = %+v", report)
		}
		encoded, _ := json.Marshal(report)
		if !strings.Contains(string(encoded), `"by_model":[]`) {
			t.Fatalf("empty by_model not preserved on the wire: %s", encoded)
		}
	})

	t.Run("absent and null are unknown", func(t *testing.T) {
		for _, body := range []string{
			`{"daily_cost_used_usd":0,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":5}`,
			`{"daily_cost_used_usd":0,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":5,"by_model":null}`,
		} {
			s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
			report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
			if report.Status != "ready" || report.Windows[0].ByModel != nil {
				t.Fatalf("by_model = %+v", report.Windows[0].ByModel)
			}
		}
	})

	t.Run("64 rows and 128 byte name accepted", func(t *testing.T) {
		rows := make([]string, 64)
		for i := range rows {
			model := fmt.Sprintf("model-%02d", i)
			if i == 0 {
				model = strings.Repeat("a", 128)
			}
			rows[i] = validRow(model)
		}
		body := `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4,"by_model":[` + strings.Join(rows, ",") + `]}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
		if report.Status != "ready" || report.Windows[0].ByModel == nil || len(*report.Windows[0].ByModel) != 64 {
			t.Fatalf("by_model = %+v status=%s", report.Windows[0].ByModel, report.Status)
		}
	})

	t.Run("malformed or oversized breakdown is omitted whole", func(t *testing.T) {
		tooMany := make([]string, 65)
		for i := range tooMany {
			tooMany[i] = validRow(fmt.Sprintf("m%d", i))
		}
		for _, tc := range []struct {
			name string
			rows string
		}{
			{name: "65 rows", rows: strings.Join(tooMany, ",")},
			{name: "blank model", rows: validRow("   ")},
			{name: "empty model", rows: validRow("")},
			{name: "129 byte model", rows: validRow(strings.Repeat("a", 129))},
			{name: "control character", rows: `{"model":"a\u0000b","requests":1,"total_tokens":2,"cost":0}`},
			{name: "null model", rows: `{"model":null,"requests":1,"total_tokens":2,"cost":0}`},
			{name: "negative requests", rows: `{"model":"m","requests":-1,"total_tokens":2,"cost":0}`},
			{name: "fractional requests", rows: `{"model":"m","requests":1.5,"total_tokens":2,"cost":0}`},
			{name: "unsafe requests", rows: `{"model":"m","requests":9007199254740992,"total_tokens":2,"cost":0}`},
			{name: "missing total tokens", rows: `{"model":"m","requests":1,"cost":0}`},
			{name: "string total tokens", rows: `{"model":"m","requests":1,"total_tokens":"2","cost":0}`},
			{name: "negative cost", rows: `{"model":"m","requests":1,"total_tokens":2,"cost":-0.01}`},
			{name: "string cost", rows: `{"model":"m","requests":1,"total_tokens":2,"cost":"0.01"}`},
			{name: "null cost", rows: `{"model":"m","requests":1,"total_tokens":2,"cost":null}`},
			{name: "row is null", rows: `null`},
			{name: "row is array", rows: `[]`},
			{name: "valid row then invalid row", rows: validRow("ok") + `,{"model":"m","requests":-1,"total_tokens":2,"cost":0}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4,"by_model":[` + tc.rows + `]}`
				s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
				report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
				if report.Status != "partial" || report.ErrorCode != "invalid_response" || len(report.Windows) != 1 {
					t.Fatalf("report = %+v", report)
				}
				w := report.Windows[0]
				if w.ByModel != nil {
					t.Fatalf("partial breakdown surfaced: %+v", *w.ByModel)
				}
				if w.Used == nil || *w.Used != 1 || w.Limit == nil || *w.Limit != 5 {
					t.Fatalf("daily data lost with by_model: %+v", w)
				}
			})
		}
	})

	t.Run("maximum safe counts accepted", func(t *testing.T) {
		rows := `{"model":"m","requests":9007199254740991,"total_tokens":9007199254740991,"cost":0}`
		body := `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4,"by_model":[` + rows + `]}`
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
		if report.Status != "ready" || report.Windows[0].ByModel == nil {
			t.Fatalf("report = %+v", report)
		}
		row := (*report.Windows[0].ByModel)[0]
		if row.Requests != 9007199254740991 || row.TotalTokens != 9007199254740991 {
			t.Fatalf("row = %+v", row)
		}
	})
}

func TestAMDRadeonRequiresNumericTriplet(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{name: "missing used", body: `{"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4}`},
		{name: "null limit", body: `{"daily_cost_used_usd":1,"daily_cost_limit_usd":null,"daily_cost_remaining_usd":4}`},
		{name: "missing remaining", body: `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5}`},
		{name: "negative used", body: `{"daily_cost_used_usd":-1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4}`},
		{name: "string used", body: `{"daily_cost_used_usd":"1","daily_cost_limit_usd":5,"daily_cost_remaining_usd":4}`},
		{name: "string limit", body: `{"daily_cost_used_usd":1,"daily_cost_limit_usd":"5","daily_cost_remaining_usd":4}`},
		{name: "object remaining", body: `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":{}}`},
		{name: "array root", body: `[]`},
		{name: "null root", body: `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, tc.body), nil })
			report := s.Get(context.Background(), provider(t, amdRadeonBase), "r1", false)
			if report.Status != "unavailable" || report.ErrorCode != "invalid_response" ||
				len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
				t.Fatalf("report = %+v", report)
			}
		})
	}
}

func TestAMDRadeonCacheAndAuth(t *testing.T) {
	var step atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		switch step.Add(1) {
		case 1, 5:
			return reply(200, amdRadeonUsage), nil
		case 2:
			return reply(503, "private-account-key"), nil
		case 3:
			return reply(401, "private-account-key"), nil
		case 4:
			return reply(503, "private-account-key"), nil
		default:
			return reply(403, "private-account-key"), nil
		}
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := provider(t, amdRadeonBase)

	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || len(first.Windows) != 1 || first.Windows[0].ByModel == nil || first.UpdatedAt == nil {
		t.Fatalf("initial = %+v", first)
	}
	(*first.Windows[0].ByModel)[0].Model = "mutated" // ignored by the cache, checked below
	first.Windows[0].ByModel = nil
	first.Windows[0].Used = nil

	cached := s.Get(context.Background(), p, "r1", false)
	if step.Load() != 1 || cached.Windows[0].ByModel == nil ||
		(*cached.Windows[0].ByModel)[0].Model != "DeepSeek-V4-Flash" || cached.Windows[0].Used == nil {
		t.Fatalf("cache/clone = %+v", cached)
	}

	now = now.Add(61 * time.Second)
	stale := s.Get(context.Background(), p, "r1", false)
	if stale.Status != "stale" || stale.ErrorCode != "upstream_error" || len(stale.Windows) != 1 ||
		stale.Windows[0].ByModel == nil || stale.UpdatedAt == nil || !stale.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("stale = %+v", stale)
	}

	now = now.Add(61 * time.Second)
	auth := s.Get(context.Background(), p, "r1", false)
	if auth.Status != "auth_required" || auth.ErrorCode != "auth_required" ||
		len(auth.Windows) != 0 || len(auth.Balances) != 0 || auth.UpdatedAt != nil {
		t.Fatalf("auth = %+v", auth)
	}

	now = now.Add(61 * time.Second)
	afterAuth := s.Get(context.Background(), p, "r1", false)
	if afterAuth.Status != "unavailable" || afterAuth.ErrorCode != "upstream_error" ||
		len(afterAuth.Windows) != 0 || afterAuth.UpdatedAt != nil {
		t.Fatalf("transient failure revived rejected data: %+v", afterAuth)
	}

	now = now.Add(61 * time.Second)
	fresh := s.Get(context.Background(), p, "r1", false)
	if fresh.Status != "ready" || len(fresh.Windows) != 1 || fresh.Windows[0].ByModel == nil {
		t.Fatalf("fresh = %+v", fresh)
	}

	now = now.Add(61 * time.Second)
	forbidden := s.Get(context.Background(), p, "r1", false)
	if forbidden.Status != "auth_required" || forbidden.ErrorCode != "auth_required" ||
		len(forbidden.Windows) != 0 || forbidden.UpdatedAt != nil {
		t.Fatalf("403 retained data: %+v", forbidden)
	}
	encoded, _ := json.Marshal(forbidden)
	if strings.Contains(string(encoded), "private-account-key") {
		t.Fatal("vendor prose leaked")
	}
}

func TestAMDRadeonMissingCredentialHasNoData(t *testing.T) {
	p := configured.ProviderSpec{
		ID:         "account-one",
		BaseURL:    amdRadeonBase,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_AMD_MISSING_KEY"},
	}
	t.Setenv("QUOTA_AMD_MISSING_KEY", "")
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected outbound with no credential")
		return nil, nil
	})
	report := s.Get(context.Background(), p, "r1", false)
	if report.Vendor != "amd-radeon-cloud" || report.Status != "auth_required" || report.ErrorCode != "credential_unavailable" ||
		len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
		t.Fatalf("report = %+v", report)
	}
}

func TestAMDRadeonMissingCredentialClearsCachedData(t *testing.T) {
	p := provider(t, amdRadeonBase)
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return reply(200, amdRadeonUsage), nil
		}
		return reply(503, "private-vendor-prose"), nil
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	if first := s.Get(context.Background(), p, "r1", false); first.Status != "ready" || len(first.Windows) != 1 {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(61 * time.Second)
	t.Setenv("QUOTA_TEST_KEY", "")
	missing := s.Get(context.Background(), p, "r1", false)
	if missing.Status != "auth_required" || missing.ErrorCode != "credential_unavailable" ||
		len(missing.Windows) != 0 || missing.UpdatedAt != nil {
		t.Fatalf("missing credential = %+v", missing)
	}

	now = now.Add(time.Second)
	t.Setenv("QUOTA_TEST_KEY", "synthetic-key")
	after := s.Get(context.Background(), p, "r1", false)
	if after.Status != "unavailable" || after.ErrorCode != "upstream_error" ||
		len(after.Windows) != 0 || after.UpdatedAt != nil {
		t.Fatalf("missing credential revived cached data: %+v", after)
	}
	if calls.Load() != 2 {
		t.Fatalf("outbound calls = %d, want 2", calls.Load())
	}
}

func amdRadeonLocalLimitUsage(used, remaining string) string {
	return fmt.Sprintf(`{"daily_cost_used_usd":%s,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":%s,"daily_reset_at":"2026-11-21T00:00:00Z","by_model":[{"model":"m","requests":2,"total_tokens":30,"cost":0.25}]}`, used, remaining)
}

func TestAMDRadeonLocalDailyPtsLimit(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		used                       float64
		remaining                  string
		cap                        int
		wantRemaining, wantPercent float64
	}{
		{name: "fractional used", used: 0.25, remaining: "4.75", cap: 1, wantRemaining: 0.75, wantPercent: 25},
		{name: "zero used", used: 0, remaining: "5", cap: 1, wantRemaining: 1, wantPercent: 0},
		{name: "exceeded", used: 2.5, remaining: "2.5", cap: 1, wantRemaining: 0, wantPercent: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, amdRadeonBase)
			p.AmdDailyPtsLimit = tc.cap
			s := serviceWith(func(*http.Request) (*http.Response, error) {
				return reply(200, amdRadeonLocalLimitUsage(fmt.Sprintf("%v", tc.used), tc.remaining)), nil
			})
			report := s.Get(context.Background(), p, "r1", false)
			if report.Status != "ready" || report.ErrorCode != "" || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			w := report.Windows[0]
			if w.Used == nil || *w.Used != tc.used || w.Limit == nil || *w.Limit != float64(tc.cap) ||
				w.Remaining == nil || *w.Remaining != tc.wantRemaining ||
				w.UsedPercent == nil || *w.UsedPercent != tc.wantPercent ||
				w.LimitSource != "local" || w.Limited != nil {
				t.Fatalf("daily = %+v", w)
			}
			// Projection keeps vendor facts and the status untouched.
			if w.ResetsAt == nil || !w.ResetsAt.Equal(time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)) ||
				w.ByModel == nil || len(*w.ByModel) != 1 || (*w.ByModel)[0].Model != "m" {
				t.Fatalf("projection lost vendor facts: %+v", w)
			}
			encoded, _ := json.Marshal(report)
			if !strings.Contains(string(encoded), `"limit_source":"local"`) {
				t.Fatalf("local source missing from wire: %s", encoded)
			}
		})
	}
}

// A manual display cap replaces the window's limit and remainder for the GUI,
// but it must not erase the vendor's own exhaustion. The badge and the account
// freeze read that projection, so a local 0 stays local-only while a genuine
// vendor stop still raises it.
func TestAMDRadeonLocalCapKeepsVendorExhaustion(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, used, remaining string
		cap                   int
		wantLocalRemaining    float64
		wantVendorExhausted   bool
	}{
		{name: "vendor limit reached", used: "5", remaining: "0", cap: 10, wantLocalRemaining: 5, wantVendorExhausted: true},
		{name: "vendor remaining zero before limit", used: "1", remaining: "0", cap: 10, wantLocalRemaining: 9, wantVendorExhausted: true},
		{name: "local cap reached only", used: "2.5", remaining: "2.5", cap: 1, wantLocalRemaining: 0, wantVendorExhausted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider(t, amdRadeonBase)
			p.AmdDailyPtsLimit = tc.cap
			s := serviceWith(func(*http.Request) (*http.Response, error) {
				return reply(200, amdRadeonLocalLimitUsage(tc.used, tc.remaining)), nil
			})
			report := s.Get(context.Background(), p, "r1", false)
			if report.Status != "ready" || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			w := report.Windows[0]
			if w.LimitSource != "local" || w.Limited != nil || w.Limit == nil || *w.Limit != float64(tc.cap) ||
				w.Remaining == nil || *w.Remaining != tc.wantLocalRemaining {
				t.Fatalf("local projection = %+v", w)
			}
			badge := ExhaustionOf(report, now)
			if tc.wantVendorExhausted {
				if badge == nil || len(badge.Windows) != 1 || badge.Windows[0] != "daily" || badge.ResetsAt == nil {
					t.Fatalf("vendor exhaustion was erased by the local cap: %+v", badge)
				}
			} else if badge != nil {
				t.Fatalf("local cap raised an exhaustion badge: %+v", badge)
			}
		})
	}

	// A vendor stop whose reset already passed must not survive a later read.
	p := provider(t, amdRadeonBase)
	p.AmdDailyPtsLimit = 10
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		return reply(200, amdRadeonLocalLimitUsage("5", "0")), nil
	})
	report := s.Get(context.Background(), p, "r1", false)
	if badge := ExhaustionOf(report, time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)); badge != nil {
		t.Fatalf("stale vendor exhaustion survived its reset: %+v", badge)
	}
}

func TestAMDRadeonLocalDailyPtsLimitCacheReuse(t *testing.T) {
	p := provider(t, amdRadeonBase)
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, amdRadeonLocalLimitUsage("0.25", "4.75")), nil
	})

	// No saved cap leaves the vendor window exactly as reported.
	p.AmdDailyPtsLimit = 0
	missing := s.Get(context.Background(), p, "r1", false)
	if calls.Load() != 1 || missing.Windows[0].LimitSource != "" || missing.Windows[0].Limit == nil || *missing.Windows[0].Limit != 5 ||
		missing.Windows[0].Remaining == nil || *missing.Windows[0].Remaining != 4.75 ||
		missing.Windows[0].UsedPercent == nil || *missing.Windows[0].UsedPercent != 5 || missing.Windows[0].Limited == nil || *missing.Windows[0].Limited {
		t.Fatalf("missing cap changed the report: %+v", missing)
	}

	// A later cap change projects the cached vendor snapshot without a new read.
	p.AmdDailyPtsLimit = 2
	two := s.Get(context.Background(), p, "r1", false)
	if calls.Load() != 1 || two.Windows[0].Limit == nil || *two.Windows[0].Limit != 2 ||
		two.Windows[0].Remaining == nil || *two.Windows[0].Remaining != 1.75 ||
		two.Windows[0].UsedPercent == nil || *two.Windows[0].UsedPercent != 12.5 ||
		two.Windows[0].LimitSource != "local" || two.Windows[0].Limited != nil {
		t.Fatalf("cached local cap = %+v, calls=%d", two, calls.Load())
	}
	*two.Windows[0].Limit = 99 // the outgoing copy is not the reusable snapshot

	p.AmdDailyPtsLimit = 1
	one := s.Get(context.Background(), p, "r1", false)
	if calls.Load() != 1 || one.Windows[0].Limit == nil || *one.Windows[0].Limit != 1 ||
		one.Windows[0].Remaining == nil || *one.Windows[0].Remaining != 0.75 ||
		one.Windows[0].UsedPercent == nil || *one.Windows[0].UsedPercent != 25 || one.Windows[0].LimitSource != "local" {
		t.Fatalf("reused cache was mutated: %+v, calls=%d", one, calls.Load())
	}

	// Clearing the cap restores the vendor's own limit fields from that cache.
	p.AmdDailyPtsLimit = 0
	cleared := s.Get(context.Background(), p, "r1", false)
	if calls.Load() != 1 || cleared.Windows[0].LimitSource != "" || cleared.Windows[0].Limit == nil || *cleared.Windows[0].Limit != 5 ||
		cleared.Windows[0].Remaining == nil || *cleared.Windows[0].Remaining != 4.75 ||
		cleared.Windows[0].UsedPercent == nil || *cleared.Windows[0].UsedPercent != 5 || cleared.Windows[0].Limited == nil || *cleared.Windows[0].Limited {
		t.Fatalf("cleared cap retained local projection: %+v, calls=%d", cleared, calls.Load())
	}
	encoded, _ := json.Marshal(cleared)
	if strings.Contains(string(encoded), "limit_source") {
		t.Fatalf("cleared cap emitted a local source: %s", encoded)
	}
}

// A cap-only configuration publication changes the reported revision but not
// the vendor snapshot. The cache may share the raw read across those revisions,
// while every caller receives its own frozen revision and the stored snapshot
// stays the vendor's unprojected one.
func TestAMDRadeonLocalDailyPtsLimitRevisionReuse(t *testing.T) {
	const secondKey = "synthetic-key-two"
	p := provider(t, amdRadeonBase)
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return reply(200, amdRadeonLocalLimitUsage("0.25", "4.75")), nil
		case 2:
			return reply(503, "private-vendor-prose"), nil
		default:
			if got := r.Header.Get("Authorization"); got != "Bearer "+secondKey {
				t.Errorf("authorization = %q", got)
			}
			return reply(503, "private-vendor-prose"), nil
		}
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	p.AmdDailyPtsLimit = 0
	first := s.Get(context.Background(), p, "revision-1", false)
	if calls.Load() != 1 || first.ConfigRevision != "revision-1" || first.Status != "ready" ||
		first.Windows[0].LimitSource != "" || first.Windows[0].Limit == nil || *first.Windows[0].Limit != 5 {
		t.Fatalf("initial = %+v calls=%d", first, calls.Load())
	}

	p.AmdDailyPtsLimit = 2
	two := s.Get(context.Background(), p, "revision-2", false)
	if calls.Load() != 1 || two.ConfigRevision != "revision-2" || two.Windows[0].LimitSource != "local" ||
		two.Windows[0].Limit == nil || *two.Windows[0].Limit != 2 ||
		two.Windows[0].Remaining == nil || *two.Windows[0].Remaining != 1.75 ||
		two.Windows[0].UsedPercent == nil || *two.Windows[0].UsedPercent != 12.5 {
		t.Fatalf("revision-2 projection = %+v calls=%d", two, calls.Load())
	}
	*two.Windows[0].Limit = 99
	two.Windows[0].Remaining = nil

	p.AmdDailyPtsLimit = 1
	one := s.Get(context.Background(), p, "revision-3", false)
	if calls.Load() != 1 || one.ConfigRevision != "revision-3" || one.Windows[0].LimitSource != "local" ||
		one.Windows[0].Limit == nil || *one.Windows[0].Limit != 1 ||
		one.Windows[0].Remaining == nil || *one.Windows[0].Remaining != 0.75 ||
		one.Windows[0].UsedPercent == nil || *one.Windows[0].UsedPercent != 25 {
		t.Fatalf("revision-3 projection = %+v calls=%d", one, calls.Load())
	}

	now = now.Add(61 * time.Second)
	stale := s.Get(context.Background(), p, "revision-3", false)
	if calls.Load() != 2 || stale.ConfigRevision != "revision-3" || stale.Status != "stale" ||
		stale.ErrorCode != "upstream_error" || stale.UpdatedAt == nil || !stale.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("stale = %+v calls=%d", stale, calls.Load())
	}
	if w := stale.Windows[0]; w.Limit == nil || *w.Limit != 1 || w.Remaining == nil || *w.Remaining != 0.75 ||
		w.UsedPercent == nil || *w.UsedPercent != 25 || w.LimitSource != "local" || w.ByModel == nil {
		t.Fatalf("stale projection = %+v", w)
	}

	// The fallback snapshot is still the vendor's: clearing the cap at another
	// revision reveals the raw limit and does not require another vendor read.
	p.AmdDailyPtsLimit = 0
	cleared := s.Get(context.Background(), p, "revision-4", false)
	if calls.Load() != 2 || cleared.ConfigRevision != "revision-4" || cleared.Status != "stale" ||
		cleared.Windows[0].LimitSource != "" || cleared.Windows[0].Limit == nil || *cleared.Windows[0].Limit != 5 ||
		cleared.Windows[0].Limited == nil || *cleared.Windows[0].Limited {
		t.Fatalf("cleared stale projection = %+v calls=%d", cleared, calls.Load())
	}

	// A changed key is a different account: it must neither reuse the prior
	// snapshot nor surface its rows when the vendor read fails.
	t.Setenv("QUOTA_TEST_KEY", secondKey)
	changed := s.Get(context.Background(), p, "revision-5", false)
	if calls.Load() != 3 || changed.ConfigRevision != "revision-5" || changed.Status != "unavailable" ||
		changed.ErrorCode != "upstream_error" || len(changed.Windows) != 0 || len(changed.Balances) != 0 || changed.UpdatedAt != nil {
		t.Fatalf("changed key = %+v calls=%d", changed, calls.Load())
	}
	encoded, _ := json.Marshal(changed)
	if strings.Contains(string(encoded), "private-vendor-prose") || strings.Contains(string(encoded), secondKey) {
		t.Fatalf("changed key leaked vendor data: %s", encoded)
	}
}

// Two revision-specific callers can share one vendor read. The read itself was
// admitted at revision-1; the waiter at revision-2 must still receive a report
// stamped with revision-2, and neither result may become the stored snapshot.
func TestAMDRadeonRevisionReuseStampsSharedRead(t *testing.T) {
	p := provider(t, amdRadeonBase)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return reply(200, amdRadeonLocalLimitUsage("0.25", "4.75")), nil
	})

	secondSpec := p
	secondSpec.AmdDailyPtsLimit = 2
	first := make(chan Report, 1)
	go func() { first <- s.Get(context.Background(), p, "revision-1", false) }()
	<-entered
	second := make(chan Report, 1)
	go func() { second <- s.Get(context.Background(), secondSpec, "revision-2", false) }()
	close(release)
	r1, r2 := <-first, <-second
	if calls.Load() != 1 {
		t.Fatalf("joined reads fetched %d times", calls.Load())
	}
	if r1.ConfigRevision != "revision-1" || r1.Windows[0].LimitSource != "" || *r1.Windows[0].Limit != 5 {
		t.Fatalf("revision-1 report = %+v", r1)
	}
	if r2.ConfigRevision != "revision-2" || r2.Windows[0].LimitSource != "local" || *r2.Windows[0].Limit != 2 {
		t.Fatalf("shared read ignored the caller revision: %+v", r2)
	}
	*r1.Windows[0].Limit = 77
	*r2.Windows[0].Limit = 88

	p.AmdDailyPtsLimit = 0
	cached := s.Get(context.Background(), p, "revision-2", false)
	if calls.Load() != 1 || cached.ConfigRevision != "revision-2" || cached.Windows[0].LimitSource != "" ||
		cached.Windows[0].Limit == nil || *cached.Windows[0].Limit != 5 || cached.Windows[0].Limited == nil {
		t.Fatalf("stored snapshot was projected or mutated: %+v calls=%d", cached, calls.Load())
	}
}

// Provider ID and credential content remain part of the AMD cache identity, so
// a shared revision scope can never move rows between accounts.
func TestAMDRadeonRevisionReuseNeverCrossesAccount(t *testing.T) {
	const secondKey = "synthetic-account-two-key"
	p := provider(t, amdRadeonBase)
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			if got := r.Header.Get("Authorization"); got != "Bearer synthetic-key" {
				t.Errorf("initial authorization = %q", got)
			}
			return reply(200, amdRadeonLocalLimitUsage("0.25", "4.75")), nil
		case 2:
			if got := r.Header.Get("Authorization"); got != "Bearer synthetic-key" {
				t.Errorf("second provider authorization = %q", got)
			}
			return reply(200, amdRadeonLocalLimitUsage("1", "4")), nil
		default:
			if got := r.Header.Get("Authorization"); got != "Bearer "+secondKey {
				t.Errorf("rotated authorization = %q", got)
			}
			return reply(503, "private-vendor-prose"), nil
		}
	})

	first := s.Get(context.Background(), p, "revision-1", false)
	if calls.Load() != 1 || first.Status != "ready" {
		t.Fatalf("initial = %+v calls=%d", first, calls.Load())
	}

	// The provider ID alone is part of the cache key, so a second provider on
	// the same source and key never inherits the first provider's rows.
	other := p
	other.ID = "account-two"
	another := s.Get(context.Background(), other, "revision-2", false)
	if calls.Load() != 2 || another.ConfigRevision != "revision-2" || another.Status != "ready" ||
		len(another.Windows) != 1 || another.Windows[0].Used == nil || *another.Windows[0].Used != 1 {
		t.Fatalf("other provider = %+v calls=%d", another, calls.Load())
	}

	// A rotated key for the original provider is a different account. Its
	// failing read cannot revive the first account's snapshot.
	t.Setenv("QUOTA_TEST_KEY", secondKey)
	isolated := s.Get(context.Background(), p, "revision-3", false)
	if calls.Load() != 3 || isolated.ConfigRevision != "revision-3" || isolated.Status != "unavailable" ||
		isolated.ErrorCode != "upstream_error" || len(isolated.Windows) != 0 || isolated.UpdatedAt != nil {
		t.Fatalf("other key = %+v calls=%d", isolated, calls.Load())
	}

	// Neither failed read may evict the original entry or change its raw data.
	t.Setenv("QUOTA_TEST_KEY", "synthetic-key")
	restored := s.Get(context.Background(), p, "revision-4", false)
	if calls.Load() != 3 || restored.ConfigRevision != "revision-4" || restored.Status != "ready" ||
		len(restored.Windows) != 1 || restored.Windows[0].Limit == nil || *restored.Windows[0].Limit != 5 {
		t.Fatalf("restored account = %+v calls=%d", restored, calls.Load())
	}
}

func TestAMDRadeonLocalDailyPtsLimitStale(t *testing.T) {
	p := provider(t, amdRadeonBase)
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return reply(200, amdRadeonLocalLimitUsage("0.25", "4.75")), nil
		}
		return reply(503, "private-vendor-prose"), nil
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p.AmdDailyPtsLimit = 1

	first := s.Get(context.Background(), p, "r1", false)
	if first.Status != "ready" || first.Windows[0].LimitSource != "local" {
		t.Fatalf("initial = %+v", first)
	}
	now = now.Add(61 * time.Second)
	stale := s.Get(context.Background(), p, "r1", false)
	if stale.Status != "stale" || stale.ErrorCode != "upstream_error" || len(stale.Windows) != 1 ||
		stale.UpdatedAt == nil || !stale.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("stale = %+v", stale)
	}
	w := stale.Windows[0]
	if w.Used == nil || *w.Used != 0.25 || w.Limit == nil || *w.Limit != 1 ||
		w.Remaining == nil || *w.Remaining != 0.75 || w.UsedPercent == nil || *w.UsedPercent != 25 ||
		w.LimitSource != "local" || w.Limited != nil || w.ResetsAt == nil || w.ByModel == nil || len(*w.ByModel) != 1 {
		t.Fatalf("stale projection = %+v", w)
	}

	// The stale snapshot itself stayed the vendor's; clearing the cap shows it.
	p.AmdDailyPtsLimit = 0
	cleared := s.Get(context.Background(), p, "r1", false)
	if calls.Load() != 2 || cleared.Status != "stale" || cleared.Windows[0].LimitSource != "" ||
		cleared.Windows[0].Limit == nil || *cleared.Windows[0].Limit != 5 || cleared.Windows[0].Limited == nil || *cleared.Windows[0].Limited {
		t.Fatalf("cleared stale projection = %+v, calls=%d", cleared, calls.Load())
	}
}

func TestAMDRadeonLocalDailyPtsLimitUnknownUsageUnchanged(t *testing.T) {
	report := Report{
		Vendor: "amd-radeon-cloud",
		Status: "ready",
		Windows: []Window{{
			ID:          "daily",
			Unit:        "pts",
			Limit:       ptr(5.0),
			Remaining:   ptr(4.0),
			UsedPercent: ptr(20.0),
			Limited:     ptr(false),
		}},
	}
	got := projectAMDLocalLimit(report, 1)
	w := got.Windows[0]
	if w.Used != nil || w.LimitSource != "" || w.Limit == nil || *w.Limit != 5 ||
		w.Remaining == nil || *w.Remaining != 4 || w.UsedPercent == nil || *w.UsedPercent != 20 ||
		w.Limited == nil || *w.Limited {
		t.Fatalf("unknown usage was projected: %+v", w)
	}
}

// TestAMDRadeonLocalCapKeepsRawEvidenceForConfirmation proves the manual
// display cap stays on ordinary reports while vendor exhaustion and a 429
// confirmation both see the vendor's own exhausted daily window instead of the
// cap's masked projection. The display numbers stay local, but the strict badge
// preserves the vendor stop, and confirmation bypasses the display projection
// so the freeze judges the raw observation.
func TestAMDRadeonLocalCapKeepsRawEvidenceForConfirmation(t *testing.T) {
	p := provider(t, amdRadeonBase)
	p.AmdDailyPtsLimit = 10
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, amdRadeonLocalLimitUsage("5", "0")), nil
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	display := s.Get(context.Background(), p, "r1", false)
	if display.Status != "ready" || len(display.Windows) != 1 {
		t.Fatalf("display report = %+v", display)
	}
	w := display.Windows[0]
	if w.Limit == nil || *w.Limit != 10 || w.LimitSource != "local" || w.Limited != nil ||
		w.Remaining == nil || *w.Remaining != 5 {
		t.Fatalf("display cap projection = %+v", w)
	}
	if exhaustion := ExhaustionOf(display, now); exhaustion == nil || len(exhaustion.Windows) != 1 || exhaustion.Windows[0] != "daily" {
		t.Fatalf("local cap erased the vendor's strict badge: %+v", exhaustion)
	}

	confirmation := s.Get(WithExhaustionConfirmation(context.Background()), p, "r1", true)
	if calls.Load() != 1 || confirmation.Status != "ready" || len(confirmation.Windows) != 1 {
		t.Fatalf("confirmation = %+v calls=%d", confirmation, calls.Load())
	}
	w = confirmation.Windows[0]
	if w.Limit == nil || *w.Limit != 5 || w.LimitSource != "" || w.Limited == nil || !*w.Limited ||
		w.Remaining == nil || *w.Remaining != 0 {
		t.Fatalf("confirmation did not see the raw vendor window: %+v", w)
	}
	if exhaustion := ExhaustionOf(confirmation, now); exhaustion == nil {
		t.Fatal("raw vendor exhaustion was not available to confirmation")
	}
}
