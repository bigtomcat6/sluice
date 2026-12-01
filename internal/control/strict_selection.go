package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/strictselection"
)

const scopeCapabilityHeader = "X-ModelRouter-Scope-Capability"

// StrictSelectionAPI binds the opt-in OpenCode strict control plane to the
// existing authenticated control listener. The trusted native boundary uses the
// control Bearer; the paired plugin uses only its per-scope capability.
type StrictSelectionAPI struct {
	Authority    *strictselection.Authority
	View         func() *configured.View
	HostPort     string
	ControlToken string
	// Freezer is supplied by the app and resolves the selected route's
	// immutable credential value. It is never reachable from the plugin API
	// except through Claim.
	Freezer strictselection.Freezer
}

// StrictScopeList is the trusted GUI projection. It never includes a
// capability.
type StrictScopeList struct {
	Scopes []strictselection.Scope `json:"scopes"`
}

// StrictSelectionRead is the plugin's read-only pending-selection projection.
type StrictSelectionRead struct {
	Selection strictselection.Selection `json:"selection"`
	Revision  int64                     `json:"selection_revision"`
}

// WithStrictSelection installs the closed /api/v3/opencode namespace. A request
// outside that namespace is delegated unchanged to the existing control
// handler, so ordinary selections, pins, configuration and attempts keep their
// current behavior.
func WithStrictSelection(next http.Handler, api *StrictSelectionAPI) http.Handler {
	return &strictSelectionHandler{next: next, api: api}
}

type strictSelectionHandler struct {
	next http.Handler
	api  *StrictSelectionAPI
}

var strictScopePathRE = regexp.MustCompile(`^/api/v3/opencode/scopes/([0-9a-f]{32})(/selection)?$`)
var strictScopePath = "/api/v3/opencode/scopes"

func (h *strictSelectionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/v3/opencode/") {
		h.next.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// The strict namespace accepts only the exact raw path. Percent-encoded or
	// cleaned spellings never become a scope/capability selector.
	if r.RequestURI != r.URL.Path {
		if r.URL.RawQuery != "" {
			h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		} else {
			h.writeStrictError(w, http.StatusNotFound, "not_found", "the strict selection path is not available")
		}
		return
	}
	if h.api == nil || h.api.Authority == nil || h.api.View == nil {
		h.writeStrictError(w, http.StatusServiceUnavailable, "strict_unavailable", "strict selection is unavailable")
		return
	}
	if !hostAllowed(r, h.api.HostPort) || !originAllowed(r, h.api.HostPort) {
		h.writeStrictError(w, http.StatusForbidden, "forbidden", "the request host or origin is not allowed")
		return
	}
	switch {
	case r.URL.Path == strictScopePath:
		h.serveScopes(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/api/v3/opencode/plugin/"):
		h.servePlugin(w, r)
		return
	}
	match := strictScopePathRE.FindStringSubmatch(r.URL.Path)
	if match == nil {
		h.writeStrictError(w, http.StatusNotFound, "not_found", "the strict selection path is not available")
		return
	}
	if !h.controlAuthorized(r) {
		h.writeStrictError(w, http.StatusUnauthorized, "unauthorized", "a valid control token is required")
		return
	}
	scopeID, selection := match[1], match[2] != ""
	if selection {
		if r.URL.RawQuery != "" {
			h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		h.serveSelectionWrite(w, r, scopeID)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if r.URL.RawQuery != "" {
			h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
			return
		}
		scope, err := h.api.Authority.Lookup(scopeID)
		if err != nil {
			h.writeStrictScopeError(w, err)
			return
		}
		h.writeStrictJSON(w, scope)
	case http.MethodDelete:
		if r.URL.RawQuery != "" {
			h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "DELETE requires an empty body and no query")
			return
		}
		if raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1)); err != nil || len(raw) != 0 {
			h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "DELETE requires an empty body and no query")
			return
		}
		if err := h.api.Authority.Revoke(scopeID); err != nil {
			h.writeStrictScopeError(w, err)
			return
		}
		h.writeStrictJSON(w, map[string]bool{"revoked": true})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET or DELETE")
	}
}

func (h *strictSelectionHandler) controlAuthorized(r *http.Request) bool {
	token, ok := bearerToken(r.Header)
	return ok && constantTimeEqual(token, h.api.ControlToken)
}

func (h *strictSelectionHandler) capability(r *http.Request) (string, bool) {
	var values []string
	keys := 0
	for key, entries := range r.Header {
		if strings.EqualFold(key, scopeCapabilityHeader) {
			keys++
			values = append(values, entries...)
		}
	}
	if keys != 1 || len(values) != 1 || values[0] == "" || len(values[0]) > 128 {
		return "", false
	}
	return values[0], true
}

func (h *strictSelectionHandler) serveScopes(w http.ResponseWriter, r *http.Request) {
	if !h.controlAuthorized(r) {
		h.writeStrictError(w, http.StatusUnauthorized, "unauthorized", "a valid control token is required")
		return
	}
	if r.URL.RawQuery != "" {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.writeStrictJSON(w, StrictScopeList{Scopes: h.api.Authority.List()})
	case http.MethodPost:
		var body struct {
			InstanceID string `json:"instance_id"`
			Location   string `json:"location"`
		}
		if err := h.decodeStrictBody(w, r, 4<<10, &body); err != nil {
			return
		}
		pair, err := h.api.Authority.Register(body.InstanceID, body.Location)
		if err != nil {
			h.writeStrictAuthorityError(w, err)
			return
		}
		h.writeStrictJSON(w, pair)
	default:
		w.Header().Set("Allow", "GET, POST")
		h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET or POST")
	}
}

func (h *strictSelectionHandler) serveSelectionWrite(w http.ResponseWriter, r *http.Request, scopeID string) {
	var body struct {
		SelectionRevision int64  `json:"selection_revision"`
		Endpoint          string `json:"endpoint"`
		Provider          string `json:"provider"`
		Model             string `json:"model"`
	}
	if err := h.decodeStrictBody(w, r, 4<<10, &body); err != nil {
		return
	}
	if body.SelectionRevision < 0 {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "selection_revision must be non-negative")
		return
	}
	view := h.api.View()
	if view == nil {
		h.writeStrictError(w, http.StatusServiceUnavailable, "strict_unavailable", "strict selection is unavailable")
		return
	}
	scope, err := h.api.Authority.SetSelection(scopeID, body.SelectionRevision, body.Endpoint, body.Provider, body.Model, view)
	if err != nil {
		h.writeStrictScopeError(w, err)
		return
	}
	h.writeStrictJSON(w, scope)
}

func (h *strictSelectionHandler) servePlugin(w http.ResponseWriter, r *http.Request) {
	capability, ok := h.capability(r)
	if !ok {
		h.writeStrictError(w, http.StatusUnauthorized, "capability_invalid", "a scope capability is required")
		return
	}
	if r.URL.RawQuery != "" {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v3/opencode/plugin")
	switch path {
	case "/selection":
		if r.Method != http.MethodGet || r.ContentLength > 0 {
			w.Header().Set("Allow", http.MethodGet)
			h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET")
			return
		}
		selection, revision, err := h.api.Authority.ReadSelection(capability)
		if err != nil {
			h.writeStrictAuthorityError(w, err)
			return
		}
		h.writeStrictJSON(w, StrictSelectionRead{Selection: selection, Revision: revision})
	case "/catalog":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body struct {
			Entries []strictselection.CatalogEntry `json:"entries"`
		}
		if err := h.decodeStrictBody(w, r, 64<<10, &body); err != nil {
			return
		}
		if body.Entries == nil {
			body.Entries = []strictselection.CatalogEntry{}
		}
		if err := h.api.Authority.PublishCatalog(capability, body.Entries); err != nil {
			h.writeStrictAuthorityError(w, err)
			return
		}
		h.writeStrictJSON(w, map[string]bool{"published": true})
	case "/claims":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body struct {
			Session   string `json:"session"`
			HumanRoot string `json:"human_root"`
			Endpoint  string `json:"endpoint"`
			Model     string `json:"model"`
		}
		if err := h.decodeStrictBody(w, r, 4<<10, &body); err != nil {
			return
		}
		result, err := h.api.Authority.Claim(r.Context(), capability, strictselection.ClaimInput{
			Session: body.Session, HumanRoot: body.HumanRoot, Endpoint: body.Endpoint, Model: body.Model,
		}, h.api.Freezer)
		if err != nil {
			h.writeStrictAuthorityError(w, err)
			return
		}
		h.writeStrictJSON(w, result)
	case "/release":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeStrictError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body struct {
			Handle string `json:"handle"`
		}
		if err := h.decodeStrictBody(w, r, 4<<10, &body); err != nil {
			return
		}
		if err := h.api.Authority.Release(capability, body.Handle); err != nil {
			h.writeStrictAuthorityError(w, err)
			return
		}
		h.writeStrictJSON(w, map[string]bool{"released": true})
	default:
		h.writeStrictError(w, http.StatusNotFound, "not_found", "the plugin path is not available")
	}
}

func (h *strictSelectionHandler) decodeStrictBody(w http.ResponseWriter, r *http.Request, max int64, dst any) error {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		h.writeStrictError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json with UTF-8 encoding")
		return errors.New("unsupported media type")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		h.writeStrictError(w, http.StatusRequestEntityTooLarge, "request_too_large", "the request is too large")
		return err
	}
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "the request body is not a strict JSON object")
		return errors.New("invalid body")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "the request body is not a strict JSON object")
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		h.writeStrictError(w, http.StatusBadRequest, "invalid_request", "the request body must contain one JSON value")
		return errors.New("trailing body")
	}
	return nil
}

func (h *strictSelectionHandler) writeStrictJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (h *strictSelectionHandler) writeStrictError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (h *strictSelectionHandler) writeStrictScopeError(w http.ResponseWriter, err error) {
	var selectionErr *strictselection.Error
	if errors.As(err, &selectionErr) && selectionErr.Code == strictselection.CodeScopeUnknown {
		h.writeStrictError(w, http.StatusNotFound, "scope_not_found", "the scope is not available")
		return
	}
	h.writeStrictAuthorityError(w, err)
}

func (h *strictSelectionHandler) writeStrictAuthorityError(w http.ResponseWriter, err error) {
	var selectionErr *strictselection.Error
	if !errors.As(err, &selectionErr) {
		h.writeStrictError(w, http.StatusServiceUnavailable, "strict_unavailable", "strict selection is unavailable")
		return
	}
	switch selectionErr.Code {
	case strictselection.CodeCapabilityInvalid, strictselection.CodeScopeUnknown:
		h.writeStrictError(w, http.StatusUnauthorized, selectionErr.Code, "the scope capability is not valid")
	case strictselection.CodeScopeRevoked, strictselection.CodeScopeExpired:
		h.writeStrictError(w, http.StatusGone, selectionErr.Code, "the scope is no longer available")
	case strictselection.CodeBindingExpired:
		h.writeStrictError(w, http.StatusGone, selectionErr.Code, "the turn binding expired; start a new turn")
	case strictselection.CodeBindingTerminal, strictselection.CodeBindingUnknown, strictselection.CodeBindingScopeMismatch, strictselection.CodeBindingTargetMismatch, strictselection.CodeContinuationUnbound:
		h.writeStrictError(w, http.StatusConflict, selectionErr.Code, "the turn binding is no longer usable")
	case strictselection.CodeSelectionConflict, strictselection.CodeSelectionMissing, strictselection.CodeSelectionMismatch:
		h.writeStrictError(w, http.StatusConflict, selectionErr.Code, "the next-turn selection is not available for this request")
	case strictselection.CodeSelectionInvalid, strictselection.CodeCatalogInvalid, strictselection.CodeHumanRootInvalid, strictselection.CodeSessionInvalid, strictselection.CodeScopeInvalid:
		h.writeStrictError(w, http.StatusBadRequest, selectionErr.Code, "the strict selection request is invalid")
	case strictselection.CodeScopeCapacity, strictselection.CodeBindingCapacity, strictselection.CodeSelectionUnavailable, strictselection.CodeFreezeFailed, strictselection.CodeTargetUnsupported:
		h.writeStrictError(w, http.StatusServiceUnavailable, selectionErr.Code, "the strict selection target is unavailable")
	default:
		h.writeStrictError(w, http.StatusServiceUnavailable, "strict_unavailable", "strict selection is unavailable")
	}
}
