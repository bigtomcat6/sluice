package control

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
)

const (
	ProviderRecencyPath     = "/api/v3/usage/provider-recency"
	MaxProviderRecencyItems = 4096
	MaxProviderRecencyBytes = 256 << 10
)

// ProviderRecency is the read-only model/provider recency projection.
// OldestRecordAt is explicit null when no retained request record exists.
type ProviderRecency struct {
	OldestRecordAt *string               `json:"oldest_record_at"`
	Items          []ProviderRecencyItem `json:"items"`
	Truncated      bool                  `json:"truncated"`
}

type ProviderRecencyItem struct {
	Model      string `json:"model"`
	Provider   string `json:"provider"`
	LastUsedAt string `json:"last_used_at"`
}

// WithProviderRecency binds the app-owned read. The handler enforces the
// authenticated exact path, empty body, item bound and response byte bound.
func WithProviderRecency(h http.Handler, reader func(context.Context) (ProviderRecency, error)) http.Handler {
	h.(*Handler).providerRecency = reader
	return h
}

func (h *Handler) serveProviderRecency(w http.ResponseWriter, r *http.Request) {
	if h.providerRecency == nil {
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
	result, err := h.providerRecency(r.Context())
	if err != nil || len(result.Items) > MaxProviderRecencyItems || len(result.Items) > 0 && result.OldestRecordAt == nil {
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	if result.Items == nil {
		result.Items = []ProviderRecencyItem{}
	}
	blob, err := json.Marshal(result)
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	for len(blob) > MaxProviderRecencyBytes {
		if len(result.Items) == 0 {
			h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
			return
		}
		result.Items = result.Items[:len(result.Items)-1]
		result.Truncated = true
		blob, err = json.Marshal(result)
		if err != nil {
			h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}
