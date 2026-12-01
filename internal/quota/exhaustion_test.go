package quota

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func exhaustionWindow(id string, limit, remaining float64, limited *bool, resetsAt *time.Time) Window {
	used := limit - remaining
	percent := 0.0
	if limit > 0 {
		percent = 100 * used / limit
	}
	return Window{ID: id, Unit: "percent", Used: ptr(used), Limit: ptr(limit), Remaining: ptr(remaining), UsedPercent: ptr(percent), Limited: limited, ResetsAt: resetsAt}
}

func at(t *testing.T, value string) time.Time {
	t.Helper()
	stamp, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return stamp
}

func TestExhaustionOfReportStates(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	for _, status := range []string{"stale", "unsupported", "auth_required", "no_subscription", "unavailable"} {
		report := Report{Status: status, Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0, ptr(true), nil)}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("%s report produced %+v", status, got)
		}
	}
	for _, status := range []string{"ready", "partial"} {
		report := Report{Status: status, Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0, ptr(true), nil)}}
		if got := ExhaustionOf(report, now); got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" {
			t.Fatalf("%s report produced %+v", status, got)
		}
	}
}

func TestExhaustionOfVendorExamples(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	reset := at(t, "2026-11-30T00:00:00Z")

	t.Run("zro free at zero is exhausted without paid allowance", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "zro", Plan: &Plan{ID: "pro"}, Windows: []Window{
			exhaustionWindow("free", 100, 0, nil, &reset),
			exhaustionWindow("plan", 20, 0, nil, nil),
		}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 2 || got.ResetsAt != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("zro purchased allowance suppresses the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "zro", Windows: []Window{
			exhaustionWindow("free", 100, 0, nil, &reset),
		}, Balances: []Balance{{ID: "purchased", Unit: "units", Remaining: ptr(5.0)}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("zro plan quota suppresses the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "zro", Windows: []Window{
			exhaustionWindow("free", 100, 0, nil, &reset),
			exhaustionWindow("plan", 20, 0.5, nil, nil),
		}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign exhausted workspace without wallet", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", Limit: ptr(100.0), Remaining: ptr(0.0), UsedExact: "100", LimitExact: "100", RemainingExact: "0",
		}}}
		if got := ExhaustionOf(report, now); got == nil || got.Windows[0] != "rolling" || got.ResetsAt != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign exact limit above the safe range with zero remaining is exhausted", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", LimitExact: "9007199254740992", RemainingExact: "0",
		}}, Balances: []Balance{{ID: "wallet", Unit: "USD", ExactDecimal: "0"}}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "rolling" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign exact limit above the safe range with remaining does not exhaust", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", LimitExact: "9007199254740992", RemainingExact: "9007199254740991",
		}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign exact remaining at 2^53 is not empty", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", LimitExact: "18014398509481984", RemainingExact: "9007199254740992",
		}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign exact wallet above the safe range suppresses the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "weekly", Unit: "credits", LimitExact: "9007199254740992", RemainingExact: "0",
		}}, Balances: []Balance{{ID: "wallet", Unit: "USD", ExactDecimal: "9007199254740993"}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign positive wallet suppresses the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", Limit: ptr(100.0), Remaining: ptr(0.0), RemainingExact: "0",
		}}, Balances: []Balance{{ID: "wallet", Unit: "USD", ExactDecimal: "0.00000001"}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opendesign zero or negative wallet does not suppress", func(t *testing.T) {
		for _, decimal := range []string{"0", "-0.0012"} {
			report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
				ID: "weekly", Unit: "credits", Limit: ptr(100.0), Remaining: ptr(0.0), RemainingExact: "0",
			}}, Balances: []Balance{{ID: "wallet", Unit: "USD", ExactDecimal: decimal}}}
			if got := ExhaustionOf(report, now); got == nil || got.Windows[0] != "weekly" {
				t.Fatalf("wallet %s produced %+v", decimal, got)
			}
		}
	})

	t.Run("commandcode weekly limited stays exhausted despite every balance", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual"},
			Windows: []Window{
				exhaustionWindow("rolling", 10, 9, ptr(false), nil),
				exhaustionWindow("weekly", 10, 0, ptr(true), &reset),
			},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(35.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(12.5)},
				{ID: "free", Unit: "credits", Remaining: ptr(3.0)},
			}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("opencode-go monthly limited", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("monthly", 100, 0, ptr(true), nil)}}
		if got := ExhaustionOf(report, now); got == nil || got.Windows[0] != "monthly" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("AMD local zero never drives the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
			ID: "daily", Unit: "pts", Used: ptr(5.0), Limit: ptr(5.0), Remaining: ptr(0.0), UsedPercent: ptr(100.0), LimitSource: "local",
		}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("AMD vendor zero drives the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
			ID: "daily", Unit: "pts", Used: ptr(5.0), Limit: ptr(5.0), Remaining: ptr(0.0), UsedPercent: ptr(100.0), Limited: ptr(true),
		}}}
		if got := ExhaustionOf(report, now); got == nil || got.Windows[0] != "daily" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("informational window never drives the badge", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "mistral", Windows: []Window{
			exhaustionWindow("monthly-vibe", 100, 90, nil, &reset),
			{ID: "monthly-studio", Unit: "currency", Informational: true, Used: ptr(50.0), Limit: ptr(50.0), Remaining: ptr(0.0), UsedPercent: ptr(100.0), Limited: ptr(true), ResetsAt: &reset},
		}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("ignored informational window does not hide a real exhausted window", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "mistral", Windows: []Window{
			exhaustionWindow("monthly-vibe", 100, 0, nil, &reset),
			{ID: "monthly-studio", Unit: "currency", Informational: true, Limit: ptr(50.0), Remaining: ptr(50.0)},
		}}
		report.Windows[0].PaygEnabled = ptr(false)
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly-vibe" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("past reset is ignored", func(t *testing.T) {
		past := now.Add(-time.Minute)
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 100, 0, ptr(true), &past),
		}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("future reset still counts", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 100, 0, ptr(true), &reset),
		}}
		if got := ExhaustionOf(report, now); got == nil || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("reset is the latest among exhausted windows", func(t *testing.T) {
		late := reset.Add(24 * time.Hour)
		report := Report{Status: "partial", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 100, 0, ptr(true), &reset),
			exhaustionWindow("weekly", 100, 0, nil, &late),
			exhaustionWindow("monthly", 100, 50, ptr(false), &late),
		}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 2 || got.ResetsAt == nil || !got.ResetsAt.Equal(late) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("missing reset on any exhausted window yields unknown", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 100, 0, ptr(true), &reset),
			exhaustionWindow("weekly", 100, 0, ptr(true), nil),
		}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 2 || got.ResetsAt != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("unknown limit and missing remaining never claim exhaustion", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 0, 0, nil, nil),
			{ID: "weekly", Unit: "percent", Limit: ptr(100.0)},
		}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestExhaustionOfWithMarginBoundary(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	reset := at(t, "2026-11-30T00:00:00Z")

	t.Run("credits window at half a percent remaining freezes only with margin", func(t *testing.T) {
		// 0.5% of a 1000-credit limit leaves 5 credits; no used_percent is
		// reported, so only the remaining-unit margin can explain a real 429.
		window := Window{ID: "weekly", Unit: "credits", Used: ptr(995.0), Limit: ptr(1000.0), Remaining: ptr(5.0), ResetsAt: &reset}
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("strict badge = %+v", got)
		}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("exact credits at half a percent remaining freeze only with margin", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", LimitExact: "1000", RemainingExact: "5", ResetsAt: &reset,
		}}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("strict badge = %+v", got)
		}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || got.Windows[0] != "rolling" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("percent window at one remaining and limited false freezes only with margin", func(t *testing.T) {
		window := exhaustionWindow("weekly", 100, 1, ptr(false), &reset)
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("strict badge = %+v", got)
		}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("used_percent 99 freezes only with margin", func(t *testing.T) {
		// Remaining is 1.5% of the limit, above the unit margin; only the
		// percentage threshold can widen this window.
		window := exhaustionWindow("weekly", 100, 1, ptr(false), &reset)
		window.Remaining = ptr(1.5)
		window.Used = ptr(98.5)
		window.UsedPercent = ptr(99.0)
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("strict badge = %+v", got)
		}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("two percent remaining stays unexhausted under either call", func(t *testing.T) {
		for _, limit := range []float64{100, 1000} {
			window := exhaustionWindow("weekly", limit, 0.02*limit, ptr(false), &reset)
			report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}
			if got := ExhaustionOf(report, now); got != nil {
				t.Fatalf("limit %v strict badge = %+v", limit, got)
			}
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("limit %v margin badge = %+v", limit, got)
			}
		}
	})

	t.Run("exactly one percent counts while just above does not", func(t *testing.T) {
		exact := Window{ID: "weekly", Unit: "credits", Used: ptr(990.0), Limit: ptr(1000.0), Remaining: ptr(10.0), UsedPercent: ptr(99.0 - 0.1), ResetsAt: &reset}
		if got := ExhaustionOfWithMargin(Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exact}}, now, 1); got == nil || got.Windows[0] != "weekly" {
			t.Fatalf("exact one percent produced %+v", got)
		}
		above := Window{ID: "weekly", Unit: "credits", Used: ptr(989.0), Limit: ptr(1000.0), Remaining: ptr(11.0), UsedPercent: ptr(98.9), ResetsAt: &reset}
		if got := ExhaustionOfWithMargin(Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{above}}, now, 1); got != nil {
			t.Fatalf("just above one percent produced %+v", got)
		}
	})

	t.Run("float one percent of ten credits stays inclusive", func(t *testing.T) {
		// 0.1/10 is exactly 1% in decimal but its binary expansion is slightly
		// above an exact 1/10 threshold. used_percent 98.9 stays below 99 so
		// only the remaining-unit branch can explain the real denial.
		window := Window{ID: "weekly", Unit: "credits", Used: ptr(9.9), Limit: ptr(10.0), Remaining: ptr(0.1), UsedPercent: ptr(98.9), ResetsAt: &reset}
		report := Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("strict badge = %+v", got)
		}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "weekly" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("margin badge = %+v", got)
		}
		window.Remaining = ptr(0.101)
		window.Used = ptr(9.899)
		if got := ExhaustionOfWithMargin(Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{window}}, now, 1); got != nil {
			t.Fatalf("just above one percent = %+v", got)
		}
	})
}

// The margin widens existing numeric rules only. It must reuse the local-cap,
// Mistral, Zro and OpenDesign exemptions and the reset/limit guards.
func TestExhaustionOfWithMarginKeepsExemptions(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	reset := at(t, "2026-11-30T00:00:00Z")

	t.Run("AMD local cap at zero is not widened", func(t *testing.T) {
		for _, remaining := range []float64{0, 0.5} {
			report := Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
				ID: "daily", Unit: "pts", Used: ptr(5.0), Limit: ptr(5.0), Remaining: &remaining, UsedPercent: ptr(99.0), LimitSource: "local",
			}}}
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("remaining %v margin badge = %+v", remaining, got)
			}
		}
	})

	t.Run("AMD vendor zero still counts", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
			ID: "daily", Unit: "pts", Used: ptr(5.0), Limit: ptr(5.0), Remaining: ptr(0.0), UsedPercent: ptr(100.0), Limited: ptr(true),
		}}}
		if got := ExhaustionOfWithMargin(report, now, 1); got == nil || got.Windows[0] != "daily" {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("Mistral needs explicit PAYG off", func(t *testing.T) {
		for _, payg := range []*bool{nil, ptr(true)} {
			report := Report{Status: "ready", Vendor: "mistral", Windows: []Window{{
				ID: "monthly-vibe", Unit: "currency", Used: ptr(120.0), Limit: ptr(100.0), Remaining: ptr(0.5),
				UsedPercent: ptr(99.0), PaygEnabled: payg,
			}}}
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("payg %+v margin badge = %+v", payg, got)
			}
		}
		report := Report{Status: "ready", Vendor: "mistral", Windows: []Window{{
			ID: "monthly-vibe", Unit: "currency", Used: ptr(120.0), Limit: ptr(100.0), Remaining: ptr(0.5),
			UsedPercent: ptr(99.0), PaygEnabled: ptr(false),
		}}}
		if got := ExhaustionOfWithMargin(report, now, 1); got == nil || got.Windows[0] != "monthly-vibe" {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("informational window never drives or blurs the margin badge", func(t *testing.T) {
		// Half a percent remaining and a vendor-limited marker would satisfy
		// the margin if a display-only budget counted, and its absent reset
		// would blur the primary window's reset.
		informational := Window{ID: "monthly-studio", Unit: "currency", Informational: true, Used: ptr(99.5), Limit: ptr(100.0), Remaining: ptr(0.5), UsedPercent: ptr(99.5), Limited: ptr(true), PaygEnabled: ptr(false)}
		report := Report{Status: "ready", Vendor: "mistral", Windows: []Window{
			exhaustionWindow("monthly-vibe", 100, 90, nil, &reset),
			informational,
		}}
		report.Windows[0].PaygEnabled = ptr(false)
		if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
			t.Fatalf("margin badge = %+v", got)
		}
		report.Windows[0] = exhaustionWindow("monthly-vibe", 100, 0, nil, &reset)
		report.Windows[0].PaygEnabled = ptr(false)
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly-vibe" || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("Zro plan or pack still exempts", func(t *testing.T) {
		for _, report := range []Report{
			{Status: "ready", Vendor: "zro", Windows: []Window{
				exhaustionWindow("free", 100, 0, nil, &reset),
				exhaustionWindow("plan", 20, 0.5, nil, nil),
			}},
			{Status: "ready", Vendor: "zro", Windows: []Window{exhaustionWindow("free", 100, 0, nil, &reset)},
				Balances: []Balance{{ID: "purchased", Unit: "units", Remaining: ptr(5.0)}}},
		} {
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("margin badge = %+v", got)
			}
		}
	})

	t.Run("OpenDesign positive wallet still exempts", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
			ID: "rolling", Unit: "credits", LimitExact: "100", RemainingExact: "1",
		}}, Balances: []Balance{{ID: "wallet", Unit: "USD", ExactDecimal: "0.00000001"}}}
		if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("past reset, unknown limit and unknown remaining are not widened", func(t *testing.T) {
		past := now.Add(-time.Minute)
		for _, report := range []Report{
			{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0.5, nil, &past)}},
			{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 0, 0.5, nil, &reset)}},
			{Status: "ready", Vendor: "opencode-go", Windows: []Window{{ID: "weekly", Unit: "percent", Limit: ptr(100.0), ResetsAt: &reset}}},
		} {
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("margin badge = %+v", got)
			}
		}
	})

	t.Run("one exhausted and one missing reset keeps reset unknown", func(t *testing.T) {
		report := Report{Status: "partial", Vendor: "opencode-go", Windows: []Window{
			exhaustionWindow("rolling", 100, 0.5, nil, &reset),
			exhaustionWindow("weekly", 100, 0.5, nil, nil),
		}}
		got := ExhaustionOfWithMargin(report, now, 1)
		if got == nil || len(got.Windows) != 2 || got.ResetsAt != nil {
			t.Fatalf("margin badge = %+v", got)
		}
	})

	t.Run("unknown or failed report stays unexhausted", func(t *testing.T) {
		for _, status := range []string{"stale", "unsupported", "auth_required", "no_subscription", "unavailable"} {
			report := Report{Status: status, Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0.5, ptr(true), &reset)}}
			if got := ExhaustionOfWithMargin(report, now, 1); got != nil {
				t.Fatalf("%s margin badge = %+v", status, got)
			}
		}
	})
}

func TestExhaustionOfWithZeroMarginMatchesStrict(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	reset := at(t, "2026-11-30T00:00:00Z")
	reports := []Report{
		{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0, ptr(true), &reset)}},
		{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 0.5, ptr(false), &reset)}},
		{Status: "ready", Vendor: "zro", Windows: []Window{exhaustionWindow("free", 100, 0, nil, &reset)}},
		{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
			ID: "daily", Unit: "pts", Used: ptr(5.0), Limit: ptr(5.0), Remaining: ptr(0.5), UsedPercent: ptr(99.0), LimitSource: "local",
		}}},
		{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &reset}, Balances: []Balance{
			{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
			{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
			{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
		}},
	}
	for _, report := range reports {
		strict := ExhaustionOf(report, now)
		zero := ExhaustionOfWithMargin(report, now, 0)
		if !reflect.DeepEqual(zero, strict) {
			t.Fatalf("zero margin %+v != strict %+v for %+v", zero, strict, report)
		}
	}
}

func TestExhaustionOfCommandCodeMonthlyBalance(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	planReset := at(t, "2026-12-01T00:00:00Z")

	t.Run("three zero balances exhaust at the plan reset", func(t *testing.T) {
		// Weekly usage still below its cap: only the monthly rule can fire.
		report := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset},
			Windows: []Window{exhaustionWindow("weekly", 70, 35, ptr(false), nil)},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
			}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly" || got.ResetsAt == nil || !got.ResetsAt.Equal(planReset) {
			t.Fatalf("got %+v", got)
		}
		if got := ExhaustionOfWithMargin(report, now, 1); got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly" {
			t.Fatalf("margin got %+v", got)
		}
	})

	t.Run("negative balances count as empty", func(t *testing.T) {
		report := Report{Status: "partial", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset},
			Windows: []Window{exhaustionWindow("weekly", 70, 35, ptr(false), nil)},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(-1.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
			}}
		if got := ExhaustionOf(report, now); got == nil || got.Windows[0] != "monthly" || got.ResetsAt == nil || !got.ResetsAt.Equal(planReset) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("positive purchased or free stays unexhausted", func(t *testing.T) {
		for _, id := range []string{"purchased", "free"} {
			purchased, free := 0.0, 0.0
			if id == "purchased" {
				purchased = 1.0
			} else {
				free = 1.0
			}
			report := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset},
				Windows: []Window{exhaustionWindow("weekly", 70, 35, ptr(false), nil)},
				Balances: []Balance{
					{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
					{ID: "purchased", Unit: "credits", Remaining: &purchased},
					{ID: "free", Unit: "credits", Remaining: &free},
				}}
			if got := ExhaustionOf(report, now); got != nil {
				t.Fatalf("%s positive produced %+v", id, got)
			}
		}
	})

	t.Run("no plan stays unexhausted", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "commandcode",
			Windows: []Window{exhaustionWindow("weekly", 70, 35, ptr(false), nil)},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
			}}
		if got := ExhaustionOf(report, now); got != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("unknown balance or missing balance stays unexhausted", func(t *testing.T) {
		knownZero := ptr(0.0)
		for _, report := range []Report{
			{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset}, Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: knownZero},
				{ID: "purchased", Unit: "credits", Remaining: knownZero},
			}},
			{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset}, Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: knownZero},
				{ID: "purchased", Unit: "credits", Remaining: knownZero},
				{ID: "free", Unit: "credits"},
			}},
			// A plan reset that already passed is ignored like a window reset.
			{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: ptr(now.Add(-time.Minute))}, Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: knownZero},
				{ID: "purchased", Unit: "credits", Remaining: knownZero},
				{ID: "free", Unit: "credits", Remaining: knownZero},
			}},
		} {
			if got := ExhaustionOf(report, now); got != nil {
				t.Fatalf("got %+v for %+v", got, report)
			}
		}
	})

	t.Run("unknown plan reset yields monthly with unknown reset", func(t *testing.T) {
		report := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual"},
			Windows: []Window{exhaustionWindow("weekly", 70, 35, ptr(false), nil)},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
			}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 1 || got.Windows[0] != "monthly" || got.ResetsAt != nil {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("cascaded monthly reset aggregates with window resets", func(t *testing.T) {
		weeklyReset := at(t, "2026-11-27T00:00:00Z")
		report := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual", ResetsAt: &planReset},
			Windows: []Window{exhaustionWindow("weekly", 70, 0, ptr(true), &weeklyReset)},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "purchased", Unit: "credits", Remaining: ptr(0.0)},
				{ID: "free", Unit: "credits", Remaining: ptr(0.0)},
			}}
		got := ExhaustionOf(report, now)
		if got == nil || len(got.Windows) != 2 || got.Windows[0] != "weekly" || got.Windows[1] != "monthly" ||
			got.ResetsAt == nil || !got.ResetsAt.Equal(planReset) {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestExhaustionWire(t *testing.T) {
	reset := at(t, "2026-11-30T00:00:00Z")
	encoded, err := json.Marshal(Report{Exhaustion: &Exhaustion{Windows: []string{"weekly"}, ResetsAt: &reset}})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	want := `{"windows":["weekly"],"resets_at":"2026-11-30T00:00:00Z"}`
	if string(wire["exhaustion"]) != want {
		t.Fatalf("exhaustion wire = %s", wire["exhaustion"])
	}

	encoded, err = json.Marshal(Report{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["exhaustion"]) != "null" {
		t.Fatalf("absent exhaustion must be explicitly null: %s", wire["exhaustion"])
	}
}

// TestNearlyExhaustedOfStrictBoundary pins the repeated-failure projection:
// strictly below the threshold qualifies, exactly at it does not, and every
// existing exemption/reset guard applies.
func TestNearlyExhaustedOfStrictBoundary(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	reset := at(t, "2026-11-30T00:00:00Z")

	for _, tc := range []struct {
		name   string
		report Report
		want   bool
	}{
		{
			name:   "strictly below the threshold",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 1.9, ptr(false), &reset)}},
			want:   true,
		},
		{
			name:   "exactly at the threshold",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 2, ptr(false), &reset)}},
		},
		{
			name: "used percent exactly at the boundary",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{{
				ID: "weekly", Unit: "percent", Limit: ptr(100.0), Remaining: ptr(2.0),
				UsedPercent: ptr(98.0), Limited: ptr(false), ResetsAt: &reset,
			}}},
		},
		{
			name: "used percent strictly above the boundary",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{{
				ID: "weekly", Unit: "percent", Limit: ptr(100.0), Remaining: ptr(2.0),
				UsedPercent: ptr(98.1), Limited: ptr(false), ResetsAt: &reset,
			}}},
			want: true,
		},
		{
			name: "exact credits below the threshold",
			report: Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
				ID: "rolling", Unit: "credits", LimitExact: "1000", RemainingExact: "15", ResetsAt: &reset,
			}}},
			want: true,
		},
		{
			name: "exact credits at the threshold",
			report: Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
				ID: "rolling", Unit: "credits", LimitExact: "1000", RemainingExact: "20", ResetsAt: &reset,
			}}},
		},
		{
			name: "local cap",
			report: Report{Status: "ready", Vendor: "amd-radeon-cloud", Windows: []Window{{
				ID: "daily", Unit: "pts", Used: ptr(4.8), Limit: ptr(5.0), Remaining: ptr(0.2), UsedPercent: ptr(96.0), LimitSource: "local", ResetsAt: &reset,
			}}},
		},
		{
			name: "informational window",
			report: Report{Status: "ready", Vendor: "mistral", Windows: []Window{{
				ID: "monthly-studio", Unit: "currency", Informational: true, Used: ptr(99.0), Limit: ptr(100.0), Remaining: ptr(1.0), UsedPercent: ptr(99.0), PaygEnabled: ptr(false), ResetsAt: &reset,
			}}},
		},
		{
			name: "mistral payg unknown",
			report: Report{Status: "ready", Vendor: "mistral", Windows: []Window{{
				ID: "monthly-vibe", Unit: "currency", Used: ptr(99.0), Limit: ptr(100.0), Remaining: ptr(1.0), UsedPercent: ptr(99.0), ResetsAt: &reset,
			}}},
		},
		{
			name: "mistral payg off",
			report: Report{Status: "ready", Vendor: "mistral", Windows: []Window{{
				ID: "monthly-vibe", Unit: "currency", Used: ptr(99.0), Limit: ptr(100.0), Remaining: ptr(1.0), UsedPercent: ptr(99.0), PaygEnabled: ptr(false), ResetsAt: &reset,
			}}},
			want: true,
		},
		{
			name: "zro plan still has allowance",
			report: Report{Status: "ready", Vendor: "zro", Windows: []Window{
				exhaustionWindow("free", 100, 0, nil, &reset),
				exhaustionWindow("plan", 20, 0.5, nil, nil),
			}},
		},
		{
			name: "opendesign wallet positive",
			report: Report{Status: "ready", Vendor: "opendesign", Windows: []Window{{
				ID: "rolling", Unit: "credits", Limit: ptr(100.0), Remaining: ptr(1.0),
			}}, Balances: []Balance{{ID: "wallet", Unit: "USD", Remaining: ptr(0.01)}}},
		},
		{
			name:   "past reset",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 100, 1.0, nil, &now)}},
		},
		{
			name:   "unknown limit",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{exhaustionWindow("weekly", 0, 0.5, nil, &reset)}},
		},
		{
			name:   "unknown remaining",
			report: Report{Status: "ready", Vendor: "opencode-go", Windows: []Window{{ID: "weekly", Unit: "percent", Limit: ptr(100.0), ResetsAt: &reset}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NearlyExhaustedOf(tc.report, now, 2)
			if tc.want {
				if got == nil || len(got.Windows) == 0 {
					t.Fatalf("projection = %+v, want an exhausted window", got)
				}
				return
			}
			if got != nil {
				t.Fatalf("projection = %+v, want none", got)
			}
		})
	}
}

// TestNearlyExhaustedOfCommandCodeMonthly pins the plan-allowance denominator:
// a known plan with a nearly empty monthly balance qualifies only for the
// widening projection; an unknown plan and a positive side balance stay out.
func TestNearlyExhaustedOfCommandCodeMonthly(t *testing.T) {
	now := at(t, "2026-11-23T00:00:00Z")
	planReset := at(t, "2026-12-01T00:00:00Z")
	newReport := func(planID string, monthly, purchased, free float64) Report {
		return Report{Status: "ready", Vendor: "commandcode",
			Plan: &Plan{ID: planID, ResetsAt: &planReset},
			Balances: []Balance{
				{ID: "monthly", Unit: "credits", Remaining: &monthly},
				{ID: "purchased", Unit: "credits", Remaining: &purchased},
				{ID: "free", Unit: "credits", Remaining: &free},
			}}
	}
	monthlyOf := func(report Report) float64 { return *report.Balances[0].Remaining }

	for _, tc := range []struct {
		name     string
		report   Report
		near     bool
		onePoint bool
	}{
		{name: "goat tiny reported case", report: newReport("individual-goat-monthly", 0.07, 0, 0), near: true},
		{name: "goat between the tiers", report: newReport("individual-goat-monthly", 1.05, 0, 0), near: true},
		{name: "goat exactly two percent", report: newReport("individual-goat-monthly", 1.4, 0, 0)},
		{name: "go plan below two percent", report: newReport("individual-go-monthly", 0.19, 0, 0), near: true},
		{name: "go plan exactly two percent", report: newReport("individual-go-monthly", 0.2, 0, 0)},
		{name: "unknown plan", report: newReport("individual-test", 0.07, 0, 0)},
		{name: "verified base id without cadence suffix", report: newReport("individual-goat", 0.07, 0, 0), near: true},
		// Only an exact verified id (with or without the verified -monthly
		// cadence suffix) selects a denominator. A prefix, sub-plan name or
		// other suffix stays unknown rather than inheriting another plan.
		{name: "other suffix stays unknown", report: newReport("individual-goat-weekly", 0.07, 0, 0)},
		{name: "sub-plan stays unknown", report: newReport("individual-goat-extra", 0.07, 0, 0)},
		{name: "provider plan has no credits", report: newReport("individual-provider-monthly", 0.07, 0, 0)},
		{name: "positive purchased", report: newReport("individual-goat-monthly", 1.05, 5, 0)},
		{name: "positive free", report: newReport("individual-goat-monthly", 1.05, 0, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NearlyExhaustedOf(tc.report, now, 2); (got != nil) != tc.near {
				t.Fatalf("near = %+v, want %v for monthly %v", got, tc.near, monthlyOf(tc.report))
			}
			if got := ExhaustionOfWithMargin(tc.report, now, 1); (got != nil) != tc.onePoint {
				t.Fatalf("one-point = %+v, want %v for monthly %v", got, tc.onePoint, monthlyOf(tc.report))
			}
		})
	}

	// The strict badge never widens: a positive monthly balance is not a badge,
	// even at the reported 0.1% remaining.
	if got := ExhaustionOf(newReport("individual-goat-monthly", 0.07, 0, 0), now); got != nil {
		t.Fatalf("strict badge = %+v", got)
	}

	// A past plan reset is ignored by every projection.
	past := newReport("individual-goat-monthly", 1.05, 0, 0)
	past.Plan.ResetsAt = &now
	if got := NearlyExhaustedOf(past, now, 2); got != nil {
		t.Fatalf("past reset near = %+v", got)
	}

	// The existing zero-balance hard stop stays in every projection even for
	// an unknown plan id.
	zero := Report{Status: "ready", Vendor: "commandcode", Plan: &Plan{ID: "individual-test"}}
	for _, balance := range []string{"monthly", "purchased", "free"} {
		zero.Balances = append(zero.Balances, Balance{ID: balance, Unit: "credits", Remaining: ptr(0.0)})
	}
	for _, projection := range []*Exhaustion{ExhaustionOf(zero, now), NearlyExhaustedOf(zero, now, 2)} {
		if projection == nil || len(projection.Windows) != 1 || projection.Windows[0] != "monthly" {
			t.Fatalf("zero projection = %+v", projection)
		}
	}
}
