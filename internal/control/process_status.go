package control

import (
	"encoding/json"
	"io"
	"net/http"
)

// ProcessStatusPath is the additive read-only observation used by the GUI
// compact service status. It is not part of snapshots/events or the frozen v2
// TUI contract.
const ProcessStatusPath = "/api/v3/status/processes"

// ProcessMemory is one process's live fact plus an optional current RSS
// reading. A nil RSSBytes means the OS observation failed or is unsupported;
// it must never be projected as zero.
type ProcessMemory struct {
	Running  bool   `json:"running"`
	RSSBytes *int64 `json:"rss_bytes"`
}

// ProcessStatus is a local-only observation of the Core process and the
// currently installed privacy helper, if any.
type ProcessStatus struct {
	Core    ProcessMemory `json:"core"`
	Privacy ProcessMemory `json:"privacy"`
}

// WithProcessStatus binds the app-owned observation. The handler itself never
// scans processes, resolves credentials or touches the data path.
func WithProcessStatus(h http.Handler, read func() ProcessStatus) http.Handler {
	h.(*Handler).processStatus = read
	return h
}

func (h *Handler) serveProcessStatus(w http.ResponseWriter, r *http.Request) {
	if h.processStatus == nil {
		h.writeError(w, http.StatusNotFound, "process_status_unsupported")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1))
	if err != nil || len(body) != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	raw, err := json.Marshal(h.processStatus())
	if err != nil || len(raw) > 4<<10 {
		h.writeError(w, http.StatusServiceUnavailable, "process_status_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}
