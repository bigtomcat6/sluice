package opendesign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"sluice/internal/quota"
)

type quotaHTTPResponse struct {
	status int
	body   string
}

func quotaOK(body string) quotaHTTPResponse { return quotaHTTPResponse{http.StatusOK, body} }
func quotaFail(status int) quotaHTTPResponse {
	return quotaHTTPResponse{status, `{"error":"private synthetic upstream prose"}`}
}

func readQuotaFrom(t *testing.T, preflight, wallet, summary quotaHTTPResponse) quota.Report {
	t.Helper()
	c := testClient(func(r *http.Request) (*http.Response, error) {
		var selected quotaHTTPResponse
		switch r.URL.Path {
		case "/api/v1/workspaces/ws-1/billing/preflight":
			selected = preflight
		case "/api/v1/workspaces/ws-1/wallet/balance":
			selected = wallet
		case "/api/v1/billing/summary":
			selected = summary
		default:
			t.Fatalf("unexpected OpenDesign path %q", r.URL.String())
		}
		return response(selected.status, selected.body), nil
	})
	return ReadQuota(context.Background(), c, billingBinding())
}

func quotaWindow(policy string, duration int64, used, limit, remaining, reset string) string {
	return fmt.Sprintf(`{"policyId":%q,"durationSeconds":%d,"resetMode":"anchored_recurring","usedCredits":%s,"limitCredits":%s,"remainingCredits":%s,"windowStart":null,"resetsAt":%s}`,
		policy, duration, used, limit, remaining, reset)
}

func quotaPreflight(t *testing.T, windows ...string) string {
	t.Helper()
	return preflightBodyWithWindows("ws-1", "member-1", "ws-1", `,
			"windows": [`+strings.Join(windows, ",")+`]`)
}

func quotaWallet(balance string) string {
	return fmt.Sprintf(`{"workspaceId":"ws-1","workspaceMemberId":"member-1","balanceUsd":%q,"billingScopeVersion":2,"expiresAt":null,"updatedAt":"2026-10-27T10:00:01Z"}`, balance)
}

func TestOpenDesignQuotaPrecision(t *testing.T) {
	preflight := quotaPreflight(t, quotaWindow("large", 18000, `"9007199254740993"`, `"18014398509481986"`, `"9007199254740993"`, `null`))
	report := readQuotaFrom(t, quotaOK(preflight), quotaOK(quotaWallet("0.00000001")), quotaOK(summaryBody()))
	if report.Status != "ready" || len(report.Windows) != 1 || len(report.Balances) != 1 {
		t.Fatalf("report = %+v", report)
	}
	window := report.Windows[0]
	if window.Used != nil || window.Limit != nil || window.Remaining != nil {
		t.Fatalf("unsafe integers became floats: %+v", window)
	}
	if window.UsedExact != "9007199254740993" || window.LimitExact != "18014398509481986" || window.RemainingExact != "9007199254740993" {
		t.Fatalf("exact counts changed: %+v", window)
	}
	if window.UsedPercent == nil || *window.UsedPercent != 50 {
		t.Fatalf("used percent = %v, want exact big.Rat 50", window.UsedPercent)
	}
	wallet := report.Balances[0]
	if wallet.ID != "wallet" || wallet.Unit != "USD" || wallet.Remaining != nil || wallet.ExactDecimal != "0.00000001" {
		t.Fatalf("wallet = %+v", wallet)
	}
	if report.BindingRevision != "bind-1" {
		t.Fatalf("binding revision = %q", report.BindingRevision)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `{"id":"wallet","unit":"USD","remaining":null,"exact_decimal":"0.00000001"`) {
		t.Fatalf("wallet wire = %s", raw)
	}
	if !strings.Contains(string(raw), `"duration_seconds":18000`) || !strings.Contains(string(raw), `"used_exact":"9007199254740993"`) {
		t.Fatalf("window wire = %s", raw)
	}
}

// TestOpenDesignQuotaSafeIntegerCeiling pins the numeric projection ceiling to
// JavaScript's Number.MAX_SAFE_INTEGER (2^53-1): 2^53-1 is still exact, while
// 2^53 itself must be null and survive only as the exact decimal string.
func TestOpenDesignQuotaSafeIntegerCeiling(t *testing.T) {
	cases := []struct {
		exact   string
		numeric bool
	}{
		{"9007199254740991", true},
		{"9007199254740992", false},
		{"9007199254740993", false},
	}
	for _, tc := range cases {
		t.Run(tc.exact, func(t *testing.T) {
			used := `"` + tc.exact + `"`
			preflight := quotaPreflight(t, quotaWindow("ceiling", 18000, used, used, `"0"`, `null`))
			report := readQuotaFrom(t, quotaOK(preflight), quotaOK(quotaWallet("1.25")), quotaOK(summaryBody()))
			if report.Status != "ready" || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			window := report.Windows[0]
			if window.UsedExact != tc.exact || window.LimitExact != tc.exact {
				t.Fatalf("exact counts changed: %+v", window)
			}
			if tc.numeric {
				if window.Used == nil || *window.Used != 9007199254740991 || window.Limit == nil || *window.Limit != 9007199254740991 {
					t.Fatalf("2^53-1 lost its numeric projection: %+v", window)
				}
			} else if window.Used != nil || window.Limit != nil {
				t.Fatalf("unsafe integer kept a numeric projection: %+v", window)
			}
			raw, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"used_exact":"`+tc.exact+`"`) {
				t.Fatalf("wire lost the exact count: %s", raw)
			}
		})
	}
}

func TestOpenDesignQuotaPercentClamp(t *testing.T) {
	huge := "1" + strings.Repeat("0", 400)
	preflight := quotaPreflight(t, quotaWindow("over-limit", 18000, `"`+huge+`"`, `"1"`, `"0"`, `null`))
	report := readQuotaFrom(t, quotaOK(preflight), quotaOK(quotaWallet("1.25")), quotaOK(summaryBody()))
	if report.Status != "ready" || len(report.Windows) != 1 {
		t.Fatalf("report = %+v", report)
	}
	window := report.Windows[0]
	if window.Used != nil || window.Limit == nil || *window.Limit != 1 || window.Remaining == nil || *window.Remaining != 0 {
		t.Fatalf("arbitrary precision counts = %+v", window)
	}
	if window.UsedExact != huge {
		t.Fatalf("exact used count changed: %+v", window)
	}
	if window.UsedPercent == nil || *window.UsedPercent != 100 {
		t.Fatalf("used percent = %v, want clamped 100", window.UsedPercent)
	}
}

func TestOpenDesignQuotaAutoRenew(t *testing.T) {
	boolPtr := func(value bool) *bool { return &value }
	preflight := quotaPreflight(t)
	wallet := quotaWallet("1.25")
	renewing := summaryBody()
	ending := strings.Replace(renewing, `"subscriptionCancelAtPeriodEnd":false`, `"subscriptionCancelAtPeriodEnd":true`, 1)
	missing := strings.Replace(renewing, `,"subscriptionCancelAtPeriodEnd":false`, "", 1)
	spaceStatus := strings.Replace(renewing, `"subscriptionStatus":"active"`, `"subscriptionStatus":"  ACTIVE  "`, 1)
	unicodeSpaceStatus := strings.Replace(renewing, `"subscriptionStatus":"active"`, `"subscriptionStatus":"\u00a0TRIALING\u2003"`, 1)
	if ending == renewing || missing == renewing || spaceStatus == renewing || unicodeSpaceStatus == renewing {
		t.Fatal("summary fixture did not contain the expected field")
	}
	for _, tc := range []struct {
		name    string
		summary string
		want    *bool
	}{
		{"renewing", renewing, boolPtr(true)},
		{"ending at period end", ending, boolPtr(false)},
		{"missing cancellation flag", missing, nil},
		{"status with surrounding spaces", spaceStatus, boolPtr(true)},
		{"status with surrounding Unicode spaces", unicodeSpaceStatus, boolPtr(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := readQuotaFrom(t, quotaOK(preflight), quotaOK(wallet), quotaOK(tc.summary))
			if report.Status != "ready" || report.Plan == nil || report.Plan.ID != "go" {
				t.Fatalf("report plan = %+v", report.Plan)
			}
			switch {
			case tc.want == nil:
				if report.Plan.AutoRenew != nil {
					t.Fatalf("auto_renew = %v, want unknown", *report.Plan.AutoRenew)
				}
			case report.Plan.AutoRenew == nil || *report.Plan.AutoRenew != *tc.want:
				t.Fatalf("auto_renew = %v, want %v", report.Plan.AutoRenew, *tc.want)
			}
		})
	}
}

func TestOpenDesignQuotaSubscriptionStatusValidation(t *testing.T) {
	preflight := quotaPreflight(t)
	wallet := quotaWallet("1.25")
	base := summaryBody()
	for _, tc := range []struct {
		name    string
		summary string
	}{
		{"surrounding controls in status", strings.Replace(base, `"subscriptionStatus":"active"`, `"subscriptionStatus":"\tACTIVE\n"`, 1)},
		{"interior control in status", strings.Replace(base, `"subscriptionStatus":"active"`, `"subscriptionStatus":"act\tive"`, 1)},
		{"raw status over 128 bytes", strings.Replace(base, `"subscriptionStatus":"active"`, `"subscriptionStatus":"`+strings.Repeat(" ", 123)+`active"`, 1)},
		{"other text field still rejects controls", strings.Replace(base, `"membershipTier":"go"`, `"membershipTier":"\tgo\n"`, 1)},
	} {
		if tc.summary == base {
			t.Fatalf("%s: fixture was not replaced", tc.name)
		}
		t.Run(tc.name, func(t *testing.T) {
			report := readQuotaFrom(t, quotaOK(preflight), quotaOK(wallet), quotaOK(tc.summary))
			if report.Status != "partial" || report.ErrorCode != "invalid_response" || report.Plan != nil {
				t.Errorf("invalid summary must leave a partial report with no plan: %+v", report)
			}
			if len(report.Windows) != 0 || len(report.Balances) != 1 ||
				report.Balances[0].ID != "wallet" || report.Balances[0].Unit != "USD" || report.Balances[0].ExactDecimal != "1.25" {
				t.Errorf("invalid summary changed workspace evidence: %+v", report)
			}
		})
	}
}

func TestOpenDesignQuotaWindows(t *testing.T) {
	five := quotaWindow("five-hour", 18000, `"1"`, `"2"`, `"1"`, `null`)
	week := quotaWindow("seven-day", 604800, `"3"`, `"4"`, `"1"`, `"2026-11-01T12:00:00Z"`)
	odd := quotaWindow("odd-policy", 12345, `"5"`, `"10"`, `"5"`, `null`)
	summary := quotaOK(summaryBody())
	wallet := quotaOK(quotaWallet("1.25"))

	first := readQuotaFrom(t, quotaOK(quotaPreflight(t, five, week, odd)), wallet, summary)
	second := readQuotaFrom(t, quotaOK(quotaPreflight(t, odd, week, five)), wallet, summary)
	if len(first.Windows) != 3 || len(second.Windows) != 3 {
		t.Fatalf("windows = %+v / %+v", first.Windows, second.Windows)
	}
	firstIDs := map[string]struct{}{}
	for _, window := range first.Windows {
		firstIDs[window.ID] = struct{}{}
	}
	if _, ok := firstIDs["rolling"]; !ok {
		t.Fatalf("unique 18000 policy id = %v", firstIDs)
	}
	if _, ok := firstIDs["weekly"]; !ok {
		t.Fatalf("unique 604800 policy id = %v", firstIDs)
	}
	wantOdd := "policy-" + quotaPolicyHash("odd-policy")
	if _, ok := firstIDs[wantOdd]; !ok {
		t.Fatalf("unknown duration id = %v, want %q", firstIDs, wantOdd)
	}
	if first.Windows[0].ResetsAt != nil || first.Windows[2].ResetsAt != nil || first.Windows[1].ResetsAt == nil {
		t.Fatalf("reset null was fabricated: %+v", first.Windows)
	}
	if !sameQuotaIDs(first.Windows, second.Windows) {
		t.Fatalf("reordering changed ids: %v / %v", quotaIDs(first.Windows), quotaIDs(second.Windows))
	}

	t.Run("two known duration policies", func(t *testing.T) {
		a := quotaWindow("plan-a", 18000, `"1"`, `"2"`, `"1"`, `null`)
		b := quotaWindow("plan-b", 18000, `"2"`, `"2"`, `"0"`, `null`)
		report := readQuotaFrom(t, quotaOK(quotaPreflight(t, a, b)), wallet, summary)
		if report.Status != "ready" || len(report.Windows) != 2 {
			t.Fatalf("report = %+v", report)
		}
		if report.Windows[0].ID == report.Windows[1].ID || !strings.HasPrefix(report.Windows[0].ID, "rolling-") || !strings.HasPrefix(report.Windows[1].ID, "rolling-") {
			t.Fatalf("known-duration ids = %q / %q", report.Windows[0].ID, report.Windows[1].ID)
		}
		reversed := readQuotaFrom(t, quotaOK(quotaPreflight(t, b, a)), wallet, summary)
		if !sameQuotaIDs(report.Windows, reversed.Windows) {
			t.Fatalf("reordering changed ids: %v / %v", quotaIDs(report.Windows), quotaIDs(reversed.Windows))
		}
		want := []string{"rolling-" + quotaPolicyHash("plan-a"), "rolling-" + quotaPolicyHash("plan-b")}
		sort.Strings(want)
		if got := quotaIDs(report.Windows); !sameStrings(got, want) {
			t.Fatalf("known-duration ids = %v, want %v", got, want)
		}
	})

	t.Run("thirty two accepted", func(t *testing.T) {
		windows := make([]string, 32)
		for i := range windows {
			windows[i] = quotaWindow(fmt.Sprintf("policy-%02d", i), int64(18000+i), `"1"`, `"2"`, `"1"`, `null`)
		}
		report := readQuotaFrom(t, quotaOK(quotaPreflight(t, windows...)), wallet, summary)
		if report.Status != "ready" || len(report.Windows) != 32 {
			t.Fatalf("32 windows = %+v", report)
		}
	})

	t.Run("thirty three rejected", func(t *testing.T) {
		windows := make([]string, 33)
		for i := range windows {
			windows[i] = quotaWindow(fmt.Sprintf("policy-%02d", i), int64(18000+i), `"1"`, `"2"`, `"1"`, `null`)
		}
		report := readQuotaFrom(t, quotaOK(quotaPreflight(t, windows...)), wallet, summary)
		if len(report.Windows) != 0 || report.ErrorCode != "invalid_response" {
			t.Fatalf("33 windows not rejected: %+v", report)
		}
	})

	t.Run("duplicate policy rejected", func(t *testing.T) {
		window := quotaWindow("same-policy", 18000, `"1"`, `"2"`, `"1"`, `null`)
		report := readQuotaFrom(t, quotaOK(quotaPreflight(t, window, window)), wallet, summary)
		if len(report.Windows) != 0 || report.ErrorCode != "invalid_response" {
			t.Fatalf("duplicate policy not rejected: %+v", report)
		}
	})
}

func quotaPolicyHash(policy string) string {
	sum := sha256.Sum256([]byte(policy))
	return hex.EncodeToString(sum[:])[:16]
}

func quotaIDs(windows []quota.Window) []string {
	ids := make([]string, len(windows))
	for i, window := range windows {
		ids[i] = window.ID
	}
	sort.Strings(ids)
	return ids
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameQuotaIDs(a, b []quota.Window) bool {
	return sameStrings(quotaIDs(a), quotaIDs(b))
}

func TestOpenDesignQuotaIdentity(t *testing.T) {
	summary := quotaOK(summaryBody())
	goodPreflight := preflightBody("ws-1", "member-1", "ws-1")
	goodWallet := quotaWallet("1.25")

	cases := []struct {
		name      string
		preflight string
		wallet    string
	}{
		{name: "preflight workspace conflict", preflight: preflightBody("ws-other", "member-1", "ws-other"), wallet: goodWallet},
		{name: "preflight member conflict", preflight: preflightBody("ws-1", "member-other", "ws-1"), wallet: goodWallet},
		{name: "wallet workspace conflict", preflight: goodPreflight, wallet: strings.Replace(goodWallet, `"workspaceId":"ws-1"`, `"workspaceId":"ws-other"`, 1)},
		{name: "wallet member conflict", preflight: goodPreflight, wallet: strings.Replace(goodWallet, `"workspaceMemberId":"member-1"`, `"workspaceMemberId":"member-other"`, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := readQuotaFrom(t, quotaOK(tc.preflight), quotaOK(tc.wallet), summary)
			if report.Status != "unavailable" || report.ErrorCode != "identity_mismatch" {
				t.Fatalf("identity conflict = %+v", report)
			}
			if len(report.Windows) != 0 || len(report.Balances) != 0 || report.Plan != nil || report.UpdatedAt != nil {
				t.Fatalf("identity conflict retained other-side data: %+v", report)
			}
		})
	}
}

func TestOpenDesignQuotaPartial(t *testing.T) {
	preflight := preflightBody("ws-1", "member-1", "ws-1")
	wallet := quotaWallet("1.25")

	t.Run("wallet failure preserves windows", func(t *testing.T) {
		report := readQuotaFrom(t, quotaOK(preflight), quotaFail(http.StatusInternalServerError), quotaOK(summaryBody()))
		if report.Status != "partial" || report.ErrorCode != "upstream_error" || len(report.Windows) != 1 || len(report.Balances) != 0 {
			t.Fatalf("report = %+v", report)
		}
		if report.Windows[0].UpdatedAt == nil || report.UpdatedAt == nil {
			t.Fatalf("independent timestamps missing: %+v", report)
		}
	})

	t.Run("preflight failure preserves wallet", func(t *testing.T) {
		report := readQuotaFrom(t, quotaFail(http.StatusInternalServerError), quotaOK(wallet), quotaOK(summaryBody()))
		if report.Status != "partial" || report.ErrorCode != "upstream_error" || len(report.Windows) != 0 || len(report.Balances) != 1 {
			t.Fatalf("report = %+v", report)
		}
		if report.Balances[0].UpdatedAt == nil || report.UpdatedAt == nil {
			t.Fatalf("independent timestamps missing: %+v", report)
		}
	})

	t.Run("summary failure cannot erase workspaces", func(t *testing.T) {
		report := readQuotaFrom(t, quotaOK(preflight), quotaOK(wallet), quotaFail(http.StatusInternalServerError))
		if report.Status != "partial" || report.ErrorCode != "upstream_error" || len(report.Windows) != 1 || len(report.Balances) != 1 {
			t.Fatalf("summary erased workspace data: %+v", report)
		}
		if report.Windows[0].UpdatedAt == nil || report.Balances[0].UpdatedAt == nil {
			t.Fatalf("independent timestamps missing: %+v", report)
		}
	})

	t.Run("workspace auth rejects whole account", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			report := readQuotaFrom(t, quotaFail(status), quotaOK(wallet), quotaOK(summaryBody()))
			if len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil || report.Plan != nil {
				t.Fatalf("%d retained data: %+v", status, report)
			}
			// A rejected credential and a credential without workspace scope are
			// both authoritative reauthorization states, never a retryable outage.
			if report.Status != "auth_required" {
				t.Fatalf("%d status=%+v", status, report)
			}
			if status == http.StatusUnauthorized && report.ErrorCode != "auth_required" {
				t.Fatalf("401 = %+v", report)
			}
			if status == http.StatusForbidden && report.ErrorCode != "forbidden" {
				t.Fatalf("403 = %+v", report)
			}
		}
	})

	t.Run("summary auth is only supplementary", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			report := readQuotaFrom(t, quotaOK(preflight), quotaOK(wallet), quotaFail(status))
			if report.Status != "partial" || len(report.Windows) != 1 || len(report.Balances) != 1 || report.ErrorCode != "auth_required" && report.ErrorCode != "forbidden" {
				t.Fatalf("summary %d erased verified workspace data: %+v", status, report)
			}
		}
	})
}

func TestOpenDesignQuotaNoPlan(t *testing.T) {
	preflight := strings.Replace(quotaPreflight(t), `"eligible": true`, `"eligible": false`, 1)
	if preflight == quotaPreflight(t) {
		t.Fatal("eligible fixture was not replaced")
	}
	report := readQuotaFrom(t, quotaOK(preflight), quotaOK(quotaWallet("0.0000")), quotaOK(summaryBody()))
	if report.Status != "ready" || len(report.Windows) != 0 || len(report.Balances) != 1 {
		t.Fatalf("no-plan report = %+v", report)
	}
	if report.Status == "auth_required" || report.Status == "no_subscription" {
		t.Fatalf("no-plan looked like auth failure: %+v", report)
	}
	wallet := report.Balances[0]
	if wallet.ID != "wallet" || wallet.Unit != "USD" || wallet.ExactDecimal != "0.0000" || wallet.Remaining != nil {
		t.Fatalf("zero wallet = %+v", wallet)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "unlimited") {
		t.Fatalf("no-plan report claimed unlimited quota: %s", raw)
	}
}

func TestOpenDesignQuotaInvalidCounts(t *testing.T) {
	wallet := quotaOK(quotaWallet("1.25"))
	summary := quotaOK(summaryBody())

	for _, tc := range []struct {
		name   string
		window string
	}{
		{"missing used", `{"policyId":"p","durationSeconds":18000,"resetMode":"anchored_recurring","limitCredits":"10","remainingCredits":"10"}`},
		{"null used", quotaWindow("p", 18000, `null`, `"10"`, `"10"`, `null`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := readQuotaFrom(t, quotaOK(quotaPreflight(t, tc.window)), wallet, summary)
			if report.Status != "partial" || len(report.Windows) != 1 {
				t.Fatalf("report = %+v", report)
			}
			window := report.Windows[0]
			if window.Used != nil || window.UsedExact != "" {
				t.Fatalf("unknown used fabricated: %+v", window)
			}
			if window.Limit == nil || *window.Limit != 10 || window.Remaining == nil || *window.Remaining != 10 {
				t.Fatalf("known counts lost: %+v", window)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		window string
	}{
		{"negative", quotaWindow("p", 18000, `"-1"`, `"10"`, `"10"`, `null`)},
		{"nondecimal", quotaWindow("p", 18000, `"1.5"`, `"10"`, `"10"`, `null`)},
		{"zero limit", quotaWindow("p", 18000, `"1"`, `"0"`, `"0"`, `null`)},
		{"remaining over limit", quotaWindow("p", 18000, `"1"`, `"10"`, `"11"`, `null`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := readQuotaFrom(t, quotaOK(quotaPreflight(t, tc.window)), wallet, summary)
			if report.ErrorCode != "invalid_response" || len(report.Windows) != 0 {
				t.Fatalf("invalid count accepted: %+v", report)
			}
			for _, window := range report.Windows {
				if window.Used != nil || window.Limit != nil || window.Remaining != nil {
					t.Fatalf("invalid count fabricated zero: %+v", window)
				}
			}
		})
	}
}

// TestBoundaryFixtureMatchesProducer pins tests/fixtures/quota/opendesign-boundary.json
// to the real producer. The GUI decoder test consumes the same file, so a
// producer change that the TypeScript side cannot decode fails here first. The
// fixture covers the numeric ceiling (2^53-1 exact, 2^53 and 2^53+1 null), a
// 101-digit count and a 93-character tiny decimal, all permitted because the
// only bound on these strings is the 64 KiB public response limit.
func TestBoundaryFixtureMatchesProducer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "quota", "opendesign-boundary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Upstream struct {
			Preflight string `json:"preflight"`
			Wallet    string `json:"wallet"`
			Summary   string `json:"summary"`
		} `json:"upstream"`
		Report   json.RawMessage   `json:"report"`
		Exact    map[string]string `json:"exact"`
		Config   string            `json:"config"`
		Binding  string            `json:"binding"`
		Provider string            `json:"provider"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	report := readQuotaFrom(t, quotaOK(fixture.Upstream.Preflight), quotaOK(fixture.Upstream.Wallet), quotaOK(fixture.Upstream.Summary))
	report.Provider = fixture.Provider
	report.ConfigRevision = fixture.Config
	report.BindingRevision = fixture.Binding
	// The fixture pins the wall-clock stamps; only the producer-derived values
	// are under test here.
	report.CheckedAt = *fixtureStamp(t, fixture.Report, "checked_at")
	report.UpdatedAt = fixtureOptionalStamp(t, fixture.Report, "updated_at")
	windowsInFixture := fixtureWindows(t, fixture.Report)
	if len(windowsInFixture) != len(report.Windows) {
		t.Fatalf("fixture windows=%d producer windows=%d", len(windowsInFixture), len(report.Windows))
	}
	for i := range report.Windows {
		report.Windows[i].UpdatedAt = fixtureOptionalStamp(t, windowsInFixture[i], "updated_at")
	}
	balancesInFixture := fixtureBalances(t, fixture.Report)
	if len(balancesInFixture) != len(report.Balances) {
		t.Fatalf("fixture balances=%d producer balances=%d", len(balancesInFixture), len(report.Balances))
	}
	for i := range report.Balances {
		report.Balances[i].UpdatedAt = fixtureOptionalStamp(t, balancesInFixture[i], "updated_at")
	}
	produced, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(fixture.Report, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(produced, &got); err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("producer drifted from the committed boundary fixture:\nproduced=%s\nfixture =%s", gotJSON, wantJSON)
	}

	// The covered boundary values are exactly the reviewed ones.
	windows := report.Windows
	if len(windows) != 3 {
		t.Fatalf("windows=%+v", windows)
	}
	if windows[0].UsedExact != fixture.Exact["max_safe"] || windows[0].Used == nil || *windows[0].Used != 9007199254740991 {
		t.Fatalf("2^53-1 window=%+v", windows[0])
	}
	if windows[1].UsedExact != fixture.Exact["above_max"] || windows[1].Used != nil {
		t.Fatalf("2^53 window=%+v", windows[1])
	}
	if windows[1].LimitExact != fixture.Exact["above_max_plus_one"] || windows[1].Limit != nil {
		t.Fatalf("2^53+1 window=%+v", windows[1])
	}
	if windows[2].UsedExact != fixture.Exact["long_digits"] || len(windows[2].UsedExact) <= 80 || windows[2].LimitExact != fixture.Exact["long_digits_limit"] || windows[2].Used != nil || windows[2].Limit != nil {
		t.Fatalf("long-digit window=%+v", windows[2])
	}
	if len(report.Balances) != 1 || report.Balances[0].ExactDecimal != fixture.Exact["tiny_decimal"] || len(report.Balances[0].ExactDecimal) <= 80 || report.Balances[0].Remaining != nil {
		t.Fatalf("tiny decimal wallet=%+v", report.Balances)
	}
}

func fixtureWindows(t *testing.T, report json.RawMessage) []json.RawMessage {
	t.Helper()
	var decoded struct {
		Windows []json.RawMessage `json:"windows"`
	}
	if err := json.Unmarshal(report, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Windows
}

func fixtureBalances(t *testing.T, report json.RawMessage) []json.RawMessage {
	t.Helper()
	var decoded struct {
		Balances []json.RawMessage `json:"balances"`
	}
	if err := json.Unmarshal(report, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Balances
}

func fixtureStamp(t *testing.T, value json.RawMessage, field string) *time.Time {
	t.Helper()
	stamp := fixtureOptionalStamp(t, value, field)
	if stamp == nil {
		t.Fatalf("fixture %s is missing", field)
	}
	return stamp
}

// fixtureOptionalStamp reads one RFC3339 field from the committed fixture.
func fixtureOptionalStamp(t *testing.T, value json.RawMessage, field string) *time.Time {
	t.Helper()
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(value, &decoded); err != nil {
		t.Fatal(err)
	}
	raw, ok := decoded[field]
	if !ok || string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		t.Fatal(err)
	}
	stamp, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatal(err)
	}
	return &stamp
}
