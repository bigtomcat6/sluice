package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

type SelectionResult struct {
	Endpoint          string           `json:"endpoint"`
	Previous          string           `json:"previous"`
	Current           string           `json:"current"`
	Changed           bool             `json:"changed"`
	Generation        int64            `json:"generation"`
	SelectedAt        string           `json:"selected_at"`
	FinishingSessions map[string]int64 `json:"finishing_sessions"`
	// Pin is always present on the wire and null after an unpin. ConfigRevision
	// is the published revision the receipt belongs to.
	Pin            *SelectionPin `json:"pin"`
	ConfigRevision string        `json:"config_revision,omitempty"`
	Warnings       []string      `json:"warnings,omitempty"`
}

// SelectionPin is the durable manual override projected on the wire. ExpiresAt
// is explicit null when the route has no known next actual order change.
type SelectionPin struct {
	Provider  string  `json:"provider"`
	PinnedAt  string  `json:"pinned_at"`
	ExpiresAt *string `json:"expires_at"`
}

// SelectionError is the one safe error shape for pin and unpin. A failed pin
// never reports a partial selection, so it carries no receipt metadata.
type SelectionError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *SelectionError) Error() string { return e.Code + ": " + e.Message }

// SelectionPinner is the only mutation surface for a route pin. Pin's revision
// is checked inside the session commit lock; an empty revision skips the check.
// Unpin is idempotent.
type SelectionPinner interface {
	Pin(context.Context, string, string, string) (SelectionResult, error)
	Unpin(context.Context, string) (SelectionResult, error)
}

func NewSelectionHandler(source SnapshotSource, token, host string, pinner SelectionPinner) http.Handler {
	h := NewHandler(source, token, host).(*Handler)
	h.pinner = pinner
	return h
}

var selectionPathRE = regexp.MustCompile(`^/api/v3/endpoints/([a-z0-9][a-z0-9._-]{0,63})/selection$`)

func selectionEndpoint(rawURI string) string {
	match := selectionPathRE.FindStringSubmatch(rawURI)
	if match == nil {
		return ""
	}
	return match[1]
}

func (h *Handler) serveSelection(w http.ResponseWriter, r *http.Request, endpoint string) {
	switch r.Method {
	case http.MethodPost:
		h.serveSelectionPin(w, r, endpoint)
	case http.MethodDelete:
		h.serveSelectionUnpin(w, r, endpoint)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		h.writeSelectionError(w, 405, "method_not_allowed", "the method must be POST or DELETE")
	}
}

func (h *Handler) serveSelectionPin(w http.ResponseWriter, r *http.Request, endpoint string) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		h.writeSelectionError(w, 415, "unsupported_media_type", "Content-Type must be application/json with UTF-8 encoding")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		h.writeSelectionError(w, 413, "request_too_large", "selection request is too large")
		return
	}
	var body map[string]json.RawMessage
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil || json.Unmarshal(raw, &body) != nil || len(body) < 1 || len(body) > 2 {
		h.writeSelectionError(w, 400, "invalid_request", "selection request must be one JSON object containing provider and optional config_revision")
		return
	}
	for key := range body {
		if key != "provider" && key != "config_revision" {
			h.writeSelectionError(w, 400, "invalid_request", "selection request must be one JSON object containing provider and optional config_revision")
			return
		}
	}
	var provider string
	v := bytes.TrimSpace(body["provider"])
	if len(v) == 0 || v[0] != '"' || !validJSONUnicode(v) || json.Unmarshal(v, &provider) != nil || provider == "" {
		h.writeSelectionError(w, 400, "invalid_request", "provider is required")
		return
	}
	var revision string
	if rawRevision, ok := body["config_revision"]; ok {
		value := bytes.TrimSpace(rawRevision)
		if len(value) == 0 || value[0] != '"' || !validJSONUnicode(value) || json.Unmarshal(value, &revision) != nil {
			h.writeSelectionError(w, 400, "invalid_request", "config_revision must be a string")
			return
		}
	}
	if h.pinner == nil {
		h.writeSelectionError(w, 503, "store_unavailable", "selection persistence is unavailable")
		return
	}
	result, err := h.pinner.Pin(r.Context(), endpoint, provider, revision)
	if err != nil {
		h.writeSelectionCallError(w, err)
		return
	}
	h.writeSelectionResult(w, result)
}

func (h *Handler) serveSelectionUnpin(w http.ResponseWriter, r *http.Request, endpoint string) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		h.writeSelectionError(w, 413, "request_too_large", "selection request is too large")
		return
	}
	if len(raw) != 0 {
		h.writeSelectionError(w, 400, "invalid_request", "selection DELETE requires an empty body")
		return
	}
	if h.pinner == nil {
		h.writeSelectionError(w, 503, "store_unavailable", "selection persistence is unavailable")
		return
	}
	result, err := h.pinner.Unpin(r.Context(), endpoint)
	if err != nil {
		h.writeSelectionCallError(w, err)
		return
	}
	h.writeSelectionResult(w, result)
}

func (h *Handler) writeSelectionResult(w http.ResponseWriter, result SelectionResult) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

func (h *Handler) writeSelectionCallError(w http.ResponseWriter, err error) {
	if e, ok := err.(*SelectionError); ok && e != nil && (e.Status == 400 || e.Status == 404 || e.Status == 409 || e.Status == 422 || e.Status == 503) {
		h.writeSelectionErrorValue(w, e)
		return
	}
	h.writeSelectionError(w, 503, "store_unavailable", "selection persistence is unavailable")
}

func (h *Handler) writeSelectionError(w http.ResponseWriter, status int, code, message string) {
	h.writeSelectionErrorValue(w, &SelectionError{Status: status, Code: code, Message: message})
}

func (h *Handler) writeSelectionErrorValue(w http.ResponseWriter, e *SelectionError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(map[string]*SelectionError{"error": e})
}
