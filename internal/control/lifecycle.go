package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
)

// Exact lifecycle URIs. They are matched against the raw request URI, never a
// cleaned or decoded path, so an encoded variant is not a control route.
const (
	lifecyclePath = "/api/v3/core/lifecycle"
	stopIdlePath  = "/api/v3/core/stop-if-idle"
	activatePath  = "/api/v3/core/activate"

	lifecycleBodyLimit = 4 << 10
)

// LifecycleAPI is the closed Core lifecycle control surface. It is owned by the
// app; control only performs transport, strict decoding and typed error
// mapping. Get must never invent process or build identity.
type LifecycleAPI struct {
	Get        func() lifecycle.CoreLifecycle
	StopIfIdle func(lifecycle.StopIfIdleRequest) (lifecycle.StopResult, error)
	Activate   func(lifecycle.OperationID) error
}

// WithLifecycle installs the lifecycle endpoints on a handler built by
// NewHandler. Like WithCore, it is a one-time composition helper.
func WithLifecycle(h http.Handler, api LifecycleAPI) http.Handler {
	h.(*Handler).lifecycle = &api
	return h
}

func isLifecyclePath(path string) bool {
	return path == lifecyclePath || path == stopIdlePath || path == activatePath
}

func (h *Handler) serveLifecycle(w http.ResponseWriter, r *http.Request) {
	if r.RequestURI != r.URL.Path || !isLifecyclePath(r.RequestURI) {
		h.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	switch r.URL.Path {
	case lifecyclePath:
		h.serveLifecycleGet(w, r)
	case stopIdlePath:
		h.serveStopIfIdle(w, r)
	case activatePath:
		h.serveActivate(w, r)
	default:
		h.writeError(w, http.StatusNotFound, "not_found")
	}
}

func (h *Handler) serveLifecycleGet(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if h.lifecycle == nil || h.lifecycle.Get == nil {
		h.writeError(w, http.StatusServiceUnavailable, "core_unavailable")
		return
	}
	h.writeLifecycleJSON(w, http.StatusOK, h.lifecycle.Get())
}

func (h *Handler) serveStopIfIdle(w http.ResponseWriter, r *http.Request) {
	if !h.requireCoreIdentity(w, r) {
		return
	}
	raw, ok := h.readLifecycleBody(w, r)
	if !ok {
		return
	}
	request, err := decodeStopIfIdle(raw)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if h.lifecycle == nil || h.lifecycle.StopIfIdle == nil {
		h.writeError(w, http.StatusServiceUnavailable, "core_unavailable")
		return
	}
	result, err := h.lifecycle.StopIfIdle(request)
	if err != nil {
		h.writeLifecycleGateError(w, err)
		return
	}
	h.writeLifecycleJSON(w, http.StatusAccepted, result)
}

func (h *Handler) serveActivate(w http.ResponseWriter, r *http.Request) {
	if !h.requireCoreIdentity(w, r) {
		return
	}
	raw, ok := h.readLifecycleBody(w, r)
	if !ok {
		return
	}
	operation, err := decodeActivate(raw)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if h.lifecycle == nil || h.lifecycle.Activate == nil {
		h.writeError(w, http.StatusServiceUnavailable, "core_unavailable")
		return
	}
	if err := h.lifecycle.Activate(operation); err != nil {
		h.writeLifecycleGateError(w, err)
		return
	}
	h.writeLifecycleJSON(w, http.StatusAccepted, struct {
		State       string                `json:"state"`
		OperationID lifecycle.OperationID `json:"operation_id"`
	}{State: "activated", OperationID: operation})
}

func (h *Handler) requireCoreIdentity(w http.ResponseWriter, r *http.Request) bool {
	if h.core == nil || h.core.Identity == nil {
		h.writeError(w, http.StatusConflict, "core_identity_changed")
		return false
	}
	values := r.Header.Values("X-ModelRouter-Core-Identity")
	if len(values) != 1 || values[0] == "" || values[0] != h.core.Identity() {
		h.writeError(w, http.StatusConflict, "core_identity_changed")
		return false
	}
	return true
}

func (h *Handler) readLifecycleBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 ||
		(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		h.writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, lifecycleBodyLimit))
	if err != nil || len(raw) > lifecycleBodyLimit {
		h.writeError(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return nil, false
	}
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil || !json.Valid(raw) || !configUnicode(raw) {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	return raw, true
}

func lifecycleObject(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, errors.New("invalid_request")
	}
	permitted := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		permitted[key] = struct{}{}
	}
	for key := range object {
		if _, ok := permitted[key]; !ok {
			return nil, errors.New("invalid_request")
		}
	}
	return object, nil
}

func lifecycleField(object map[string]json.RawMessage, key string) ([]byte, error) {
	raw, ok := object[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("invalid_request")
	}
	return raw, nil
}

func lifecycleText(object map[string]json.RawMessage, key string) (string, error) {
	raw, err := lifecycleField(object, key)
	if err != nil {
		return "", err
	}
	value := bytes.TrimSpace(raw)
	if len(value) < 2 || value[0] != '"' || !validJSONUnicode(value) {
		return "", errors.New("invalid_request")
	}
	var decoded string
	if json.Unmarshal(value, &decoded) != nil {
		return "", errors.New("invalid_request")
	}
	return decoded, nil
}

func decodeStopIfIdle(raw []byte) (lifecycle.StopIfIdleRequest, error) {
	object, err := lifecycleObject(raw, "operation_id", "min_idle_seconds", "launch_fingerprint")
	if err != nil {
		return lifecycle.StopIfIdleRequest{}, err
	}
	operationText, err := lifecycleText(object, "operation_id")
	if err != nil {
		return lifecycle.StopIfIdleRequest{}, err
	}
	operation, err := lifecycle.ParseOperationID(operationText)
	if err != nil {
		return lifecycle.StopIfIdleRequest{}, err
	}
	idleRaw, err := lifecycleField(object, "min_idle_seconds")
	if err != nil {
		return lifecycle.StopIfIdleRequest{}, err
	}
	var idle int64
	if json.Unmarshal(idleRaw, &idle) != nil {
		return lifecycle.StopIfIdleRequest{}, errors.New("invalid_request")
	}
	fingerprint, err := lifecycleText(object, "launch_fingerprint")
	if err != nil || fingerprint == "" {
		return lifecycle.StopIfIdleRequest{}, errors.New("invalid_request")
	}
	return lifecycle.StopIfIdleRequest{OperationID: operation, MinIdleSeconds: idle, LaunchFingerprint: fingerprint}, nil
}

func decodeActivate(raw []byte) (lifecycle.OperationID, error) {
	object, err := lifecycleObject(raw, "operation_id")
	if err != nil {
		return "", err
	}
	operationText, err := lifecycleText(object, "operation_id")
	if err != nil {
		return "", err
	}
	return lifecycle.ParseOperationID(operationText)
}

func (h *Handler) writeLifecycleGateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, lifecycle.ErrNotIdle):
		h.writeError(w, http.StatusConflict, "core_not_idle")
	case errors.Is(err, lifecycle.ErrNotReady):
		h.writeError(w, http.StatusConflict, "core_not_ready")
	case errors.Is(err, lifecycle.ErrStopConflict):
		h.writeError(w, http.StatusConflict, lifecycle.CodeCoreStopNotCurrent)
	case errors.Is(err, lifecycle.ErrActivationConflict):
		h.writeError(w, http.StatusConflict, "core_activation_conflict")
	case errors.Is(err, lifecycle.ErrActivationUnavailable):
		h.writeError(w, http.StatusConflict, "core_activation_unavailable")
	case errors.Is(err, lifecycle.ErrInvalidStop):
		h.writeError(w, http.StatusBadRequest, "invalid_request")
	default:
		h.writeError(w, http.StatusServiceUnavailable, "core_unavailable")
	}
}

func (h *Handler) writeLifecycleJSON(w http.ResponseWriter, status int, value any) {
	blob, err := json.Marshal(value)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(blob)
}
