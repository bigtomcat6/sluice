package control

import (
	"encoding/json"
	"io"
	"net/http"
)

const ClientActivityPath = "/api/v3/clients/activity"

type ClientActivity struct {
	Client        string  `json:"client"`
	LastSeenAt    string  `json:"last_seen_at"`
	LastRequestID *string `json:"last_request_id"`
	LastEndpoint  *string `json:"last_endpoint"`
	LastAdmission string  `json:"last_admission"`
	LastOutcome   string  `json:"last_outcome"`
}
type ClientActivityReport struct {
	ServerEpoch string           `json:"server_epoch"`
	StartedAt   string           `json:"started_at"`
	Clients     []ClientActivity `json:"clients"`
}

func WithClientActivity(h http.Handler, read func() ClientActivityReport) http.Handler {
	h.(*Handler).clientActivity = read
	return h
}
func (h *Handler) serveClientActivity(w http.ResponseWriter, r *http.Request) {
	if h.clientActivity == nil {
		h.writeError(w, 404, "client_activity_unsupported")
		return
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, 1))
	if e != nil || len(b) != 0 {
		h.writeError(w, 400, "invalid_request")
		return
	}
	raw, e := json.Marshal(h.clientActivity())
	if e != nil || len(raw) > 16<<10 {
		h.writeError(w, 503, "client_activity_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(raw)
}
