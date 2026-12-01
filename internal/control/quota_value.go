package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"sluice/internal/quotavalue"
)

const (
	// QuotaValuePath is the one read-only quota-value route. It answers the
	// selectable windows without a query and one window's estimate with an
	// exact provider/window pair.
	QuotaValuePath = "/api/v3/quota/value"
	// MaxQuotaValueQueryBytes keeps the strict GET query small enough that no
	// rejected spelling can spend meaningful parsing work.
	MaxQuotaValueQueryBytes = 2048
	// MaxQuotaValueResponseBytes is the whole envelope bound. An estimate that
	// does not fit is refused, never truncated: a shortened cycle list would
	// silently change the chart and the conclusion.
	MaxQuotaValueResponseBytes = 512 << 10
	quotaValueDefaultSpanMS    = int64(93 * 24 * time.Hour / time.Millisecond)
	quotaValueMaxSpanMS        = int64(366 * 24 * time.Hour / time.Millisecond)
	quotaValueTimeLayout       = "2006-01-02T15:04:05.000Z"
)

var (
	quotaValueIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	quotaValueTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)
)

// QuotaValueQuery is a validated estimate request. FromMS is the first included
// millisecond: the wire range is (from,to], so the control layer adds one
// millisecond before reading evidence.
type QuotaValueQuery struct {
	Provider string
	Window   string
	FromMS   int64
	ToMS     int64
}

// QuotaValueAPI is the read-only evidence boundary. Choices lists only windows
// this Core currently samples; Detail owns the store read and price lookup.
type QuotaValueAPI struct {
	Choices func(context.Context) ([]quotavalue.Choice, error)
	Detail  func(context.Context, QuotaValueQuery) (quotavalue.Result, error)
}

// QuotaValueResponse keeps one envelope shape for discovery and detail. Trial
// is always present, choices is [] rather than null, and detail is null unless
// an exact provider/window was requested.
type QuotaValueResponse struct {
	Trial   bool                `json:"trial"`
	Choices []quotavalue.Choice `json:"choices"`
	Detail  *quotavalue.Result  `json:"detail"`
}

// WithQuotaValue attaches the quota-value read path. It never changes the
// snapshot producer, routing, the existing provider quota route or the sampler.
func WithQuotaValue(h http.Handler, api QuotaValueAPI) http.Handler {
	h.(*Handler).quotaValue = &api
	return h
}

// isQuotaValuePath requires the exact raw path. A query is allowed for the
// detail form, but an encoded path segment, suffix or trailing slash is not
// this route.
func isQuotaValuePath(r *http.Request) bool {
	raw := r.RequestURI
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	return raw == QuotaValuePath
}

func (h *Handler) serveQuotaValue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	api := h.quotaValue
	if api == nil || api.Choices == nil && api.Detail == nil {
		h.writeError(w, http.StatusNotFound, "quota_value_unsupported")
		return
	}
	if r.ContentLength != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(r.URL.RawQuery) > MaxQuotaValueQueryBytes {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if r.URL.RawQuery == "" {
		if api.Choices == nil {
			h.writeError(w, http.StatusNotFound, "quota_value_unsupported")
			return
		}
		choices, err := api.Choices(r.Context())
		if err != nil {
			h.writeQuotaValueError(w, err)
			return
		}
		if choices == nil {
			choices = []quotavalue.Choice{}
		}
		h.writeQuotaValueJSON(w, QuotaValueResponse{Trial: true, Choices: choices})
		return
	}
	if api.Detail == nil {
		h.writeError(w, http.StatusNotFound, "quota_value_unsupported")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	query, ok := h.parseQuotaValueQuery(values)
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	result, err := api.Detail(r.Context(), query)
	if err != nil {
		h.writeQuotaValueError(w, err)
		return
	}
	h.writeQuotaValueJSON(w, QuotaValueResponse{Trial: true, Choices: []quotavalue.Choice{}, Detail: &result})
}

func (h *Handler) writeQuotaValueJSON(w http.ResponseWriter, response QuotaValueResponse) {
	blob, err := json.Marshal(response)
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "quota_value_unavailable")
		return
	}
	if len(blob) > MaxQuotaValueResponseBytes {
		h.writeError(w, http.StatusServiceUnavailable, "quota_value_too_large")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

func (h *Handler) writeQuotaValueError(w http.ResponseWriter, err error) {
	var controlError *ConfigError
	if errors.As(err, &controlError) && controlError != nil &&
		controlError.Status >= 400 && controlError.Status <= 599 && controlError.Code != "" {
		h.writeError(w, controlError.Status, controlError.Code)
		return
	}
	h.writeError(w, http.StatusServiceUnavailable, "quota_value_unavailable")
}

// parseQuotaValueQuery accepts only provider, window, from and to, each exactly
// once. provider and window travel together; from and to default independently
// from the 93-day display range. Timestamps are RFC3339 UTC with exactly
// millisecond precision.
func (h *Handler) parseQuotaValueQuery(values url.Values) (QuotaValueQuery, bool) {
	var query QuotaValueQuery
	if len(values) == 0 {
		return query, false
	}
	for key, items := range values {
		if len(items) != 1 {
			return query, false
		}
		switch key {
		case "provider", "window", "from", "to":
		default:
			return query, false
		}
	}
	provider, hasProvider := values["provider"]
	window, hasWindow := values["window"]
	if hasProvider != hasWindow || !hasProvider ||
		!quotaValueIDPattern.MatchString(provider[0]) || !quotaValueIDPattern.MatchString(window[0]) {
		return query, false
	}
	nowMS := h.quotaValueNow().UnixMilli()
	toMS := nowMS
	if raw, ok := values["to"]; ok {
		value, valid := parseQuotaValueTime(raw[0])
		if !valid {
			return query, false
		}
		toMS = value
	}
	fromMS := toMS - quotaValueDefaultSpanMS
	if raw, ok := values["from"]; ok {
		value, valid := parseQuotaValueTime(raw[0])
		if !valid {
			return query, false
		}
		fromMS = value
	}
	// The wire interval is (from,to]. Requiring at least two milliseconds
	// leaves a nonempty first included millisecond for the store read.
	if fromMS < 0 || toMS <= fromMS || toMS-fromMS < 2 || toMS-fromMS > quotaValueMaxSpanMS ||
		fromMS > nowMS || toMS > nowMS {
		return query, false
	}
	query = QuotaValueQuery{Provider: provider[0], Window: window[0], FromMS: fromMS + 1, ToMS: toMS}
	return query, true
}

func parseQuotaValueTime(raw string) (int64, bool) {
	if !quotaValueTimePattern.MatchString(raw) {
		return 0, false
	}
	parsed, err := time.Parse(quotaValueTimeLayout, raw)
	if err != nil || parsed.UTC().Format(quotaValueTimeLayout) != raw {
		return 0, false
	}
	return parsed.UnixMilli(), true
}

func (h *Handler) quotaValueNow() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}
