package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	// QuotaExpiringPath is the read-only list of quota windows that reset soon.
	// It never refreshes quota data or resolves a credential.
	QuotaExpiringPath = "/api/v3/quota/expiring"
	// MaxQuotaExpiringQueryBytes is the only accepted query: one bounded
	// within_hours integer.
	MaxQuotaExpiringQueryBytes = 64
	// MaxQuotaExpiringResponseBytes bounds the whole envelope. A shortened
	// reminder list would silently omit a reset, so an oversized answer is
	// refused instead of truncated.
	MaxQuotaExpiringResponseBytes = 64 << 10
)

// QuotaExpiringWindow is one display-only reset deadline. RemainingValueUSD is
// an estimate, never a billing fact; nil means the value is unknown.
type QuotaExpiringWindow struct {
	Provider          string   `json:"provider"`
	ProviderName      string   `json:"provider_name"`
	WindowID          string   `json:"window_id"`
	Period            string   `json:"period"`
	UsedPercent       float64  `json:"used_percent"`
	ResetsAt          string   `json:"resets_at"`
	CheckedAt         string   `json:"checked_at"`
	Stale             bool     `json:"stale"`
	RemainingValueUSD *float64 `json:"remaining_value_usd"`
}

// QuotaExpiringResponse keeps one non-null list shape for the empty answer.
type QuotaExpiringResponse struct {
	Windows []QuotaExpiringWindow `json:"windows"`
}

// QuotaExpiringAPI is the read-only app boundary. List takes only the
// validated within_hours window and must not trigger an upstream read.
type QuotaExpiringAPI struct {
	List func(context.Context, int) ([]QuotaExpiringWindow, error)
}

// WithQuotaExpiring attaches the expiring-quota route. It changes no existing
// quota read, sampler cadence or configuration snapshot.
func WithQuotaExpiring(handler http.Handler, api QuotaExpiringAPI) http.Handler {
	handler.(*Handler).quotaExpiring = &api
	return handler
}

// isQuotaExpiringPath requires the exact raw path. A query is allowed, but an
// encoded segment, suffix or trailing slash is not this route.
func isQuotaExpiringPath(r *http.Request) bool {
	raw := r.RequestURI
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	return raw == QuotaExpiringPath
}

func (h *Handler) serveQuotaExpiring(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	api := h.quotaExpiring
	if api == nil || api.List == nil {
		h.writeError(w, http.StatusNotFound, "quota_expiring_unsupported")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if r.ContentLength != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	hours, ok := parseQuotaExpiringQuery(r.URL.RawQuery)
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	windows, err := api.List(r.Context(), hours)
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "quota_expiring_unavailable")
		return
	}
	if windows == nil {
		windows = []QuotaExpiringWindow{}
	}
	blob, err := json.Marshal(QuotaExpiringResponse{Windows: windows})
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "quota_expiring_unavailable")
		return
	}
	if len(blob) > MaxQuotaExpiringResponseBytes {
		h.writeError(w, http.StatusServiceUnavailable, "quota_expiring_too_large")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

// parseQuotaExpiringQuery accepts exactly one within_hours decimal integer in
// 1..336. Unknown, duplicate, signed, fractional or empty values are rejected
// before the app is called.
func parseQuotaExpiringQuery(raw string) (int, bool) {
	if raw == "" || len(raw) > MaxQuotaExpiringQueryBytes {
		return 0, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil || len(values) != 1 {
		return 0, false
	}
	items, ok := values["within_hours"]
	if !ok || len(items) != 1 || items[0] == "" || len(items[0]) > 3 {
		return 0, false
	}
	for _, b := range []byte(items[0]) {
		if b < '0' || b > '9' {
			return 0, false
		}
	}
	hours, err := strconv.Atoi(items[0])
	if err != nil || hours < 1 || hours > 336 {
		return 0, false
	}
	return hours, true
}
