package opendesign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"math/big"
	"time"

	"sluice/internal/quota"
)

// ReadQuota normalizes one verified OpenDesign binding into the public quota
// projection. Workspace reads remain presentation data only; the account summary
// can add plan metadata but never replace a workspace window or wallet.
func ReadQuota(ctx context.Context, client *Client, binding Binding) quota.Report {
	checkedAt := time.Now().UTC()
	report := quota.Report{
		Provider:        binding.Identity.Provider,
		Vendor:          "opendesign",
		ConfigRevision:  binding.Identity.ConfigRevision,
		BindingRevision: binding.Revision,
		Status:          "unavailable",
		CheckedAt:       checkedAt,
		Windows:         []quota.Window{},
		Balances:        []quota.Balance{},
	}
	if client == nil {
		report.ErrorCode = CodeInvalidRequest
		return report
	}
	billing := client.ReadBilling(ctx, binding)

	// Identity is account-wide. One side cannot make a conflicted account usable,
	// and neither can a summary that is scoped above the workspace.
	for _, code := range []string{billing.PreflightErrorCode, billing.WalletErrorCode} {
		if code == CodeIdentityMismatch {
			return opendesignQuotaFailure(report, "unavailable", code)
		}
	}
	// A rejected workspace credential is authoritative for the whole account: a
	// missing scope (403) is as unusable as a rejected login (401), so both clear
	// every displayable value and ask for a new login instead of looking like a
	// temporary outage the GUI would retry.
	for _, code := range []string{billing.PreflightErrorCode, billing.WalletErrorCode} {
		switch code {
		case CodeAuthRequired, CodeForbidden:
			return opendesignQuotaFailure(report, "auth_required", code)
		}
	}

	var codingPlan *CodingPlan
	if billing.Preflight != nil {
		codingPlan = billing.Preflight.CodingPlan
	}
	windows, incomplete, windowCode := opendesignQuotaWindows(codingPlan, billing.PreflightAt)
	preflightOK := windowCode == "" && billing.Preflight != nil && billing.PreflightErrorCode == ""
	walletOK := billing.Wallet != nil && billing.WalletErrorCode == ""
	summaryOK := billing.Summary != nil && billing.SummaryErrorCode == ""
	if !preflightOK && !walletOK {
		code := billing.PreflightErrorCode
		if code == "" {
			code = windowCode
		}
		if code == "" {
			code = billing.WalletErrorCode
		}
		if code == "" {
			code = CodeInvalidResponse
		}
		return opendesignQuotaFailure(report, opendesignQuotaStatus(code), code)
	}

	if windows == nil {
		windows = []quota.Window{}
	}
	report.Windows = windows
	if walletOK {
		report.Balances = append(report.Balances, opendesignQuotaWallet(billing.Wallet, billing.WalletAt))
	}
	report.Plan = opendesignQuotaPlan(billing.Summary)

	report.Status = "ready"
	if !preflightOK || !walletOK || !summaryOK || incomplete {
		report.Status = "partial"
	}
	switch {
	case billing.PreflightErrorCode != "":
		report.ErrorCode = billing.PreflightErrorCode
	case windowCode != "":
		report.ErrorCode = windowCode
	case billing.WalletErrorCode != "":
		report.ErrorCode = billing.WalletErrorCode
	case billing.SummaryErrorCode != "":
		report.ErrorCode = billing.SummaryErrorCode
	}
	report.UpdatedAt = opendesignQuotaLatest(
		billing.PreflightAt,
		billing.WalletAt,
		billing.SummaryAt,
	)
	return report
}

func opendesignQuotaStatus(code string) string {
	if code == CodeAuthRequired {
		return "auth_required"
	}
	return "unavailable"
}

func opendesignQuotaFailure(report quota.Report, status, code string) quota.Report {
	report.Status = status
	report.ErrorCode = code
	report.Plan = nil
	report.Windows = []quota.Window{}
	report.Balances = []quota.Balance{}
	report.UpdatedAt = nil
	return report
}

func opendesignQuotaWindows(plan *CodingPlan, at time.Time) ([]quota.Window, bool, string) {
	if plan == nil {
		return []quota.Window{}, false, ""
	}
	if len(plan.Windows) > maxWindows {
		return nil, false, CodeInvalidResponse
	}
	ids, code := opendesignWindowIDs(plan.Windows)
	if code != "" {
		return nil, false, code
	}
	windows := make([]quota.Window, 0, len(plan.Windows))
	incomplete := false
	for i, item := range plan.Windows {
		used, ok := opendesignExactUint(item.UsedCredits)
		if !ok {
			return nil, false, CodeInvalidResponse
		}
		limit, ok := opendesignExactUint(item.LimitCredits)
		if !ok || (limit != nil && limit.Sign() <= 0) {
			return nil, false, CodeInvalidResponse
		}
		remaining, ok := opendesignExactUint(item.RemainingCredits)
		if !ok || (limit != nil && remaining != nil && remaining.Cmp(limit) > 0) {
			return nil, false, CodeInvalidResponse
		}
		if used == nil || limit == nil || remaining == nil {
			incomplete = true
		}
		duration := item.DurationSeconds
		window := quota.Window{
			ID:              ids[i],
			Unit:            "credits",
			DurationSeconds: &duration,
			ResetMode:       item.ResetMode,
			ResetsAt:        opendesignQuotaTime(item.ResetsAt),
		}
		if !at.IsZero() {
			stamp := at.UTC()
			window.UpdatedAt = &stamp
		}
		if item.UsedCredits != nil {
			window.UsedExact = *item.UsedCredits
			window.Used = opendesignQuotaFloat(used)
		}
		if item.LimitCredits != nil {
			window.LimitExact = *item.LimitCredits
			window.Limit = opendesignQuotaFloat(limit)
		}
		if item.RemainingCredits != nil {
			window.RemainingExact = *item.RemainingCredits
			window.Remaining = opendesignQuotaFloat(remaining)
		}
		window.UsedPercent = opendesignQuotaPercent(used, limit)
		windows = append(windows, window)
	}
	return windows, incomplete, ""
}

func opendesignWindowIDs(windows []PlanWindow) ([]string, string) {
	counts := make(map[int64]int, len(windows))
	policies := make(map[string]struct{}, len(windows))
	for _, window := range windows {
		if _, duplicate := policies[window.PolicyID]; duplicate {
			return nil, CodeInvalidResponse
		}
		policies[window.PolicyID] = struct{}{}
		counts[window.DurationSeconds]++
	}
	ids := make([]string, len(windows))
	seen := make(map[string]struct{}, len(windows))
	for i, window := range windows {
		hash := opendesignPolicyHash(window.PolicyID)
		var id string
		switch window.DurationSeconds {
		case 18000:
			id = "rolling"
		case 604800:
			id = "weekly"
		default:
			id = "policy-" + hash
		}
		if (window.DurationSeconds == 18000 || window.DurationSeconds == 604800) && counts[window.DurationSeconds] > 1 {
			id += "-" + hash
		}
		if _, collision := seen[id]; collision {
			return nil, CodeInvalidResponse
		}
		seen[id] = struct{}{}
		ids[i] = id
	}
	return ids, ""
}

func opendesignPolicyHash(policyID string) string {
	sum := sha256.Sum256([]byte(policyID))
	return hex.EncodeToString(sum[:])[:16]
}

// opendesignMaxSafeInteger is the largest integer a JavaScript number represents
// exactly (Number.MAX_SAFE_INTEGER, 2^53-1). Anything above it keeps only the
// exact decimal string and reports the numeric projection as null.
var opendesignMaxSafeInteger = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 53), big.NewInt(1))

func opendesignExactUint(value *string) (*big.Int, bool) {
	if value == nil {
		return nil, true
	}
	number, ok := new(big.Int).SetString(*value, 10)
	if !ok || number.Sign() < 0 {
		return nil, false
	}
	return number, true
}

func opendesignQuotaFloat(value *big.Int) *float64 {
	if value == nil || value.Cmp(opendesignMaxSafeInteger) > 0 {
		return nil
	}
	number, _ := new(big.Float).SetInt(value).Float64()
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return nil
	}
	return &number
}

func opendesignQuotaPercent(used, limit *big.Int) *float64 {
	if used == nil || limit == nil || limit.Sign() <= 0 {
		return nil
	}
	hundred := big.NewRat(100, 1)
	percent := new(big.Rat).SetFrac(used, limit)
	percent.Mul(percent, hundred)
	switch {
	case percent.Cmp(hundred) >= 0:
		value := 100.0
		return &value
	case percent.Sign() <= 0:
		value := 0.0
		return &value
	}
	value, _ := percent.Float64()
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

func opendesignQuotaWallet(wallet *WalletBalance, at time.Time) quota.Balance {
	balance := quota.Balance{ID: "wallet", Unit: "USD", ExactDecimal: wallet.BalanceUSD}
	if !at.IsZero() {
		stamp := at.UTC()
		balance.UpdatedAt = &stamp
	}
	return balance
}

func opendesignQuotaPlan(summary *BillingSummary) *quota.Plan {
	if summary == nil || summary.MembershipTier == "" {
		return nil
	}
	return &quota.Plan{
		ID:        summary.MembershipTier,
		ResetsAt:  opendesignQuotaTime(summary.SubscriptionCurrentPeriodEnd),
		AutoRenew: quota.AutoRenew(summary.SubscriptionStatus, summary.SubscriptionCancelAtPeriodEnd),
	}
}

func opendesignQuotaTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	stamp := value.UTC()
	return &stamp
}

func opendesignQuotaLatest(stamps ...time.Time) *time.Time {
	var latest time.Time
	for _, stamp := range stamps {
		if stamp.After(latest) {
			latest = stamp
		}
	}
	if latest.IsZero() {
		return nil
	}
	latest = latest.UTC()
	return &latest
}
