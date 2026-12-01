package control

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
)

const (
	// UsageValuePath is the exact raw read-only route. No query, body or suffix
	// variant is accepted.
	UsageValuePath = "/api/v3/usage/value"
	// MaxUsageValueAccounts is the JS client's fixed account-list bound. An
	// over-budget read is refused, never truncated.
	MaxUsageValueAccounts = 4096
	// MaxUsageValueBytes is the native response byte bound. An over-budget
	// encoding is refused, never truncated.
	MaxUsageValueBytes = 256 << 10
)

// UsageValueAmount is one provider window estimate. USD is explicit null when
// no complete price evidence exists; Status explains why.
type UsageValueAmount struct {
	USD    *float64 `json:"usd"`
	Status string   `json:"status"`
}

type UsageValueAccount struct {
	ProviderID string           `json:"provider_id"`
	Cumulative UsageValueAmount `json:"cumulative"`
	Last30Days UsageValueAmount `json:"last_30_days"`
}

// UsageValueResponse is the additive USD estimate of accounts that have no
// quota query. Accounts is [] when empty, never null.
type UsageValueResponse struct {
	Accounts []UsageValueAccount `json:"accounts"`
}

// WithUsageValue binds the app-owned read. The handler enforces the
// authenticated exact path, empty body and the account and response byte
// bounds, failing closed instead of truncating an over-budget projection.
func WithUsageValue(h http.Handler, read func(context.Context) (UsageValueResponse, error)) http.Handler {
	h.(*Handler).usageValue = read
	return h
}

func (h *Handler) serveUsageValue(w http.ResponseWriter, r *http.Request) {
	if h.usageValue == nil {
		h.writeError(w, http.StatusNotFound, "usage_unsupported")
		return
	}
	if r.ContentLength > 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1))
	if err != nil || len(body) != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	result, err := h.usageValue(r.Context())
	if err != nil || len(result.Accounts) > MaxUsageValueAccounts {
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	if result.Accounts == nil {
		result.Accounts = []UsageValueAccount{}
	}
	blob, err := json.Marshal(result)
	if err != nil || len(blob) > MaxUsageValueBytes {
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}
