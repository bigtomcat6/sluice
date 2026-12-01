package quota

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Exhaustion is a presentation-only projection of an observed report. It never
// gates routing, admission or a vendor request by itself.
type Exhaustion struct {
	Windows  []string   `json:"windows"`
	ResetsAt *time.Time `json:"resets_at"`
}

// ExhaustionOf derives the strict exhaustion projection from one report. Only a
// ready/partial observation is eligible; failed, stale and unsupported reports
// stay explicit rather than reviving an older badge. A window drives the badge
// when the vendor marks it limited, or when a vendor-owned positive limit has no
// remaining units. A manual local limit is display-only: its replaced numeric
// limit and remainder are ignored, while the vendor stop captured before that
// replacement still counts. An informational display-only window and a reset
// that has already passed are ignored. CommandCode reports its monthly
// entitlement as balances instead, so a plan plus explicitly known empty
// monthly, purchased and free balances contributes one "monthly" window at the
// plan reset. The projected reset is the latest reset among the exhausted
// windows, or unknown when any exhausted window has no reset.
func ExhaustionOf(r Report, now time.Time) *Exhaustion {
	return exhaustionOf(r, now, exhaustionMode{})
}

// ExhaustionOfWithMargin applies the same projection with a percentage-point
// allowance for evidence that a real denial only needs explaining. A
// vendor-owned positive limit is also exhausted when its remaining units are at
// or below limit*marginPct/100, or when its used_percent is at or above
// 100-marginPct. Every exemption, reset guard and aggregation rule is shared
// with the strict rule, and a margin that is not positive is exactly the
// strict rule. This is still never a routing decision: callers must have their
// own real rejection before using a widened projection.
func ExhaustionOfWithMargin(r Report, now time.Time, marginPct float64) *Exhaustion {
	return exhaustionOf(r, now, exhaustionMode{marginPct: marginPct})
}

// NearlyExhaustedOf is the widened projection for ambiguous repeated-failure
// confirmation. It reuses every strict rule and exemption, and additionally
// counts a vendor-owned positive limit whose remaining units are strictly below
// thresholdPct percent of the limit (or whose used_percent is strictly above
// 100-thresholdPct). It never turns an unknown amount, a manual local cap, an
// informational window or an already passed reset into exhaustion. A
// CommandCode monthly balance is compared with the plan's documented monthly
// credit allowance; the badge and report percentages are never widened. This is
// not a badge and never a decision by itself: callers must have their own
// consecutive real rejections before using it.
func NearlyExhaustedOf(r Report, now time.Time, thresholdPct float64) *Exhaustion {
	return exhaustionOf(r, now, exhaustionMode{marginPct: thresholdPct, strict: true})
}

// exhaustionMode selects the strict (zero) rule, the inclusive margin rule or
// the strict below-threshold rule. All three share one projection so an
// exemption can never drift between the badge and a confirmation path.
type exhaustionMode struct {
	marginPct float64
	// strict selects strict "<" comparisons for the repeated-failure tier.
	// The badge and the one-failure tier keep their inclusive rules.
	strict bool
}

func (m exhaustionMode) positive() bool {
	return m.marginPct > 0 && !math.IsNaN(m.marginPct) && !math.IsInf(m.marginPct, 0)
}

func exhaustionOf(r Report, now time.Time, mode exhaustionMode) *Exhaustion {
	if r.Status != "ready" && r.Status != "partial" {
		return nil
	}
	if zroHasRemainingAllowance(r) || opendesignHasWallet(r) {
		return nil
	}
	out := Exhaustion{Windows: []string{}}
	missingReset := false
	mergeReset := func(resetsAt *time.Time) {
		if resetsAt == nil {
			missingReset = true
			return
		}
		reset := resetsAt.UTC()
		if out.ResetsAt == nil || reset.After(*out.ResetsAt) {
			out.ResetsAt = &reset
		}
	}
	add := func(id string, resetsAt *time.Time) {
		out.Windows = append(out.Windows, id)
		mergeReset(resetsAt)
	}
	for _, window := range r.Windows {
		// An informational window is display-only: the saved credential does
		// not spend that allowance, so it can never satisfy a hard stop.
		if window.Informational {
			continue
		}
		if !windowExhausted(window, r.Vendor, now, mode) {
			continue
		}
		add(window.ID, window.ResetsAt)
	}
	// CommandCode reports no monthly window, so the balance rule supplies the
	// monthly entry and its plan reset; an existing monthly window is not part
	// of that vendor's report.
	if commandCodeMonthlyExhausted(r, now, mode) {
		add("monthly", r.Plan.ResetsAt)
	}
	if len(out.Windows) == 0 {
		return nil
	}
	if missingReset {
		out.ResetsAt = nil
	}
	return &out
}

func windowExhausted(window Window, vendor string, now time.Time, mode exhaustionMode) bool {
	if window.Informational {
		return false
	}
	if window.ResetsAt != nil && !window.ResetsAt.After(now) {
		return false
	}
	// Mistral's monthly budget can be exceeded with pay-as-you-go on, and an
	// enabled or unknown state is not a reported hard stop. Only an explicit
	// payg_enabled:false lets numeric exhaustion count.
	if vendor == "mistral" && (window.PaygEnabled == nil || *window.PaygEnabled) {
		return false
	}
	if window.Limited != nil && *window.Limited {
		return true
	}
	// A manual AMD display cap is not a vendor enforcement boundary. It can
	// never satisfy the numeric branch; the vendor-limited marker above still
	// stands on its own, and the projection's captured vendor evidence is the
	// remaining source for a window whose numbers were replaced locally.
	if window.LimitSource == "local" {
		return window.vendorExhausted
	}
	if !windowLimitPositive(window) {
		return false
	}
	if windowRemainingEmpty(window) {
		return true
	}
	if !mode.positive() {
		return false
	}
	// The widened branches only reach a vendor-owned positive limit; they never
	// turn an unknown amount or percentage into exhaustion.
	return windowUsedPercentBeyond(window, 100-mode.marginPct, mode.strict) ||
		windowRemainingBeyond(window, mode.marginPct, mode.strict)
}

// windowLimitPositive and windowRemainingEmpty prefer the exact decimal strings
// OpenDesign uses above the JavaScript-safe range, where the float projection is
// intentionally absent. Each falls back to the numeric projection when its exact
// value is unavailable; a malformed exact value stays unknown.
func windowLimitPositive(window Window) bool {
	if window.LimitExact != "" {
		limit, ok := new(big.Int).SetString(window.LimitExact, 10)
		return ok && limit.Sign() > 0
	}
	return window.Limit != nil && *window.Limit > 0
}

func windowRemainingEmpty(window Window) bool {
	if window.RemainingExact != "" {
		remaining, ok := new(big.Int).SetString(window.RemainingExact, 10)
		return ok && remaining.Sign() <= 0
	}
	return window.Remaining != nil && *window.Remaining <= 0
}

// windowUsedPercentBeyond reads the exact source ratio when a reader retained
// it, so a float projection that rounded just below or above the boundary does
// not decide the allowance. Otherwise it uses the finite, vendor-clamped
// percent. strict selects ">" instead of ">=".
func windowUsedPercentBeyond(window Window, threshold float64, strict bool) bool {
	if used, limit, present, ok := windowMarginSource(window); present {
		if !ok {
			return false
		}
		thresholdRat, thresholdOK := decimalRat(threshold)
		if !thresholdOK {
			return false
		}
		actual := new(big.Rat).Mul(used, big.NewRat(100, 1))
		bound := new(big.Rat).Mul(thresholdRat, limit)
		if strict {
			return actual.Cmp(bound) > 0
		}
		return actual.Cmp(bound) >= 0
	}
	if window.UsedPercent == nil || !validNumber(*window.UsedPercent) {
		return false
	}
	if strict {
		return *window.UsedPercent > threshold
	}
	return *window.UsedPercent >= threshold
}

// windowMarginSource returns the exact source values retained by a reader when
// present. present=false means the report carried no source decimals and the
// caller may use its exact metadata or float projection; present=true with
// ok=false is malformed and must not claim exhaustion.
func windowMarginSource(window Window) (used, limit *big.Rat, present, ok bool) {
	if window.usedSource == "" && window.limitSource == "" {
		return nil, nil, false, false
	}
	used, usedOK := new(big.Rat).SetString(window.usedSource)
	limit, limitOK := new(big.Rat).SetString(window.limitSource)
	if !usedOK || !limitOK || limit.Sign() <= 0 {
		return nil, nil, true, false
	}
	return used, limit, true, true
}

// windowRemainingBeyond compares remaining units against the same positive
// limit the strict rule already accepted. Exact source values from the reader
// are preferred; exact decimal strings stay exact; float-only projections are
// read as their shortest decimal values so a decimal 0.1 of 10 compares equal
// to an exact 1% threshold instead of inheriting 0.1's binary expansion. An
// unknown or malformed amount never claims exhaustion. strict selects "<"
// instead of "<=".
func windowRemainingBeyond(window Window, pct float64, strict bool) bool {
	pctRat, pctOK := decimalRat(pct)
	if !pctOK {
		return false
	}
	if used, limit, present, ok := windowMarginSource(window); present {
		if !ok {
			return false
		}
		remaining := new(big.Rat).Sub(limit, used)
		allowance := new(big.Rat).Mul(pctRat, limit)
		allowance.Quo(allowance, big.NewRat(100, 1))
		if strict {
			return remaining.Cmp(allowance) < 0
		}
		return remaining.Cmp(allowance) <= 0
	}
	remaining, remainingOK := reportRat(window.RemainingExact, window.Remaining)
	if !remainingOK {
		return false
	}
	limit, limitOK := reportRat(window.LimitExact, window.Limit)
	if !limitOK || limit.Sign() <= 0 {
		return false
	}
	// remaining/limit below or at pct/100, with the limit known positive.
	allowance := new(big.Rat).Mul(pctRat, limit)
	allowance.Quo(allowance, big.NewRat(100, 1))
	if strict {
		return remaining.Cmp(allowance) < 0
	}
	return remaining.Cmp(allowance) <= 0
}

func reportRat(exact string, numeric *float64) (*big.Rat, bool) {
	if exact != "" {
		value, ok := new(big.Rat).SetString(exact)
		return value, ok
	}
	if numeric == nil {
		return nil, false
	}
	return decimalRat(*numeric)
}

func decimalRat(value float64) (*big.Rat, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, false
	}
	valueRat, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'f', -1, 64))
	return valueRat, ok
}

// commandCodeMonthlyExhausted projects the plan's monthly credit balance. The
// strict rule keeps its documented hard stop: a plan plus explicitly known,
// empty monthly, purchased and free balances. A positive mode adds the
// repeated-failure allowance: purchased and free stay empty (a positive side
// balance is spendable allowance), while the monthly balance is compared with
// the plan's documented monthly credit allowance. Unknown plans keep only the
// strict rule, and a positive or unknown purchased/free balance never qualifies.
// A plan reset that has already passed is ignored like any other reset.
func commandCodeMonthlyExhausted(r Report, now time.Time, mode exhaustionMode) bool {
	if r.Vendor != "commandcode" || r.Plan == nil {
		return false
	}
	if r.Plan.ResetsAt != nil && !r.Plan.ResetsAt.After(now) {
		return false
	}
	empty := true
	for _, id := range []string{"monthly", "purchased", "free"} {
		if !balanceExhausted(r, id) {
			empty = false
			break
		}
	}
	if empty {
		return true
	}
	if !mode.strict || !mode.positive() {
		// The badge and the one-failure tier keep the established empty-balance
		// rule; only the repeated-failure tier compares the monthly balance
		// with the plan's monthly credit allowance.
		return false
	}
	if !balanceExhausted(r, "purchased") || !balanceExhausted(r, "free") {
		return false
	}
	monthly, ok := balanceRemaining(r, "monthly")
	if !ok || monthly.Sign() <= 0 {
		return false
	}
	allowance, ok := commandCodeMonthlyAllowance(r.Plan.ID)
	if !ok {
		return false
	}
	allowanceRat, ok := decimalRat(allowance)
	if !ok {
		return false
	}
	thresholdPct, ok := decimalRat(mode.marginPct)
	if !ok {
		return false
	}
	allowanceBound := new(big.Rat).Mul(allowanceRat, thresholdPct)
	allowanceBound.Quo(allowanceBound, big.NewRat(100, 1))
	return monthly.Cmp(allowanceBound) < 0
}

// commandCodeMonthlyAllowance maps the plan ids CommandCode's subscription
// endpoint reports to the monthly credits those plans grant. These are the
// vendor CLI's documented plan allowances. The fixed 70-credit baseline shown
// by the GUI remains a provisional display estimate and is not used here: an
// unknown plan gets no numeric monthly rule rather than a guessed denominator.
func commandCodeMonthlyAllowance(planID string) (float64, bool) {
	id := strings.ToLower(strings.ReplaceAll(planID, "_", "-"))
	// The subscription endpoint reports the plan with its billing cadence suffix.
	// Only the verified monthly suffix is stripped; any other suffix stays
	// unknown rather than guessing a denominator.
	id = strings.TrimSuffix(id, "-monthly")
	switch id {
	case "individual-go":
		return 10, true
	case "individual-pro":
		return 30, true
	case "individual-pro-v1":
		return 80, true
	case "individual-goat":
		return 70, true
	case "individual-max":
		return 150, true
	case "individual-ultra":
		return 300, true
	case "teams-pro":
		return 40, true
	}
	return 0, false
}

func balanceExhausted(r Report, id string) bool {
	amount, ok := balanceRemaining(r, id)
	return ok && amount.Sign() <= 0
}

// CommandCodeMonthlyHasRecoveryEvidence reports whether a partial recheck can
// re-judge the monthly entitlement. Unknown or malformed balances are not
// proof of recovery, but a positive side balance is independently spendable.
func CommandCodeMonthlyHasRecoveryEvidence(r Report) bool {
	purchased, purchasedOK := balanceRemaining(r, "purchased")
	free, freeOK := balanceRemaining(r, "free")
	if (purchasedOK && purchased.Sign() > 0) || (freeOK && free.Sign() > 0) {
		return true
	}
	_, monthlyOK := balanceRemaining(r, "monthly")
	return r.Plan != nil && monthlyOK && purchasedOK && freeOK
}

func balanceRemaining(r Report, id string) (*big.Rat, bool) {
	for _, balance := range r.Balances {
		if balance.ID != id {
			continue
		}
		return reportRat(balance.ExactDecimal, balance.Remaining)
	}
	return nil, false
}

// Zro keeps the free percentage, paid plan allowance and usage packs as separate
// buckets. A plan with quota left or a positive purchased pack means the account
// still has paid allowance, so an exhausted free window alone is not a badge.
func zroHasRemainingAllowance(r Report) bool {
	if r.Vendor != "zro" {
		return false
	}
	for _, window := range r.Windows {
		if window.ID == "plan" && window.Remaining != nil && *window.Remaining > 0 {
			return true
		}
	}
	for _, balance := range r.Balances {
		if balance.ID == "purchased" && balance.Remaining != nil && *balance.Remaining > 0 {
			return true
		}
	}
	return false
}

// OpenDesign's wallet is an independent USD balance; its numeric projection is
// null and the exact decimal keeps the precise amount. Only a positive wallet
// exempts an exhausted workspace window.
func opendesignHasWallet(r Report) bool {
	if r.Vendor != "opendesign" {
		return false
	}
	for _, balance := range r.Balances {
		if balance.ID != "wallet" {
			continue
		}
		if balance.ExactDecimal != "" {
			amount, ok := new(big.Rat).SetString(balance.ExactDecimal)
			if ok && amount.Sign() > 0 {
				return true
			}
			continue
		}
		if balance.Remaining != nil && *balance.Remaining > 0 {
			return true
		}
	}
	return false
}
