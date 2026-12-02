package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sluice/internal/jsonstrict"
	"sluice/internal/modelcatalog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const CatalogRefreshPath = "/api/v3/catalog/refresh"

const (
	ModelPreviewPath         = "/api/v3/models/preview"
	MaxModelPreviewBodyBytes = 16 << 10
	MaxModelPreviewBytes     = modelcatalog.PreviewMaxBytes

	// ModelDescribePath resolves batch model limits from the local models.dev
	// snapshot. It needs no credential and never contacts an upstream provider.
	ModelDescribePath = "/api/v3/models/describe"
	// MaxModelDescribeBodyBytes allows 200 IDs of 4096 printable ASCII bytes
	// under maximal legal JSON escaping (\" and \\ double a byte; \uXXXX is
	// six times), plus the small envelope.
	MaxModelDescribeBodyBytes = 8 << 20
	MaxModelDescribeIDs       = 200
	MaxModelDescribeIDBytes   = 4096
	MaxModelDescribeURLBytes  = 2048
	MaxModelDescribeBytes     = 2 << 20
)

// ErrModelDescribeInvalid is the fixed describe decoder failure. It never
// carries the request body.
var ErrModelDescribeInvalid = errors.New("invalid model describe request")

type ModelDescribeRequest struct {
	BaseURL string   `json:"base_url,omitempty"`
	IDs     []string `json:"ids"`
}

func (r ModelDescribeRequest) String() string   { return "control.ModelDescribeRequest{ids}" }
func (r ModelDescribeRequest) GoString() string { return r.String() }

type ModelDescribeItem struct {
	ID              string  `json:"id"`
	ContextLimit    *int64  `json:"context_limit"`
	OutputLimit     *int64  `json:"output_limit"`
	Match           *string `json:"match"`
	OutputDefaulted bool    `json:"output_defaulted,omitempty"`
}

type ModelDescribeResponse struct {
	Items []ModelDescribeItem `json:"items"`
}

// DecodeModelDescribe strictly parses one describe request. Unknown, duplicate,
// case-variant and null fields are refused. IDs are 1-4096 printable ASCII
// bytes, at most 200 of them.
func DecodeModelDescribe(raw []byte) (ModelDescribeRequest, error) {
	var out ModelDescribeRequest
	invalid := func() (ModelDescribeRequest, error) { return ModelDescribeRequest{}, ErrModelDescribeInvalid }
	if len(raw) == 0 || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return invalid()
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return invalid()
	}
	for key, value := range top {
		switch key {
		case "base_url", "ids":
		default:
			return invalid()
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return invalid()
		}
	}
	ids, ok := top["ids"]
	if !ok {
		return invalid()
	}
	if value, ok := top["base_url"]; ok {
		if json.Unmarshal(value, &out.BaseURL) != nil || len(out.BaseURL) > MaxModelDescribeURLBytes {
			return invalid()
		}
	}
	var rawIDs []json.RawMessage
	if json.Unmarshal(ids, &rawIDs) != nil || len(rawIDs) < 1 || len(rawIDs) > MaxModelDescribeIDs {
		return invalid()
	}
	out.IDs = make([]string, 0, len(rawIDs))
	for _, rawID := range rawIDs {
		var id string
		if json.Unmarshal(rawID, &id) != nil || !describeID(id) {
			return invalid()
		}
		out.IDs = append(out.IDs, id)
	}
	return out, nil
}

// describeID accepts 1-4096 printable ASCII bytes with no control characters.
func describeID(id string) bool {
	if len(id) < 1 || len(id) > MaxModelDescribeIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

// ErrModelPreviewInvalid is the fixed decoder failure. It never carries the
// request body or a credential fragment.
var ErrModelPreviewInvalid = errors.New("invalid model preview request")

// ModelPreviewCredential is the closed unsaved credential union. It mirrors the
// saved provider auth grammar but has no keep, managed_local or file member.
type ModelPreviewCredential struct {
	Type string `json:"type"`
	Key  string `json:"key,omitempty"`
	Ref  string `json:"ref,omitempty"`
	Env  string `json:"env,omitempty"`
}

func (c ModelPreviewCredential) String() string   { return "control.ModelPreviewCredential{redacted}" }
func (c ModelPreviewCredential) GoString() string { return c.String() }

type ModelPreviewRequest struct {
	Protocol   string                 `json:"protocol"`
	Preset     *string                `json:"preset"`
	BaseURL    string                 `json:"base_url,omitempty"`
	Credential ModelPreviewCredential `json:"credential"`
}

func (r ModelPreviewRequest) String() string   { return "control.ModelPreviewRequest{redacted}" }
func (r ModelPreviewRequest) GoString() string { return r.String() }

type ModelPreviewReceipt = modelcatalog.PreviewResult

// DecodeModelPreview strictly parses one preview request. Unknown, duplicate,
// case-variant or null fields are refused. The credential union must carry
// exactly the field its type names; grammar and resolution stay in the app.
func DecodeModelPreview(raw []byte) (ModelPreviewRequest, error) {
	var out ModelPreviewRequest
	invalid := func() (ModelPreviewRequest, error) { return ModelPreviewRequest{}, ErrModelPreviewInvalid }
	if len(raw) == 0 || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return invalid()
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return invalid()
	}
	for key, value := range top {
		switch key {
		case "protocol", "preset", "base_url", "credential":
		default:
			return invalid()
		}
		if key != "preset" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return invalid()
		}
	}
	for _, key := range []string{"protocol", "preset", "credential"} {
		if _, ok := top[key]; !ok {
			return invalid()
		}
	}
	if json.Unmarshal(top["protocol"], &out.Protocol) != nil || out.Protocol == "" {
		return invalid()
	}
	if !bytes.Equal(bytes.TrimSpace(top["preset"]), []byte("null")) {
		var preset string
		if json.Unmarshal(top["preset"], &preset) != nil || preset == "" {
			return invalid()
		}
		out.Preset = &preset
	}
	if value, ok := top["base_url"]; ok {
		if json.Unmarshal(value, &out.BaseURL) != nil {
			return invalid()
		}
	}
	var credential map[string]json.RawMessage
	if json.Unmarshal(top["credential"], &credential) != nil || credential == nil {
		return invalid()
	}
	if err := decodePreviewCredential(credential, &out.Credential); err != nil {
		return invalid()
	}
	return out, nil
}

func decodePreviewCredential(raw map[string]json.RawMessage, out *ModelPreviewCredential) error {
	var kind string
	if json.Unmarshal(raw["type"], &kind) != nil {
		return ErrModelPreviewInvalid
	}
	field := ""
	switch kind {
	case "api":
		field = "key"
	case "opencode":
		field = "ref"
	case "env":
		field = "env"
	default:
		return ErrModelPreviewInvalid
	}
	if len(raw) != 2 || raw[field] == nil || bytes.Equal(bytes.TrimSpace(raw[field]), []byte("null")) {
		return ErrModelPreviewInvalid
	}
	var value string
	if json.Unmarshal(raw[field], &value) != nil || value == "" {
		return ErrModelPreviewInvalid
	}
	out.Type = kind
	switch field {
	case "key":
		out.Key = value
	case "ref":
		out.Ref = value
	case "env":
		out.Env = value
	}
	return nil
}

var catalogProviderPath = regexp.MustCompile(`^/api/v3/providers/([a-z0-9][a-z0-9._-]{0,63})/models/(catalog|refresh)$`)

// catalogReferenceProvider matches the optional loaded models.dev provider
// selection. It is an opaque identity, never a URL.
var catalogReferenceProvider = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type ModelCatalogPage struct {
	Provider           string                        `json:"provider"`
	ConfigRevision     string                        `json:"config_revision"`
	Status             string                        `json:"status"`
	UpdatedAt          *string                       `json:"updated_at"`
	Items              []modelcatalog.CatalogItem    `json:"items"`
	NextCursor         *string                       `json:"next_cursor"`
	Total              int                           `json:"total"`
	Truncated          bool                          `json:"truncated"`
	ListSource         *string                       `json:"list_source"`
	ReferenceProvider  *string                       `json:"reference_provider"`
	ReferenceUpdatedAt *string                       `json:"reference_updated_at"`
	ReferenceVersion   *string                       `json:"reference_version"`
	ReferenceProviders []modelcatalog.ProviderChoice `json:"reference_providers"`
}

// MarshalJSON keeps the compact provider-choice field an array even when a
// page producer did not initialize it.
func (p ModelCatalogPage) MarshalJSON() ([]byte, error) {
	if p.ReferenceProviders == nil {
		p.ReferenceProviders = []modelcatalog.ProviderChoice{}
	}
	type wire ModelCatalogPage
	return json.Marshal(wire(p))
}

type ModelCatalogReceipt struct {
	Provider       string  `json:"provider"`
	ConfigRevision string  `json:"config_revision"`
	Status         string  `json:"status"`
	UpdatedAt      *string `json:"updated_at"`
	Total          int     `json:"total"`
}
type ModelCatalogAPI struct {
	List            func(context.Context, string, modelcatalog.PageQuery) (ModelCatalogPage, error)
	RefreshProvider func(context.Context, string) (ModelCatalogReceipt, error)
	RefreshMetadata func(context.Context) (modelcatalog.MetadataReceipt, error)
	Preview         func(context.Context, ModelPreviewRequest) (ModelPreviewReceipt, error)
	Describe        func(context.Context, ModelDescribeRequest) (ModelDescribeResponse, error)
}

func WithModelCatalog(h http.Handler, api ModelCatalogAPI) http.Handler {
	h.(*Handler).modelCatalog = &api
	return h
}
func catalogMethod(raw string) string {
	if raw == CatalogRefreshPath || raw == ModelPreviewPath || raw == ModelDescribePath {
		return "POST"
	}
	path, _, _ := strings.Cut(raw, "?")
	m := catalogProviderPath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	if m[2] == "catalog" {
		return "GET"
	}
	if raw == path {
		return "POST"
	}
	return ""
}
func (h *Handler) serveCatalog(w http.ResponseWriter, r *http.Request) {
	if h.modelCatalog == nil {
		h.writeError(w, 404, "catalog_unsupported")
		return
	}
	bound := 8 << 10
	var result any
	var preview ModelPreviewReceipt
	var describe ModelDescribeResponse
	var err error
	if r.RequestURI == ModelPreviewPath {
		if h.modelCatalog.Preview == nil {
			h.writeError(w, 404, "catalog_unsupported")
			return
		}
		raw, readErr := io.ReadAll(io.LimitReader(r.Body, MaxModelPreviewBodyBytes+1))
		if readErr != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		if len(raw) > MaxModelPreviewBodyBytes {
			h.writeError(w, 413, "request_too_large")
			return
		}
		in, decodeErr := DecodeModelPreview(raw)
		if decodeErr != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		preview, err = h.modelCatalog.Preview(r.Context(), in)
	} else if r.RequestURI == ModelDescribePath {
		if h.modelCatalog.Describe == nil {
			h.writeError(w, 404, "catalog_unsupported")
			return
		}
		raw, readErr := io.ReadAll(io.LimitReader(r.Body, MaxModelDescribeBodyBytes+1))
		if readErr != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		if len(raw) > MaxModelDescribeBodyBytes {
			h.writeError(w, 413, "request_too_large")
			return
		}
		in, decodeErr := DecodeModelDescribe(raw)
		if decodeErr != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		describe, err = h.modelCatalog.Describe(r.Context(), in)
		bound = MaxModelDescribeBytes
	} else {
		b, e := io.ReadAll(io.LimitReader(r.Body, 1))
		if e != nil || len(b) != 0 {
			h.writeError(w, 400, "invalid_request")
			return
		}
		if r.RequestURI == CatalogRefreshPath {
			if h.modelCatalog.RefreshMetadata == nil {
				h.writeError(w, 404, "catalog_unsupported")
				return
			}
			result, err = h.modelCatalog.RefreshMetadata(r.Context())
		} else {
			path, query, _ := strings.Cut(r.RequestURI, "?")
			m := catalogProviderPath.FindStringSubmatch(path)
			id := m[1]
			if m[2] == "refresh" {
				if h.modelCatalog.RefreshProvider == nil {
					h.writeError(w, 404, "catalog_unsupported")
					return
				}
				result, err = h.modelCatalog.RefreshProvider(r.Context(), id)
			} else {
				if h.modelCatalog.List == nil {
					h.writeError(w, 404, "catalog_unsupported")
					return
				}
				if len(query) > 2048 {
					h.writeError(w, 413, "request_too_large")
					return
				}
				values, e := url.ParseQuery(query)
				if e != nil {
					h.writeError(w, 400, "invalid_request")
					return
				}
				q := modelcatalog.PageQuery{}
				for k, v := range values {
					if len(v) != 1 || k != "limit" && k != "cursor" && k != "catalog_provider" {
						h.writeError(w, 400, "invalid_request")
						return
					}
					switch k {
					case "limit":
						n, e := strconv.Atoi(v[0])
						if e != nil || n < 1 || n > 100 || strconv.Itoa(n) != v[0] {
							h.writeError(w, 400, "invalid_request")
							return
						}
						q.Limit = n
					case "cursor":
						q.Cursor = v[0]
					case "catalog_provider":
						if !catalogReferenceProvider.MatchString(v[0]) {
							h.writeError(w, 400, "invalid_request")
							return
						}
						q.CatalogProvider = v[0]
					}
				}
				result, err = h.modelCatalog.List(r.Context(), id, q)
				bound = 256 << 10
			}
		}
	}
	if err != nil {
		var ce *ConfigError
		if errors.As(err, &ce) {
			h.writeConfigError(w, ce)
		} else if errors.Is(err, modelcatalog.ErrSelection) {
			h.writeError(w, 400, "invalid_request")
		} else {
			h.writeError(w, 503, "catalog_unavailable")
		}
		return
	}
	if r.RequestURI == ModelPreviewPath {
		if len(preview.Encoded) == 0 || len(preview.Encoded) > MaxModelPreviewBytes {
			h.writeError(w, 503, "catalog_unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := r.Context().Err(); err != nil {
			message := "canceled"
			if errors.Is(err, context.DeadlineExceeded) {
				message = "timed out"
			}
			h.writeConfigError(w, &ConfigError{Status: 503, Code: "catalog_unavailable", Message: message})
			return
		}
		deadline := preview.Deadline
		if callerDeadline, ok := r.Context().Deadline(); ok && callerDeadline.Before(deadline) {
			deadline = callerDeadline
		}
		if !time.Now().Before(deadline) {
			h.writeConfigError(w, &ConfigError{Status: 503, Code: "catalog_unavailable", Message: "timed out"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(preview.Encoded)
		return
	}
	if r.RequestURI == ModelDescribePath {
		// IDs are echoed verbatim and may be 4096 bytes each, so avoid the
		// default HTML escaping that would multiply <, > and & and overflow the
		// fixed response bound for a legal request.
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(describe); err != nil {
			h.writeError(w, 503, "catalog_unavailable")
			return
		}
		raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		if len(raw) > MaxModelDescribeBytes {
			h.writeError(w, 503, "catalog_unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(raw)
		return
	}
	raw, e := json.Marshal(result)
	if e != nil || len(raw) > bound {
		h.writeError(w, 503, "catalog_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(raw)
}
