package control

import (
	"encoding/json"
	"net/http"
	"strconv"

	"sluice/internal/lifecycle"
)

type ShutdownResult struct {
	State    string `json:"state"`
	Inflight int64  `json:"inflight"`
}
type LogResult struct {
	Lines     []string `json:"lines"`
	Available bool     `json:"available"`
}
type CoreAPI struct {
	Shutdown func() ShutdownResult
	// ShutdownOperation records ownership for a manual shutdown that carries a
	// typed X-ModelRouter-Operation-ID. It is optional for compatibility.
	ShutdownOperation func(lifecycle.OperationID) ShutdownResult
	Logs              func(int) LogResult
	Draining          <-chan struct{}
	Identity          func() string
}

func WithCore(h http.Handler, api CoreAPI) http.Handler { h.(*Handler).core = &api; return h }

func (h *Handler) serveCore(w http.ResponseWriter, r *http.Request) {
	if h.core == nil {
		h.writeError(w, 404, "not_found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/api/v3/core/shutdown" {
		if expected := r.Header.Values("X-ModelRouter-Core-Identity"); len(expected) > 0 && (len(expected) != 1 || h.core.Identity == nil || expected[0] != h.core.Identity()) {
			h.writeError(w, 409, "core_identity_changed")
			return
		}
		var operation lifecycle.OperationID
		if operations := r.Header.Values("X-ModelRouter-Operation-ID"); len(operations) > 0 {
			if len(operations) != 1 {
				h.writeError(w, 400, "invalid_request")
				return
			}
			parsed, err := lifecycle.ParseOperationID(operations[0])
			if err != nil {
				h.writeError(w, 400, "invalid_request")
				return
			}
			operation = parsed
		}
		if r.ContentLength != 0 || r.URL.RawQuery != "" {
			h.writeError(w, 400, "invalid_request")
			return
		}
		var result ShutdownResult
		if operation != "" && h.core.ShutdownOperation != nil {
			result = h.core.ShutdownOperation(operation)
		} else {
			result = h.core.Shutdown()
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	tail := 200
	if r.URL.RawQuery != "" {
		values, err := r.URL.Query()["tail"], error(nil)
		if len(values) != 1 || len(r.URL.Query()) != 1 {
			h.writeError(w, 400, "invalid_request")
			return
		}
		tail, err = strconv.Atoi(values[0])
		if err != nil || tail < 0 || tail > 500 {
			h.writeError(w, 400, "invalid_request")
			return
		}
	}
	_ = json.NewEncoder(w).Encode(h.core.Logs(tail))
}
