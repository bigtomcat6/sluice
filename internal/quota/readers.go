package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Service) openCode(ctx context.Context, r Report, key string) Report {
	b, code := s.fetch(ctx, "https://opencode.ai/zen/go/v1/usage", key)
	if code != "" {
		return applyError(r, code)
	}
	var body struct {
		Usage map[string]json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(b, &body) != nil {
		return applyError(r, "invalid_response")
	}
	bad := false
	for _, id := range []string{"rolling", "weekly", "monthly"} {
		raw, ok := body.Usage[id]
		if !ok {
			continue
		}
		var v struct {
			Percent  *float64 `json:"percent"`
			Status   *string  `json:"status"`
			ResetsAt *string  `json:"resetsAt"`
		}
		if json.Unmarshal(raw, &v) != nil || v.Percent == nil || !validNumber(*v.Percent) || *v.Percent > 100 {
			bad = true
			continue
		}
		w := Window{ID: id, Unit: "percent", Used: copyPtr(v.Percent), Limit: ptr(100.0), Remaining: ptr(math.Max(0, 100-*v.Percent)), UsedPercent: copyPtr(v.Percent)}
		if v.Status != nil {
			switch *v.Status {
			case "ok":
				w.Limited = ptr(false)
			case "rate-limited":
				w.Limited = ptr(true)
			default:
				bad = true
			}
		}
		// At zero usage the vendor returns a synthetic future reset even though
		// no usage window has started. It is not an actual reset deadline.
		if *v.Percent > 0 && v.ResetsAt != nil {
			w.ResetsAt = parseTime(json.RawMessage(strconv.Quote(*v.ResetsAt)))
			if w.ResetsAt == nil {
				bad = true
			}
		}
		r.Windows = append(r.Windows, w)
	}
	if len(r.Windows) == 0 {
		return applyError(r, "invalid_response")
	}
	r.Status = "ready"
	if bad {
		r.Status = "partial"
		r.ErrorCode = "invalid_response"
	}
	return r
}

// clinePass reads ClinePass's five-hour, weekly and monthly allowance. The
// vendor answers 404 for an account without ClinePass and 401/403 for a key it
// does not accept, so neither may be shown as an empty (zero) allowance.
func (s *Service) clinePass(ctx context.Context, r Report, key string) Report {
	b, code, status := s.fetchStatus(ctx, "https://api.cline.bot/api/v1/users/me/plan/usage-limits", key)
	if code != "" {
		switch status {
		case http.StatusNotFound:
			return applyError(r, "no_subscription")
		case http.StatusForbidden:
			return applyError(r, "auth_required")
		}
		return applyError(r, code)
	}
	var body struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(b, &body) != nil || (body.Success != nil && !*body.Success) || len(body.Data) == 0 {
		return applyError(r, "invalid_response")
	}
	if bytes.Equal(bytes.TrimSpace(body.Data), []byte("null")) {
		return applyError(r, "no_subscription")
	}
	var data struct {
		Limits []struct {
			Type        string          `json:"type"`
			PercentUsed json.RawMessage `json:"percentUsed"`
			ResetsAt    json.RawMessage `json:"resetsAt"`
		} `json:"limits"`
	}
	if json.Unmarshal(body.Data, &data) != nil || data.Limits == nil {
		return applyError(r, "invalid_response")
	}
	bad := false
	seen := make(map[string]bool, 3)
	for _, limit := range data.Limits {
		id, known := clineWindowID(limit.Type)
		if !known {
			continue
		}
		if seen[id] {
			bad = true
			continue
		}
		seen[id] = true
		var percent *float64
		if json.Unmarshal(limit.PercentUsed, &percent) != nil || percent == nil || math.IsNaN(*percent) || math.IsInf(*percent, 0) {
			bad = true
			continue
		}
		// A vendor value outside the scale is clamped, not turned into a
		// fabricated zero or rejected window.
		used := math.Min(100, math.Max(0, *percent))
		w := Window{ID: id, Unit: "percent", Used: ptr(used), Limit: ptr(100.0), Remaining: ptr(100 - used), UsedPercent: ptr(used)}
		// A zero-percent window still carries its real reset deadline here;
		// unlike OpenCode, Cline's value is the window's own boundary.
		if len(limit.ResetsAt) > 0 && !bytes.Equal(bytes.TrimSpace(limit.ResetsAt), []byte("null")) {
			w.ResetsAt = parseTime(limit.ResetsAt)
			if w.ResetsAt == nil {
				bad = true
			}
		}
		r.Windows = append(r.Windows, w)
	}
	if len(r.Windows) == 0 {
		return applyError(r, "invalid_response")
	}
	r.Status = "ready"
	if bad {
		r.Status = "partial"
		r.ErrorCode = "invalid_response"
	}
	return r
}

// clineWindowID maps the vendor's window names onto the existing quota model.
func clineWindowID(typ string) (string, bool) {
	switch typ {
	case "five_hour":
		return "rolling", true
	case "weekly":
		return "weekly", true
	case "monthly":
		return "monthly", true
	default:
		return "", false
	}
}

// zro reads the account status from Zro's fixed control-plane endpoint. The
// inference base URL is only the trust selector; the status endpoint is not
// below /v1. Free allowance is a percentage, while plan allowance and usage
// packs are monetary amounts. The report has no currency field, so a non-USD
// amount is omitted rather than mislabeled as USD.
func (s *Service) zro(ctx context.Context, r Report, key string) Report {
	b, code, status := s.fetchStatus(ctx, "https://zro.moonmath.ai/api/cli/status", key)
	if code != "" {
		// Zro's own CLI treats both statuses as a rejected key. A 403 is not
		// proof of a missing subscription here, unlike ClinePass.
		if status == http.StatusForbidden {
			return applyError(r, "auth_required")
		}
		return applyError(r, code)
	}
	var body struct {
		Billing json.RawMessage `json:"billing"`
	}
	if json.Unmarshal(b, &body) != nil || len(body.Billing) == 0 || bytes.Equal(bytes.TrimSpace(body.Billing), []byte("null")) {
		return applyError(r, "invalid_response")
	}
	var billing struct {
		Currency   json.RawMessage `json:"currency"`
		Plan       json.RawMessage `json:"plan"`
		UsagePacks json.RawMessage `json:"usagePacks"`
		Free       json.RawMessage `json:"free"`
	}
	if json.Unmarshal(body.Billing, &billing) != nil {
		return applyError(r, "invalid_response")
	}
	bad := false
	currency := ""
	if len(billing.Currency) > 0 && !bytes.Equal(bytes.TrimSpace(billing.Currency), []byte("null")) {
		if json.Unmarshal(billing.Currency, &currency) != nil {
			bad = true
		}
	}
	usd := strings.EqualFold(currency, "USD")
	// A well-formed non-USD code is explicit about the billing currency, but
	// the report has no currency field to project it into.
	otherCurrency := !usd && isCurrencyCode(currency)
	foreignMoney := false
	if len(billing.Free) > 0 && !bytes.Equal(bytes.TrimSpace(billing.Free), []byte("null")) {
		var free struct {
			RemainingPercent json.RawMessage `json:"remainingPercent"`
			ResetsAt         json.RawMessage `json:"resetsAt"`
		}
		if json.Unmarshal(billing.Free, &free) != nil {
			bad = true
		} else {
			percent, ok := readJSONNumber(free.RemainingPercent)
			if !ok || (percent != nil && *percent > 100) {
				bad = true
			} else {
				w := Window{ID: "free", Unit: "percent", Limit: ptr(100.0)}
				if percent != nil {
					used := 100 - *percent
					w.Used, w.Remaining, w.UsedPercent = ptr(used), copyPtr(percent), ptr(used)
				}
				if reset := parseTime(free.ResetsAt); reset != nil {
					w.ResetsAt = reset
				} else if len(free.ResetsAt) > 0 && !bytes.Equal(bytes.TrimSpace(free.ResetsAt), []byte("null")) {
					bad = true
				}
				// A free object with neither a percent nor a reset carries no
				// observation; an all-unknown window would read as zero data.
				if percent == nil && w.ResetsAt == nil {
					bad = true
				} else {
					r.Windows = append(r.Windows, w)
				}
			}
		}
	}
	if len(billing.Plan) > 0 && !bytes.Equal(bytes.TrimSpace(billing.Plan), []byte("null")) {
		var plan struct {
			ID        json.RawMessage `json:"id"`
			Allowance json.RawMessage `json:"allowance"`
			Used      json.RawMessage `json:"used"`
			Remaining json.RawMessage `json:"remaining"`
		}
		var id string
		if json.Unmarshal(billing.Plan, &plan) != nil || json.Unmarshal(plan.ID, &id) != nil || !validPlanID(id) {
			bad = true
		} else {
			// The plan object has no reset deadline of its own.
			r.Plan = &Plan{ID: id}
			if usd {
				allowance, allowanceOK := readJSONNumber(plan.Allowance)
				used, usedOK := readJSONNumber(plan.Used)
				remaining, remainingOK := readJSONNumber(plan.Remaining)
				if !allowanceOK || !usedOK || !remainingOK || allowance == nil || used == nil || remaining == nil {
					bad = true
				} else {
					r.Windows = append(r.Windows, Window{ID: "plan", Unit: "units", Used: used, Limit: allowance, Remaining: remaining})
				}
			}
		}
	}
	if len(billing.UsagePacks) > 0 && !bytes.Equal(bytes.TrimSpace(billing.UsagePacks), []byte("null")) {
		var packs struct {
			Remaining json.RawMessage `json:"remaining"`
		}
		if json.Unmarshal(billing.UsagePacks, &packs) != nil {
			bad = true
		} else if usd {
			remaining, ok := readJSONNumber(packs.Remaining)
			if !ok || remaining == nil {
				bad = true
			} else {
				r.Balances = append(r.Balances, Balance{ID: "purchased", Unit: "units", Remaining: remaining})
			}
		} else if otherCurrency {
			if remaining, ok := readJSONNumber(packs.Remaining); ok && remaining != nil {
				foreignMoney = true
			}
		}
	}
	if r.Plan == nil && len(r.Windows) == 0 && len(r.Balances) == 0 {
		// A real amount in another currency is an authoritative answer about
		// the current billing state even though the amount is omitted, so it
		// must replace an earlier USD projection instead of reviving it stale.
		// A malformed or missing currency stays non-authoritative.
		if foreignMoney {
			return applyError(r, "unsupported_currency")
		}
		return applyError(r, "invalid_response")
	}
	r.Status = "ready"
	if bad {
		r.Status = "partial"
		r.ErrorCode = "invalid_response"
	}
	return r
}

type readResult struct {
	raw  []byte
	code string
}

func (s *Service) commandCode(ctx context.Context, r Report, key string) Report {
	credits := make(chan readResult, 1)
	subs := make(chan readResult, 1)
	go func() {
		b, c := s.fetch(ctx, "https://api.commandcode.ai/alpha/billing/credits", key)
		credits <- readResult{b, c}
	}()
	go func() {
		b, c := s.fetch(ctx, "https://api.commandcode.ai/alpha/billing/subscriptions", key)
		subs <- readResult{b, c}
	}()
	c, sub := <-credits, <-subs
	// The credits endpoint owns allowance entitlement. Subscription metadata
	// has separate permissions; its rejection must preserve fresh credit data.
	// Unlike OpenCode Go, CommandCode does not document a 403 as proof of
	// missing subscription. Treat it as a query permission failure instead.
	if c.code == "no_subscription" {
		c.code = "auth_required"
	}
	if c.code == "auth_required" {
		return applyError(r, c.code)
	}
	creditsOK := false
	if c.code == "" {
		c.code = parseCredits(c.raw, &r)
		creditsOK = c.code == "" || (c.code == "invalid_response" && (len(r.Windows) > 0 || len(r.Balances) > 0))
	}
	if sub.code == "" {
		sub.code = parseSubscription(sub.raw, &r)
	}
	if c.code == "" && sub.code == "" {
		r.Status = "ready"
		return r
	}
	if creditsOK || (sub.code == "" && r.Plan != nil) {
		r.Status = "partial"
		r.ErrorCode = c.code
		if r.ErrorCode == "" {
			r.ErrorCode = sub.code
		}
		return r
	}
	code := c.code
	if code == "" {
		code = sub.code
	}
	return applyError(r, code)
}

func parseCredits(b []byte, r *Report) string {
	var body struct {
		Success *bool                      `json:"success"`
		Credits map[string]json.RawMessage `json:"credits"`
		Windows map[string]json.RawMessage `json:"windowLimits"`
	}
	if json.Unmarshal(b, &body) != nil || body.Credits == nil || (body.Success != nil && !*body.Success) {
		return "invalid_response"
	}
	bad := false
	for _, v := range []struct{ id, field string }{{"monthly", "monthlyCredits"}, {"purchased", "purchasedCredits"}, {"free", "freeCredits"}} {
		n, ok := readBalanceNumber(body.Credits[v.field])
		if !ok {
			bad = true
			continue
		}
		if n != nil {
			r.Balances = append(r.Balances, Balance{ID: v.id, Unit: "credits", Remaining: n})
		}
	}
	for _, v := range []struct{ id, field string }{{"rolling", "fiveHour"}, {"weekly", "weekly"}} {
		raw, exists := body.Windows[v.field]
		if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		var fields struct {
			Used     json.RawMessage `json:"used"`
			Cap      json.RawMessage `json:"cap"`
			Exceeded *bool           `json:"exceeded"`
			ResetAt  json.RawMessage `json:"resetAt"`
		}
		if json.Unmarshal(raw, &fields) != nil {
			bad = true
			continue
		}
		used, ok1 := readNumber(fields.Used)
		limit, ok2 := readNumber(fields.Cap)
		if !ok1 || !ok2 || (used == nil && limit == nil && fields.Exceeded == nil) {
			bad = true
			continue
		}
		w := Window{ID: v.id, Unit: "credits", Used: used, Limit: limit, Limited: fields.Exceeded, ResetsAt: parseTime(fields.ResetAt)}
		if used != nil && limit != nil {
			w.Remaining = ptr(math.Max(0, *limit-*used))
			if *limit > 0 {
				w.UsedPercent = ptr(math.Min(100, 100*(*used / *limit)))
			}
			// Keep the vendor's exact decimals for the margin rule: the float
			// subtraction above can land just above a decimal 1% boundary even
			// when the source values are exactly on it.
			if usedSource, usedOK := readSourceDecimal(fields.Used); usedOK {
				if limitSource, limitOK := readSourceDecimal(fields.Cap); limitOK {
					w.usedSource, w.limitSource = usedSource, limitSource
				}
			}
		}
		if w.UsedPercent != nil && !validNumber(*w.UsedPercent) {
			bad = true
			w.UsedPercent = nil
		}
		if len(fields.ResetAt) > 0 && !bytes.Equal(bytes.TrimSpace(fields.ResetAt), []byte("null")) && w.ResetsAt == nil {
			bad = true
		}
		r.Windows = append(r.Windows, w)
	}
	if bad || (len(r.Balances) == 0 && len(r.Windows) == 0) {
		return "invalid_response"
	}
	return ""
}

func parseSubscription(b []byte, r *Report) string {
	var body struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(b, &body) != nil || len(body.Data) == 0 || (body.Success != nil && !*body.Success) {
		return "invalid_response"
	}
	if bytes.Equal(bytes.TrimSpace(body.Data), []byte("null")) {
		return ""
	}
	var data struct {
		PlanID            string          `json:"planId"`
		Status            string          `json:"status"`
		CurrentPeriodEnd  json.RawMessage `json:"currentPeriodEnd"`
		CancelAtPeriodEnd *bool           `json:"cancelAtPeriodEnd"`
	}
	if json.Unmarshal(body.Data, &data) != nil || !validPlanID(data.PlanID) {
		return "invalid_response"
	}
	reset := parseTime(data.CurrentPeriodEnd)
	if len(data.CurrentPeriodEnd) > 0 && !bytes.Equal(bytes.TrimSpace(data.CurrentPeriodEnd), []byte("null")) && reset == nil {
		return "invalid_response"
	}
	r.Plan = &Plan{ID: data.PlanID, ResetsAt: reset, AutoRenew: AutoRenew(data.Status, data.CancelAtPeriodEnd)}
	return ""
}

func validPlanID(id string) bool {
	return len(id) > 0 && len(id) <= 128 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.:") == ""
}
func validNumber(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 }

// isCurrencyCode accepts an explicit three-letter alphabetic code such as an
// ISO 4217 currency. Only USD can be projected into the report; any other
// well-formed code identifies amounts the report cannot label.
func isCurrencyCode(code string) bool {
	if len(code) != 3 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// readJSONNumber accepts only a JSON number. Zro documents numeric fields and
// does not use the numeric strings some other vendors return.
func readJSONNumber(raw json.RawMessage) (*float64, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var number float64
	if json.Unmarshal(raw, &number) != nil || !validNumber(number) {
		return nil, false
	}
	return &number, true
}

// Missing and null numeric values remain unknown; a known zero remains zero.
func readNumber(raw json.RawMessage) (*float64, bool) {
	number, ok := readFiniteNumber(raw)
	if !ok || number == nil {
		return number, ok
	}
	if !validNumber(*number) {
		return nil, false
	}
	return number, true
}

// readFiniteNumber parses a JSON number or numeric string. Missing and null
// values are unknown; non-finite numbers and other shapes are invalid.
func readFiniteNumber(raw json.RawMessage) (*float64, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var number float64
	if len(raw) > 0 && raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return nil, false
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return nil, false
		}
		number = n
	} else if json.Unmarshal(raw, &number) != nil {
		return nil, false
	}
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return nil, false
	}
	return &number, true
}

// readSourceDecimal returns a reader's exact JSON number or numeric string as
// a rational string, without a float64 round trip. Missing, null and malformed
// values stay unknown.
func readSourceDecimal(raw json.RawMessage) (string, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || text == "null" {
		return "", false
	}
	if text[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}
		text = value
	}
	value, ok := new(big.Rat).SetString(text)
	if !ok {
		return "", false
	}
	return value.RatString(), true
}

// readBalanceNumber accepts one explicitly reported finite negative credit
// balance and clamps it into the report's nonnegative projection. CommandCode
// can report an over-spent monthly, purchased or free bucket below zero; a
// missing, null or malformed value stays unknown. Window numbers keep the
// stricter readNumber.
func readBalanceNumber(raw json.RawMessage) (*float64, bool) {
	number, ok := readFiniteNumber(raw)
	if !ok || number == nil {
		return number, ok
	}
	if *number < 0 {
		return ptr(0.0), true
	}
	return number, true
}
func parseTime(raw json.RawMessage) *time.Time {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil && t.Year() >= 1970 && t.Year() <= 9999 {
			return ptr(t.UTC())
		}
	}
	n, ok := readNumber(raw)
	if !ok || n == nil || *n <= 0 || *n > 253402300799999 || math.Trunc(*n) != *n {
		return nil
	}
	// CommandCode uses JavaScript milliseconds, including numeric strings.
	t := time.UnixMilli(int64(*n)).UTC()
	return &t
}
