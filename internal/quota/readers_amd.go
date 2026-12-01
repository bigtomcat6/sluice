package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// amdRadeonMaxModels bounds one by_model breakdown. A larger list is treated as
// a malformed observation rather than truncated, so the report never claims a
// partial model total it did not receive.
const amdRadeonMaxModels = 64

// amdRadeonMaxModelBytes bounds one model name in UTF-8 bytes.
const amdRadeonMaxModelBytes = 128

// maxSafeInteger is the largest JavaScript-safe integer. Counts above it cannot
// cross the control wire without losing precision, so they are malformed here.
const maxSafeInteger = 1<<53 - 1

// amdRadeon reads the daily spend allowance from AMD Radeon Cloud's fixed usage
// endpoint. The configured base URL is only the trust selector; the vendor's
// inference base cannot be suffixed with a quota path. Only the documented
// numeric triplet becomes the daily window; per-model rows are an optional
// observation that is dropped whole when any row is malformed.
func (s *Service) amdRadeon(ctx context.Context, r Report, key string) Report {
	b, code, status := s.fetchStatus(ctx, "https://developer.amd.com.cn/radeon/api/v1/usage", key)
	if code != "" {
		// This vendor documents 401/403 as a rejected key, not as a missing
		// subscription; both must clear old data and ask for a usable key.
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return applyError(r, "auth_required")
		}
		return applyError(r, code)
	}
	var body struct {
		Used      json.RawMessage `json:"daily_cost_used_usd"`
		Limit     json.RawMessage `json:"daily_cost_limit_usd"`
		Remaining json.RawMessage `json:"daily_cost_remaining_usd"`
		ResetsAt  json.RawMessage `json:"daily_reset_at"`
		ByModel   json.RawMessage `json:"by_model"`
	}
	if json.Unmarshal(b, &body) != nil {
		return applyError(r, "invalid_response")
	}
	used, usedOK := readJSONNumber(body.Used)
	limit, limitOK := readJSONNumber(body.Limit)
	remaining, remainingOK := readJSONNumber(body.Remaining)
	if !usedOK || !limitOK || !remainingOK || used == nil || limit == nil || remaining == nil {
		return applyError(r, "invalid_response")
	}
	w := Window{ID: "daily", Unit: "pts", Used: used}
	// A zero cap is not documented as unlimited or as an exhausted allowance;
	// only the observed spend is known.
	if *limit > 0 {
		w.Limit = limit
		w.Remaining = remaining
		percent := math.Min(100, 100*(*used / *limit))
		w.UsedPercent = ptr(percent)
		w.Limited = ptr(*used >= *limit)
	}
	bad := false
	if len(body.ResetsAt) > 0 && !bytes.Equal(bytes.TrimSpace(body.ResetsAt), []byte("null")) {
		if reset := amdRadeonReset(body.ResetsAt); reset != nil {
			w.ResetsAt = reset
		} else {
			bad = true
		}
	}
	if models, ok := amdRadeonModels(body.ByModel); ok {
		w.ByModel = models
	} else {
		bad = true
	}
	r.Windows = append(r.Windows, w)
	r.Status = "ready"
	if bad {
		r.Status = "partial"
		r.ErrorCode = "invalid_response"
	}
	return r
}

// projectAMDLocalLimit applies the optional manual daily points cap to one
// outgoing report. It runs on the caller's copy after credential checks, never
// on the cached vendor snapshot, so a cap change applies without another read
// and a failed credential check never projects stale data. A missing cap or
// unknown AMD usage leaves the report untouched.
func projectAMDLocalLimit(r Report, limit int) Report {
	if limit <= 0 || r.Vendor != "amd-radeon-cloud" {
		return r
	}
	for i := range r.Windows {
		w := &r.Windows[i]
		if w.ID != "daily" || w.Unit != "pts" || w.Used == nil || !validNumber(*w.Used) {
			continue
		}
		// Capture the vendor's own stop before replacing the numbers it would
		// otherwise be read from. The display cap is local-only; a genuine
		// vendor limit stays visible to the exhaustion projection and the
		// account freeze, exactly as an uncapped report would.
		w.vendorExhausted = w.Limited != nil && *w.Limited ||
			windowLimitPositive(*w) && windowRemainingEmpty(*w)
		dailyCap := float64(limit)
		w.Limit = ptr(dailyCap)
		w.Remaining = ptr(math.Max(0, dailyCap-*w.Used))
		w.UsedPercent = ptr(math.Min(100, math.Max(0, 100*(*w.Used/dailyCap))))
		w.LimitSource = "local"
		// The vendor's own evidence above stays separate from the display
		// numbers; a manual cap is not an upstream enforcement boundary.
		w.Limited = nil
	}
	return r
}

// amdRadeonReset accepts only the documented RFC3339 reset. A numeric epoch is
// not documented for this vendor and must not become an invented deadline.
func amdRadeonReset(raw json.RawMessage) *time.Time {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || t.Year() < 1970 || t.Year() > 9999 {
		return nil
	}
	return ptr(t.UTC())
}

// amdRadeonModels returns nil for absent or null, an empty non-nil slice for an
// explicit empty list, and ok=false for anything malformed. Callers omit the
// whole breakdown on failure instead of publishing a silently partial list.
func amdRadeonModels(raw json.RawMessage) (*[]ModelUsage, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil, false
	}
	if len(rows) > amdRadeonMaxModels {
		return nil, false
	}
	models := make([]ModelUsage, 0, len(rows))
	for _, row := range rows {
		usage, ok := amdRadeonModelUsage(row)
		if !ok {
			return nil, false
		}
		models = append(models, usage)
	}
	return &models, true
}

func amdRadeonModelUsage(raw json.RawMessage) (ModelUsage, bool) {
	var row struct {
		Model       json.RawMessage `json:"model"`
		Requests    json.RawMessage `json:"requests"`
		TotalTokens json.RawMessage `json:"total_tokens"`
		Cost        json.RawMessage `json:"cost"`
	}
	if json.Unmarshal(raw, &row) != nil {
		return ModelUsage{}, false
	}
	var model string
	if json.Unmarshal(row.Model, &model) != nil || !validAMDRadeonModel(model) {
		return ModelUsage{}, false
	}
	requests, ok := amdRadeonCount(row.Requests)
	if !ok {
		return ModelUsage{}, false
	}
	tokens, ok := amdRadeonCount(row.TotalTokens)
	if !ok {
		return ModelUsage{}, false
	}
	cost, ok := readJSONNumber(row.Cost)
	if !ok || cost == nil {
		return ModelUsage{}, false
	}
	return ModelUsage{Model: model, Requests: requests, TotalTokens: tokens, Cost: *cost}, true
}

func validAMDRadeonModel(model string) bool {
	if model == "" || len(model) > amdRadeonMaxModelBytes || !utf8.ValidString(model) || strings.TrimSpace(model) == "" {
		return false
	}
	for _, r := range model {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// amdRadeonCount accepts only a whole nonnegative JSON number within the
// JavaScript-safe range. Missing, null, quoted and fractional values are
// malformed rather than an implicit zero.
func amdRadeonCount(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '"' {
		return 0, false
	}
	var number json.Number
	if json.Unmarshal(raw, &number) != nil {
		return 0, false
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil || value < 0 || value > maxSafeInteger {
		return 0, false
	}
	return value, true
}
