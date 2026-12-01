package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/opendesign"
)

// QuotaAuthAPI is the Core's bounded device-authorization boundary. Every
// callback receives only the provider ID and the exact public selector the
// operation declared; the Core resolves the authoritative identity, secrets and
// workspace itself. A nil callback is unavailable, never a fallback.
type QuotaAuthAPI struct {
	Status  func(context.Context, string) (opendesign.AuthState, error)
	Start   func(context.Context, string, string) (opendesign.AuthState, error)
	Poll    func(context.Context, string, string) (opendesign.AuthState, error)
	Confirm func(context.Context, string, string, string) (opendesign.AuthState, error)
	Cancel  func(context.Context, string, string) (opendesign.AuthState, error)
	Remove  func(context.Context, string, string) (opendesign.AuthState, error)
}

// WithQuotaAuth attaches the separate login/binding path. It never changes the
// snapshot producer, routing or the existing quota read route.
func WithQuotaAuth(handler http.Handler, api QuotaAuthAPI) http.Handler {
	handler.(*Handler).quotaAuth = &api
	return handler
}

const (
	// quotaAuthBodyLimit is the reviewed 4 KiB login-control body bound.
	quotaAuthBodyLimit = 4 << 10
	// quotaAuthResponseLimit bounds the whole public state projection.
	quotaAuthResponseLimit = 64 << 10
)

var (
	quotaAuthPath = regexp.MustCompile(`^/api/v3/providers/([a-z0-9][a-z0-9._-]{0,63})/quota-auth(/(start|poll|confirm|cancel))?$`)

	quotaAuthRevisionRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	quotaAuthIDRE       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// quotaAuthEndpoint splits one exact raw path into its provider and operation.
// Nothing is normalized: an encoded segment, trailing slash, query or unknown
// suffix is simply not this route.
func quotaAuthEndpoint(raw string) (string, string, bool) {
	match := quotaAuthPath.FindStringSubmatch(raw)
	if match == nil {
		return "", "", false
	}
	return match[1], strings.TrimPrefix(match[3], "/"), true
}

// quotaAuthMethods is the one accepted method per write operation.
func quotaAuthMethods(action string) string {
	switch action {
	case "start", "poll", "confirm", "cancel":
		return http.MethodPost
	}
	return ""
}

func (h *Handler) serveQuotaAuth(w http.ResponseWriter, r *http.Request, provider, action string) {
	w.Header().Set("Cache-Control", "no-store")
	api := h.quotaAuth
	if api == nil {
		h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
		return
	}
	ctx := r.Context()
	var (
		state opendesign.AuthState
		err   error
	)
	switch action {
	case "":
		if r.Method == http.MethodDelete {
			body, ok := h.readQuotaAuthBody(w, r, "binding_revision")
			if !ok {
				return
			}
			revision, ok := quotaAuthSelector(body, "binding_revision", quotaAuthIDRE)
			if !ok {
				h.writeError(w, http.StatusBadRequest, "invalid_request")
				return
			}
			if api.Remove == nil {
				h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
				return
			}
			state, err = api.Remove(ctx, provider, revision)
			break
		}
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if api.Status == nil {
			h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
			return
		}
		state, err = api.Status(ctx, provider)
	case "start":
		body, ok := h.readQuotaAuthBody(w, r, "config_revision")
		if !ok {
			return
		}
		revision, ok := quotaAuthSelector(body, "config_revision", quotaAuthRevisionRE)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if api.Start == nil {
			h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
			return
		}
		state, err = api.Start(ctx, provider, revision)
	case "poll":
		body, ok := h.readQuotaAuthBody(w, r, "attempt_id")
		if !ok {
			return
		}
		attempt, ok := quotaAuthSelector(body, "attempt_id", quotaAuthIDRE)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if api.Poll == nil {
			h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
			return
		}
		state, err = api.Poll(ctx, provider, attempt)
	case "confirm":
		body, ok := h.readQuotaAuthBody(w, r, "attempt_id", "config_revision")
		if !ok {
			return
		}
		attempt, ok := quotaAuthSelector(body, "attempt_id", quotaAuthIDRE)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		revision, ok := quotaAuthSelector(body, "config_revision", quotaAuthRevisionRE)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if api.Confirm == nil {
			h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
			return
		}
		state, err = api.Confirm(ctx, provider, attempt, revision)
	case "cancel":
		body, ok := h.readQuotaAuthBody(w, r, "attempt_id")
		if !ok {
			return
		}
		attempt, ok := quotaAuthSelector(body, "attempt_id", quotaAuthIDRE)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if api.Cancel == nil {
			h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
			return
		}
		state, err = api.Cancel(ctx, provider, attempt)
	default:
		h.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		h.writeQuotaAuthFailure(w, err)
		return
	}
	// The public contract declares warnings as an array. A producer that returns
	// no warnings may hold a nil slice, which would otherwise marshal as null and
	// fail every strict decoder; the projection always emits [].
	if state.Warnings == nil {
		state.Warnings = []string{}
	}
	body, marshalErr := json.Marshal(state)
	if marshalErr != nil || len(body) > quotaAuthResponseLimit {
		// An over-bound projection is unavailable, never truncated and never a
		// partially successful login.
		h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// readQuotaAuthBody enforces one strict JSON object with exactly the operation's
// fields for every write. The size bound is applied before parsing.
func (h *Handler) readQuotaAuthBody(w http.ResponseWriter, r *http.Request, fields ...string) (map[string]json.RawMessage, bool) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 ||
		params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, quotaAuthBodyLimit+1))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	if len(raw) > quotaAuthBodyLimit {
		h.writeError(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return nil, false
	}
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil || !json.Valid(raw) || !configUnicode(raw) {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil || len(body) != len(fields) {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	for _, field := range fields {
		if _, ok := body[field]; !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return nil, false
		}
	}
	return body, true
}

// quotaAuthSelector reads one required string selector and validates its fixed
// grammar. Nulls, numbers, objects and trailing text are rejected.
func quotaAuthSelector(body map[string]json.RawMessage, field string, pattern *regexp.Regexp) (string, bool) {
	raw := strings.TrimSpace(string(body[field]))
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	var value string
	if json.Unmarshal([]byte(raw), &value) != nil || !pattern.MatchString(value) {
		return "", false
	}
	return value, true
}

// writeQuotaAuthFailure maps every Core failure onto one fixed status and code.
// A vendor 401/403 is a business failure of the authorization attempt, never a
// replayed Core Bearer rejection.
func (h *Handler) writeQuotaAuthFailure(w http.ResponseWriter, err error) {
	code := ""
	var cfg *ConfigError
	if errors.As(err, &cfg) && cfg != nil {
		code = cfg.Code
	} else {
		var fixed *opendesign.Error
		if errors.As(err, &fixed) && fixed != nil {
			code = fixed.Code
		}
	}
	switch code {
	case "provider_not_found", "quota_auth_unsupported":
		h.writeError(w, http.StatusNotFound, code)
	case "config_changed", "credential_unavailable", "authorization_expired", "binding_not_found":
		h.writeError(w, http.StatusConflict, code)
	case "authorization_busy":
		h.writeError(w, http.StatusServiceUnavailable, code)
	default:
		// Not-found from the manager means no matching binding; any other
		// protocol, network, store or malformed-response failure is unavailable.
		if code == opendesign.CodeNotFound {
			h.writeError(w, http.StatusConflict, "binding_not_found")
			return
		}
		h.writeError(w, http.StatusServiceUnavailable, "quota_auth_unavailable")
	}
}
