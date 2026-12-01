package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"sluice/internal/mistralkey"
)

const (
	mistralWhoamiURL       = "https://console.mistral.ai/api/vibe/whoami"
	mistralBudgetURL       = "https://api.mistral.ai/v1/billing/budget"
	mistralSubscriptionURL = "https://api.mistral.ai/v1/billing/subscription"
)

// MistralKeyKind performs the one fixed whoami lookup used by the request
// attribution registry. It shares the service's outbound client, proxy rule
// and timeout; no key, response body or error text escapes this method.
func (s *Service) MistralKeyKind(ctx context.Context, key string) (string, error) {
	b, code, _ := s.fetchDirectStatus(ctx, mistralWhoamiURL, key)
	if code != "" {
		return "", errors.New(code)
	}
	kind, ok := readMistralWhoamiKind(b)
	if !ok {
		return "", errors.New("invalid_response")
	}
	return kind, nil
}

// readMistralWhoamiKind extracts only the two billing kinds this feature can
// act on. A missing, empty or unknown plan type is not a usable answer.
func readMistralWhoamiKind(b []byte) (string, bool) {
	var whoami struct {
		PlanType *string `json:"plan_type"`
	}
	if json.Unmarshal(b, &whoami) != nil || whoami.PlanType == nil {
		return "", false
	}
	kind := strings.ToLower(strings.TrimSpace(*whoami.PlanType))
	if kind != "chat" && kind != "api" {
		return "", false
	}
	return kind, true
}

// mistralPlanTitles are the billing plan names the console reports, as Vibe
// titles them. An unknown name is omitted rather than shown verbatim.
var mistralPlanTitles = map[string]string{
	"FREE":       "Free",
	"INDIVIDUAL": "Pro",
	"EDU":        "Student",
	"TEAM":       "Team",
}

type mistralBudgetDetail struct {
	UsagePercentage *float64
	InitialBudget   float64
	Currency        string
	ResetsAt        *time.Time
	PaygEnabled     *bool
	CurrencyInvalid bool
	ResetInvalid    bool
	PaygInvalid     bool
}

type mistralSubscriptionDetail struct {
	PlanName        *string
	PaygEnabled     *bool
	VibePaygEnabled *bool
}

// mistral reads both monthly allowances for the saved inference key. whoami
// names which organization budget that key's kind spends, and only that budget
// can be a hard stop. The other budget, when it exists with a positive
// allowance, is appended as a display-only informational window. The budget and
// the optional subscription are independent fixed requests, and only chat/api
// kinds have a budget at all.
func (s *Service) mistral(ctx context.Context, r Report, key string) Report {
	b, code, status := s.fetchDirectStatus(ctx, mistralWhoamiURL, key)
	if code != "" {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return applyError(r, "auth_required")
		}
		return applyError(r, code)
	}
	var whoami struct {
		PlanType *string `json:"plan_type"`
	}
	if json.Unmarshal(b, &whoami) != nil || whoami.PlanType == nil {
		return applyError(r, "invalid_response")
	}
	kind := strings.ToLower(strings.TrimSpace(*whoami.PlanType))
	if kind == "" {
		return applyError(r, "invalid_response")
	}
	if kind != "chat" && kind != "api" {
		return applyError(r, "no_subscription")
	}
	mistralkey.Remember(key, kind)

	b, code, status = s.fetchDirectStatus(ctx, mistralBudgetURL, key)
	if code != "" {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return applyError(r, "auth_required")
		}
		return applyError(r, code)
	}
	detail, informational, ok := readMistralBudgets(b, kind)
	if !ok {
		return applyError(r, "invalid_response")
	}
	if detail == nil {
		return applyError(r, "no_subscription")
	}

	windowID := "monthly-vibe"
	if kind == "api" {
		windowID = "monthly-studio"
	}
	bad := false
	var subscription *mistralSubscriptionDetail
	var subscriptionErr string
	if sb, subCode, subStatus := s.fetchDirectStatus(ctx, mistralSubscriptionURL, key); subCode == "" {
		parsed, parsedOK := readMistralSubscription(sb)
		if !parsedOK {
			// A malformed subscription is partial metadata, not a reason to
			// discard the fresh budget.
			bad = true
		} else {
			subscription = &parsed
			planName := ""
			if parsed.PlanName != nil {
				planName = *parsed.PlanName
			}
			if title, known := mistralPlanTitles[strings.ToUpper(strings.TrimSpace(planName))]; known {
				r.Plan = &Plan{ID: title}
			}
		}
	} else if subStatus == http.StatusUnauthorized || subStatus == http.StatusForbidden {
		// The subscription is optional metadata; its rejection preserves the
		// fresh budget and carries no plan. It never revives an older plan.
		subscriptionErr = "auth_required"
	} else {
		subscriptionErr = subCode
	}
	if detail.ResetInvalid || detail.CurrencyInvalid || detail.PaygInvalid {
		// A malformed optional field makes the window partial; its zero value
		// already stays unknown instead of becoming authoritative.
		bad = true
	}

	payg := detail.PaygEnabled
	if payg == nil && !detail.PaygInvalid {
		payg = mistralSubscriptionPayg(subscription, kind)
	}
	window := mistralBudgetWindow(windowID, detail, payg)
	if detail.UsagePercentage != nil && payg != nil && !*payg && *detail.UsagePercentage >= 100 {
		// Numeric exhaustion is a hard stop only when the effective state
		// explicitly says pay-as-you-go is off. Without that false value the
		// vendor did not report a blocked state, so limited stays unknown.
		window.Limited = ptr(true)
	}
	r.Windows = append(r.Windows, window)
	if informational != nil {
		infoID, infoKind := "monthly-studio", "api"
		if kind == "api" {
			infoID, infoKind = "monthly-vibe", "chat"
		}
		infoPayg := informational.PaygEnabled
		if infoPayg == nil && !informational.PaygInvalid {
			infoPayg = mistralSubscriptionPayg(subscription, infoKind)
		}
		info := mistralBudgetWindow(infoID, informational, infoPayg)
		// This budget is display-only: the key never spends it, so it never
		// becomes a hard stop even at 100% with pay-as-you-go explicitly off.
		info.Informational = true
		// A finite budget and percentage can still overflow their product.
		// Drop only this display window: a non-finite amount would otherwise
		// break the whole control response and the durable sample. The key's
		// own window keeps its existing behavior.
		if finiteWindowAmounts(info) {
			r.Windows = append(r.Windows, info)
		}
	}
	r.Status = "ready"
	if bad {
		r.Status = "partial"
		r.ErrorCode = "invalid_response"
	} else if subscriptionErr != "" {
		r.Status = "partial"
		r.ErrorCode = subscriptionErr
	}
	return r
}

// mistralBudgetWindow reads one currency window the same way for both budgets.
// The caller decides whether it can become a hard stop.
func mistralBudgetWindow(id string, detail *mistralBudgetDetail, payg *bool) Window {
	window := Window{ID: id, Unit: "currency", Limit: ptr(detail.InitialBudget), ResetsAt: detail.ResetsAt, Currency: detail.Currency, PaygEnabled: copyPtr(payg)}
	if detail.UsagePercentage == nil {
		return window
	}
	used := detail.InitialBudget * *detail.UsagePercentage / 100
	window.Used = ptr(used)
	window.Remaining = ptr(math.Max(0, detail.InitialBudget-used))
	window.UsedPercent = ptr(math.Min(100, math.Max(0, *detail.UsagePercentage)))
	return window
}

// finiteWindowAmounts reports whether every output amount can be serialized.
// A display-only secondary is dropped when finite inputs overflowed a computed
// amount; the primary window is never filtered by this helper.
func finiteWindowAmounts(window Window) bool {
	for _, amount := range []*float64{window.Used, window.Limit, window.Remaining, window.UsedPercent} {
		if amount != nil && (math.IsNaN(*amount) || math.IsInf(*amount, 0)) {
			return false
		}
	}
	return true
}

// mistralSubscriptionPayg is the fallback PAYG state for one budget kind. The
// subscription may be unavailable, and a missing pointer stays unknown.
func mistralSubscriptionPayg(subscription *mistralSubscriptionDetail, kind string) *bool {
	if subscription == nil {
		return nil
	}
	if kind == "api" {
		return subscription.PaygEnabled
	}
	return subscription.VibePaygEnabled
}

// readMistralBudgets returns the key's own budget and, when usable, the other
// budget as a display-only window. A nil selected budget means the document has
// no budget this key spends, including an explicit null or a zero allowance;
// false is a malformed selected budget, not a missing subscription. The other
// budget is nil when it is missing, null, zero, or malformed, and that never
// changes the report's status.
func readMistralBudgets(b []byte, kind string) (*mistralBudgetDetail, *mistralBudgetDetail, bool) {
	var body struct {
		Vibe json.RawMessage `json:"vibe_budget"`
		API  json.RawMessage `json:"api_budget"`
	}
	if json.Unmarshal(b, &body) != nil {
		return nil, nil, false
	}
	selectedRaw, otherRaw := body.Vibe, body.API
	if kind == "api" {
		selectedRaw, otherRaw = body.API, body.Vibe
	}
	selected, ok := readMistralBudgetValue(selectedRaw)
	if !ok {
		return nil, nil, false
	}
	other, otherOK := readMistralBudgetValue(otherRaw)
	if !otherOK || other == nil || other.CurrencyInvalid || other.ResetInvalid || other.PaygInvalid {
		// Only this display window is dropped. The key's own budget and the
		// report status are untouched.
		other = nil
	}
	return selected, other, true
}

// readMistralBudgetValue parses one raw budget object. nil with true means the
// budget is absent, null, or has no positive allowance.
func readMistralBudgetValue(raw json.RawMessage) (*mistralBudgetDetail, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var fields struct {
		UsagePercentage json.RawMessage `json:"usage_percentage"`
		InitialBudget   json.RawMessage `json:"initial_budget"`
		Currency        json.RawMessage `json:"currency"`
		ResetAt         json.RawMessage `json:"reset_at"`
		PaygEnabled     json.RawMessage `json:"payg_enabled"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	initial, ok := readJSONNumber(fields.InitialBudget)
	if !ok || initial == nil || *initial <= 0 {
		return nil, ok
	}
	detail := &mistralBudgetDetail{InitialBudget: *initial}
	usage, ok := readJSONNumber(fields.UsagePercentage)
	if !ok {
		return nil, false
	}
	detail.UsagePercentage = usage
	if len(fields.Currency) > 0 && !bytes.Equal(bytes.TrimSpace(fields.Currency), []byte("null")) {
		var currency string
		if json.Unmarshal(fields.Currency, &currency) != nil {
			detail.CurrencyInvalid = true
		} else {
			currency = strings.ToUpper(strings.TrimSpace(currency))
			if isCurrencyCode(currency) {
				detail.Currency = currency
			} else if currency != "" {
				detail.CurrencyInvalid = true
			}
		}
	}
	if len(fields.ResetAt) > 0 && !bytes.Equal(bytes.TrimSpace(fields.ResetAt), []byte("null")) {
		detail.ResetsAt = parseTime(fields.ResetAt)
		detail.ResetInvalid = detail.ResetsAt == nil
	}
	if len(fields.PaygEnabled) > 0 && !bytes.Equal(bytes.TrimSpace(fields.PaygEnabled), []byte("null")) {
		var payg bool
		if json.Unmarshal(fields.PaygEnabled, &payg) != nil {
			detail.PaygInvalid = true
		} else {
			detail.PaygEnabled = ptr(payg)
		}
	}
	return detail, true
}

// readMistralSubscription reads the optional plan and billing flags. A
// malformed reply is partial metadata, never a fabricated plan or PAYG state.
func readMistralSubscription(b []byte) (mistralSubscriptionDetail, bool) {
	var fields struct {
		PlanName        json.RawMessage `json:"plan_name"`
		PaygEnabled     json.RawMessage `json:"payg_enabled"`
		VibePaygEnabled json.RawMessage `json:"vibe_payg_enabled"`
	}
	if json.Unmarshal(b, &fields) != nil {
		return mistralSubscriptionDetail{}, false
	}
	var detail mistralSubscriptionDetail
	if len(fields.PlanName) > 0 && !bytes.Equal(bytes.TrimSpace(fields.PlanName), []byte("null")) {
		var name string
		if json.Unmarshal(fields.PlanName, &name) != nil {
			return mistralSubscriptionDetail{}, false
		}
		detail.PlanName = ptr(name)
	}
	if len(fields.PaygEnabled) > 0 && !bytes.Equal(bytes.TrimSpace(fields.PaygEnabled), []byte("null")) {
		var payg bool
		if json.Unmarshal(fields.PaygEnabled, &payg) != nil {
			return mistralSubscriptionDetail{}, false
		}
		detail.PaygEnabled = ptr(payg)
	}
	if len(fields.VibePaygEnabled) > 0 && !bytes.Equal(bytes.TrimSpace(fields.VibePaygEnabled), []byte("null")) {
		var payg bool
		if json.Unmarshal(fields.VibePaygEnabled, &payg) != nil {
			return mistralSubscriptionDetail{}, false
		}
		detail.VibePaygEnabled = ptr(payg)
	}
	return detail, true
}
