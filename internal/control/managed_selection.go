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
	"sluice/internal/managedselection"
)

// ManagedSelectionAPI binds the additive /api/v3/opencode-managed namespace to
// the existing authenticated control listener. Trusted native pairing and
// selection writes use the control Bearer; the paired plugin uses only its
// per-scope capability. The old /api/v3/opencode namespace is untouched.
type ManagedSelectionAPI struct {
	Authority    *managedselection.Authority
	View         func() *configured.View
	Freezer      managedselection.Freezer
	HostPort     string
	ControlToken string
	// DataEndpoint is the loopback data listener base URL, for example
	// "http://127.0.0.1:8787". It is returned only inside a single-use API
	// permit response.
	DataEndpoint string
}

// WithManagedSelection installs the closed managed namespace. Requests outside
// it are delegated unchanged, so the strict, ordinary control, configuration
// and attempt surfaces keep their current behavior.
func WithManagedSelection(next http.Handler, api *ManagedSelectionAPI) http.Handler {
	return &managedSelectionHandler{next: next, api: api}
}

type managedSelectionHandler struct {
	next http.Handler
	api  *ManagedSelectionAPI
}

var managedScopePathRE = regexp.MustCompile(`^/api/v3/opencode-managed/scopes/([0-9a-f]{32})(/selection)?$`)

const (
	managedPrefix    = "/api/v3/opencode-managed/"
	managedScopes    = "/api/v3/opencode-managed/scopes"
	managedPlugin    = "/api/v3/opencode-managed/plugin"
	managedBodyLimit = 4 << 10
	managedCatalog   = 32 << 10
)

func (h *managedSelectionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != managedScopes && !strings.HasPrefix(r.URL.Path, managedPrefix) {
		h.next.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Only the exact raw path is a selector. Percent-encoded or cleaned
	// spellings never become a scope/capability selector.
	if r.RequestURI != r.URL.Path {
		if r.URL.RawQuery != "" {
			h.writeError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		} else {
			h.writeError(w, http.StatusNotFound, "not_found", "the managed selection path is not available")
		}
		return
	}
	if h.api == nil || h.api.Authority == nil {
		h.writeError(w, http.StatusServiceUnavailable, "managed_unavailable", "managed selection is unavailable")
		return
	}
	if !hostAllowed(r, h.api.HostPort) || !originAllowed(r, h.api.HostPort) {
		h.writeError(w, http.StatusForbidden, "forbidden", "the request host or origin is not allowed")
		return
	}
	switch {
	case r.URL.Path == managedScopes:
		h.serveScopes(w, r)
		return
	case strings.HasPrefix(r.URL.Path, managedPlugin+"/"):
		h.servePlugin(w, r)
		return
	}
	match := managedScopePathRE.FindStringSubmatch(r.URL.Path)
	if match == nil {
		h.writeError(w, http.StatusNotFound, "not_found", "the managed selection path is not available")
		return
	}
	if !h.controlAuthorized(r) {
		h.writeError(w, http.StatusUnauthorized, "unauthorized", "a valid control token is required")
		return
	}
	scopeID, selection := match[1], match[2] != ""
	if selection {
		if r.URL.RawQuery != "" {
			h.writeError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		h.serveSelection(w, r, scopeID)
		return
	}
	if r.URL.RawQuery != "" {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !h.emptyBody(w, r) {
			return
		}
		scope, err := h.api.Authority.Lookup(scopeID)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, scope)
	case http.MethodDelete:
		if !h.emptyBody(w, r) {
			return
		}
		if err := h.api.Authority.Revoke(scopeID); err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, managedselection.RevokeResult{Revoked: true})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET or DELETE")
	}
}

func (h *managedSelectionHandler) controlAuthorized(r *http.Request) bool {
	token, ok := bearerToken(r.Header)
	return ok && constantTimeEqual(token, h.api.ControlToken)
}

func (h *managedSelectionHandler) capability(r *http.Request) (string, bool) {
	token, ok := bearerToken(r.Header)
	if !ok || token == "" || len(token) > 128 {
		return "", false
	}
	return token, true
}

func (h *managedSelectionHandler) serveScopes(w http.ResponseWriter, r *http.Request) {
	if !h.controlAuthorized(r) {
		h.writeError(w, http.StatusUnauthorized, "unauthorized", "a valid control token is required")
		return
	}
	if r.URL.RawQuery != "" {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !h.emptyBody(w, r) {
			return
		}
		h.writeJSON(w, h.api.Authority.List())
	case http.MethodPost:
		var body managedselection.PairRequest
		if err := h.decodeStrictBody(w, r, managedBodyLimit, &body); err != nil {
			return
		}
		pair, err := h.api.Authority.Pair(body.InstanceID, body.Location, body.Epoch)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, pair)
	default:
		w.Header().Set("Allow", "GET, POST")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET or POST")
	}
}

func (h *managedSelectionHandler) serveSelection(w http.ResponseWriter, r *http.Request, scopeID string) {
	var body managedselection.SelectionRequest
	if err := h.decodeStrictBody(w, r, managedBodyLimit, &body); err != nil {
		return
	}
	scope, err := h.api.Authority.SetSelection(scopeID, body.SelectionRevision, body.Target, h.validateTarget)
	if err != nil {
		h.writeManagedError(w, err)
		return
	}
	h.writeJSON(w, scope)
}

// validateTarget checks an API target against the current published Core view.
// It never resolves a credential. Allocation is refused before any freeze, and
// the digest is compared for equality, never parsed as a number.
func (h *managedSelectionHandler) validateTarget(target managedselection.Target) error {
	if target.Kind != managedselection.TargetAPI {
		return nil
	}
	view := h.api.View()
	if view == nil || view.Graph() == nil {
		return &managedselection.Error{Code: managedselection.CodeTargetUnavailable}
	}
	if view.Revision() != target.ConfigRevision {
		return &managedselection.Error{Code: managedselection.CodeTargetUnavailable}
	}
	if _, err := view.Graph().RouteTarget(target.Endpoint, target.Provider, target.Model); err != nil {
		return &managedselection.Error{Code: managedselection.CodeTargetUnsupported}
	}
	if view.Graph().EndpointHasLegacyAllocation(target.Endpoint) {
		return &managedselection.Error{Code: managedselection.CodeManagedAllocationUnsupported}
	}
	return nil
}

func (h *managedSelectionHandler) servePlugin(w http.ResponseWriter, r *http.Request) {
	capability, ok := h.capability(r)
	if !ok {
		h.writeError(w, http.StatusUnauthorized, managedselection.CodeCapabilityInvalid, "a scope capability is required")
		return
	}
	if r.URL.RawQuery != "" {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "a query is not allowed")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, managedPlugin)
	switch path {
	case "/state":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be GET")
			return
		}
		if !h.emptyBody(w, r) {
			return
		}
		// The capability alone selects the scope. There is no scope_id
		// parameter, and this read never resolves a credential.
		scope, err := h.api.Authority.ScopeForCapability(capability)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, scope)
	case "/catalog":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body managedselection.CatalogPublishRequest
		if err := h.decodeStrictBody(w, r, managedCatalog, &body); err != nil {
			return
		}
		revision, err := h.api.Authority.PublishCatalog(capability, body.Epoch, body.CatalogRevision, body.Catalog)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, managedselection.CatalogPublishResult{CatalogRevision: revision})
	case "/claims":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		if h.api.Freezer == nil {
			h.writeError(w, http.StatusServiceUnavailable, "managed_unavailable", "managed selection is unavailable")
			return
		}
		var body managedselection.ClaimRequest
		if err := h.decodeStrictBody(w, r, managedBodyLimit, &body); err != nil {
			return
		}
		claim, err := h.api.Authority.Claim(r.Context(), capability, body, h.api.Freezer)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, claim)
	case "/send-permits":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body managedselection.SendPermitRequest
		if err := h.decodeStrictBody(w, r, managedBodyLimit, &body); err != nil {
			return
		}
		permit, err := h.api.Authority.Permit(capability, body, h.api.DataEndpoint)
		if err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, permit)
	case "/release":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method must be POST")
			return
		}
		var body managedselection.ReleaseRequest
		if err := h.decodeStrictBody(w, r, managedBodyLimit, &body); err != nil {
			return
		}
		if err := h.api.Authority.Release(capability, body); err != nil {
			h.writeManagedError(w, err)
			return
		}
		h.writeJSON(w, managedselection.ReleaseResult{Released: true})
	default:
		h.writeError(w, http.StatusNotFound, "not_found", "the plugin path is not available")
	}
}

func (h *managedSelectionHandler) emptyBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength > 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "this request requires an empty body")
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
	if err != nil || len(raw) != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "this request requires an empty body")
		return false
	}
	return true
}

func (h *managedSelectionHandler) decodeStrictBody(w http.ResponseWriter, r *http.Request, max int64, dst any) error {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		h.writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json with UTF-8 encoding")
		return errors.New("unsupported media type")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		h.writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "the request is too large")
		return err
	}
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "the request body is not a strict JSON object")
		return errors.New("invalid body")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "the request body is not a strict JSON object")
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "the request body must contain one JSON value")
		return errors.New("trailing body")
	}
	return nil
}

func (h *managedSelectionHandler) writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (h *managedSelectionHandler) writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ManagedErrorResponse{Error: managedselection.ErrorBody{Code: code, Message: message}})
}

func (h *managedSelectionHandler) writeManagedError(w http.ResponseWriter, err error) {
	var managed *managedselection.Error
	if !errors.As(err, &managed) || managed.Code == "" {
		h.writeError(w, http.StatusServiceUnavailable, "managed_unavailable", "managed selection is unavailable")
		return
	}
	status, message := managedStatus(managed.Code)
	h.writeError(w, status, managed.Code, message)
}

func managedStatus(code string) (int, string) {
	switch code {
	case managedselection.CodeCapabilityInvalid:
		return http.StatusUnauthorized, "the scope capability is not valid"
	case managedselection.CodeScopeNotFound:
		return http.StatusNotFound, "the scope is not available"
	case managedselection.CodeScopeRevoked, managedselection.CodeScopeExpired:
		return http.StatusGone, "the scope is no longer available"
	case managedselection.CodeBindingNotFound:
		return http.StatusNotFound, "the binding is not available"
	case managedselection.CodeBindingExpired, managedselection.CodePermitExpired:
		return http.StatusGone, "the grant has expired"
	case managedselection.CodeBindingTerminal, managedselection.CodeBindingScopeMismatch,
		managedselection.CodeClaimConflict, managedselection.CodePermitConflict, managedselection.CodePermitConsumed,
		managedselection.CodeSelectionConflict, managedselection.CodeCatalogConflict, managedselection.CodeScopeConflict:
		return http.StatusConflict, "the managed selection conflict is terminal for this request"
	case managedselection.CodeSelectionInvalid, managedselection.CodeCatalogInvalid, managedselection.CodeScopeInvalid,
		managedselection.CodeManagedAllocationUnsupported:
		return http.StatusBadRequest, "the managed selection request is invalid"
	case managedselection.CodeTargetUnsupported, managedselection.CodeTargetUnavailable,
		managedselection.CodeCredentialUnavailable, managedselection.CodeScopeCapacity, managedselection.CodeBindingCapacity:
		return http.StatusServiceUnavailable, "the managed target is unavailable"
	default:
		return http.StatusServiceUnavailable, "managed selection is unavailable"
	}
}
