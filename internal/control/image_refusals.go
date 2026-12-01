package control

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// RuntimeImageRefusalsPath is the read-only view of Core-memory image refusal
// evidence. It is not part of the snapshot: a GUI that needs it before a
// capability refresh can read this bounded side projection. The response
// carries only provider/model identifiers and the first-refusal instant.
const RuntimeImageRefusalsPath = "/api/v3/runtime/image-refusals"

const (
	MaxRuntimeImageRefusals      = 1024
	MaxRuntimeImageRefusalsBytes = 64 << 10
)

type RuntimeImageRefusal struct {
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	UpstreamModel  string `json:"upstream_model"`
	FirstRefusedAt string `json:"first_refused_at"`
}

type RuntimeImageRefusals struct {
	Refusals []RuntimeImageRefusal `json:"refusals"`
}

// WithRuntimeImageRefusals binds the Core memory read. The app callback
// returns copies; the handler still enforces its item and byte bounds.
func WithRuntimeImageRefusals(h http.Handler, read func() []RuntimeImageRefusal) http.Handler {
	h.(*Handler).imageRefusals = read
	return h
}

func (h *Handler) serveRuntimeImageRefusals(w http.ResponseWriter, r *http.Request) {
	if h.imageRefusals == nil {
		h.writeError(w, http.StatusNotFound, "image_refusals_unsupported")
		return
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, 1))
	if e != nil || len(b) != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	items := h.imageRefusals()
	if len(items) > MaxRuntimeImageRefusals {
		h.writeError(w, http.StatusServiceUnavailable, "image_refusals_unavailable")
		return
	}
	if items == nil {
		items = []RuntimeImageRefusal{}
	}
	for i := range items {
		if _, err := time.Parse(time.RFC3339Nano, items[i].FirstRefusedAt); err != nil {
			h.writeError(w, http.StatusServiceUnavailable, "image_refusals_unavailable")
			return
		}
	}
	raw, e := json.Marshal(RuntimeImageRefusals{Refusals: items})
	if e != nil || len(raw) > MaxRuntimeImageRefusalsBytes {
		h.writeError(w, http.StatusServiceUnavailable, "image_refusals_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(raw)
}
